package s2s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// maxResponseBytes 限制读取对端 JSON 响应体的大小，防止恶意对端耗尽内存。
const maxResponseBytes = 16 << 20

// Client 发送签名的服务器间请求。返回的错误恒为 *protocol.Error。
type Client struct {
	peers     *Peers
	signer    *Signer
	http      *http.Client
	mediaHTTP *http.Client
}

// NewClient 创建服务器间客户端。
func NewClient(peers *Peers, signer *Signer, httpClient *http.Client) *Client {
	mediaHTTP := NewMediaHTTPClient(30 * time.Second)
	if httpClient != nil {
		mediaHTTP = &http.Client{
			Transport:     httpClient.Transport,
			CheckRedirect: httpClient.CheckRedirect,
		}
	}
	return &Client{peers: peers, signer: signer, http: httpClient, mediaHTTP: mediaHTTP}
}

// Submit 把镜像方事件提交给持有方定序，返回定序后的事件。
func (c *Client) Submit(ctx context.Context, owner, room string, ev protocol.Event) (protocol.Event, error) {
	var resp protocol.SubmitResponse
	err := c.do(ctx, owner, http.MethodPost, "/rooms/"+url.PathEscape(room)+"/submit", nil, ev, &resp)
	return resp.Event, err
}

// SubmitBatch 把多个待定序事件一次提交给持有方；对端须声明 core.batch_submit。
func (c *Client) SubmitBatch(ctx context.Context, owner string, events []protocol.Event) (protocol.SubmitBatchResponse, error) {
	var resp protocol.SubmitBatchResponse
	err := c.do(ctx, owner, http.MethodPost, "/submit/batch", nil, protocol.SubmitBatchRequest{Events: events}, &resp)
	return resp, err
}

// Deliver 向参与方批量投递事件。
func (c *Client) Deliver(ctx context.Context, peer string, events []protocol.Event) (protocol.DeliverResponse, error) {
	var resp protocol.DeliverResponse
	err := c.do(ctx, peer, http.MethodPost, "/events/deliver", nil, protocol.DeliverRequest{Events: events}, &resp)
	return resp, err
}

// Backfill 向持有方补发 after 之后的事件。
func (c *Client) Backfill(ctx context.Context, owner, room string, after int64, limit int) (protocol.BackfillResponse, error) {
	q := url.Values{}
	q.Set("after", strconv.FormatInt(after, 10))
	q.Set("limit", strconv.Itoa(limit))
	var resp protocol.BackfillResponse
	err := c.do(ctx, owner, http.MethodGet, "/rooms/"+url.PathEscape(room)+"/backfill", q, nil, &resp)
	return resp, err
}

// Profile 拉取远端用户的公开资料。
func (c *Client) Profile(ctx context.Context, user string) (protocol.Profile, error) {
	var resp protocol.Profile
	err := c.do(ctx, fedid.Domain(user), http.MethodGet, "/users/"+url.PathEscape(user)+"/profile", nil, nil, &resp)
	return resp, err
}

// OpenMedia 通过签名端点从白名单对端流式拉取原始媒体（支持 GET / HEAD 与可选 Range 请求头）。
// 响应体大小不再受 JSON 16 MiB 上限截断，改由调用方（媒体代理）严格按 media.max_file_bytes 限流。
// 状态码为 200、206 或 416 时 err 为 nil，调用方必须关闭返回的 body（非 nil 时）。
func (c *Client) OpenMedia(ctx context.Context, domain, mediaID, method, rangeHeader string) (int, http.Header, io.ReadCloser, error) {
	status, header, body, err := c.openMediaOnce(ctx, domain, mediaID, method, rangeHeader)
	if waitResign(ctx, err) {
		return c.openMediaOnce(ctx, domain, mediaID, method, rangeHeader)
	}
	return status, header, body, err
}

func (c *Client) openMediaOnce(ctx context.Context, domain, mediaID, method, rangeHeader string) (int, http.Header, io.ReadCloser, error) {
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return 0, nil, nil, protocol.Errorf(http.StatusMethodNotAllowed, protocol.CodeInvalidRequest, false, "unsupported media method %q", method)
	}
	peer, ok := c.peers.Get(domain)
	if !ok || c.peers.IsBlocked(domain) {
		return 0, nil, nil, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %q is not an allowed peer", domain)
	}
	target := peer.Endpoint.String() + protocol.PathPrefix + "/media/" + url.PathEscape(mediaID)
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return 0, nil, nil, protocol.Errorf(0, protocol.CodeInvalidRequest, false, "build media request: %v", err)
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	if err := c.signer.Sign(req, nil); err != nil {
		return 0, nil, nil, protocol.Errorf(0, protocol.CodeInternalError, true, "sign media request: %v", err)
	}
	resp, err := c.mediaHTTP.Do(req)
	if err != nil {
		if errors.Is(err, errRedirect) {
			return 0, nil, nil, protocol.Errorf(0, protocol.CodeNetwork, true, "%s %s media: peer answered with a redirect", method, domain)
		}
		return 0, nil, nil, protocol.Errorf(0, protocol.CodeNetwork, true, "%s %s media: %v", method, domain, err)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		return resp.StatusCode, resp.Header, resp.Body, nil
	default:
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return 0, nil, nil, protocol.Errorf(resp.StatusCode, protocol.CodeNetwork, true, "read media error response: %v", err)
		}
		pe := protocol.DecodeError(resp.StatusCode, raw)
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			pe.RetryAfter = protocol.ParseRetryAfter(ra, time.Now())
		}
		return 0, nil, nil, pe
	}
}

// SendEphemeral 向对端瞬态通道发送正在输入或在线状态事件（不重试、不补发）。
func (c *Client) SendEphemeral(ctx context.Context, peer string, ev protocol.EphemeralEvent) error {
	return c.do(ctx, peer, http.MethodPost, "/ephemeral", nil, ev, nil)
}

// DMOpen 向对端发起跨站私聊前置鉴权（校验共同房间与接收方隐私开关）。
func (c *Client) DMOpen(ctx context.Context, peer string, req protocol.DMOpenRequest) (protocol.DMOpenResponse, error) {
	var resp protocol.DMOpenResponse
	err := c.do(ctx, peer, http.MethodPost, "/dm/open", nil, req, &resp)
	return resp, err
}

// Knock 向持有方提交入群申请。
func (c *Client) Knock(ctx context.Context, owner, room string, req protocol.KnockRequest) (protocol.KnockResponse, error) {
	var resp protocol.KnockResponse
	err := c.do(ctx, owner, http.MethodPost, "/rooms/"+url.PathEscape(room)+"/knock", nil, req, &resp)
	return resp, err
}

// Transfer 请求对端准备接任房间归属，或查询准备进度。
func (c *Client) Transfer(ctx context.Context, peer, room string, req protocol.TransferRequest) (protocol.TransferResponse, error) {
	var resp protocol.TransferResponse
	err := c.do(ctx, peer, http.MethodPost, "/rooms/"+url.PathEscape(room)+"/transfer", nil, req, &resp)
	return resp, err
}

// KnockResult 通知申请方服务器入群申请被拒绝或过期。
func (c *Client) KnockResult(ctx context.Context, peer string, req protocol.KnockResult) error {
	return c.do(ctx, peer, http.MethodPost, "/knocks/result", nil, req, nil)
}

// Directory 查询对端持有且列入目录的房间。
func (c *Client) Directory(ctx context.Context, peer, after string, limit int) (protocol.DirectoryResponse, error) {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	q.Set("limit", strconv.Itoa(limit))
	var resp protocol.DirectoryResponse
	err := c.do(ctx, peer, http.MethodGet, "/directory", q, nil, &resp)
	return resp, err
}

// BotCommands 查询对端机器人在共同房间里接受的命令。
func (c *Client) BotCommands(ctx context.Context, peer, room, user string) (protocol.BotCommandsResponse, error) {
	var resp protocol.BotCommandsResponse
	err := c.do(ctx, peer, http.MethodGet, "/rooms/"+url.PathEscape(room)+"/members/"+url.PathEscape(user)+"/commands", nil, nil, &resp)
	return resp, err
}

// BotGrants 查询机器人在对端房间里的权限；room 为空表示对端持有的全部房间。
func (c *Client) BotGrants(ctx context.Context, peer, bot, room string) (protocol.GrantState, error) {
	var resp protocol.GrantState
	err := c.do(ctx, peer, http.MethodGet, grantPath(bot), grantQuery(room), nil, &resp)
	return resp, err
}

// RequestBotGrants 向对端站长申请权限。
func (c *Client) RequestBotGrants(ctx context.Context, peer, bot string, req protocol.GrantRequest) (protocol.GrantState, error) {
	var resp protocol.GrantState
	err := c.do(ctx, peer, http.MethodPut, grantPath(bot), nil, req, &resp)
	return resp, err
}

// WithdrawBotGrants 撤回还没得到答复的申请；by 非空时记录执行撤回的用户联邦地址。
func (c *Client) WithdrawBotGrants(ctx context.Context, peer, bot, room, by string) (protocol.GrantState, error) {
	var resp protocol.GrantState
	q := grantQuery(room)
	if by != "" {
		if q == nil {
			q = url.Values{}
		}
		q.Set("by", by)
	}
	err := c.do(ctx, peer, http.MethodDelete, grantPath(bot), q, nil, &resp)
	return resp, err
}

// ReleaseBotGrants 向持有方交还所选功能的授权。
func (c *Client) ReleaseBotGrants(ctx context.Context, peer, bot string, req protocol.GrantReleaseRequest) (protocol.GrantState, error) {
	var resp protocol.GrantState
	err := c.do(ctx, peer, http.MethodPost, grantPath(bot)+"/release", nil, req, &resp)
	return resp, err
}

// CallBotFunction 请对端执行一项已获准的功能，或查询同一次执行的状态。
func (c *Client) CallBotFunction(ctx context.Context, peer, bot string, req protocol.CallRequest) (protocol.CallState, error) {
	var resp protocol.CallState
	err := c.do(ctx, peer, http.MethodPost, "/bots/"+url.PathEscape(bot)+"/calls", nil, req, &resp)
	return resp, err
}

func grantPath(bot string) string { return "/bots/" + url.PathEscape(bot) + "/grants" }

func grantQuery(room string) url.Values {
	q := url.Values{}
	if room != "" {
		q.Set("room", room)
	}
	return q
}

// PeeringRequest 向对端提交对接申请。
func (c *Client) PeeringRequest(ctx context.Context, peer string, req protocol.PeeringRequest) (protocol.PeeringResponse, error) {
	var resp protocol.PeeringResponse
	err := c.do(ctx, peer, http.MethodPost, "/peering/request", nil, req, &resp)
	return resp, err
}

// resignDelay 是收到 SIGNATURE_EXPIRED 后重签前的等待：created 精确到秒，须跨过对端启动的那一秒。
const resignDelay = time.Second

// waitResign 判断 err 是否要求重签，是则等待后返回 true。对端重启后会拒绝启动前签发的签名（ADR-0002），
// 在客户端内重签一次，避免没有重试队列的请求（瞬态、资料、私聊、媒体）在对端刚启动时失败。
func waitResign(ctx context.Context, err error) bool {
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeSignatureExpired {
		return false
	}
	t := time.NewTimer(resignDelay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (c *Client) do(ctx context.Context, domain, method, path string, query url.Values, in, out any) error {
	err := c.doOnce(ctx, domain, method, path, query, in, out)
	if waitResign(ctx, err) {
		err = c.doOnce(ctx, domain, method, path, query, in, out)
	}
	return err
}

func (c *Client) doOnce(ctx context.Context, domain, method, path string, query url.Values, in, out any) error {
	peer, ok := c.peers.Get(domain)
	if !ok {
		return protocol.Errorf(0, protocol.CodePeerNotAllowed, false, "server %q is not an allowed peer", domain)
	}
	if c.peers.IsBlocked(domain) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %q is blocked", domain)
	}
	target := peer.Endpoint.String() + protocol.PathPrefix + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return protocol.Errorf(0, protocol.CodeInvalidRequest, false, "encode request: %v", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return protocol.Errorf(0, protocol.CodeInvalidRequest, false, "build request: %v", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if err := c.signer.Sign(req, body); err != nil {
		return protocol.Errorf(0, protocol.CodeInternalError, true, "sign request: %v", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, errRedirect) {
			return protocol.Errorf(0, protocol.CodeNetwork, true, "%s %s: peer answered with a redirect", method, domain)
		}
		return protocol.Errorf(0, protocol.CodeNetwork, true, "%s %s%s: %v", method, domain, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return protocol.Errorf(resp.StatusCode, protocol.CodeNetwork, true, "read response: %v", err)
	}
	if len(raw) > maxResponseBytes {
		return protocol.Errorf(resp.StatusCode, protocol.CodePayloadTooLarge, false, "response exceeds %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		pe := protocol.DecodeError(resp.StatusCode, raw)
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			pe.RetryAfter = protocol.ParseRetryAfter(ra, time.Now())
		}
		return pe
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return protocol.Errorf(resp.StatusCode, protocol.CodeNetwork, true, "decode response from %s: %v", domain, err)
		}
	}
	return nil
}

// AsError 把任意错误转换为协议错误；非协议错误按可重试的网络错误处理。
func AsError(err error) *protocol.Error {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe
	}
	return protocol.Errorf(0, protocol.CodeNetwork, true, "%v", err)
}
