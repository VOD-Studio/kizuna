package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// OpenDMRequest 是本地接口发起跨站私聊的请求体。
type OpenDMRequest struct {
	InitiatorLocalUserID string `json:"initiator_local_user_id"`
	TargetFederationID   string `json:"target_federation_id"`
	TxnID                string `json:"txn_id,omitempty"`
}

// JoinRoomRequest 是本站用户直接加入对端公开房间的请求体。
type JoinRoomRequest struct {
	// ActorLocalUserID 是加入房间的本地用户 ID，不得为影子用户。必填。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// FederationRoomID 是目标联邦房间 ID。必填。
	FederationRoomID string `json:"federation_room_id"`
	// OwnerDomain 是当前持有方域名；可选，省略时取本机已知的持有方或房间 ID 的域名。
	OwnerDomain string `json:"owner_domain,omitempty"`
}

// TransferRoomRequest 是把本站持有的房间移交给对端用户的请求体。
type TransferRoomRequest struct {
	// ActorLocalUserID 是发起移交的本地群主或管理员 ID；必填。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// TargetFederationID 是接任群主的远端用户联邦地址；必填，须为房间的活跃成员。
	TargetFederationID string `json:"target_federation_id"`
}

// ContinueRoomRequest 是为持有方失联的镜像房间发起续建的请求体。
type ContinueRoomRequest struct {
	// ActorLocalUserID 是发起续建的本地用户 ID；必填，须为原房间的活跃成员，成为新房间的群主。
	ActorLocalUserID string `json:"actor_local_user_id"`
}

// TombstoneRoomRequest 是持有方归档房间并指向续建房间的请求体。
type TombstoneRoomRequest struct {
	// ActorLocalUserID 是发起归档的本地群主或管理员 ID；必填。
	ActorLocalUserID string `json:"actor_local_user_id"`
	adapterv1.RoomTombstonePayload
}

// KnockRoomRequest 是本站用户向对端房间提交入群申请的请求体。
type KnockRoomRequest struct {
	JoinRoomRequest
	// Reason 是申请理由；可选，最多 1024 字节。
	Reason string `json:"reason,omitempty"`
}

// LocalEphemeralRequest 是站点低延迟推送瞬态事件（正在输入/在线状态/流式草稿）的请求体。
type LocalEphemeralRequest struct {
	LocalRoomID      string                  `json:"local_room_id,omitempty"`
	FederationRoomID string                  `json:"federation_room_id,omitempty"`
	ActorLocalUserID string                  `json:"actor_local_user_id"`
	Kind             adapterv1.EphemeralKind `json:"kind"`
	Active           bool                    `json:"active"`
	TTLMS            int64                   `json:"ttl_ms,omitempty"`
	TxnID            string                  `json:"txn_id,omitempty"`
	Rev              int64                   `json:"rev,omitempty"`
	Body             string                  `json:"body,omitempty"`
	Cancelled        bool                    `json:"cancelled,omitempty"`
}

// AddPeerRequest 是运行时新增白名单对端的请求体。
type AddPeerRequest struct {
	Domain            string `json:"domain"`
	Endpoint          string `json:"endpoint"`
	AllowInsecureHTTP bool   `json:"allow_insecure_http,omitempty"`
}

// RequestPeeringRequest 是代本站向对端提交对接申请的请求体（ADR-0014）。
type RequestPeeringRequest struct {
	// Domain 是对端联邦域名。必填。
	Domain string `json:"domain"`
	// Endpoint 是对端边车 origin；可选，默认 https://<domain>。
	Endpoint string `json:"endpoint,omitempty"`
	// Message 是给对端运维的留言；可选，最多 1024 字节。
	Message string `json:"message,omitempty"`
	// AllowInsecureHTTP 允许该对端使用明文 HTTP，仅限联调期（ADR-0006）。
	AllowInsecureHTTP bool `json:"allow_insecure_http,omitempty"`
}

// BlockRequest 是新增用户或服务器屏蔽的请求体。
type BlockRequest struct {
	Kind   store.BlockKind `json:"kind"`
	Target string          `json:"target"`
	Reason string          `json:"reason,omitempty"`
}

// BlockItem 是屏蔽列表返回的单条记录。
type BlockItem struct {
	Kind      store.BlockKind `json:"kind"`
	Target    string          `json:"target"`
	Reason    string          `json:"reason,omitempty"`
	CreatedAt string          `json:"created_at"`
}

// DeadLetterItem 是死信管理接口返回的完整摘要（含 ID 供重放/删除）。
type DeadLetterItem struct {
	ID      int64  `json:"id"`
	Kind    string `json:"kind"`
	RoomID  string `json:"room_id,omitempty"`
	EventID string `json:"event_id,omitempty"`
	Peer    string `json:"peer,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
	At      string `json:"at"`
}

// KeySummary 是密钥管理接口返回的公钥摘要（绝不暴露私钥）。
type KeySummary struct {
	KID       string `json:"kid"`
	Status    string `json:"status"`
	NotBefore string `json:"not_before"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// PrepareKeyRequest 是预发布新密钥的请求体。
type PrepareKeyRequest struct {
	ValidFor string `json:"valid_for,omitempty"`
}

// RefreshProfilesRequest 是手动触发影子用户资料刷新的请求体；federation_id 留空表示刷新全部未匿名影子用户。
type RefreshProfilesRequest struct {
	FederationID string `json:"federation_id,omitempty"`
}

func (a *App) handleMetrics(w http.ResponseWriter, r *http.Request) {
	stats, err := a.engine.Stats(r.Context())
	if err != nil {
		http.Error(w, "metrics unavailable: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	a.metrics.WritePrometheus(w, stats)
}

func (a *App) handleUnfederate(w http.ResponseWriter, r *http.Request) {
	var req FederateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id is required", false)
		return
	}
	room, err := a.engine.UnfederateRoom(r.Context(), r.PathValue("local_room_id"), req.ActorLocalUserID)
	if err != nil {
		writeError(w, http.StatusBadGateway, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (a *App) handleTransferRoom(w http.ResponseWriter, r *http.Request) {
	var req TransferRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" || req.TargetFederationID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id and target_federation_id are required", false)
		return
	}
	info, perr := a.engine.StartTransfer(r.Context(), r.PathValue("local_room_id"), req.ActorLocalUserID, req.TargetFederationID)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusAccepted, info)
}

func (a *App) handleCancelTransfer(w http.ResponseWriter, r *http.Request) {
	if perr := a.engine.CancelTransfer(r.Context(), r.PathValue("local_room_id")); perr != nil {
		writeProtocolError(w, perr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleContinueRoom(w http.ResponseWriter, r *http.Request) {
	var req ContinueRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id is required", false)
		return
	}
	info, perr := a.engine.ContinueRoom(r.Context(), r.PathValue("local_room_id"), req.ActorLocalUserID)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (a *App) handleTombstoneRoom(w http.ResponseWriter, r *http.Request) {
	var req TombstoneRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" || req.SuccessorFederationRoomID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id and successor_federation_room_id are required", false)
		return
	}
	if perr := a.engine.TombstoneRoom(r.Context(), r.PathValue("local_room_id"), req.ActorLocalUserID, req.RoomTombstonePayload); perr != nil {
		writeProtocolError(w, perr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleListTransfers(w http.ResponseWriter, r *http.Request) {
	items, err := a.engine.ListTransfers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *App) handleListRooms(w http.ResponseWriter, r *http.Request) {
	rooms, err := a.engine.ListRoomDetails(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rooms})
}

func (a *App) handleOpenDM(w http.ResponseWriter, r *http.Request) {
	var req OpenDMRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.InitiatorLocalUserID == "" || req.TargetFederationID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "initiator_local_user_id and target_federation_id are required", false)
		return
	}
	room, perr := a.engine.OpenDirectMessage(r.Context(), req.InitiatorLocalUserID, req.TargetFederationID, req.TxnID)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusCreated, room)
}

func (a *App) handleJoinRoom(w http.ResponseWriter, r *http.Request) {
	var req JoinRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" || req.FederationRoomID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id and federation_room_id are required", false)
		return
	}
	res, perr := a.engine.JoinRoom(r.Context(), req.ActorLocalUserID, req.FederationRoomID, req.OwnerDomain)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleKnockRoom(w http.ResponseWriter, r *http.Request) {
	var req KnockRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" || req.FederationRoomID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id and federation_room_id are required", false)
		return
	}
	res, perr := a.engine.SubmitKnock(r.Context(), req.ActorLocalUserID, req.FederationRoomID, req.OwnerDomain, req.Reason)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleDirectory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := protocol.DefaultDirectoryLimit
	if raw := q.Get("limit"); raw != "" {
		limit, _ = strconv.Atoi(raw)
	}
	if q.Get("peer") == "" || limit < 1 || limit > protocol.MaxDirectoryLimit {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, fmt.Sprintf("peer is required and limit must be 1-%d", protocol.MaxDirectoryLimit), false)
		return
	}
	page, perr := a.engine.PeerDirectory(r.Context(), q.Get("peer"), q.Get("after"), limit)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (a *App) handleBotCommands(w http.ResponseWriter, r *http.Request) {
	list, perr := a.engine.RoomBotCommands(r.Context(), r.PathValue("local_room_id"), r.PathValue("federation_id"))
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (a *App) handleLocalEphemeral(w http.ResponseWriter, r *http.Request) {
	var req LocalEphemeralRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ActorLocalUserID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id and kind are required", false)
		return
	}
	if req.Kind != adapterv1.EphemeralKindTyping && req.Kind != adapterv1.EphemeralKindPresence && req.Kind != adapterv1.EphemeralKindDraft {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "kind must be typing, presence or draft", false)
		return
	}
	if req.Kind == adapterv1.EphemeralKindDraft {
		if req.TxnID == "" || req.Rev < 1 {
			writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "draft requires txn_id and rev >= 1", false)
			return
		}
		_ = a.engine.SendLocalDraft(r.Context(), req.LocalRoomID, req.FederationRoomID, req.ActorLocalUserID, req.TxnID, req.Rev, req.Body, req.TTLMS, req.Cancelled)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	_ = a.engine.SendLocalEphemeral(r.Context(), req.LocalRoomID, req.FederationRoomID, req.ActorLocalUserID, req.Kind, req.Active, req.TTLMS)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleListPeers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"items": a.engine.ListPeers(r.Context())})
}

func (a *App) handleAddPeer(w http.ResponseWriter, r *http.Request) {
	var req AddPeerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Domain == "" || req.Endpoint == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "domain and endpoint are required", false)
		return
	}
	if err := a.engine.AddPeer(r.Context(), config.Peer{
		Domain:            req.Domain,
		Endpoint:          req.Endpoint,
		AllowInsecureHTTP: req.AllowInsecureHTTP,
	}); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "domain": req.Domain})
}

func (a *App) handleRemovePeer(w http.ResponseWriter, r *http.Request) {
	domain := r.PathValue("domain")
	if err := a.engine.RemovePeer(r.Context(), domain); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "peer not found", false)
			return
		}
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "removed", "domain": domain})
}

func (a *App) handleRequestPeering(w http.ResponseWriter, r *http.Request) {
	var req RequestPeeringRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Domain == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "domain is required", false)
		return
	}
	res, perr := a.engine.RequestPeering(r.Context(), config.Peer{Domain: req.Domain, Endpoint: req.Endpoint, AllowInsecureHTTP: req.AllowInsecureHTTP}, req.Message)
	if perr != nil {
		writeProtocolError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleListPeerRequests(w http.ResponseWriter, r *http.Request) {
	items, err := a.engine.ListPeerRequests(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *App) handleDecidePeerRequest(decide func(context.Context, string) error, status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		domain := r.PathValue("domain")
		if err := decide(r.Context(), domain); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "peering request not found", false)
				return
			}
			writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": status, "domain": domain})
	}
}

func (a *App) handleListKeys(w http.ResponseWriter, _ *http.Request) {
	set, err := keys.Load(a.cfg.Keys.File)
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), false)
		return
	}
	items := make([]KeySummary, 0, len(set.Keys))
	for _, k := range set.Keys {
		ks := KeySummary{KID: k.KID, Status: k.Status, NotBefore: k.NotBefore.Format(time.RFC3339)}
		if !k.ExpiresAt.IsZero() {
			ks.ExpiresAt = k.ExpiresAt.Format(time.RFC3339)
		}
		items = append(items, ks)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *App) handlePrepareKey(w http.ResponseWriter, r *http.Request) {
	var req PrepareKeyRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	var validFor time.Duration
	if req.ValidFor != "" {
		var err error
		if validFor, err = time.ParseDuration(req.ValidFor); err != nil {
			writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid valid_for duration", false)
			return
		}
	}
	k, err := keys.Prepare(a.cfg.Keys.File, a.now(), validFor)
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), false)
		return
	}
	_, _ = a.keys.ReloadIfChanged()
	writeJSON(w, http.StatusCreated, KeySummary{KID: k.KID, Status: k.Status, NotBefore: k.NotBefore.Format(time.RFC3339)})
}

func (a *App) handleActivateKey(w http.ResponseWriter, r *http.Request) {
	kid := r.PathValue("kid")
	if err := keys.Activate(a.cfg.Keys.File, kid); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	_, _ = a.keys.ReloadIfChanged()
	writeJSON(w, http.StatusOK, map[string]string{"status": "active", "kid": kid})
}

func (a *App) handleRetireKey(w http.ResponseWriter, r *http.Request) {
	kid := r.PathValue("kid")
	if err := keys.Retire(a.cfg.Keys.File, kid); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	_, _ = a.keys.ReloadIfChanged()
	writeJSON(w, http.StatusOK, map[string]string{"status": "retired", "kid": kid})
}

func (a *App) handleListDeadLetters(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	dls, err := a.engine.DeadLetters(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	items := make([]DeadLetterItem, 0, len(dls))
	for _, d := range dls {
		items = append(items, DeadLetterItem{
			ID: d.ID, Kind: d.Kind, RoomID: d.RoomID, EventID: d.EventID, Peer: d.Peer,
			Code: d.Code, Message: d.Message, At: d.CreatedAt.Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *App) handleReplayDeadLetter(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid dead letter id", false)
		return
	}
	if err := a.engine.ReplayDeadLetter(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "dead letter not found", false)
			return
		}
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "replayed", "id": id})
}

func (a *App) handleDeleteDeadLetter(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid dead letter id", false)
		return
	}
	if err := a.engine.DeleteDeadLetter(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "dead letter not found", false)
			return
		}
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "id": id})
}

func (a *App) handleListBlocks(w http.ResponseWriter, r *http.Request) {
	blocks, err := a.engine.ListBlocks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	items := make([]BlockItem, 0, len(blocks))
	for _, b := range blocks {
		items = append(items, BlockItem{Kind: b.Kind, Target: b.Target, Reason: b.Reason, CreatedAt: b.CreatedAt.Format(time.RFC3339)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *App) handleAddBlock(w http.ResponseWriter, r *http.Request) {
	var req BlockRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Kind == "" || req.Target == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "kind and target are required", false)
		return
	}
	if err := a.engine.AddBlock(r.Context(), req.Kind, req.Target, req.Reason); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "blocked", "kind": req.Kind, "target": req.Target})
}

func (a *App) handleRemoveBlock(w http.ResponseWriter, r *http.Request) {
	kind := store.BlockKind(r.PathValue("kind"))
	target := r.PathValue("target")
	if err := a.engine.RemoveBlock(r.Context(), kind, target); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "block entry not found", false)
			return
		}
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "unblocked", "kind": kind, "target": target})
}

func (a *App) handleRefreshProfiles(w http.ResponseWriter, r *http.Request) {
	var req RefreshProfilesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid refresh profiles request", false)
		return
	}
	report, err := a.engine.RefreshProfiles(r.Context(), req.FederationID)
	if err != nil {
		if errors.Is(err, federation.ErrInvalidProfileRefresh) {
			writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
			return
		}
		writeError(w, http.StatusBadGateway, adapterv1.ErrorCodeInternalError, err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, report)
}
