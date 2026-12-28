package app

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
)

// PathPeerGrantRelease 由本站机器人交还已获准的对端权限。
const PathPeerGrantRelease = PathPeerGrants + "/release"

// 本地接口路径；只在内网监听，与适配接口共用同一共享密钥。
const (
	PathPush            = "/local/v1/outbox/push"
	PathFederate        = "/local/v1/rooms/{local_room_id}/federate"
	PathUnfederate      = "/local/v1/rooms/{local_room_id}/unfederate"
	PathRoomTransfer    = "/local/v1/rooms/{local_room_id}/transfer"
	PathRoomContinue    = "/local/v1/rooms/{local_room_id}/continue"
	PathRoomTombstone   = "/local/v1/rooms/{local_room_id}/tombstone"
	PathBotCommands     = "/local/v1/rooms/{local_room_id}/members/{federation_id}/commands"
	PathBotCalls        = "/local/v1/rooms/{local_room_id}/bot-calls"
	PathPeerGrants      = "/local/v1/bots/{local_user_id}/peer-grants"
	PathBotGrants       = "/local/v1/bot-grants"
	PathBotGrantDecide  = "/local/v1/bot-grants/decide"
	PathBotGrantsLink   = "/local/v1/bot-grants/link"
	PathBotCallDecide   = "/local/v1/bot-calls/decide"
	PathCardWithdraw    = "/local/v1/cards/{card_id}/withdraw"
	PathCardRevoke      = "/local/v1/cards/{card_id}/revoke"
	PathTransfers       = "/local/v1/transfers"
	PathRooms           = "/local/v1/rooms"
	PathRoomJoin        = "/local/v1/rooms/join"
	PathRoomKnock       = "/local/v1/rooms/knock"
	PathDirectory       = "/local/v1/directory"
	PathDMOpen          = "/local/v1/direct-messages"
	PathEphemeral       = "/local/v1/ephemeral"
	PathMedia           = "/local/v1/media/{media_id}"
	PathPublicMedia     = "/media/{media_id}"
	PathPeers           = "/local/v1/peers"
	PathPeerItem        = "/local/v1/peers/{domain}"
	PathPeerRequest     = "/local/v1/peers/request"
	PathPeerRequests    = "/local/v1/peers/requests"
	PathPeerApprove     = "/local/v1/peers/requests/{domain}/approve"
	PathPeerReject      = "/local/v1/peers/requests/{domain}/reject"
	PathKeys            = "/local/v1/keys"
	PathKeysPrepare     = "/local/v1/keys/prepare"
	PathKeyActivate     = "/local/v1/keys/{kid}/activate"
	PathKeyRetire       = "/local/v1/keys/{kid}/retire"
	PathDeadLetters     = "/local/v1/dead-letters"
	PathDeadReplay      = "/local/v1/dead-letters/{id}/replay"
	PathDeadItem        = "/local/v1/dead-letters/{id}"
	PathBlocks          = "/local/v1/blocks"
	PathBlockItem       = "/local/v1/blocks/{kind}/{target}"
	PathProfilesRefresh = "/local/v1/profiles/refresh"
	PathRebuild         = "/local/v1/mappings/rebuild"
	PathStatus          = "/local/v1/status"
	PathSnapshot        = "/local/v1/snapshot"
	PathMetrics         = "/metrics"
	PathHealth          = "/healthz"
	PathReadiness       = "/readyz"
	maxPushEvents       = 200
	maxLocalBodyMB      = 4
)

// FederateRequest 是开启联邦的请求体。
type FederateRequest struct {
	// ActorLocalUserID 是发起操作的本地用户 ID，不得为影子用户。
	ActorLocalUserID string `json:"actor_local_user_id"`
}

// Status 是本地状态端点的响应。
type Status struct {
	Domain       string           `json:"domain"`
	Capabilities []string         `json:"capabilities"`
	Warnings     []string         `json:"warnings"`
	Stats        federation.Stats `json:"stats"`
	DeadLetters  []DeadLetter     `json:"recent_dead_letters"`
}

// DeadLetter 是状态中展示的死信摘要（不含原始事件体）。
type DeadLetter struct {
	Kind    string `json:"kind"`
	RoomID  string `json:"room_id,omitempty"`
	EventID string `json:"event_id,omitempty"`
	Peer    string `json:"peer,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
	At      string `json:"at"`
}

func (a *App) localRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+PathHealth, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET "+PathReadiness, a.handleReady)
	mux.HandleFunc("GET "+PathMetrics, a.handleMetrics)
	// 签名媒体代理端点使用 HMAC-SHA256 查询参数鉴权，供站点/客户端直接渲染远端图片与文件。
	mux.Handle("GET "+PathMedia, a.media)
	mux.Handle("GET "+PathPublicMedia, a.media)
	mux.HandleFunc("POST "+PathPush, a.auth(a.handlePush))
	mux.HandleFunc("POST "+PathFederate, a.auth(a.handleFederate))
	mux.HandleFunc("POST "+PathUnfederate, a.auth(a.handleUnfederate))
	mux.HandleFunc("POST "+PathRoomTransfer, a.auth(a.handleTransferRoom))
	mux.HandleFunc("DELETE "+PathRoomTransfer, a.auth(a.handleCancelTransfer))
	mux.HandleFunc("POST "+PathRoomContinue, a.auth(a.handleContinueRoom))
	mux.HandleFunc("POST "+PathRoomTombstone, a.auth(a.handleTombstoneRoom))
	mux.HandleFunc("GET "+PathTransfers, a.auth(a.handleListTransfers))
	mux.HandleFunc("GET "+PathRooms, a.auth(a.handleListRooms))
	mux.HandleFunc("POST "+PathRoomJoin, a.auth(a.handleJoinRoom))
	mux.HandleFunc("POST "+PathRoomKnock, a.auth(a.handleKnockRoom))
	mux.HandleFunc("GET "+PathDirectory, a.auth(a.handleDirectory))
	mux.HandleFunc("GET "+PathBotCommands, a.auth(a.handleBotCommands))
	mux.HandleFunc("POST "+PathBotCalls, a.auth(a.handleBotCall))
	mux.HandleFunc("GET "+PathPeerGrants, a.auth(a.handlePeerGrants(a.engine.PeerGrants)))
	mux.HandleFunc("PUT "+PathPeerGrants, a.auth(a.handleRequestPeerGrants))
	mux.HandleFunc("DELETE "+PathPeerGrants, a.auth(a.handlePeerGrants(a.engine.WithdrawPeerGrants)))
	mux.HandleFunc("POST "+PathPeerGrantRelease, a.auth(a.handleReleasePeerGrants))
	mux.HandleFunc("GET "+PathBotGrants, a.auth(a.handleListBotGrants))
	mux.HandleFunc("PUT "+PathBotGrants, a.auth(a.handleSetBotGrant))
	mux.HandleFunc("POST "+PathBotGrantDecide, a.auth(a.handleDecideBotGrant))
	mux.HandleFunc("POST "+PathBotGrantsLink, a.auth(a.handleBotGrantsLink))
	mux.HandleFunc("POST "+PathBotCallDecide, a.auth(a.handleDecideBotCall))
	mux.HandleFunc("POST "+PathCardWithdraw, a.auth(a.handleCardAction(a.engine.WithdrawCard)))
	mux.HandleFunc("POST "+PathCardRevoke, a.auth(a.handleCardAction(a.engine.RevokeCard)))
	mux.HandleFunc("POST "+PathDMOpen, a.auth(a.handleOpenDM))
	mux.HandleFunc("POST "+PathEphemeral, a.auth(a.handleLocalEphemeral))
	mux.HandleFunc("GET "+PathPeers, a.auth(a.handleListPeers))
	mux.HandleFunc("POST "+PathPeers, a.auth(a.handleAddPeer))
	mux.HandleFunc("DELETE "+PathPeerItem, a.auth(a.handleRemovePeer))
	mux.HandleFunc("POST "+PathPeerRequest, a.auth(a.handleRequestPeering))
	mux.HandleFunc("GET "+PathPeerRequests, a.auth(a.handleListPeerRequests))
	mux.HandleFunc("POST "+PathPeerApprove, a.auth(a.handleDecidePeerRequest(a.engine.ApprovePeerRequest, "approved")))
	mux.HandleFunc("POST "+PathPeerReject, a.auth(a.handleDecidePeerRequest(a.engine.RejectPeerRequest, "rejected")))
	mux.HandleFunc("GET "+PathKeys, a.auth(a.handleListKeys))
	mux.HandleFunc("POST "+PathKeysPrepare, a.auth(a.handlePrepareKey))
	mux.HandleFunc("POST "+PathKeyActivate, a.auth(a.handleActivateKey))
	mux.HandleFunc("POST "+PathKeyRetire, a.auth(a.handleRetireKey))
	mux.HandleFunc("GET "+PathDeadLetters, a.auth(a.handleListDeadLetters))
	mux.HandleFunc("POST "+PathDeadReplay, a.auth(a.handleReplayDeadLetter))
	mux.HandleFunc("DELETE "+PathDeadItem, a.auth(a.handleDeleteDeadLetter))
	mux.HandleFunc("GET "+PathBlocks, a.auth(a.handleListBlocks))
	mux.HandleFunc("POST "+PathBlocks, a.auth(a.handleAddBlock))
	mux.HandleFunc("DELETE "+PathBlockItem, a.auth(a.handleRemoveBlock))
	mux.HandleFunc("POST "+PathProfilesRefresh, a.auth(a.handleRefreshProfiles))
	mux.HandleFunc("POST "+PathRebuild, a.auth(a.handleRebuild))
	mux.HandleFunc("POST "+PathSnapshot, a.auth(a.handleSnapshot))
	mux.HandleFunc("GET "+PathStatus, a.auth(a.handleStatus))
	return mux
}

func (a *App) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get(adapterv1.HeaderAuthorization), adapterv1.AuthSchemeBearer)
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(a.cfg.Site.Secret)) != 1 {
			writeError(w, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized, "invalid shared secret", false)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxLocalBodyMB<<20)
		next(w, r)
	}
}

func (a *App) handlePush(w http.ResponseWriter, r *http.Request) {
	var req adapterv1.PushEventsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Events) == 0 || len(req.Events) > maxPushEvents {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "events must contain 1-200 items", false)
		return
	}
	// 推送只唤醒拉取：事件一律按发件箱游标顺序处理并按 event_id 去重，避免并发推送打乱因果顺序。
	a.engine.WakeOutbox()
	accepted := make([]string, 0, len(req.Events))
	for _, ev := range req.Events {
		accepted = append(accepted, ev.EventID)
	}
	writeJSON(w, http.StatusAccepted, adapterv1.PushEventsResponse{AcceptedIDs: accepted})
}

func (a *App) handleFederate(w http.ResponseWriter, r *http.Request) {
	var req FederateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id is required", false)
		return
	}
	room, err := a.engine.FederateRoom(r.Context(), r.PathValue("local_room_id"), req.ActorLocalUserID)
	if err != nil {
		var se *site.Error
		switch {
		case errors.As(err, &se) && se.Status >= 400 && se.Status < 500:
			writeError(w, se.Status, se.Code, se.Message, false)
		case errors.Is(err, federation.ErrAlreadyMirror):
			writeError(w, http.StatusConflict, adapterv1.ErrorCodeConflict, err.Error(), false)
		default:
			writeError(w, http.StatusBadGateway, adapterv1.ErrorCodeInternalError, err.Error(), true)
		}
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (a *App) handleRebuild(w http.ResponseWriter, r *http.Request) {
	report, err := a.engine.RebuildMappings(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (a *App) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := a.Snapshot(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *App) warnings() []string {
	out := []string{}
	if insecure := a.cfg.InsecurePeers(); len(insecure) > 0 {
		out = append(out, "plain HTTP allowed for peers: "+strings.Join(insecure, ", "))
	}
	if err := a.engine.SiteStatus(); err != nil {
		out = append(out, "site adapter unavailable: "+err.Error())
	}
	return out
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	stats, err := a.engine.Stats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	dls, err := a.engine.DeadLetters(r.Context(), 20)
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	st := Status{Domain: a.cfg.Server.Domain, Capabilities: a.engine.Capabilities(), Warnings: a.warnings(), Stats: stats, DeadLetters: []DeadLetter{}}
	for _, d := range dls {
		st.DeadLetters = append(st.DeadLetters, DeadLetter{Kind: d.Kind, RoomID: d.RoomID, EventID: d.EventID, Peer: d.Peer, Code: d.Code, Message: d.Message, At: d.CreatedAt.Format("2006-01-02T15:04:05Z07:00")})
	}
	writeJSON(w, http.StatusOK, st)
}

func (a *App) handleReady(w http.ResponseWriter, r *http.Request) {
	status := http.StatusOK
	body := map[string]any{"status": "ready", "warnings": a.warnings()}
	if _, err := a.engine.Stats(r.Context()); err != nil {
		status, body["status"] = http.StatusServiceUnavailable, "storage unavailable"
	} else if a.engine.SiteStatus() != nil {
		status, body["status"] = http.StatusServiceUnavailable, "site adapter unavailable"
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeProtocolError 把引擎返回的协议错误原样透传给站点；没有 HTTP 状态的错误（未得到对端响应）按 502 返回。
func writeProtocolError(w http.ResponseWriter, pe *protocol.Error) {
	status := pe.Status
	if status < 400 {
		status = http.StatusBadGateway
	}
	if pe.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(pe.RetryAfter.Seconds()))))
	}
	writeError(w, status, adapterv1.ErrorCode(pe.Code), pe.Message, pe.Retryable)
}

func writeError(w http.ResponseWriter, status int, code adapterv1.ErrorCode, msg string, retryable bool) {
	if code == "" {
		code = adapterv1.ErrorCodeInternalError
	}
	writeJSON(w, status, adapterv1.ErrorResponse{Error: adapterv1.ErrorDetail{Code: code, Message: msg, Retryable: retryable}})
}
