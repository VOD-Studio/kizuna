package s2s

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/VOD-Studio/kizuna/internal/protocol"
)

const (
	maxPeeringBody = 8 << 10
	// GroupPeering 是对接申请端点的限流指标分组；它按全局而非按对端计数。
	GroupPeering = "peering"
)

// PeeringGate 描述接受对接申请所需的抓取器与全局限流器（ADR-0014）。
type PeeringGate struct {
	Discovery *Discovery
	Limiter   *TokenBucketLimiter
	// OnLimited 在申请被限流时回调，用于指标。
	OnLimited func(group string)
}

// SetPeeringGate 开启对接申请端点；未调用时端点一律拒绝。
func (s *Server) SetPeeringGate(g *PeeringGate) {
	s.peering = g
}

// handlePeeringRequest 的检查顺序见 ADR-0014：限流与容量都先于任何对外请求。
func (s *Server) handlePeeringRequest(w http.ResponseWriter, r *http.Request) {
	resp, perr := s.peeringRequest(w, r)
	if perr != nil {
		s.log.Warn("rejected peering request", "code", perr.Code, "reason", perr.Message)
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) peeringRequest(w http.ResponseWriter, r *http.Request) (protocol.PeeringResponse, *protocol.Error) {
	var none protocol.PeeringResponse
	if s.peering == nil {
		return none, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "this server does not accept peering requests")
	}
	if ok, wait := s.peering.Limiter.Allow(GroupPeering); !ok {
		if s.peering.OnLimited != nil {
			s.peering.OnLimited(GroupPeering)
		}
		pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, true, "too many peering requests")
		pe.RetryAfter = wait
		return none, pe
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPeeringBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return none, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "request body exceeds %d bytes", maxPeeringBody)
		}
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "read body: %v", err)
	}
	var req protocol.PeeringRequest
	if err := json.Unmarshal(body, &req); err != nil || len(req.Message) > protocol.MaxPeeringMessageBytes {
		return none, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid peering request")
	}
	if perr := s.handler.PeeringCapacity(r.Context()); perr != nil {
		return none, perr
	}
	domain, endpoint, perr := s.verifier.VerifyApplicant(r, body, req.Server, s.peering.Discovery)
	if perr != nil {
		return none, perr
	}
	return s.handler.PeeringRequest(r.Context(), domain, endpoint, req.Message)
}
