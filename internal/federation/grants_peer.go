package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// PeerGrantRequest 是本站机器人向对端申请权限的内容。
type PeerGrantRequest struct {
	// LocalRoomID 是显示申请的镜像房间；Scope 为 room 时必填，也是唯一能使用的房间。
	LocalRoomID string `json:"local_room_id,omitempty"`
	// Peer 是对端域名；没有 LocalRoomID 时必填。
	Peer string `json:"peer,omitempty"`
	// Scope 为 room 或 site；省略时有 LocalRoomID 则为 room，否则为 site。
	Scope     string   `json:"scope,omitempty"`
	Functions []string `json:"functions,omitempty"`
	All       bool     `json:"all,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	// RequestedByLocalUserID 是让机器人提出申请的本站用户；可选，会显示在卡片上，此人可以撤回申请。
	RequestedByLocalUserID string `json:"requested_by_local_user_id,omitempty"`
	// Continue 是获准后会接着办理的原要求；可选，只用于 room 范围内的单项申请，卡片据此说明会不会接着办。
	Continue *protocol.GrantContinue `json:"continue,omitempty"`
}

// PeerCall 是本站机器人要在对端房间执行的一项功能。
type PeerCall struct {
	// Revision 是调用方发现的版本；申请审批或委托时必填。
	Revision string `json:"revision,omitempty"`
	// RequestApproval 允许按持有方公布的规则申请单次审批或使用委托；默认否。
	RequestApproval bool `json:"request_approval,omitempty"`
	// OperatorLocalUserID 是发起委托、私聊直发或自动守护规则的本站用户本地编号；由边车核验本站身份。
	OperatorLocalUserID string `json:"operator_local_user_id,omitempty"`
	// Trigger 为空表示群内消息触发；"direct" 表示私聊确认卡片直发；"auto" 表示自动守护规则触发。
	Trigger string `json:"trigger,omitempty"`
	// TriggerEventID 当 Trigger == "auto" 时指向触发恢复的真实禁言/踢出联邦事件 ID。
	TriggerEventID string `json:"trigger_event_id,omitempty"`
	// ActorLocalUserID 是机器人的本地用户 ID。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// ID 是本次执行的联邦 ID；可选，省略时生成。重试与查询状态时填写首次返回的值，不会重复执行。
	ID        string          `json:"id,omitempty"`
	Function  string          `json:"function"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// MessageID 是叫机器人做事的消息的联邦 ID；Trigger 非空时可省略。
	MessageID string `json:"message_id,omitempty"`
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
	state, err := e.remote.BotGrants(ctx, owner, fedid.User(localUserID, e.domain), roomID)
	return e.peerGrantResult(ctx, owner, state, err)
}

// RequestPeerGrants 替本站机器人向对端站长申请权限。
func (e *Engine) RequestPeerGrants(ctx context.Context, localUserID string, req PeerGrantRequest) (protocol.GrantState, *protocol.Error) {
	none := protocol.GrantState{}
	owner, roomID, perr := e.grantPeer(ctx, req.LocalRoomID, req.Peer)
	if perr != nil {
		return none, perr
	}
	user, err := e.site.GetLocalUser(ctx, localUserID)
	if err != nil {
		return none, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "local user %s is unavailable", localUserID)
	}
	if !user.IsBot {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only bots may ask for permissions")
	}
	out := protocol.GrantRequest{
		Scope: req.Scope, Room: roomID, Functions: req.Functions, All: req.All, Reason: req.Reason,
		DisplayName: truncateUTF8(user.DisplayName, protocol.MaxKnockNameBytes), Continue: req.Continue,
	}
	if out.Scope == "" {
		out.Scope = protocol.GrantScopeSite
		if roomID != "" {
			out.Scope = protocol.GrantScopeRoom
		}
	}
	if req.RequestedByLocalUserID != "" {
		out.RequestedBy = fedid.User(req.RequestedByLocalUserID, e.domain)
	}
	state, err := e.remote.RequestBotGrants(ctx, owner, fedid.User(localUserID, e.domain), out)
	return e.peerGrantResult(ctx, owner, state, err)
}

// WithdrawPeerGrants 撤回本站机器人还没得到答复的申请。
func (e *Engine) WithdrawPeerGrants(ctx context.Context, localUserID, localRoomID, peer string) (protocol.GrantState, *protocol.Error) {
	owner, roomID, perr := e.grantPeer(ctx, localRoomID, peer)
	if perr != nil {
		return protocol.GrantState{}, perr
	}
	state, err := e.remote.WithdrawBotGrants(ctx, owner, fedid.User(localUserID, e.domain), roomID, "")
	return e.peerGrantResult(ctx, owner, state, err)
}

// WithdrawCard 撤回本站机器人在一张卡片上的申请；actor 须是发起人或本站站长。
func (e *Engine) WithdrawCard(ctx context.Context, cardID, actorLocalUserID string) *protocol.Error {
	u, err := e.site.GetLocalUser(ctx, actorLocalUserID)
	if err != nil {
		return protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "local user %s is unavailable", actorLocalUserID)
	}
	missing := protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "card %s is not a request of a bot on this server", cardID)
	var (
		ev      protocol.Event
		local   string
		content adapterv1.CardContent
	)
	if err := e.store.View(ctx, func(tx store.Tx) error {
		stored, err := tx.GetEventByID(ctx, cardID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && stored.Type != adapterv1.EventExtCardCreate) {
			return missing
		}
		if err != nil {
			return err
		}
		if ev, err = decodeEvent(stored); err != nil {
			return err
		}
		local, err = tx.GetLocalRoomID(ctx, ev.Room)
		return err
	}); err != nil {
		return e.protocolError(err, "withdraw_card")
	}
	if json.Unmarshal(ev.Content, &content) != nil || content.Kind != adapterv1.CardKindGrant || fedid.Domain(ev.Sender) != e.domain {
		return missing
	}
	if content.RequestedBy != fedid.User(actorLocalUserID, e.domain) && (!u.IsSiteAdmin || u.IsShadow) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only the member who asked or a site admin may withdraw the request")
	}
	owner, roomID, perr := e.grantPeer(ctx, local, "")
	if perr != nil {
		return perr
	}
	// 卡片不说明申请属于哪个范围，依次核对两个范围里最近的申请。
	for _, scope := range []string{roomID, ""} {
		state, err := e.remote.BotGrants(ctx, owner, ev.Sender, scope)
		if err != nil {
			return s2s.AsError(err)
		}
		if state.Request == nil || state.Request.CardID != cardID {
			continue
		}
		if _, err := e.remote.WithdrawBotGrants(ctx, owner, ev.Sender, scope, fedid.User(actorLocalUserID, e.domain)); err != nil {
			return s2s.AsError(err)
		}
		return nil
	}
	return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "card %s is already closed", cardID)
}

func grantResult(s protocol.GrantState, err error) (protocol.GrantState, *protocol.Error) {
	if err != nil {
		return protocol.GrantState{}, s2s.AsError(err)
	}
	if s.Functions == nil {
		s.Functions = []adapterv1.BotFunction{}
	}
	if s.Granted == nil {
		s.Granted = []protocol.GrantedFunction{}
	}
	return s, nil
}

// CallPeerFunction 请对端执行本站机器人已获准的功能（ADR-0019）。不经发件箱：立即得到结果，
// 或得到等待确认的卡片，其结果随房间事件到达本站。
func (e *Engine) CallPeerFunction(ctx context.Context, localRoomID string, c PeerCall) (protocol.CallState, *protocol.Error) {
	none := protocol.CallState{}
	owner, roomID, perr := e.grantPeer(ctx, localRoomID, "")
	if perr != nil {
		return none, perr
	}
	if c.ID == "" {
		c.ID = fedid.NewEventID(e.domain, e.now())
	}
	var operator, actor string
	if c.OperatorLocalUserID != "" {
		u, err := e.site.GetLocalUser(ctx, c.OperatorLocalUserID)
		if err != nil {
			return none, e.protocolError(siteError(err), "peer_call_operator")
		}
		if u.IsShadow || u.IsBot {
			return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "operator must be a local human user")
		}
		addr := fedid.User(c.OperatorLocalUserID, e.domain)
		if c.Trigger != "" {
			actor = addr
			if u.IsSiteAdmin {
				operator = addr
			}
		} else {
			if !u.IsSiteAdmin {
				return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "operator must be a local site administrator")
			}
			operator = addr
		}
	}
	state, err := e.remote.CallBotFunction(ctx, owner, fedid.User(c.ActorLocalUserID, e.domain), protocol.CallRequest{
		ID: c.ID, Room: roomID, Function: c.Function, Arguments: c.Arguments, MessageID: c.MessageID,
		Revision: c.Revision, RequestApproval: c.RequestApproval, Operator: operator, Actor: actor,
		Trigger: c.Trigger, TriggerEventID: c.TriggerEventID,
	})
	if err != nil {
		return none, s2s.AsError(err)
	}
	if state.ID != c.ID {
		return none, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "owner %s returned an unusable result", owner)
	}
	return state, nil
}
