package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
	"github.com/VOD-Studio/kizuna/internal/store/sqlite"
)

func (r *botRig) latestGovernanceEvent(eventType, afterID string) string {
	r.t.Helper()
	st, err := sqlite.Open(context.Background(), r.a.cfg.Storage.Path)
	if err != nil {
		r.t.Fatalf("open owner store: %v", err)
	}
	defer st.Close()
	var id string
	eventually(r.t, "governance event "+eventType, func() error {
		return st.View(context.Background(), func(tx store.Tx) error {
			evs, err := tx.ListEvents(context.Background(), r.fedRoom, 0, 10000, 200)
			if err != nil {
				return err
			}
			for i := len(evs) - 1; i >= 0; i-- {
				if evs[i].Type == eventType && evs[i].ID != afterID {
					id = evs[i].ID
					return nil
				}
			}
			return fmt.Errorf("no new %s event after %q", eventType, afterID)
		})
	})
	return id
}

func (r *botRig) expectActive(n *node, room, user string, want bool) {
	r.t.Helper()
	eventually(r.t, fmt.Sprintf("%s active=%t on %s", user, want, n.name), func() error {
		m, err := n.member(room, user)
		if err != nil {
			return err
		}
		if m.Active != want {
			return fmt.Errorf("member active=%t, want %t", m.Active, want)
		}
		return nil
	})
}

func TestE2EBotDirectInviteAndUnmute(t *testing.T) {
	r := newBotRig(t)
	if err := r.a.ref.AddLocalUser("alice", "Alice"); err != nil {
		t.Fatal(err)
	}
	fns := []string{adapterv1.BotFunctionMemberMute, adapterv1.BotFunctionMemberInvite}
	r.a.ref.SetBuiltinBotFunctions(fns, nil, fns)

	grant := r.ask(fns...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, map[string]any{
		"delegate.member.mute":   true,
		"delegate.member.invite": true,
	})
	r.card(r.b, grant, adapterv1.CardApproved)

	st := r.granted(fns...)
	revs := map[string]string{}
	for _, f := range st.Functions {
		revs[f.Name] = f.Revision
	}

	// 普通成员无权使用私聊直发。
	inviteAliceArgs, _ := json.Marshal(map[string]any{"target": r.a.user("alice")})
	r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerDirect, Function: adapterv1.BotFunctionMemberInvite,
		Arguments: inviteAliceArgs, Revision: revs[adapterv1.BotFunctionMemberInvite],
	}, http.StatusForbidden)

	// 来源站站长获委托后，可通过 direct 模式邀请持有方本地成员加入房间。
	if err := r.b.ref.SetSiteAdmin("spammer", true); err != nil {
		t.Fatal(err)
	}
	res := r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerDirect, Function: adapterv1.BotFunctionMemberInvite,
		Arguments: inviteAliceArgs, Revision: revs[adapterv1.BotFunctionMemberInvite],
	}, http.StatusOK)
	if res.Status != string(adapterv1.CardDone) {
		t.Fatalf("direct invite alice = %+v, want done", res)
	}
	r.expectActive(r.a, r.home, r.a.user("alice"), true)

	// 禁言 spammer 后，站长可通过 direct 模式立刻解除禁言（无需在群内再发确认卡）。
	if err := r.a.ref.LocalGovernanceAction(r.home, r.owner, adapterv1.EventMemberMute, adapterv1.GovernanceMemberPayload{
		TargetFederationID: r.member, Muted: true, Reason: "test",
	}, "禁言"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "spammer muted on A", func() error {
		m, err := r.a.member(r.home, r.member)
		if err != nil || !m.Muted {
			return fmt.Errorf("member = %+v, err = %w", m, err)
		}
		return nil
	})
	unmuteArgs, _ := json.Marshal(map[string]any{"target": r.member, "muted": false})
	res = r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerDirect, Function: adapterv1.BotFunctionMemberMute,
		Arguments: unmuteArgs, Revision: revs[adapterv1.BotFunctionMemberMute],
	}, http.StatusOK)
	if res.Status != string(adapterv1.CardDone) {
		t.Fatalf("direct unmute = %+v, want done", res)
	}
	eventually(t, "spammer unmuted on A", func() error {
		m, err := r.a.member(r.home, r.member)
		if err != nil || m.Muted {
			return fmt.Errorf("member = %+v, err = %w", m, err)
		}
		return nil
	})
}

func TestE2EBotAutoGuardRecoveryAndLimits(t *testing.T) {
	r := newBotRig(t)
	fns := []string{adapterv1.BotFunctionMemberMute, adapterv1.BotFunctionMemberInvite}
	r.a.ref.SetBuiltinBotFunctions(fns, nil, fns)
	r.a.ref.SetBuiltinBotAutomation(fns)
	if err := r.b.ref.SetSiteAdmin("spammer", true); err != nil {
		t.Fatal(err)
	}

	// 先只批准基础权限和委托，不开启 auto 开关 -> auto 调用必须被拒绝。
	grant := r.ask(fns...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, map[string]any{
		"delegate.member.mute":   true,
		"delegate.member.invite": true,
	})
	r.card(r.b, grant, adapterv1.CardApproved)
	st := r.granted(fns...)
	for _, g := range st.Granted {
		if g.Automated {
			t.Fatalf("unexpected automated grant before approval: %+v", g)
		}
	}
	revs := map[string]string{}
	for _, f := range st.Functions {
		revs[f.Name] = f.Revision
	}

	if err := r.a.ref.LocalGovernanceAction(r.home, r.owner, adapterv1.EventMemberMute, adapterv1.GovernanceMemberPayload{
		TargetFederationID: r.member, Muted: true, Reason: "mute-0",
	}, "禁言"); err != nil {
		t.Fatal(err)
	}
	muteEv0 := r.latestGovernanceEvent(adapterv1.EventMemberMute, "")
	unmuteArgs, _ := json.Marshal(map[string]any{"target": r.member, "muted": false})
	r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerAuto, TriggerEventID: muteEv0,
		Function: adapterv1.BotFunctionMemberMute, Arguments: unmuteArgs, Revision: revs[adapterv1.BotFunctionMemberMute],
	}, http.StatusForbidden)

	// 回收后重新授权并显式勾选 auto.member.mute 与 auto.member.invite。
	if code := r.cardAction(r.a, "/local/v1/cards/{card_id}/revoke", grant, r.owner); code != http.StatusNoContent {
		t.Fatalf("revoke = %d", code)
	}
	grant = r.ask(fns...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, map[string]any{
		"delegate.member.mute":   true,
		"delegate.member.invite": true,
		"auto.member.mute":       true,
		"auto.member.invite":     true,
	})
	r.card(r.b, grant, adapterv1.CardApproved)
	st = r.granted(fns...)
	for _, g := range st.Granted {
		if !g.Automated || !g.Delegated {
			t.Fatalf("expected delegated+automated grant: %+v", g)
		}
	}

	// auto 模式不允许反向禁言或伪造事件 ID。
	muteArgs, _ := json.Marshal(map[string]any{"target": r.member, "muted": true})
	r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerAuto, TriggerEventID: muteEv0,
		Function: adapterv1.BotFunctionMemberMute, Arguments: muteArgs, Revision: revs[adapterv1.BotFunctionMemberMute],
	}, http.StatusForbidden)
	r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerAuto, TriggerEventID: "01MB0000000000000000000000@" + r.a.addr,
		Function: adapterv1.BotFunctionMemberMute, Arguments: unmuteArgs, Revision: revs[adapterv1.BotFunctionMemberMute],
	}, http.StatusForbidden)

	// 第 1 次真实禁言事件自动解禁成功，且同一事件不可重放。
	res := r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerAuto, TriggerEventID: muteEv0,
		Function: adapterv1.BotFunctionMemberMute, Arguments: unmuteArgs, Revision: revs[adapterv1.BotFunctionMemberMute],
	}, http.StatusOK)
	if res.Status != string(adapterv1.CardDone) {
		t.Fatalf("auto unmute 1 = %+v", res)
	}
	r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerAuto, TriggerEventID: muteEv0,
		Function: adapterv1.BotFunctionMemberMute, Arguments: unmuteArgs, Revision: revs[adapterv1.BotFunctionMemberMute],
	}, http.StatusConflict)

	// 连续触发至第 3 次成功，第 4 次触发防死循环频控 (429)。
	lastMute := muteEv0
	for i := 2; i <= 4; i++ {
		if err := r.a.ref.LocalGovernanceAction(r.home, r.owner, adapterv1.EventMemberMute, adapterv1.GovernanceMemberPayload{
			TargetFederationID: r.member, Muted: true, Reason: fmt.Sprintf("mute-%d", i),
		}, "禁言"); err != nil {
			t.Fatal(err)
		}
		lastMute = r.latestGovernanceEvent(adapterv1.EventMemberMute, lastMute)
		want := http.StatusOK
		if i == 4 {
			want = http.StatusTooManyRequests
		}
		r.submitCall(federation.PeerCall{
			ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
			Trigger: protocol.CallTriggerAuto, TriggerEventID: lastMute,
			Function: adapterv1.BotFunctionMemberMute, Arguments: unmuteArgs, Revision: revs[adapterv1.BotFunctionMemberMute],
		}, want)
	}

	// 真实踢出事件后自动邀请回群，两端成员状态恢复活跃。
	if err := r.a.ref.LocalGovernanceAction(r.home, r.owner, adapterv1.EventMemberKick, adapterv1.GovernanceMemberPayload{
		TargetFederationID: r.member, Reason: "kick-test",
	}, "请人离开"); err != nil {
		t.Fatal(err)
	}
	kickEv := r.latestGovernanceEvent(adapterv1.EventMemberKick, "")
	r.expectActive(r.a, r.home, r.member, false)
	r.expectActive(r.b, r.mirror, r.member, false)

	inviteArgs, _ := json.Marshal(map[string]any{"target": r.member})
	res = r.submitCall(federation.PeerCall{
		ActorLocalUserID: helperBot, OperatorLocalUserID: "spammer",
		Trigger: protocol.CallTriggerAuto, TriggerEventID: kickEv,
		Function: adapterv1.BotFunctionMemberInvite, Arguments: inviteArgs, Revision: revs[adapterv1.BotFunctionMemberInvite],
	}, http.StatusOK)
	if res.Status != string(adapterv1.CardDone) {
		t.Fatalf("auto invite = %+v", res)
	}
	r.expectActive(r.a, r.home, r.member, true)
	r.expectActive(r.b, r.mirror, r.member, true)
}
