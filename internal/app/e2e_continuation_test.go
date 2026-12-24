package app_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// roomAction 调用 /local/v1/rooms/{local_room_id}/... 下的操作，返回状态码与错误码；out 可为 nil。
func (n *node) roomAction(pathPattern, localRoom string, body, out any) (int, adapterv1.ErrorCode) {
	n.t.Helper()
	path := strings.Replace(pathPattern, "{local_room_id}", localRoom, 1)
	var failure adapterv1.ErrorResponse
	code := n.local(http.MethodPost, path, body, &failure)
	if code == http.StatusOK && out != nil {
		code = n.local(http.MethodPost, path, body, out) // 续建幂等：重复调用取回同一结果。
	}
	return code, failure.Error.Code
}

// wantArchived 等待站点把房间转为只读归档并指向续建房间（successor 为空表示站点不支持引导）。
func (n *node) wantArchived(localRoom, successor string) {
	n.t.Helper()
	eventually(n.t, n.name+" archives the original room", func() error {
		r, err := n.site.GetRoom(context.Background(), localRoom)
		if err != nil || r.Federated || !r.ReadOnly || r.SuccessorFederationRoomID != successor {
			return fmt.Errorf("room = %+v, %w", r, err)
		}
		return nil
	})
	if _, err := n.ref.LocalSendMessage(localRoom, refsite.DefaultLocalUserID, "late-"+n.name, "too late"); err == nil {
		n.t.Fatalf("%s accepted a message in the archived room", n.name)
	}
}

// TestE2ERoomContinuation 验证持有方失联后由参与站点续建房间：成员迁移、序号从 1 开始并互相关联，
// 原镜像拒绝新写入；持有方恢复后发出墓碑事件，其余参与站点得到引导。
func TestE2ERoomContinuation(t *testing.T) {
	caps := slices.DeleteFunc(refsite.AllCapabilities(), func(s string) bool { return s == adapterv1.CapabilityCoreRoomContinuation })
	a, b, c, d := newNode(t, "A", true), newNode(t, "B", true), newNode(t, "C", true), newNodeWithCaps(t, "D", true, caps)
	startNodes(t, a, b, c, d)
	user, home := refsite.DefaultLocalUserID, refsite.DefaultRoomID
	fedRoom := a.federate()
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, Listed: true})
	_, _, onB := b.joinRoom(user, fedRoom)
	_, _, onC := c.joinRoom(user, fedRoom)
	_, _, onD := d.joinRoom(user, fedRoom)
	a.send(home, "old", "in the original room")
	for n, room := range map[*node]string{b: onB.LocalRoomID, c: onC.LocalRoomID, d: onD.LocalRoomID} {
		n.wantBodies(room, "in the original room")
	}
	b.activeMember(onB.LocalRoomID, d.user(user))

	start := app.ContinueRoomRequest{ActorLocalUserID: user}
	if code, errCode := b.roomAction(app.PathRoomContinue, onB.LocalRoomID, start, nil); code != http.StatusConflict || errCode != "PERMISSION_DENIED" {
		t.Fatalf("continue while the owner is reachable = %d %s", code, errCode)
	}
	if code, errCode := a.roomAction(app.PathRoomContinue, home, start, nil); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("continue an owned room = %d %s", code, errCode)
	}
	if code, errCode := d.roomAction(app.PathRoomContinue, onD.LocalRoomID, start, nil); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("continue without site support = %d %s", code, errCode)
	}

	a.stop()
	var next federation.ContinuationInfo
	if code, errCode := b.roomAction(app.PathRoomContinue, onB.LocalRoomID, start, &next); code != http.StatusOK || next.PredecessorFederationRoomID != fedRoom || next.FederationRoomID == fedRoom {
		t.Fatalf("continue = %d %s %+v", code, errCode, next)
	}
	rooms := map[*node]string{b: next.LocalRoomID}
	for _, n := range []*node{c, d} {
		eventually(t, n.name+" joined the continued room", func() error {
			local, err := n.mirrorRoom(next.FederationRoomID)
			if err != nil {
				return err
			}
			rooms[n] = local
			r, err := n.site.GetRoom(context.Background(), local)
			if err != nil || r.PredecessorFederationRoomID != fedRoom || r.OwnerDomain != b.addr {
				return fmt.Errorf("room = %+v, %w", r, err)
			}
			if m, err := n.member(local, user); err != nil || !m.Active {
				return fmt.Errorf("member = %+v, %w", m, err)
			}
			return nil
		})
	}
	b.wantArchived(onB.LocalRoomID, next.FederationRoomID)
	if r, err := b.site.GetRoom(context.Background(), next.LocalRoomID); err != nil || r.PredecessorFederationRoomID != fedRoom || r.Role != adapterv1.FederationRoleOwner {
		t.Fatalf("continued room on B = %+v, %v", r, err)
	}
	if m, err := b.member(next.LocalRoomID, user); err != nil || m.Role != adapterv1.MemberRoleOwner {
		t.Fatalf("initiator = %+v, %v", m, err)
	}
	b.send(next.LocalRoomID, "n1", "from B")
	c.send(rooms[c], "n2", "from C")
	d.send(rooms[d], "n3", "from D")
	for n, room := range rooms {
		n.wantBodies(room, "from B", "from C", "from D") // 不复制原房间的历史。
	}
	// 序号从 1 开始：先是对 A、C、D 用户的三次邀请，随后是消息。
	if msgs, err := c.messages(rooms[c]); err != nil || msgs[0].Seq != 4 {
		t.Fatalf("first message of the continued room = %+v, %v", msgs, err)
	}
	// 其他站点不能再续建出第二个房间。
	if code, errCode := c.roomAction(app.PathRoomContinue, onC.LocalRoomID, start, nil); code != http.StatusConflict {
		t.Fatalf("second continuation = %d %s", code, errCode)
	}

	a.start()
	t.Cleanup(a.stop)
	eventually(t, "recovered owner learns about the continuation", func() error {
		r, err := a.roomDetail(fedRoom)
		if err != nil || r.Successor != next.FederationRoomID || r.State != store.RoomActive {
			return fmt.Errorf("room = %+v, %w", r, err)
		}
		_, err = a.mirrorRoom(next.FederationRoomID) // A 的用户也已被邀请。
		return err
	})
	grave := app.TombstoneRoomRequest{ActorLocalUserID: user, RoomTombstonePayload: adapterv1.RoomTombstonePayload{SuccessorFederationRoomID: next.FederationRoomID}}
	if code, errCode := c.roomAction(app.PathRoomTombstone, onC.LocalRoomID, grave, nil); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("tombstone from a mirror = %d %s", code, errCode)
	}
	grave.SuccessorFederationRoomID = fedRoom
	if code, errCode := a.roomAction(app.PathRoomTombstone, home, grave, nil); code != http.StatusBadRequest {
		t.Fatalf("tombstone pointing at itself = %d %s", code, errCode)
	}
	if err := a.ref.LocalTombstoneRoom(home, user, next.FederationRoomID, "请前往新群"); err != nil {
		t.Fatal(err)
	}
	a.wantArchived(home, next.FederationRoomID)
	c.wantArchived(onC.LocalRoomID, next.FederationRoomID)
	d.wantArchived(onD.LocalRoomID, "") // D 的站点不支持引导，只归档。
	eventually(t, "tombstone settled", func() error {
		r, err := c.roomDetail(fedRoom)
		if err != nil || r.State != store.RoomArchived || r.Successor != next.FederationRoomID {
			return fmt.Errorf("room = %+v, %w", r, err)
		}
		return nil
	})
	c.send(rooms[c], "n4", "after the tombstone")
	d.wantBodies(rooms[d], "from B", "from C", "from D", "after the tombstone")
}

// TestE2ERoomContinuationFromOutbox 验证站点经发件箱发起续建，以及持有方仍可达时的拒绝会进入死信。
func TestE2ERoomContinuationFromOutbox(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", false)
	startNodes(t, a, b)
	user := refsite.DefaultLocalUserID
	fedRoom := a.federate()
	a.setAccess(refsite.DefaultRoomID, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic})
	_, _, onB := b.joinRoom(user, fedRoom)
	if err := b.ref.LocalContinueRoom(onB.LocalRoomID, user); err != nil {
		t.Fatal(err)
	}
	b.deadLetter("outbox", "PERMISSION_DENIED")
	a.stop()
	if err := b.ref.LocalContinueRoom(onB.LocalRoomID, user); err != nil {
		t.Fatal(err)
	}
	var successor string
	eventually(t, "outbox continuation completes", func() error {
		r, err := b.roomDetail(fedRoom)
		if err != nil || r.State != store.RoomArchived || r.Successor == "" {
			return fmt.Errorf("room = %+v, %w", r, err)
		}
		successor = r.Successor
		return nil
	})
	b.wantArchived(onB.LocalRoomID, successor)
	if r, err := b.roomDetail(successor); err != nil || r.Role != store.RoleOwner || r.Predecessor != fedRoom || r.LastSeq != 1 {
		t.Fatalf("continued room = %+v, %v", r, err)
	}
}
