package refsite

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

func (s *Site) handleContinueRoom(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.ContinueRoomRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.ActorLocalUserID) == "" || !validateFedID(req.FederationRoomID) || strings.TrimSpace(req.OwnerDomain) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "actor_local_user_id, federation_room_id and owner_domain are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if st, code, msg := s.requireLocalActorLocked(req.ActorLocalUserID, "continue a room"); st != 0 {
		writeError(w, st, code, msg, false)
		return
	}
	origin, ok := s.rooms[roomID]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	for _, id := range s.roomOrder {
		if s.rooms[id].room.FederationRoomID == req.FederationRoomID {
			writeJSON(w, http.StatusOK, s.rooms[id].room)
			return
		}
	}
	if m := origin.members[req.ActorLocalUserID]; m == nil || !m.Active {
		writeError(w, http.StatusForbidden, adapterv1.ErrorCodeForbidden, "actor is not a member of the original room", false)
		return
	}

	now := time.Now().UTC()
	localID := s.allocID("room")
	rs := newRoomState(adapterv1.Room{
		LocalRoomID:                 localID,
		Name:                        origin.room.Name,
		Kind:                        adapterv1.RoomKindGroup,
		Topic:                       origin.room.Topic,
		AvatarURL:                   origin.room.AvatarURL,
		AvatarMediaID:               origin.room.AvatarMediaID,
		Access:                      cloneAccessPolicy(origin.room.Access),
		Federated:                   true,
		FederationRoomID:            req.FederationRoomID,
		Role:                        adapterv1.FederationRoleOwner,
		OwnerDomain:                 req.OwnerDomain,
		PredecessorFederationRoomID: origin.room.FederationRoomID,
	}, now)
	for id, m := range origin.members {
		if m.IsShadow || !m.Active {
			continue
		}
		role := adapterv1.MemberRoleMember
		if id == req.ActorLocalUserID {
			role = adapterv1.MemberRoleOwner
		}
		rs.members[id] = &adapterv1.RoomMember{LocalUserID: id, Role: role, IsBot: m.IsBot, Active: true}
	}
	s.rooms[localID] = rs
	s.roomOrder = append(s.roomOrder, localID)

	payload, _ := json.Marshal(adapterv1.RoomFederatedPayload{
		FederationRoomID: req.FederationRoomID,
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      req.OwnerDomain,
	})
	s.appendOutboxLocked(r.Context(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventRoomFederated,
		LocalRoomID:      localID,
		FederationRoomID: req.FederationRoomID,
		ActorLocalUserID: req.ActorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     "已续建房间",
	})
	writeJSON(w, http.StatusCreated, rs.room)
}

func (s *Site) handleSetRoomSuccessor(w http.ResponseWriter, r *http.Request) {
	var req adapterv1.SetRoomSuccessorRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if !validateFedID(req.SuccessorFederationRoomID) || strings.TrimSpace(req.SuccessorOwnerDomain) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "successor_federation_room_id and successor_owner_domain are required", false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[r.PathValue("room_id")]
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	rs.room.Federated = false
	rs.room.ReadOnly = true
	rs.room.SuccessorFederationRoomID = req.SuccessorFederationRoomID
	rs.updatedAt = time.Now().UTC()
	writeJSON(w, http.StatusOK, rs.room)
}

// LocalTransferRoom 模拟持有方管理员在站点界面把房间移交给远端用户所在的服务器。
func (s *Site) LocalTransferRoom(roomID, actorLocalUserID, targetFederationID string) error {
	return s.LocalGovernanceAction(roomID, actorLocalUserID, adapterv1.EventRoomTransfer,
		adapterv1.RoomTransferPayload{TargetFederationID: targetFederationID}, "发起归属移交")
}

// LocalContinueRoom 模拟参与站点的成员为失联持有方的房间发起续建。
func (s *Site) LocalContinueRoom(roomID, actorLocalUserID string) error {
	return s.LocalGovernanceAction(roomID, actorLocalUserID, adapterv1.EventRoomContinue, struct{}{}, "发起续建房间")
}

// LocalTombstoneRoom 模拟持有方管理员把房间归档并指向续建房间。
func (s *Site) LocalTombstoneRoom(roomID, actorLocalUserID, successorFederationRoomID, reason string) error {
	return s.LocalGovernanceAction(roomID, actorLocalUserID, adapterv1.EventRoomTombstone,
		adapterv1.RoomTombstonePayload{SuccessorFederationRoomID: successorFederationRoomID, Reason: reason}, "房间已归档")
}
