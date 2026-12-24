package app_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
)

func (n *node) pins(localRoom string) ([]string, error) {
	r, err := n.site.GetRoom(context.Background(), localRoom)
	if err != nil || r.Pins == nil {
		return nil, err
	}
	return r.Pins.MessageIDs, nil
}

func (n *node) setPins(localRoom string, ids ...string) {
	n.t.Helper()
	if err := n.ref.LocalGovernanceAction(localRoom, refsite.DefaultLocalUserID, adapterv1.EventRoomPins,
		adapterv1.RoomPins{MessageIDs: append([]string{}, ids...)}, "更新了置顶消息"); err != nil {
		n.t.Fatal(err)
	}
}

// send 从本地房间发出一条文本消息，等待落定后返回它的联邦 ID。
func (n *node) send(localRoom, txn, body string) string {
	n.t.Helper()
	if _, err := n.ref.LocalSendMessage(localRoom, refsite.DefaultLocalUserID, txn, body); err != nil {
		n.t.Fatal(err)
	}
	var id string
	eventually(n.t, "message "+body+" settled on "+n.name, func() error {
		msgs, err := n.messages(localRoom)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			if m.Body == body && m.ID != "" {
				id = m.ID
				return nil
			}
		}
		return fmt.Errorf("not settled: %+v", msgs)
	})
	return id
}

// deadLetter 等待节点出现指定类别与错误码的死信。
func (n *node) deadLetter(kind, code string) {
	n.t.Helper()
	eventually(n.t, fmt.Sprintf("%s has %s dead letter %s", n.name, kind, code), func() error {
		var st app.Status
		if got := n.local(http.MethodGet, app.PathStatus, nil, &st); got != http.StatusOK {
			return fmt.Errorf("status %d", got)
		}
		for _, dl := range st.DeadLetters {
			if dl.Kind == kind && dl.Code == code {
				return nil
			}
		}
		return fmt.Errorf("dead letters: %+v", st.DeadLetters)
	})
}

// TestE2EPinsSnapshotRedactAndFallback 验证镜像方管理员置顶与取消置顶、普通成员被拒、
// 撤回自动移出置顶列表，以及未协商 ext.pin 的对端看到回退文本。
func TestE2EPinsSnapshotRedactAndFallback(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	c := newNodeWithCaps(t, "C", true, []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRedact})
	a.configure(b, c)
	b.configure(a, c)
	c.configure(a, b)
	for _, n := range []*node{a, b, c} {
		n.start()
		t.Cleanup(n.stop)
	}
	user, home := refsite.DefaultLocalUserID, refsite.DefaultRoomID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+home+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	conformanceInvite(t, a, home, user, b.user(user), "pin-inv-b")
	conformanceInvite(t, a, home, user, c.user(user), "pin-inv-c")
	var mirrorB, mirrorC string
	eventually(t, "mirrors ready", func() (err error) {
		if mirrorB, err = b.mirrorRoom(room.FederationRoomID); err != nil {
			return err
		}
		mirrorC, err = c.mirrorRoom(room.FederationRoomID)
		return err
	})

	first := a.send(home, "pin-m1", "first")
	second := b.send(mirrorB, "pin-m2", "second")
	converged := func(what string, want ...string) {
		t.Helper()
		eventually(t, what, func() error {
			onA, err := a.pins(home)
			if err != nil {
				return err
			}
			onB, err := b.pins(mirrorB)
			if err != nil {
				return err
			}
			if onA == nil || onB == nil || !slices.Equal(onA, want) || !slices.Equal(onB, want) {
				return fmt.Errorf("A pins %v, B pins %v, want %v", onA, onB, want)
			}
			return nil
		})
	}

	// 普通成员不能置顶。
	b.setPins(mirrorB, first)
	b.deadLetter("submit", "PERMISSION_DENIED")
	if got, err := a.pins(home); err != nil || len(got) != 0 {
		t.Fatalf("member pin reached the owner: %v %v", got, err)
	}

	// 镜像方管理员置顶两条，再取消一条。
	if err := a.ref.LocalGovernanceAction(home, user, adapterv1.EventMemberRole, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(user), Role: adapterv1.MemberRoleAdmin,
	}, "设为管理员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "B user is admin", func() error {
		m, err := b.member(mirrorB, user)
		if err != nil || m.Role != adapterv1.MemberRoleAdmin {
			return fmt.Errorf("member = %+v, %w", m, err)
		}
		return nil
	})
	b.setPins(mirrorB, second, first)
	converged("mirror admin pins two messages", second, first)
	b.setPins(mirrorB, first)
	converged("mirror admin unpins one message", first)

	// 不存在的消息与重复条目被持有方拒绝，列表不变。
	b.setPins(mirrorB, first, "01J9Z8PNXX0000000000000000@"+b.addr)
	b.setPins(mirrorB, first, first)
	b.deadLetter("submit", "INVALID_REQUEST")

	// 撤回已置顶消息：持有方自动定序新的快照并广播。
	if err := a.ref.LocalRedactMessage(home, user, first, ""); err != nil {
		t.Fatal(err)
	}
	converged("redacted message leaves the pin list")

	// 已撤回的消息不能再置顶。
	b.setPins(mirrorB, first)
	b.setPins(mirrorB, second)
	converged("redacted message cannot be pinned again", second)

	eventually(t, "C without ext.pin sees fallback text", func() error {
		recs, err := c.allRecords(mirrorC)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.EventType == adapterv1.EventMessageText && r.FallbackText == "更新了置顶消息" {
				return nil
			}
		}
		return fmt.Errorf("no fallback among %d records", len(recs))
	})
	if got, err := c.pins(mirrorC); err != nil || got != nil {
		t.Fatalf("C stored pins without the capability: %v %v", got, err)
	}
}
