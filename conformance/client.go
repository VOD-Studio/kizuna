package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// Client 是面向适配接口 v1 的黑盒 HTTP 客户端，用于一致性测试套件与集成验收。
type Client struct {
	baseURL    string
	secret     string
	httpClient *http.Client
}

// RawResponse 保留一次 HTTP 交互的状态码、响应头与原始响应体（上限 4 MiB），供黑盒断言检查错误体。
type RawResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// NewClient 创建一个指向 baseURL 的适配接口黑盒客户端；httpClient 为空时默认 10 秒超时。
func NewClient(baseURL, secret string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		secret:     secret,
		httpClient: httpClient,
	}
}

// Do 发送带默认 Bearer 共享密钥鉴权的适配接口请求。
func (c *Client) Do(ctx context.Context, method, path string, body any) (RawResponse, error) {
	return c.sendRequest(ctx, method, c.baseURL+path, body, adapterv1.AuthSchemeBearer+c.secret)
}

// DoWithAuth 发送可自定义 Authorization 头的请求（留空表示不带鉴权头，用于测试 401 拒绝路径）。
func (c *Client) DoWithAuth(ctx context.Context, method, path string, body any, authHeader string) (RawResponse, error) {
	return c.sendRequest(ctx, method, c.baseURL+path, body, authHeader)
}

// PostAbsolute 向绝对 URL 发送无适配密钥头的 JSON POST 请求（用于可选登录探针）。
func (c *Client) PostAbsolute(ctx context.Context, targetURL string, body any) (RawResponse, error) {
	return c.sendRequest(ctx, http.MethodPost, targetURL, body, "")
}

func (c *Client) sendRequest(ctx context.Context, method, fullURL string, body any, authHeader string) (RawResponse, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return RawResponse{}, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return RawResponse{}, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authHeader != "" {
		req.Header.Set(adapterv1.HeaderAuthorization, authHeader)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return RawResponse{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return RawResponse{}, fmt.Errorf("read response body: %w", err)
	}
	return RawResponse{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       raw,
	}, nil
}

// DecodeJSON 将原始响应体反序列化到 dst；出错时附带状态码与原始响应体便于定位契约偏差。
func DecodeJSON[T any](resp RawResponse, dst *T) error {
	if err := json.Unmarshal(resp.Body, dst); err != nil {
		return fmt.Errorf("decode JSON (status=%d, body=%q): %w", resp.StatusCode, string(resp.Body), err)
	}
	return nil
}

func doJSON[T any](ctx context.Context, c *Client, method, path string, body any, okStatuses ...int) (T, RawResponse, error) {
	var out T
	resp, err := c.Do(ctx, method, path, body)
	if err != nil {
		return out, resp, err
	}
	if !slices.Contains(okStatuses, resp.StatusCode) {
		return out, resp, fmt.Errorf("%s %s status = %d, body = %s", method, path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// GetCapabilities 拉取目标站点声明的适配器版本、联邦能力列表与推送路径开关。
func (c *Client) GetCapabilities(ctx context.Context) (adapterv1.CapabilitiesResponse, RawResponse, error) {
	return doJSON[adapterv1.CapabilitiesResponse](ctx, c, http.MethodGet, "/capabilities", nil, http.StatusOK)
}

// PollOutbox 按游标拉取发件箱出站事件；waitSeconds > 0 时触发长轮询等待。
func (c *Client) PollOutbox(ctx context.Context, after string, limit, waitSeconds int) (adapterv1.OutboxResponse, RawResponse, error) {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if waitSeconds > 0 {
		q.Set("wait", strconv.Itoa(waitSeconds))
	}
	return doJSON[adapterv1.OutboxResponse](ctx, c, http.MethodGet, appendQuery("/outbox", q), nil, http.StatusOK)
}

// UpsertShadowUser 按 federation_id 幂等创建或更新远端影子用户。
func (c *Client) UpsertShadowUser(ctx context.Context, req adapterv1.UpsertShadowUserRequest) (adapterv1.ShadowUser, RawResponse, error) {
	return doJSON[adapterv1.ShadowUser](ctx, c, http.MethodPut, "/shadow-users", req, http.StatusOK)
}

// GetShadowUser 按联邦地址查询单个已持久化的影子用户映射。
func (c *Client) GetShadowUser(ctx context.Context, federationID string) (adapterv1.ShadowUser, RawResponse, error) {
	return doJSON[adapterv1.ShadowUser](ctx, c, http.MethodGet, "/shadow-users/"+url.PathEscape(federationID), nil, http.StatusOK)
}

// ListShadowUsers 分页拉取所有影子用户映射（供边车丢库重建使用）。
func (c *Client) ListShadowUsers(ctx context.Context, after string, limit int) (adapterv1.ShadowUserListResponse, RawResponse, error) {
	return doJSON[adapterv1.ShadowUserListResponse](ctx, c, http.MethodGet, paginatePath("/shadow-users", after, limit), nil, http.StatusOK)
}

// UpsertMirrorRoom 按 federation_room_id 幂等创建或更新本地镜像房间。
func (c *Client) UpsertMirrorRoom(ctx context.Context, req adapterv1.UpsertMirrorRoomRequest) (adapterv1.MirrorRoom, RawResponse, error) {
	return doJSON[adapterv1.MirrorRoom](ctx, c, http.MethodPut, "/mirror-rooms", req, http.StatusOK)
}

// GetMirrorRoom 按联邦房间 ID 查询镜像房间映射。
func (c *Client) GetMirrorRoom(ctx context.Context, federationRoomID string) (adapterv1.MirrorRoom, RawResponse, error) {
	return doJSON[adapterv1.MirrorRoom](ctx, c, http.MethodGet, "/mirror-rooms/"+url.PathEscape(federationRoomID), nil, http.StatusOK)
}

// ListMirrorRooms 分页拉取所有镜像房间映射（供边车丢库重建使用）。
func (c *Client) ListMirrorRooms(ctx context.Context, after string, limit int) (adapterv1.MirrorRoomListResponse, RawResponse, error) {
	return doJSON[adapterv1.MirrorRoomListResponse](ctx, c, http.MethodGet, paginatePath("/mirror-rooms", after, limit), nil, http.StatusOK)
}

// ListFederatedRooms 分页拉取已绑定联邦 ID 的房间映射；role 非空时按 owner/mirror 筛选。
func (c *Client) ListFederatedRooms(ctx context.Context, role adapterv1.FederationRole, after string, limit int) (adapterv1.RoomListResponse, RawResponse, error) {
	q := url.Values{}
	if role != "" {
		q.Set("role", string(role))
	}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return doJSON[adapterv1.RoomListResponse](ctx, c, http.MethodGet, appendQuery("/rooms", q), nil, http.StatusOK)
}

// WriteRoomMessage 以影子用户身份向房间代写联邦消息（允许返回 200 幂等或 201 新建）。
func (c *Client) WriteRoomMessage(ctx context.Context, roomID string, req adapterv1.WriteMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/messages"
	return doJSON[adapterv1.MessageRecord](ctx, c, http.MethodPost, path, req, http.StatusOK, http.StatusCreated)
}

// AckRoomMessage 凭 txn_id 落定本地待确认消息并持久化 federation_id 与 seq。
func (c *Client) AckRoomMessage(ctx context.Context, roomID string, req adapterv1.AckMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/messages/ack"
	return doJSON[adapterv1.MessageRecord](ctx, c, http.MethodPost, path, req, http.StatusOK)
}

// RejectRoomMessage 将持有方永久性拒绝提交的错误码与原因回传给发送方站点（预期 204 No Content）。
func (c *Client) RejectRoomMessage(ctx context.Context, roomID string, req adapterv1.RejectMessageRequest) (RawResponse, error) {
	return c.expectNoContent(ctx, "/rooms/"+url.PathEscape(roomID)+"/messages/reject", req)
}

// PushRoomKnock 推送一份待审入群申请（预期 204 No Content）。
func (c *Client) PushRoomKnock(ctx context.Context, roomID string, req adapterv1.KnockRequest) (RawResponse, error) {
	return c.expectNoContent(ctx, "/rooms/"+url.PathEscape(roomID)+"/knocks", req)
}

// PushKnockResult 通知申请方站点入群申请未获批准（预期 204 No Content）。
func (c *Client) PushKnockResult(ctx context.Context, req adapterv1.KnockResultRequest) (RawResponse, error) {
	return c.expectNoContent(ctx, "/knock-results", req)
}

func (c *Client) expectNoContent(ctx context.Context, path string, req any) (RawResponse, error) {
	resp, err := c.Do(ctx, http.MethodPost, path, req)
	if err == nil && resp.StatusCode != http.StatusNoContent {
		err = fmt.Errorf("POST %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	return resp, err
}

// ListRoomMessages 查询指定房间内已持久化的联邦消息映射；federationID 非空时精确过滤。
func (c *Client) ListRoomMessages(ctx context.Context, roomID, federationID string) (adapterv1.MessageListResponse, RawResponse, error) {
	q := url.Values{}
	if federationID != "" {
		q.Set("federation_id", federationID)
	}
	path := appendQuery("/rooms/"+url.PathEscape(roomID)+"/messages", q)
	return doJSON[adapterv1.MessageListResponse](ctx, c, http.MethodGet, path, nil, http.StatusOK)
}

// ListRoomMessagesPage 按游标分页列出房间内已持久化的联邦消息映射（供映射重建验收）。
func (c *Client) ListRoomMessagesPage(ctx context.Context, roomID, after string, limit int) (adapterv1.MessageListResponse, RawResponse, error) {
	path := paginatePath("/rooms/"+url.PathEscape(roomID)+"/messages", after, limit)
	return doJSON[adapterv1.MessageListResponse](ctx, c, http.MethodGet, path, nil, http.StatusOK)
}

// UpdateRoomState 向站点推送房间状态全量快照（群资料、准入策略等），按 seq 单调推进且不回流发件箱。
func (c *Client) UpdateRoomState(ctx context.Context, roomID string, req adapterv1.UpdateRoomStateRequest) (adapterv1.Room, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/state"
	return doJSON[adapterv1.Room](ctx, c, http.MethodPut, path, req, http.StatusOK)
}

// ApplyMemberChange 以持有方广播的成员事件代写房间成员变更（按 event_federation_id 幂等）。
func (c *Client) ApplyMemberChange(ctx context.Context, roomID, federationUserID string, req adapterv1.MemberChangeRequest) (adapterv1.RoomMember, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/members/" + url.PathEscape(federationUserID)
	return doJSON[adapterv1.RoomMember](ctx, c, http.MethodPut, path, req, http.StatusOK)
}

// EditRoomMessage 代写编辑指定联邦消息（按 edit_federation_id 幂等）。
func (c *Client) EditRoomMessage(ctx context.Context, roomID, federationID string, req adapterv1.EditMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/messages/" + url.PathEscape(federationID)
	return doJSON[adapterv1.MessageRecord](ctx, c, http.MethodPatch, path, req, http.StatusOK)
}

// RedactRoomMessage 代写撤回指定联邦消息（按 redact_federation_id 幂等）。
func (c *Client) RedactRoomMessage(ctx context.Context, roomID, federationID string, req adapterv1.RedactMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/messages/" + url.PathEscape(federationID) + "/redact"
	return doJSON[adapterv1.MessageRecord](ctx, c, http.MethodPost, path, req, http.StatusOK)
}

// GetLocalUser 查询站点本地用户的资料、影子标记、可登录属性与隐私开关。
func (c *Client) GetLocalUser(ctx context.Context, localUserID string) (adapterv1.LocalUser, RawResponse, error) {
	return doJSON[adapterv1.LocalUser](ctx, c, http.MethodGet, "/users/"+url.PathEscape(localUserID), nil, http.StatusOK)
}

// GetRoom 查询本地房间元信息及联邦归属状态。
func (c *Client) GetRoom(ctx context.Context, roomID string) (adapterv1.Room, RawResponse, error) {
	return doJSON[adapterv1.Room](ctx, c, http.MethodGet, "/rooms/"+url.PathEscape(roomID), nil, http.StatusOK)
}

// ListRoomMembers 查询指定房间的全部成员及其角色与禁言状态。
func (c *Client) ListRoomMembers(ctx context.Context, roomID string) (adapterv1.RoomMemberListResponse, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/members"
	return doJSON[adapterv1.RoomMemberListResponse](ctx, c, http.MethodGet, path, nil, http.StatusOK)
}

// EnableRoomFederation 为房间绑定 federation_room_id 并设置归属角色。
func (c *Client) EnableRoomFederation(ctx context.Context, roomID string, req adapterv1.EnableFederationRequest) (adapterv1.Room, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/federation"
	return doJSON[adapterv1.Room](ctx, c, http.MethodPut, path, req, http.StatusOK)
}

// ContinueRoom 为持有方失联的镜像房间建立续建房间（按 federation_room_id 幂等，允许返回 200 或 201）。
func (c *Client) ContinueRoom(ctx context.Context, roomID string, req adapterv1.ContinueRoomRequest) (adapterv1.Room, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/continuation"
	return doJSON[adapterv1.Room](ctx, c, http.MethodPost, path, req, http.StatusOK, http.StatusCreated)
}

// SetRoomSuccessor 归档房间并指向续建房间。
func (c *Client) SetRoomSuccessor(ctx context.Context, roomID string, req adapterv1.SetRoomSuccessorRequest) (adapterv1.Room, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/successor"
	return doJSON[adapterv1.Room](ctx, c, http.MethodPut, path, req, http.StatusOK)
}

// InviteRemoteUser 向联邦房间发起远端用户邀请（按 txn_id 幂等，允许返回 200 或 201）。
func (c *Client) InviteRemoteUser(ctx context.Context, roomID string, req adapterv1.InviteRemoteUserRequest) (adapterv1.InvitationRecord, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/invitations"
	return doJSON[adapterv1.InvitationRecord](ctx, c, http.MethodPost, path, req, http.StatusOK, http.StatusCreated)
}

// SetReaction 代写消息表情反应添加或移除。
func (c *Client) SetReaction(ctx context.Context, roomID, federationID string, req adapterv1.SetReactionRequest) (adapterv1.ReactionRecord, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/messages/" + url.PathEscape(federationID) + "/reactions"
	return doJSON[adapterv1.ReactionRecord](ctx, c, http.MethodPut, path, req, http.StatusOK)
}

// UpdateReadReceipt 同步远端成员已读水位。
func (c *Client) UpdateReadReceipt(ctx context.Context, roomID string, req adapterv1.UpdateReadReceiptRequest) (adapterv1.ReadReceipt, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/read-receipts"
	return doJSON[adapterv1.ReadReceipt](ctx, c, http.MethodPut, path, req, http.StatusOK)
}

// PushEphemeral 向站点推送瞬态事件（正在输入或在线状态）。
func (c *Client) PushEphemeral(ctx context.Context, roomID string, req adapterv1.EphemeralEventRequest) (RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/ephemeral"
	resp, err := c.Do(ctx, http.MethodPost, path, req)
	if err != nil {
		return resp, err
	}
	if resp.StatusCode != http.StatusNoContent {
		return resp, fmt.Errorf("POST %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	return resp, nil
}

// AnonymizeShadowUser 执行远端账号注销后的影子用户匿名化。
func (c *Client) AnonymizeShadowUser(ctx context.Context, federationID string, req adapterv1.AnonymizeShadowUserRequest) (adapterv1.ShadowUser, RawResponse, error) {
	path := "/shadow-users/" + url.PathEscape(federationID) + "/anonymize"
	return doJSON[adapterv1.ShadowUser](ctx, c, http.MethodPost, path, req, http.StatusOK)
}

// DisableRoomFederation 退出房间联邦；镜像房间须转为只读归档。
func (c *Client) DisableRoomFederation(ctx context.Context, roomID, actorLocalUserID string) (adapterv1.Room, RawResponse, error) {
	q := url.Values{}
	if actorLocalUserID != "" {
		q.Set("actor_local_user_id", actorLocalUserID)
	}
	path := appendQuery("/rooms/"+url.PathEscape(roomID)+"/federation", q)
	return doJSON[adapterv1.Room](ctx, c, http.MethodDelete, path, nil, http.StatusOK)
}

// OpenDirectMessage 发起跨站私聊（按 txn_id 幂等，允许返回 200 或 201）。
func (c *Client) OpenDirectMessage(ctx context.Context, req adapterv1.OpenDirectMessageRequest) (adapterv1.Room, RawResponse, error) {
	return doJSON[adapterv1.Room](ctx, c, http.MethodPost, "/direct-messages", req, http.StatusOK, http.StatusCreated)
}

// GetMedia 按本地媒体 ID 拉取原始媒体响应（用于验证媒体端点的鉴权与 404 语义）。
func (c *Client) GetMedia(ctx context.Context, mediaID string) (RawResponse, error) {
	return c.Do(ctx, http.MethodGet, "/media/"+url.PathEscape(mediaID), nil)
}

func paginatePath(base, after string, limit int) string {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return appendQuery(base, q)
}

func appendQuery(path string, q url.Values) string {
	if encoded := q.Encode(); encoded != "" {
		return path + "?" + encoded
	}
	return path
}

// ListBotCommands 查询本站机器人在房间里接受的命令。
func (c *Client) ListBotCommands(ctx context.Context, localUserID, localRoomID string) (adapterv1.BotCommandListResponse, RawResponse, error) {
	path := "/users/" + url.PathEscape(localUserID) + "/commands?" + url.Values{"local_room_id": []string{localRoomID}}.Encode()
	return doJSON[adapterv1.BotCommandListResponse](ctx, c, http.MethodGet, path, nil, http.StatusOK)
}

// ListBotFunctions 查询站点开放给机器人的功能。
func (c *Client) ListBotFunctions(ctx context.Context) (adapterv1.BotFunctionListResponse, RawResponse, error) {
	return doJSON[adapterv1.BotFunctionListResponse](ctx, c, http.MethodGet, "/bot-functions", nil, http.StatusOK)
}
