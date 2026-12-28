package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	// callWindow 是一句话能作为机器人行动依据的时长；过后要重新说。
	callWindow = 10 * time.Minute
	// callCardTTL 是执行确认等待答复的时长。
	callCardTTL = 30 * time.Minute
	// callRetryWindow 是答复后站点一直没有回应时放弃执行的时长。
	callRetryWindow = 10 * time.Minute
	// maxDirectCalls 与 maxCallCards 是同一句话最多直接执行的次数与发出的卡片数，够撤回一串刷屏，又不会被无限沿用。
	maxDirectCalls = 20
	maxCallCards   = 5
	// defaultApprove 是站点没有给出按钮文字时的说法。
	defaultApprove = "确认"
)

// botCall 是一次执行经核对后的上下文。
type botCall struct {
	bot, id   string
	function  adapterv1.BotFunction
	room      store.Room
	asker     store.Member
	messageID string
}

// checkCaller 核对机器人的授权与叫它的人的资格；提出时与执行前各核对一次。
func (e *Engine) checkCaller(ctx context.Context, tx store.Tx, room store.Room, bot, askedBy string, f adapterv1.BotFunction, now time.Time) (store.Member, error) {
	none := store.Member{}
	deny := func(format string, args ...any) (store.Member, error) {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, format, args...)
	}
	grants, err := tx.ListGrants(ctx, bot)
	if err != nil {
		return none, err
	}
	if _, ok := activeGrant(grants, f, room.ID, now); !ok {
		return deny("%s has not been granted %s in %s", bot, f.Name, room.ID)
	}
	asker, err := tx.GetMember(ctx, room.ID, askedBy)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return none, err
	}
	if err != nil || !asker.Active || asker.IsBot {
		return deny("%s is not a member of %s", askedBy, room.ID)
	}
	if f.Ask != adapterv1.FunctionAskLocalUser && !isRoomAdmin(asker.Role) {
		return deny("%s is not an admin of %s", askedBy, room.ID)
	}
	if f.Ask != adapterv1.FunctionAskRoomAdmin && asker.Domain != e.domain {
		return deny("only members of the owning server may ask for %s", f.Name)
	}
	return asker, nil
}

// authorizeCall 按本房间的日志核对机器人凭哪句话行事（ADR-0019），不采信机器人所在站点的说法。
func (e *Engine) authorizeCall(ctx context.Context, tx store.Tx, bot, roomID, messageID string, f adapterv1.BotFunction, now time.Time) (botCall, error) {
	none := botCall{}
	deny := func(format string, args ...any) (botCall, error) {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, format, args...)
	}
	room, err := e.checkGrantRoom(ctx, tx, bot, roomID)
	if err != nil {
		return none, err
	}
	stored, msg, err := roomText(ctx, tx, room.ID, messageID)
	if err != nil {
		return none, err
	}
	if age := now.Sub(time.UnixMilli(stored.OriginTS)); age > callWindow || age < -callWindow {
		return deny("message %s is too old to act on", stored.ID)
	}
	asker, err := e.checkCaller(ctx, tx, room, bot, stored.Sender, f, now)
	if err != nil {
		return none, err
	}
	if addressed, err := addressesBot(ctx, tx, room.ID, msg, bot); err != nil {
		return none, err
	} else if !addressed {
		return deny("message %s does not address %s", stored.ID, bot)
	}
	// 撤回了的话不再算数；只需从它之后查起。
	redacted, err := anyRedacted(ctx, tx, room.ID, stored.Seq, room.LastSeq, map[string]bool{stored.ID: true})
	if err != nil {
		return none, err
	}
	if redacted != "" {
		return deny("message %s was taken back", stored.ID)
	}
	direct, cards, err := tx.CountBotCalls(ctx, stored.ID)
	if err != nil {
		return none, err
	}
	if (f.Risk == adapterv1.FunctionRiskWrite && direct >= maxDirectCalls) || (f.Risk != adapterv1.FunctionRiskWrite && cards >= maxCallCards) {
		return deny("message %s has already been acted on", stored.ID)
	}
	return botCall{bot: bot, function: f, room: room, asker: asker, messageID: messageID}, nil
}

// CallBotFunction 实现执行端点：核对后直接执行，或发出确认卡片等叫机器人的人答复。
func (e *Engine) CallBotFunction(ctx context.Context, origin, bot string, req protocol.CallRequest) (protocol.CallState, *protocol.Error) {
	none := protocol.CallState{}
	if perr := e.checkBotOrigin(ctx, origin, bot); perr != nil {
		return none, perr
	}
	invalid := func(format string, args ...any) (protocol.CallState, *protocol.Error) {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, format, args...)
	}
	if _, domain, err := fedid.ParseULIDRef(req.ID); err != nil || domain != origin {
		return invalid("call id must be a ULID of the bot's server")
	}
	if req.Room == "" || req.MessageID == "" || len(req.Arguments) > protocol.MaxCallArgumentsBytes {
		return invalid("room and message_id are required and arguments must not exceed %d bytes", protocol.MaxCallArgumentsBytes)
	}
	if len(req.Arguments) == 0 {
		req.Arguments = json.RawMessage("{}")
	}
	if state, found, err := e.existingCall(ctx, bot, req); err != nil {
		return none, e.protocolError(err, "bot_call")
	} else if found {
		return state, nil
	}
	functions, err := e.functions(ctx)
	if err != nil {
		return none, e.protocolError(err, "bot_call")
	}
	f, ok := findFunction(functions, req.Function)
	if !ok {
		return invalid("unknown function %q", req.Function)
	}
	args, err := parseArguments(f, req.Arguments)
	if err != nil {
		return invalid("%v", err)
	}
	// 预览要访问站点，不能放在写事务里：先核对一次，写入前再核对一次。
	var call botCall
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		if call, err = e.authorizeCall(ctx, tx, bot, req.Room, req.MessageID, f, e.now()); err != nil || !isBuiltin(f.Name) {
			return err
		}
		if _, content, err := builtinEvent(f.Name, call.room, args, e.now()); err != nil {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%v", err)
		} else if f.Name == fnKick || f.Name == fnMute {
			var p adapterv1.GovernanceMemberPayload
			if json.Unmarshal(content, &p) == nil && p.TargetFederationID != "" {
				if target, err := tx.GetMember(ctx, call.room.ID, p.TargetFederationID); err == nil && target.Active &&
					target.Role == string(adapterv1.MemberRoleOwner) && call.asker.Role != string(adapterv1.MemberRoleOwner) {
					return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "admin cannot moderate room owner")
				}
			}
		}
		return nil
	}); err != nil {
		return none, e.protocolError(err, "bot_call")
	}
	call.id = req.ID
	preview, err := e.previewCall(ctx, call, args, req.Arguments)
	if err != nil {
		return none, e.protocolError(err, "bot_call")
	}
	if f.Risk == adapterv1.FunctionRiskWrite {
		return e.performDirect(ctx, call, req, args, preview)
	}
	return e.proposeCall(ctx, call, req, args, preview)
}

// existingCall 返回同一 ID 已有的执行；内容与首次不同时返回错误。
func (e *Engine) existingCall(ctx context.Context, bot string, req protocol.CallRequest) (protocol.CallState, bool, error) {
	var (
		state protocol.CallState
		found bool
	)
	err := e.store.View(ctx, func(tx store.Tx) error {
		c, err := tx.GetBotCall(ctx, req.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// 答复后保存的是实际采用的参数，不再与请求比较。
		answered := c.CardID != "" && c.Status != string(adapterv1.CardPending)
		if c.Bot != bot || c.RoomID != req.Room || c.Function != req.Function || c.MessageID != req.MessageID ||
			(!answered && !sameJSON(c.Arguments, req.Arguments)) {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "call %s was made with different content", req.ID)
		}
		state, found = callState(c), true
		return nil
	})
	return state, found, err
}

func callState(c store.BotCall) protocol.CallState {
	return protocol.CallState{ID: c.ID, Status: c.Status, CardID: c.CardID, Note: c.Note}
}

func sameJSON(a string, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal(b, &y) == nil && bytes.Equal(mustJSON(x), mustJSON(y))
}

// previewCall 取得一次执行的说法：自带功能由边车生成，站点功能由站点给出。
func (e *Engine) previewCall(ctx context.Context, call botCall, args map[string]any, raw json.RawMessage) (functionPreview, error) {
	if isBuiltin(call.function.Name) {
		return e.previewBuiltin(ctx, call.function.Name, args), nil
	}
	req, err := e.siteCall(ctx, call.id, call.bot, call.asker.UserID, call.room.ID, raw)
	if err != nil {
		return functionPreview{}, err
	}
	p, err := e.site.PreviewBotFunction(ctx, call.function.Name, req)
	if err != nil {
		if site.IsRetryable(err) {
			return functionPreview{}, protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "site is unavailable")
		}
		return functionPreview{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "site refused the call: %v", err)
	}
	if p.Title = singleLine(p.Title, maxCardTitleBytes); p.Title == "" {
		p.Title = call.function.Title
	}
	if p.Image != nil {
		if (p.Image.User == "") == (p.Image.MediaID == "") {
			p.Image = nil
		} else if p.Image.MediaID != "" {
			id, err := e.qualifyMediaID(p.Image.MediaID)
			if err != nil || fedid.Domain(id) != e.domain || p.Image.Alt == "" {
				p.Image = nil
			} else {
				p.Image = &adapterv1.CardImage{MediaID: id, Alt: singleLine(p.Image.Alt, maxCardTitleBytes)}
			}
		}
	}
	if len(p.Fields) == 0 {
		p.Fields = argumentFields(call.function, args)
	}
	return functionPreview{BotFunctionPreview: p, function: call.function.Title}, nil
}

// siteCall 生成预览与执行站点功能的请求。
func (e *Engine) siteCall(ctx context.Context, id, bot, askedBy, roomID string, args json.RawMessage) (adapterv1.BotFunctionCall, error) {
	actor, _, err := fedid.ParseUser(askedBy)
	if err != nil {
		return adapterv1.BotFunctionCall{}, err
	}
	var local string
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		local, err = tx.GetLocalRoomID(ctx, roomID)
		return err
	}); err != nil {
		return adapterv1.BotFunctionCall{}, err
	}
	return adapterv1.BotFunctionCall{CallID: id, BotFederationID: bot, ActorLocalUserID: actor, LocalRoomID: local, Arguments: args}, nil
}

// argumentFields 逐项列出不能修改的参数。
func argumentFields(f adapterv1.BotFunction, args map[string]any) []adapterv1.CardField {
	var out []adapterv1.CardField
	for _, name := range parameterOrder(f.Parameters) {
		s := f.Parameters.Properties[name]
		v, ok := args[name]
		if !ok || s.Editable {
			continue
		}
		var value string
		switch v := v.(type) {
		case bool:
			value = "否"
			if v {
				value = "是"
			}
		case []any:
			parts := make([]string, 0, len(v))
			for _, item := range v {
				parts = append(parts, fmt.Sprint(item))
			}
			value = strings.Join(parts, "、")
		default:
			value = fmt.Sprint(v)
		}
		out = append(out, adapterv1.CardField{Label: parameterLabel(name, s), Value: value})
	}
	return out
}

func parameterLabel(name string, s adapterv1.ParameterSchema) string {
	if s.Title != "" {
		return singleLine(s.Title, 64)
	}
	return name
}

// truncateValue 截短过长的明细并注明原长度，避免用户以为看到了全部。
func truncateValue(v string) string {
	r := []rune(strings.TrimSpace(strings.ToValidUTF8(v, "")))
	if len(r) <= maxCardValueRunes {
		return string(r)
	}
	return fmt.Sprintf("%s…（共 %d 字）", string(r[:maxCardValueRunes]), len(r))
}

// confirmCard 生成执行确认的卡片内容。
func confirmCard(call botCall, args map[string]any, p functionPreview, now time.Time) adapterv1.CardContent {
	approve := adapterv1.CardAction{ID: adapterv1.CardApprove, Text: singleLine(p.Approve, 32)}
	if approve.Text == "" {
		approve.Text = defaultApprove
	}
	if call.function.Risk == adapterv1.FunctionRiskDanger {
		approve.Style = "danger"
	}
	c := adapterv1.CardContent{
		Version: adapterv1.CardVersion, Kind: adapterv1.CardKindConfirm, Title: p.Title, Image: p.Image, Blocks: []adapterv1.CardBlock{},
		Actions:   []adapterv1.CardAction{approve, {ID: adapterv1.CardReject, Text: "算了"}},
		Answerers: adapterv1.CardAnswerers{Users: []string{call.asker.UserID}}, RequestedBy: call.asker.UserID,
		ExpiresAt: now.Add(callCardTTL).Truncate(time.Second), ReplyTo: call.messageID, Function: p.function, Subject: p.subject,
	}
	if len(p.Fields) > 0 {
		items := make([]adapterv1.CardField, 0, len(p.Fields))
		for _, f := range p.Fields {
			items = append(items, adapterv1.CardField{Label: singleLine(f.Label, 64), Value: truncateValue(f.Value), At: f.At})
		}
		c.Blocks = append(c.Blocks, adapterv1.CardBlock{Type: adapterv1.CardBlockFields, Items: items})
	}
	if p.timed {
		c.Blocks = append(c.Blocks, adapterv1.CardBlock{
			Type: adapterv1.CardBlockText, Text: "点「" + approve.Text + "」后马上执行，从那时开始计时。点「算了」只取消这一次。",
		})
	}
	for _, name := range parameterOrder(call.function.Parameters) {
		s := call.function.Parameters.Properties[name]
		v, ok := args[name]
		if !ok || !s.Editable {
			continue
		}
		b := adapterv1.CardBlock{ID: name, Label: parameterLabel(name, s), Value: mustJSON(v)}
		switch {
		case s.Type == "boolean":
			b.Type = adapterv1.CardBlockSwitch
		case s.Type == "integer" || s.Type == "number":
			b.Type, b.Min, b.Max = adapterv1.CardBlockNumber, s.Minimum, s.Maximum
		case len(s.Enum) > 0:
			b.Type = adapterv1.CardBlockChoice
			for _, o := range s.Enum {
				b.Options = append(b.Options, adapterv1.CardOption{ID: o, Text: o})
			}
		default:
			b.Type, b.MaxLength = adapterv1.CardBlockInput, s.MaxLength
			if b.MaxLength == 0 {
				b.MaxLength = 2000
			}
		}
		c.Blocks = append(c.Blocks, b)
	}
	return c
}

// mergeArguments 用答复者填写的值替换对应参数。
func mergeArguments(args string, values map[string]json.RawMessage) (string, error) {
	if len(values) == 0 {
		return args, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		return "", err
	}
	for name, v := range values {
		m[name] = v
	}
	return string(mustJSON(m)), nil
}

func (c botCall) record(req protocol.CallRequest, p functionPreview, now time.Time) store.BotCall {
	return store.BotCall{
		ID: c.id, Bot: c.bot, RoomID: c.room.ID, Function: c.function.Name, Arguments: string(req.Arguments), AskedBy: c.asker.UserID,
		MessageID: c.messageID, Summary: p.Title, CreatedAt: now, UpdatedAt: now,
	}
}

// proposeCall 发出确认卡片。
func (e *Engine) proposeCall(ctx context.Context, call botCall, req protocol.CallRequest, args map[string]any, p functionPreview) (protocol.CallState, *protocol.Error) {
	var (
		state   protocol.CallState
		servers []store.RoomServer
	)
	now := e.now()
	asker := e.displayName(ctx, call.asker.UserID)
	err := e.store.Update(ctx, func(tx store.Tx) error {
		checked, err := e.authorizeCall(ctx, tx, call.bot, call.room.ID, call.messageID, call.function, now)
		if err != nil {
			return err
		}
		if c, err := tx.GetBotCall(ctx, call.id); err == nil {
			state = callState(c)
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		content := confirmCard(call, args, p, now)
		rec := call.record(req, p, now)
		fallback := "[卡片] " + content.Title + " 等" + asker + "确认"
		if rec.CardID, err = e.issueCard(ctx, tx, &checked.room, call.bot, content, fallback, now); err != nil {
			return err
		}
		rec.Status = string(adapterv1.CardPending)
		if err := tx.PutBotCall(ctx, rec); err != nil {
			return err
		}
		state = callState(rec)
		servers, err = tx.ListRoomServers(ctx, checked.room.ID)
		return err
	})
	if err != nil {
		return protocol.CallState{}, e.protocolError(err, "bot_call")
	}
	e.wakeRoom(servers)
	return state, nil
}

// performDirect 立即执行不需要确认的功能；只有边车自带的功能可以这样做。
func (e *Engine) performDirect(ctx context.Context, call botCall, req protocol.CallRequest, args map[string]any, p functionPreview) (protocol.CallState, *protocol.Error) {
	var (
		state   protocol.CallState
		servers []store.RoomServer
	)
	now := e.now()
	err := e.store.Update(ctx, func(tx store.Tx) error {
		checked, err := e.authorizeCall(ctx, tx, call.bot, call.room.ID, call.messageID, call.function, now)
		if err != nil {
			return err
		}
		if c, err := tx.GetBotCall(ctx, call.id); err == nil {
			state = callState(c)
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		rec := call.record(req, p, now)
		rec.Status = string(adapterv1.CardDone)
		if err := e.performBuiltin(ctx, tx, &checked.room, call.bot, checked.asker, call.function.Name, args, p.done, now); err != nil {
			var pe *protocol.Error
			if !errors.As(err, &pe) || pe.Retryable {
				return err
			}
			rec.Status, rec.Note = string(adapterv1.CardFailed), failureNote(pe)
		}
		if err := tx.PutBotCall(ctx, rec); err != nil {
			return err
		}
		state = callState(rec)
		servers, err = tx.ListRoomServers(ctx, checked.room.ID)
		return err
	})
	if err != nil {
		return protocol.CallState{}, e.protocolError(err, "bot_call")
	}
	e.wakeRoom(servers)
	return state, nil
}

// performBuiltin 由持有方定序自带功能对应的事件；失败时事务内不留下任何改动。
func (e *Engine) performBuiltin(ctx context.Context, tx store.Tx, room *store.Room, bot string, asker store.Member, name string, args map[string]any, done string, now time.Time) error {
	eventType, content, err := builtinEvent(name, *room, args, now)
	if errors.Is(err, errMuteOver) {
		return protocol.Errorf(http.StatusConflict, codeMuteOver, false, "%v", err)
	}
	if err != nil {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%v", err)
	}
	if err := tx.Savepoint(ctx, func() error {
		_, _, err := e.sequenceFor(ctx, tx, *room, protocol.Event{
			ID: fedid.NewEventID(e.domain, now), Type: eventType, Room: room.ID, Sender: bot,
			OriginTS: now.UnixMilli(), Content: content, FallbackText: done,
		}, &asker, now)
		return err
	}); err != nil {
		return err
	}
	*room, err = tx.GetRoom(ctx, room.ID)
	return err
}

// codeMuteOver 只在本包内区分失败原因，不返回给对端。
const codeMuteOver = "MUTE_OVER"

// failureNote 把执行失败的原因翻译成给成员看的说明。
func failureNote(pe *protocol.Error) string {
	switch pe.Code {
	case codeMuteOver:
		return "原定的解除时间已经过了"
	case protocol.CodeSenderNotMember:
		return "对方已经不在聊天室里"
	case protocol.CodePermissionDenied:
		return "没有权限这样做"
	case protocol.CodeContentTooLarge:
		return "内容太长"
	}
	if pe.Status == http.StatusNotFound {
		return "找不到要处理的内容"
	}
	return "没有做成"
}

// cardStep 执行一张已经同意的确认卡片；返回是否还有进展。
func (e *Engine) cardStep(ctx context.Context) bool {
	var due []store.Card
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		due, err = tx.ListDueCards(ctx, e.now())
		return err
	}); err != nil {
		e.log.Error("list answered cards", "error", err)
		return false
	}
	progressed := false
	for _, card := range due {
		if err := e.executeCard(ctx, card); err != nil {
			e.log.Warn("execute answered card failed, will retry", "card", card.ID, "error", err)
			e.retryCard(ctx, card)
			continue
		}
		progressed = true
	}
	return progressed
}

// retryCard 安排稍后重试；站点一直没有回应时放弃，避免很久以后突然执行。
func (e *Engine) retryCard(ctx context.Context, card store.Card) {
	now := e.now()
	err := e.updateCard(ctx, card.ID, adapterv1.CardAnswering, func(tx store.Tx, room *store.Room, card store.Card) error {
		if now.Sub(card.UpdatedAt) >= callRetryWindow {
			return e.closeCard(ctx, tx, room, card, cardResult(card, adapterv1.CardFailed, "站点没有回应"), now)
		}
		card.NextAt = now.Add(max(e.base, time.Second) * 5)
		return tx.PutCard(ctx, card)
	})
	if err != nil {
		e.log.Error("reschedule answered card", "card", card.ID, "error", err)
	}
}

// cardResult 生成带有答复者与采用值的结果。
func cardResult(card store.Card, status adapterv1.CardStatus, note string) adapterv1.CardResult {
	r := adapterv1.CardResult{Status: status, AnsweredBy: card.AnsweredBy, Note: note}
	_ = json.Unmarshal([]byte(card.Values), &r.Values) // 由本站写入，必为合法 JSON。
	return r
}

// noteRevoked 是确认期间授权已经收回或到期时的说明。
const noteRevoked = "权限已收回，这次操作不会执行"

// grantGone 判断一次执行所需的授权是否已经不在。
func (e *Engine) grantGone(ctx context.Context, tx store.Tx, call store.BotCall, f adapterv1.BotFunction, now time.Time) (bool, error) {
	grants, err := tx.ListGrants(ctx, call.Bot)
	if err != nil {
		return false, err
	}
	_, ok := activeGrant(grants, f, call.RoomID, now)
	return !ok, nil
}

// executeCard 再次核对后执行，并公布结果。返回错误表示应稍后重试。
func (e *Engine) executeCard(ctx context.Context, card store.Card) error {
	var call store.BotCall
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		call, err = tx.GetBotCallByCard(ctx, card.ID)
		return err
	}); err != nil {
		return err
	}
	finish := func(status adapterv1.CardStatus, note string) error {
		return e.updateCard(ctx, card.ID, adapterv1.CardAnswering, func(tx store.Tx, room *store.Room, card store.Card) error {
			return e.closeCard(ctx, tx, room, card, cardResult(card, status, note), e.now())
		})
	}
	functions, err := e.functions(ctx)
	if err != nil {
		return err
	}
	f, ok := findFunction(functions, call.Function)
	if !ok {
		return finish(adapterv1.CardFailed, "这项功能已经关闭")
	}
	args, err := parseArguments(f, json.RawMessage(call.Arguments))
	if err != nil {
		return finish(adapterv1.CardFailed, "填写的内容不符合要求")
	}
	if isBuiltin(f.Name) {
		p := e.previewBuiltin(ctx, f.Name, args)
		return e.updateCard(ctx, card.ID, adapterv1.CardAnswering, func(tx store.Tx, room *store.Room, card store.Card) error {
			now := e.now()
			if revoked, err := e.grantGone(ctx, tx, call, f, now); err != nil || revoked {
				if err != nil {
					return err
				}
				return e.closeCard(ctx, tx, room, card, cardResult(card, adapterv1.CardWithdrawn, noteRevoked), now)
			}
			asker, err := e.checkCaller(ctx, tx, *room, call.Bot, call.AskedBy, f, now)
			if err == nil {
				err = e.performBuiltin(ctx, tx, room, call.Bot, asker, f.Name, args, p.done, now)
			}
			r := cardResult(card, adapterv1.CardDone, p.done)
			if muted, _ := args["muted"].(bool); err == nil && f.Name == fnMute && muted {
				until, _ := muteUntil(args, now)
				r.EffectUntil = optionalTime(until)
			}
			var pe *protocol.Error
			if errors.As(err, &pe) && !pe.Retryable {
				r.Status, r.Note = adapterv1.CardFailed, failureNote(pe)
			} else if err != nil {
				return err
			}
			if cur, err := tx.GetCard(ctx, card.ID); err != nil || cur.Status != card.Status {
				return err // 执行本身已经让卡片了结，例如把机器人自己请了出去。
			}
			return e.closeCard(ctx, tx, room, card, r, now)
		})
	}

	var (
		denied  *protocol.Error
		revoked bool
	)
	err = e.store.View(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, call.RoomID)
		if err != nil {
			return err
		}
		if revoked, err = e.grantGone(ctx, tx, call, f, e.now()); err != nil || revoked {
			return err
		}
		_, err = e.checkCaller(ctx, tx, room, call.Bot, call.AskedBy, f, e.now())
		return err
	})
	if revoked {
		return finish(adapterv1.CardWithdrawn, noteRevoked)
	}
	if errors.As(err, &denied) && !denied.Retryable {
		return finish(adapterv1.CardFailed, failureNote(denied))
	}
	if err != nil {
		return err
	}
	req, err := e.siteCall(ctx, call.ID, call.Bot, call.AskedBy, call.RoomID, json.RawMessage(call.Arguments))
	if err != nil {
		return err
	}
	res, err := e.site.ExecuteBotFunction(ctx, f.Name, req)
	switch {
	case err != nil && site.IsRetryable(err):
		return err
	case err != nil:
		e.log.Warn("site refused bot function", "function", f.Name, "call", call.ID, "error", err)
		return finish(adapterv1.CardFailed, "站点没有同意执行")
	case res.Status != adapterv1.CardDone:
		return finish(adapterv1.CardFailed, res.Note)
	}
	return finish(adapterv1.CardDone, res.Note)
}
