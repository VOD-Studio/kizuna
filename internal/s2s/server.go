package s2s

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// 请求体上限：批量提交与投递批次可能携带邀请事件的成员快照，单独放宽。
const (
	maxSubmitBody  = 1 << 20
	maxDeliverBody = 8 << 20
)

// Handler 是服务器间协议的业务处理接口，由联邦引擎实现。origin 是已通过验签的来源服务器域名。
type Handler interface {
	Submit(ctx context.Context, origin, room string, ev protocol.Event) (protocol.Event, *protocol.Error)
	SubmitBatch(ctx context.Context, origin string, events []protocol.Event) protocol.SubmitBatchResponse
	Deliver(ctx context.Context, origin string, events []protocol.Event) protocol.DeliverResponse
	Backfill(ctx context.Context, origin, room string, after int64, limit int) (protocol.BackfillResponse, *protocol.Error)
	Profile(ctx context.Context, origin, user string) (protocol.Profile, *protocol.Error)
	ServeMedia(w http.ResponseWriter, r *http.Request, origin, mediaID string)
	Ephemeral(ctx context.Context, origin string, ev protocol.EphemeralEvent) *protocol.Error
	DMOpen(ctx context.Context, origin string, req protocol.DMOpenRequest) (protocol.DMOpenResponse, *protocol.Error)
	Knock(ctx context.Context, origin, room string, req protocol.KnockRequest) (protocol.KnockResponse, *protocol.Error)
	KnockResult(ctx context.Context, origin string, req protocol.KnockResult) *protocol.Error
	Transfer(ctx context.Context, origin, room string, req protocol.TransferRequest) (protocol.TransferResponse, *protocol.Error)
	Directory(ctx context.Context, after string, limit int) (protocol.DirectoryResponse, *protocol.Error)
	BotCommands(ctx context.Context, origin, room, user string) (protocol.BotCommandsResponse, *protocol.Error)
	BotGrants(ctx context.Context, origin, bot, room string) (protocol.GrantState, *protocol.Error)
	RequestBotGrants(ctx context.Context, origin, bot string, req protocol.GrantRequest) (protocol.GrantState, *protocol.Error)
	WithdrawBotGrants(ctx context.Context, origin, bot, room, by string) (protocol.GrantState, *protocol.Error)
	ReleaseBotGrants(ctx context.Context, origin, bot string, req protocol.GrantReleaseRequest) (protocol.GrantState, *protocol.Error)
	CallBotFunction(ctx context.Context, origin, bot string, req protocol.CallRequest) (protocol.CallState, *protocol.Error)
	// PeeringCapacity 在抓取申请方公钥之前检查是否还能受理对接申请。
	PeeringCapacity(ctx context.Context) *protocol.Error
	// PeeringRequest 受理已验证域名所有权的对接申请；domain 尚不在白名单内。
	PeeringRequest(ctx context.Context, domain, endpoint, message string) (protocol.PeeringResponse, *protocol.Error)
}

// Server 挂载服务器间协议的全部端点。
type Server struct {
	verifier  *Verifier
	handler   Handler
	wellKnown func() protocol.WellKnown
	limiter   *GroupLimiter
	peering   *PeeringGate
	log       *slog.Logger
}

// NewServer 创建服务端。
func NewServer(v *Verifier, h Handler, wellKnown func() protocol.WellKnown, log *slog.Logger) *Server {
	return &Server{verifier: v, handler: h, wellKnown: wellKnown, log: log}
}

// SetRateLimiter 挂载按对端 × 端点分组的入站令牌桶限流器（ADR-0011）。
func (s *Server) SetRateLimiter(limiter *GroupLimiter) {
	s.limiter = limiter
}

// Routes 返回挂载全部端点的 http.Handler。
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+protocol.WellKnownPath, s.handleWellKnown)
	mux.HandleFunc("POST "+protocol.PathPrefix+"/rooms/{room}/submit", s.signed(GroupSubmit, maxSubmitBody, s.handleSubmit))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/submit/batch", s.signed(GroupSubmit, maxDeliverBody, s.handleSubmitBatch))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/events/deliver", s.signed(GroupDeliver, maxDeliverBody, s.handleDeliver))
	mux.HandleFunc("GET "+protocol.PathPrefix+"/rooms/{room}/backfill", s.signed(GroupBackfill, 0, s.handleBackfill))
	mux.HandleFunc("GET "+protocol.PathPrefix+"/users/{user}/profile", s.signed(GroupProfile, 0, s.handleProfile))
	mux.HandleFunc("GET "+protocol.PathPrefix+"/media/{media_id}", s.signed(GroupMedia, 0, s.handleMedia))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/ephemeral", s.signed(GroupEphemeral, 64<<10, s.handleEphemeral))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/dm/open", s.signed(GroupSubmit, 64<<10, s.handleDMOpen))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/rooms/{room}/knock", s.signed(GroupSubmit, 64<<10, s.handleKnock))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/rooms/{room}/transfer", s.signed(GroupSubmit, 256<<10, s.handleTransfer))
	mux.HandleFunc("GET "+protocol.PathPrefix+"/directory", s.signed(GroupProfile, 0, s.handleDirectory))
	mux.HandleFunc("GET "+protocol.PathPrefix+"/rooms/{room}/members/{user}/commands", s.signed(GroupProfile, 0, s.handleBotCommands))
	mux.HandleFunc("GET "+protocol.PathPrefix+"/bots/{user}/grants", s.signed(GroupProfile, 0, s.handleBotGrants))
	mux.HandleFunc("PUT "+protocol.PathPrefix+"/bots/{user}/grants", s.signed(GroupSubmit, 64<<10, s.handleRequestBotGrants))
	mux.HandleFunc("DELETE "+protocol.PathPrefix+"/bots/{user}/grants", s.signed(GroupSubmit, 0, s.handleWithdrawBotGrants))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/bots/{user}/grants/release", s.signed(GroupSubmit, 64<<10, s.handleReleaseBotGrants))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/bots/{user}/calls", s.signed(GroupSubmit, 64<<10, s.handleBotCall))
	mux.HandleFunc("POST "+protocol.PathPrefix+"/peering/request", s.handlePeeringRequest)
	mux.HandleFunc("POST "+protocol.PathPrefix+"/knocks/result", s.signed(GroupSubmit, 64<<10, s.handleKnockResult))
	mux.HandleFunc(protocol.PathPrefix+"/", func(w http.ResponseWriter, _ *http.Request) {
		protocol.WriteError(w, protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "endpoint not supported by this server version"))
	})
	return mux
}

func (s *Server) handleWellKnown(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=3600")
	protocol.WriteJSON(w, http.StatusOK, s.wellKnown())
}

type signedHandler func(w http.ResponseWriter, r *http.Request, origin string, body []byte)

func (s *Server) signed(group string, maxBody int64, next signedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit := maxBody
		if limit == 0 {
			limit = 64 << 10
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				protocol.WriteError(w, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "request body exceeds %d bytes", limit))
				return
			}
			protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "read body: %v", err))
			return
		}
		origin, perr := s.verifier.Verify(r, body)
		if perr != nil {
			s.log.Warn("rejected server-to-server request", "path", r.URL.Path, "code", perr.Code, "reason", perr.Message)
			protocol.WriteError(w, perr)
			return
		}
		if s.limiter != nil {
			if ok, wait := s.limiter.Allow(origin, group); !ok {
				if group == GroupEphemeral {
					// 瞬态通道超限直接静默丢弃并返回 204（ADR-0011）。
					w.WriteHeader(http.StatusNoContent)
					return
				}
				pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, true, "rate limit exceeded for group %s", group)
				pe.RetryAfter = wait
				s.log.Warn("rate limited server-to-server request", "peer", origin, "group", group, "retry_after", wait)
				protocol.WriteError(w, pe)
				return
			}
		}
		next(w, r, origin, body)
	}
}

func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var ev protocol.Event
	if err := json.Unmarshal(body, &ev); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid event: %v", err))
		return
	}
	out, perr := s.handler.Submit(r.Context(), origin, r.PathValue("room"), ev)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, protocol.SubmitResponse{Event: out})
}

func (s *Server) handleSubmitBatch(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.SubmitBatchRequest
	if err := json.Unmarshal(body, &req); err != nil || len(req.Events) == 0 || len(req.Events) > protocol.MaxSubmitBatch {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "events must contain 1-%d items", protocol.MaxSubmitBatch))
		return
	}
	protocol.WriteJSON(w, http.StatusOK, s.handler.SubmitBatch(r.Context(), origin, req.Events))
}

func (s *Server) handleDeliver(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.DeliverRequest
	if err := json.Unmarshal(body, &req); err != nil || len(req.Events) == 0 || len(req.Events) > protocol.MaxDeliverBatch {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "events must contain 1-%d items", protocol.MaxDeliverBatch))
		return
	}
	resp := s.handler.Deliver(r.Context(), origin, req.Events)
	if resp.Accepted == nil {
		resp.Accepted = []string{}
	}
	if resp.Rejected == nil {
		resp.Rejected = []protocol.Rejection{}
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBackfill(w http.ResponseWriter, r *http.Request, origin string, _ []byte) {
	q := r.URL.Query()
	after, err := strconv.ParseInt(q.Get("after"), 10, 64)
	if err != nil || after < 0 {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "after must be a non-negative integer"))
		return
	}
	limit := protocol.DefaultBackfillLimit
	if raw := q.Get("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit < 1 || limit > protocol.MaxBackfillLimit {
			protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "limit must be 1-%d", protocol.MaxBackfillLimit))
			return
		}
	}
	resp, perr := s.handler.Backfill(r.Context(), origin, r.PathValue("room"), after, limit)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	if resp.Events == nil {
		resp.Events = []protocol.Event{}
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request, origin string, _ []byte) {
	resp, perr := s.handler.Profile(r.Context(), origin, r.PathValue("user"))
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request, origin string, _ []byte) {
	s.handler.ServeMedia(w, r, origin, r.PathValue("media_id"))
}

func (s *Server) handleEphemeral(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var ev protocol.EphemeralEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid ephemeral event: %v", err))
		return
	}
	if perr := s.handler.Ephemeral(r.Context(), origin, ev); perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDMOpen(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.DMOpenRequest
	if err := json.Unmarshal(body, &req); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid dm open request: %v", err))
		return
	}
	resp, perr := s.handler.DMOpen(r.Context(), origin, req)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleKnock(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.KnockRequest
	if err := json.Unmarshal(body, &req); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid knock request: %v", err))
		return
	}
	resp, perr := s.handler.Knock(r.Context(), origin, r.PathValue("room"), req)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.TransferRequest
	if err := json.Unmarshal(body, &req); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid transfer request: %v", err))
		return
	}
	resp, perr := s.handler.Transfer(r.Context(), origin, r.PathValue("room"), req)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleKnockResult(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.KnockResult
	if err := json.Unmarshal(body, &req); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid knock result: %v", err))
		return
	}
	if perr := s.handler.KnockResult(r.Context(), origin, req); perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDirectory(w http.ResponseWriter, r *http.Request, _ string, _ []byte) {
	q := r.URL.Query()
	limit := protocol.DefaultDirectoryLimit
	if raw := q.Get("limit"); raw != "" {
		var err error
		if limit, err = strconv.Atoi(raw); err != nil || limit < 1 || limit > protocol.MaxDirectoryLimit {
			protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "limit must be 1-%d", protocol.MaxDirectoryLimit))
			return
		}
	}
	resp, perr := s.handler.Directory(r.Context(), q.Get("after"), limit)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBotCommands(w http.ResponseWriter, r *http.Request, origin string, _ []byte) {
	resp, perr := s.handler.BotCommands(r.Context(), origin, r.PathValue("room"), r.PathValue("user"))
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleBotGrants(w http.ResponseWriter, r *http.Request, origin string, _ []byte) {
	writeGrantState(w)(s.handler.BotGrants(r.Context(), origin, r.PathValue("user"), r.URL.Query().Get("room")))
}

func (s *Server) handleRequestBotGrants(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.GrantRequest
	if err := json.Unmarshal(body, &req); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid grant request: %v", err))
		return
	}
	writeGrantState(w)(s.handler.RequestBotGrants(r.Context(), origin, r.PathValue("user"), req))
}

func (s *Server) handleWithdrawBotGrants(w http.ResponseWriter, r *http.Request, origin string, _ []byte) {
	writeGrantState(w)(s.handler.WithdrawBotGrants(r.Context(), origin, r.PathValue("user"), r.URL.Query().Get("room"), r.URL.Query().Get("by")))
}

func (s *Server) handleReleaseBotGrants(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.GrantReleaseRequest
	if err := json.Unmarshal(body, &req); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid grant release: %v", err))
		return
	}
	writeGrantState(w)(s.handler.ReleaseBotGrants(r.Context(), origin, r.PathValue("user"), req))
}

func (s *Server) handleBotCall(w http.ResponseWriter, r *http.Request, origin string, body []byte) {
	var req protocol.CallRequest
	if err := json.Unmarshal(body, &req); err != nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid call: %v", err))
		return
	}
	state, perr := s.handler.CallBotFunction(r.Context(), origin, r.PathValue("user"), req)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	protocol.WriteJSON(w, http.StatusOK, state)
}

func writeGrantState(w http.ResponseWriter) func(protocol.GrantState, *protocol.Error) {
	return func(state protocol.GrantState, perr *protocol.Error) {
		if perr != nil {
			protocol.WriteError(w, perr)
			return
		}
		protocol.WriteJSON(w, http.StatusOK, state)
	}
}
