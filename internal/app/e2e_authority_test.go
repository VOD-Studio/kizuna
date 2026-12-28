package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

func (r *botRig) memberRequest() federation.PeerCall {
	r.t.Helper()
	st := r.granted("member.mute")
	if len(st.Functions) != 1 || st.Functions[0].Revision == "" {
		r.t.Fatalf("expected just the host's mute function: %+v", st)
	}
	msg := r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "@莫芙 把我禁言一分钟", Mentions: &adapterv1.Mentions{Users: []string{r.bot}}})
	args, _ := json.Marshal(map[string]any{"target": r.member, "muted": true, "minutes": 1})
	return federation.PeerCall{ActorLocalUserID: helperBot, Function: "member.mute", Arguments: args, MessageID: msg, Revision: st.Functions[0].Revision, RequestApproval: true}
}

func (r *botRig) submitCall(req federation.PeerCall, want int) protocol.CallState {
	r.t.Helper()
	var out protocol.CallState
	path := strings.Replace(app.PathBotCalls, "{local_room_id}", url.PathEscape(r.mirror), 1)
	if code := r.b.local(http.MethodPost, path, req, &out); code != want {
		r.t.Fatalf("call = %d %+v, want %d", code, out, want)
	}
	return out
}

func (r *botRig) confirmationFor(msg string) string {
	r.t.Helper()
	var id string
	eventually(r.t, "second card for the speaker", func() error {
		records, err := r.b.allRecords(r.mirror)
		if err != nil {
			return err
		}
		for _, rec := range records {
			var c adapterv1.CardState
			if rec.EventType == adapterv1.EventExtCardCreate && json.Unmarshal(rec.Content, &c) == nil && c.ReplyTo == msg && c.Answerers.SiteAdmin == "" && slices.Equal(c.Answerers.Users, []string{r.member}) {
				id = rec.FederationID
				return nil
			}
		}
		return fmt.Errorf("no confirmation for %s", msg)
	})
	return id
}

func (r *botRig) expectMuted(want bool) {
	r.t.Helper()
	if m, err := r.a.member(r.home, r.member); err != nil || m.Muted != want || m.Role != adapterv1.MemberRoleMember {
		r.t.Fatalf("member = %+v, want muted=%t with unchanged role: %v", m, want, err)
	}
}

func TestE2EBotGrantOneOffApproval(t *testing.T) {
	r := newBotRig(t)
	mute := []string{"member.mute"}
	r.a.ref.SetBuiltinBotFunctions(mute, mute, mute)
	grant := r.ask(mute...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, nil)
	r.card(r.b, grant, adapterv1.CardApproved)
	g := r.granted(mute...).Granted[0]
	if g.Delegated || !g.RoomGranted || g.Scope != protocol.GrantScopeRoom {
		t.Fatalf("default grant = %+v", g)
	}
	req := r.memberRequest()
	bad := req
	bad.RequestApproval = false
	r.submitCall(bad, http.StatusForbidden)
	bad = req
	bad.Revision = "old"
	r.submitCall(bad, http.StatusConflict)
	declined := r.submitCall(req, http.StatusOK)
	c := r.card(r.a, declined.CardID, "")
	if declined.Approver == "" || c.Answerers.SiteAdmin != r.a.addr || !slices.Equal(c.Answerers.Users, []string{r.a.user(r.owner)}) {
		t.Fatalf("approval card = %+v / %+v", declined, c)
	}
	r.answer(r.b, "spammer", declined.CardID, adapterv1.CardApprove, nil)
	r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "自己不能批准"})
	r.answer(r.a, r.owner, declined.CardID, adapterv1.CardReject, nil)
	r.card(r.b, declined.CardID, adapterv1.CardRejected)
	r.expectMuted(false)

	pending := r.submitCall(req, http.StatusOK)
	decision := app.BotCallDecision{ID: pending.ID, Action: adapterv1.CardApprove, Values: map[string]json.RawMessage{"minutes": json.RawMessage("60")}}
	if code := r.a.local(http.MethodPost, app.PathBotCallDecide, decision, nil); code != http.StatusBadRequest {
		t.Fatalf("changed approval parameters accepted: %d", code)
	}
	r.answer(r.a, r.owner, pending.CardID, adapterv1.CardApprove, nil)
	personal := r.confirmationFor(req.MessageID)
	r.expectMuted(false)
	decision.Values = nil
	if code := r.a.local(http.MethodPost, app.PathBotCallDecide, decision, nil); code != http.StatusNotFound {
		t.Fatalf("admin could substitute for speaker: %d", code)
	}
	r.answer(r.b, "spammer", personal, adapterv1.CardApprove, nil)
	r.card(r.b, personal, adapterv1.CardDone)
	r.card(r.a, pending.CardID, adapterv1.CardDone)
	r.expectMuted(true)
	req.ID = pending.ID
	if st := r.submitCall(req, http.StatusOK); st.Status != "done" || st.CardID != pending.CardID || st.Approver != "" {
		t.Fatalf("idempotent query = %+v", st)
	}
	if r.granted(mute...).Granted[0].Delegated {
		t.Fatal("one-off approval persisted delegation")
	}
}

func TestE2EBotGrantDelegatedAdministrator(t *testing.T) {
	r := newBotRig(t)
	mute := []string{"member.mute"}
	r.a.ref.SetBuiltinBotFunctions(mute, nil, mute)
	grant := r.ask(mute...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, map[string]any{"delegate.member.mute": true})
	r.card(r.b, grant, adapterv1.CardApproved)
	if !r.granted(mute...).Granted[0].Delegated {
		t.Fatal("explicit delegation missing")
	}
	req := r.memberRequest()
	r.submitCall(req, http.StatusForbidden)
	req.OperatorLocalUserID = "spammer"
	r.submitCall(req, http.StatusForbidden)
	if err := r.b.ref.SetSiteAdmin("spammer", true); err != nil {
		t.Fatal(err)
	}
	bad := req
	bad.MessageID = r.told("@莫芙 禁言")
	r.submitCall(bad, http.StatusForbidden)
	bad = req
	bad.Arguments, _ = json.Marshal(map[string]any{"target": r.a.user(r.owner), "muted": true})
	r.submitCall(bad, http.StatusForbidden)
	st := r.submitCall(req, http.StatusOK)
	c := r.card(r.b, st.CardID, "")
	if st.Approver != "" || !c.RequireOriginAdmin || c.Answerers.SiteAdmin != "" || !slices.Equal(c.Answerers.Users, []string{r.member}) {
		t.Fatalf("delegation card = %+v", c)
	}
	r.expectMuted(false)
	if err := r.b.ref.SetSiteAdmin("spammer", false); err != nil {
		t.Fatal(err)
	}
	r.answer(r.b, "spammer", st.CardID, adapterv1.CardApprove, nil)
	r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "已不是站长"})
	r.expectMuted(false)
	if err := r.b.ref.SetSiteAdmin("spammer", true); err != nil {
		t.Fatal(err)
	}
	st = r.submitCall(req, http.StatusOK)
	r.answer(r.b, "spammer", st.CardID, adapterv1.CardApprove, nil)
	r.card(r.b, st.CardID, adapterv1.CardDone)
	r.expectMuted(true)
}

func TestE2EBotGrantRequestRedactedWhileConfirming(t *testing.T) {
	r := newBotRig(t)
	mute := []string{"member.mute"}
	r.a.ref.SetBuiltinBotFunctions(mute, mute, nil)
	grant := r.ask(mute...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, nil)
	r.card(r.b, grant, adapterv1.CardApproved)

	// 同一句话的两项操作分别等审批和等本人确认。另一句话不受影响。
	req := r.memberRequest()
	waiting := r.submitCall(req, http.StatusOK)
	approved := r.submitCall(req, http.StatusOK)
	r.answer(r.a, r.owner, approved.CardID, adapterv1.CardApprove, nil)
	personal := r.confirmationFor(req.MessageID)
	other := r.memberRequest()
	kept := r.submitCall(other, http.StatusOK)
	if err := r.b.ref.LocalRedactMessage(r.mirror, "spammer", req.MessageID, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{waiting.CardID, approved.CardID, personal} {
		r.card(r.a, id, adapterv1.CardWithdrawn)
		r.card(r.b, id, adapterv1.CardWithdrawn)
	}
	req.ID = approved.ID
	if got := r.submitCall(req, http.StatusOK); got.Status != string(adapterv1.CardWithdrawn) {
		t.Fatalf("withdrawn request = %+v", got)
	}
	r.expectMuted(false)
	r.answer(r.a, r.owner, kept.CardID, adapterv1.CardApprove, nil)
	r.answer(r.b, "spammer", r.confirmationFor(other.MessageID), adapterv1.CardApprove, nil)
	r.card(r.a, kept.CardID, adapterv1.CardDone)
	r.expectMuted(true)
}

func TestE2EBotGrantRemovedWhileConfirming(t *testing.T) {
	r := newBotRig(t)
	mute := []string{"member.mute"}
	r.a.ref.SetBuiltinBotFunctions(mute, mute, nil)
	grant := r.ask(mute...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, nil)
	r.card(r.b, grant, adapterv1.CardApproved)
	req := r.memberRequest()
	st := r.submitCall(req, http.StatusOK)
	r.answer(r.a, r.owner, st.CardID, adapterv1.CardApprove, nil)
	personal := r.confirmationFor(req.MessageID)
	if code := r.cardAction(r.a, app.PathCardRevoke, grant, r.owner); code != http.StatusNoContent {
		t.Fatalf("revoke = %d", code)
	}
	grant = r.ask(mute...)
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, nil)
	r.card(r.b, grant, adapterv1.CardApproved)
	r.answer(r.b, "spammer", personal, adapterv1.CardApprove, nil)
	r.card(r.a, st.CardID, adapterv1.CardWithdrawn)
	r.card(r.b, personal, adapterv1.CardWithdrawn)
	r.expectMuted(false)
	r.a.ref.SetBuiltinBotFunctions(mute, nil, nil)
	r.granted()
	r.submitCall(req, http.StatusConflict)
	r.a.ref.SetBuiltinBotFunctions(nil, nil, nil)
	if state := r.granted(); state.Functions == nil || len(state.Functions) != 0 {
		t.Fatalf("host opted out: %+v", state)
	}
	if code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{LocalRoomID: r.mirror, All: true}); code != http.StatusBadRequest {
		t.Fatalf("accepted empty application: %d", code)
	}
}
