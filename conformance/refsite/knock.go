package refsite

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

var errKnockNotFound = errors.New("knock not found or already decided")

// Knock 是参考站点待审列表中的一份入群申请。
type Knock struct {
	LocalRoomID string
	Request     adapterv1.KnockRequest
}

func (s *Site) handlePushKnock(w http.ResponseWriter, r *http.Request) {
	roomID := r.PathValue("room_id")
	var req adapterv1.KnockRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if !validateFedID(req.KnockID) || !validateFedID(req.ApplicantFederationID) || req.CreatedAt.IsZero() || req.ExpiresAt.IsZero() {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "knock_id, applicant_federation_id, created_at and expires_at are required", false)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rooms[roomID]; !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	if _, dup := s.knocks[req.KnockID]; !dup {
		s.knocks[req.KnockID] = Knock{LocalRoomID: roomID, Request: req}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Site) handlePushKnockResult(w http.ResponseWriter, r *http.Request) {
	var req adapterv1.KnockResultRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return
	}
	if !validateFedID(req.KnockID) || !validateFedID(req.FederationRoomID) || strings.TrimSpace(req.ApplicantLocalUserID) == "" ||
		(req.Status != adapterv1.KnockResultRejected && req.Status != adapterv1.KnockResultExpired) {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "knock_id, federation_room_id, applicant_local_user_id and a valid status are required", false)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.users[req.ApplicantLocalUserID]; !ok || u.user.IsShadow {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "applicant not found", false)
		return
	}
	if _, dup := s.knockResults[req.KnockID]; !dup {
		s.knockResults[req.KnockID] = req
	}
	w.WriteHeader(http.StatusNoContent)
}

// PendingKnocks 返回某房间尚未审批也未过期的入群申请，按提交时间升序。
func (s *Site) PendingKnocks(localRoomID string) []adapterv1.KnockRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	var out []adapterv1.KnockRequest
	for _, k := range s.knocks {
		if k.LocalRoomID == localRoomID && now.Before(k.Request.ExpiresAt) {
			out = append(out, k.Request)
		}
	}
	slices.SortFunc(out, func(a, b adapterv1.KnockRequest) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// KnockResult 返回申请方站点收到的申请结果通知。
func (s *Site) KnockResult(knockID string) (adapterv1.KnockResultRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.knockResults[knockID]
	return res, ok
}

// LocalDecideKnock 模拟群主或管理员审批入群申请：移出待审列表并在同一临界区写入发件箱。
func (s *Site) LocalDecideKnock(knockID, actorLocalUserID string, decision adapterv1.KnockDecision, reason string) error {
	s.mu.Lock()
	k, ok := s.knocks[knockID]
	delete(s.knocks, knockID)
	s.mu.Unlock()
	if !ok {
		return errKnockNotFound
	}
	return s.LocalGovernanceAction(k.LocalRoomID, actorLocalUserID, adapterv1.EventRoomKnockDecision,
		adapterv1.RoomKnockDecisionPayload{KnockID: knockID, Decision: decision, Reason: reason}, "入群申请已处理")
}
