package federation

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// peerRequestRetention 是无人处理的待审对接申请的保留时长，避免陈旧条目长期占用名额。
const peerRequestRetention = 30 * 24 * time.Hour

// PeerRequestInfo 是运维视角的一份对接申请。
type PeerRequestInfo struct {
	// Domain 是已验证所有权的申请方联邦域名。
	Domain string `json:"domain"`
	// Endpoint 是申请方边车的 origin，取自其 well-known。
	Endpoint string `json:"endpoint"`
	// Message 是申请方留言，内容未经核实。
	Message string `json:"message,omitempty"`
	// Status 是 pending 或 rejected。
	Status string `json:"status"`
	// CreatedAt 是首次申请时间。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 是最近一次申请或处理时间。
	UpdatedAt time.Time `json:"updated_at"`
}

// PeeringResult 是本站向对端提交对接申请的结果。
type PeeringResult struct {
	// Domain 是申请对接的对端域名。
	Domain string `json:"domain"`
	// Status 是 pending（等待对方审批）或 accepted（对方已允许本站）。
	Status string `json:"status"`
}

// PeeringCapacity 在触发任何对外抓取之前检查待审列表是否已满。
func (e *Engine) PeeringCapacity(ctx context.Context) *protocol.Error {
	if err := e.store.View(ctx, func(tx store.Tx) error { return e.checkPeeringCapacity(ctx, tx) }); err != nil {
		return e.protocolError(err, "peering capacity")
	}
	return nil
}

func (e *Engine) checkPeeringCapacity(ctx context.Context, tx store.Tx) error {
	n, err := tx.CountPeerRequests(ctx, store.PeerRequestPending)
	if err != nil {
		return err
	}
	if n >= e.maxPeerRequests {
		return protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "too many pending peering requests")
	}
	return nil
}

// PeeringRequest 记录一份已验证域名所有权的对接申请（ADR-0014）。
func (e *Engine) PeeringRequest(ctx context.Context, domain, endpoint, message string) (protocol.PeeringResponse, *protocol.Error) {
	if domain == e.domain || e.isBlocked(ctx, store.BlockKindServer, domain) {
		return protocol.PeeringResponse{}, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %s cannot peer with this server", domain)
	}
	if e.isPeerAllowed(domain) {
		return protocol.PeeringResponse{Status: protocol.PeeringAccepted}, nil
	}
	now := e.now()
	err := e.store.Update(ctx, func(tx store.Tx) error {
		req, err := tx.GetPeerRequest(ctx, domain)
		switch {
		case errors.Is(err, store.ErrNotFound):
			if err := e.checkPeeringCapacity(ctx, tx); err != nil {
				return err
			}
			req = store.PeerRequest{Domain: domain, Status: store.PeerRequestPending, CreatedAt: now}
		case err != nil:
			return err
		case req.Status == store.PeerRequestRejected:
			return protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "peering request of %s was rejected", domain)
		}
		req.Endpoint, req.Message, req.UpdatedAt = endpoint, message, now
		return tx.UpsertPeerRequest(ctx, req)
	})
	if err != nil {
		return protocol.PeeringResponse{}, e.protocolError(err, "peering request")
	}
	e.log.Info("peering request awaits approval", "peer", domain, "endpoint", endpoint)
	return protocol.PeeringResponse{Status: protocol.PeeringPending}, nil
}

// ListPeerRequests 返回全部待审与已拒绝的对接申请。
func (e *Engine) ListPeerRequests(ctx context.Context) ([]PeerRequestInfo, error) {
	out := []PeerRequestInfo{}
	err := e.store.View(ctx, func(tx store.Tx) error {
		list, err := tx.ListPeerRequests(ctx)
		for _, r := range list {
			out = append(out, PeerRequestInfo{Domain: r.Domain, Endpoint: r.Endpoint, Message: r.Message, Status: string(r.Status), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt})
		}
		return err
	})
	return out, err
}

// ApprovePeerRequest 批准对接申请：写入动态白名单并立即生效。
func (e *Engine) ApprovePeerRequest(ctx context.Context, domain string) error {
	var req store.PeerRequest
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		req, err = tx.GetPeerRequest(ctx, domain)
		return err
	}); err != nil {
		return err
	}
	// 只有联调放行的域名才可能登记明文端点，见 s2s.Discovery。
	if err := e.AddPeer(ctx, config.Peer{Domain: domain, Endpoint: req.Endpoint, AllowInsecureHTTP: strings.HasPrefix(req.Endpoint, "http://")}); err != nil {
		return err
	}
	return e.store.Update(ctx, func(tx store.Tx) error { return tx.DeletePeerRequest(ctx, domain) })
}

// RejectPeerRequest 拒绝对接申请；同一域名之后的申请直接返回 403，直到运维批准。
func (e *Engine) RejectPeerRequest(ctx context.Context, domain string) error {
	return e.store.Update(ctx, func(tx store.Tx) error {
		req, err := tx.GetPeerRequest(ctx, domain)
		if err != nil {
			return err
		}
		req.Status, req.UpdatedAt = store.PeerRequestRejected, e.now()
		return tx.UpsertPeerRequest(ctx, req)
	})
}

// RequestPeering 代本站向对端提交对接申请。申请即表示本站愿意对接，因此先把对端加入白名单；
// 申请失败时撤销这次新增，已有的白名单条目保持不变。
func (e *Engine) RequestPeering(ctx context.Context, peer config.Peer, message string) (PeeringResult, *protocol.Error) {
	if !fedid.ValidDomain(peer.Domain) || peer.Domain == e.domain || len(message) > protocol.MaxPeeringMessageBytes {
		return PeeringResult{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid peer domain or message")
	}
	if peer.Endpoint == "" {
		peer.Endpoint = "https://" + peer.Domain
	}
	added := !e.isPeerAllowed(peer.Domain)
	if added {
		if err := e.AddPeer(ctx, peer); err != nil {
			return PeeringResult{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%v", err)
		}
	}
	resp, err := e.remote.PeeringRequest(ctx, peer.Domain, protocol.PeeringRequest{Server: e.domain, Message: message})
	if err == nil && resp.Status != protocol.PeeringPending && resp.Status != protocol.PeeringAccepted {
		err = protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "server %s returned an unknown peering status", peer.Domain)
	}
	if err != nil {
		if added {
			if rerr := e.RemovePeer(context.WithoutCancel(ctx), peer.Domain); rerr != nil {
				e.log.Error("undo peer added for a failed peering request", "peer", peer.Domain, "error", rerr)
			}
		}
		return PeeringResult{}, s2s.AsError(err)
	}
	return PeeringResult{Domain: peer.Domain, Status: resp.Status}, nil
}

func (e *Engine) purgePeerRequests(ctx context.Context) {
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		return tx.DeleteStalePeerRequests(ctx, e.now().Add(-peerRequestRetention))
	}); err != nil {
		e.log.Error("purge stale peering requests", "error", err)
	}
}
