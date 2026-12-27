// Package site 是边车调用同机站点适配接口 v1 的类型化客户端。
package site

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

const maxResponseBytes = 16 << 20

// Error 是适配接口调用错误。
type Error struct {
	// Status 是 HTTP 状态码；网络错误为 0。
	Status int
	// Code 是适配接口错误码；网络错误为空。
	Code adapterv1.ErrorCode
	// Message 是错误说明。
	Message string
	// Retryable 指示是否应退避重试。
	Retryable bool
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return "site adapter unreachable: " + e.Message
	}
	return fmt.Sprintf("site adapter %d %s: %s", e.Status, e.Code, e.Message)
}

// HTTPStatus 返回适配接口错误的 HTTP 状态码与可重试标记，供媒体代理保留原始错误语义。
func (e *Error) HTTPStatus() (status int, retryable bool) {
	return e.Status, e.Retryable
}

// IsRetryable 判断 err 是否应退避重试：网络错误、5xx 与站点声明可重试的错误。
func IsRetryable(err error) bool {
	var e *Error
	if errors.As(err, &e) {
		return e.Retryable
	}
	return true
}

// IsStatus 判断 err 是否为指定 HTTP 状态的适配接口错误。
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// HasCode 判断 err 是否携带指定错误码。
func HasCode(err error, code adapterv1.ErrorCode) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// Client 调用站点适配接口。
type Client struct {
	base      string
	secret    string
	http      *http.Client
	mediaHTTP *http.Client
}

// NewClient 创建适配接口客户端；timeout 须大于发件箱长轮询等待时间。
func NewClient(baseURL, secret string, timeout time.Duration) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = max(timeout, 30*time.Second)
	return &Client{
		base:      baseURL,
		secret:    secret,
		http:      &http.Client{Timeout: timeout},
		mediaHTTP: &http.Client{Transport: transport},
	}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any, ok ...int) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return &Error{Message: err.Error()}
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return &Error{Message: err.Error()}
	}
	req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+c.secret)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &Error{Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return &Error{Status: resp.StatusCode, Message: err.Error(), Retryable: true}
	}
	accepted := len(ok) == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300
	for _, s := range ok {
		accepted = accepted || resp.StatusCode == s
	}
	if !accepted {
		var e adapterv1.ErrorResponse
		if json.Unmarshal(raw, &e) == nil && e.Error.Code != "" {
			return &Error{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message, Retryable: e.Error.Retryable || resp.StatusCode >= 500}
		}
		return &Error{Status: resp.StatusCode, Message: fmt.Sprintf("unexpected status %d", resp.StatusCode), Retryable: resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests}
	}
	if out != nil && resp.StatusCode != http.StatusNoContent {
		if err := json.Unmarshal(raw, out); err != nil {
			return &Error{Status: resp.StatusCode, Message: "decode response: " + err.Error(), Retryable: true}
		}
	}
	return nil
}

func roomPath(localRoomID string, suffix string) string {
	return "/rooms/" + url.PathEscape(localRoomID) + suffix
}

func pageQuery(after string, limit int, extra url.Values) string {
	q := url.Values{}
	for k, v := range extra {
		q[k] = v
	}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

// Capabilities 查询站点能力。
func (c *Client) Capabilities(ctx context.Context) (adapterv1.CapabilitiesResponse, error) {
	var out adapterv1.CapabilitiesResponse
	return out, c.do(ctx, http.MethodGet, "/capabilities", nil, &out)
}

// PollOutbox 长轮询拉取发件箱。
func (c *Client) PollOutbox(ctx context.Context, after string, limit int, wait time.Duration) (adapterv1.OutboxResponse, error) {
	q := url.Values{}
	if s := int(wait / time.Second); s > 0 {
		q.Set("wait", strconv.Itoa(s))
	}
	var out adapterv1.OutboxResponse
	return out, c.do(ctx, http.MethodGet, "/outbox"+pageQuery(after, limit, q), nil, &out)
}

// UpsertShadowUser 幂等创建或更新影子用户。
func (c *Client) UpsertShadowUser(ctx context.Context, req adapterv1.UpsertShadowUserRequest) (adapterv1.ShadowUser, error) {
	var out adapterv1.ShadowUser
	return out, c.do(ctx, http.MethodPut, "/shadow-users", req, &out)
}

// ListShadowUsers 分页列出影子用户。
func (c *Client) ListShadowUsers(ctx context.Context, after string, limit int) (adapterv1.ShadowUserListResponse, error) {
	var out adapterv1.ShadowUserListResponse
	return out, c.do(ctx, http.MethodGet, "/shadow-users"+pageQuery(after, limit, nil), nil, &out)
}

// UpsertMirrorRoom 幂等创建或更新镜像房间。
func (c *Client) UpsertMirrorRoom(ctx context.Context, req adapterv1.UpsertMirrorRoomRequest) (adapterv1.MirrorRoom, error) {
	var out adapterv1.MirrorRoom
	return out, c.do(ctx, http.MethodPut, "/mirror-rooms", req, &out)
}

// WriteMessage 以影子用户身份代写消息。
func (c *Client) WriteMessage(ctx context.Context, localRoomID string, req adapterv1.WriteMessageRequest) (adapterv1.MessageRecord, error) {
	var out adapterv1.MessageRecord
	return out, c.do(ctx, http.MethodPost, roomPath(localRoomID, "/messages"), req, &out, http.StatusOK, http.StatusCreated)
}

// AckMessage 凭 txn_id 回声确认本地待确认消息。
func (c *Client) AckMessage(ctx context.Context, localRoomID string, req adapterv1.AckMessageRequest) (adapterv1.MessageRecord, error) {
	var out adapterv1.MessageRecord
	return out, c.do(ctx, http.MethodPost, roomPath(localRoomID, "/messages/ack"), req, &out)
}

// RejectMessage 将持有方永久性拒绝提交的错误码与原因回传给发送方站点（ADR-0011）。
func (c *Client) RejectMessage(ctx context.Context, localRoomID string, req adapterv1.RejectMessageRequest) error {
	return c.do(ctx, http.MethodPost, roomPath(localRoomID, "/messages/reject"), req, nil, http.StatusNoContent)
}

// ListRoomMessages 分页列出房间内已持久化的联邦消息映射。
func (c *Client) ListRoomMessages(ctx context.Context, localRoomID, after string, limit int) (adapterv1.MessageListResponse, error) {
	var out adapterv1.MessageListResponse
	return out, c.do(ctx, http.MethodGet, roomPath(localRoomID, "/messages")+pageQuery(after, limit, nil), nil, &out)
}

// UpdateRoomState 代写同步房间状态全量快照（群资料、准入策略等）。
func (c *Client) UpdateRoomState(ctx context.Context, localRoomID string, req adapterv1.UpdateRoomStateRequest) (adapterv1.Room, error) {
	var out adapterv1.Room
	return out, c.do(ctx, http.MethodPut, roomPath(localRoomID, "/state"), req, &out)
}

// ApplyMemberChange 代写成员变更。
func (c *Client) ApplyMemberChange(ctx context.Context, localRoomID, target string, req adapterv1.MemberChangeRequest) (adapterv1.RoomMember, error) {
	var out adapterv1.RoomMember
	return out, c.do(ctx, http.MethodPut, roomPath(localRoomID, "/members/"+url.PathEscape(target)), req, &out)
}

// GetLocalUser 查询本地用户资料。
func (c *Client) GetLocalUser(ctx context.Context, localUserID string) (adapterv1.LocalUser, error) {
	var out adapterv1.LocalUser
	return out, c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(localUserID), nil, &out)
}

// ListBotCommands 查询本站机器人在房间里接受的命令。
func (c *Client) ListBotCommands(ctx context.Context, localUserID, localRoomID string) (adapterv1.BotCommandListResponse, error) {
	var out adapterv1.BotCommandListResponse
	q := url.Values{"local_room_id": []string{localRoomID}}
	return out, c.do(ctx, http.MethodGet, "/users/"+url.PathEscape(localUserID)+"/commands"+pageQuery("", 0, q), nil, &out)
}

// ListBotFunctions 查询本站开放给其他站点机器人申请的功能。
func (c *Client) ListBotFunctions(ctx context.Context) (adapterv1.BotFunctionListResponse, error) {
	var out adapterv1.BotFunctionListResponse
	return out, c.do(ctx, http.MethodGet, "/bot-functions", nil, &out)
}

// PreviewBotFunction 取得一次执行的卡片标题、图片与明细，不产生任何效果。
func (c *Client) PreviewBotFunction(ctx context.Context, name string, call adapterv1.BotFunctionCall) (adapterv1.BotFunctionPreview, error) {
	var out adapterv1.BotFunctionPreview
	return out, c.do(ctx, http.MethodPost, "/bot-functions/"+url.PathEscape(name)+"/preview", call, &out)
}

// ExecuteBotFunction 以确认者的账号执行站点功能。
func (c *Client) ExecuteBotFunction(ctx context.Context, name string, call adapterv1.BotFunctionCall) (adapterv1.BotFunctionResult, error) {
	var out adapterv1.BotFunctionResult
	return out, c.do(ctx, http.MethodPost, "/bot-functions/"+url.PathEscape(name)+"/execute", call, &out)
}

// ListFederatedRooms 分页列出已绑定联邦的房间。
func (c *Client) ListFederatedRooms(ctx context.Context, after string, limit int) (adapterv1.RoomListResponse, error) {
	var out adapterv1.RoomListResponse
	return out, c.do(ctx, http.MethodGet, "/rooms"+pageQuery(after, limit, nil), nil, &out)
}

// GetRoom 查询本地房间。
func (c *Client) GetRoom(ctx context.Context, localRoomID string) (adapterv1.Room, error) {
	var out adapterv1.Room
	return out, c.do(ctx, http.MethodGet, roomPath(localRoomID, ""), nil, &out)
}

// ListRoomMembers 查询房间成员。
func (c *Client) ListRoomMembers(ctx context.Context, localRoomID string) (adapterv1.RoomMemberListResponse, error) {
	var out adapterv1.RoomMemberListResponse
	return out, c.do(ctx, http.MethodGet, roomPath(localRoomID, "/members"), nil, &out)
}

// EnableFederation 为本地房间开启联邦。
func (c *Client) EnableFederation(ctx context.Context, localRoomID string, req adapterv1.EnableFederationRequest) (adapterv1.Room, error) {
	var out adapterv1.Room
	return out, c.do(ctx, http.MethodPut, roomPath(localRoomID, "/federation"), req, &out)
}

// ContinueRoom 以镜像房间为蓝本建立由本站持有的续建房间，按 federation_room_id 幂等。
func (c *Client) ContinueRoom(ctx context.Context, localRoomID string, req adapterv1.ContinueRoomRequest) (adapterv1.Room, error) {
	var out adapterv1.Room
	return out, c.do(ctx, http.MethodPost, roomPath(localRoomID, "/continuation"), req, &out, http.StatusOK, http.StatusCreated)
}

// SetRoomSuccessor 归档房间并指向续建房间。
func (c *Client) SetRoomSuccessor(ctx context.Context, localRoomID string, req adapterv1.SetRoomSuccessorRequest) (adapterv1.Room, error) {
	var out adapterv1.Room
	return out, c.do(ctx, http.MethodPut, roomPath(localRoomID, "/successor"), req, &out)
}

// EditMessage 代写编辑联邦消息。
func (c *Client) EditMessage(ctx context.Context, localRoomID, federationID string, req adapterv1.EditMessageRequest) (adapterv1.MessageRecord, error) {
	var out adapterv1.MessageRecord
	return out, c.do(ctx, http.MethodPatch, roomPath(localRoomID, "/messages/"+url.PathEscape(federationID)), req, &out)
}

// RedactMessage 代写撤回联邦消息。
func (c *Client) RedactMessage(ctx context.Context, localRoomID, federationID string, req adapterv1.RedactMessageRequest) (adapterv1.MessageRecord, error) {
	var out adapterv1.MessageRecord
	return out, c.do(ctx, http.MethodPost, roomPath(localRoomID, "/messages/"+url.PathEscape(federationID)+"/redact"), req, &out)
}

// SetReaction 代写消息表情反应添加或移除。
func (c *Client) SetReaction(ctx context.Context, localRoomID, federationID string, req adapterv1.SetReactionRequest) (adapterv1.ReactionRecord, error) {
	var out adapterv1.ReactionRecord
	return out, c.do(ctx, http.MethodPut, roomPath(localRoomID, "/messages/"+url.PathEscape(federationID)+"/reactions"), req, &out)
}

// UpdateReadReceipt 同步远端成员已读水位。
func (c *Client) UpdateReadReceipt(ctx context.Context, localRoomID string, req adapterv1.UpdateReadReceiptRequest) (adapterv1.ReadReceipt, error) {
	var out adapterv1.ReadReceipt
	return out, c.do(ctx, http.MethodPut, roomPath(localRoomID, "/read-receipts"), req, &out)
}

// PushEphemeral 向站点推送瞬态通道事件（正在输入或在线状态）。
func (c *Client) PushEphemeral(ctx context.Context, localRoomID string, req adapterv1.EphemeralEventRequest) error {
	return c.do(ctx, http.MethodPost, roomPath(localRoomID, "/ephemeral"), req, nil, http.StatusNoContent)
}

// AnonymizeShadowUser 执行远端账号注销后的影子用户匿名化。
func (c *Client) AnonymizeShadowUser(ctx context.Context, federationID string, req adapterv1.AnonymizeShadowUserRequest) (adapterv1.ShadowUser, error) {
	var out adapterv1.ShadowUser
	return out, c.do(ctx, http.MethodPost, "/shadow-users/"+url.PathEscape(federationID)+"/anonymize", req, &out)
}

// DisableFederation 退出房间联邦；不带 actorLocalUserID 时由边车代为归档，不回流发件箱。
func (c *Client) DisableFederation(ctx context.Context, localRoomID, actorLocalUserID string) (adapterv1.Room, error) {
	var q url.Values
	if actorLocalUserID != "" {
		q = url.Values{"actor_local_user_id": []string{actorLocalUserID}}
	}
	var out adapterv1.Room
	return out, c.do(ctx, http.MethodDelete, roomPath(localRoomID, "/federation")+pageQuery("", 0, q), nil, &out)
}

// OpenDirectMessage 请求站点创建由本方持有的联邦私聊房间。
func (c *Client) OpenDirectMessage(ctx context.Context, req adapterv1.OpenDirectMessageRequest) (adapterv1.Room, error) {
	var out adapterv1.Room
	return out, c.do(ctx, http.MethodPost, "/direct-messages", req, &out, http.StatusOK, http.StatusCreated)
}

// PushKnock 把待审入群申请推送给持有方站点。
func (c *Client) PushKnock(ctx context.Context, localRoomID string, req adapterv1.KnockRequest) error {
	return c.do(ctx, http.MethodPost, roomPath(localRoomID, "/knocks"), req, nil, http.StatusNoContent)
}

// PushKnockResult 通知申请方站点入群申请被拒绝或过期。
func (c *Client) PushKnockResult(ctx context.Context, req adapterv1.KnockResultRequest) error {
	return c.do(ctx, http.MethodPost, "/knock-results", req, nil, http.StatusNoContent)
}

// OpenMedia 按本地媒体 ID 从站点流式拉取原始媒体（支持 GET / HEAD 与可选 Range 请求头）。
// 状态码为 200、206 或 416 时 err 为 nil，调用方必须关闭返回的 body（非 nil 时）。
func (c *Client) OpenMedia(ctx context.Context, localMediaID, method, rangeHeader string) (int, http.Header, io.ReadCloser, error) {
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return 0, nil, nil, &Error{Status: http.StatusMethodNotAllowed, Code: adapterv1.ErrorCodeInvalidRequest, Message: "unsupported media method " + method}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/media/"+url.PathEscape(localMediaID), nil)
	if err != nil {
		return 0, nil, nil, &Error{Message: err.Error()}
	}
	req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+c.secret)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	resp, err := c.mediaHTTP.Do(req)
	if err != nil {
		return 0, nil, nil, &Error{Message: err.Error(), Retryable: true}
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		return resp.StatusCode, resp.Header, resp.Body, nil
	default:
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var e adapterv1.ErrorResponse
		if json.Unmarshal(raw, &e) == nil && e.Error.Code != "" {
			return 0, nil, nil, &Error{Status: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message, Retryable: e.Error.Retryable || resp.StatusCode >= 500}
		}
		return 0, nil, nil, &Error{Status: resp.StatusCode, Message: fmt.Sprintf("unexpected status %d", resp.StatusCode), Retryable: resp.StatusCode >= 500}
	}
}
