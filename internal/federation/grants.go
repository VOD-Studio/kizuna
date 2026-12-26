package federation

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	// grantWindow 是一句话能作为机器人行动依据的时长；过后要重新说。
	grantWindow = 10 * time.Minute
	// maxGrantUses 是一条不需要确认的请求最多能执行的次数，够撤回一串刷屏，又不会被无限沿用。
	maxGrantUses = 20
	// grantTicketTTL 是权限申请等待答复的时长。
	grantTicketTTL = 14 * 24 * time.Hour
	// grantRejectCooldown 是被拒绝后再次申请前要等待的时长，避免反复打扰站长。
	grantRejectCooldown = 24 * time.Hour
	// maxGrantTickets 是待答复申请的总数上限。
	maxGrantTickets = 200
	// grantUseLimit 是展示给站长的最近操作条数。
	grantUseLimit = 20

	approveWord = "同意 "
	rejectWord  = "不同意 "
	// GrantBySite 是经授权页面或本地接口作出决定时记录的决定人。
	GrantBySite = "site"
)

// grantFunction 返回事件类型对应的可授权操作。
func grantFunction(eventType string) (protocol.GrantFunction, bool) {
	i := slices.IndexFunc(protocol.GrantFunctions, func(f protocol.GrantFunction) bool { return f.EventType == eventType })
	if i < 0 {
		return protocol.GrantFunction{}, false
	}
	return protocol.GrantFunctions[i], true
}

// cleanGrantFunctions 去重并按固定顺序排列；含不认识的名称时 ok 为 false。
func cleanGrantFunctions(names []string) (out []string, ok bool) {
	out = []string{}
	for _, f := range protocol.GrantFunctions {
		if slices.Contains(names, f.Name) {
			out = append(out, f.Name)
		}
	}
	for _, n := range names {
		if !slices.Contains(out, n) {
			return nil, false
		}
	}
	return out, true
}

// authorizeBot 由持有方在定序前核对机器人发出的管理操作（ADR-0019）：站长授权过这项操作，
// 并且房间管理员刚刚叫它做、需要确认的已经确认。依据一律取自本房间日志，不采信机器人所在站点的说法。
// 通过后返回叫它做事的管理员，后续按该管理员的角色判断能否处置目标。
func (e *Engine) authorizeBot(ctx context.Context, tx store.Tx, room store.Room, ev protocol.Event, now time.Time) (store.Member, error) {
	none := store.Member{}
	deny := func(format string, args ...any) (store.Member, error) {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, format, args...)
	}
	fn, ok := grantFunction(ev.Type)
	if !ok {
		return deny("%s cannot be performed on behalf of an admin", ev.Type)
	}
	if room.Kind == string(adapterv1.RoomKindDirect) {
		return deny("bots cannot manage direct message rooms")
	}
	bot, err := tx.GetMember(ctx, room.ID, ev.Sender)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return none, err
	}
	if err != nil || !bot.Active || !bot.IsBot {
		return deny("%s is not a bot member of %s", ev.Sender, room.ID)
	}
	granted, _, err := grantedFunctions(ctx, tx, ev.Sender, room.ID)
	if err != nil {
		return none, err
	}
	if !slices.Contains(granted, fn.Name) {
		return deny("%s has not been granted %s in %s", ev.Sender, fn.Name, room.ID)
	}

	stored, msg, err := roomText(ctx, tx, room.ID, ev.Authority.MessageID)
	if err != nil {
		return none, err
	}
	if age := now.Sub(time.UnixMilli(stored.OriginTS)); age > grantWindow || age < -grantWindow {
		return deny("message %s is too old to act on", stored.ID)
	}
	asker, err := tx.GetMember(ctx, room.ID, stored.Sender)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return none, err
	}
	if err != nil || !asker.Active || asker.IsBot || !isRoomAdmin(asker.Role) {
		return deny("%s is not an admin of %s", stored.Sender, room.ID)
	}

	if (ev.Type == adapterv1.EventMemberKick || ev.Type == adapterv1.EventMemberMute) && fedid.Domain(asker.UserID) != e.domain {
		// 与人执行时相同：处置成员只听持有方站点的管理员，对端站点不能自己说了算。
		return deny("only admins of the owning server may ask bots to moderate members")
	}

	relied := map[string]bool{stored.ID: true}
	uses := maxGrantUses
	if fn.Confirm {
		uses = 1
		proposal, text, err := roomText(ctx, tx, room.ID, ev.Authority.ProposalID)
		if err != nil {
			return none, err
		}
		p := text.Proposal
		switch {
		case proposal.Sender != ev.Sender || p == nil || proposal.Seq >= stored.Seq:
			return deny("message %s does not answer a proposal of %s", stored.ID, ev.Sender)
		case p.EventType != ev.Type || !sameGrantPayload(ev.Type, p.Payload, ev.Content):
			return deny("the action differs from what %s proposed", proposal.ID)
		case !validAccept(p.Accept, text.Body) || !confirms(msg, proposal.ID, p.Accept):
			return deny("message %s does not confirm proposal %s", stored.ID, proposal.ID)
		}
		relied[proposal.ID] = true
	} else if addressed, err := addressesBot(ctx, tx, room.ID, msg, ev.Sender); err != nil {
		return none, err
	} else if !addressed {
		return deny("message %s does not address %s", stored.ID, ev.Sender)
	}

	// 撤回了的话不再算数。依据都在十分钟内，只需从它们之后查起。
	redacted, err := anyRedacted(ctx, tx, room.ID, stored.Seq, room.LastSeq, relied)
	if err != nil {
		return none, err
	}
	if redacted != "" {
		return deny("message %s was taken back", stored.ID)
	}
	n, err := tx.CountGrantUses(ctx, stored.ID)
	if err != nil {
		return none, err
	}
	if n >= uses {
		return deny("message %s has already been acted on", stored.ID)
	}
	return asker, nil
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

// normalGrantPayload 把需要确认的操作内容整理成规范形式，供比较用户确认的与实际提交的是否一致。
func normalGrantPayload(eventType string, raw json.RawMessage) ([]byte, bool) {
	switch eventType {
	case adapterv1.EventMemberKick, adapterv1.EventMemberMute:
		var p adapterv1.GovernanceMemberPayload
		if json.Unmarshal(raw, &p) != nil || p.TargetFederationID == "" {
			return nil, false
		}
		return mustJSON(p), true
	case adapterv1.EventRoomUpdate:
		var p adapterv1.RoomUpdatePayload
		if json.Unmarshal(raw, &p) != nil || strings.TrimSpace(p.Name) == "" {
			return nil, false
		}
		return mustJSON(p), true
	}
	return nil, false
}

func sameGrantPayload(eventType string, a, b json.RawMessage) bool {
	x, okX := normalGrantPayload(eventType, a)
	y, okY := normalGrantPayload(eventType, b)
	return okX && okY && bytes.Equal(x, y)
}

// validAccept 判断确认用语是否合规，并且用户能在消息正文里看到它。
func validAccept(accept, body string) bool {
	return len(accept) >= 6 && len(accept) <= 32 && strings.TrimSpace(accept) == accept &&
		!strings.ContainsFunc(accept, func(r rune) bool { return !unicode.IsPrint(r) }) && strings.Contains(body, accept)
}

// confirms 判断消息是否同意了提议：正文就是确认用语，或引用提议并只回复确认用语的第一个词（如「确认」）。
func confirms(c adapterv1.TextMessageContent, proposal, accept string) bool {
	body := withoutMention(c.Body)
	word, _, _ := strings.Cut(accept, " ")
	return body == accept || (c.ReplyTo == proposal && body == word)
}

// withoutMention 去掉开头的 @ 某人与首尾空白：很多站点回复时会自动带上。
func withoutMention(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "@") {
		if _, rest, ok := strings.Cut(body, " "); ok {
			body = strings.TrimSpace(rest)
		}
	}
	return body
}

// prepareProposal 在出站前校验机器人的提议，并把内容整理成与后续事件相同的形式。
func (e *Engine) prepareProposal(p *adapterv1.ActionProposal, body string) error {
	fn, ok := grantFunction(p.EventType)
	if !ok || !fn.Confirm {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "%q is not an action that asks for confirmation", p.EventType)
	}
	if !validAccept(p.Accept, body) {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "proposal accept must be 6-32 bytes and appear in the message body")
	}
	raw := p.Payload
	if p.EventType == adapterv1.EventRoomUpdate {
		var err error
		if raw, _, err = e.prepareOutboundRoomSnapshot(p.EventType, raw, "", ""); err != nil {
			return err
		}
	}
	out, ok := normalGrantPayload(p.EventType, raw)
	if !ok {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid proposal payload for %s", p.EventType)
	}
	p.Payload = out
	return nil
}

// grantedFunctions 返回机器人在房间里（roomID 为空表示全部房间）能用的操作。
func grantedFunctions(ctx context.Context, tx store.Tx, bot, roomID string) (names []string, all bool, err error) {
	scopes := []string{""}
	if roomID != "" {
		scopes = append(scopes, roomID)
	}
	have := map[string]bool{}
	for _, scope := range scopes {
		g, err := tx.GetGrant(ctx, bot, scope)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		all = all || g.All
		for _, n := range g.Functions {
			have[n] = true
		}
	}
	names = []string{}
	for _, f := range protocol.GrantFunctions {
		if all || have[f.Name] {
			names = append(names, f.Name)
		}
	}
	return names, all, nil
}

// recordGrantUse 记下机器人凭授权执行的操作，供站长查看，也防止同一句话被反复使用。
func recordGrantUse(ctx context.Context, tx store.Tx, ev protocol.Event, asker string, now time.Time) error {
	fn, _ := grantFunction(ev.Type)
	return tx.InsertGrantUse(ctx, store.GrantUse{
		EventID: ev.ID, Bot: ev.Sender, RoomID: ev.Room, Function: fn.Name, AskedBy: asker,
		MessageID: ev.Authority.MessageID, Summary: singleLine(ev.FallbackText, 256), At: now,
	})
}

// answerGrantTicket 处理群主在房间里对权限申请的答复：正文与答复用语完全一致才算。
// 只认持有方站点的群主：这个房间归他管，全站的权限仍要到授权页面同意。
func (e *Engine) answerGrantTicket(ctx context.Context, tx store.Tx, room store.Room, ev protocol.Event, now time.Time) error {
	if ev.Type != adapterv1.EventMessageText || fedid.Domain(ev.Sender) != e.domain {
		return nil
	}
	c, ok := decodeContent[adapterv1.TextMessageContent](ev)
	body := withoutMention(c.Body)
	if !ok || (!strings.HasPrefix(body, approveWord) && !strings.HasPrefix(body, rejectWord)) {
		return nil
	}
	m, err := tx.GetMember(ctx, room.ID, ev.Sender)
	if err != nil || !m.Active || m.IsBot || m.Role != string(adapterv1.MemberRoleOwner) {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	tickets, err := tx.ListGrantTickets(ctx, room.ID)
	if err != nil {
		return err
	}
	for _, t := range tickets {
		if (body != approveWord+t.Code && body != rejectWord+t.Code) || !now.Before(t.ExpiresAt) {
			continue
		}
		return e.settleGrantTicket(ctx, tx, t, body == approveWord+t.Code, t.Functions, t.All, ev.Sender, now)
	}
	return nil
}

// settleGrantTicket 了结一份申请；同意时在已有授权上追加 functions。
func (e *Engine) settleGrantTicket(ctx context.Context, tx store.Tx, t store.GrantTicket, approve bool, functions []string, all bool, by string, now time.Time) error {
	t.Status, t.UpdatedAt = protocol.GrantRejected, now
	if approve {
		t.Status = protocol.GrantApproved
		g, err := tx.GetGrant(ctx, t.Bot, t.RoomID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		names, ok := cleanGrantFunctions(slices.Concat(g.Functions, functions))
		if !ok {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "unknown function in %v", functions)
		}
		if err := tx.PutGrant(ctx, store.Grant{
			Bot: t.Bot, RoomID: t.RoomID, DisplayName: t.DisplayName, Functions: names, All: g.All || all, DecidedBy: by, UpdatedAt: now,
		}); err != nil {
			return err
		}
	}
	e.log.Info("bot grant request answered", "bot", t.Bot, "room", t.RoomID, "status", t.Status, "by", by)
	return tx.PutGrantTicket(ctx, t)
}

// BotGrants 实现权限查询端点：机器人所在站点只能查自己的机器人。
func (e *Engine) BotGrants(ctx context.Context, origin, bot, roomID string) (protocol.GrantState, *protocol.Error) {
	if perr := checkGrantOrigin(origin, bot); perr != nil {
		return protocol.GrantState{}, perr
	}
	var out protocol.GrantState
	err := e.store.View(ctx, func(tx store.Tx) error {
		if err := e.checkGrantRoom(ctx, tx, bot, roomID); err != nil {
			return err
		}
		var err error
		out, err = grantState(ctx, tx, bot, roomID, e.now())
		return err
	})
	if err != nil {
		return protocol.GrantState{}, e.protocolError(err, "bot_grants")
	}
	return out, nil
}

// RequestBotGrants 实现权限申请端点；同一范围内新的申请取代还没答复的旧申请。
func (e *Engine) RequestBotGrants(ctx context.Context, origin, bot string, req protocol.GrantRequest) (protocol.GrantState, *protocol.Error) {
	none := protocol.GrantState{}
	if perr := checkGrantOrigin(origin, bot); perr != nil {
		return none, perr
	}
	functions, ok := cleanGrantFunctions(req.Functions)
	if !ok || (len(functions) == 0 && !req.All) || len(req.Reason) > protocol.MaxGrantReasonBytes {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid grant request")
	}
	if kind, blocked := e.blockedKind(ctx, bot, origin); blocked {
		e.metrics.ObserveBlocked(kind)
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "bot is blocked")
	}
	if ok, wait := e.userSubmitLimiter.Allow(bot); !ok {
		e.metrics.ObserveRateLimited(s2s.GroupUserSubmit)
		pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, true, "user %s submit rate limit exceeded", bot)
		pe.RetryAfter = wait
		return none, pe
	}
	if req.Room == "" && !e.resolveIsBot(ctx, bot) {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s is not a bot", bot)
	}
	now := e.now().Truncate(time.Millisecond)
	var out protocol.GrantState
	err := e.store.Update(ctx, func(tx store.Tx) error {
		if err := e.checkGrantRoom(ctx, tx, bot, req.Room); err != nil {
			return err
		}
		prev, err := tx.GetGrantTicket(ctx, bot, req.Room)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && prev.Status == protocol.GrantRejected && now.Sub(prev.UpdatedAt) < grantRejectCooldown {
			pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, false, "the previous request was rejected; wait before asking again")
			pe.RetryAfter = grantRejectCooldown - now.Sub(prev.UpdatedAt)
			return pe
		}
		pending, err := tx.ListGrantTickets(ctx, "")
		if err != nil {
			return err
		}
		if len(pending) >= maxGrantTickets && prev.Status != protocol.GrantPending {
			return protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "too many pending grant requests")
		}
		code, err := grantCode(pending)
		if err != nil {
			return err
		}
		if err := tx.PutGrantTicket(ctx, store.GrantTicket{
			Bot: bot, RoomID: req.Room, DisplayName: singleLine(req.DisplayName, protocol.MaxKnockNameBytes), Functions: functions, All: req.All,
			Reason: singleLine(req.Reason, protocol.MaxGrantReasonBytes), Code: code, Status: protocol.GrantPending,
			CreatedAt: now, ExpiresAt: now.Add(grantTicketTTL), UpdatedAt: now,
		}); err != nil {
			return err
		}
		out, err = grantState(ctx, tx, bot, req.Room, now)
		return err
	})
	if err != nil {
		return none, e.protocolError(err, "request_bot_grants")
	}
	e.log.Info("bot asked for grants", "bot", bot, "room", req.Room, "functions", functions, "all", req.All)
	return out, nil
}

// WithdrawBotGrants 实现撤回申请端点；没有待答复的申请时不做任何事。
func (e *Engine) WithdrawBotGrants(ctx context.Context, origin, bot, roomID string) (protocol.GrantState, *protocol.Error) {
	if perr := checkGrantOrigin(origin, bot); perr != nil {
		return protocol.GrantState{}, perr
	}
	var out protocol.GrantState
	now := e.now()
	err := e.store.Update(ctx, func(tx store.Tx) error {
		t, err := tx.GetGrantTicket(ctx, bot, roomID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && t.Status == protocol.GrantPending {
			t.Status, t.UpdatedAt = protocol.GrantWithdrawn, now
			if err := tx.PutGrantTicket(ctx, t); err != nil {
				return err
			}
		}
		out, err = grantState(ctx, tx, bot, roomID, now)
		return err
	})
	if err != nil {
		return protocol.GrantState{}, e.protocolError(err, "withdraw_bot_grants")
	}
	return out, nil
}

func checkGrantOrigin(origin, bot string) *protocol.Error {
	if _, domain, err := fedid.ParseUser(bot); err != nil || domain != origin {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "servers may only ask for their own bots")
	}
	return nil
}

// checkGrantRoom 要求 roomID 是本站持有的群房间且机器人在其中；roomID 为空时不限房间。
func (e *Engine) checkGrantRoom(ctx context.Context, tx store.Tx, bot, roomID string) error {
	if roomID == "" {
		return nil
	}
	room, err := tx.GetRoom(ctx, roomID)
	switch {
	case errors.Is(err, store.ErrNotFound) || (err == nil && room.Role != store.RoleOwner):
		return e.notOwned(ctx, tx, roomID)
	case err != nil:
		return err
	case room.State == store.RoomArchived:
		return protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived", roomID)
	case room.Kind == string(adapterv1.RoomKindDirect):
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "bots cannot manage direct message rooms")
	}
	m, err := tx.GetMember(ctx, roomID, bot)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err != nil || !m.Active || !m.IsBot {
		return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "%s is not a bot member of %s", bot, roomID)
	}
	return nil
}

func grantState(ctx context.Context, tx store.Tx, bot, roomID string, now time.Time) (protocol.GrantState, error) {
	out := protocol.GrantState{Functions: protocol.GrantFunctions}
	var err error
	if out.Granted, out.All, err = grantedFunctions(ctx, tx, bot, roomID); err != nil {
		return out, err
	}
	t, err := tx.GetGrantTicket(ctx, bot, roomID)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Request = grantTicketView(t, now)
	return out, nil
}

func grantTicketView(t store.GrantTicket, now time.Time) *protocol.GrantTicket {
	v := &protocol.GrantTicket{Status: t.Status, Functions: t.Functions, All: t.All, Reason: t.Reason, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt}
	if v.Status == protocol.GrantPending && !now.Before(t.ExpiresAt) {
		v.Status = protocol.GrantExpired
	}
	if v.Status == protocol.GrantPending && t.RoomID != "" {
		v.ApproveText, v.RejectText = approveWord+t.Code, rejectWord+t.Code
	}
	return v
}

// grantCode 生成与其他待答复申请都不同的四位数字。
func grantCode(pending []store.GrantTicket) (string, error) {
	for {
		n, err := rand.Int(rand.Reader, big.NewInt(10000))
		if err != nil {
			return "", err
		}
		code := fmt.Sprintf("%04d", n.Int64())
		if !slices.ContainsFunc(pending, func(t store.GrantTicket) bool { return t.Code == code }) {
			return code, nil
		}
	}
}

// BotAction 是本站机器人要在对端房间执行的一项管理操作。
type BotAction struct {
	// ActorLocalUserID 是机器人的本地用户 ID。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// EventType 与 Payload 是要提交的事件类型与内容，与管理员从本站发起时相同。
	EventType string          `json:"event_type"`
	Payload   json.RawMessage `json:"payload"`
	// FallbackText 是这项操作的文字说明，也会出现在站长看到的记录里。
	FallbackText string `json:"fallback_text"`
	// Authority 指出机器人凭哪条消息行事。
	Authority protocol.Authority `json:"authority"`
}

// BotActionResult 是对端执行后的结果。
type BotActionResult struct {
	EventID string `json:"event_id"`
	Seq     int64  `json:"seq"`
}

// PerformBotAction 让本站机器人在对端持有的房间执行管理操作，并等待持有方的结果（ADR-0019）。
// 不经发件箱：操作要么当场成功，要么带着原因失败，由机器人告诉叫它的人。同一句话不能用两次，重试不会重复执行。
func (e *Engine) PerformBotAction(ctx context.Context, localRoomID string, a BotAction) (BotActionResult, *protocol.Error) {
	none := BotActionResult{}
	owner, roomID, perr := e.grantPeer(ctx, localRoomID, "")
	if perr != nil {
		return none, perr
	}
	content, err := e.prepareBotAction(a)
	if err != nil {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%v", err)
	}
	now := e.now()
	ev := protocol.Event{
		ID: fedid.NewEventID(e.domain, now), Type: a.EventType, Room: roomID, Sender: fedid.User(a.ActorLocalUserID, e.domain),
		OriginTS: now.UnixMilli(), Content: content, FallbackText: a.FallbackText, Authority: &a.Authority,
	}
	done, err := e.remote.Submit(ctx, owner, roomID, ev)
	e.metrics.ObserveSubmit(err == nil)
	if err != nil {
		return none, s2s.AsError(err)
	}
	if done.ID != ev.ID || done.Room != roomID || protocol.ValidateEnvelope(done, true) != nil {
		return none, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "owner %s returned an unusable event", owner)
	}
	// 事件稍后随投递到达本站，与其他成员的操作走同一条路。
	return BotActionResult{EventID: done.ID, Seq: done.Seq}, nil
}

// prepareBotAction 校验操作内容，并整理成与提议相同的规范形式。
func (e *Engine) prepareBotAction(a BotAction) (json.RawMessage, error) {
	if _, ok := grantFunction(a.EventType); !ok || strings.TrimSpace(a.FallbackText) == "" {
		return nil, errors.New("a supported event_type and fallback_text are required")
	}
	switch a.EventType {
	case adapterv1.EventMessageRedact:
		return e.prepareOutboundContent(a.EventType, a.Payload)
	case adapterv1.EventRoomPins, adapterv1.EventRoomUpdate:
		out, _, err := e.prepareOutboundRoomSnapshot(a.EventType, a.Payload, "", a.FallbackText)
		return out, err
	}
	out, ok := normalGrantPayload(a.EventType, a.Payload)
	if !ok {
		return nil, fmt.Errorf("invalid payload for %s", a.EventType)
	}
	return out, nil
}

// PeerGrantRequest 是本站机器人向对端申请权限的内容。
type PeerGrantRequest struct {
	// LocalRoomID 是申请在哪个镜像房间使用；为空时向 Peer 申请它持有的全部房间。
	LocalRoomID string `json:"local_room_id,omitempty"`
	// Peer 是对端域名；LocalRoomID 为空时必填。
	Peer      string   `json:"peer,omitempty"`
	Functions []string `json:"functions,omitempty"`
	All       bool     `json:"all,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

// grantPeer 找出该向哪个对端查询或申请，以及对应的联邦房间。
func (e *Engine) grantPeer(ctx context.Context, localRoomID, peer string) (owner, roomID string, perr *protocol.Error) {
	owner = peer
	if localRoomID != "" {
		err := e.store.View(ctx, func(tx store.Tx) error {
			var err error
			if roomID, err = tx.GetRoomIDByLocal(ctx, localRoomID); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "room %s is not federated", localRoomID)
				}
				return err
			}
			room, err := tx.GetRoom(ctx, roomID)
			if err != nil {
				return err
			}
			if room.Role == store.RoleOwner {
				return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "room %s is owned by this server", localRoomID)
			}
			owner = room.OwnerDomain
			return nil
		})
		if err != nil {
			return "", "", e.protocolError(err, "grant_peer")
		}
	}
	if owner == "" || owner == e.domain {
		return "", "", protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "a room of another server, or its domain, is required")
	}
	if !e.isPeerAllowed(owner) || e.isBlocked(ctx, store.BlockKindServer, owner) {
		return "", "", protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %q is not an allowed peer", owner)
	}
	if !e.peerCapable(ctx, owner, protocol.CapabilityBotGrants) {
		return "", "", protocol.Errorf(http.StatusConflict, string(adapterv1.ErrorCodeCapabilityUnsupported), false, "server %s does not grant permissions to bots", owner)
	}
	return owner, roomID, nil
}

// PeerGrants 供本地站点查询自己的机器人在对端房间（或对端全部房间）的权限。
func (e *Engine) PeerGrants(ctx context.Context, localUserID, localRoomID, peer string) (protocol.GrantState, *protocol.Error) {
	owner, roomID, perr := e.grantPeer(ctx, localRoomID, peer)
	if perr != nil {
		return protocol.GrantState{}, perr
	}
	return grantResult(e.remote.BotGrants(ctx, owner, fedid.User(localUserID, e.domain), roomID))
}

// RequestPeerGrants 替本站机器人向对端站长申请权限。
func (e *Engine) RequestPeerGrants(ctx context.Context, localUserID string, req PeerGrantRequest) (protocol.GrantState, *protocol.Error) {
	owner, roomID, perr := e.grantPeer(ctx, req.LocalRoomID, req.Peer)
	if perr != nil {
		return protocol.GrantState{}, perr
	}
	user, err := e.site.GetLocalUser(ctx, localUserID)
	if err != nil {
		return protocol.GrantState{}, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "local user %s is unavailable", localUserID)
	}
	if !user.IsBot {
		return protocol.GrantState{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only bots may ask for permissions")
	}
	return grantResult(e.remote.RequestBotGrants(ctx, owner, fedid.User(localUserID, e.domain), protocol.GrantRequest{
		Room: roomID, Functions: req.Functions, All: req.All, Reason: req.Reason, DisplayName: truncateUTF8(user.DisplayName, protocol.MaxKnockNameBytes),
	}))
}

// WithdrawPeerGrants 撤回本站机器人还没得到答复的申请。
func (e *Engine) WithdrawPeerGrants(ctx context.Context, localUserID, localRoomID, peer string) (protocol.GrantState, *protocol.Error) {
	owner, roomID, perr := e.grantPeer(ctx, localRoomID, peer)
	if perr != nil {
		return protocol.GrantState{}, perr
	}
	return grantResult(e.remote.WithdrawBotGrants(ctx, owner, fedid.User(localUserID, e.domain), roomID))
}

func grantResult(s protocol.GrantState, err error) (protocol.GrantState, *protocol.Error) {
	if err != nil {
		return protocol.GrantState{}, s2s.AsError(err)
	}
	if s.Granted == nil {
		s.Granted = []string{}
	}
	return s, nil
}

// BotGrantInfo 是站长看到的一个机器人：它的授权、待答复的申请和最近做过的事。
type BotGrantInfo struct {
	Bot         string           `json:"bot"`
	DisplayName string           `json:"display_name"`
	Server      string           `json:"server"`
	Grants      []BotGrantScope  `json:"grants"`
	Requests    []BotGrantTicket `json:"requests"`
	Uses        []BotGrantUse    `json:"uses"`
}

// BotGrantScope 是机器人在一个范围内的授权；RoomID 为空表示本站持有的全部房间。
type BotGrantScope struct {
	RoomID    string    `json:"room_id"`
	RoomName  string    `json:"room_name"`
	Functions []string  `json:"functions"`
	All       bool      `json:"all"`
	DecidedBy string    `json:"decided_by"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BotGrantTicket 是一份待答复的申请。
type BotGrantTicket struct {
	RoomID    string    `json:"room_id"`
	RoomName  string    `json:"room_name"`
	Functions []string  `json:"functions"`
	All       bool      `json:"all"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// BotGrantUse 是机器人凭授权执行过的一次操作。
type BotGrantUse struct {
	RoomID   string    `json:"room_id"`
	RoomName string    `json:"room_name"`
	Function string    `json:"function"`
	AskedBy  string    `json:"asked_by"`
	Summary  string    `json:"summary"`
	At       time.Time `json:"at"`
}

// ListBotGrants 列出申请过或已获得权限的机器人；有待答复申请的排在前面。
func (e *Engine) ListBotGrants(ctx context.Context) ([]BotGrantInfo, error) {
	var (
		order []string
		bots  = map[string]*BotGrantInfo{}
	)
	of := func(bot, name string) *BotGrantInfo {
		b, ok := bots[bot]
		if !ok {
			b = &BotGrantInfo{Bot: bot, Server: fedid.Domain(bot), Grants: []BotGrantScope{}, Requests: []BotGrantTicket{}, Uses: []BotGrantUse{}}
			bots[bot], order = b, append(order, bot)
		}
		if b.DisplayName == "" {
			b.DisplayName = name
		}
		return b
	}
	now := e.now()
	err := e.store.View(ctx, func(tx store.Tx) error {
		order, bots = nil, map[string]*BotGrantInfo{}
		names := map[string]string{"": ""}
		roomName := func(id string) (string, error) {
			if n, ok := names[id]; ok {
				return n, nil
			}
			r, err := tx.GetRoom(ctx, id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return "", err
			}
			names[id] = r.Name
			return r.Name, nil
		}
		tickets, err := tx.ListGrantTickets(ctx, "")
		if err != nil {
			return err
		}
		for _, t := range tickets {
			if !now.Before(t.ExpiresAt) {
				continue
			}
			name, err := roomName(t.RoomID)
			if err != nil {
				return err
			}
			b := of(t.Bot, t.DisplayName)
			b.Requests = append(b.Requests, BotGrantTicket{RoomID: t.RoomID, RoomName: name, Functions: t.Functions, All: t.All, Reason: t.Reason, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt})
		}
		grants, err := tx.ListGrants(ctx)
		if err != nil {
			return err
		}
		for _, g := range grants {
			name, err := roomName(g.RoomID)
			if err != nil {
				return err
			}
			b := of(g.Bot, g.DisplayName)
			b.Grants = append(b.Grants, BotGrantScope{RoomID: g.RoomID, RoomName: name, Functions: g.Functions, All: g.All, DecidedBy: g.DecidedBy, UpdatedAt: g.UpdatedAt})
		}
		for bot, b := range bots {
			uses, err := tx.ListGrantUses(ctx, bot, grantUseLimit)
			if err != nil {
				return err
			}
			for _, u := range uses {
				name, err := roomName(u.RoomID)
				if err != nil {
					return err
				}
				b.Uses = append(b.Uses, BotGrantUse{RoomID: u.RoomID, RoomName: name, Function: u.Function, AskedBy: u.AskedBy, Summary: u.Summary, At: u.At})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]BotGrantInfo, 0, len(order))
	for _, bot := range order {
		out = append(out, *bots[bot])
	}
	return out, nil
}

// SetBotGrant 由站长直接设定机器人在某个范围内的权限，取代原有授权；都不给就是收回。收回后立即生效。
func (e *Engine) SetBotGrant(ctx context.Context, bot, roomID string, functions []string, all bool) *protocol.Error {
	names, ok := cleanGrantFunctions(functions)
	if _, domain, err := fedid.ParseUser(bot); err != nil || domain == e.domain || !ok {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "a remote bot and known functions are required")
	}
	now := e.now()
	err := e.store.Update(ctx, func(tx store.Tx) error {
		prev, err := tx.GetGrant(ctx, bot, roomID)
		if errors.Is(err, store.ErrNotFound) {
			// 首次由站长主动授权：房间须是本站持有的，机器人须在其中；已有授权的调整与收回不受限制。
			if err := e.checkGrantRoom(ctx, tx, bot, roomID); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		return tx.PutGrant(ctx, store.Grant{Bot: bot, RoomID: roomID, DisplayName: prev.DisplayName, Functions: names, All: all, DecidedBy: GrantBySite, UpdatedAt: now})
	})
	if err != nil {
		return e.protocolError(err, "set_bot_grant")
	}
	e.log.Info("bot grant changed", "bot", bot, "room", roomID, "functions", names, "all", all)
	return nil
}

// DecideBotGrant 由站长答复一份申请；同意时可以只给其中几项，functions 为空且 all 为 false 表示按申请的全部同意。
func (e *Engine) DecideBotGrant(ctx context.Context, bot, roomID string, approve bool, functions []string, all bool) *protocol.Error {
	now := e.now()
	err := e.store.Update(ctx, func(tx store.Tx) error {
		t, err := tx.GetGrantTicket(ctx, bot, roomID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (t.Status != protocol.GrantPending || !now.Before(t.ExpiresAt))) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "no pending request from %s", bot)
		}
		if err != nil {
			return err
		}
		if len(functions) == 0 && !all {
			functions, all = t.Functions, t.All
		}
		return e.settleGrantTicket(ctx, tx, t, approve, functions, all, GrantBySite, now)
	})
	if err != nil {
		return e.protocolError(err, "decide_bot_grant")
	}
	return nil
}
