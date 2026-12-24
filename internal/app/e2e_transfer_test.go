package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// transfer 经本地接口发起归属移交，返回状态码、错误码与进度。
func (n *node) transfer(localRoom, actor, target string) (int, adapterv1.ErrorCode, federation.TransferInfo) {
	n.t.Helper()
	var out struct {
		federation.TransferInfo
		Error adapterv1.ErrorDetail `json:"error"`
	}
	code := n.local(http.MethodPost, strings.Replace(app.PathRoomTransfer, "{local_room_id}", localRoom, 1),
		app.TransferRoomRequest{ActorLocalUserID: actor, TargetFederationID: target}, &out)
	return code, out.Error.Code, out.TransferInfo
}

// transferState 等待本站的移交记录满足条件。
func (n *node) transferState(what string, ok func(federation.TransferInfo) bool) federation.TransferInfo {
	n.t.Helper()
	var got federation.TransferInfo
	eventually(n.t, n.name+" transfer "+what, func() error {
		var list struct {
			Items []federation.TransferInfo `json:"items"`
		}
		if code := n.local(http.MethodGet, app.PathTransfers, nil, &list); code != http.StatusOK {
			return fmt.Errorf("list transfers status %d", code)
		}
		for _, tr := range list.Items {
			if ok(tr) {
				got = tr
				return nil
			}
		}
		return fmt.Errorf("transfers = %+v", list.Items)
	})
	return got
}

// wantOwner 等待边车与站点都认可房间的持有方。
func (n *node) wantOwner(localRoom, fedRoom string, owner *node) {
	n.t.Helper()
	role := adapterv1.FederationRoleMirror
	if owner == n {
		role = adapterv1.FederationRoleOwner
	}
	eventually(n.t, n.name+" follows owner "+owner.name, func() error {
		d, err := n.roomDetail(fedRoom)
		if err != nil || d.OwnerDomain != owner.addr || string(d.Role) != string(role) {
			return fmt.Errorf("sidecar room = %+v, %w", d, err)
		}
		r, err := n.site.GetRoom(context.Background(), localRoom)
		if err != nil || r.OwnerDomain != owner.addr || r.Role != role || !r.Federated || r.ReadOnly {
			return fmt.Errorf("site room = %+v, %w", r, err)
		}
		return nil
	})
}

// converged 等待各站点看到完全相同的消息、序号与发送者，且不含重复。
func converged(t *testing.T, want int, rooms map[*node]string) []msg {
	t.Helper()
	var ref []msg
	eventually(t, fmt.Sprintf("%d identical messages everywhere", want), func() error {
		ref = nil
		for n, room := range rooms {
			msgs, err := n.messages(room)
			if err != nil {
				return err
			}
			if len(msgs) < want {
				return fmt.Errorf("%s has %d messages, want at least %d", n.name, len(msgs), want)
			}
			msgs = msgs[len(msgs)-want:] // 后加入的站点看不到更早的消息。
			for i := range msgs {
				msgs[i].TxnID = ""
				// 本地用户在自己站点上没有影子地址。
				if !strings.Contains(msgs[i].Sender, "@") {
					msgs[i].Sender = n.user(refsite.DefaultLocalUserID)
				}
			}
			if ref == nil {
				ref = msgs
			} else if !slices.Equal(ref, msgs) {
				return fmt.Errorf("%s diverged:\n%+v\n%+v", n.name, ref, msgs)
			}
		}
		return nil
	})
	for i := 1; i < len(ref); i++ {
		if ref[i].Seq <= ref[i-1].Seq {
			t.Fatalf("sequence is not increasing: %+v", ref)
		}
	}
	return ref
}

// TestE2ERoomTransfer 验证三站点在持有方迁移后历史一致、序号连续：移交事件的投递被阻断时，
// 参与站点的提交仍会触发补发并由新持有方恰好定序一次；旧持有方按镜像方提交；归属可以再移交回来。
func TestE2ERoomTransfer(t *testing.T) {
	a, b, c := newNode(t, "A", true), newNode(t, "B", true), newNode(t, "C", true)
	a.configure(b, c)
	b.configure(a, c)
	c.configure(a, b)
	var blocked atomic.Bool
	hold := func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		if !blocked.Load() || !bytes.Contains(body, []byte(`"events"`)) || !bytes.Contains(body, []byte(`"`+adapterv1.EventRoomTransfer+`"`)) {
			return false
		}
		protocol.WriteError(w, protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "held by test"))
		return true
	}
	b.interpose(t).set(hold)
	c.interpose(t).set(hold)
	for _, n := range []*node{a, b, c} {
		n.start()
		t.Cleanup(n.stop)
	}
	user, home := refsite.DefaultLocalUserID, refsite.DefaultRoomID
	fedRoom := a.federate()
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, Listed: true})
	a.send(home, "early", "before anyone joined")
	_, _, onB := b.joinRoom(user, fedRoom)
	_, _, onC := c.joinRoom(user, fedRoom)
	rooms := map[*node]string{a: home, b: onB.LocalRoomID, c: onC.LocalRoomID}
	a.activeMember(home, c.user(user))
	a.send(home, "m1", "from A")
	b.send(rooms[b], "m2", "from B")
	c.send(rooms[c], "m3", "from C")

	// 未经授权不能移交：普通成员、镜像方管理员都不行，对端也拿不到加入点之前的历史。
	if err := a.ref.AddLocalUser("plain", "Plain"); err != nil {
		t.Fatal(err)
	}
	if err := a.ref.LocalJoinRoom(home, "plain", "plain", ""); err != nil {
		t.Fatal(err)
	}
	b.activeMember(rooms[b], a.user("plain"))
	if code, errCode, _ := a.transfer(home, "plain", b.user(user)); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("transfer by a plain member = %d %s", code, errCode)
	}
	if code, errCode, _ := b.transfer(rooms[b], user, c.user(user)); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("transfer from a mirror = %d %s", code, errCode)
	}
	if code, errCode, _ := a.transfer(home, user, b.user("nobody")); code != http.StatusForbidden || errCode != "SENDER_NOT_MEMBER" {
		t.Fatalf("transfer to a non-member = %d %s", code, errCode)
	}
	bClient, _ := b.peerClient(t)
	if resp, err := bClient.Backfill(context.Background(), a.addr, fedRoom, 0, 100); err != nil || len(resp.Events) == 0 || resp.Events[0].Seq != onB.JoinSeq {
		t.Fatalf("history before the join point leaked without a transfer: %+v, %v", resp, err)
	}
	if _, err := bClient.Transfer(context.Background(), c.addr, fedRoom, protocol.TransferRequest{Target: c.user(user), Servers: []string{c.addr}}); err == nil {
		t.Fatal("a server that does not own the room could prepare a transfer")
	} else {
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.CodePermissionDenied {
			t.Fatalf("transfer prepared by a non-owner: %v", err)
		}
	}

	blocked.Store(true)
	if err := a.ref.LocalTransferRoom(home, user, b.user(user)); err != nil {
		t.Fatal(err)
	}
	a.transferState("committed", func(tr federation.TransferInfo) bool {
		return tr.State == store.TransferCommitted && len(tr.PendingServers) == 2
	})
	a.wantOwner(home, fedRoom, b)

	// B 与 C 都没有收到移交事件：C 提交到 A 得到 ROOM_MOVED 后补发，改投 B 时又触发 B 向 A 补发。
	c.send(rooms[c], "m4", "C after the switch")
	a.send(home, "m5", "A as a mirror")
	b.send(rooms[b], "m6", "B as the owner")
	for n, room := range rooms {
		n.wantOwner(room, fedRoom, b)
	}
	blocked.Store(false)
	a.transferState("confirmed by everyone", func(tr federation.TransferInfo) bool {
		return tr.State == store.TransferCommitted && len(tr.PendingServers) == 0
	})
	msgs := converged(t, 6, rooms)
	if got := bodies(msgs); !slices.Equal(got[:4], []string{"from A", "from B", "from C", "C after the switch"}) {
		t.Fatalf("history = %q", got)
	}
	detail, err := b.roomDetail(fedRoom)
	if err != nil || len(detail.Servers) != 2 {
		t.Fatalf("new owner's servers = %+v, %v", detail, err)
	}
	eventually(t, "target became the group owner", func() error {
		if m, err := b.member(rooms[b], user); err != nil || m.Role != adapterv1.MemberRoleOwner {
			return fmt.Errorf("target member = %+v, %w", m, err)
		}
		if m, err := c.member(rooms[c], b.user(user)); err != nil || m.Role != adapterv1.MemberRoleOwner {
			return fmt.Errorf("target member on C = %+v, %w", m, err)
		}
		return nil
	})

	// 新持有方治理房间，旧持有方与其他站点跟随。
	if err := b.ref.LocalGovernanceAction(rooms[b], user, adapterv1.EventMemberKick,
		adapterv1.GovernanceMemberPayload{TargetFederationID: a.user("plain")}, "移出"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "kick by the new owner reaches A", func() error {
		if m, err := a.member(home, "plain"); err != nil || m.Active {
			return fmt.Errorf("plain = %+v, %w", m, err)
		}
		return nil
	})

	// 从未参与的站点按房间 ID 找到旧持有方，再被引导到新持有方。
	d := newNode(t, "D", true)
	d.configure(a, b, c)
	for _, n := range []*node{a, b, c} {
		n.local(http.MethodPost, app.PathPeers, app.AddPeerRequest{Domain: d.addr, Endpoint: "http://" + d.addr, AllowInsecureHTTP: true}, nil)
	}
	d.start()
	t.Cleanup(d.stop)
	code, errCode, onD := d.joinRoom(user, fedRoom)
	if code != http.StatusOK || onD.OwnerDomain != b.addr {
		t.Fatalf("join a transferred room = %d %s %+v", code, errCode, onD)
	}
	rooms[d] = onD.LocalRoomID
	b.activeMember(rooms[b], d.user(user))

	// 移交回创建者：B 曾经导入的完整日志继续有效，A 重新开始定序。
	if code, errCode, _ := b.transfer(rooms[b], user, a.user(user)); code != http.StatusAccepted {
		t.Fatalf("transfer back = %d %s", code, errCode)
	}
	for n, room := range rooms {
		n.wantOwner(room, fedRoom, a)
	}
	for i, n := range []*node{a, b, c, d} {
		n.send(rooms[n], fmt.Sprintf("back-%d", i), "after returning from "+n.name)
	}
	converged(t, 4, rooms)
	converged(t, 10, map[*node]string{a: home, b: rooms[b], c: rooms[c]})
}

// TestE2ERoomTransferPrerequisites 验证接任方站点不支持移交、参与服务器互不信任时移交终止且房间照常工作。
func TestE2ERoomTransferPrerequisites(t *testing.T) {
	caps := slices.DeleteFunc(refsite.AllCapabilities(), func(s string) bool { return s == adapterv1.CapabilityCoreRoomTransfer })
	a, b, c := newNode(t, "A", true), newNodeWithCaps(t, "B", true, caps), newNode(t, "C", true)
	a.configure(b, c)
	b.configure(a) // B 与 C 未对接。
	c.configure(a)
	for _, n := range []*node{a, b, c} {
		n.start()
		t.Cleanup(n.stop)
	}
	user, home := refsite.DefaultLocalUserID, refsite.DefaultRoomID
	fedRoom := a.federate()
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic})
	b.joinRoom(user, fedRoom)
	c.joinRoom(user, fedRoom)

	if code, errCode, _ := a.transfer(home, user, b.user(user)); code != http.StatusAccepted {
		t.Fatalf("start transfer = %d %s", code, errCode)
	}
	failed := a.transferState("fails without site support", func(tr federation.TransferInfo) bool { return tr.State == store.TransferFailed })
	if !strings.Contains(failed.Detail, adapterv1.CapabilityCoreRoomTransfer) {
		t.Fatalf("failure detail = %+v", failed)
	}
	if code, errCode, _ := a.transfer(home, user, c.user(user)); code != http.StatusAccepted {
		t.Fatalf("restart transfer = %d %s", code, errCode)
	}
	failed = a.transferState("fails when participants are not peers", func(tr federation.TransferInfo) bool {
		return tr.State == store.TransferFailed && tr.Peer == c.addr
	})
	if failed.Code != protocol.CodePeerNotAllowed {
		t.Fatalf("failure = %+v", failed)
	}
	a.wantOwner(home, fedRoom, a)
	a.send(home, "still", "still owned by A")
}
