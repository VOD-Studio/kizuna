package federation

import (
	"context"
	"net/http"
	"slices"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// PeerGrantRelease 是本站机器人主动向持有方交还授权的请求。
type PeerGrantRelease struct {
	// Peer 是对端域名；只用于全站授权，与 LocalRoomID 二选一。
	Peer string `json:"peer,omitempty"`
	// LocalRoomID 是本站镜像房间的本地 ID；只交还这个群的直接授权。
	LocalRoomID string `json:"local_room_id,omitempty"`
	// Functions 是要交还的功能名；必填，不能为空。
	Functions []string `json:"functions"`
}

func validReleaseFunctions(names []string) bool {
	return len(names) > 0 && !slices.ContainsFunc(names, func(name string) bool { return !functionName.MatchString(name) })
}

func releaseUnsupported(peer string) *protocol.Error {
	return protocol.Errorf(http.StatusConflict, string(adapterv1.ErrorCodeCapabilityUnsupported), false, "server %s does not support releasing bot grants", peer)
}

func (e *Engine) peerGrantResult(ctx context.Context, peer string, state protocol.GrantState, err error) (protocol.GrantState, *protocol.Error) {
	if err == nil && state.CanRelease {
		state.CanRelease = e.peerCapable(ctx, peer, protocol.CapabilityBotGrantRelease)
	}
	return grantResult(state, err)
}

// ReleasePeerGrants 只代表本站机器人向支持交还的持有方发请求，不能撤回申请来替代交还。
func (e *Engine) ReleasePeerGrants(ctx context.Context, localUserID string, req PeerGrantRelease) (protocol.GrantState, *protocol.Error) {
	none := protocol.GrantState{}
	if (req.Peer == "") == (req.LocalRoomID == "") || !validReleaseFunctions(req.Functions) {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "provide exactly one of peer or local_room_id and a non-empty list of function names")
	}
	owner, roomID, perr := e.grantPeer(ctx, req.LocalRoomID, req.Peer)
	if perr != nil {
		return none, perr
	}
	if !e.peerCapable(ctx, owner, protocol.CapabilityBotGrantRelease) {
		return none, releaseUnsupported(owner)
	}
	user, err := e.site.GetLocalUser(ctx, localUserID)
	if err != nil {
		return none, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "local user %s is unavailable", localUserID)
	}
	if !user.IsBot || user.IsShadow {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only local bots may release permissions")
	}
	scope := protocol.GrantScopeSite
	if roomID != "" {
		scope = protocol.GrantScopeRoom
	}
	state, err := e.remote.ReleaseBotGrants(ctx, owner, fedid.User(localUserID, e.domain), protocol.GrantReleaseRequest{
		Scope: scope, Room: roomID, Functions: req.Functions,
	})
	if err == nil && !state.CanRelease {
		return none, releaseUnsupported(owner)
	}
	return grantResult(state, err)
}

// ReleaseBotGrants 在持有方删除给来源方机器人的指定授权；单群与全站记录互不影响。
func (e *Engine) ReleaseBotGrants(ctx context.Context, origin, bot string, req protocol.GrantReleaseRequest) (protocol.GrantState, *protocol.Error) {
	none := protocol.GrantState{}
	if perr := checkGrantOrigin(origin, bot); perr != nil {
		return none, perr
	}
	validScope := req.Scope == protocol.GrantScopeRoom && req.Room != "" || req.Scope == protocol.GrantScopeSite && req.Room == ""
	if !validScope || !validReleaseFunctions(req.Functions) {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "provide a non-empty list of function names and use room only with room scope")
	}
	functions, err := e.functions(ctx)
	if err != nil {
		return none, e.protocolError(err, "release_bot_grants")
	}
	now := e.now()
	var (
		state   protocol.GrantState
		servers []store.RoomServer
	)
	err = e.store.Update(ctx, func(tx store.Tx) error {
		servers = nil
		if req.Room != "" {
			if _, err := e.checkGrantRoom(ctx, tx, bot, req.Room); err != nil {
				return err
			}
		}
		grants, err := tx.ListGrants(ctx, bot)
		if err != nil {
			return err
		}
		var cards []string
		for _, g := range grants {
			// 按持久记录匹配，不依赖当前清单或期限；已下线的功能也可交还。
			if g.RoomID != req.Room || !slices.Contains(req.Functions, g.Function) {
				continue
			}
			if err := tx.DeleteGrant(ctx, bot, req.Room, g.Function); err != nil {
				return err
			}
			if g.CardID != "" {
				cards = append(cards, g.CardID)
			}
		}
		if len(cards) > 0 {
			if servers, err = e.closeRevoked(ctx, tx, bot, cards, bot, now); err != nil {
				return err
			}
		}
		state, err = grantState(ctx, tx, functions, bot, req.Room, now)
		return err
	})
	if err != nil {
		return none, e.protocolError(err, "release_bot_grants")
	}
	e.wakeRoom(servers)
	return state, nil
}
