package refsite

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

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
	mux.HandleFunc("PATCH /rooms/{room_id}/messages/{federation_id}", s.requireAuth(s.handleEditRoomMessage))
	mux.HandleFunc("POST /rooms/{room_id}/messages/{federation_id}/redact", s.requireAuth(s.handleRedactRoomMessage))
	mux.HandleFunc("PUT /rooms/{room_id}/messages/{federation_id}/reactions", s.requireAuth(s.handleSetReaction))

	mux.HandleFunc("PUT /rooms/{room_id}/members/{federation_user_id}", s.requireAuth(s.handleApplyMemberChange))
	mux.HandleFunc("PUT /rooms/{room_id}/read-receipts", s.requireAuth(s.handleUpdateReadReceipt))
	mux.HandleFunc("POST /rooms/{room_id}/ephemeral", s.requireAuth(s.handlePushEphemeral))

	mux.HandleFunc("GET /users/{local_user_id}", s.requireAuth(s.handleGetLocalUser))
	mux.HandleFunc("GET /rooms/{room_id}", s.requireAuth(s.handleGetRoom))
	mux.HandleFunc("GET /rooms/{room_id}/members", s.requireAuth(s.handleListRoomMembers))

	mux.HandleFunc("PUT /rooms/{room_id}/federation", s.requireAuth(s.handleEnableRoomFederation))
	mux.HandleFunc("DELETE /rooms/{room_id}/federation", s.requireAuth(s.handleDisableRoomFederation))
	mux.HandleFunc("POST /rooms/{room_id}/invitations", s.requireAuth(s.handleInviteRemoteUser))
	mux.HandleFunc("POST /direct-messages", s.requireAuth(s.handleOpenDirectMessage))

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

func (s *Site) handleUpsertShadowUser(w http.ResponseWriter, r *http.Request) {
	var req adapterv1.UpsertShadowUserRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if !validateFedID(req.FederationID) || strings.TrimSpace(req.DisplayName) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "federation_id and display_name are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if localID, exists := s.shadowByFedID[req.FederationID]; exists {
		st := s.users[localID]
		if !st.anonymized {
			st.user.DisplayName = req.DisplayName
			st.user.AvatarURL = req.AvatarURL
			st.user.Bio = req.Bio
		}
		st.updatedAt = now
		writeJSON(w, http.StatusOK, s.shadowUserViewLocked(st))
		return
	}

	localID := s.allocID("shadow-user")
	st := &localUserState{
		user: adapterv1.LocalUser{
			LocalUserID:  localID,
			DisplayName:  req.DisplayName,
			AvatarURL:    req.AvatarURL,
			Bio:          req.Bio,
			IsShadow:     true,
			CanLogin:     false,
			FederationID: req.FederationID,
			Privacy: adapterv1.UserPrivacySettings{
				AllowFederatedDM:  false,
				ShareReadReceipts: false,
				SharePresence:     false,
			},
		},
		updatedAt: now,
	}
	s.users[localID] = st
	s.shadowByFedID[req.FederationID] = localID
	s.shadowOrder = append(s.shadowOrder, req.FederationID)

	writeJSON(w, http.StatusOK, s.shadowUserViewLocked(st))
}

func (s *Site) handleListShadowUsers(w http.ResponseWriter, r *http.Request) {
	after := r.URL.Query().Get("after")
	limit, err := parseIntRange(r.URL.Query().Get("limit"), 100, 1, 500)
	if err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	start := cursorOffset(after, len(s.shadowOrder))
	end := min(start+limit, len(s.shadowOrder))
	items := make([]adapterv1.ShadowUser, 0, end-start)
	for _, fedID := range s.shadowOrder[start:end] {
		items = append(items, s.shadowUserViewLocked(s.users[s.shadowByFedID[fedID]]))
	}
	hasMore := end < len(s.shadowOrder)
	nextCursor := ""
	if hasMore {
		nextCursor = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, adapterv1.ShadowUserListResponse{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	})
}

func (s *Site) handleGetShadowUser(w http.ResponseWriter, r *http.Request) {
	fedID := r.PathValue("federation_id")

	s.mu.Lock()
	defer s.mu.Unlock()

	localID, ok := s.shadowByFedID[fedID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "shadow user not found", false)
		return
	}
	writeJSON(w, http.StatusOK, s.shadowUserViewLocked(s.users[localID]))
}

func (s *Site) handleAnonymizeShadowUser(w http.ResponseWriter, r *http.Request) {
	fedID := r.PathValue("federation_id")
	var req adapterv1.AnonymizeShadowUserRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.EventFederationID) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "event_federation_id is required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	localID, ok := s.shadowByFedID[fedID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "shadow user not found", false)
		return
	}
	st := s.users[localID]
	if !s.anonymizedEvts[req.EventFederationID] {
		placeholder := strings.TrimSpace(req.PlaceholderName)
		if placeholder == "" {
			placeholder = "已注销用户"
		}
		st.user.DisplayName = placeholder
		st.user.AvatarURL = ""
		st.user.Bio = ""
		st.anonymized = true
		st.updatedAt = time.Now().UTC()
		s.anonymizedEvts[req.EventFederationID] = true
	}
	writeJSON(w, http.StatusOK, s.shadowUserViewLocked(st))
}

func (s *Site) handleUpsertMirrorRoom(w http.ResponseWriter, r *http.Request) {
	var req adapterv1.UpsertMirrorRoomRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if !validateFedID(req.FederationRoomID) || strings.TrimSpace(req.OwnerDomain) == "" || strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "federation_room_id, owner_domain and name are required", false)
		return
	}
	if req.Kind != adapterv1.RoomKindGroup && req.Kind != adapterv1.RoomKindDirect {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid room kind", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if localID, exists := s.mirrorByFedID[req.FederationRoomID]; exists {
		rs := s.rooms[localID]
		rs.room.Name = req.Name
		rs.room.OwnerDomain = req.OwnerDomain
		rs.updatedAt = now
		writeJSON(w, http.StatusOK, s.mirrorRoomViewLocked(rs))
		return
	}

	localID := s.allocID("mirror-room")
	rs := newRoomState(adapterv1.Room{
		LocalRoomID:      localID,
		Name:             req.Name,
		Kind:             req.Kind,
		Federated:        true,
		FederationRoomID: req.FederationRoomID,
		Role:             adapterv1.FederationRoleMirror,
		OwnerDomain:      req.OwnerDomain,
		ReadOnly:         false,
	}, now)
	s.rooms[localID] = rs
	s.mirrorByFedID[req.FederationRoomID] = localID
	s.mirrorOrder = append(s.mirrorOrder, req.FederationRoomID)

	writeJSON(w, http.StatusOK, s.mirrorRoomViewLocked(rs))
}

func (s *Site) handleListMirrorRooms(w http.ResponseWriter, r *http.Request) {
	after := r.URL.Query().Get("after")
	limit, err := parseIntRange(r.URL.Query().Get("limit"), 100, 1, 500)
	if err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	start := cursorOffset(after, len(s.mirrorOrder))
	end := min(start+limit, len(s.mirrorOrder))
	items := make([]adapterv1.MirrorRoom, 0, end-start)
	for _, fedRoomID := range s.mirrorOrder[start:end] {
		items = append(items, s.mirrorRoomViewLocked(s.rooms[s.mirrorByFedID[fedRoomID]]))
	}
	hasMore := end < len(s.mirrorOrder)
	nextCursor := ""
	if hasMore {
		nextCursor = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, adapterv1.MirrorRoomListResponse{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	})
}

func (s *Site) handleGetMirrorRoom(w http.ResponseWriter, r *http.Request) {
	fedRoomID := r.PathValue("federation_room_id")

	s.mu.Lock()
	defer s.mu.Unlock()

	localID, ok := s.mirrorByFedID[fedRoomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "mirror room not found", false)
		return
	}
	writeJSON(w, http.StatusOK, s.mirrorRoomViewLocked(s.rooms[localID]))
}

func (s *Site) handleWriteRoomMessage(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.WriteMessageRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if !validateFedID(req.FederationID) || !validateFedID(req.SenderFederationID) || req.Seq < 1 || strings.TrimSpace(req.EventType) == "" || strings.TrimSpace(req.FallbackText) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "federation_id, sender_federation_id, seq>=1, event_type and fallback_text are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	if rs.room.ReadOnly {
		writeError(w, http.StatusConflict, adapterv1.ErrorCodeRoomArchived, "room is read-only archive", false)
		return
	}

	// 按 federation_id 幂等去重：重复提交直接返回既有消息记录，绝不写发件箱。
	if existingID, dup := rs.msgByFedID[req.FederationID]; dup {
		writeJSON(w, http.StatusOK, *rs.messages[existingID])
		return
	}

	senderLocalID, ok := s.shadowByFedID[req.SenderFederationID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "sender shadow user not found", false)
		return
	}

	content := req.Content
	if len(content) == 0 {
		content = json.RawMessage(`{}`)
	}

	msgID := s.allocID("msg")
	rec := &adapterv1.MessageRecord{
		LocalMessageID:      msgID,
		LocalRoomID:         roomID,
		FederationID:        req.FederationID,
		Seq:                 req.Seq,
		SenderLocalUserID:   senderLocalID,
		SenderFederationID:  req.SenderFederationID,
		EventType:           req.EventType,
		Content:             content,
		FallbackText:        req.FallbackText,
		ReplyToFederationID: req.ReplyToFederationID,
		CreatedAt:           time.Now().UTC(),
	}
	rs.messages[msgID] = rec
	rs.msgByFedID[req.FederationID] = msgID
	rs.msgOrder = append(rs.msgOrder, msgID)

	writeJSON(w, http.StatusCreated, *rec)
}

func (s *Site) handleListRoomMessages(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	fedID := r.URL.Query().Get("federation_id")
	after := r.URL.Query().Get("after")
	limit, err := parseIntRange(r.URL.Query().Get("limit"), 100, 1, 500)
	if err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}

	if fedID != "" {
		items := make([]adapterv1.MessageRecord, 0, 1)
		if localID, exists := rs.msgByFedID[fedID]; exists {
			items = append(items, *rs.messages[localID])
		}
		writeJSON(w, http.StatusOK, adapterv1.MessageListResponse{
			Items:      items,
			NextCursor: "",
			HasMore:    false,
		})
		return
	}

	// 只返回已绑定 federation_id 的持久化映射，供边车重建消息映射。
	federated := make([]adapterv1.MessageRecord, 0, len(rs.msgOrder))
	for _, id := range rs.msgOrder {
		if m := rs.messages[id]; m.FederationID != "" {
			federated = append(federated, *m)
		}
	}
	start := cursorOffset(after, len(federated))
	end := min(start+limit, len(federated))
	hasMore := end < len(federated)
	nextCursor := ""
	if hasMore {
		nextCursor = strconv.Itoa(end)
	}
	writeJSON(w, http.StatusOK, adapterv1.MessageListResponse{
		Items:      federated[start:end],
		NextCursor: nextCursor,
		HasMore:    hasMore,
	})
}

func (s *Site) handleAckRoomMessage(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.AckMessageRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.TxnID) == "" || !validateFedID(req.FederationID) || req.Seq < 1 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "txn_id, federation_id and seq>=1 are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	localID, exists := rs.msgByTxnID[req.TxnID]
	if !exists {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "pending message with txn_id not found", false)
		return
	}

	rec := rs.messages[localID]
	if rec.FederationID != "" {
		if rec.FederationID != req.FederationID || rec.Seq != req.Seq {
			writeError(w, http.StatusConflict, adapterv1.ErrorCodeConflict, "txn_id already acknowledged with different federation_id or seq", false)
			return
		}
		writeJSON(w, http.StatusOK, *rec)
		return
	}

	rec.FederationID = req.FederationID
	rec.Seq = req.Seq
	rs.msgByFedID[req.FederationID] = localID

	writeJSON(w, http.StatusOK, *rec)
}

func (s *Site) handleEditRoomMessage(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	fedID := r.PathValue("federation_id")
	var req adapterv1.EditMessageRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.EditFederationID) == "" || !validateFedID(req.SenderFederationID) || req.Seq < 1 || strings.TrimSpace(req.FallbackText) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "edit_federation_id, sender_federation_id, seq>=1 and fallback_text are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	localID, exists := rs.msgByFedID[fedID]
	if !exists {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "message not found", false)
		return
	}
	rec := rs.messages[localID]
	if !rs.editEvents[req.EditFederationID] {
		if len(req.Content) > 0 {
			rec.Content = req.Content
		}
		rec.FallbackText = req.FallbackText
		rec.Edited = true
		rs.editEvents[req.EditFederationID] = true
	}
	writeJSON(w, http.StatusOK, *rec)
}

func (s *Site) handleRedactRoomMessage(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	fedID := r.PathValue("federation_id")
	var req adapterv1.RedactMessageRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.RedactFederationID) == "" || !validateFedID(req.SenderFederationID) || req.Seq < 1 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "redact_federation_id, sender_federation_id and seq>=1 are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	localID, exists := rs.msgByFedID[fedID]
	if !exists {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "message not found", false)
		return
	}
	rec := rs.messages[localID]
	if !rs.redactEvents[req.RedactFederationID] {
		rec.Content = json.RawMessage(`{}`)
		rec.FallbackText = ""
		rec.Redacted = true
		rs.redactEvents[req.RedactFederationID] = true
	}
	writeJSON(w, http.StatusOK, *rec)
}

func (s *Site) handleSetReaction(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	msgFedID := r.PathValue("federation_id")
	var req adapterv1.SetReactionRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.EventFederationID) == "" || !validateFedID(req.SenderFederationID) || strings.TrimSpace(req.Emoji) == "" || req.Seq < 1 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid reaction request", false)
		return
	}
	if req.Action != adapterv1.ReactionActionAdd && req.Action != adapterv1.ReactionActionRemove {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid reaction action", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	if _, exists := rs.msgByFedID[msgFedID]; !exists {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "message not found", false)
		return
	}
	if prev, dup := rs.reactionEvents[req.EventFederationID]; dup {
		writeJSON(w, http.StatusOK, prev)
		return
	}

	key := msgFedID + "|" + req.SenderFederationID + "|" + req.Emoji
	active := req.Action == adapterv1.ReactionActionAdd
	if active {
		rs.reactions[key] = true
	} else {
		delete(rs.reactions, key)
	}
	rec := adapterv1.ReactionRecord{
		MessageFederationID: msgFedID,
		SenderFederationID:  req.SenderFederationID,
		Emoji:               req.Emoji,
		Active:              active,
	}
	rs.reactionEvents[req.EventFederationID] = rec
	writeJSON(w, http.StatusOK, rec)
}

func (s *Site) handleApplyMemberChange(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	targetFedID := r.PathValue("federation_user_id")
	var req adapterv1.MemberChangeRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.EventFederationID) == "" || !validateFedID(req.ActorFederationID) || req.Seq < 1 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid member change request", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	localUserID, exists := s.shadowByFedID[targetFedID]
	if !exists {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "target shadow user not found", false)
		return
	}

	member, ok := rs.members[localUserID]
	if !ok {
		member = &adapterv1.RoomMember{
			LocalUserID:  localUserID,
			FederationID: targetFedID,
			IsShadow:     true,
			Role:         adapterv1.MemberRoleMember,
			Active:       true,
		}
		rs.members[localUserID] = member
	}

	if !rs.memberEvents[req.EventFederationID] {
		switch req.Action {
		case adapterv1.MemberActionJoin:
			member.Active = true
			if req.Role != "" {
				member.Role = req.Role
			}
		case adapterv1.MemberActionLeave, adapterv1.MemberActionKick:
			member.Active = false
		case adapterv1.MemberActionMute:
			member.Muted = true
			member.MutedUntil = req.MutedUntil
		case adapterv1.MemberActionUnmute:
			member.Muted = false
			member.MutedUntil = nil
		case adapterv1.MemberActionRole:
			if req.Role == "" {
				writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "role is required for role action", false)
				return
			}
			member.Role = req.Role
		default:
			writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "unsupported member action", false)
			return
		}
		rs.memberEvents[req.EventFederationID] = true
	}

	writeJSON(w, http.StatusOK, *member)
}

func (s *Site) handleUpdateReadReceipt(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.UpdateReadReceiptRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if !validateFedID(req.FederationUserID) || req.LastReadSeq < 1 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "federation_user_id and last_read_seq>=1 are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	cur, exists := rs.readReceipts[req.FederationUserID]
	if !exists || req.LastReadSeq > cur.LastReadSeq {
		cur = adapterv1.ReadReceipt{
			LocalRoomID:      roomID,
			FederationUserID: req.FederationUserID,
			LastReadSeq:      req.LastReadSeq,
			UpdatedAt:        time.Now().UTC(),
		}
		rs.readReceipts[req.FederationUserID] = cur
	}
	writeJSON(w, http.StatusOK, cur)
}

func (s *Site) handlePushEphemeral(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.EphemeralEventRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if (req.Kind != adapterv1.EphemeralKindTyping && req.Kind != adapterv1.EphemeralKindPresence) || !validateFedID(req.SenderFederationID) {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid ephemeral event", false)
		return
	}

	s.mu.Lock()
	_, ok := s.rooms[roomID]
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Site) handleGetLocalUser(w http.ResponseWriter, r *http.Request) {
	localUserID := r.PathValue("local_user_id")

	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.users[localUserID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "user not found", false)
		return
	}
	writeJSON(w, http.StatusOK, st.user)
}

func (s *Site) handleGetRoom(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	writeJSON(w, http.StatusOK, rs.room)
}

func (s *Site) handleListRoomMembers(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	items := make([]adapterv1.RoomMember, 0, len(rs.members))
	for _, m := range rs.members {
		items = append(items, *m)
	}
	slices.SortFunc(items, func(a, b adapterv1.RoomMember) int {
		return strings.Compare(a.LocalUserID, b.LocalUserID)
	})
	writeJSON(w, http.StatusOK, adapterv1.RoomMemberListResponse{Items: items})
}

func (s *Site) handleEnableRoomFederation(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.EnableFederationRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.ActorLocalUserID) == "" || !validateFedID(req.FederationRoomID) || strings.TrimSpace(req.OwnerDomain) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id, federation_room_id and owner_domain are required", false)
		return
	}
	if req.Role != adapterv1.FederationRoleOwner && req.Role != adapterv1.FederationRoleMirror {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "role must be owner or mirror", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	actor, ok := s.users[req.ActorLocalUserID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "actor user not found", false)
		return
	}
	if actor.user.IsShadow {
		writeError(w, http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden, "shadow users cannot enable room federation", false)
		return
	}

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}

	changed := !rs.room.Federated || rs.room.FederationRoomID != req.FederationRoomID || rs.room.Role != req.Role
	rs.room.Federated = true
	rs.room.FederationRoomID = req.FederationRoomID
	rs.room.Role = req.Role
	rs.room.OwnerDomain = req.OwnerDomain
	rs.room.ReadOnly = false
	rs.updatedAt = time.Now().UTC()

	if changed {
		payload, _ := json.Marshal(map[string]any{
			"federation_room_id": req.FederationRoomID,
			"role":               req.Role,
			"owner_domain":       req.OwnerDomain,
		})
		s.appendOutboxLocked(r.Context(), adapterv1.OutboxEvent{
			EventType:        adapterv1.EventRoomFederated,
			LocalRoomID:      roomID,
			FederationRoomID: req.FederationRoomID,
			ActorLocalUserID: req.ActorLocalUserID,
			OccurredAt:       rs.updatedAt,
			Payload:          payload,
			FallbackText:     "房间已开启联邦",
		})
	}

	writeJSON(w, http.StatusOK, rs.room)
}

func (s *Site) handleDisableRoomFederation(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	actorID := r.URL.Query().Get("actor_local_user_id")

	s.mu.Lock()
	defer s.mu.Unlock()

	if actorID != "" {
		actor, ok := s.users[actorID]
		if !ok {
			writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "actor user not found", false)
			return
		}
		if actor.user.IsShadow {
			writeError(w, http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden, "shadow users cannot disable room federation", false)
			return
		}
	}

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	wasFederated := rs.room.Federated
	rs.room.Federated = false
	if rs.room.Role == adapterv1.FederationRoleMirror {
		rs.room.ReadOnly = true
	}
	rs.updatedAt = time.Now().UTC()

	if wasFederated && actorID != "" {
		payload, _ := json.Marshal(map[string]any{"federation_room_id": rs.room.FederationRoomID})
		s.appendOutboxLocked(r.Context(), adapterv1.OutboxEvent{
			EventType:        adapterv1.EventRoomUnfederated,
			LocalRoomID:      roomID,
			FederationRoomID: rs.room.FederationRoomID,
			ActorLocalUserID: actorID,
			OccurredAt:       rs.updatedAt,
			Payload:          payload,
			FallbackText:     "房间已退出联邦",
		})
	}

	writeJSON(w, http.StatusOK, rs.room)
}

func (s *Site) handleInviteRemoteUser(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.InviteRemoteUserRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.ActorLocalUserID) == "" || !validateFedID(req.TargetFederationID) || strings.TrimSpace(req.TxnID) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id, target_federation_id and txn_id are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	actor, ok := s.users[req.ActorLocalUserID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "actor user not found", false)
		return
	}
	if actor.user.IsShadow {
		writeError(w, http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden, "shadow users cannot invite remote users", false)
		return
	}

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	if !rs.room.Federated || rs.room.ReadOnly {
		writeError(w, http.StatusConflict, adapterv1.ErrorCodeConflict, "room is not active for federation", false)
		return
	}

	key := roomID + "|" + req.TxnID
	if existing, dup := s.invitationsByTx[key]; dup {
		writeJSON(w, http.StatusOK, existing)
		return
	}

	now := time.Now().UTC()
	inv := adapterv1.InvitationRecord{
		InvitationID:       s.allocID("inv"),
		LocalRoomID:        roomID,
		FederationRoomID:   rs.room.FederationRoomID,
		TargetFederationID: req.TargetFederationID,
		TxnID:              req.TxnID,
		CreatedAt:          now,
	}
	s.invitationsByTx[key] = inv

	payload, _ := json.Marshal(map[string]string{
		"invitation_id":        inv.InvitationID,
		"target_federation_id": req.TargetFederationID,
	})
	s.appendOutboxLocked(r.Context(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventRoomInvite,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: req.ActorLocalUserID,
		TxnID:            req.TxnID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     "邀请远端用户 " + req.TargetFederationID,
	})

	writeJSON(w, http.StatusCreated, inv)
}

func (s *Site) handleOpenDirectMessage(w http.ResponseWriter, r *http.Request) {
	var req adapterv1.OpenDirectMessageRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.InitiatorLocalUserID) == "" || !validateFedID(req.TargetFederationID) || !validateFedID(req.FederationRoomID) || strings.TrimSpace(req.TxnID) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "initiator_local_user_id, target_federation_id, federation_room_id and txn_id are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	initiator, ok := s.users[req.InitiatorLocalUserID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "initiator user not found", false)
		return
	}
	if initiator.user.IsShadow {
		writeError(w, http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden, "shadow users cannot initiate direct messages", false)
		return
	}

	if existingRoomID, dup := s.dmByTxn[req.TxnID]; dup {
		writeJSON(w, http.StatusOK, s.rooms[existingRoomID].room)
		return
	}

	ownerDomain := ""
	if parts := strings.SplitN(req.FederationRoomID, "@", 2); len(parts) == 2 {
		ownerDomain = parts[1]
	}

	now := time.Now().UTC()
	localRoomID := s.allocID("dm-room")
	rs := newRoomState(adapterv1.Room{
		LocalRoomID:      localRoomID,
		Name:             "DM with " + req.TargetFederationID,
		Kind:             adapterv1.RoomKindDirect,
		Federated:        true,
		FederationRoomID: req.FederationRoomID,
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      ownerDomain,
		ReadOnly:         false,
	}, now)
	rs.members[req.InitiatorLocalUserID] = &adapterv1.RoomMember{
		LocalUserID: req.InitiatorLocalUserID,
		IsShadow:    false,
		Role:        adapterv1.MemberRoleOwner,
		Active:      true,
	}
	s.rooms[localRoomID] = rs
	s.dmByTxn[req.TxnID] = localRoomID

	payload, _ := json.Marshal(map[string]string{
		"target_federation_id": req.TargetFederationID,
		"federation_room_id":   req.FederationRoomID,
	})
	s.appendOutboxLocked(r.Context(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventDMOpen,
		LocalRoomID:      localRoomID,
		FederationRoomID: req.FederationRoomID,
		ActorLocalUserID: req.InitiatorLocalUserID,
		TxnID:            req.TxnID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     "发起跨站私聊 " + req.TargetFederationID,
	})

	writeJSON(w, http.StatusCreated, rs.room)
}

func decodeJSONBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 2<<20))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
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
