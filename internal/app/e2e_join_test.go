package app_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
)

// startNodes 让一组站点互相加入白名单并启动。
func startNodes(t *testing.T, nodes ...*node) {
	t.Helper()
	for i, n := range nodes {
		peers := append(append([]*node{}, nodes[:i]...), nodes[i+1:]...)
		n.configure(peers...)
	}
	for _, n := range nodes {
		n.start()
		t.Cleanup(n.stop)
	}
}

// federate 为默认房间开启联邦并返回联邦房间 ID。
func (n *node) federate() string {
	n.t.Helper()
	var room adapterv1.Room
	if code := n.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: refsite.DefaultLocalUserID}, &room); code != http.StatusOK {
		n.t.Fatalf("%s federate status %d", n.name, code)
	}
	eventually(n.t, n.name+" sidecar owns the room", func() error {
		_, err := n.roomDetail(room.FederationRoomID)
		return err
	})
	return room.FederationRoomID
}

// setAccess 由默认用户更新房间准入策略，并等待边车生效。
func (n *node) setAccess(localRoom string, policy adapterv1.RoomAccessPolicy) {
	n.t.Helper()
	room, err := n.site.GetRoom(context.Background(), localRoom)
	if err != nil {
		n.t.Fatal(err)
	}
	before, err := n.roomDetail(room.FederationRoomID)
	if err != nil {
		n.t.Fatal(err)
	}
	if err := n.ref.LocalUpdateRoomAccess(localRoom, refsite.DefaultLocalUserID, policy); err != nil {
		n.t.Fatal(err)
	}
	eventually(n.t, "access policy sequenced on "+n.name, func() error {
		after, err := n.roomDetail(room.FederationRoomID)
		if err != nil || after.LastSeq <= before.LastSeq {
			return fmt.Errorf("last seq %d, %w", after.LastSeq, err)
		}
		return nil
	})
}

// roomDetail 返回边车侧的房间状态。
func (n *node) roomDetail(fedRoom string) (federation.RoomDetail, error) {
	var list struct {
		Items []federation.RoomDetail `json:"items"`
	}
	if code := n.local(http.MethodGet, app.PathRooms, nil, &list); code != http.StatusOK {
		return federation.RoomDetail{}, fmt.Errorf("list rooms status %d", code)
	}
	for _, r := range list.Items {
		if r.FederationRoomID == fedRoom {
			return r, nil
		}
	}
	return federation.RoomDetail{}, fmt.Errorf("%s does not know room %s", n.name, fedRoom)
}

// joinRoom 让本站用户加入对端公开房间，返回状态码、错误码与结果。
func (n *node) joinRoom(user, fedRoom string) (int, adapterv1.ErrorCode, federation.JoinResult) {
	n.t.Helper()
	var out struct {
		federation.JoinResult
		Error adapterv1.ErrorDetail `json:"error"`
	}
	code := n.local(http.MethodPost, app.PathRoomJoin, app.JoinRoomRequest{ActorLocalUserID: user, FederationRoomID: fedRoom}, &out)
	return code, out.Error.Code, out.JoinResult
}

// bodies 返回房间内各消息的正文。
func (n *node) bodies(localRoom string) ([]string, error) {
	msgs, err := n.messages(localRoom)
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Body)
	}
	return out, err
}

// activeMember 等待用户（本地用户 ID 或联邦地址）成为房间的有效成员。
func (n *node) activeMember(localRoom, user string) {
	n.t.Helper()
	eventually(n.t, user+" is a member on "+n.name, func() error {
		m, err := n.member(localRoom, user)
		if err != nil || !m.Active {
			return fmt.Errorf("member = %+v, %w", m, err)
		}
		return nil
	})
}

func (n *node) wantBodies(localRoom string, want ...string) {
	n.t.Helper()
	eventually(n.t, fmt.Sprintf("%s sees %d messages", n.name, len(want)), func() error {
		got, err := n.bodies(localRoom)
		if err != nil {
			return err
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			return fmt.Errorf("bodies = %q, want %q", got, want)
		}
		return nil
	})
}

// TestE2EPublicJoin 验证公开房间可由镜像站点用户直接加入、只看到加入点之后的历史，
// 加入点快照携带群资料、准入策略、置顶与成员，离开后可再次加入。
func TestE2EPublicJoin(t *testing.T) {
	a, b, c := newNode(t, "A", true), newNode(t, "B", true), newNode(t, "C", true)
	startNodes(t, a, b, c)
	user, home := refsite.DefaultLocalUserID, refsite.DefaultRoomID
	fedRoom := a.federate()
	pinned := a.send(home, "early", "before join")

	// 默认规则为仅邀请：直接加入被拒绝，且不占用序号。
	if code, errCode, _ := b.joinRoom(user, fedRoom); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("join an invite-only room = %d %s", code, errCode)
	}
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, Listed: true})
	a.setPins(home, pinned)
	eventually(t, "pins sequenced", func() error {
		if got, err := a.pins(home); err != nil || len(got) != 1 {
			return fmt.Errorf("pins = %v, %w", got, err)
		}
		return nil
	})

	code, errCode, joined := b.joinRoom(user, fedRoom)
	if code != http.StatusOK || joined.LocalRoomID == "" || joined.JoinSeq == 0 {
		t.Fatalf("public join = %d %s %+v", code, errCode, joined)
	}
	if code, _, again := b.joinRoom(user, fedRoom); code != http.StatusOK || again.JoinSeq != joined.JoinSeq {
		t.Fatalf("repeated join = %d %+v, want seq %d", code, again, joined.JoinSeq)
	}
	eventually(t, "B mirror carries the join point snapshot", func() error {
		r, err := b.site.GetRoom(context.Background(), joined.LocalRoomID)
		if err != nil {
			return err
		}
		if r.Access == nil || r.Access.JoinRule != adapterv1.JoinRulePublic || r.Pins == nil || len(r.Pins.MessageIDs) != 1 || r.Pins.MessageIDs[0] != pinned {
			return fmt.Errorf("room = %+v", r)
		}
		me, err := b.member(joined.LocalRoomID, user)
		if err != nil || !me.Active || me.Role != adapterv1.MemberRoleMember {
			return fmt.Errorf("local member = %+v, %w", me, err)
		}
		host, err := b.member(joined.LocalRoomID, a.user(user))
		if err != nil || !host.Active || !host.IsShadow {
			return fmt.Errorf("owner's member = %+v, %w", host, err)
		}
		_, err = a.member(home, b.user(user))
		return err
	})
	a.send(home, "after", "after join")
	b.send(joined.LocalRoomID, "from-b", "from B")
	b.wantBodies(joined.LocalRoomID, "after join", "from B")
	a.wantBodies(home, "before join", "after join", "from B")

	// 已有镜像房间时，同站另一位用户由站点发出普通加入事件即可，不产生新的加入点。
	if err := b.ref.AddLocalUser("erin", "Erin"); err != nil {
		t.Fatal(err)
	}
	if err := b.ref.LocalJoinRoom(joined.LocalRoomID, "erin", "erin", ""); err != nil {
		t.Fatal(err)
	}
	a.activeMember(home, b.user("erin"))

	// C 加入后全员离开；窗口关闭期间的历史与成员变化不可见，再次加入以新的加入点为准。
	_, _, onC := c.joinRoom(user, fedRoom)
	c.activeMember(onC.LocalRoomID, user)
	if err := c.ref.LocalLeaveRoom(onC.LocalRoomID, user); err != nil {
		t.Fatal(err)
	}
	eventually(t, "C left", func() error {
		d, err := c.roomDetail(fedRoom)
		if err != nil || d.State != "left" {
			return fmt.Errorf("state %s, %w", d.State, err)
		}
		return nil
	})
	if err := b.ref.LocalLeaveRoom(joined.LocalRoomID, "erin"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "erin left on A", func() error {
		if m, err := a.member(home, b.user("erin")); err != nil || m.Active {
			return fmt.Errorf("erin = %+v, %w", m, err)
		}
		return nil
	})
	a.send(home, "hidden", "while C is away")
	if code, errCode, again := c.joinRoom(user, fedRoom); code != http.StatusOK || again.LocalRoomID != onC.LocalRoomID || again.JoinSeq <= onC.JoinSeq {
		t.Fatalf("rejoin = %d %s %+v", code, errCode, again)
	}
	a.send(home, "visible", "C is back")
	c.wantBodies(onC.LocalRoomID, "C is back")
	eventually(t, "C member list follows the new snapshot", func() error {
		if m, err := c.member(onC.LocalRoomID, b.user("erin")); err != nil || m.Active {
			return fmt.Errorf("erin on C = %+v, %w", m, err)
		}
		if m, err := c.member(onC.LocalRoomID, user); err != nil || !m.Active {
			return fmt.Errorf("own member on C = %+v, %w", m, err)
		}
		return nil
	})

	// 改回仅邀请后，新用户不能再直接加入。
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRuleInvite})
	if code, errCode, _ := b.joinRoom("erin", fedRoom); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("join after closing = %d %s", code, errCode)
	}
}

// TestE2EPublicJoinRequiresAllowedPeer 验证未互相加入白名单的站点无法加入公开房间。
func TestE2EPublicJoinRequiresAllowedPeer(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	a.configure()
	b.configure(a) // B 单方面信任 A。
	for _, n := range []*node{a, b} {
		n.start()
		t.Cleanup(n.stop)
	}
	fedRoom := a.federate()
	a.setAccess(refsite.DefaultRoomID, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic})
	if code, errCode, _ := b.joinRoom(refsite.DefaultLocalUserID, fedRoom); code != http.StatusForbidden || errCode != "PEER_NOT_ALLOWED" {
		t.Fatalf("join from a server outside the allowlist = %d %s", code, errCode)
	}
	if _, err := b.mirrorRoom(fedRoom); err == nil {
		t.Fatal("B created a mirror room for a rejected join")
	}
}
