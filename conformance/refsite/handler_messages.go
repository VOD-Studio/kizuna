package refsite

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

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
	if !ok && req.EventType == adapterv1.EventExtCardCreate {
		// 卡片由房间持有方生成，发送者可能是本站自己的机器人。
		senderLocalID, _, _, _, ok = s.resolveMemberTargetLocked(req.SenderFederationID)
	}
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
		LocalMessageID:         msgID,
		LocalRoomID:            roomID,
		FederationID:           req.FederationID,
		Seq:                    req.Seq,
		SenderLocalUserID:      senderLocalID,
		SenderFederationID:     req.SenderFederationID,
		EventType:              req.EventType,
		Content:                content,
		FallbackText:           req.FallbackText,
		ReplyToFederationID:    req.ReplyToFederationID,
		ThreadRootFederationID: req.ThreadRootFederationID,
		TxnID:                  req.TxnID,
		CreatedAt:              time.Now().UTC(),
	}
	rs.messages[msgID] = rec
	rs.msgByFedID[req.FederationID] = msgID
	rs.msgOrder = append(rs.msgOrder, msgID)
	if req.TxnID != "" {
		delete(rs.drafts, draftKey{senderFedID: req.SenderFederationID, txnID: req.TxnID})
	}
	if req.ResolvedMentions != nil {
		rs.messageMentions[req.FederationID] = cloneResolvedMentions(*req.ResolvedMentions)
	}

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
	items, nextCursor, hasMore := paginateSlice(federated, after, limit)
	writeJSON(w, http.StatusOK, adapterv1.MessageListResponse{
		Items:      items,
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
	localID, exists := rs.msgByTxn[req.TxnID]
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

func (s *Site) handleRejectRoomMessage(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.RejectMessageRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.TxnID) == "" || strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.Message) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "txn_id, code and message are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	rs.rejectedTxns[req.TxnID] = req
	w.WriteHeader(http.StatusNoContent)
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
	if rs.room.ReadOnly {
		writeError(w, http.StatusConflict, adapterv1.ErrorCodeRoomArchived, "room is read-only archive", false)
		return
	}
	localID, exists := rs.msgByFedID[fedID]
	if !exists {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "message not found", false)
		return
	}
	rec := rs.messages[localID]
	if rs.editEvents[req.EditFederationID] {
		writeJSON(w, http.StatusOK, *rec)
		return
	}
	if rec.Redacted {
		writeError(w, http.StatusConflict, adapterv1.ErrorCodeConflict, "cannot edit a redacted message", false)
		return
	}
	if len(req.Content) > 0 {
		rec.Content = req.Content
	}
	rec.FallbackText = req.FallbackText
	rec.Edited = true
	rs.editEvents[req.EditFederationID] = true
	if req.ResolvedMentions != nil {
		rs.editMentions[req.EditFederationID] = cloneResolvedMentions(*req.ResolvedMentions)
		rs.messageMentions[fedID] = cloneResolvedMentions(*req.ResolvedMentions)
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
	if rs.room.ReadOnly {
		writeError(w, http.StatusConflict, adapterv1.ErrorCodeRoomArchived, "room is read-only archive", false)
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
	if req.Media != nil && (strings.TrimSpace(req.Media.MediaID) == "" || strings.TrimSpace(req.Media.MimeType) == "") {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "reaction media requires media_id and mime_type", false)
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
	if _, exists := rs.msgByFedID[msgFedID]; !exists {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "message not found", false)
		return
	}
	if prev, dup := rs.reactionEvents[req.EventFederationID]; dup {
		writeJSON(w, http.StatusOK, prev)
		return
	}

	key := reactionKey{
		msgFedID:    msgFedID,
		senderFedID: req.SenderFederationID,
		emoji:       req.Emoji,
	}
	active := req.Action == adapterv1.ReactionActionAdd
	var mediaCopy *adapterv1.ReactionMedia
	if req.Media != nil {
		cp := *req.Media
		mediaCopy = &cp
	}
	if active {
		rs.reactions[key] = true
		if mediaCopy != nil {
			rs.reactionMedia[key] = mediaCopy
		}
	} else {
		delete(rs.reactions, key)
		delete(rs.reactionMedia, key)
	}
	rec := adapterv1.ReactionRecord{
		MessageFederationID: msgFedID,
		SenderFederationID:  req.SenderFederationID,
		Emoji:               req.Emoji,
		Active:              active,
		Media:               mediaCopy,
	}
	rs.reactionEvents[req.EventFederationID] = rec
	writeJSON(w, http.StatusOK, rec)
}

func (s *Site) handleApplyMemberChange(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	targetID := r.PathValue("federation_user_id")
	var req adapterv1.MemberChangeRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.EventFederationID) == "" || !validateFedID(req.ActorFederationID) || req.Seq < 1 {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid member change request", false)
		return
	}
	if errMsg := validateMemberChangeRequest(req); errMsg != "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, errMsg, false)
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

	localUserID, isShadow, isBot, fedID, found := s.resolveMemberTargetLocked(targetID)
	if !found {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "target user not found", false)
		return
	}

	member, exists := rs.members[localUserID]
	if !exists {
		member = &adapterv1.RoomMember{
			LocalUserID:  localUserID,
			FederationID: fedID,
			IsShadow:     isShadow,
			IsBot:        isBot || req.IsBot,
			Role:         adapterv1.MemberRoleMember,
			Active:       true,
		}
		rs.members[localUserID] = member
	} else if req.IsBot {
		member.IsBot = true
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
			member.Role = req.Role
		}
		rs.memberEvents[req.EventFederationID] = true
	}

	writeJSON(w, http.StatusOK, *member)
}

func validateMemberChangeRequest(req adapterv1.MemberChangeRequest) string {
	switch req.Action {
	case adapterv1.MemberActionJoin,
		adapterv1.MemberActionLeave,
		adapterv1.MemberActionKick,
		adapterv1.MemberActionMute,
		adapterv1.MemberActionUnmute:
		return ""
	case adapterv1.MemberActionRole:
		if req.Role != adapterv1.MemberRoleOwner && req.Role != adapterv1.MemberRoleAdmin && req.Role != adapterv1.MemberRoleMember {
			return "valid role is required for role action"
		}
		return ""
	default:
		return "unsupported member action"
	}
}

// resolveMemberTargetLocked 优先按影子用户联邦 ID 解析，其次支持匹配本地用户（便于持有方对镜像站本地用户下发禁言/踢人）。
func (s *Site) resolveMemberTargetLocked(target string) (localUserID string, isShadow, isBot bool, fedID string, ok bool) {
	if id, mapped := s.shadowByFedID[target]; mapped {
		return id, true, s.users[id].user.IsBot, target, true
	}
	if st, exists := s.users[target]; exists {
		return st.user.LocalUserID, st.user.IsShadow, st.user.IsBot, st.user.FederationID, true
	}
	// 允许用 <local_user_id>@<domain> 形式的联邦地址命中本站普通本地用户。
	if name, _, hasAt := strings.Cut(target, "@"); hasAt {
		if st, exists := s.users[name]; exists && !st.user.IsShadow {
			return st.user.LocalUserID, false, st.user.IsBot, target, true
		}
	}
	return "", false, false, "", false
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
	if (req.Kind != adapterv1.EphemeralKindTyping && req.Kind != adapterv1.EphemeralKindPresence && req.Kind != adapterv1.EphemeralKindDraft) || !validateFedID(req.SenderFederationID) {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid ephemeral event", false)
		return
	}
	if req.Kind == adapterv1.EphemeralKindDraft && (strings.TrimSpace(req.TxnID) == "" || req.Rev < 1) {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "draft ephemeral requires txn_id and rev >= 1", false)
		return
	}

	now := time.Now().UTC()
	s.mu.Lock()
	rs, ok := s.rooms[roomID]
	if ok {
		rs.ephemerals = append(rs.ephemerals, RecordedEphemeral{
			LocalRoomID: roomID,
			Event:       req,
			ReceivedAt:  now,
		})
		if req.Kind == adapterv1.EphemeralKindDraft {
			key := draftKey{senderFedID: req.SenderFederationID, txnID: req.TxnID}
			prev, exists := rs.drafts[key]
			if req.Cancelled {
				if !exists || req.Rev >= prev.Rev {
					delete(rs.drafts, key)
				}
			} else if !exists || req.Rev > prev.Rev {
				var exp time.Time
				if req.TTLMS > 0 {
					exp = now.Add(time.Duration(req.TTLMS) * time.Millisecond)
				}
				rs.drafts[key] = ActiveDraft{
					SenderFederationID: req.SenderFederationID,
					TxnID:              req.TxnID,
					Rev:                req.Rev,
					Body:               req.Body,
					ExpiresAt:          exp,
				}
			}
		}
	}
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func cloneResolvedMentions(in adapterv1.ResolvedMentions) adapterv1.ResolvedMentions {
	out := adapterv1.ResolvedMentions{
		Room:      in.Room,
		AddedRoom: in.AddedRoom,
	}
	if len(in.Users) > 0 {
		out.Users = append([]adapterv1.ResolvedMentionUser(nil), in.Users...)
	}
	if len(in.AddedUsers) > 0 {
		out.AddedUsers = append([]adapterv1.ResolvedMentionUser(nil), in.AddedUsers...)
	}
	return out
}
