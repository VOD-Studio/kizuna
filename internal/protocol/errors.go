package protocol

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 服务器间协议标准错误码（docs/protocol/v1.md 第 6 节）。
const (
	CodeInvalidRequest      = "INVALID_REQUEST"
	CodeMissingFallbackText = "MISSING_FALLBACK_TEXT"
	CodeSignatureMissing    = "SIGNATURE_MISSING"
	CodeSignatureInvalid    = "SIGNATURE_INVALID"
	CodeSignatureExpired    = "SIGNATURE_EXPIRED"
	CodeKeyNotFound         = "KEY_NOT_FOUND"
	CodeReplayDetected      = "REPLAY_DETECTED"
	CodePeerNotAllowed      = "PEER_NOT_ALLOWED"
	CodeSenderNotMember     = "SENDER_NOT_MEMBER"
	CodeSenderMuted         = "SENDER_MUTED"
	CodePermissionDenied    = "PERMISSION_DENIED"
	CodeDMForbidden         = "DM_FORBIDDEN"
	CodeRoomNotFound        = "ROOM_NOT_FOUND"
	CodeUserNotFound        = "USER_NOT_FOUND"
	CodeMediaNotFound       = "MEDIA_NOT_FOUND"
	CodeKnockNotFound       = "KNOCK_NOT_FOUND"
	CodeRoomArchived        = "ROOM_ARCHIVED"
	CodeRoomMoved           = "ROOM_MOVED"
	CodePayloadTooLarge     = "PAYLOAD_TOO_LARGE"
	CodeContentTooLarge     = "CONTENT_TOO_LARGE"
	CodeRateLimited         = "RATE_LIMITED"
	CodeInternalError       = "INTERNAL_ERROR"
	CodeServiceUnavailable  = "SERVICE_UNAVAILABLE"
	// CodeNetwork 只在本地使用：请求未得到对端的协议响应（连接失败、超时、非协议响应体）。
	CodeNetwork = "NETWORK_ERROR"
)

// Error 是协议错误，同时实现 error 接口。
type Error struct {
	// Status 是 HTTP 状态码。
	Status int
	// Code 是机器可读错误码。
	Code string
	// Message 是排障说明。
	Message string
	// Retryable 指示是否应按退避重试。
	Retryable bool
	// RetryAfter 是对端通过 Retry-After 响应头建议的最小等待时长（可选，非零时优先于更短的指数退避）。
	RetryAfter time.Duration
	// Owner 是房间当前持有方的域名，仅 CodeRoomMoved 携带（ADR-0016）。
	Owner string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.Status, e.Message)
}

// Errorf 构造协议错误。
func Errorf(status int, code string, retryable bool, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...), Retryable: retryable}
}

// Internal 构造可重试的内部错误；不向对端暴露内部细节。
func Internal() *Error {
	return &Error{Status: http.StatusInternalServerError, Code: CodeInternalError, Message: "internal error", Retryable: true}
}

type errorBody struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
		Owner     string `json:"owner,omitempty"`
	} `json:"error"`
}

// WriteError 输出标准错误体。
func WriteError(w http.ResponseWriter, e *Error) {
	var body errorBody
	body.Error.Code, body.Error.Message, body.Error.Retryable, body.Error.Owner = e.Code, e.Message, e.Retryable, e.Owner
	if e.Code == CodeRateLimited || e.RetryAfter > 0 {
		secs := 30
		if e.RetryAfter > 0 {
			secs = max(1, int(math.Ceil(e.RetryAfter.Seconds())))
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	WriteJSON(w, e.Status, body)
}

// ParseRetryAfter 解析 HTTP Retry-After 响应头（支持整数秒或 HTTP-date）；无法解析或已过期时返回 0。
func ParseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// DecodeError 从非 2xx 响应体解析协议错误；解析失败时按状态码推断是否可重试。
func DecodeError(status int, raw []byte) *Error {
	var body errorBody
	if err := json.Unmarshal(raw, &body); err == nil && body.Error.Code != "" {
		return &Error{Status: status, Code: body.Error.Code, Message: body.Error.Message, Retryable: body.Error.Retryable, Owner: body.Error.Owner}
	}
	retryable := status >= 500 || status == http.StatusTooManyRequests || status == http.StatusRequestTimeout
	return &Error{Status: status, Code: CodeNetwork, Message: fmt.Sprintf("non-protocol response with status %d", status), Retryable: retryable}
}

// WriteJSON 输出 JSON 响应。
func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
