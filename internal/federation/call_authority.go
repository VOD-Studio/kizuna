package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	authorityApproval  = "approval"
	authorityDelegated = "delegated"
	callApprover       = "群主或对方站长"
)

var errGrantGone = errors.New("bot grant no longer valid")

func (c botCall) direct() bool {
	return c.authority == "" && c.function.Risk == adapterv1.FunctionRiskWrite
}

func activeCaller(ctx context.Context, tx store.Tx, room, sender string) (store.Member, error) {
	m, err := tx.GetMember(ctx, room, sender)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (!m.Active || m.IsBot)) {
		return store.Member{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s must be a human member of %s", sender, room)
	}
	return m, err
}

func (e *Engine) canDirect(m store.Member, f adapterv1.BotFunction) bool {
	switch f.Ask {
	case adapterv1.FunctionAskRoomAdmin:
		return isRoomAdmin(m.Role)
	case adapterv1.FunctionAskLocalUser:
		return m.Domain == e.domain
	case adapterv1.FunctionAskLocalAdmin:
		return m.Domain == e.domain && isRoomAdmin(m.Role)
	}
	return false
}

// authorizeCaller 只信持有方日志中的发话人。对端签名可证明自己站内的管理员身份，但不是群管身份。
func (e *Engine) authorizeCaller(ctx context.Context, tx store.Tx, call *botCall, sender string, req protocol.CallRequest, now time.Time) error {
	if req.Operator != "" && (req.Operator != sender || fedid.Domain(sender) != fedid.Domain(call.bot)) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "operator must be the original speaker on the bot's server")
	}
	m, err := activeCaller(ctx, tx, call.room.ID, sender)
	if err != nil {
		return err
	}
	grants, err := tx.ListGrants(ctx, call.bot)
	if err != nil {
		return err
	}
	f := call.function
	matches := selectGrants(grants, f, call.room.ID, now)
	if matches.best == nil {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s has not been granted %s in %s", call.bot, f.Name, call.room.ID)
	}
	call.asker, call.grantID = m, matches.best.ID
	if e.canDirect(m, f) {
		return nil
	}
	if isBuiltin(f.Name) && req.RequestApproval {
		if req.Operator != "" && matches.delegated != nil {
			call.authority, call.grantID = authorityDelegated, matches.delegated.ID
			return nil
		}
		if f.Approval {
			call.authority = authorityApproval
			return nil
		}
	}
	return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s does not satisfy %s for %s and has no applicable delegation or approval route", sender, f.Ask, f.Name)
}

// 预览与写入之间不能从个人确认换成无确认执行，也不能悄悄换一份授权。
func (e *Engine) reauthorize(ctx context.Context, tx store.Tx, call botCall, req protocol.CallRequest, now time.Time) (botCall, error) {
	current, err := e.authorizeCall(ctx, tx, call.bot, req, call.function, now)
	if err == nil && (current.grantID != call.grantID || current.authority != call.authority) {
		return botCall{}, protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "permission changed during preview; request again")
	}
	return current, err
}

// executionActor 只复核提案时选定的路径，不在执行阶段补选其他授权或切换为审批。
func (e *Engine) executionActor(ctx context.Context, tx store.Tx, call store.BotCall, card store.Card, f adapterv1.BotFunction, now time.Time) (store.Member, error) {
	room, err := e.checkGrantRoom(ctx, tx, call.Bot, call.RoomID)
	if err != nil {
		return store.Member{}, err
	}
	m, err := activeCaller(ctx, tx, room.ID, call.AskedBy)
	if err != nil {
		return store.Member{}, err
	}
	grants, err := tx.ListGrants(ctx, call.Bot)
	if err != nil {
		return store.Member{}, err
	}
	for _, g := range grants {
		if g.ID != call.GrantID || !validGrant(g, f, room.ID, now) {
			continue
		}
		if call.Authority == "" {
			if e.canDirect(m, f) {
				return m, nil
			}
			return store.Member{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "the speaker is no longer eligible for %s", f.Name)
		}
		if !isBuiltin(f.Name) || card.AnsweredBy != m.UserID {
			break
		}
		switch call.Authority {
		case authorityDelegated:
			if f.Delegation && g.Delegated && m.Domain == fedid.Domain(call.Bot) {
				return m, nil
			}
		case authorityApproval:
			if f.Approval && card.ID == call.ConfirmationID {
				return m, nil
			}
		}
		break
	}
	return store.Member{}, errGrantGone
}

// frozenArguments 展示原始目标标识及参数，避免同名成员或预览文案掩盖审批对象。
func frozenArguments(f adapterv1.BotFunction, args map[string]any) adapterv1.CardBlock {
	b := adapterv1.CardBlock{Type: adapterv1.CardBlockFields}
	for _, name := range parameterOrder(f.Parameters) {
		if v, ok := args[name]; ok {
			value, plain := v.(string)
			if !plain {
				value = string(mustJSON(v))
			}
			b.Items = append(b.Items, adapterv1.CardField{Label: parameterLabel(name, f.Parameters.Properties[name]), Value: value})
		}
	}
	return b
}

// confirmApprovedCall 在同一个写事务内移交答复权。原卡保留作最终回执，不能被后台当成已确认的执行。
func (e *Engine) confirmApprovedCall(ctx context.Context, tx store.Tx, room *store.Room, card store.Card, content adapterv1.CardContent, call store.BotCall, now time.Time) error {
	card.NextAt = time.Time{}
	if err := tx.PutCard(ctx, card); err != nil {
		return err
	}
	content.Answerers = adapterv1.CardAnswerers{Users: []string{call.AskedBy}}
	content.Title = call.Summary
	content.Actions[0].Text, content.Actions[1].Text = "确认执行", "算了"
	content.Blocks[len(content.Blocks)-1].Text = "本次操作已获单次批准。请核对操作对象和参数，确认后才执行。"
	id, err := e.issueCard(ctx, tx, room, call.Bot, content, "[卡片] "+content.Title+" 已获单次批准，等待发起人确认", now)
	if err != nil {
		return err
	}
	call.ConfirmationID, call.UpdatedAt = id, now
	return tx.PutBotCall(ctx, call)
}

// checkDelegatedAnswer 防止来源站管理员在确认前失去资格后继续用委托；拒绝操作不受限制。
func (e *Engine) checkDelegatedAnswer(ctx context.Context, ev adapterv1.OutboxEvent, admin bool) error {
	var answer adapterv1.CardAnswerContent
	if err := json.Unmarshal(ev.Payload, &answer); err != nil {
		return permanent(protocol.CodeInvalidRequest, "invalid card answer: %v", err)
	}
	if admin || answer.Action != adapterv1.CardApprove {
		return nil
	}
	return e.store.View(ctx, func(tx store.Tx) error {
		stored, err := tx.GetEventByID(ctx, answer.CardID)
		if errors.Is(err, store.ErrNotFound) {
			return permanent(protocol.CodeInvalidRequest, "missing card %s", answer.CardID)
		}
		if err != nil {
			return err
		}
		created, err := decodeEvent(stored)
		if err != nil {
			return err
		}
		content, ok := decodeContent[adapterv1.CardContent](created)
		if !ok || content.RequireOriginAdmin {
			return permanent(protocol.CodePermissionDenied, "a current site administrator must confirm delegated actions")
		}
		return nil
	})
}
