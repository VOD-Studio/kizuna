package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// Client 是面向适配接口 v1 的黑盒 HTTP 客户端。
type Client struct {
	baseURL    string
	secret     string
	httpClient *http.Client
}

// RawResponse 保留一次 HTTP 交互的状态码、响应头与原始响应体，供黑盒断言使用。
type RawResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// NewClient 创建一个指向 baseURL 的适配接口黑盒客户端。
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

// Do 发送带默认共享密钥鉴权的 HTTP 请求并返回原始响应。
func (c *Client) Do(ctx context.Context, method, path string, body any) (RawResponse, error) {
	return c.DoWithAuth(ctx, method, path, body, adapterv1.AuthSchemeBearer+c.secret)
}

// DoWithAuth 发送可自定义 Authorization 请求头的 HTTP 请求（用于测试鉴权拒绝路径）。
func (c *Client) DoWithAuth(ctx context.Context, method, path string, body any, authHeader string) (RawResponse, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return RawResponse{}, fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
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

// PostAbsolute 向绝对 URL 发送 JSON POST 请求（用于可选登录探针等外部地址）。
func (c *Client) PostAbsolute(ctx context.Context, targetURL string, body any) (RawResponse, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return RawResponse{}, fmt.Errorf("marshal body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(data))
	if err != nil {
		return RawResponse{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return RawResponse{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return RawResponse{}, fmt.Errorf("read body: %w", err)
	}
	return RawResponse{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       raw,
	}, nil
}

// DecodeJSON 将原始响应体反序列化到 dst 中。
func DecodeJSON[T any](resp RawResponse, dst *T) error {
	if err := json.Unmarshal(resp.Body, dst); err != nil {
		return fmt.Errorf("decode JSON (status=%d, body=%q): %w", resp.StatusCode, string(resp.Body), err)
	}
	return nil
}

// GetCapabilities 调用 GET /capabilities。
func (c *Client) GetCapabilities(ctx context.Context) (adapterv1.CapabilitiesResponse, RawResponse, error) {
	var out adapterv1.CapabilitiesResponse
	resp, err := c.Do(ctx, http.MethodGet, "/capabilities", nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET /capabilities status = %d, body = %s", resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// PollOutbox 调用 GET /outbox。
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
	path := "/outbox"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out adapterv1.OutboxResponse
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// UpsertShadowUser 调用 PUT /shadow-users。
func (c *Client) UpsertShadowUser(ctx context.Context, req adapterv1.UpsertShadowUserRequest) (adapterv1.ShadowUser, RawResponse, error) {
	var out adapterv1.ShadowUser
	resp, err := c.Do(ctx, http.MethodPut, "/shadow-users", req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("PUT /shadow-users status = %d, body = %s", resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// GetShadowUser 调用 GET /shadow-users/{federation_id}。
func (c *Client) GetShadowUser(ctx context.Context, federationID string) (adapterv1.ShadowUser, RawResponse, error) {
	var out adapterv1.ShadowUser
	path := "/shadow-users/" + url.PathEscape(federationID)
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// ListShadowUsers 调用 GET /shadow-users。
func (c *Client) ListShadowUsers(ctx context.Context, after string, limit int) (adapterv1.ShadowUserListResponse, RawResponse, error) {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/shadow-users"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out adapterv1.ShadowUserListResponse
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// UpsertMirrorRoom 调用 PUT /mirror-rooms。
func (c *Client) UpsertMirrorRoom(ctx context.Context, req adapterv1.UpsertMirrorRoomRequest) (adapterv1.MirrorRoom, RawResponse, error) {
	var out adapterv1.MirrorRoom
	resp, err := c.Do(ctx, http.MethodPut, "/mirror-rooms", req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("PUT /mirror-rooms status = %d, body = %s", resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// GetMirrorRoom 调用 GET /mirror-rooms/{federation_room_id}。
func (c *Client) GetMirrorRoom(ctx context.Context, federationRoomID string) (adapterv1.MirrorRoom, RawResponse, error) {
	var out adapterv1.MirrorRoom
	path := "/mirror-rooms/" + url.PathEscape(federationRoomID)
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// ListMirrorRooms 调用 GET /mirror-rooms。
func (c *Client) ListMirrorRooms(ctx context.Context, after string, limit int) (adapterv1.MirrorRoomListResponse, RawResponse, error) {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/mirror-rooms"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out adapterv1.MirrorRoomListResponse
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// WriteRoomMessage 调用 POST /rooms/{room_id}/messages。
func (c *Client) WriteRoomMessage(ctx context.Context, roomID string, req adapterv1.WriteMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	var out adapterv1.MessageRecord
	path := "/rooms/" + url.PathEscape(roomID) + "/messages"
	resp, err := c.Do(ctx, http.MethodPost, path, req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return out, resp, fmt.Errorf("POST %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// AckRoomMessage 调用 POST /rooms/{room_id}/messages/ack。
func (c *Client) AckRoomMessage(ctx context.Context, roomID string, req adapterv1.AckMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	var out adapterv1.MessageRecord
	path := "/rooms/" + url.PathEscape(roomID) + "/messages/ack"
	resp, err := c.Do(ctx, http.MethodPost, path, req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("POST %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// ListRoomMessages 调用 GET /rooms/{room_id}/messages。
func (c *Client) ListRoomMessages(ctx context.Context, roomID, federationID string) (adapterv1.MessageListResponse, RawResponse, error) {
	path := "/rooms/" + url.PathEscape(roomID) + "/messages"
	if federationID != "" {
		path += "?federation_id=" + url.QueryEscape(federationID)
	}
	var out adapterv1.MessageListResponse
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// EditRoomMessage 调用 PATCH /rooms/{room_id}/messages/{federation_id}。
func (c *Client) EditRoomMessage(ctx context.Context, roomID, federationID string, req adapterv1.EditMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	var out adapterv1.MessageRecord
	path := "/rooms/" + url.PathEscape(roomID) + "/messages/" + url.PathEscape(federationID)
	resp, err := c.Do(ctx, http.MethodPatch, path, req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("PATCH %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// RedactRoomMessage 调用 POST /rooms/{room_id}/messages/{federation_id}/redact。
func (c *Client) RedactRoomMessage(ctx context.Context, roomID, federationID string, req adapterv1.RedactMessageRequest) (adapterv1.MessageRecord, RawResponse, error) {
	var out adapterv1.MessageRecord
	path := "/rooms/" + url.PathEscape(roomID) + "/messages/" + url.PathEscape(federationID) + "/redact"
	resp, err := c.Do(ctx, http.MethodPost, path, req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("POST %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// GetLocalUser 调用 GET /users/{local_user_id}。
func (c *Client) GetLocalUser(ctx context.Context, localUserID string) (adapterv1.LocalUser, RawResponse, error) {
	var out adapterv1.LocalUser
	path := "/users/" + url.PathEscape(localUserID)
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// GetRoom 调用 GET /rooms/{room_id}。
func (c *Client) GetRoom(ctx context.Context, roomID string) (adapterv1.Room, RawResponse, error) {
	var out adapterv1.Room
	path := "/rooms/" + url.PathEscape(roomID)
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// ListRoomMembers 调用 GET /rooms/{room_id}/members。
func (c *Client) ListRoomMembers(ctx context.Context, roomID string) (adapterv1.RoomMemberListResponse, RawResponse, error) {
	var out adapterv1.RoomMemberListResponse
	path := "/rooms/" + url.PathEscape(roomID) + "/members"
	resp, err := c.Do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("GET %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// EnableRoomFederation 调用 PUT /rooms/{room_id}/federation。
func (c *Client) EnableRoomFederation(ctx context.Context, roomID string, req adapterv1.EnableFederationRequest) (adapterv1.Room, RawResponse, error) {
	var out adapterv1.Room
	path := "/rooms/" + url.PathEscape(roomID) + "/federation"
	resp, err := c.Do(ctx, http.MethodPut, path, req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, resp, fmt.Errorf("PUT %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}

// InviteRemoteUser 调用 POST /rooms/{room_id}/invitations。
func (c *Client) InviteRemoteUser(ctx context.Context, roomID string, req adapterv1.InviteRemoteUserRequest) (adapterv1.InvitationRecord, RawResponse, error) {
	var out adapterv1.InvitationRecord
	path := "/rooms/" + url.PathEscape(roomID) + "/invitations"
	resp, err := c.Do(ctx, http.MethodPost, path, req)
	if err != nil {
		return out, resp, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return out, resp, fmt.Errorf("POST %s status = %d, body = %s", path, resp.StatusCode, string(resp.Body))
	}
	if err := DecodeJSON(resp, &out); err != nil {
		return out, resp, err
	}
	return out, resp, nil
}
