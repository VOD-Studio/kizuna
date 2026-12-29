package federation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// recentCallLimit 是展示给站长的最近执行条数。
const recentCallLimit = 20

// BotGrantInfo 是站长看到的一个机器人：它的授权、待答复的申请和最近做过的事。
type BotGrantInfo struct {
	Bot         string           `json:"bot"`
	DisplayName string           `json:"display_name"`
	Server      string           `json:"server"`
	Grants      []BotGrantScope  `json:"grants"`
	Requests    []BotGrantTicket `json:"requests"`
	Calls       []BotCallInfo    `json:"calls"`
}

// BotGrantScope 是机器人在一个范围内的授权；RoomID 为空表示本站持有的全部房间。
type BotGrantScope struct {
	RoomID    string           `json:"room_id"`
	RoomName  string           `json:"room_name"`
	Functions []BotGrantedItem `json:"functions"`
}

// BotGrantedItem 是一项授权。
type BotGrantedItem struct {
	Delegated bool   `json:"delegated,omitempty"`
	Automated bool   `json:"automated,omitempty"`
	Name      string `json:"name"`
	// Active 为 false 表示已到期，或功能在同意之后有变化、需要重新申请。
	Active    bool       `json:"active"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	DecidedBy string     `json:"decided_by"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// BotGrantTicket 是一份待答复的申请；Card 是它的卡片内容，没有发到房间里的也有。
type BotGrantTicket struct {
	RoomID   string                `json:"room_id"`
	RoomName string                `json:"room_name"`
	CardID   string                `json:"card_id,omitempty"`
	Card     adapterv1.CardContent `json:"card"`
}

// BotCallInfo 是机器人请求执行的一项功能。
type BotCallInfo struct {
	ID       string    `json:"id"`
	RoomID   string    `json:"room_id"`
	RoomName string    `json:"room_name"`
	Function string    `json:"function"`
	Title    string    `json:"title"`
	AskedBy  string    `json:"asked_by"`
	Status   string    `json:"status"`
	Note     string    `json:"note,omitempty"`
	At       time.Time `json:"at"`
	// Card 仅在仍等待确认且站长可以代为处理时出现。
	Card *adapterv1.CardContent `json:"card,omitempty"`
}

// ListBotGrants 列出开放的功能，以及申请过或已获得权限的机器人；有待答复申请的排在前面。
func (e *Engine) ListBotGrants(ctx context.Context) ([]adapterv1.BotFunction, []BotGrantInfo, error) {
	functions, err := e.functions(ctx)
	if err != nil {
		return nil, nil, err
	}
	var (
		order []string
		bots  map[string]*BotGrantInfo
	)
	of := func(bot, name string) *BotGrantInfo {
		b, ok := bots[bot]
		if !ok {
			b = &BotGrantInfo{Bot: bot, Server: fedid.Domain(bot), Grants: []BotGrantScope{}, Requests: []BotGrantTicket{}, Calls: []BotCallInfo{}}
			bots[bot], order = b, append(order, bot)
		}
		b.DisplayName = cmp.Or(b.DisplayName, name)
		return b
	}
	now := e.now()
	err = e.store.View(ctx, func(tx store.Tx) error {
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
		tickets, err := tx.ListGrantTickets(ctx)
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
			card, err := e.ticketCard(ctx, tx, t, functions)
			if err != nil {
				return err
			}
			b := of(t.Bot, t.DisplayName)
			b.Requests = append(b.Requests, BotGrantTicket{RoomID: t.RoomID, RoomName: name, CardID: t.CardID, Card: card})
		}
		grants, err := tx.ListGrants(ctx, "")
		if err != nil {
			return err
		}
		for _, g := range grants {
			name, err := roomName(g.RoomID)
			if err != nil {
				return err
			}
			b := of(g.Bot, g.DisplayName)
			if n := len(b.Grants); n == 0 || b.Grants[n-1].RoomID != g.RoomID {
				b.Grants = append(b.Grants, BotGrantScope{RoomID: g.RoomID, RoomName: name})
			}
			f, known := findFunction(functions, g.Function)
			active := false
			if known {
				active = validGrant(g, f, g.RoomID, now)
			}
			scope := &b.Grants[len(b.Grants)-1]
			scope.Functions = append(scope.Functions, BotGrantedItem{
				Name: g.Function, Active: active, Delegated: active && g.Delegated && f.Delegation, Automated: active && g.Automated && f.Automation,
				ExpiresAt: optionalTime(g.ExpiresAt), DecidedBy: g.DecidedBy, UpdatedAt: g.UpdatedAt,
			})
		}
		callers, err := tx.ListCallBots(ctx)
		if err != nil {
			return err
		}
		for _, bot := range callers {
			calls, err := tx.ListBotCalls(ctx, bot, recentCallLimit)
			if err != nil {
				return err
			}
			b := of(bot, "")
			for _, c := range calls {
				name, err := roomName(c.RoomID)
				if err != nil {
					return err
				}
				info := BotCallInfo{
					ID: c.ID, RoomID: c.RoomID, RoomName: name, Function: c.Function, Title: c.Summary,
					AskedBy: c.AskedBy, Status: c.Status, Note: c.Note, At: c.UpdatedAt,
				}
				if siteCanAnswer(c) {
					card, err := tx.GetCard(ctx, c.CardID)
					if err != nil {
						return err
					}
					if now.Before(card.ExpiresAt) {
						content, err := cardContent(card)
						if err != nil {
							return err
						}
						info.Card = &content
					}
				}
				b.Calls = append(b.Calls, info)
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	out := make([]BotGrantInfo, 0, len(order))
	for _, bot := range order {
		out = append(out, *bots[bot])
	}
	return functions, out, nil
}

// ticketCard 返回申请的卡片内容；没有发到房间里的当场生成。
func (e *Engine) ticketCard(ctx context.Context, tx store.Tx, t store.GrantTicket, functions []adapterv1.BotFunction) (adapterv1.CardContent, error) {
	if t.CardID != "" {
		card, err := tx.GetCard(ctx, t.CardID)
		if err != nil {
			return adapterv1.CardContent{}, err
		}
		return cardContent(card)
	}
	var wanted []adapterv1.BotFunction
	for _, f := range functions {
		if slices.Contains(ticketNames(t), f.Name) {
			wanted = append(wanted, f)
		}
	}
	name, _, _ := fedid.ParseUser(t.Bot)
	return e.grantCard(t, cmp.Or(t.DisplayName, name), wanted, nil, nil), nil
}

// SetBotGrant 由站长直接设定机器人在一个范围内能用的功能；functions 为空表示全部收回。
// 新增的功能按 duration 计期，已有的保留原来的期限。
func (e *Engine) SetBotGrant(ctx context.Context, bot, roomID string, names []string, duration string) *protocol.Error {
	invalid := func(format string, args ...any) *protocol.Error {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, format, args...)
	}
	if _, domain, err := fedid.ParseUser(bot); err != nil || domain == e.domain {
		return invalid("%q is not a remote bot", bot)
	}
	now := e.now()
	expires, ok := grantExpiry(cmp.Or(duration, durationAlways), now)
	if !ok {
		return invalid("invalid duration %q", duration)
	}
	functions, err := e.functions(ctx)
	if err != nil {
		return e.protocolError(err, "set_bot_grant")
	}
	for _, name := range names {
		if f, ok := findFunction(functions, name); !ok || (roomID != "" && f.Scope != adapterv1.FunctionScopeRoom) {
			return invalid("function %q is not available in this scope", name)
		}
	}
	var servers []store.RoomServer
	err = e.store.Update(ctx, func(tx store.Tx) error {
		servers = nil
		all, err := tx.ListGrants(ctx, bot)
		if err != nil {
			return err
		}
		var (
			kept    []string
			display string
			cards   []string
		)
		for _, g := range all {
			display = cmp.Or(display, g.DisplayName)
			if g.RoomID != roomID {
				continue
			}
			f, known := findFunction(functions, g.Function)
			if slices.Contains(names, g.Function) && known {
				if validGrant(g, f, roomID, now) {
					kept = append(kept, g.Function)
					continue
				}
			}
			if err := tx.DeleteGrant(ctx, bot, roomID, g.Function); err != nil {
				return err
			}
			cards = append(cards, g.CardID)
		}
		for _, name := range names {
			if slices.Contains(kept, name) {
				continue
			}
			if roomID != "" {
				if _, err := e.checkGrantRoom(ctx, tx, bot, roomID); err != nil {
					return err
				}
			}
			f, _ := findFunction(functions, name)
			if err := tx.PutGrant(ctx, store.Grant{
				Bot: bot, RoomID: roomID, Function: name, Revision: f.Revision, DisplayName: display, DecidedBy: GrantBySite, ExpiresAt: expires, UpdatedAt: now,
			}); err != nil {
				return err
			}
		}
		servers, err = e.closeRevoked(ctx, tx, bot, cards, "", now)
		return err
	})
	if err != nil {
		return e.protocolError(err, "set_bot_grant")
	}
	e.log.Info("bot grant changed", "bot", bot, "room", roomID, "functions", names)
	e.wakeRoom(servers)
	return nil
}

// closeRevoked 对授权已全部收回的申请卡片公布 revoked；返回需要唤醒投递的服务器。
func (e *Engine) closeRevoked(ctx context.Context, tx store.Tx, bot string, cardIDs []string, by string, now time.Time) ([]store.RoomServer, error) {
	left, err := tx.ListGrants(ctx, bot)
	if err != nil {
		return nil, err
	}
	var servers []store.RoomServer
	slices.Sort(cardIDs)
	for _, id := range slices.Compact(cardIDs) {
		if id == "" || slices.ContainsFunc(left, func(g store.Grant) bool { return g.CardID == id }) {
			continue
		}
		card, err := tx.GetCard(ctx, id)
		if err != nil {
			return nil, err
		}
		room, err := tx.GetRoom(ctx, card.RoomID)
		if err != nil {
			return nil, err
		}
		if card.Status != string(adapterv1.CardApproved) || room.Role != store.RoleOwner || room.State == store.RoomArchived {
			continue
		}
		if err := e.closeCard(ctx, tx, &room, card, adapterv1.CardResult{Status: adapterv1.CardRevoked, AnsweredBy: by}, now); err != nil {
			return nil, err
		}
		open, err := tx.ListRoomServers(ctx, room.ID)
		if err != nil {
			return nil, err
		}
		servers = append(servers, open...)
	}
	return servers, nil
}

// RevokeCard 收回一张申请卡片带来的全部授权；actor 须是站长，或当时有权答复且仍是群主的人。
func (e *Engine) RevokeCard(ctx context.Context, cardID, actorLocalUserID string) *protocol.Error {
	u, err := e.site.GetLocalUser(ctx, actorLocalUserID)
	if err != nil {
		return protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "local user %s is unavailable", actorLocalUserID)
	}
	actor := fedid.User(actorLocalUserID, e.domain)
	now := e.now()
	var servers []store.RoomServer
	err = e.store.Update(ctx, func(tx store.Tx) error {
		card, err := tx.GetCard(ctx, cardID)
		if errors.Is(err, store.ErrNotFound) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "card %s was not issued by this server", cardID)
		}
		if err != nil {
			return err
		}
		content, err := cardContent(card)
		if err != nil {
			return err
		}
		if !u.IsSiteAdmin || u.IsShadow {
			room, err := tx.GetRoom(ctx, card.RoomID)
			if err != nil {
				return err
			}
			if ok, err := mayAnswer(ctx, tx, room, content, protocol.Event{Sender: actor}, e.domain); err != nil {
				return err
			} else if !ok {
				return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s may not take back these permissions", actor)
			}
		}
		grants, err := tx.ListGrants(ctx, card.Bot)
		if err != nil {
			return err
		}
		for _, g := range grants {
			if g.CardID == cardID {
				if err := tx.DeleteGrant(ctx, g.Bot, g.RoomID, g.Function); err != nil {
					return err
				}
			}
		}
		servers, err = e.closeRevoked(ctx, tx, card.Bot, []string{cardID}, actor, now)
		return err
	})
	if err != nil {
		return e.protocolError(err, "revoke_card")
	}
	e.log.Info("bot grant revoked", "card", cardID, "by", actor)
	e.wakeRoom(servers)
	return nil
}

// DecideBotGrant 由站长在授权页面或本地接口答复一份申请；values 的含义与卡片答复相同，省略时全部同意且一直有效。
func (e *Engine) DecideBotGrant(ctx context.Context, bot, roomID, action string, values map[string]json.RawMessage) *protocol.Error {
	functions, err := e.functions(ctx)
	if err != nil {
		return e.protocolError(err, "decide_bot_grant")
	}
	now := e.now()
	var servers []store.RoomServer
	err = e.store.Update(ctx, func(tx store.Tx) error {
		servers = nil
		t, err := tx.GetGrantTicket(ctx, bot, roomID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (t.Status != protocol.GrantPending || !now.Before(t.ExpiresAt))) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "no pending request from %s", bot)
		}
		if err != nil {
			return err
		}
		content, err := e.ticketCard(ctx, tx, t, functions)
		if err != nil {
			return err
		}
		a, err := siteAnswer(content, action, values)
		if err != nil {
			return err
		}
		if t.CardID != "" {
			servers, err = e.answerAsSite(ctx, tx, t.CardID, a, now)
			return err
		}
		t.Status, t.UpdatedAt = protocol.GrantRejected, now
		if a.Action == adapterv1.CardApprove {
			t.Status = protocol.GrantApproved
			if _, err := e.grantTicket(ctx, tx, t, a.Values, GrantBySite, now); err != nil {
				return err
			}
		}
		return tx.PutGrantTicket(ctx, t)
	})
	if err != nil {
		return e.protocolError(err, "decide_bot_grant")
	}
	e.wakeRoom(servers)
	return nil
}

// 单次审批的第二张卡、委托操作的确认和站点业务始终需要发起人本人。
func siteCanAnswer(c store.BotCall) bool {
	return c.Status == string(adapterv1.CardPending) && isBuiltin(c.Function) && c.Authority != authorityDelegated && c.ConfirmationID == ""
}

// DecideBotCall 由站长代为答复一项房间操作的确认；站点功能需要确认者的账号，不能代办。
func (e *Engine) DecideBotCall(ctx context.Context, callID, action string, values map[string]json.RawMessage) *protocol.Error {
	now := e.now()
	var servers []store.RoomServer
	err := e.store.Update(ctx, func(tx store.Tx) error {
		servers = nil
		call, err := tx.GetBotCall(ctx, callID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && !siteCanAnswer(call)) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "no pending room action %s", callID)
		}
		if err != nil {
			return err
		}
		card, err := tx.GetCard(ctx, call.CardID)
		if err != nil {
			return err
		}
		if !now.Before(card.ExpiresAt) {
			return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "card %s has expired", card.ID)
		}
		content, err := cardContent(card)
		if err != nil {
			return err
		}
		a, err := siteAnswer(content, action, values)
		if err != nil {
			return err
		}
		servers, err = e.answerAsSite(ctx, tx, card.ID, a, now)
		return err
	})
	if err != nil {
		return e.protocolError(err, "decide_bot_call")
	}
	e.wakeRoom(servers)
	return nil
}

func siteAnswer(c adapterv1.CardContent, action string, values map[string]json.RawMessage) (adapterv1.CardAnswerContent, error) {
	a := adapterv1.CardAnswerContent{Action: action}
	switch action {
	case adapterv1.CardReject:
		return a, nil
	case adapterv1.CardApprove:
		var err error
		if a.Values, err = cardValues(c, values); err != nil {
			return a, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%v", err)
		}
		return a, nil
	}
	return a, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "action must be approve or reject")
}

// answerAsSite 以本站的名义答复卡片；房间里只公布结果，不出现答复者。
func (e *Engine) answerAsSite(ctx context.Context, tx store.Tx, cardID string, a adapterv1.CardAnswerContent, now time.Time) ([]store.RoomServer, error) {
	card, err := tx.GetCard(ctx, cardID)
	if err != nil {
		return nil, err
	}
	room, err := tx.GetRoom(ctx, card.RoomID)
	if err != nil {
		return nil, err
	}
	if room.Role != store.RoleOwner || room.State == store.RoomArchived {
		return nil, protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is no longer managed by this server", room.ID)
	}
	if err := e.answerCard(ctx, tx, &room, card, a, "", now); err != nil {
		return nil, err
	}
	return tx.ListRoomServers(ctx, room.ID)
}
