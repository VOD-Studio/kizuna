package refsite

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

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

	if st, code, msg := s.requireLocalActorLocked(req.ActorLocalUserID, "enable room federation"); st != 0 {
		writeError(w, st, code, msg, false)
		return
	}

	rs, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}

	changed := !rs.room.Federated || rs.room.FederationRoomID != req.FederationRoomID || rs.room.Role != req.Role || rs.room.OwnerDomain != req.OwnerDomain
	rs.room.Federated = true
	rs.room.FederationRoomID = req.FederationRoomID
	rs.room.Role = req.Role
	rs.room.OwnerDomain = req.OwnerDomain
	rs.room.ReadOnly = false
	rs.updatedAt = time.Now().UTC()

	if req.Role == adapterv1.FederationRoleMirror {
		s.registerMirrorIndexLocked(req.FederationRoomID, roomID)
	} else {
		s.unregisterMirrorIndexLocked(req.FederationRoomID)
	}

	if changed {
		payload, _ := json.Marshal(adapterv1.RoomFederatedPayload{
			FederationRoomID: req.FederationRoomID,
			Role:             req.Role,
			OwnerDomain:      req.OwnerDomain,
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
		if st, code, msg := s.requireLocalActorLocked(actorID, "disable room federation"); st != 0 {
			writeError(w, st, code, msg, false)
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
		payload, _ := json.Marshal(adapterv1.RoomUnfederatedPayload{FederationRoomID: rs.room.FederationRoomID})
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

	if st, code, msg := s.requireLocalActorLocked(req.ActorLocalUserID, "invite remote users"); st != 0 {
		writeError(w, st, code, msg, false)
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

	key := inviteKey{roomID: roomID, txnID: req.TxnID}
	if existing, dup := s.invitationsByTxn[key]; dup {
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
	s.invitationsByTxn[key] = inv

	payload, _ := json.Marshal(adapterv1.RoomInvitePayload{
		InvitationID:       inv.InvitationID,
		TargetFederationID: req.TargetFederationID,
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

	if st, code, msg := s.requireLocalActorLocked(req.InitiatorLocalUserID, "initiate direct messages"); st != 0 {
		writeError(w, st, code, msg, false)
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
	s.roomOrder = append(s.roomOrder, localRoomID)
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
