package refsite

import (
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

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
			st.user.AvatarMediaID = req.AvatarMediaID
			st.user.Bio = req.Bio
			st.user.IsBot = req.IsBot
			st.user.Badges = slices.Clone(req.Badges)
		}
		st.updatedAt = now
		writeJSON(w, http.StatusOK, s.shadowUserViewLocked(st))
		return
	}

	localID := s.allocID("shadow-user")
	st := &localUserState{
		user: adapterv1.LocalUser{
			LocalUserID:   localID,
			DisplayName:   req.DisplayName,
			AvatarURL:     req.AvatarURL,
			AvatarMediaID: req.AvatarMediaID,
			Bio:           req.Bio,
			IsShadow:      true,
			IsBot:         req.IsBot,
			Badges:        slices.Clone(req.Badges),
			CanLogin:      false,
			FederationID:  req.FederationID,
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

	all := make([]adapterv1.ShadowUser, 0, len(s.shadowOrder))
	for _, fedID := range s.shadowOrder {
		all = append(all, s.shadowUserViewLocked(s.users[s.shadowByFedID[fedID]]))
	}
	items, nextCursor, hasMore := paginateSlice(all, after, limit)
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
		st.user.AvatarMediaID = ""
		st.user.Bio = ""
		st.user.Badges = nil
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
		rs.room.Topic = req.Topic
		rs.room.AvatarURL = req.AvatarURL
		rs.room.AvatarMediaID = req.AvatarMediaID
		if req.Access != nil {
			rs.room.Access = cloneAccessPolicy(req.Access)
		}
		rs.room.PredecessorFederationRoomID = req.PredecessorFederationRoomID
		rs.updatedAt = now
		writeJSON(w, http.StatusOK, s.mirrorRoomViewLocked(rs))
		return
	}

	localID := s.allocID("mirror-room")
	rs := newRoomState(adapterv1.Room{
		LocalRoomID:      localID,
		Name:             req.Name,
		Kind:             req.Kind,
		Topic:            req.Topic,
		AvatarURL:        req.AvatarURL,
		AvatarMediaID:    req.AvatarMediaID,
		Access:           cloneAccessPolicy(req.Access),
		Federated:        true,
		FederationRoomID: req.FederationRoomID,
		Role:             adapterv1.FederationRoleMirror,
		OwnerDomain:      req.OwnerDomain,
		ReadOnly:         false,

		PredecessorFederationRoomID: req.PredecessorFederationRoomID,
	}, now)
	s.rooms[localID] = rs
	s.roomOrder = append(s.roomOrder, localID)
	s.registerMirrorIndexLocked(req.FederationRoomID, localID)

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

	all := make([]adapterv1.MirrorRoom, 0, len(s.mirrorOrder))
	for _, fedRoomID := range s.mirrorOrder {
		all = append(all, s.mirrorRoomViewLocked(s.rooms[s.mirrorByFedID[fedRoomID]]))
	}
	items, nextCursor, hasMore := paginateSlice(all, after, limit)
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

func (s *Site) handleListFederatedRooms(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	roleFilter := adapterv1.FederationRole(q.Get("role"))
	if roleFilter != "" && roleFilter != adapterv1.FederationRoleOwner && roleFilter != adapterv1.FederationRoleMirror && roleFilter != adapterv1.FederationRoleNone {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid role filter", false)
		return
	}
	after := q.Get("after")
	limit, err := parseIntRange(q.Get("limit"), 100, 1, 500)
	if err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	all := make([]adapterv1.Room, 0, len(s.roomOrder))
	for _, localID := range s.roomOrder {
		rm := s.rooms[localID].room
		if rm.FederationRoomID == "" {
			continue
		}
		if roleFilter != "" && rm.Role != roleFilter {
			continue
		}
		all = append(all, rm)
	}
	items, nextCursor, hasMore := paginateSlice(all, after, limit)
	writeJSON(w, http.StatusOK, adapterv1.RoomListResponse{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	})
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

func (s *Site) handleUpdateRoomState(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.UpdateRoomStateRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if strings.TrimSpace(req.EventFederationID) == "" || req.Seq < 1 || !validateFedID(req.ActorFederationID) {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "event_federation_id, seq>=1 and actor_federation_id are required", false)
		return
	}
	if req.Profile != nil && strings.TrimSpace(req.Profile.Name) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "profile.name is required", false)
		return
	}
	if req.Access != nil && req.Access.JoinRule != adapterv1.JoinRuleInvite && req.Access.JoinRule != adapterv1.JoinRuleKnock && req.Access.JoinRule != adapterv1.JoinRulePublic {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "invalid access.join_rule", false)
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

	if !rs.stateEvents[req.EventFederationID] {
		now := time.Now().UTC()
		if req.Profile != nil && req.Seq >= rs.profileSeq {
			rs.room.Name = req.Profile.Name
			rs.room.Topic = req.Profile.Topic
			rs.room.AvatarURL = req.Profile.AvatarURL
			rs.room.AvatarMediaID = req.Profile.AvatarMediaID
			rs.profileSeq = req.Seq
			rs.updatedAt = now
		}
		if req.Access != nil && req.Seq >= rs.accessSeq {
			rs.room.Access = cloneAccessPolicy(req.Access)
			rs.accessSeq = req.Seq
			rs.updatedAt = now
		}
		if req.Pins != nil && req.Seq >= rs.pinsSeq {
			rs.room.Pins = clonePins(req.Pins)
			rs.pinsSeq = req.Seq
			rs.updatedAt = now
		}
		rs.stateEvents[req.EventFederationID] = true
	}

	writeJSON(w, http.StatusOK, cloneRoom(rs.room))
}
