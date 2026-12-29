package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	// grantTicketTTL 是权限申请等待答复的时长。
	grantTicketTTL = 14 * 24 * time.Hour
	// grantRejectCooldown 是被拒绝后再次申请前要等待的时长，避免反复打扰站长。
	grantRejectCooldown = 24 * time.Hour
	// maxGrantTickets 是待答复申请的总数上限。
	maxGrantTickets = 200

	// GrantBySite 是经授权页面或本地接口作出决定时记录的决定人。
	GrantBySite = "site"
	// durationAlways 表示授权没有期限。
	durationAlways = "always"
	// durationDefault 是申请卡片上默认选中的期限。
	durationDefault = "7d"
)

// grantDurations 是授权期限的选项，按展示顺序排列；0 表示一直有效。
var grantDurations = []struct {
	id, text string
	d        time.Duration
}{
	{durationDefault, "7 天", 7 * 24 * time.Hour},
	{"30d", "30 天", 30 * 24 * time.Hour},
	{durationAlways, "一直", 0},
}

// grantExpiry 返回从 now 起授权 duration 的到期时间；一直有效时为零值。
func grantExpiry(duration string, now time.Time) (time.Time, bool) {
	for _, o := range grantDurations {
		if o.id == duration {
			if o.d == 0 {
				return time.Time{}, true
			}
			return now.Add(o.d).Truncate(time.Second), true
		}
	}
	return time.Time{}, false
}

func validGrant(g store.Grant, f adapterv1.BotFunction, roomID string, now time.Time) bool {
	return g.Function == f.Name && g.Revision == f.Revision && (g.RoomID == "" || g.RoomID == roomID) &&
		(g.ExpiresAt.IsZero() || now.Before(g.ExpiresAt))
}

// 单群与全站授权可以重叠，委托的期限和范围不能借用另一份授权。
type applicableGrants struct {
	best, delegated, automated, delegatedAutomated *store.Grant
	room                                           bool
}

func selectGrants(grants []store.Grant, f adapterv1.BotFunction, roomID string, now time.Time) applicableGrants {
	var out applicableGrants
	for i := range grants {
		g := &grants[i]
		if !validGrant(*g, f, roomID, now) {
			continue
		}
		if g.RoomID != "" {
			out.room = true
		}
		later := func(prev *store.Grant) bool {
			return prev == nil || (!prev.ExpiresAt.IsZero() && (g.ExpiresAt.IsZero() || g.ExpiresAt.After(prev.ExpiresAt)))
		}
		if later(out.best) {
			out.best = g
		}
		if f.Delegation && g.Delegated && later(out.delegated) {
			out.delegated = g
		}
		if f.Automation && g.Automated && later(out.automated) {
			out.automated = g
		}
		if f.Delegation && g.Delegated && f.Automation && g.Automated && later(out.delegatedAutomated) {
			out.delegatedAutomated = g
		}
	}
	return out
}

// roomText 读取房间日志中的一条文本消息。
func roomText(ctx context.Context, tx store.Tx, roomID, id string) (protocol.Event, adapterv1.TextMessageContent, error) {
	var c adapterv1.TextMessageContent
	missing := protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "message %q is not a text message of this room", id)
	stored, err := tx.GetEventByID(ctx, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (stored.RoomID != roomID || stored.Type != adapterv1.EventMessageText)) {
		return protocol.Event{}, c, missing
	}
	if err != nil {
		return protocol.Event{}, c, err
	}
	ev, err := decodeEvent(stored)
	if err != nil {
		return protocol.Event{}, c, err
	}
	c, ok := decodeContent[adapterv1.TextMessageContent](ev)
	if !ok {
		return protocol.Event{}, c, missing
	}
	return ev, c, nil
}

// addressesBot 判断一条消息是否明确对着机器人说：结构化提及了它，或回复的是它发的消息。
func addressesBot(ctx context.Context, tx store.Tx, roomID string, c adapterv1.TextMessageContent, bot string) (bool, error) {
	if c.Mentions != nil && slices.Contains(c.Mentions.Users, bot) {
		return true, nil
	}
	if c.ReplyTo == "" {
		return false, nil
	}
	target, err := tx.GetEventByID(ctx, c.ReplyTo)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil && target.RoomID == roomID && target.Sender == bot, err
}

// checkGrantRoom 要求 roomID 是本站持有的群房间且机器人在其中，返回该房间。
func (e *Engine) checkGrantRoom(ctx context.Context, tx store.Tx, bot, roomID string) (store.Room, error) {
	room, err := tx.GetRoom(ctx, roomID)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && room.Role != store.RoleOwner):
		return room, e.notOwned(ctx, tx, roomID)
	case err != nil:
		return room, err
	case room.State == store.RoomArchived:
		return room, protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived", roomID)
	case room.Kind == string(adapterv1.RoomKindDirect):
		return room, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "bots cannot be granted functions in direct message rooms")
	}
	m, err := tx.GetMember(ctx, roomID, bot)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return room, err
	}
	if err != nil || !m.Active || !m.IsBot {
		return room, protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "%s is not a bot member of %s", bot, roomID)
	}
	return room, nil
}

// grantState 生成机器人在一个范围内看到的状态；roomID 为空表示全部房间。
func grantState(ctx context.Context, tx store.Tx, functions []adapterv1.BotFunction, bot, roomID string, now time.Time) (protocol.GrantState, error) {
	out := protocol.GrantState{Functions: functions, Granted: []protocol.GrantedFunction{}, CanRelease: true}
	grants, err := tx.ListGrants(ctx, bot)
	if err != nil {
		return out, err
	}
	for _, f := range functions {
		matches := selectGrants(grants, f, roomID, now)
		if g := matches.best; g != nil {
			scope := protocol.GrantScopeSite
			if g.RoomID != "" {
				scope = protocol.GrantScopeRoom
			}
			out.Granted = append(out.Granted, protocol.GrantedFunction{
				Name: f.Name, ExpiresAt: optionalTime(g.ExpiresAt), Scope: scope,
				RoomGranted: matches.room, Delegated: matches.delegated != nil, Automated: matches.automated != nil,
			})
		}
	}
	t, err := tx.GetGrantTicket(ctx, bot, roomID)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Request = &protocol.GrantTicket{
		Status: t.Status, Scope: ticketScope(t), Functions: ticketNames(t), Reason: t.Reason, RequestedBy: t.RequestedBy,
		CardID: t.CardID, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt,
	}
	if t.Status == protocol.GrantPending && !now.Before(t.ExpiresAt) {
		out.Request.Status = protocol.GrantExpired
	}
	return out, nil
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func ticketScope(t store.GrantTicket) string {
	if t.RoomID == "" {
		return protocol.GrantScopeSite
	}
	return protocol.GrantScopeRoom
}

func ticketNames(t store.GrantTicket) []string {
	out := make([]string, 0, len(t.Functions))
	for _, f := range t.Functions {
		out = append(out, f.Name)
	}
	return out
}

// requestedFunctions 把申请展开成具体功能；含不认识的功能或超出范围时返回错误。
func requestedFunctions(functions []adapterv1.BotFunction, req protocol.GrantRequest) ([]adapterv1.BotFunction, *protocol.Error) {
	var out []adapterv1.BotFunction
	fits := func(f adapterv1.BotFunction) bool {
		return req.Scope == protocol.GrantScopeSite || f.Scope == adapterv1.FunctionScopeRoom
	}
	if req.All {
		for _, f := range functions {
			if fits(f) {
				out = append(out, f)
			}
		}
		if len(out) == 0 {
			return nil, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "no functions available in this scope")
		}
		return out, nil
	}
	for _, name := range req.Functions {
		if f, ok := findFunction(functions, name); !ok || !fits(f) {
			return nil, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "function %q is not available in this scope", name)
		}
	}
	for _, f := range functions { // 按清单的顺序排列并去重。
		if slices.Contains(req.Functions, f.Name) {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return nil, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "functions or all is required")
	}
	return out, nil
}

// grantTitle 是权限申请的标题，说清给谁、在哪里、能做什么。
func grantTitle(name, scope string, functions []adapterv1.BotFunction) string {
	where := "全部聊天室"
	if scope == protocol.GrantScopeRoom {
		where = "本群"
	}
	what := fmt.Sprintf("使用 %d 项功能", len(functions))
	if len(functions) == 1 {
		what = functions[0].Title
	}
	return "允许" + spaced(name) + "在" + where + what + "？"
}

// spaced 在以西文开头或结尾的名字与中文之间留一格。
func spaced(name string) string {
	ascii := func(r rune) bool { return r > ' ' && r < utf8.RuneSelf }
	if r, _ := utf8.DecodeRuneInString(name); ascii(r) {
		name = " " + name
	}
	if r, _ := utf8.DecodeLastRuneInString(name); ascii(r) {
		name += " "
	}
	return name
}

// grantCard 生成权限申请的卡片内容。
func (e *Engine) grantCard(t store.GrantTicket, name string, functions []adapterv1.BotFunction, owners []string, cont *protocol.GrantContinue) adapterv1.CardContent {
	c := adapterv1.CardContent{
		Version: adapterv1.CardVersion, Kind: adapterv1.CardKindGrant, Title: grantTitle(name, ticketScope(t), functions),
		Actions:   []adapterv1.CardAction{{ID: adapterv1.CardApprove, Text: "授予权限"}, {ID: adapterv1.CardReject, Text: "不授权"}},
		Answerers: adapterv1.CardAnswerers{SiteAdmin: e.domain}, RequestedBy: t.RequestedBy, ExpiresAt: t.ExpiresAt,
		Scope: adapterv1.FunctionScope(ticketScope(t)),
	}
	if cont != nil {
		c.Continue = &adapterv1.CardContinue{Until: cont.Until, AskedBy: cont.AskedBy, Confirm: functions[0].Risk != adapterv1.FunctionRiskWrite}
	}
	if t.Reason != "" {
		c.Blocks = append(c.Blocks, adapterv1.CardBlock{Type: adapterv1.CardBlockText, Text: t.Reason, From: t.Bot})
	}
	if t.RoomID == "" {
		c.Blocks = append(c.Blocks, adapterv1.CardBlock{Type: adapterv1.CardBlockFields, Items: []adapterv1.CardField{{Label: "范围", Value: "本站的全部聊天室"}}})
	} else if !slices.ContainsFunc(functions, func(f adapterv1.BotFunction) bool { return !isBuiltin(f.Name) }) {
		c.Answerers.Users = owners // 只管这一个房间，群主本来就能做这些操作。
	}
	checks := adapterv1.CardBlock{Type: adapterv1.CardBlockChecks, ID: adapterv1.CardValueFunctions, Label: "功能"}
	for _, f := range functions {
		checks.Options = append(checks.Options, adapterv1.CardOption{ID: f.Name, Text: f.Title, Hint: f.Description})
	}
	checks.Value = mustJSON(ticketNames(t))
	duration := adapterv1.CardBlock{Type: adapterv1.CardBlockChoice, ID: adapterv1.CardValueDuration, Label: "有效期", Value: mustJSON(durationDefault)}
	for _, o := range grantDurations {
		duration.Options = append(duration.Options, adapterv1.CardOption{ID: o.id, Text: o.text})
	}
	c.Blocks = append(c.Blocks, checks, duration)
	for _, f := range functions {
		if f.Delegation && isBuiltin(f.Name) {
			c.Blocks = append(c.Blocks, adapterv1.CardBlock{
				Type: adapterv1.CardBlockSwitch, ID: "delegate." + f.Name, Value: mustJSON(false),
				Label: "另允许 " + fedid.Domain(t.Bot) + " 的站长在非群管时指挥「" + f.Title + "」（仅限已勾选功能，仍须本人确认）",
			})
		}
	}
	for _, f := range functions {
		if f.Automation && isBuiltin(f.Name) {
			c.Blocks = append(c.Blocks, adapterv1.CardBlock{
				Type: adapterv1.CardBlockSwitch, ID: "auto." + f.Name, Value: mustJSON(false),
				Label: "另允许按预先约定的自动守护规则免确认执行「" + f.Title + "」（仅限已勾选功能）",
			})
		}
	}
	return c
}

// localOwners 返回房间里持有方站点的群主。
func (e *Engine) localOwners(ctx context.Context, tx store.Tx, roomID string) ([]string, error) {
	members, err := tx.ListMembers(ctx, roomID, true)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range members {
		if m.Domain == e.domain && !m.IsBot && m.Role == string(adapterv1.MemberRoleOwner) {
			out = append(out, m.UserID)
		}
	}
	return out, nil
}

// BotGrants 实现权限查询端点：机器人所在站点只能查自己的机器人。
func (e *Engine) BotGrants(ctx context.Context, origin, bot, roomID string) (protocol.GrantState, *protocol.Error) {
	none := protocol.GrantState{}
	if perr := checkGrantOrigin(origin, bot); perr != nil {
		return none, perr
	}
	functions, err := e.functions(ctx)
	if err != nil {
		return none, e.protocolError(err, "bot_grants")
	}
	var out protocol.GrantState
	err = e.store.View(ctx, func(tx store.Tx) error {
		if roomID != "" {
			if _, err := e.checkGrantRoom(ctx, tx, bot, roomID); err != nil {
				return err
			}
		}
		var err error
		out, err = grantState(ctx, tx, functions, bot, roomID, e.now())
		return err
	})
	if err != nil {
		return none, e.protocolError(err, "bot_grants")
	}
	return out, nil
}

// checkBotOrigin 核对请求只涉及来源方自己的机器人，且未被屏蔽、未超出限流。
func (e *Engine) checkBotOrigin(ctx context.Context, origin, bot string) *protocol.Error {
	if perr := checkGrantOrigin(origin, bot); perr != nil {
		return perr
	}
	if kind, blocked := e.blockedKind(ctx, bot, origin); blocked {
		e.metrics.ObserveBlocked(kind)
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "bot is blocked")
	}
	if ok, wait := e.userSubmitLimiter.Allow(bot); !ok {
		e.metrics.ObserveRateLimited(s2s.GroupUserSubmit)
		pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, true, "user %s submit rate limit exceeded", bot)
		pe.RetryAfter = wait
		return pe
	}
	return nil
}

// RequestBotGrants 实现权限申请端点；同一范围内新的申请取代还没答复的旧申请。
func (e *Engine) RequestBotGrants(ctx context.Context, origin, bot string, req protocol.GrantRequest) (protocol.GrantState, *protocol.Error) {
	none := protocol.GrantState{}
	if perr := e.checkBotOrigin(ctx, origin, bot); perr != nil {
		return none, perr
	}
	if (req.Scope != protocol.GrantScopeRoom && req.Scope != protocol.GrantScopeSite) || (req.Scope == protocol.GrantScopeRoom && req.Room == "") ||
		len(req.Reason) > protocol.MaxGrantReasonBytes || len(req.DisplayName) > protocol.MaxKnockNameBytes {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid grant request")
	}
	if req.RequestedBy != "" {
		if _, domain, err := fedid.ParseUser(req.RequestedBy); err != nil || domain != origin {
			return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "requested_by must be a user of the bot's server")
		}
	}
	functions, err := e.functions(ctx)
	if err != nil {
		return none, e.protocolError(err, "request_bot_grants")
	}
	wanted, perr := requestedFunctions(functions, req)
	if perr != nil {
		return none, perr
	}
	if req.Room == "" && !e.resolveIsBot(ctx, bot) {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s is not a bot", bot)
	}
	now := e.now().Truncate(time.Millisecond)
	t := store.GrantTicket{
		Bot: bot, DisplayName: singleLine(req.DisplayName, protocol.MaxKnockNameBytes), Reason: singleLine(req.Reason, protocol.MaxGrantReasonBytes),
		RequestedBy: req.RequestedBy, Status: protocol.GrantPending, CreatedAt: now, ExpiresAt: now.Add(grantTicketTTL), UpdatedAt: now,
	}
	if req.Scope == protocol.GrantScopeRoom {
		t.RoomID = req.Room
	}
	for _, f := range wanted {
		t.Functions = append(t.Functions, store.GrantFunction{Name: f.Name, Revision: f.Revision, Delegation: f.Delegation, Automation: f.Automation})
	}
	if req.Continue != nil && (req.Scope != protocol.GrantScopeRoom || len(wanted) != 1 || !now.Before(req.Continue.Until) || req.Continue.Until.Sub(now) > callWindow) {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "continue needs a single function in a room and a deadline within %s", callWindow)
	}
	name := e.botName(ctx, bot, t.DisplayName)
	var (
		out     protocol.GrantState
		servers []store.RoomServer
	)
	err = e.store.Update(ctx, func(tx store.Tx) error {
		servers, t.CardID = nil, ""
		var room store.Room
		if req.Room != "" {
			var err error
			if room, err = e.checkGrantRoom(ctx, tx, bot, req.Room); err != nil {
				return err
			}
			people := []string{req.RequestedBy}
			if req.Continue != nil {
				people = append(people, req.Continue.AskedBy)
			}
			for _, user := range people {
				if user == "" {
					continue
				}
				m, err := tx.GetMember(ctx, room.ID, user)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if err != nil || !m.Active || m.IsBot {
					return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s must be a member of the room", user)
				}
			}
		}
		prev, err := tx.GetGrantTicket(ctx, bot, t.RoomID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if prev.Status == protocol.GrantRejected && now.Sub(prev.UpdatedAt) < grantRejectCooldown {
			pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, false, "the previous request was rejected; wait before asking again")
			pe.RetryAfter = grantRejectCooldown - now.Sub(prev.UpdatedAt)
			return pe
		}
		pending, err := tx.ListGrantTickets(ctx)
		if err != nil {
			return err
		}
		if len(pending) >= maxGrantTickets && prev.Status != protocol.GrantPending {
			return protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "too many pending grant requests")
		}
		if prev.Status == protocol.GrantPending {
			old, err := e.withdrawTicket(ctx, tx, prev, "", now)
			if err != nil {
				return err
			}
			servers = append(servers, old...)
			if req.Room != "" { // 撤回旧卡片会推进房间序号。
				if room, err = tx.GetRoom(ctx, room.ID); err != nil {
					return err
				}
			}
		}
		if req.Room != "" {
			owners, err := e.localOwners(ctx, tx, room.ID)
			if err != nil {
				return err
			}
			content := e.grantCard(t, name, wanted, owners, req.Continue)
			fallback := "[卡片] " + content.Title
			if len(wanted) > 1 {
				titles := make([]string, 0, len(wanted))
				for _, f := range wanted {
					titles = append(titles, f.Title)
				}
				fallback += strings.Join(titles, "、")
			}
			fallback = singleLine(fallback+" 等站长答复", 1024)
			if t.CardID, err = e.issueCard(ctx, tx, &room, bot, content, fallback, now); err != nil {
				return err
			}
			open, err := tx.ListRoomServers(ctx, room.ID)
			if err != nil {
				return err
			}
			servers = append(servers, open...)
		}
		if err := tx.PutGrantTicket(ctx, t); err != nil {
			return err
		}
		out, err = grantState(ctx, tx, functions, bot, t.RoomID, now)
		return err
	})
	if err != nil {
		return none, e.protocolError(err, "request_bot_grants")
	}
	e.log.Info("bot asked for grants", "bot", bot, "room", t.RoomID, "functions", ticketNames(t))
	e.wakeRoom(servers)
	return out, nil
}

// botName 返回卡片上机器人的名字：优先用本站已知的资料，其次用申请里自报的。
func (e *Engine) botName(ctx context.Context, bot, claimed string) string {
	name := e.displayName(ctx, bot)
	if local, _, err := fedid.ParseUser(bot); err == nil && name == local && claimed != "" {
		return singleLine(claimed, 64)
	}
	return name
}

// withdrawTicket 撤回一份待答复的申请及其卡片，返回需要唤醒投递的服务器。
func (e *Engine) withdrawTicket(ctx context.Context, tx store.Tx, t store.GrantTicket, by string, now time.Time) ([]store.RoomServer, error) {
	if t.CardID != "" {
		card, err := tx.GetCard(ctx, t.CardID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && card.Status == string(adapterv1.CardPending) {
			room, err := tx.GetRoom(ctx, card.RoomID)
			if err != nil {
				return nil, err
			}
			if room.Role == store.RoleOwner && room.State != store.RoomArchived {
				if err := e.closeCard(ctx, tx, &room, card, adapterv1.CardResult{Status: adapterv1.CardWithdrawn, AnsweredBy: by}, now); err != nil {
					return nil, err
				}
				return tx.ListRoomServers(ctx, room.ID)
			}
		}
	}
	t.Status, t.UpdatedAt = protocol.GrantWithdrawn, now
	return nil, tx.PutGrantTicket(ctx, t)
}

// WithdrawBotGrants 实现撤回申请端点；没有待答复的申请时不做任何事。
func (e *Engine) WithdrawBotGrants(ctx context.Context, origin, bot, roomID, by string) (protocol.GrantState, *protocol.Error) {
	none := protocol.GrantState{}
	if perr := checkGrantOrigin(origin, bot); perr != nil {
		return none, perr
	}
	if by != "" && fedid.Domain(by) != origin {
		by = ""
	}
	functions, err := e.functions(ctx)
	if err != nil {
		return none, e.protocolError(err, "withdraw_bot_grants")
	}
	var (
		out     protocol.GrantState
		servers []store.RoomServer
	)
	now := e.now()
	err = e.store.Update(ctx, func(tx store.Tx) error {
		servers = nil
		t, err := tx.GetGrantTicket(ctx, bot, roomID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && t.Status == protocol.GrantPending {
			if servers, err = e.withdrawTicket(ctx, tx, t, by, now); err != nil {
				return err
			}
		}
		out, err = grantState(ctx, tx, functions, bot, roomID, now)
		return err
	})
	if err != nil {
		return none, e.protocolError(err, "withdraw_bot_grants")
	}
	e.wakeRoom(servers)
	return out, nil
}

// grantTicket 按答复里勾选的功能与期限保存授权，返回到期时间。授权记录的是申请时的功能版本：
// 其间功能有变化的，同意的内容已经过时，不会生效。
func (e *Engine) grantTicket(ctx context.Context, tx store.Tx, t store.GrantTicket, values map[string]json.RawMessage, by string, now time.Time) (time.Time, error) {
	var (
		names    []string
		duration string
	)
	if json.Unmarshal(values[adapterv1.CardValueFunctions], &names) != nil || json.Unmarshal(values[adapterv1.CardValueDuration], &duration) != nil {
		return time.Time{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid grant values")
	}
	expires, ok := grantExpiry(duration, now)
	if !ok {
		return time.Time{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid duration %q", duration)
	}
	for _, f := range t.Functions {
		if !slices.Contains(names, f.Name) {
			continue
		}
		if err := tx.PutGrant(ctx, store.Grant{
			Bot: t.Bot, RoomID: t.RoomID, Function: f.Name, Revision: f.Revision, DisplayName: t.DisplayName,
			DecidedBy: by, CardID: t.CardID, ExpiresAt: expires, UpdatedAt: now,
			Delegated: f.Delegation && isBuiltin(f.Name) && string(values["delegate."+f.Name]) == "true",
			Automated: f.Automation && isBuiltin(f.Name) && string(values["auto."+f.Name]) == "true",
		}); err != nil {
			return time.Time{}, err
		}
	}
	e.log.Info("bot grant approved", "bot", t.Bot, "room", t.RoomID, "functions", names, "duration", duration, "by", by)
	return expires, nil
}

func checkGrantOrigin(origin, bot string) *protocol.Error {
	if _, domain, err := fedid.ParseUser(bot); err != nil || domain != origin {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "servers may only ask for their own bots")
	}
	return nil
}
