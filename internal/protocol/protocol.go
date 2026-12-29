// Package protocol 定义服务器间协议 v1 的线上数据结构、错误码与事件类型注册表（docs/protocol/v1.md）。
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
)

// 协议路径与版本。
const (
	Version       = "v1"
	PathPrefix    = "/_kizuna/v1"
	WellKnownPath = "/.well-known/kizuna"
)

// 投递与补发的数量上限。
const (
	MaxDeliverBatch      = 100
	MaxSubmitBatch       = 100
	DefaultBackfillLimit = 100
	MaxBackfillLimit     = 500
)

// Event 是持久化联邦事件的统一信封（ADR-0003）。
type Event struct {
	// ID 是 `<ulid>@<origin_domain>`，全链路幂等键。
	ID string `json:"id"`
	// Type 是命名空间事件类型。
	Type string `json:"type"`
	// Room 是联邦房间 ID；用户级事件为空串。
	Room string `json:"room"`
	// Sender 是发起用户的联邦地址。
	Sender string `json:"sender"`
	// OriginTS 是事件产生时的 UTC 毫秒时间戳。
	OriginTS int64 `json:"origin_ts"`
	// Seq 由持有方分配；镜像方提交时为 0。
	Seq int64 `json:"seq,omitempty"`
	// TxnID 是发送方站点的事务幂等键。
	TxnID string `json:"txn_id,omitempty"`
	// Content 是随类型变化的 JSON 对象。
	Content json.RawMessage `json:"content"`
	// FallbackText 是必填纯文本摘要。
	FallbackText string `json:"fallback_text"`
	// SiteAdmin 表示本站已确认 Sender 是站长；仅在本服务器内部使用，不在服务器间传递（ADR-0019）。
	SiteAdmin bool `json:"-"`
}

// Origin 返回事件来源服务器域名（取自事件 ID）。
func (e Event) Origin() string { return fedid.Domain(e.ID) }

// Marshal 序列化事件信封；内容字段已是合法 JSON，不会失败。
func (e Event) Marshal() []byte {
	raw, err := json.Marshal(e)
	if err != nil {
		panic(fmt.Sprintf("protocol: marshal event: %v", err))
	}
	return raw
}

// ValidateEnvelope 校验信封的格式约束；roomEvent 为 true 时要求 room 非空。
func ValidateEnvelope(e Event, roomEvent bool) *Error {
	if _, _, err := fedid.ParseULIDRef(e.ID); err != nil {
		return Errorf(http.StatusBadRequest, CodeInvalidRequest, false, "invalid event id %q", e.ID)
	}
	if !ValidType(e.Type) {
		return Errorf(http.StatusBadRequest, CodeInvalidRequest, false, "invalid event type %q", e.Type)
	}
	if roomEvent || e.Room != "" {
		if _, _, err := fedid.ParseULIDRef(e.Room); err != nil {
			return Errorf(http.StatusBadRequest, CodeInvalidRequest, false, "invalid room id %q", e.Room)
		}
	}
	if _, _, err := fedid.ParseUser(e.Sender); err != nil {
		return Errorf(http.StatusBadRequest, CodeInvalidRequest, false, "invalid sender %q", e.Sender)
	}
	if e.OriginTS <= 0 || e.Seq < 0 || len(e.TxnID) > 128 {
		return Errorf(http.StatusBadRequest, CodeInvalidRequest, false, "invalid origin_ts, seq or txn_id")
	}
	if c := bytes.TrimSpace(e.Content); len(c) == 0 || c[0] != '{' || !json.Valid(c) {
		return Errorf(http.StatusBadRequest, CodeInvalidRequest, false, "content must be a JSON object")
	}
	if strings.TrimSpace(e.FallbackText) == "" {
		return Errorf(http.StatusBadRequest, CodeMissingFallbackText, false, "fallback_text is required")
	}
	return nil
}

// ValidType 判断事件类型是否为合法命名空间：`kizuna.*` 或 `x.<reverse-domain>.*`，仅含 [a-z0-9._-]。
func ValidType(t string) bool {
	if len(t) == 0 || len(t) > 128 {
		return false
	}
	for i := range len(t) {
		c := t[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	parts := strings.Split(t, ".")
	for _, p := range parts {
		if p == "" {
			return false
		}
	}
	switch parts[0] {
	case "kizuna":
		return len(parts) >= 3
	case "x":
		return len(parts) >= 4
	default:
		return false
	}
}

// TextContent 是 kizuna.message.text 的内容。
type TextContent struct {
	Body    string `json:"body"`
	ReplyTo string `json:"reply_to,omitempty"`
}

// RoomInfo 是加入点事件（邀请或公开加入）携带的房间状态快照，由持有方生成。
type RoomInfo struct {
	// Name 是群名。必填。
	Name string `json:"name"`
	// Kind 是房间类别（group 或 direct）。必填。
	Kind string `json:"kind"`
	// Topic 是群简介；可选，省略表示为空。
	Topic string `json:"topic,omitempty"`
	// AvatarMediaID 是群头像的联邦媒体 ID；可选，省略表示没有头像。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Access 是当前准入策略；可选，省略时按仅限邀请处理。
	Access *adapterv1.RoomAccessPolicy `json:"access,omitempty"`
	// Pins 是当前置顶列表；可选，省略表示没有置顶。
	Pins *adapterv1.RoomPins `json:"pins,omitempty"`
	// Predecessor 是该房间所续建的原房间 ID；可选，仅续建房间携带，只用于展示关联（ADR-0016）。
	Predecessor string `json:"predecessor,omitempty"`
}

// MemberEntry 是成员快照中的一项。
type MemberEntry struct {
	User  string `json:"user"`
	Role  string `json:"role"`
	IsBot bool   `json:"is_bot,omitempty"`
}

// InviteContent 是 kizuna.room.invite 的内容（ADR-0007、ADR-0010、ADR-0015）。
type InviteContent struct {
	Target      string        `json:"target"`
	TargetIsBot bool          `json:"target_is_bot,omitempty"`
	Role        string        `json:"role"`
	Room        RoomInfo      `json:"room"`
	Members     []MemberEntry `json:"members"`
}

// MemberContent 是 kizuna.member.join 与 kizuna.member.leave 的内容。
type MemberContent struct {
	// Target 是加入或离开的用户联邦地址，v1 中必须等于事件的 sender。必填，由发起方生成。
	Target string `json:"target"`
	// Role 是加入后的角色；可选，由持有方写入，镜像方提交的值会被忽略。
	Role string `json:"role,omitempty"`
	// IsBot 标记该用户是否为机器人；可选，由持有方核验后写入。
	IsBot bool `json:"is_bot,omitempty"`
	// Room 是房间状态快照；仅当本次加入为来源服务器开启新的可见窗口时由持有方写入，否则省略。
	Room *RoomInfo `json:"room,omitempty"`
	// Members 是应用本次加入后的全量有效成员快照；与 Room 同时出现，否则省略。
	Members []MemberEntry `json:"members,omitempty"`
}

// TransferContent 是 kizuna.room.transfer 的内容（ADR-0016），由旧持有方在切换事务内生成。
type TransferContent struct {
	// NewOwner 是新持有方域名，等于 Target 的域名。必填。
	NewOwner string `json:"new_owner"`
	// Target 是接任群主的用户；角色随本事件变为 owner。必填。
	Target string `json:"target"`
	// FinalSeq 是旧持有方定序的最后一个序号，等于本事件的 seq（≥ 1）。必填。
	FinalSeq int64 `json:"final_seq"`
	// Room 是切换时的房间状态快照。必填。
	Room RoomInfo `json:"room"`
	// Members 是切换时的全量有效成员快照。必填。
	Members []TransferMember `json:"members"`
	// Servers 是除新持有方外、可见窗口仍开放的全部服务器，包含仍有成员的旧持有方。必填，可为空数组。
	Servers []TransferServer `json:"servers"`
}

// TransferMember 是移交快照中的一个成员；比 MemberEntry 多出新持有方校验所需的禁言状态。
type TransferMember struct {
	MemberEntry
	// Muted 表示该成员正被禁言；可选，省略为未禁言。
	Muted bool `json:"muted,omitempty"`
	// MutedUntil 是禁言截止时间（RFC 3339 UTC）；可选，省略且 Muted 为 true 时表示永久禁言。
	MutedUntil *time.Time `json:"muted_until,omitempty"`
}

// TransferServer 是移交快照中一个开放的可见窗口。
type TransferServer struct {
	// Server 是参与服务器域名。必填。
	Server string `json:"server"`
	// SinceSeq 是其可见窗口的起始序号（≥ 1），新持有方据此裁剪补发。必填。
	SinceSeq int64 `json:"since_seq"`
}

// TombstoneContent 是 kizuna.room.tombstone 的内容（ADR-0016），由持有方管理员发起。
type TombstoneContent struct {
	// Successor 是续建房间 ID。必填。
	Successor string `json:"successor"`
	// SuccessorOwner 是续建房间的持有方域名。必填。
	SuccessorOwner string `json:"successor_owner"`
	// Reason 是给用户看的归档说明；可选，最多 1024 字节。
	Reason string `json:"reason,omitempty"`
}

// UnfederateContent 是 kizuna.room.unfederate 的内容。
type UnfederateContent struct {
	// FederationRoomID 是退出联邦的房间 ID。必填。
	FederationRoomID string `json:"federation_room_id"`
	// Successor 是续建房间 ID；可选，仅镜像方因续建而退出时携带，供旧持有方管理员发出墓碑事件时参考。
	Successor string `json:"successor,omitempty"`
}

// WellKnownLimits 公开本服务器的内容上限、媒体接收策略与单用户提交频率（ADR-0011、ADR-0012）。
type WellKnownLimits struct {
	// MaxRoomNameBytes 是群名称最大 UTF-8 字节数；0 表示不设限（省略）。
	MaxRoomNameBytes int `json:"max_room_name_bytes,omitempty"`
	// MaxRoomTopicBytes 是群简介最大 UTF-8 字节数；0 表示不设限（省略）。
	MaxRoomTopicBytes int `json:"max_room_topic_bytes,omitempty"`
	// MaxMessageBodyBytes 是文本正文或媒体说明最大 UTF-8 字节数；0 表示不设限（省略）。
	MaxMessageBodyBytes int `json:"max_message_body_bytes,omitempty"`
	// MaxMediaFileBytes 是本服务器媒体代理允许接收的单个媒体最大字节数。
	MaxMediaFileBytes int64 `json:"max_media_file_bytes,omitempty"`
	// AllowedMediaMIME 是本服务器媒体代理允许接收的 MIME 白名单。
	AllowedMediaMIME []string `json:"allowed_media_mime,omitempty"`
	// UserSubmitRate 是持有方对单用户提交事件的令牌桶速率（次/秒）。
	UserSubmitRate float64 `json:"user_submit_rate,omitempty"`
	// UserSubmitBurst 是持有方对单用户提交事件的突发容量上限。
	UserSubmitBurst int `json:"user_submit_burst,omitempty"`
}

// WellKnown 是 GET /.well-known/kizuna 的响应。
type WellKnown struct {
	Server           string            `json:"server"`
	ProtocolVersions []string          `json:"protocol_versions"`
	Endpoints        map[string]string `json:"endpoints"`
	Capabilities     []string          `json:"capabilities"`
	Limits           *WellKnownLimits  `json:"limits,omitempty"`
	Keys             []WellKnownKey    `json:"keys"`
}

// WellKnownKey 是 well-known 中发布的一把公钥。
type WellKnownKey struct {
	KID       string    `json:"kid"`
	Alg       string    `json:"alg"`
	PublicKey string    `json:"public_key"`
	Status    string    `json:"status"`
	NotBefore time.Time `json:"not_before"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// SubmitResponse 是 submit 端点的响应。
type SubmitResponse struct {
	Event Event `json:"event"`
}

// SubmitBatchRequest 是 submit/batch 端点的请求体（能力 core.batch_submit，ADR-0017）。
type SubmitBatchRequest struct {
	// Events 是 1–100 个待定序事件，可属于不同房间；同一房间的事件按发送方的先后顺序排列。必填，由镜像方生成。
	Events []Event `json:"events"`
}

// SubmitBatchResponse 是 submit/batch 端点的响应。
type SubmitBatchResponse struct {
	// Results 与请求的 events 等长且同序。必填，由持有方生成。
	Results []SubmitResult `json:"results"`
}

// SubmitResult 是批量提交中单个事件的结果：event 与 error 恰有一个非空。
type SubmitResult struct {
	// ID 是请求中对应事件的 id。必填。
	ID string `json:"id"`
	// Event 是定序后的事件信封（含 seq）；成功时必填。
	Event *Event `json:"event,omitempty"`
	// Error 是该事件被拒绝的原因；失败时必填。
	Error *SubmitError `json:"error,omitempty"`
}

// SubmitError 是批量提交中单个事件的错误，字段含义与标准错误体一致。
type SubmitError struct {
	// Code 是机器可读错误码。必填。
	Code string `json:"code"`
	// Message 是排障说明。必填。
	Message string `json:"message"`
	// Retryable 为 true 时须按退避重试，且同一房间排在其后的事件都未处理；为 false 时重试无益。必填。
	Retryable bool `json:"retryable"`
	// RetryAfter 是建议的最小重试等待（单位：秒，> 0）；可选，仅限流时出现。
	RetryAfter int64 `json:"retry_after,omitempty"`
}

// DeliverRequest 是 deliver 端点的请求体。
type DeliverRequest struct {
	Events []Event `json:"events"`
}

// Rejection 是 deliver 响应中被拒绝的单个事件。
type Rejection struct {
	ID      string `json:"id"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// DeliverResponse 是 deliver 端点的响应。
type DeliverResponse struct {
	Accepted []string    `json:"accepted"`
	Rejected []Rejection `json:"rejected"`
}

// BackfillResponse 是 backfill 端点的响应。
type BackfillResponse struct {
	Events  []Event `json:"events"`
	HasMore bool    `json:"has_more"`
}

// Profile 是用户公开资料。
type Profile struct {
	FederationID  string                   `json:"federation_id"`
	DisplayName   string                   `json:"display_name"`
	AvatarMediaID string                   `json:"avatar_media_id,omitempty"`
	Bio           string                   `json:"bio,omitempty"`
	IsBot         bool                     `json:"is_bot,omitempty"`
	Badges        []adapterv1.ProfileBadge `json:"badges,omitempty"`
	UpdatedAt     time.Time                `json:"updated_at"`
}

// EphemeralEvent 是瞬态通道（POST /_kizuna/v1/ephemeral）的事件体，不分配 seq、不重试也不补发。
type EphemeralEvent struct {
	// Type 是瞬态事件类型（kizuna.ephemeral.typing 或 kizuna.ephemeral.presence）；必填，由发送方生成。
	Type string `json:"type"`
	// Room 是目标联邦房间 ID；typing 必填，presence 为空串 ""。
	Room string `json:"room"`
	// Sender 是触发用户的联邦地址（<name>@<origin_domain>）；必填，须属于请求方域名。
	Sender string `json:"sender"`
	// OriginTS 是事件产生时的 UTC 毫秒时间戳；必填（> 0），由发送方生成。
	OriginTS int64 `json:"origin_ts"`
	// Content 是对应瞬态类型的 JSON 对象；必填，由发送方生成。
	Content json.RawMessage `json:"content"`
}

// TypingContent 是 kizuna.ephemeral.typing 的强类型内容。
type TypingContent struct {
	// Typing 表示用户当前是否正在输入；必填，由发送方生成。
	Typing bool `json:"typing"`
	// TTLMS 是建议有效期（单位：毫秒，> 0）；可选，由发送方生成。
	TTLMS int64 `json:"ttl_ms,omitempty"`
}

// PresenceContent 是 kizuna.ephemeral.presence 的强类型内容（绝不包含离线时间字段）。
type PresenceContent struct {
	// Online 表示用户当前是否在线；必填，由发送方生成。
	Online bool `json:"online"`
	// TTLMS 是状态建议有效期（单位：毫秒，> 0）；可选，由发送方生成。
	TTLMS int64 `json:"ttl_ms,omitempty"`
}

// DraftContent 是 kizuna.ephemeral.draft 的强类型内容（流式草稿，ADR-0010）。
type DraftContent struct {
	// TxnID 是流式草稿关联的事务 ID，最终消息凭该值取代草稿；必填，由发送方生成。
	TxnID string `json:"txn_id"`
	// Rev 是按 txn_id 单调递增的修订号（>= 1）；必填，由发送方生成。
	Rev int64 `json:"rev"`
	// Body 是累计全文；取消时可为空，由发送方生成。
	Body string `json:"body,omitempty"`
	// TTLMS 是草稿建议有效期（单位：毫秒，> 0）；可选，由发送方生成。
	TTLMS int64 `json:"ttl_ms,omitempty"`
	// Cancelled 表示显式取消并清除该流式草稿；可选，由发送方生成。
	Cancelled bool `json:"cancelled,omitempty"`
}

// DMOpenRequest 是跨站私聊前置鉴权端点（POST /_kizuna/v1/dm/open）的请求体。
type DMOpenRequest struct {
	// Room 是发起方分配的私聊联邦房间 ID（<ulid>@<origin_domain>）；必填，由发起方生成。
	Room string `json:"room"`
	// Initiator 是发起私聊的用户联邦地址；必填，须属于请求方域名。
	Initiator string `json:"initiator"`
	// Target 是接收私聊的用户联邦地址；必填，须属于接收方服务器域名。
	Target string `json:"target"`
	// TxnID 是发起方的事务幂等键；必填，由发起方生成。
	TxnID string `json:"txn_id"`
}

// DMOpenResponse 是跨站私聊前置鉴权端点的响应体。
type DMOpenResponse struct {
	// Allowed 表示接收方是否允许建立该跨站私聊；必填，由接收方返回。
	Allowed bool `json:"allowed"`
}

// 入群申请的状态（ADR-0015）。
const (
	KnockPending  = "pending"
	KnockApproved = "approved"
	KnockRejected = "rejected"
	KnockExpired  = "expired"
)

// 入群申请的字段长度上限（UTF-8 字节数）。
const (
	MaxKnockNameBytes   = 256
	MaxKnockReasonBytes = 1024
)

// KnockRequest 是入群申请端点（POST /_kizuna/v1/rooms/{room}/knock）的请求体。
type KnockRequest struct {
	// User 是申请人的联邦地址；必填，须属于请求方域名。
	User string `json:"user"`
	// DisplayName 是申请人昵称；可选，最多 256 字节，仅供审批时展示。
	DisplayName string `json:"display_name,omitempty"`
	// IsBot 表示申请人是否为机器人；可选，由申请方边车按站点资料填写。
	IsBot bool `json:"is_bot,omitempty"`
	// Reason 是申请理由；可选，最多 1024 字节。
	Reason string `json:"reason,omitempty"`
}

// KnockResponse 是入群申请端点的响应。
type KnockResponse struct {
	// KnockID 是申请的联邦 ID（<ulid>@<持有方域名>）；必填，由持有方生成。
	KnockID string `json:"knock_id"`
	// Status 恒为 pending；必填。
	Status string `json:"status"`
	// CreatedAt 是申请提交时间；必填，重复申请返回首次提交的时间。
	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt 是申请过期时间；必填，由持有方按配置计算。
	ExpiresAt time.Time `json:"expires_at"`
}

// KnockResult 是申请结果通知端点（POST /_kizuna/v1/knocks/result）的请求体，由持有方发给申请方。
type KnockResult struct {
	// KnockID 是申请的联邦 ID；必填。
	KnockID string `json:"knock_id"`
	// Room 是申请加入的联邦房间 ID；必填。
	Room string `json:"room"`
	// User 是申请人的联邦地址；必填，须属于接收方域名。
	User string `json:"user"`
	// Status 是申请终态（rejected 或 expired）；必填。
	Status string `json:"status"`
	// Reason 是持有方给出的说明；可选，最多 1024 字节。
	Reason string `json:"reason,omitempty"`
}

// 房间目录单页条数的缺省值与上限。
const (
	DefaultDirectoryLimit = 100
	MaxDirectoryLimit     = 500
)

// 归属移交准备阶段的状态。
const (
	// TransferPreparing 表示接任方仍在补齐日志或确认与其余参与服务器互通。
	TransferPreparing = "preparing"
	// TransferReady 表示接任方已就绪，持有方可以定序移交事件。
	TransferReady = "ready"
)

// TransferRequest 是 POST /_kizuna/v1/rooms/{room}/transfer 的请求体（ADR-0016）。
type TransferRequest struct {
	// Target 是接任群主的用户，须为接收方服务器在该房间的活跃成员。必填。
	Target string `json:"target"`
	// Servers 是除请求方外、可见窗口开放的全部参与服务器，包含接收方。必填。
	Servers []string `json:"servers"`
}

// TransferResponse 是 TransferRequest 的响应体。
type TransferResponse struct {
	// Status 取 TransferPreparing 或 TransferReady。必填。
	Status string `json:"status"`
	// Detail 是给管理员看的进度说明；可选。
	Detail string `json:"detail,omitempty"`
}

// DirectoryRoom 是房间目录中的一个房间（ADR-0015）。
type DirectoryRoom struct {
	// RoomID 是联邦房间 ID；必填，归属于响应方。
	RoomID string `json:"room_id"`
	// Name 是群名；必填。
	Name string `json:"name"`
	// Topic 是群简介；可选。
	Topic string `json:"topic,omitempty"`
	// AvatarMediaID 是群头像的联邦媒体 ID（<local_media_id>@<domain>）；可选。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// MemberCount 是当前活跃成员数，含所有参与站点；必填。
	MemberCount int64 `json:"member_count"`
	// JoinRule 是入群规则（invite、knock 或 public）；必填。
	JoinRule string `json:"join_rule"`
	// BotAdmission 表示是否允许机器人成员加入；必填。
	BotAdmission bool `json:"bot_admission"`
}

// DirectoryResponse 是房间目录端点（GET /_kizuna/v1/directory）的响应。
type DirectoryResponse struct {
	// Rooms 按 room_id 升序排列；必填，没有可列出的房间时为空数组。
	Rooms []DirectoryRoom `json:"rooms"`
	// HasMore 表示还有后续页，以最后一项的 room_id 作为下一次的 after；必填。
	HasMore bool `json:"has_more"`
}

// BotCommandsResponse 是机器人命令端点（GET /_kizuna/v1/rooms/{room}/members/{user}/commands）的响应（ADR-0018）。
type BotCommandsResponse struct {
	// Commands 是普通成员在该房间可用的命令，按展示顺序排列；必填，没有命令时为空数组，最多 200 条。
	Commands []adapterv1.BotCommand `json:"commands"`
}

// 权限申请的范围（ADR-0019）。
const (
	// GrantScopeRoom 只在一个房间里使用。
	GrantScopeRoom = "room"
	// GrantScopeSite 用于持有方的全部房间，含作用于站点的功能。
	GrantScopeSite = "site"
)

// 权限申请的状态（ADR-0019）。
const (
	GrantPending   = "pending"
	GrantApproved  = "approved"
	GrantRejected  = "rejected"
	GrantWithdrawn = "withdrawn"
	GrantExpired   = "expired"
)

// 机器人请求的长度上限（UTF-8 字节数）。
const (
	// MaxGrantReasonBytes 是申请理由的上限。
	MaxGrantReasonBytes = 1024
	// MaxCallArgumentsBytes 是一次执行的参数上限。
	MaxCallArgumentsBytes = 32 << 10
)

// GrantRequest 是权限申请端点（PUT /_kizuna/v1/bots/{user}/grants）的请求体；再次提交会取代同一范围内尚未答复的申请。
type GrantRequest struct {
	// Scope 是申请的范围（room 或 site）；必填。
	Scope string `json:"scope"`
	// Room 是显示申请卡片的房间；Scope 为 room 时必填，也是唯一能使用的房间；为 site 时可选，省略则只出现在授权页面。
	Room string `json:"room,omitempty"`
	// Functions 是申请的功能名；All 为 false 时必填，不认识的名称会被拒绝。
	Functions []string `json:"functions,omitempty"`
	// All 表示申请此刻在该范围内可以申请的全部功能，由持有方展开，不含以后新增的；可选。
	All bool `json:"all,omitempty"`
	// Reason 是机器人给出的理由；可选，最多 1024 字节，展示时须标明出处。
	Reason string `json:"reason,omitempty"`
	// DisplayName 是机器人的名字，供站长辨认；可选，最多 256 字节。
	DisplayName string `json:"display_name,omitempty"`
	// RequestedBy 是让机器人提出申请的用户的联邦地址，由来源方担保；可选，域名须等于来源方。
	RequestedBy string `json:"requested_by,omitempty"`
	// Continue 是获准后会接着办理的原要求，显示在卡片上；可选，只用于 room 范围内的单项申请。
	Continue *GrantContinue `json:"continue,omitempty"`
}

// GrantContinue 是权限申请背后的原要求；只影响显示，不改变授权与执行的核对。
type GrantContinue struct {
	// Until 是原要求的截止时间（RFC 3339 UTC）；必填，持有方只接受不超过 10 分钟的将来。
	Until time.Time `json:"until"`
	// AskedBy 是提出要求的人的联邦地址；可选，须是房间成员，可以来自任一站点。
	AskedBy string `json:"asked_by,omitempty"`
}

// GrantReleaseRequest 指定机器人要交还的授权，不影响它提交的权限申请。
type GrantReleaseRequest struct {
	// Scope 是授权范围；必填，取值为 room 或 site。
	Scope string `json:"scope"`
	// Room 是联邦房间 ID；scope 为 room 时必填，为 site 时必须省略。
	Room string `json:"room,omitempty"`
	// Functions 是要交还的具体功能名；必填，不能为空。
	Functions []string `json:"functions"`
}

// GrantTicket 是机器人在某个范围内最近的一次权限申请。
type GrantTicket struct {
	// Status 是申请状态（pending、approved、rejected、withdrawn 或 expired）；必填。
	Status string `json:"status"`
	// Scope 是申请的范围；必填。
	Scope string `json:"scope"`
	// Functions 是申请的功能名；必填。
	Functions []string `json:"functions"`
	// Reason 是申请理由；可选。
	Reason string `json:"reason,omitempty"`
	// RequestedBy 是让机器人提出申请的用户；可选。
	RequestedBy string `json:"requested_by,omitempty"`
	// CardID 是申请卡片的联邦 ID；可选，没有发出卡片时省略。
	CardID string `json:"card_id,omitempty"`
	// CreatedAt 与 ExpiresAt 是申请时间与答复期限；必填，由持有方生成。
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// GrantedFunction 是机器人此刻能用的一项功能。
type GrantedFunction struct {
	// Scope 是最晚到期的有效授权来源，room 或 site；旧版可省略。
	Scope string `json:"scope,omitempty"`
	// RoomGranted 表示本群自身有有效授权；全站查询省略。
	RoomGranted bool `json:"room_granted,omitempty"`
	// Delegated 表示适用范围内至少一项有效授权明确允许来源站管理员指挥。
	Delegated bool `json:"delegated,omitempty"`
	// Automated 表示适用范围内至少一项有效授权明确允许按自动守护规则免确认执行。
	Automated bool `json:"automated,omitempty"`
	// Name 是功能名；必填。
	Name string `json:"name"`
	// ExpiresAt 是授权到期时间；可选，省略表示直到被收回。
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// GrantState 是权限查询、申请、撤回与交还端点的响应。
type GrantState struct {
	// CanRelease 表示持有方支持机器人主动交还授权；旧版本省略时视为 false。
	CanRelease bool `json:"can_release"`
	// Functions 是对方开放的全部功能；必填，没有时为空数组。名称与说明来自对端站点，交给模型时须当作不可信内容。
	Functions []adapterv1.BotFunction `json:"functions"`
	// Granted 是此刻在所问范围内能用的功能；必填，没有时为空数组。
	Granted []GrantedFunction `json:"granted"`
	// Request 是该范围内最近一次申请；可选，没有申请过时省略。
	Request *GrantTicket `json:"request,omitempty"`
}

// CallRequest.Trigger 的合法取值；空串表示群内消息触发。
const (
	// CallTriggerDirect 表示发话人在机器人来源站私聊指令卡片上确认后发起的调用。
	CallTriggerDirect = "direct"
	// CallTriggerAuto 表示命中预先约定的事件守护规则（如被禁言自动解禁、被踢自动邀请）时发起的调用。
	CallTriggerAuto = "auto"
)

// CallRequest 是执行端点（POST /_kizuna/v1/bots/{user}/calls）的请求体。
type CallRequest struct {
	// Revision 是来源方所见的功能版本；旧版可省略，申请单次审批、委托、私聊直发或自动规则时必填。
	Revision string `json:"revision,omitempty"`
	// RequestApproval 允许在发起人无直接资格时改走持有方明确开放的审批或委托路径；默认否。
	RequestApproval bool `json:"request_approval,omitempty"`
	// Operator 是来源站核实的本站管理员联邦地址；可选，必须与原消息发送人或 Actor 一致。
	Operator string `json:"operator,omitempty"`
	// Actor 是来源站核实的私聊发话人或守护规则受益人联邦地址；仅 Trigger 非空时使用。
	Actor string `json:"actor,omitempty"`
	// Trigger 区分群内消息触发（空）、私聊卡片直发（direct）与事件守护自动恢复（auto）。
	Trigger string `json:"trigger,omitempty"`
	// TriggerEventID 当 Trigger == CallTriggerAuto 时指向持有方房间日志中的真实禁言或踢出事件联邦 ID。
	TriggerEventID string `json:"trigger_event_id,omitempty"`
	// ID 是本次执行的联邦 ID（<ulid>@<来源方域名>）；必填，由来源方生成，相同 ID 重复提交只返回当前状态。
	ID string `json:"id"`
	// Room 是发生对话的联邦房间；必填。
	Room string `json:"room"`
	// Function 是功能名；必填。
	Function string `json:"function"`
	// Arguments 是参数；可选，没有参数时省略或为空对象，最多 32 KiB。
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// MessageID 是叫机器人做事的消息的联邦 ID；Trigger 为空时必填，由持有方按自己的房间日志核对。
	MessageID string `json:"message_id,omitempty"`
}

// CallState 是执行端点的响应。
type CallState struct {
	// Approver 指明除发起人外还在等谁审批本次操作；可选。
	Approver string `json:"approver,omitempty"`
	// ID 是请求中的执行 ID；必填。
	ID string `json:"id"`
	// Status 是 pending、answering 或最终状态（done、failed、rejected、expired、withdrawn）；必填。
	Status string `json:"status"`
	// CardID 是确认卡片的联邦 ID；可选，不需要确认时省略。
	CardID string `json:"card_id,omitempty"`
	// Note 是结果说明；可选。
	Note string `json:"note,omitempty"`
}

// 对接申请的处理状态（ADR-0014）。
const (
	// PeeringPending 表示申请已进入待审列表。
	PeeringPending = "pending"
	// PeeringAccepted 表示申请方已在白名单中，可以直接使用业务端点。
	PeeringAccepted = "accepted"
)

// MaxPeeringMessageBytes 是对接申请留言的长度上限（UTF-8 字节数）。
const MaxPeeringMessageBytes = 1024

// PeeringRequest 是对接申请端点（POST /_kizuna/v1/peering/request）的请求体。
type PeeringRequest struct {
	// Server 是申请方的联邦域名；必填，须与签名 keyid 的域名一致。
	Server string `json:"server"`
	// Message 是给对方运维的留言；可选，最多 1024 字节。
	Message string `json:"message,omitempty"`
}

// PeeringResponse 是对接申请端点的响应。
type PeeringResponse struct {
	// Status 是申请状态（pending 或 accepted）；必填。
	Status string `json:"status"`
}

// Class 是事件类型的处理类别。
type Class int

// 事件处理类别。
const (
	// ClassMessage 是用户可见的消息类事件：未启用对应能力时以 fallback_text 降级写入。
	ClassMessage Class = iota + 1
	// ClassMembership 是改变房间成员状态的事件。
	ClassMembership
	// ClassControl 是对已有内容的控制命令（编辑、撤回、反应、已读等）：未启用能力时不执行。
	ClassControl
	// ClassUser 是不属于任何房间的用户级事件。
	ClassUser
	// ClassRoomState 是持有方定序的房间状态全量快照（群资料、准入策略、置顶等）。
	ClassRoomState
)

// TypeInfo 描述一个已知事件类型。
type TypeInfo struct {
	// Capability 是处理该事件所需的能力。
	Capability string
	// Class 是处理类别。
	Class Class
}

var knownTypes = map[string]TypeInfo{
	adapterv1.EventMessageText:      {adapterv1.CapabilityCoreText, ClassMessage},
	adapterv1.EventMessageMedia:     {adapterv1.CapabilityCoreMedia, ClassMessage},
	adapterv1.EventMessageEdit:      {adapterv1.CapabilityCoreEdit, ClassControl},
	adapterv1.EventMessageRedact:    {adapterv1.CapabilityCoreRedact, ClassControl},
	adapterv1.EventRoomInvite:       {adapterv1.CapabilityCoreText, ClassMembership},
	adapterv1.EventRoomInviteRevoke: {adapterv1.CapabilityCoreGovernance, ClassMembership},
	adapterv1.EventRoomUpdate:       {adapterv1.CapabilityCoreRoomProfile, ClassRoomState},
	adapterv1.EventRoomAccess:       {adapterv1.CapabilityCoreRoomAccess, ClassRoomState},
	adapterv1.EventRoomPins:         {adapterv1.CapabilityExtPin, ClassRoomState},
	adapterv1.EventMemberJoin:       {adapterv1.CapabilityCoreText, ClassMembership},
	adapterv1.EventMemberLeave:      {adapterv1.CapabilityCoreText, ClassMembership},
	adapterv1.EventMemberKick:       {adapterv1.CapabilityCoreGovernance, ClassMembership},
	adapterv1.EventMemberMute:       {adapterv1.CapabilityCoreGovernance, ClassMembership},
	adapterv1.EventMemberRole:       {adapterv1.CapabilityCoreGovernance, ClassMembership},
	adapterv1.EventRoomUnfederated:  {adapterv1.CapabilityCoreGovernance, ClassControl},
	adapterv1.EventRoomTransfer:     {CapabilityTransferFollow, ClassControl},
	adapterv1.EventRoomTombstone:    {adapterv1.CapabilityCoreRoomContinuation, ClassControl},
	adapterv1.EventDMOpen:           {adapterv1.CapabilityCoreDM, ClassControl},
	adapterv1.EventReadAdvance:      {adapterv1.CapabilityCoreRead, ClassControl},
	adapterv1.EventUserProfile:      {adapterv1.CapabilityCoreText, ClassUser},
	adapterv1.EventUserDeleted:      {adapterv1.CapabilityCoreGovernance, ClassUser},
	adapterv1.EventExtReactionSet:   {adapterv1.CapabilityExtReaction, ClassControl},
	adapterv1.EventExtSticker:       {adapterv1.CapabilityExtSticker, ClassMessage},
	adapterv1.EventExtPat:           {adapterv1.CapabilityExtPat, ClassMessage},
	adapterv1.EventExtPollCreate:    {adapterv1.CapabilityExtPoll, ClassMessage},
	adapterv1.EventExtPollVote:      {adapterv1.CapabilityExtPoll, ClassControl},
	adapterv1.EventExtPollClose:     {adapterv1.CapabilityExtPoll, ClassControl},
	adapterv1.EventExtCardCreate:    {adapterv1.CapabilityExtCard, ClassMessage},
	adapterv1.EventExtCardAnswer:    {adapterv1.CapabilityExtCard, ClassControl},
	adapterv1.EventExtCardClose:     {adapterv1.CapabilityExtCard, ClassControl},
}

// Lookup 返回已知事件类型的信息；未知类型（含自定义扩展）返回 false。
func Lookup(eventType string) (TypeInfo, bool) {
	info, ok := knownTypes[eventType]
	return info, ok
}

// CapabilityBatchSubmit 表示服务器支持 POST /_kizuna/v1/submit/batch（ADR-0017）。
// 它只描述边车之间的传输方式，与站点无关：边车始终声明，站点无需也不应在适配接口能力中声明。
const CapabilityBatchSubmit = "core.batch_submit"

// CapabilityTransferFollow 表示服务器能识别 kizuna.room.transfer 并改向新持有方提交（ADR-0016）。
// 它与站点无关；存在未声明它的参与服务器时，持有方不得移交房间。
const CapabilityTransferFollow = "core.transfer_follow"

// CapabilityBotGrants 表示服务器接受机器人的权限申请，并按授权执行它请求的功能（ADR-0019）。
// 执行、核对与授权页面都由边车完成，与站点无关：边车始终声明，站长不同意就什么也不能做。
const CapabilityBotGrants = "core.bot_grants"

// CapabilityBotGrantRelease 表示边车支持机器人主动交还所在站已取得的授权。
const CapabilityBotGrantRelease = "core.bot_grant_release"

// SidecarCapabilities 是只取决于边车版本、不与站点能力求交集的能力。
var SidecarCapabilities = []string{CapabilityBatchSubmit, CapabilityTransferFollow, CapabilityBotGrants, CapabilityBotGrantRelease}

// Implemented 是本版本边车已实现的全部标准能力；对外声明的能力是它与站点能力的交集。
var Implemented = []string{
	adapterv1.CapabilityCoreText,
	adapterv1.CapabilityCoreRoomTransfer,
	adapterv1.CapabilityCoreRoomContinuation,
	adapterv1.CapabilityCoreMedia,
	adapterv1.CapabilityCoreMediaFile,
	adapterv1.CapabilityCoreMediaVoice,
	adapterv1.CapabilityCoreReply,
	adapterv1.CapabilityCoreEdit,
	adapterv1.CapabilityCoreRedact,
	adapterv1.CapabilityCoreRead,
	adapterv1.CapabilityCoreEphemeral,
	adapterv1.CapabilityCoreDM,
	adapterv1.CapabilityCoreGovernance,
	adapterv1.CapabilityCoreRoomProfile,
	adapterv1.CapabilityCoreRoomAccess,
	adapterv1.CapabilityCoreBot,
	adapterv1.CapabilityCoreMention,
	adapterv1.CapabilityCoreDraft,
	adapterv1.CapabilityExtReaction,
	adapterv1.CapabilityExtSticker,
	adapterv1.CapabilityExtPat,
	adapterv1.CapabilityExtPoll,
	adapterv1.CapabilityExtForward,
	adapterv1.CapabilityExtThread,
	adapterv1.CapabilityExtPin,
	adapterv1.CapabilityExtDirectory,
	adapterv1.CapabilityExtBotCommands,
	adapterv1.CapabilityExtCard,
}
