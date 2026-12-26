package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const helperBot = "helper-bot"

type botRig struct {
	t                    *testing.T
	a, b                 *node
	home, mirror, owner  string
	fedRoom, bot, member string // member 是 B 站的普通成员。
	n                    int
}

// newBotRig 搭好 A 站的公开群，B 站的机器人与一名普通成员已经加入。
func newBotRig(t *testing.T) *botRig {
	t.Helper()
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	startNodes(t, a, b)
	r := &botRig{t: t, a: a, b: b, home: refsite.DefaultRoomID, owner: refsite.DefaultLocalUserID, bot: b.user(helperBot), member: b.user("spammer")}
	r.fedRoom = a.federate()
	a.setAccess(r.home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, BotAdmission: true})
	if err := b.ref.AddLocalBot(helperBot, "莫芙"); err != nil {
		t.Fatal(err)
	}
	if err := b.ref.AddLocalUser("spammer", "Spammer"); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{helperBot, "spammer"} {
		code, errCode, joined := b.joinRoom(u, r.fedRoom)
		if code != http.StatusOK || joined.LocalRoomID == "" {
			t.Fatalf("%s join = %d %s", u, code, errCode)
		}
		r.mirror = joined.LocalRoomID
	}
	a.activeMember(r.home, r.bot)
	a.activeMember(r.home, r.member)
	return r
}

// say 让 user 在 n 站发一条消息，等它到达另一站后返回联邦 ID。
func (r *botRig) say(n *node, user string, c adapterv1.TextMessageContent) string {
	r.t.Helper()
	r.n++
	room, other, otherRoom := r.home, r.b, r.mirror
	if n == r.b {
		room, other, otherRoom = r.mirror, r.a, r.home
	}
	txn := fmt.Sprintf("grant-%d", r.n)
	raw, _ := json.Marshal(c)
	if _, err := n.ref.LocalSendRichMessage(room, user, txn, adapterv1.EventMessageText, raw, c.Body, c.ReplyTo); err != nil {
		r.t.Fatal(err)
	}
	var id string
	eventually(r.t, "message "+c.Body, func() error {
		msgs, err := n.messages(room)
		if err != nil {
			return err
		}
		if i := slices.IndexFunc(msgs, func(m msg) bool { return m.TxnID == txn && m.ID != "" }); i >= 0 {
			id = msgs[i].ID
		}
		seen, err := other.messages(otherRoom)
		if err != nil || id == "" || !slices.ContainsFunc(seen, func(m msg) bool { return m.ID == id }) {
			return fmt.Errorf("not delivered (id %q): %w", id, err)
		}
		return nil
	})
	return id
}

func (r *botRig) act(eventType string, payload any, message, proposal string) (int, adapterv1.ErrorDetail) {
	r.t.Helper()
	raw, _ := json.Marshal(payload)
	var out struct {
		federation.BotActionResult
		Error adapterv1.ErrorDetail `json:"error"`
	}
	code := r.b.local(http.MethodPost, strings.Replace(app.PathBotActions, "{local_room_id}", url.PathEscape(r.mirror), 1), federation.BotAction{
		ActorLocalUserID: helperBot, EventType: eventType, Payload: raw, FallbackText: "莫芙执行了 " + eventType,
		Authority: protocol.Authority{MessageID: message, ProposalID: proposal},
	}, &out)
	if code == http.StatusOK && (out.EventID == "" || out.Seq == 0) {
		r.t.Fatalf("result = %+v", out)
	}
	return code, out.Error
}

func (r *botRig) denied(what, eventType string, payload any, message, proposal string) {
	r.t.Helper()
	if code, e := r.act(eventType, payload, message, proposal); code != http.StatusForbidden || e.Code != protocol.CodePermissionDenied {
		r.t.Fatalf("%s = %d %+v, want PERMISSION_DENIED", what, code, e)
	}
}

func (r *botRig) grants(method, query string, body any) (int, protocol.GrantState) {
	r.t.Helper()
	var out protocol.GrantState
	code := r.b.local(method, strings.Replace(app.PathPeerGrants, "{local_user_id}", helperBot, 1)+query, body, &out)
	return code, out
}

func (r *botRig) ask(functions ...string) protocol.GrantState {
	r.t.Helper()
	code, st := r.grants(http.MethodPut, "", federation.PeerGrantRequest{LocalRoomID: r.mirror, Functions: functions, Reason: "帮忙管广告"})
	if code != http.StatusOK || st.Request == nil || st.Request.Status != protocol.GrantPending || !strings.HasPrefix(st.Request.ApproveText, "同意 ") {
		r.t.Fatalf("request = %d %+v", code, st)
	}
	return st
}

func (r *botRig) granted(want ...string) protocol.GrantState {
	r.t.Helper()
	code, st := r.grants(http.MethodGet, "?local_room_id="+url.QueryEscape(r.mirror), nil)
	if code != http.StatusOK || !slices.Equal(st.Granted, append([]string{}, want...)) {
		r.t.Fatalf("granted = %d %+v, want %v", code, st, want)
	}
	return st
}

// TestE2EBotGrantByReplyAndAct 验证机器人向群主申请、群主在房间里答复后，
// 机器人在管理员开口且确认后才能执行，站点 A 不需要做任何事。
func TestE2EBotGrantByReplyAndAct(t *testing.T) {
	r := newBotRig(t)
	spam := r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "广告"})
	call := func(body string) string {
		return r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: body, Mentions: &adapterv1.Mentions{Users: []string{r.bot}}})
	}
	redact := adapterv1.MessageRedactPayload{TargetFederationID: spam}
	early := call("@莫芙 撤回那条广告")
	r.denied("acting without a grant", adapterv1.EventMessageRedact, redact, early, "")

	st := r.ask(protocol.GrantRedact, protocol.GrantKick, protocol.GrantPins)
	r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: st.Request.ApproveText}) // 不是群主，不算数。
	r.granted()
	r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: st.Request.ApproveText})
	if st = r.granted(protocol.GrantKick, protocol.GrantRedact, protocol.GrantPins); st.Request.Status != protocol.GrantApproved || st.Request.ApproveText != "" {
		t.Fatalf("answered request = %+v", st.Request)
	}

	// 不需要确认的操作：管理员对着机器人说过就行，别人说的、没对着它说的都不行。
	r.denied("acting on a member's words", adapterv1.EventMessageRedact, redact, spam, "")
	aside := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "这条广告真烦"})
	r.denied("acting on words not addressed to the bot", adapterv1.EventMessageRedact, redact, aside, "")
	r.denied("an invented message", adapterv1.EventMessageRedact, redact, "01J0000000000000000000NONE@"+r.a.addr, "")
	if code, e := r.act(adapterv1.EventMessageRedact, redact, early, ""); code != http.StatusOK {
		t.Fatalf("redact = %d %+v", code, e)
	}
	eventually(t, "spam redacted on A", func() error {
		items, err := r.a.allRecords(r.home)
		if err != nil {
			return err
		}
		if m, ok := findByFedID(items, spam); !ok || !m.Redacted {
			return fmt.Errorf("record = %+v", m)
		}
		return nil
	})
	ann := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "明天见面"})
	if code, e := r.act(adapterv1.EventRoomPins, adapterv1.RoomPins{MessageIDs: []string{ann}}, call("@莫芙 置顶上一条"), ""); code != http.StatusOK {
		t.Fatalf("pin = %d %+v", code, e)
	}
	eventually(t, "pinned on A", func() error {
		if ids, err := r.a.pins(r.home); err != nil || !slices.Equal(ids, []string{ann}) {
			return fmt.Errorf("pins = %v %w", ids, err)
		}
		return nil
	})

	// 没申请过的操作不能做。
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	mute := adapterv1.GovernanceMemberPayload{TargetFederationID: r.member, Muted: true, MutedUntil: &until}
	r.denied("an action outside the grant", adapterv1.EventMemberMute, mute, call("@莫芙 禁言他"), "")

	// 需要确认的操作：提议 → 管理员原样回复确认语 → 执行一次。
	kick := adapterv1.GovernanceMemberPayload{TargetFederationID: r.member, Reason: "发广告"}
	raw, _ := json.Marshal(kick)
	wanted := call("@莫芙 把他请出去")
	propose := func(accept string) string {
		return r.say(r.b, helperBot, adapterv1.TextMessageContent{
			Body: "要请 Spammer 离开吗？回复「" + accept + "」", ReplyTo: wanted,
			Proposal: &adapterv1.ActionProposal{EventType: adapterv1.EventMemberKick, Payload: raw, Accept: accept},
		})
	}
	proposal := propose("确认 4821")
	r.denied("skipping the confirmation", adapterv1.EventMemberKick, kick, wanted, proposal)
	forged := r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "确认 4821"})
	r.denied("a confirmation by someone else", adapterv1.EventMemberKick, kick, forged, proposal)
	vague := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "先别 确认 4821"})
	r.denied("a message that is not the confirmation", adapterv1.EventMemberKick, kick, vague, proposal)
	yes := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "@莫芙 确认 4821"})
	bare := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "确认"})
	r.denied("a bare confirmation that quotes nothing", adapterv1.EventMemberKick, kick, bare, proposal)
	r.denied("doing something else than proposed", adapterv1.EventMemberKick, adapterv1.GovernanceMemberPayload{TargetFederationID: r.a.user(r.owner)}, yes, proposal)
	r.denied("answering a later proposal", adapterv1.EventMemberKick, kick, yes, propose("确认 4821"))
	if code, e := r.act(adapterv1.EventMemberKick, kick, yes, proposal); code != http.StatusOK {
		t.Fatalf("kick = %d %+v", code, e)
	}
	eventually(t, "spammer removed on A", func() error {
		if m, err := r.a.member(r.home, r.member); err == nil && m.Active {
			return fmt.Errorf("member = %+v", m)
		}
		return nil
	})
	if code, errCode, _ := r.b.joinRoom("spammer", r.fedRoom); code != http.StatusOK {
		t.Fatalf("rejoin = %d %s", code, errCode)
	}
	r.denied("using a confirmation twice", adapterv1.EventMemberKick, kick, yes, proposal)
	again := propose("确认 7305")
	quoted := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "确认", ReplyTo: again})
	if code, e := r.act(adapterv1.EventMemberKick, kick, quoted, again); code != http.StatusOK {
		t.Fatalf("kick confirmed by quoting = %d %+v", code, e)
	}

	// 群主自己的站点也能看到做过什么，并随时收回。
	var list struct {
		Items []federation.BotGrantInfo `json:"items"`
	}
	if code := r.a.local(http.MethodGet, app.PathBotGrants, nil, &list); code != http.StatusOK || len(list.Items) != 1 {
		t.Fatalf("list = %d %+v", code, list)
	}
	got := list.Items[0]
	if got.Bot != r.bot || got.DisplayName != "莫芙" || len(got.Uses) != 4 || got.Uses[0].Function != protocol.GrantKick || got.Uses[0].AskedBy != r.a.user(r.owner) ||
		len(got.Grants) != 1 || got.Grants[0].DecidedBy != r.a.user(r.owner) || got.Grants[0].RoomName == "" {
		t.Fatalf("bot info = %+v", got)
	}
	last := call("@莫芙 取消置顶")
	if code := r.a.local(http.MethodPut, app.PathBotGrants, app.BotGrantRequest{Bot: r.bot, Room: r.fedRoom}, nil); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	r.granted()
	r.denied("acting after the grant is revoked", adapterv1.EventRoomPins, adapterv1.RoomPins{MessageIDs: []string{}}, last, "")
}

// TestE2EBotGrantLimits 验证撤回的话、过大的范围与身份冒用都不能换来权限。
func TestE2EBotGrantLimits(t *testing.T) {
	r := newBotRig(t)
	st := r.ask(protocol.GrantPins)
	r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: st.Request.RejectText})
	if st = r.granted(); st.Request.Status != protocol.GrantRejected {
		t.Fatalf("request = %+v", st.Request)
	}
	if code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{LocalRoomID: r.mirror, Functions: []string{protocol.GrantPins}}); code != http.StatusTooManyRequests {
		t.Fatalf("asking again right after a rejection = %d", code)
	}
	if code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{Peer: r.a.addr, Functions: []string{"site.delete"}}); code != http.StatusBadRequest {
		t.Fatalf("unknown function = %d", code)
	}

	// 向全站申请：只能在授权页面同意，房间里没有答复语。
	code, st := r.grants(http.MethodPut, "", federation.PeerGrantRequest{Peer: r.a.addr, All: true})
	if code != http.StatusOK || st.Request == nil || st.Request.ApproveText != "" {
		t.Fatalf("site-wide request = %d %+v", code, st)
	}
	if code, st = r.grants(http.MethodDelete, "?peer="+url.QueryEscape(r.a.addr), nil); code != http.StatusOK || st.Request.Status != protocol.GrantWithdrawn {
		t.Fatalf("withdraw = %d %+v", code, st)
	}
	if code := r.a.local(http.MethodPut, app.PathBotGrants, app.BotGrantRequest{Bot: r.bot, All: true}, nil); code != http.StatusOK {
		t.Fatalf("grant all = %d", code)
	}
	if st = r.granted(protocol.GrantKick, protocol.GrantMute, protocol.GrantRedact, protocol.GrantPins, protocol.GrantUpdate); !st.All {
		t.Fatalf("state = %+v", st)
	}

	// 说完又撤回的话不算数。
	asked := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "@莫芙 取消置顶", Mentions: &adapterv1.Mentions{Users: []string{r.bot}}})
	if err := r.a.ref.LocalRedactMessage(r.home, r.owner, asked, ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "request taken back", func() error {
		items, err := r.b.allRecords(r.mirror)
		if m, ok := findByFedID(items, asked); !ok || !m.Redacted {
			return fmt.Errorf("record = %+v, %w", m, err)
		}
		return nil
	})
	r.denied("acting on a message taken back", adapterv1.EventRoomPins, adapterv1.RoomPins{MessageIDs: []string{}}, asked, "")

	// 对端站点提拔的“管理员”不能指挥机器人处置成员，即使群主给过他管理员身份。
	if err := r.a.ref.LocalGovernanceAction(r.home, r.owner, adapterv1.EventMemberRole,
		adapterv1.GovernanceMemberPayload{TargetFederationID: r.member, Role: adapterv1.MemberRoleAdmin}, "设为管理员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "remote admin", func() error {
		if m, err := r.b.member(r.mirror, "spammer"); err != nil || m.Role != adapterv1.MemberRoleAdmin {
			return fmt.Errorf("member = %+v, %w", m, err)
		}
		return nil
	})
	kick := adapterv1.GovernanceMemberPayload{TargetFederationID: r.a.user(r.owner)}
	raw, _ := json.Marshal(kick)
	p := r.say(r.b, helperBot, adapterv1.TextMessageContent{Body: "回复「确认 1111」", Proposal: &adapterv1.ActionProposal{EventType: adapterv1.EventMemberKick, Payload: raw, Accept: "确认 1111"}})
	yes := r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "确认 1111"})
	r.denied("moderation ordered from the bot's own site", adapterv1.EventMemberKick, kick, yes, p)

	// 直接调用对端接口也只能谈论自己的机器人。
	client, _ := r.b.peerClient(t)
	_, err := client.BotGrants(context.Background(), r.a.addr, r.a.user(r.owner), "")
	wantCode(t, "asking about another server's user", err, protocol.CodePermissionDenied)
	_, err = client.RequestBotGrants(context.Background(), r.a.addr, r.member, protocol.GrantRequest{Room: r.fedRoom, All: true})
	wantCode(t, "asking for a person", err, protocol.CodeSenderNotMember)

	// 屏蔽机器人后授权形同虚设。
	pin := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "@莫芙 清空置顶", Mentions: &adapterv1.Mentions{Users: []string{r.bot}}})
	if code := r.a.local(http.MethodPost, app.PathBlocks, app.BlockRequest{Kind: store.BlockKindUser, Target: r.bot}, nil); code >= 300 {
		t.Fatalf("block = %d", code)
	}
	r.denied("a blocked bot", adapterv1.EventRoomPins, adapterv1.RoomPins{MessageIDs: []string{}}, pin, "")
}

// TestE2EBotGrantManagePage 验证授权页面只能用一次性链接登录，登录后可以答复与收回。
func TestE2EBotGrantManagePage(t *testing.T) {
	r := newBotRig(t)
	if code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{Peer: r.a.addr, Functions: []string{protocol.GrantKick, protocol.GrantPins}, Reason: "帮忙"}); code != http.StatusOK {
		t.Fatalf("request = %d", code)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	base := "http://" + r.a.addr + app.PathManage
	call := func(method, path string, body any, own bool) (int, string) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, base+path, bytes.NewReader(raw))
		if own {
			req.Header.Set("X-Kizuna-Manage", "1")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}
	for _, name := range []string{"", "manage.js", "manage.css"} {
		if code, _ := call(http.MethodGet, name, nil, false); code != http.StatusOK {
			t.Fatalf("GET %q = %d", name, code)
		}
	}
	if code, body := call(http.MethodGet, "api/bots", nil, true); code != http.StatusUnauthorized || strings.Contains(body, helperBot) {
		t.Fatalf("anonymous list = %d %s", code, body)
	}
	if code, _ := call(http.MethodPost, "api/login", map[string]string{"code": "guess"}, true); code != http.StatusUnauthorized {
		t.Fatalf("guessed code = %d", code)
	}
	var link app.BotGrantsLink
	if code := r.a.local(http.MethodPost, app.PathBotGrantsLink, nil, &link); code != http.StatusOK || !strings.HasPrefix(link.URL, base+"#") {
		t.Fatalf("link = %d %+v", code, link)
	}
	secret := map[string]string{"code": strings.TrimPrefix(link.URL, base+"#")}
	if code, _ := call(http.MethodPost, "api/login", secret, true); code != http.StatusNoContent {
		t.Fatalf("login = %d", code)
	}
	if code, _ := call(http.MethodPost, "api/login", secret, true); code != http.StatusUnauthorized {
		t.Fatalf("reused link = %d", code)
	}
	if code, body := call(http.MethodGet, "api/bots", nil, true); code != http.StatusOK || !strings.Contains(body, r.bot) {
		t.Fatalf("list = %d %s", code, body)
	}
	decision := app.BotGrantDecision{BotGrantRequest: app.BotGrantRequest{Bot: r.bot, Functions: []string{protocol.GrantPins}}, Approve: true}
	if code, _ := call(http.MethodPost, "api/decide", decision, false); code != http.StatusForbidden {
		t.Fatalf("cross-site decision = %d", code)
	}
	if code, body := call(http.MethodPost, "api/decide", decision, true); code != http.StatusOK {
		t.Fatalf("decision = %d %s", code, body)
	}
	r.granted(protocol.GrantPins)
	if code, _ := call(http.MethodPost, "api/decide", decision, true); code != http.StatusNotFound {
		t.Fatalf("deciding twice = %d", code)
	}
	if code, _ := call(http.MethodPut, "api/bots", app.BotGrantRequest{Bot: r.bot}, true); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	r.granted()
}
