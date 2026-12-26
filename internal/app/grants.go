package app

import (
	"context"
	"encoding/json"
	"net/http"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// BotGrantRequest 是站长直接设定机器人权限的请求体；functions 为空且 all 为 false 表示收回。
type BotGrantRequest struct {
	// Bot 是机器人的联邦地址。
	Bot string `json:"bot"`
	// Room 是适用的联邦房间 ID；省略表示本站持有的全部房间。
	Room      string   `json:"room,omitempty"`
	Functions []string `json:"functions,omitempty"`
	All       bool     `json:"all,omitempty"`
}

// BotGrantDecision 是站长答复一份申请的请求体；同意时可以只给其中几项，都不填表示照申请的全部同意。
type BotGrantDecision struct {
	BotGrantRequest
	Approve bool `json:"approve"`
}

// BotGrantsLink 是打开授权页面的一次性链接。
type BotGrantsLink struct {
	URL string `json:"url"`
	// ExpiresInSeconds 是链接的有效时长。
	ExpiresInSeconds int `json:"expires_in_seconds"`
}

func (a *App) handleBotAction(w http.ResponseWriter, r *http.Request) {
	var req federation.BotAction
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" || req.Authority.MessageID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id, event_type, payload and authority.message_id are required", false)
		return
	}
	res, perr := a.engine.PerformBotAction(r.Context(), r.PathValue("local_room_id"), req)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handlePeerGrants 查询或撤回申请：?local_room_id= 指定镜像房间，或 ?peer= 指定对端的全部房间。
func (a *App) handlePeerGrants(call func(ctx context.Context, user, localRoom, peer string) (protocol.GrantState, *protocol.Error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		state, perr := call(r.Context(), r.PathValue("local_user_id"), q.Get("local_room_id"), q.Get("peer"))
		if perr != nil {
			writeProtocolError(w, perr)
			return
		}
		writeJSON(w, http.StatusOK, state)
	}
}

func (a *App) handleRequestPeerGrants(w http.ResponseWriter, r *http.Request) {
	var req federation.PeerGrantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid grant request", false)
		return
	}
	state, perr := a.engine.RequestPeerGrants(r.Context(), r.PathValue("local_user_id"), req)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

// handleListBotGrants、handleSetBotGrant 与 handleDecideBotGrant 由本地接口与授权页面共用。
func (a *App) handleListBotGrants(w http.ResponseWriter, r *http.Request) {
	items, err := a.engine.ListBotGrants(r.Context())
	if err != nil {
		a.log.Error("list bot grants failed", "error", err)
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, "internal error", true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"functions": protocol.GrantFunctions, "items": items})
}

func (a *App) handleSetBotGrant(w http.ResponseWriter, r *http.Request) {
	var req BotGrantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid bot grant", false)
		return
	}
	if perr := a.engine.SetBotGrant(r.Context(), req.Bot, req.Room, req.Functions, req.All); perr != nil {
		writeProtocolError(w, perr)
		return
	}
	a.handleListBotGrants(w, r)
}

func (a *App) handleDecideBotGrant(w http.ResponseWriter, r *http.Request) {
	var req BotGrantDecision
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid decision", false)
		return
	}
	if perr := a.engine.DecideBotGrant(r.Context(), req.Bot, req.Room, req.Approve, req.Functions, req.All); perr != nil {
		writeProtocolError(w, perr)
		return
	}
	a.handleListBotGrants(w, r)
}

func (a *App) handleBotGrantsLink(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, BotGrantsLink{
		URL:              a.cfg.Server.PublicURL + PathManage + "#" + a.manage.link(),
		ExpiresInSeconds: int(manageLinkTTL.Seconds()),
	})
}
