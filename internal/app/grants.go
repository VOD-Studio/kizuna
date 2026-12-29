package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// BotGrantList 是授权列表的响应。
type BotGrantList struct {
	// Functions 是本站开放的全部功能。
	Functions []adapterv1.BotFunction `json:"functions"`
	// Items 是申请过或已获得权限的机器人。
	Items []federation.BotGrantInfo `json:"items"`
}

// BotGrantRequest 是站长直接设定机器人权限的请求体；functions 为空表示全部收回。
type BotGrantRequest struct {
	// Bot 是机器人的联邦地址。
	Bot string `json:"bot"`
	// Room 是适用的联邦房间 ID；省略表示本站持有的全部房间。
	Room string `json:"room,omitempty"`
	// Functions 是设定后在该范围内能用的全部功能名。
	Functions []string `json:"functions"`
	// Duration 是新增功能的期限（always、30d 或 7d）；省略表示一直有效。
	Duration string `json:"duration,omitempty"`
}

// BotGrantDecision 是站长答复一份申请的请求体。
type BotGrantDecision struct {
	Bot  string `json:"bot"`
	Room string `json:"room,omitempty"`
	// Action 为 approve 或 reject。
	Action string `json:"action"`
	// Values 与卡片答复相同：functions 是同意的功能，duration 是期限；省略时全部同意且一直有效。
	Values map[string]json.RawMessage `json:"values,omitempty"`
}

// BotCallDecision 是站长代为答复一项房间操作的请求体。
type BotCallDecision struct {
	// ID 是执行 ID。
	ID     string                     `json:"id"`
	Action string                     `json:"action"`
	Values map[string]json.RawMessage `json:"values,omitempty"`
}

// CardActor 是撤回申请或收回授权的请求体。
type CardActor struct {
	// ActorLocalUserID 是点击按钮的本地用户，由站点核对登录状态后填写。
	ActorLocalUserID string `json:"actor_local_user_id"`
}

// BotGrantsLink 是打开授权页面的一次性链接。
type BotGrantsLink struct {
	URL string `json:"url"`
	// ExpiresInSeconds 是链接的有效时长。
	ExpiresInSeconds int `json:"expires_in_seconds"`
}

func (a *App) handleBotCall(w http.ResponseWriter, r *http.Request) {
	var req federation.PeerCall
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" || req.Function == "" ||
		(req.Trigger == "" && req.MessageID == "") || (req.Trigger != "" && req.OperatorLocalUserID == "") {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id, function and message_id (or trigger with operator_local_user_id) are required", false)
		return
	}
	res, perr := a.engine.CallPeerFunction(r.Context(), r.PathValue("local_room_id"), req)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleCardAction 处理发起人撤回申请与答复者收回授权。
func (a *App) handleCardAction(act func(ctx context.Context, cardID, actor string) *protocol.Error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req CardActor
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" {
			writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id is required", false)
			return
		}
		if perr := act(r.Context(), r.PathValue("card_id"), req.ActorLocalUserID); perr != nil {
			writeProtocolError(w, perr)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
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

func (a *App) handleReleasePeerGrants(w http.ResponseWriter, r *http.Request) {
	var req federation.PeerGrantRelease
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid grant release", false)
		return
	}
	if _, err := dec.Token(); err != io.EOF {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid grant release", false)
		return
	}
	state, perr := a.engine.ReleasePeerGrants(r.Context(), r.PathValue("local_user_id"), req)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

// handleListBotGrants 与下面几个处理函数由本地接口与授权页面共用。
func (a *App) handleListBotGrants(w http.ResponseWriter, r *http.Request) {
	functions, items, err := a.engine.ListBotGrants(r.Context())
	if err != nil {
		a.log.Error("list bot grants failed", "error", err)
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, "internal error", true)
		return
	}
	writeJSON(w, http.StatusOK, BotGrantList{Functions: functions, Items: items})
}

// decide 解析请求、执行决定并返回更新后的列表。
func decide[T any](a *App, w http.ResponseWriter, r *http.Request, act func(context.Context, T) *protocol.Error) {
	var req T
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid request body", false)
		return
	}
	if perr := act(r.Context(), req); perr != nil {
		writeProtocolError(w, perr)
		return
	}
	a.handleListBotGrants(w, r)
}

func (a *App) handleSetBotGrant(w http.ResponseWriter, r *http.Request) {
	decide(a, w, r, func(ctx context.Context, req BotGrantRequest) *protocol.Error {
		return a.engine.SetBotGrant(ctx, req.Bot, req.Room, req.Functions, req.Duration)
	})
}

func (a *App) handleDecideBotGrant(w http.ResponseWriter, r *http.Request) {
	decide(a, w, r, func(ctx context.Context, req BotGrantDecision) *protocol.Error {
		return a.engine.DecideBotGrant(ctx, req.Bot, req.Room, req.Action, req.Values)
	})
}

func (a *App) handleDecideBotCall(w http.ResponseWriter, r *http.Request) {
	decide(a, w, r, func(ctx context.Context, req BotCallDecision) *protocol.Error {
		return a.engine.DecideBotCall(ctx, req.ID, req.Action, req.Values)
	})
}

func (a *App) handleBotGrantsLink(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, BotGrantsLink{
		URL:              a.cfg.Server.PublicURL + PathManage + "#" + a.manage.link(),
		ExpiresInSeconds: int(manageLinkTTL.Seconds()),
	})
}
