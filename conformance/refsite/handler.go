package refsite

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// Handler 返回挂载全部适配接口 v1 端点与参考站点登录探针的 http.Handler。
func (s *Site) Handler() http.Handler {
	mux := http.NewServeMux()

	// 参考站点面向用户的真实登录校验探针（不走适配接口 Bearer 密钥）。
	mux.HandleFunc("POST "+LoginProbePath, s.handleLoginProbe)

	// 以下为 OpenAPI 3.1 定义的全部适配接口 v1 端点，全部强制共享密钥鉴权。
	mux.HandleFunc("GET /capabilities", s.requireAuth(s.handleGetCapabilities))
	mux.HandleFunc("GET /outbox", s.requireAuth(s.handlePollOutbox))

	mux.HandleFunc("PUT /shadow-users", s.requireAuth(s.handleUpsertShadowUser))
	mux.HandleFunc("GET /shadow-users", s.requireAuth(s.handleListShadowUsers))
	mux.HandleFunc("GET /shadow-users/{federation_id}", s.requireAuth(s.handleGetShadowUser))
	mux.HandleFunc("POST /shadow-users/{federation_id}/anonymize", s.requireAuth(s.handleAnonymizeShadowUser))

	mux.HandleFunc("PUT /mirror-rooms", s.requireAuth(s.handleUpsertMirrorRoom))
	mux.HandleFunc("GET /mirror-rooms", s.requireAuth(s.handleListMirrorRooms))
	mux.HandleFunc("GET /mirror-rooms/{federation_room_id}", s.requireAuth(s.handleGetMirrorRoom))

	mux.HandleFunc("POST /rooms/{room_id}/messages", s.requireAuth(s.handleWriteRoomMessage))
	mux.HandleFunc("GET /rooms/{room_id}/messages", s.requireAuth(s.handleListRoomMessages))
	mux.HandleFunc("POST /rooms/{room_id}/messages/ack", s.requireAuth(s.handleAckRoomMessage))
	mux.HandleFunc("POST /rooms/{room_id}/messages/reject", s.requireAuth(s.handleRejectRoomMessage))
	mux.HandleFunc("PATCH /rooms/{room_id}/messages/{federation_id}", s.requireAuth(s.handleEditRoomMessage))
	mux.HandleFunc("POST /rooms/{room_id}/messages/{federation_id}/redact", s.requireAuth(s.handleRedactRoomMessage))
	mux.HandleFunc("PUT /rooms/{room_id}/messages/{federation_id}/reactions", s.requireAuth(s.handleSetReaction))

	mux.HandleFunc("PUT /rooms/{room_id}/state", s.requireAuth(s.handleUpdateRoomState))
	mux.HandleFunc("PUT /rooms/{room_id}/members/{federation_user_id}", s.requireAuth(s.handleApplyMemberChange))
	mux.HandleFunc("PUT /rooms/{room_id}/read-receipts", s.requireAuth(s.handleUpdateReadReceipt))
	mux.HandleFunc("POST /rooms/{room_id}/ephemeral", s.requireAuth(s.handlePushEphemeral))

	mux.HandleFunc("GET /users/{local_user_id}", s.requireAuth(s.handleGetLocalUser))
	mux.HandleFunc("GET /users/{local_user_id}/commands", s.requireAuth(s.handleListBotCommands))
	mux.HandleFunc("GET /bot-functions", s.requireAuth(s.handleListBotFunctions))
	mux.HandleFunc("POST /bot-functions/{name}/preview", s.requireAuth(s.handlePreviewBotFunction))
	mux.HandleFunc("POST /bot-functions/{name}/execute", s.requireAuth(s.handleExecuteBotFunction))
	mux.HandleFunc("GET /rooms", s.requireAuth(s.handleListFederatedRooms))
	mux.HandleFunc("GET /rooms/{room_id}", s.requireAuth(s.handleGetRoom))
	mux.HandleFunc("GET /rooms/{room_id}/members", s.requireAuth(s.handleListRoomMembers))

	mux.HandleFunc("PUT /rooms/{room_id}/federation", s.requireAuth(s.handleEnableRoomFederation))
	mux.HandleFunc("DELETE /rooms/{room_id}/federation", s.requireAuth(s.handleDisableRoomFederation))
	mux.HandleFunc("POST /rooms/{room_id}/continuation", s.requireAuth(s.handleContinueRoom))
	mux.HandleFunc("PUT /rooms/{room_id}/successor", s.requireAuth(s.handleSetRoomSuccessor))
	mux.HandleFunc("POST /rooms/{room_id}/invitations", s.requireAuth(s.handleInviteRemoteUser))
	mux.HandleFunc("POST /rooms/{room_id}/knocks", s.requireAuth(s.handlePushKnock))
	mux.HandleFunc("POST /knock-results", s.requireAuth(s.handlePushKnockResult))
	mux.HandleFunc("POST /direct-messages", s.requireAuth(s.handleOpenDirectMessage))
	mux.HandleFunc("GET /media/{media_id}", s.requireAuth(s.handleGetLocalMedia))

	return mux
}

func (s *Site) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get(adapterv1.HeaderAuthorization)
		if !strings.HasPrefix(auth, adapterv1.AuthSchemeBearer) {
			writeError(w, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized, "missing bearer shared secret", false)
			return
		}
		token := strings.TrimPrefix(auth, adapterv1.AuthSchemeBearer)
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.secret)) != 1 {
			writeError(w, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized, "invalid shared secret", false)
			return
		}
		next(w, r)
	}
}

func (s *Site) handleLoginProbe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID string `json:"user_id"`
	}
	if err := decodeJSONBody(r, &req); err != nil || strings.TrimSpace(req.UserID) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "user_id is required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.users[req.UserID]
	if !ok {
		if localID, mapped := s.shadowByFedID[req.UserID]; mapped {
			st = s.users[localID]
			ok = st != nil
		}
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized, "unknown user", false)
		return
	}
	if st.user.IsShadow || !st.user.CanLogin {
		writeError(w, http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden, "shadow users cannot log in", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"local_user_id": st.user.LocalUserID,
	})
}

func (s *Site) handleGetCapabilities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, adapterv1.CapabilitiesResponse{
		AdapterVersion: adapterv1.AdapterVersion,
		Capabilities:   slices.Clone(s.capabilities),
		SupportsPush:   s.pushURL != "",
	})
}

func (s *Site) handlePollOutbox(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after := q.Get("after")
	limit, err := parseIntRange(q.Get("limit"), 50, 1, 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid limit: "+err.Error(), false)
		return
	}
	waitSec, err := parseIntRange(q.Get("wait"), 0, 0, 30)
	if err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid wait: "+err.Error(), false)
		return
	}

	resp, err := s.pollOutbox(r.Context(), after, limit, waitSec)
	if err != nil {
		if errors.Is(err, r.Context().Err()) {
			return
		}
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func decodeJSONBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 2<<20))
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code adapterv1.ErrorCode, msg string, retryable bool) {
	writeJSON(w, status, adapterv1.ErrorResponse{
		Error: adapterv1.ErrorDetail{
			Code:      code,
			Message:   msg,
			Retryable: retryable,
		},
	})
}

func parseIntRange(raw string, def, minVal, maxVal int) (int, error) {
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, err
	}
	if v < minVal || v > maxVal {
		return 0, errors.New("out of allowed range")
	}
	return v, nil
}

func paginateSlice[T any](all []T, after string, limit int) (items []T, nextCursor string, hasMore bool) {
	start := cursorOffset(after, len(all))
	end := min(start+limit, len(all))
	page := make([]T, end-start)
	copy(page, all[start:end])
	hasMore = end < len(all)
	if hasMore {
		nextCursor = strconv.Itoa(end)
	}
	return page, nextCursor, hasMore
}

func cursorOffset(after string, total int) int {
	if after == "" {
		return 0
	}
	v, err := strconv.Atoi(after)
	if err != nil || v < 0 {
		return 0
	}
	if v > total {
		return total
	}
	return v
}
