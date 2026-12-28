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
	// 两站各自同步成员，都看到以后才能在任意一站以成员身份操作。
	for _, u := range []string{r.bot, r.member} {
		a.activeMember(r.home, u)
		b.activeMember(r.mirror, u)
	}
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

// card 等卡片出现在 n 站的房间里且状态符合要求，返回站点保存的内容；want 为空表示尚未答复。
func (r *botRig) card(n *node, id string, want adapterv1.CardStatus) adapterv1.CardState {
	r.t.Helper()
	room := r.home
	if n == r.b {
		room = r.mirror
	}
	var got adapterv1.CardState
	eventually(r.t, fmt.Sprintf("card %s on %s", want, n.name), func() error {
		items, err := n.allRecords(room)
		if err != nil {
			return err
		}
		m, ok := findByFedID(items, id)
		if !ok || m.EventType != adapterv1.EventExtCardCreate || m.SenderFederationID != r.bot {
			return fmt.Errorf("record = %+v", m)
		}
		got = adapterv1.CardState{}
		if err := json.Unmarshal(m.Content, &got); err != nil {
			return err
		}
		if want == "" && got.Result != nil || want != "" && (got.Result == nil || got.Result.Status != want) {
			return fmt.Errorf("result = %+v", got.Result)
		}
		return nil
	})
	return got
}

func (r *botRig) answer(n *node, user, card, action string, values map[string]any) {
	r.t.Helper()
	room := r.home
	if n == r.b {
		room = r.mirror
	}
	r.card(n, card, "")
	if err := n.ref.LocalAnswerCard(room, user, card, action, values); err != nil {
		r.t.Fatal(err)
	}
}

// call 让机器人执行一项功能；id 为空表示新的执行。
func (r *botRig) call(id, function string, args any, message string) (int, protocol.CallState, adapterv1.ErrorDetail) {
	r.t.Helper()
	raw, _ := json.Marshal(args)
	var out struct {
		protocol.CallState
		Error adapterv1.ErrorDetail `json:"error"`
	}
	code := r.b.local(http.MethodPost, strings.Replace(app.PathBotCalls, "{local_room_id}", url.PathEscape(r.mirror), 1),
		federation.PeerCall{ActorLocalUserID: helperBot, ID: id, Function: function, Arguments: raw, MessageID: message}, &out)
	return code, out.CallState, out.Error
}

func (r *botRig) done(function string, args any, message string) {
	r.t.Helper()
	if code, st, e := r.call("", function, args, message); code != http.StatusOK || st.Status != string(adapterv1.CardDone) || st.CardID != "" {
		r.t.Fatalf("%s = %d %+v %+v", function, code, st, e)
	}
}

func (r *botRig) proposed(function string, args any, message string) protocol.CallState {
	r.t.Helper()
	code, st, e := r.call("", function, args, message)
	if code != http.StatusOK || st.Status != string(adapterv1.CardPending) || st.CardID == "" || st.ID == "" {
		r.t.Fatalf("%s = %d %+v %+v", function, code, st, e)
	}
	return st
}

func (r *botRig) denied(what, function string, args any, message string) {
	r.t.Helper()
	if code, st, e := r.call("", function, args, message); code != http.StatusForbidden || e.Code != protocol.CodePermissionDenied {
		r.t.Fatalf("%s = %d %+v %+v, want PERMISSION_DENIED", what, code, st, e)
	}
}

func (r *botRig) grants(method, query string, body any) (int, protocol.GrantState) {
	r.t.Helper()
	var out protocol.GrantState
	code := r.b.local(method, strings.Replace(app.PathPeerGrants, "{local_user_id}", helperBot, 1)+query, body, &out)
	return code, out
}

// ask 申请只用于这个房间的功能，返回卡片 ID。
func (r *botRig) ask(functions ...string) string {
	r.t.Helper()
	code, st := r.grants(http.MethodPut, "", federation.PeerGrantRequest{
		LocalRoomID: r.mirror, Functions: functions, Reason: "帮忙管广告", RequestedByLocalUserID: "spammer",
	})
	if code != http.StatusOK || st.Request == nil || st.Request.Status != protocol.GrantPending || st.Request.CardID == "" || st.Request.RequestedBy != r.member {
		r.t.Fatalf("request = %d %+v", code, st)
	}
	return st.Request.CardID
}

func (r *botRig) granted(want ...string) protocol.GrantState {
	r.t.Helper()
	code, st := r.grants(http.MethodGet, "?local_room_id="+url.QueryEscape(r.mirror), nil)
	got := []string{}
	for _, g := range st.Granted {
		got = append(got, g.Name)
	}
	if code != http.StatusOK || !slices.Equal(got, append([]string{}, want...)) {
		r.t.Fatalf("granted = %d %+v, want %v", code, st, want)
	}
	return st
}

func (r *botRig) cardAction(n *node, path, card, actor string) int {
	r.t.Helper()
	return n.local(http.MethodPost, strings.Replace(path, "{card_id}", url.PathEscape(card), 1), app.CardActor{ActorLocalUserID: actor}, nil)
}

// told 让 A 站的群主对着机器人说一句话。
func (r *botRig) told(body string) string {
	r.t.Helper()
	return r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: body, Mentions: &adapterv1.Mentions{Users: []string{r.bot}}})
}

// TestE2EBotGrantByCard 验证机器人用卡片向群主申请、群主答复后执行群管理操作，
// 会影响成员的操作每次由叫它的人在卡片上确认，权限可以随时收回。
func TestE2EBotGrantByCard(t *testing.T) {
	r := newBotRig(t)
	spam := r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "广告"})
	redact := adapterv1.MessageRedactPayload{TargetFederationID: spam}
	early := r.told("@莫芙 撤回那条广告")
	r.denied("acting without a grant", "message.redact", redact, early)

	grant := r.ask("message.redact", "member.kick", "room.pins")
	for _, n := range []*node{r.a, r.b} { // 机器人自己的站点也能看到卡片。
		c := r.card(n, grant, "")
		if c.Kind != adapterv1.CardKindGrant || c.RequestedBy != r.member || !slices.Equal(c.Answerers.Users, []string{r.a.user(r.owner)}) || c.Answerers.SiteAdmin != r.a.addr {
			t.Fatalf("grant card on %s = %+v", n.name, c)
		}
	}
	// 不是群主的人答复不算数。
	r.answer(r.b, "spammer", grant, adapterv1.CardApprove, nil)
	r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "我同意了"})
	r.granted()
	r.answer(r.a, r.owner, grant, adapterv1.CardApprove, map[string]any{
		adapterv1.CardValueFunctions: []string{"message.redact", "member.kick", "room.pins"}, adapterv1.CardValueDuration: "30d",
	})
	for _, n := range []*node{r.a, r.b} {
		if res := r.card(n, grant, adapterv1.CardApproved).Result; res.AnsweredBy != r.a.user(r.owner) || res.ExpiresAt == nil || time.Until(*res.ExpiresAt) < 29*24*time.Hour {
			t.Fatalf("result on %s = %+v", n.name, res)
		}
	}
	if st := r.granted("member.kick", "message.redact", "room.pins"); st.Request.Status != protocol.GrantApproved || st.Granted[0].ExpiresAt == nil {
		t.Fatalf("state = %+v", st)
	}

	// 撤回消息属于需要确认的操作：发出卡片，只有叫机器人的人确认后才执行，避免误删。
	r.denied("acting on a member's words", "message.redact", redact, spam)
	r.denied("acting on words not addressed to the bot", "message.redact", redact, r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "这条广告真烦"}))
	r.denied("an invented message", "message.redact", redact, "01J0000000000000000000NONE@"+r.a.addr)
	redactCard := r.proposed("message.redact", redact, early)
	r.answer(r.a, r.owner, redactCard.CardID, adapterv1.CardApprove, nil)
	r.card(r.a, redactCard.CardID, adapterv1.CardDone)
	eventually(t, "spam redacted on A", func() error {
		items, err := r.a.allRecords(r.home)
		if m, ok := findByFedID(items, spam); err != nil || !ok || !m.Redacted {
			return fmt.Errorf("record = %+v, %w", m, err)
		}
		return nil
	})
	ann := r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "明天见面"})
	r.done("room.pins", adapterv1.RoomPins{MessageIDs: []string{ann}}, r.told("@莫芙 置顶上一条"))
	eventually(t, "pinned on A", func() error {
		if ids, err := r.a.pins(r.home); err != nil || !slices.Equal(ids, []string{ann}) {
			return fmt.Errorf("pins = %v %w", ids, err)
		}
		return nil
	})
	r.denied("a function outside the grant", "member.mute", map[string]any{"target": r.member, "muted": true}, r.told("@莫芙 禁言他"))

	// 需要确认的操作：发出卡片，只有叫机器人的人能答复。
	kick := map[string]any{"target": r.member, "reason": "发广告"}
	wanted := r.told("@莫芙 把他请出去")
	if code, _, e := r.call("", "member.kick", map[string]any{"target": r.member, "force": true}, wanted); code != http.StatusBadRequest {
		t.Fatalf("undeclared argument = %d %+v", code, e)
	}
	first := r.proposed("member.kick", kick, wanted)
	if code, st, _ := r.call(first.ID, "member.kick", kick, wanted); code != http.StatusOK || st.CardID != first.CardID {
		t.Fatalf("repeated call = %d %+v", code, st)
	}
	if code, _, _ := r.call(first.ID, "member.kick", map[string]any{"target": r.a.user(r.owner)}, wanted); code != http.StatusBadRequest {
		t.Fatalf("changed call = %d", code)
	}
	if c := r.card(r.a, first.CardID, ""); c.Kind != adapterv1.CardKindConfirm || c.RequestedBy != r.a.user(r.owner) || c.ReplyTo != wanted ||
		!slices.Equal(c.Answerers.Users, []string{r.a.user(r.owner)}) || !strings.Contains(c.Title, "Spammer") || c.Actions[0].Style != "danger" {
		t.Fatalf("confirm card = %+v", c)
	}
	r.answer(r.a, r.owner, first.CardID, adapterv1.CardReject, nil)
	r.card(r.b, first.CardID, adapterv1.CardRejected)
	if m, err := r.a.member(r.home, r.member); err != nil || !m.Active {
		t.Fatalf("a rejected kick still happened: %+v %v", m, err)
	}
	second := r.proposed("member.kick", kick, wanted)
	r.answer(r.b, "spammer", second.CardID, adapterv1.CardApprove, nil) // 被处置的人不能替群主答复。
	r.answer(r.a, r.owner, second.CardID, adapterv1.CardApprove, nil)
	r.card(r.a, second.CardID, adapterv1.CardDone)
	eventually(t, "spammer removed on A", func() error {
		if m, err := r.a.member(r.home, r.member); err == nil && m.Active {
			return fmt.Errorf("member = %+v", m)
		}
		return nil
	})
	if code, st, _ := r.call(second.ID, "member.kick", kick, wanted); code != http.StatusOK || st.Status != string(adapterv1.CardDone) {
		t.Fatalf("status = %d %+v", code, st)
	}
	third := r.proposed("member.kick", kick, wanted) // 人已经不在了：执行失败要说清原因。
	r.answer(r.a, r.owner, third.CardID, adapterv1.CardApprove, nil)
	if res := r.card(r.a, third.CardID, adapterv1.CardFailed).Result; res.Note == "" {
		t.Fatalf("failure = %+v", res)
	}

	// 群主自己的站点也能看到做过什么，并随时收回。
	var list app.BotGrantList
	if code := r.a.local(http.MethodGet, app.PathBotGrants, nil, &list); code != http.StatusOK || len(list.Items) != 1 || len(list.Functions) != 5 {
		t.Fatalf("list = %d %+v", code, list)
	}
	got := list.Items[0]
	if got.Bot != r.bot || got.DisplayName != "莫芙" || len(got.Calls) != 5 || got.Calls[0].Function != "member.kick" || got.Calls[0].AskedBy != r.a.user(r.owner) ||
		len(got.Grants) != 1 || len(got.Grants[0].Functions) != 3 || got.Grants[0].Functions[0].DecidedBy != r.a.user(r.owner) || got.Grants[0].RoomName == "" {
		t.Fatalf("bot info = %+v", got)
	}
	last := r.told("@莫芙 取消置顶")
	pending := r.proposed("member.kick", map[string]any{"target": r.bot}, last)
	if code := r.cardAction(r.a, app.PathCardRevoke, grant, "nobody"); code != http.StatusNotFound {
		t.Fatalf("revoke by a stranger = %d", code)
	}
	if code := r.cardAction(r.a, app.PathCardRevoke, grant, r.owner); code != http.StatusNoContent {
		t.Fatalf("revoke = %d", code)
	}
	r.card(r.b, grant, adapterv1.CardRevoked)
	r.granted()
	r.denied("acting after the grant is revoked", "room.pins", adapterv1.RoomPins{MessageIDs: []string{}}, last)
	r.answer(r.a, r.owner, pending.CardID, adapterv1.CardApprove, nil) // 确认时授权已经收回。
	if res := r.card(r.a, pending.CardID, adapterv1.CardWithdrawn).Result; !strings.Contains(res.Note, "权限已收回") {
		t.Fatalf("revoked while confirming = %+v", res)
	}
}

// TestE2EMuteForMinutes 验证申请说明原要求与期限、默认给 7 天，按时长的禁言从确认后才开始计时。
func TestE2EMuteForMinutes(t *testing.T) {
	r := newBotRig(t)
	wanted := r.told("@莫芙 把他禁言一小时")
	until := time.Now().Add(9 * time.Minute).UTC().Truncate(time.Second)
	req := federation.PeerGrantRequest{
		LocalRoomID: r.mirror, Functions: []string{"member.mute"}, Reason: "想把他禁言 1 小时",
		Continue: &protocol.GrantContinue{Until: until, AskedBy: r.a.user(r.owner)},
	}
	for name, change := range map[string]func(*federation.PeerGrantRequest){
		"超过 10 分钟": func(q *federation.PeerGrantRequest) {
			q.Continue = &protocol.GrantContinue{Until: until.Add(time.Hour)}
		},
		"已经过去": func(q *federation.PeerGrantRequest) {
			q.Continue = &protocol.GrantContinue{Until: until.Add(-time.Hour)}
		},
		"一次申请多项": func(q *federation.PeerGrantRequest) { q.Functions = []string{"member.mute", "member.kick"} },
	} {
		bad := req
		change(&bad)
		if code, _ := r.grants(http.MethodPut, "", bad); code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", name, code)
		}
	}
	code, st := r.grants(http.MethodPut, "", req)
	if code != http.StatusOK || st.Request == nil {
		t.Fatalf("request = %d %+v", code, st)
	}
	c := r.card(r.b, st.Request.CardID, "")
	if c.Title != "允许莫芙在本群禁言？" || c.Scope != adapterv1.FunctionScopeRoom || c.Continue == nil || !c.Continue.Until.Equal(until) ||
		c.Continue.AskedBy != r.a.user(r.owner) || !c.Continue.Confirm {
		t.Fatalf("grant card = %+v", c)
	}
	r.answer(r.a, r.owner, st.Request.CardID, adapterv1.CardApprove, nil)
	if res := r.card(r.b, st.Request.CardID, adapterv1.CardApproved).Result; res.At == nil || res.ExpiresAt == nil || time.Until(*res.ExpiresAt).Round(time.Hour) != 7*24*time.Hour {
		t.Fatalf("default duration = %+v", res)
	}

	if code, _, _ := r.call("", "member.mute", map[string]any{"target": r.member, "muted": true, "minutes": 60, "muted_until": until}, wanted); code != http.StatusBadRequest {
		t.Fatalf("minutes with muted_until = %d", code)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if code, _, _ := r.call("", "member.mute", map[string]any{"target": r.member, "muted": true, "muted_until": past}, wanted); code != http.StatusBadRequest {
		t.Fatalf("muted_until in the past = %d", code)
	}
	mute := r.proposed("member.mute", map[string]any{"target": r.member, "muted": true, "minutes": 60, "reason": "发广告"}, wanted)
	if c := r.card(r.b, mute.CardID, ""); c.Title != "禁言「Spammer」1 小时？" || c.Function != "禁言" || c.Subject != "禁言「Spammer」" || c.Actions[0].Text != "禁言 1 小时" {
		t.Fatalf("confirm card = %+v", c)
	}
	time.Sleep(1100 * time.Millisecond)
	confirmed := time.Now().Truncate(time.Second)
	r.answer(r.a, r.owner, mute.CardID, adapterv1.CardApprove, nil)
	res := r.card(r.b, mute.CardID, adapterv1.CardDone).Result
	if res.EffectUntil == nil || res.EffectUntil.Before(confirmed.Add(time.Hour)) || res.Note != "已禁言「Spammer」" {
		t.Fatalf("result = %+v", res)
	}
	if m, err := r.a.member(r.home, r.member); err != nil || !m.Muted || m.MutedUntil == nil || !m.MutedUntil.Equal(*res.EffectUntil) {
		t.Fatalf("member = %+v %v", m, err)
	}
}

// TestE2EBotFunctionsOfSite 验证站点自己登记的功能：只有站长能同意，以确认者的账号执行一次，并采用确认时修改过的参数。
func TestE2EBotFunctionsOfSite(t *testing.T) {
	r := newBotRig(t)
	calls := make(chan adapterv1.BotFunctionCall, 8)
	draft := adapterv1.BotFunction{
		Name: "posts.create", Title: "写草稿", Description: "在本站新建一篇草稿", Risk: adapterv1.FunctionRiskConfirm,
		Scope: adapterv1.FunctionScopeSite, Ask: adapterv1.FunctionAskLocalUser,
		Parameters: &adapterv1.ParameterSchema{Type: "object", Required: []string{"title"}, Properties: map[string]adapterv1.ParameterSchema{
			"title":  {Type: "string", Title: "标题", MaxLength: 40, Editable: true},
			"pinned": {Type: "boolean", Title: "置顶"},
		}},
	}
	r.a.ref.AddBotFunction(draft, refsite.BotFunctionHandler{
		Preview: func(adapterv1.BotFunctionCall) (adapterv1.BotFunctionPreview, error) {
			return adapterv1.BotFunctionPreview{Title: "写一篇草稿？", Approve: "写吧"}, nil
		},
		Execute: func(c adapterv1.BotFunctionCall) adapterv1.BotFunctionResult {
			calls <- c
			return adapterv1.BotFunctionResult{Status: adapterv1.CardDone, Note: "草稿写好了"}
		},
	})
	if err := r.a.ref.AddLocalUser("reader", "读者"); err != nil {
		t.Fatal(err)
	}
	if err := r.a.ref.LocalJoinRoom(r.home, "reader", "reader", adapterv1.MemberRoleMember); err != nil {
		t.Fatal(err)
	}

	code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{LocalRoomID: r.mirror, Functions: []string{"posts.create"}})
	if code != http.StatusBadRequest {
		t.Fatalf("a site function for one room = %d", code)
	}
	code, st := r.grants(http.MethodPut, "", federation.PeerGrantRequest{LocalRoomID: r.mirror, Scope: protocol.GrantScopeSite, All: true})
	if code != http.StatusOK || len(st.Request.Functions) != 6 || st.Request.Scope != protocol.GrantScopeSite {
		t.Fatalf("request = %d %+v", code, st)
	}
	card := st.Request.CardID
	if c := r.card(r.a, card, ""); len(c.Answerers.Users) != 0 || c.Answerers.SiteAdmin != r.a.addr {
		t.Fatalf("answerers = %+v", c.Answerers)
	}
	r.answer(r.a, r.owner, card, adapterv1.CardApprove, nil) // 群主不是站长，不能给全站权限。
	r.say(r.a, r.owner, adapterv1.TextMessageContent{Body: "我同意了"})
	r.granted()
	if err := r.a.ref.SetSiteAdmin(r.owner, true); err != nil {
		t.Fatal(err)
	}
	r.answer(r.a, r.owner, card, adapterv1.CardApprove, map[string]any{adapterv1.CardValueFunctions: []string{"posts.create"}})
	r.card(r.b, card, adapterv1.CardApproved)
	r.granted("posts.create")

	// 对方站点的人在这里没有账号，不能叫它做。
	args := map[string]any{"title": "广告", "pinned": true}
	r.denied("a remote member asking for a site function", "posts.create", args,
		r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "写一篇", Mentions: &adapterv1.Mentions{Users: []string{r.bot}}}))
	asked := r.say(r.a, "reader", adapterv1.TextMessageContent{Body: "@莫芙 写一篇周报", Mentions: &adapterv1.Mentions{Users: []string{r.bot}}})
	p := r.proposed("posts.create", map[string]any{"title": "周报", "pinned": true}, asked)
	c := r.card(r.a, p.CardID, "")
	if c.Title != "写一篇草稿？" || c.Actions[0].Text != "写吧" || len(c.Blocks) != 2 || c.Blocks[0].Items[0] != (adapterv1.CardField{Label: "置顶", Value: "是"}) || c.Blocks[1].Type != adapterv1.CardBlockInput {
		t.Fatalf("card = %+v", c)
	}
	r.answer(r.a, "reader", p.CardID, adapterv1.CardApprove, map[string]any{"title": "第 52 周周报"})
	if res := r.card(r.b, p.CardID, adapterv1.CardDone).Result; res.Note != "草稿写好了" || res.AnsweredBy != r.a.user("reader") {
		t.Fatalf("result = %+v", res)
	}
	call := <-calls
	var got struct {
		Title  string `json:"title"`
		Pinned bool   `json:"pinned"`
	}
	if err := json.Unmarshal(call.Arguments, &got); err != nil || got.Title != "第 52 周周报" || !got.Pinned ||
		call.CallID != p.ID || call.ActorLocalUserID != "reader" || call.BotFederationID != r.bot || call.LocalRoomID != r.home || len(calls) != 0 {
		t.Fatalf("executed call = %+v, %d more", call, len(calls))
	}

	// 功能改了参数后，原来的同意不再算数。
	draft.Parameters.Properties["public"] = adapterv1.ParameterSchema{Type: "boolean", Title: "公开"}
	r.a.ref.AddBotFunction(draft, refsite.BotFunctionHandler{})
	r.granted()
}

// TestE2EBotGrantLimits 验证撤回的话、过大的范围与身份冒用都不能换来权限。
func TestE2EBotGrantLimits(t *testing.T) {
	r := newBotRig(t)
	r.answer(r.a, r.owner, r.ask("room.pins"), adapterv1.CardReject, nil)
	eventually(t, "rejected", func() error {
		if st := r.granted(); st.Request.Status != protocol.GrantRejected {
			return fmt.Errorf("request = %+v", st.Request)
		}
		return nil
	})
	if code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{LocalRoomID: r.mirror, Functions: []string{"room.pins"}}); code != http.StatusTooManyRequests {
		t.Fatalf("asking again right after a rejection = %d", code)
	}
	if code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{Peer: r.a.addr, Functions: []string{"site.delete"}}); code != http.StatusBadRequest {
		t.Fatalf("unknown function = %d", code)
	}

	// 新的申请取代没答复的旧申请；发起人可以撤回，别人不行。
	site := federation.PeerGrantRequest{LocalRoomID: r.mirror, Scope: protocol.GrantScopeSite, All: true, RequestedByLocalUserID: "spammer"}
	_, old := r.grants(http.MethodPut, "", site)
	_, st := r.grants(http.MethodPut, "", site)
	r.card(r.b, old.Request.CardID, adapterv1.CardWithdrawn)
	r.card(r.b, st.Request.CardID, "")
	if err := r.b.ref.AddLocalUser("other", "Other"); err != nil {
		t.Fatal(err)
	}
	if code := r.cardAction(r.b, app.PathCardWithdraw, st.Request.CardID, "other"); code != http.StatusForbidden {
		t.Fatalf("withdraw by another user = %d", code)
	}
	if code := r.cardAction(r.b, app.PathCardWithdraw, st.Request.CardID, "spammer"); code != http.StatusNoContent {
		t.Fatalf("withdraw = %d", code)
	}
	r.card(r.a, st.Request.CardID, adapterv1.CardWithdrawn)

	// 不经过聊天室的申请没有卡片，只出现在授权页面。
	code, st := r.grants(http.MethodPut, "", federation.PeerGrantRequest{Peer: r.a.addr, All: true})
	if code != http.StatusOK || st.Request == nil || st.Request.CardID != "" {
		t.Fatalf("site-wide request = %d %+v", code, st)
	}
	if code, st = r.grants(http.MethodDelete, "?peer="+url.QueryEscape(r.a.addr), nil); code != http.StatusOK || st.Request.Status != protocol.GrantWithdrawn {
		t.Fatalf("withdraw = %d %+v", code, st)
	}
	names := []string{"member.kick", "member.mute", "message.redact", "room.pins", "room.update"}
	if code := r.a.local(http.MethodPut, app.PathBotGrants, app.BotGrantRequest{Bot: r.bot, Functions: names, Duration: "7d"}, nil); code != http.StatusOK {
		t.Fatalf("grant all = %d", code)
	}
	r.granted(names...)

	// 说完又撤回的话不算数。
	asked := r.told("@莫芙 取消置顶")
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
	unpin := adapterv1.RoomPins{MessageIDs: []string{}}
	r.denied("acting on a message taken back", "room.pins", unpin, asked)

	// 对端管理员在获授权后可以提出常规群管，但绝不能处置群主。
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
	order := r.say(r.b, "spammer", adapterv1.TextMessageContent{Body: "@莫芙 把群主请出去", Mentions: &adapterv1.Mentions{Users: []string{r.bot}}})
	r.denied("admin kicking room owner", "member.kick", map[string]any{"target": r.a.user(r.owner)}, order)

	// 同一句话不能无限沿用。
	mute := map[string]any{"target": r.member, "muted": true}
	loud := r.told("@莫芙 禁言他")
	var last protocol.CallState
	for range 5 {
		last = r.proposed("member.mute", mute, loud)
	}
	r.denied("a sixth card for one message", "member.mute", mute, loud)
	r.card(r.a, last.CardID, "")
	if err := r.b.ref.LocalLeaveRoom(r.mirror, helperBot); err != nil { // 机器人离开后，没答复的卡片都作废。
		t.Fatal(err)
	}
	r.card(r.a, last.CardID, adapterv1.CardWithdrawn)
	if code, errCode, _ := r.b.joinRoom(helperBot, r.fedRoom); code != http.StatusOK {
		t.Fatalf("rejoin = %d %s", code, errCode)
	}

	// 直接调用对端接口也只能谈论自己的机器人，不能伪造卡片。
	client, _ := r.b.peerClient(t)
	_, err := client.BotGrants(context.Background(), r.a.addr, r.a.user(r.owner), "")
	wantCode(t, "asking about another server's user", err, protocol.CodePermissionDenied)
	_, err = client.RequestBotGrants(context.Background(), r.a.addr, r.member, protocol.GrantRequest{Scope: protocol.GrantScopeRoom, Room: r.fedRoom, All: true})
	wantCode(t, "asking for a person", err, protocol.CodeSenderNotMember)

	// 屏蔽机器人后授权形同虚设。
	pin := r.told("@莫芙 清空置顶")
	if code := r.a.local(http.MethodPost, app.PathBlocks, app.BlockRequest{Kind: store.BlockKindUser, Target: r.bot}, nil); code >= 300 {
		t.Fatalf("block = %d", code)
	}
	r.denied("a blocked bot", "room.pins", unpin, pin)
}

// TestE2EBotGrantManagePage 验证授权页面只能用一次性链接登录，登录后可以答复与收回。
func TestE2EBotGrantManagePage(t *testing.T) {
	r := newBotRig(t)
	if code, _ := r.grants(http.MethodPut, "", federation.PeerGrantRequest{Peer: r.a.addr, Functions: []string{"member.kick", "room.pins"}, Reason: "帮忙"}); code != http.StatusOK {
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
	for _, name := range []string{"", "kizuna-card.js", "manage.js", "manage.css"} {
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
	decision := app.BotGrantDecision{Bot: r.bot, Action: adapterv1.CardApprove, Values: map[string]json.RawMessage{adapterv1.CardValueFunctions: json.RawMessage(`["room.pins"]`)}}
	if code, _ := call(http.MethodPost, "api/decide", decision, false); code != http.StatusForbidden {
		t.Fatalf("cross-site decision = %d", code)
	}
	if code, body := call(http.MethodPost, "api/decide", decision, true); code != http.StatusOK {
		t.Fatalf("decision = %d %s", code, body)
	}
	r.granted("room.pins")
	if code, _ := call(http.MethodPost, "api/decide", decision, true); code != http.StatusNotFound {
		t.Fatalf("deciding twice = %d", code)
	}
	// 站长可以在页面上代为答复房间操作，结果同样公布在房间里，但不写是谁答复的。
	if code, _ := call(http.MethodPut, "api/bots", app.BotGrantRequest{Bot: r.bot, Functions: []string{"member.mute"}}, true); code != http.StatusOK {
		t.Fatalf("grant = %d", code)
	}
	p := r.proposed("member.mute", map[string]any{"target": r.member, "muted": true}, r.told("@莫芙 禁言他"))
	if _, body := call(http.MethodGet, "api/bots", nil, true); !strings.Contains(body, p.ID) {
		t.Fatalf("pending call is not listed: %s", body)
	}
	if code, body := call(http.MethodPost, "api/calls/decide", app.BotCallDecision{ID: p.ID, Action: adapterv1.CardApprove}, true); code != http.StatusOK {
		t.Fatalf("decide call = %d %s", code, body)
	}
	if res := r.card(r.b, p.CardID, adapterv1.CardDone).Result; res.AnsweredBy != "" {
		t.Fatalf("result = %+v", res)
	}
	if code, _ := call(http.MethodPut, "api/bots", app.BotGrantRequest{Bot: r.bot}, true); code != http.StatusOK {
		t.Fatalf("revoke = %d", code)
	}
	r.granted()
}
