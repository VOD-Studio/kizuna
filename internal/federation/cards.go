package federation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	// maxCardTitleBytes 与 maxCardValueRunes 是卡片标题与单条明细的显示上限。
	maxCardTitleBytes = 128
	maxCardValueRunes = 300
	// maxNoteBytes 是结果说明的上限。
	maxNoteBytes = 512
)

// fillable 判断元素是否由答复者填写。
func fillable(t adapterv1.CardBlockType) bool {
	switch t {
	case adapterv1.CardBlockChecks, adapterv1.CardBlockChoice, adapterv1.CardBlockSwitch, adapterv1.CardBlockNumber, adapterv1.CardBlockInput:
		return true
	}
	return false
}

// cardValues 校验答复者填写的值，省略的元素采用卡片上的当前值；没有可填写元素时返回 nil。
func cardValues(c adapterv1.CardContent, given map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	var out map[string]json.RawMessage
	known := 0
	for _, b := range c.Blocks {
		if !fillable(b.Type) {
			continue
		}
		raw, ok := given[b.ID]
		if ok {
			known++
		} else {
			raw = b.Value
		}
		v, err := cardValue(b, raw)
		if err != nil {
			return nil, fmt.Errorf("value %q %w", b.ID, err)
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
		out[b.ID] = mustJSON(v)
	}
	if known != len(given) {
		return nil, errors.New("unknown value")
	}
	return out, nil
}

func cardValue(b adapterv1.CardBlock, raw json.RawMessage) (any, error) {
	has := func(id string) bool {
		return slices.ContainsFunc(b.Options, func(o adapterv1.CardOption) bool { return o.ID == id })
	}
	switch b.Type {
	case adapterv1.CardBlockChecks:
		var ids []string
		if json.Unmarshal(raw, &ids) != nil || len(ids) == 0 {
			return nil, errors.New("needs at least one option")
		}
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			if !has(id) {
				return nil, fmt.Errorf("has no option %q", id)
			}
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
		return out, nil
	case adapterv1.CardBlockChoice:
		var id string
		if json.Unmarshal(raw, &id) != nil || !has(id) {
			return nil, errors.New("must be one of the options")
		}
		return id, nil
	case adapterv1.CardBlockSwitch:
		var v *bool
		if json.Unmarshal(raw, &v) != nil || v == nil {
			return nil, errors.New("must be a boolean")
		}
		return *v, nil
	case adapterv1.CardBlockNumber:
		var v *float64
		if json.Unmarshal(raw, &v) != nil || v == nil || math.IsInf(*v, 0) {
			return nil, errors.New("must be a number")
		}
		if (b.Min != nil && *v < *b.Min) || (b.Max != nil && *v > *b.Max) {
			return nil, errors.New("is out of range")
		}
		return raw, nil
	case adapterv1.CardBlockInput:
		var v *string
		if json.Unmarshal(raw, &v) != nil || v == nil {
			return nil, errors.New("must be a string")
		}
		if utf8.RuneCountInString(*v) > b.MaxLength {
			return nil, fmt.Errorf("must be at most %d characters", b.MaxLength)
		}
		return *v, nil
	}
	return nil, errors.New("cannot be filled")
}

func cardContent(c store.Card) (adapterv1.CardContent, error) {
	var out adapterv1.CardContent
	if err := json.Unmarshal([]byte(c.Content), &out); err != nil {
		return out, fmt.Errorf("decode card %s: %w", c.ID, err)
	}
	return out, nil
}

// issueCard 以机器人的名义在房间里发出一张卡片，返回卡片 ID；room 随之推进。
func (e *Engine) issueCard(ctx context.Context, tx store.Tx, room *store.Room, bot string, content adapterv1.CardContent, fallback string, now time.Time) (string, error) {
	content.Version = adapterv1.CardVersion
	content.Title = singleLine(content.Title, maxCardTitleBytes)
	ev := protocol.Event{
		ID: fedid.NewEventID(e.domain, now), Type: adapterv1.EventExtCardCreate, Room: room.ID, Sender: bot,
		OriginTS: now.UnixMilli(), Content: mustJSON(content), FallbackText: fallback,
	}
	if err := e.appendEvent(ctx, tx, room, &ev, now); err != nil {
		return "", err
	}
	return ev.ID, tx.PutCard(ctx, store.Card{
		ID: ev.ID, RoomID: room.ID, Bot: bot, Content: string(ev.Content), Status: string(adapterv1.CardPending), Values: "{}",
		ExpiresAt: content.ExpiresAt, CreatedAt: now, UpdatedAt: now,
	})
}

// closeCard 公布卡片的结果，并了结它对应的申请或执行；room 随之推进。
func (e *Engine) closeCard(ctx context.Context, tx store.Tx, room *store.Room, card store.Card, r adapterv1.CardResult, now time.Time) error {
	content, err := cardContent(card)
	if err != nil {
		return err
	}
	r.Note = singleLine(r.Note, maxNoteBytes)
	r.At = optionalTime(now.UTC().Truncate(time.Second))
	if err := e.publishCardResult(ctx, tx, room, card, content, r, now); err != nil {
		return err
	}
	if r.Status == adapterv1.CardRevoked {
		return nil
	}
	if content.Kind == adapterv1.CardKindGrant {
		t, err := tx.GetGrantTicketByCard(ctx, card.ID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && t.Status != protocol.GrantPending) {
			return nil
		}
		if err != nil {
			return err
		}
		t.Status, t.UpdatedAt = string(r.Status), now
		return tx.PutGrantTicket(ctx, t)
	}
	call, err := tx.GetBotCallByCard(ctx, card.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if call.ConfirmationID != "" {
		// 两张卡共用一次操作：拒绝、过期、撤回任一张也会终止另一张。
		otherID := call.CardID
		if card.ID == otherID {
			otherID = call.ConfirmationID
		}
		other, err := tx.GetCard(ctx, otherID)
		if err != nil {
			return err
		}
		otherContent, err := cardContent(other)
		if err != nil {
			return err
		}
		r.AnsweredBy = other.AnsweredBy
		if err := e.publishCardResult(ctx, tx, room, other, otherContent, r, now); err != nil {
			return err
		}
	}
	call.Status, call.Note, call.UpdatedAt = string(r.Status), r.Note, now
	return tx.PutBotCall(ctx, call)
}

func (e *Engine) publishCardResult(ctx context.Context, tx store.Tx, room *store.Room, card store.Card, content adapterv1.CardContent, r adapterv1.CardResult, now time.Time) error {
	ev := protocol.Event{
		ID: fedid.NewEventID(e.domain, now), Type: adapterv1.EventExtCardClose, Room: room.ID, Sender: card.Bot, OriginTS: now.UnixMilli(),
		Content:      mustJSON(adapterv1.CardCloseContent{CardID: card.ID, CardResult: r}),
		FallbackText: closeText(content, r),
	}
	if err := e.appendEvent(ctx, tx, room, &ev, now); err != nil {
		return err
	}
	card.Status, card.UpdatedAt = string(r.Status), now
	return tx.PutCard(ctx, card)
}

// closeText 是结果事件的回退文本，须能脱离卡片单独读懂。
func closeText(c adapterv1.CardContent, r adapterv1.CardResult) string {
	var state string
	switch r.Status {
	case adapterv1.CardApproved:
		state = "已授权"
	case adapterv1.CardRejected:
		state = "没有同意"
		if c.Kind == adapterv1.CardKindGrant {
			state = "没有授权"
		}
	case adapterv1.CardDone:
		state = "已经完成"
	case adapterv1.CardFailed:
		state = "没有完成"
	case adapterv1.CardExpired:
		state = "已经过期"
	case adapterv1.CardWithdrawn:
		state = "已经撤回"
	case adapterv1.CardRevoked:
		state = "权限已经收回"
	default:
		state = string(r.Status)
	}
	text := "[卡片] " + c.Title + " " + state
	if r.Note != "" {
		text += "：" + r.Note
	}
	return text
}

// withdrawCards 以 withdrawn 关闭房间里符合条件的未了结卡片；match 为 nil 时关闭全部。
func (e *Engine) withdrawCards(ctx context.Context, tx store.Tx, room *store.Room, match func(store.Card) bool, now time.Time) error {
	open, err := tx.ListOpenCards(ctx, room.ID)
	if err != nil {
		return err
	}
	for _, c := range open {
		if match != nil && !match(c) {
			continue
		}
		if len(open) > 1 {
			// 同一轮里关闭审批卡时可能已联动关闭了确认卡。
			cur, err := tx.GetCard(ctx, c.ID)
			if err != nil {
				return err
			}
			if cur.Status != c.Status {
				continue
			}
		}
		if err := e.closeCard(ctx, tx, room, c, adapterv1.CardResult{Status: adapterv1.CardWithdrawn}, now); err != nil {
			return err
		}
	}
	return nil
}

// followCards 在持有方定序一个事件之后处理它对卡片的影响：答复、撤回卡片消息与机器人离开。
func (e *Engine) followCards(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event, now time.Time) error {
	switch ev.Type {
	case adapterv1.EventExtCardAnswer:
		return e.takeCardAnswer(ctx, tx, room, ev, now)
	case adapterv1.EventMessageRedact:
		if c, ok := decodeContent[adapterv1.MessageRedactPayload](ev); ok {
			return e.withdrawCards(ctx, tx, room, func(card store.Card) bool { return card.ID == c.TargetFederationID }, now)
		}
	case adapterv1.EventMemberLeave, adapterv1.EventMemberKick:
		// 两种内容都以 target 指出离开的成员。
		if c, ok := decodeContent[adapterv1.GovernanceMemberPayload](ev); ok {
			return e.withdrawCards(ctx, tx, room, func(card store.Card) bool { return card.Bot == c.TargetFederationID }, now)
		}
	}
	return nil
}

// validateCardAnswer 由持有方核对答复者、期限与填写的值，并把内容补全成实际采用的值。
func (e *Engine) validateCardAnswer(ctx context.Context, tx store.Tx, room store.Room, ev *protocol.Event, now time.Time) error {
	invalid := func(format string, args ...any) error {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, format, args...)
	}
	a, ok := decodeContent[adapterv1.CardAnswerContent](*ev)
	if !ok || a.CardID == "" || (a.Action != adapterv1.CardApprove && a.Action != adapterv1.CardReject) {
		return invalid("invalid card answer")
	}
	card, err := tx.GetCard(ctx, a.CardID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && card.RoomID != room.ID) {
		return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "card %s not found in room", a.CardID)
	}
	if err != nil {
		return err
	}
	content, err := cardContent(card)
	if err != nil {
		return err
	}
	if ok, err := mayAnswer(ctx, tx, room, content, *ev, e.domain); err != nil {
		return err
	} else if !ok {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s may not answer card %s", ev.Sender, a.CardID)
	}
	if card.Status != string(adapterv1.CardPending) || !now.Before(card.ExpiresAt) {
		return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "card %s is already closed", a.CardID)
	}
	if a.Action == adapterv1.CardReject {
		a.Values = nil
	} else if a.Values, err = cardValues(content, a.Values); err != nil {
		return invalid("%v", err)
	}
	ev.Content = mustJSON(a)
	ev.FallbackText = "[卡片] " + content.Title + " 已经答复"
	return nil
}

// mayAnswer 判断事件的发送者此刻能否答复卡片。权限申请里列出的是群主，失去群主身份后不能再答复。
func mayAnswer(ctx context.Context, tx store.Tx, room store.Room, c adapterv1.CardContent, ev protocol.Event, domain string) (bool, error) {
	m, err := tx.GetMember(ctx, room.ID, ev.Sender)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (!m.Active || m.IsBot)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if c.Kind == adapterv1.CardKindConfirm && c.Answerers.SiteAdmin != "" && ev.Sender == c.RequestedBy {
		return false, nil
	}
	if c.Answerers.SiteAdmin == domain && ev.SiteAdmin && fedid.Domain(ev.Sender) == domain {
		return true, nil
	}
	if !slices.Contains(c.Answerers.Users, ev.Sender) {
		return false, nil
	}
	return c.Answerers.SiteAdmin == "" || (m.Domain == domain && m.Role == string(adapterv1.MemberRoleOwner)), nil
}

// takeCardAnswer 采用一次已核对的答复：权限申请当场了结，执行确认交给后台执行。
func (e *Engine) takeCardAnswer(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event, now time.Time) error {
	a, _ := decodeContent[adapterv1.CardAnswerContent](ev)
	card, err := tx.GetCard(ctx, a.CardID)
	if err != nil {
		return err
	}
	return e.answerCard(ctx, tx, room, card, a, ev.Sender, now)
}

// answerCard 了结权限申请，或把执行确认标记为待执行；by 为空表示经授权页面答复。
func (e *Engine) answerCard(ctx context.Context, tx store.Tx, room *store.Room, card store.Card, a adapterv1.CardAnswerContent, by string, now time.Time) error {
	content, err := cardContent(card)
	if err != nil {
		return err
	}
	card.Action, card.AnsweredBy, card.Values, card.UpdatedAt = a.Action, by, string(mustJSON(a.Values)), now
	if a.Action == adapterv1.CardReject {
		return e.closeCard(ctx, tx, room, card, adapterv1.CardResult{Status: adapterv1.CardRejected, AnsweredBy: by}, now)
	}
	if content.Kind == adapterv1.CardKindGrant {
		t, err := tx.GetGrantTicketByCard(ctx, card.ID)
		if err != nil {
			return err
		}
		expires, err := e.grantTicket(ctx, tx, t, a.Values, cmp.Or(by, GrantBySite), now)
		if err != nil {
			return err
		}
		r := adapterv1.CardResult{Status: adapterv1.CardApproved, AnsweredBy: by, Values: a.Values}
		if !expires.IsZero() {
			r.ExpiresAt = &expires
		}
		return e.closeCard(ctx, tx, room, card, r, now)
	}
	card.Status, card.NextAt = string(adapterv1.CardAnswering), now
	call, err := tx.GetBotCallByCard(ctx, card.ID)
	if err != nil {
		return err
	}
	if call.Authority == authorityApproval && card.ID == call.CardID {
		return e.confirmApprovedCall(ctx, tx, room, card, content, call, now)
	}
	if call.Arguments, err = mergeArguments(call.Arguments, a.Values); err != nil {
		return err
	}
	call.Status, call.UpdatedAt = card.Status, now
	if err := tx.PutBotCall(ctx, call); err != nil {
		return err
	}
	return tx.PutCard(ctx, card)
}

// localCardAnswer 把本站用户的答复写入联邦；是否站长在写事务之外向站点确认。
func (e *Engine) localCardAnswer(ctx context.Context, ev adapterv1.OutboxEvent) error {
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	u, err := e.site.GetLocalUser(ctx, ev.ActorLocalUserID)
	if err != nil {
		return siteError(err)
	}
	if err := e.checkDelegatedAnswer(ctx, ev, u.IsSiteAdmin && !u.IsShadow && !u.IsBot); err != nil {
		return err
	}
	fallback := ev.FallbackText
	if strings.TrimSpace(fallback) == "" {
		fallback = "[卡片] 已经答复"
	}
	return e.emitLocal(ctx, ev, protocol.Event{
		Type: ev.EventType, Sender: actor, TxnID: ev.TxnID, Content: ev.Payload, FallbackText: fallback, SiteAdmin: u.IsSiteAdmin && !u.IsShadow,
	})
}

// closeExpiredCards 由持有方定期关闭到期仍无人答复的卡片。
func (e *Engine) closeExpiredCards(ctx context.Context) {
	now := e.now()
	var expired []store.Card
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		expired, err = tx.ListExpiredCards(ctx, now)
		return err
	}); err != nil {
		e.log.Error("list expired cards", "error", err)
		return
	}
	for _, c := range expired {
		if err := e.updateCard(ctx, c.ID, adapterv1.CardPending, func(tx store.Tx, room *store.Room, card store.Card) error {
			return e.closeCard(ctx, tx, room, card, adapterv1.CardResult{Status: adapterv1.CardExpired}, now)
		}); err != nil {
			e.log.Warn("close expired card failed", "card", c.ID, "error", err)
		}
	}
}

// updateCard 在卡片仍处于 status 且房间仍由本站持有时执行 fn，随后唤醒投递。
func (e *Engine) updateCard(ctx context.Context, cardID string, status adapterv1.CardStatus, fn func(tx store.Tx, room *store.Room, card store.Card) error) error {
	var servers []store.RoomServer
	err := e.store.Update(ctx, func(tx store.Tx) error {
		servers = nil
		card, err := tx.GetCard(ctx, cardID)
		if err != nil || card.Status != string(status) {
			return err
		}
		room, err := tx.GetRoom(ctx, card.RoomID)
		if err != nil || room.Role != store.RoleOwner || room.State == store.RoomArchived {
			return err
		}
		if err := fn(tx, &room, card); err != nil {
			return err
		}
		servers, err = tx.ListRoomServers(ctx, room.ID)
		return err
	})
	if err != nil {
		return err
	}
	e.wakeRoom(servers)
	return nil
}

// wakeRoom 在定序后唤醒写站点与投递。
func (e *Engine) wakeRoom(servers []store.RoomServer) {
	e.wakeApply()
	for _, rs := range servers {
		e.wakeDeliver(rs.Server)
	}
}

// applyCard 把持有方生成的卡片写入本站。机器人可能是本站用户，因此不走普通消息的回声判断。
func (e *Engine) applyCard(ctx context.Context, local string, ev protocol.Event) error {
	remote := fedid.Domain(ev.Sender) != e.domain
	if remote {
		if err := e.ensureShadowWithBot(ctx, ev.Sender, true); err != nil {
			return err
		}
	}
	eventType, content, replyTo := ev.Type, ev.Content, ""
	if c, ok := decodeContent[adapterv1.CardContent](ev); ok && e.capable(adapterv1.CapabilityExtCard) {
		if c.Image != nil && c.Image.MediaID != "" {
			c.Image.URL = e.signMediaURL(c.Image.MediaID)
			content = mustJSON(c)
		}
		if e.capable(adapterv1.CapabilityCoreReply) {
			replyTo = c.ReplyTo
		}
	} else {
		eventType, content = adapterv1.EventMessageText, mustJSON(adapterv1.TextMessageContent{Body: ev.FallbackText})
	}
	rec, err := e.site.WriteMessage(ctx, local, adapterv1.WriteMessageRequest{
		FederationID: ev.ID, Seq: ev.Seq, SenderFederationID: ev.Sender, EventType: eventType, Content: content,
		FallbackText: ev.FallbackText, ReplyToFederationID: replyTo, OriginTS: ev.OriginTS,
	})
	if err := e.classifyWriteError(ctx, err, ev.Sender, remote); err != nil {
		return err
	}
	return e.recordMessage(ctx, ev, rec)
}

// applyCardResult 把答复与结果更新到本站的卡片消息。
func (e *Engine) applyCardResult(ctx context.Context, room store.Room, local string, ev protocol.Event) error {
	if !e.capable(adapterv1.CapabilityExtCard) {
		return nil
	}
	c, ok := decodeContent[adapterv1.CardCloseContent](ev)
	if !ok {
		return permanent("INVALID_EVENT", "invalid card result")
	}
	if ev.Type == adapterv1.EventExtCardAnswer {
		c.Status, c.AnsweredBy, c.At = adapterv1.CardAnswering, ev.Sender, optionalTime(time.UnixMilli(ev.OriginTS).UTC())
	}
	var created protocol.Event
	err := e.store.View(ctx, func(tx store.Tx) error {
		stored, err := tx.GetEventByID(ctx, c.CardID)
		if err != nil {
			return err
		}
		if stored.RoomID != room.ID || stored.Type != adapterv1.EventExtCardCreate {
			return store.ErrNotFound
		}
		if created, err = decodeEvent(stored); err != nil {
			return err
		}
		redacted, err := anyRedacted(ctx, tx, room.ID, stored.Seq, ev.Seq, map[string]bool{c.CardID: true})
		if err == nil && redacted != "" {
			return store.ErrNotFound
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil // 卡片早于本站加入点，或已被撤回。
	}
	if err != nil {
		return err
	}
	state := adapterv1.CardState{Result: &c.CardResult}
	if json.Unmarshal(created.Content, &state.CardContent) != nil {
		return permanent("INVALID_EVENT", "invalid card %s", c.CardID)
	}
	if state.Image != nil && state.Image.MediaID != "" {
		state.Image.URL = e.signMediaURL(state.Image.MediaID)
	}
	_, err = e.site.EditMessage(ctx, local, c.CardID, adapterv1.EditMessageRequest{
		EditFederationID: ev.ID, SenderFederationID: created.Sender, Seq: ev.Seq, Content: mustJSON(state), FallbackText: ev.FallbackText,
	})
	if site.IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return e.classifyWriteError(ctx, err, created.Sender, fedid.Domain(created.Sender) != e.domain)
}
