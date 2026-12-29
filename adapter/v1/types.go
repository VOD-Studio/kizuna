package adapterv1

import (
	"encoding/json"
	"time"
)

// ErrorDetail 描述适配接口返回的标准错误明细。
type ErrorDetail struct {
	// Code 是机器可读的稳定错误码；必填，由响应方生成。
	Code ErrorCode `json:"code"`
	// Message 是面向排障的人类可读错误说明；必填，由响应方生成。
	Message string `json:"message"`
	// Retryable 指示调用方是否应按退避策略重试；必填，由响应方生成。
	Retryable bool `json:"retryable"`
}

// ErrorResponse 是所有非 2xx 适配接口响应的统一外层包装。
type ErrorResponse struct {
	// Error 包含具体的错误明细；必填，由响应方生成。
	Error ErrorDetail `json:"error"`
}

// CapabilitiesResponse 声明站点实现的适配接口版本、能力集与推送支持情况。
type CapabilitiesResponse struct {
	// AdapterVersion 是适配接口主版本号（固定为 "v1"）；必填，由站点返回。
	AdapterVersion string `json:"adapter_version"`
	// Capabilities 是站点已支持的联邦能力标识列表；必填（可为空切片），由站点返回。
	Capabilities []string `json:"capabilities"`
	// SupportsPush 表示站点是否额外实现了向边车主动推送事件；必填，由站点返回。
	SupportsPush bool `json:"supports_push"`
}

// OutboxEvent 表示站点在业务事务内写入发件箱的单条出站事件。
type OutboxEvent struct {
	// Cursor 是发件箱单调递增位置标识；必填，由站点在业务事务内分配且不可倒退。
	Cursor string `json:"cursor"`
	// EventID 是全局唯一的出站事件标识，供发件箱与推送两路去重；必填，由站点生成。
	EventID string `json:"event_id"`
	// EventType 是命名空间化事件类型（如 "kizuna.message.text"）；必填，由站点生成。
	EventType string `json:"event_type"`
	// LocalRoomID 是事件所属的站点本地房间 ID；必填，由站点生成。
	LocalRoomID string `json:"local_room_id"`
	// FederationRoomID 是房间绑定的联邦房间 ID（<ulid>@<creator_domain>）；可选，已绑定联邦时必填。
	FederationRoomID string `json:"federation_room_id,omitempty"`
	// ActorLocalUserID 是触发该事件的本地用户 ID；必填，由站点生成。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// TxnID 是发送方本地事务幂等键，用于提交去重与回声确认；可选，消息与邀请类事件必填。
	TxnID string `json:"txn_id,omitempty"`
	// OccurredAt 是事件发生的 RFC 3339 UTC 时间戳；必填，由站点生成。
	OccurredAt time.Time `json:"occurred_at"`
	// Payload 是随 EventType 变化的结构化 JSON 对象；必填，由站点生成。
	Payload json.RawMessage `json:"payload"`
	// FallbackText 是必填纯文本回退摘要，对端不识别事件类型时直接展示；必填，由站点生成。
	FallbackText string `json:"fallback_text"`
}

// OutboxResponse 是 GET /outbox 长轮询拉取的响应体。
type OutboxResponse struct {
	// Events 是按游标严格递增排序的事件列表；必填（无事件时须序列化为 []），由站点生成。
	Events []OutboxEvent `json:"events"`
	// NextCursor 是下次拉取应传入的 after 游标（无新事件时原样保持输入游标）；必填，由站点生成。
	NextCursor string `json:"next_cursor"`
	// HasMore 指示服务端在当前批次后是否仍有未拉取事件；必填，由站点生成。
	HasMore bool `json:"has_more"`
}

// PushEventsRequest 是站点可选推送路径（outboxEventPush）发往边车的请求体。
type PushEventsRequest struct {
	// Events 是与发件箱结构完全一致的出站事件批；必填且非空，由站点生成。
	Events []OutboxEvent `json:"events"`
}

// PushEventsResponse 是边车受理推送事件后的响应体。
type PushEventsResponse struct {
	// AcceptedIDs 是边车已受理并记录去重的 event_id 列表；必填，由边车生成。
	AcceptedIDs []string `json:"accepted_ids"`
}

// 站点身份徽标的上限（UTF-8 字节数或条数）；超出条数、空文案或超长项由边车丢弃。
const (
	// MaxProfileBadges 是单个用户资料最多携带的站点身份徽标数量。
	MaxProfileBadges = 4
	// MaxProfileBadgeLabelBytes 是单个站点身份徽标文案的最大 UTF-8 字节数。
	MaxProfileBadgeLabelBytes = 32
)

// ProfileBadgeTone 表示站点身份徽标的展示色调提示；缺省按 neutral 渲染。
type ProfileBadgeTone string

const (
	ProfileBadgeToneNeutral ProfileBadgeTone = "neutral"
	ProfileBadgeToneAccent  ProfileBadgeTone = "accent"
	ProfileBadgeToneWarning ProfileBadgeTone = "warning"
	ProfileBadgeToneDanger  ProfileBadgeTone = "danger"
)

// ProfileBadge 表示用户在其所属站点上的身份标签（文案由来源站点自定义）。
// 仅用于界面展示，严禁作为跨站鉴权或房间管理权限依据。
type ProfileBadge struct {
	// Label 是展示文案，纯文本；必填，1–32 UTF-8 字节，由来源站点提供。
	Label string `json:"label"`
	// Tone 是可选的展示色调提示（neutral/accent/warning/danger）；可选，缺省按 neutral 渲染。
	Tone ProfileBadgeTone `json:"tone,omitempty"`
}

// UpsertShadowUserRequest 是边车请求站点创建或更新远端影子用户的载荷。
type UpsertShadowUserRequest struct {
	// FederationID 是远端用户联邦地址（name@domain）；必填，由边车提供，站点必须持久化并按其幂等。
	FederationID string `json:"federation_id"`
	// DisplayName 是用户当前展示昵称；必填，由边车提供。
	DisplayName string `json:"display_name"`
	// AvatarURL 是经边车代理后的头像 URL；可选，由边车提供。
	AvatarURL string `json:"avatar_url,omitempty"`
	// AvatarMediaID 是远端头像的联邦媒体 ID（<id>@<origin_domain>），供站点通过内网 Bearer 鉴权持久代理拉取；可选，由边车提供。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Bio 是用户简介；可选，由边车提供。
	Bio string `json:"bio,omitempty"`
	// IsBot 指示该远端用户是否为机器人成员；可选，由边车提供。
	IsBot bool `json:"is_bot,omitempty"`
	// Badges 是该用户在来源站点上的展示身份标签；可选，最多 4 个，仅作界面展示。
	Badges []ProfileBadge `json:"badges,omitempty"`
}

// 机器人命令清单的上限（均为 UTF-8 字节数或条数）；超出名称与条数上限的项由边车丢弃，过长的说明与来源由边车截断。
const (
	// MaxBotCommands 是一次返回的命令条数上限。
	MaxBotCommands = 200
	// MaxBotCommandNameBytes 是命令名与每个别名的长度上限。
	MaxBotCommandNameBytes = 64
	// MaxBotCommandAliases 是单个命令的别名数量上限。
	MaxBotCommandAliases = 10
	// MaxBotCommandDescriptionBytes 是命令说明的长度上限。
	MaxBotCommandDescriptionBytes = 512
	// MaxBotCommandSourceBytes 是命令来源名称的长度上限。
	MaxBotCommandSourceBytes = 128
)

// BotCommand 描述机器人在房间里接受的一条文字命令，只供界面提示；用户仍以普通文本消息发送命令。
type BotCommand struct {
	// Name 是命令名，不含开头的 `/`；必填，1–64 字节，不得含空白字符或 `/`，由机器人所在站点提供。
	Name string `json:"name"`
	// Aliases 是效果相同的其他名称，约束与 Name 相同；可选，最多 10 个。
	Aliases []string `json:"aliases,omitempty"`
	// Description 是给用户看的用途说明，纯文本；可选，最多 512 字节。
	Description string `json:"description,omitempty"`
	// Source 是提供该命令的插件或模块名称，供界面注明来历；可选，最多 128 字节。
	Source string `json:"source,omitempty"`
	// RequiresMention 表示群房间里须同时提及机器人命令才生效；可选，私聊忽略此字段。
	RequiresMention bool `json:"requires_mention,omitempty"`
}

// BotCommandListResponse 是机器人命令清单查询的响应。
type BotCommandListResponse struct {
	// Items 是普通成员在该房间可用的命令，按站点希望的展示顺序排列；必填，没有命令时为空数组，最多 200 条。
	Items []BotCommand `json:"items"`
}

// ShadowUser 表示站点持久化的不可登录远端影子用户。
type ShadowUser struct {
	// LocalUserID 是站点分配的本地用户 ID；必填，对同一 FederationID 必须持久稳定。
	LocalUserID string `json:"local_user_id"`
	// FederationID 是远端用户联邦地址（name@domain）；必填，站点持久化保存。
	FederationID string `json:"federation_id"`
	// DisplayName 是当前展示昵称；必填，由站点返回。
	DisplayName string `json:"display_name"`
	// AvatarURL 是当前头像 URL；可选，匿名化后必须置空。
	AvatarURL string `json:"avatar_url,omitempty"`
	// AvatarMediaID 是当前头像的联邦媒体 ID；可选，匿名化后必须置空。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Bio 是当前简介；可选，由站点返回。
	Bio string `json:"bio,omitempty"`
	// IsBot 指示该影子用户是否为机器人成员；可选，由站点维护。
	IsBot bool `json:"is_bot,omitempty"`
	// Badges 是该影子用户在来源站点上的展示身份标签；可选，匿名化后必须清空。
	Badges []ProfileBadge `json:"badges,omitempty"`
	// CanLogin 表示是否允许登录；必填，影子用户必须恒为 false。
	CanLogin bool `json:"can_login"`
	// Anonymized 表示该影子用户是否已执行注销匿名化；必填，由站点维护。
	Anonymized bool `json:"anonymized"`
	// UpdatedAt 是最近一次更新的 RFC 3339 UTC 时间；必填，由站点维护。
	UpdatedAt time.Time `json:"updated_at"`
}

// ShadowUserListResponse 是分页查询影子用户映射的响应体（供边车重建映射）。
type ShadowUserListResponse struct {
	// Items 是本页影子用户记录；必填（空页为 []），由站点返回。
	Items []ShadowUser `json:"items"`
	// NextCursor 是下一页游标；必填（无下一页可为空串），由站点返回。
	NextCursor string `json:"next_cursor"`
	// HasMore 指示是否存在下一页；必填，由站点返回。
	HasMore bool `json:"has_more"`
}

// AnonymizeShadowUserRequest 是收到远端账号注销事件后匿名化影子用户的请求。
type AnonymizeShadowUserRequest struct {
	// EventFederationID 是 kizuna.user.deleted 事件的联邦 ID（幂等键）；必填，由边车提供。
	EventFederationID string `json:"event_federation_id"`
	// PlaceholderName 是匿名化后的展示名；可选，缺省由站点使用「已注销用户」。
	PlaceholderName string `json:"placeholder_name,omitempty"`
}

// RoomAccessPolicy 描述联邦群房间的准入策略全量快照。
type RoomAccessPolicy struct {
	// JoinRule 是入群规则（invite 默认 / knock / public）；必填，由持有方维护。
	JoinRule JoinRule `json:"join_rule"`
	// Listed 表示房间是否列入对白名单对端公开的房间目录；必填，由持有方维护。
	Listed bool `json:"listed"`
	// BotAdmission 表示房间是否允许机器人成员加入（默认 false）；必填，由持有方维护。
	BotAdmission bool `json:"bot_admission"`
}

// RoomPins 是房间置顶消息的全量快照，既是 kizuna.room.pins 的负载，也用于边车向站点同步置顶列表。
type RoomPins struct {
	// MessageIDs 是当前置顶消息的联邦 ID，按展示顺序排列、不重复、最多 100 条；必填，空列表表示没有置顶，由发起方提供、持有方校验。
	// 列表可能引用本站没有的消息（早于本站加入点），站点须原样保存并在展示时忽略。
	MessageIDs []string `json:"message_ids"`
}

// RoomProfileState 描述房间群资料全量快照（用于边车向站点同步房间状态）。
type RoomProfileState struct {
	// Name 是群名称；必填且非空，由边车提供。
	Name string `json:"name"`
	// Topic 是群简介；可选，由边车提供。
	Topic string `json:"topic,omitempty"`
	// AvatarURL 是经本机边车签名的群头像媒体代理访问地址；可选，由边车提供。
	AvatarURL string `json:"avatar_url,omitempty"`
	// AvatarMediaID 是群头像的联邦媒体 ID（<id>@<origin_domain>）；可选，由边车提供。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
}

// UpdateRoomStateRequest 是边车向站点推送房间状态全量快照（群资料、准入策略、置顶列表）的请求体。
// 站点须按快照类型单调比较 seq，重放旧事件绝不回滚新状态，且严禁回流发件箱。
type UpdateRoomStateRequest struct {
	// EventFederationID 是触发本次状态更新的事件联邦 ID（幂等键）；必填，由边车提供。
	EventFederationID string `json:"event_federation_id"`
	// Seq 是持有方分配的房间序号（>= 1）；必填，由边车提供。
	Seq int64 `json:"seq"`
	// ActorFederationID 是执行该变更的操作者联邦地址；必填，由边车提供。
	ActorFederationID string `json:"actor_federation_id"`
	// Profile 是本次变更的群资料全量快照；可选，仅 kizuna.room.update 时填充。
	Profile *RoomProfileState `json:"profile,omitempty"`
	// Access 是本次变更的准入策略全量快照；可选，仅 kizuna.room.access 时填充。
	Access *RoomAccessPolicy `json:"access,omitempty"`
	// Pins 是本次变更的置顶列表全量快照；可选，仅 kizuna.room.pins 时填充，站点以它整体替换原列表。
	Pins *RoomPins `json:"pins,omitempty"`
}

// UpsertMirrorRoomRequest 是边车请求站点幂等创建或更新本地镜像房间的载荷。
type UpsertMirrorRoomRequest struct {
	// FederationRoomID 是持有方分配的联邦房间 ID（<ulid>@<creator_domain>）；必填，站点必须持久化并按其幂等。
	FederationRoomID string `json:"federation_room_id"`
	// OwnerDomain 是房间持有方服务器域名；必填，由边车提供。
	OwnerDomain string `json:"owner_domain"`
	// Name 是房间显示名称；必填，由边车提供。
	Name string `json:"name"`
	// Kind 是房间类别（group 或 direct）；必填，由边车提供。
	Kind RoomKind `json:"kind"`
	// Topic 是群简介；可选，由边车提供。
	Topic string `json:"topic,omitempty"`
	// AvatarURL 是经边车代理后的群头像 URL；可选，由边车提供。
	AvatarURL string `json:"avatar_url,omitempty"`
	// AvatarMediaID 是群头像的联邦媒体 ID（<id>@<origin_domain>）；可选，由边车提供。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Access 是房间的当前准入策略快照；可选，由边车提供。
	Access *RoomAccessPolicy `json:"access,omitempty"`
	// PredecessorFederationRoomID 是该房间所续建的原房间 ID；可选，仅续建房间提供，站点据此展示与原房间的关联，不得据此授予权限。
	PredecessorFederationRoomID string `json:"predecessor_federation_room_id,omitempty"`
}

// MirrorRoom 表示站点持久化的本地镜像房间映射。
type MirrorRoom struct {
	// LocalRoomID 是站点分配的本地房间 ID；必填，对同一 FederationRoomID 必须持久稳定。
	LocalRoomID string `json:"local_room_id"`
	// FederationRoomID 是绑定的联邦房间 ID；必填，站点持久化保存。
	FederationRoomID string `json:"federation_room_id"`
	// OwnerDomain 是房间持有方域名；必填，由站点返回。
	OwnerDomain string `json:"owner_domain"`
	// Name 是房间显示名称；必填，由站点返回。
	Name string `json:"name"`
	// Kind 是房间类别（group 或 direct）；必填，由站点返回。
	Kind RoomKind `json:"kind"`
	// Topic 是群简介；可选，由站点返回。
	Topic string `json:"topic,omitempty"`
	// AvatarURL 是群头像代理 URL；可选，由站点返回。
	AvatarURL string `json:"avatar_url,omitempty"`
	// AvatarMediaID 是群头像的联邦媒体 ID；可选，由站点返回。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Access 是房间的当前准入策略快照；声明 core.room.access 或 ext.directory 的站点必须返回，缺省按仅邀请且不列入目录处理。
	Access *RoomAccessPolicy `json:"access,omitempty"`
	// ReadOnly 指示该镜像房间是否因退出联邦已转为只读归档；必填，由站点维护。
	ReadOnly bool `json:"read_only"`
	// UpdatedAt 是最近更新时间（RFC 3339 UTC）；必填，由站点维护。
	UpdatedAt time.Time `json:"updated_at"`
}

// MirrorRoomListResponse 是分页查询镜像房间映射的响应体（供边车重建映射）。
type MirrorRoomListResponse struct {
	// Items 是本页镜像房间列表；必填（空页为 []），由站点返回。
	Items []MirrorRoom `json:"items"`
	// NextCursor 是下一页游标；必填，由站点返回。
	NextCursor string `json:"next_cursor"`
	// HasMore 指示是否存在下一页；必填，由站点返回。
	HasMore bool `json:"has_more"`
}

// Mentions 描述消息中的结构化提及目标（不依赖正文偏移，ADR-0010）。
type Mentions struct {
	// Users 是被提及用户的联邦地址列表（name@domain）；可选，由发送方提供。
	Users []string `json:"users,omitempty"`
	// Room 表示是否 @全体成员；仅房间管理员或群主允许置为 true，由持有方校验。
	Room bool `json:"room,omitempty"`
}

// ResolvedMentionUser 表示接收方边车解析为本地用户或影子用户后的单个提及目标。
type ResolvedMentionUser struct {
	// FederationID 是被提及用户的联邦地址；必填，由边车提供。
	FederationID string `json:"federation_id"`
	// LocalUserID 是被提及用户在接收方站点的本地用户 ID（本地用户或影子用户）；必填，由边车解析。
	LocalUserID string `json:"local_user_id"`
	// IsShadow 表示该目标在接收方站点是否为影子用户；必填，由边车提供。
	IsShadow bool `json:"is_shadow"`
}

// ResolvedMentions 是接收方边车解析后交给站点的提及信息；编辑消息时额外区分新增被提及者。
type ResolvedMentions struct {
	// Users 是当前版本消息的全部已解析被提及成员；可选，由边车提供。
	Users []ResolvedMentionUser `json:"users,omitempty"`
	// Room 表示当前版本消息是否包含 @全体；可选，由边车提供。
	Room bool `json:"room,omitempty"`
	// AddedUsers 是相较于上一版本新增的被提及成员（首次发送时与 Users 一致）；可选，由边车计算。
	AddedUsers []ResolvedMentionUser `json:"added_users,omitempty"`
	// AddedRoom 表示本次编辑是否新触发了 @全体（首次发送时与 Room 一致）；可选，由边车计算。
	AddedRoom bool `json:"added_room,omitempty"`
}

// ForwardedInfo 描述消息转发来源摘要；严禁包含原发送者的联邦地址（ADR-0013）。
type ForwardedInfo struct {
	// OriginalSenderName 是原消息发送者的展示昵称（不得包含联邦地址）；必填，由转发方提供。
	OriginalSenderName string `json:"original_sender_name"`
	// OriginalSentAt 是原消息的发送时间（RFC 3339 UTC）；必填，由转发方提供。
	OriginalSentAt time.Time `json:"original_sent_at"`
}

// WriteMessageRequest 是边车以影子用户身份向房间代写消息的请求。
type WriteMessageRequest struct {
	// FederationID 是全局唯一联邦消息 ID（<ulid>@<origin_domain>）；必填，由边车提供，站点必须持久化并按其幂等。
	FederationID string `json:"federation_id"`
	// Seq 是持有方分配的房间序号（>= 1）；必填，由边车提供。
	Seq int64 `json:"seq"`
	// SenderFederationID 是发送者影子用户的联邦地址（name@domain）；必填，由边车提供。
	// kizuna.ext.card.create 由房间持有方生成，发送者可能是本站自己的机器人，此时为本站用户的联邦地址。
	SenderFederationID string `json:"sender_federation_id"`
	// EventType 是命名空间化事件类型；必填，由边车提供。
	EventType string `json:"event_type"`
	// Content 是消息负载 JSON 对象；必填，由边车提供。
	Content json.RawMessage `json:"content"`
	// FallbackText 是必填纯文本回退摘要，站点不识别 EventType 时展示；必填，由边车提供。
	FallbackText string `json:"fallback_text"`
	// ReplyToFederationID 是被引用消息的联邦 ID；可选，由边车提供。
	ReplyToFederationID string `json:"reply_to_federation_id,omitempty"`
	// ThreadRootFederationID 是所属话题线程的根消息联邦 ID；可选，启用 ext.thread 时由边车提供。
	ThreadRootFederationID string `json:"thread_root_federation_id,omitempty"`
	// TxnID 是发送方原始事务 ID；可选，用于以最终消息取代同发送者的流式草稿（ADR-0010）。
	TxnID string `json:"txn_id,omitempty"`
	// ResolvedMentions 是经接收方边车解析为本地/影子用户 ID 后的结构化提及；可选，启用 core.mention 时由边车提供。
	ResolvedMentions *ResolvedMentions `json:"resolved_mentions,omitempty"`
	// OriginTS 是事件产生时的 UTC 毫秒时间戳；必填，由边车提供。
	OriginTS int64 `json:"origin_ts"`
}

// AckMessageRequest 是回声确认请求，用于将本地待确认消息凭 txn_id 落定。
type AckMessageRequest struct {
	// TxnID 是发送方站点在写本地待确认消息时生成的事务幂等键；必填，由边车回传。
	TxnID string `json:"txn_id"`
	// FederationID 是持有方确认后落定的联邦消息 ID；必填，站点必须持久化。
	FederationID string `json:"federation_id"`
	// Seq 是持有方分配的房间序号（>= 1）；必填，由边车提供。
	Seq int64 `json:"seq"`
}

// RejectMessageRequest 是边车将持有方永久性拒绝提交（如内容超限）的结果回传给发送方站点的请求体（ADR-0011）。
type RejectMessageRequest struct {
	// TxnID 是被拒绝的本地待确认消息事务幂等键；必填，由边车回传。
	TxnID string `json:"txn_id"`
	// EventFederationID 是被拒绝事件的联邦 ID；可选，由边车提供。
	EventFederationID string `json:"event_federation_id,omitempty"`
	// Code 是持有方返回的机器可读错误码（如 CONTENT_TOO_LARGE、PERMISSION_DENIED）；必填，由边车提供。
	Code string `json:"code"`
	// Message 是面向排障与展示的拒绝原因说明；必填，由边车提供。
	Message string `json:"message"`
}

// MessageRecord 表示站点已持久化的联邦消息映射记录。
type MessageRecord struct {
	// LocalMessageID 是站点本地消息 ID；必填，对同一 FederationID 必须幂等稳定。
	LocalMessageID string `json:"local_message_id"`
	// LocalRoomID 是所属本地房间 ID；必填，由站点返回。
	LocalRoomID string `json:"local_room_id"`
	// FederationID 是持久化保存的联邦消息 ID；必填，由站点返回。
	FederationID string `json:"federation_id"`
	// Seq 是持有方分配的房间序号；必填，由站点返回。
	Seq int64 `json:"seq"`
	// SenderLocalUserID 是发送者的本地用户 ID（本地用户或影子用户）；必填，由站点返回。
	SenderLocalUserID string `json:"sender_local_user_id"`
	// SenderFederationID 是发送者的联邦地址；可选，影子用户发言必填。
	SenderFederationID string `json:"sender_federation_id,omitempty"`
	// EventType 是消息的事件类型；必填，由站点返回。
	EventType string `json:"event_type"`
	// Content 是当前消息负载对象（撤回后为空对象 {}）；必填，由站点返回。
	Content json.RawMessage `json:"content"`
	// FallbackText 是当前回退文本（撤回后为空串）；必填，由站点返回。
	FallbackText string `json:"fallback_text"`
	// ReplyToFederationID 是被引用消息的联邦 ID；可选，由站点返回。
	ReplyToFederationID string `json:"reply_to_federation_id,omitempty"`
	// ThreadRootFederationID 是所属话题线程的根消息联邦 ID；可选，由站点返回。
	ThreadRootFederationID string `json:"thread_root_federation_id,omitempty"`
	// TxnID 是回声确认关联的本地事务 ID；可选，本地发出的消息落定后保留。
	TxnID string `json:"txn_id,omitempty"`
	// Edited 表示消息是否已执行过编辑；必填，由站点维护。
	Edited bool `json:"edited"`
	// Redacted 表示消息是否已执行撤回；必填，由站点维护。
	Redacted bool `json:"redacted"`
	// CreatedAt 是消息落盘时间（RFC 3339 UTC）；必填，由站点维护。
	CreatedAt time.Time `json:"created_at"`
}

// MessageListResponse 是房间联邦消息映射分页列表的响应体。
type MessageListResponse struct {
	// Items 是本页消息映射列表；必填（空页为 []），由站点返回。
	Items []MessageRecord `json:"items"`
	// NextCursor 是下一页游标；必填，由站点返回。
	NextCursor string `json:"next_cursor"`
	// HasMore 指示是否存在下一页；必填，由站点返回。
	HasMore bool `json:"has_more"`
}

// EditMessageRequest 是代写编辑消息的请求体。
type EditMessageRequest struct {
	// EditFederationID 是本次编辑事件的联邦 ID（幂等键）；必填，由边车提供。
	EditFederationID string `json:"edit_federation_id"`
	// SenderFederationID 是执行编辑的用户联邦地址；必填，由边车提供。
	SenderFederationID string `json:"sender_federation_id"`
	// Seq 是持有方分配的编辑事件序号（>= 1）；必填，由边车提供。
	Seq int64 `json:"seq"`
	// Content 是编辑后的新消息内容对象；必填，由边车提供。
	Content json.RawMessage `json:"content"`
	// FallbackText 是编辑后的新回退文本；必填，由边车提供。
	FallbackText string `json:"fallback_text"`
	// ResolvedMentions 是编辑后的已解析提及与相较旧版新增的被提及者；可选，启用 core.mention 时由边车提供。
	ResolvedMentions *ResolvedMentions `json:"resolved_mentions,omitempty"`
}

// RedactMessageRequest 是代写撤回消息的请求体。
type RedactMessageRequest struct {
	// RedactFederationID 是本次撤回事件的联邦 ID（幂等键）；必填，由边车提供。
	RedactFederationID string `json:"redact_federation_id"`
	// SenderFederationID 是发起撤回的用户联邦地址；必填，由边车提供。
	SenderFederationID string `json:"sender_federation_id"`
	// Seq 是持有方分配的撤回事件序号（>= 1）；必填，由边车提供。
	Seq int64 `json:"seq"`
	// Reason 是可选撤回原因说明；可选，由边车提供。
	Reason string `json:"reason,omitempty"`
}

// ReactionMedia 描述自定义图片表情反应关联的媒体附件元数据，复用边车媒体代理。
type ReactionMedia struct {
	// MediaID 是媒体标识（本地站点媒体 ID 或 <id>@<origin_domain> 联邦媒体 ID）；必填，由发送方提供。
	MediaID string `json:"media_id"`
	// URL 是经接收方边车签名的本地媒体代理访问地址；可选，出站时清除，入站时由接收方边车填充。
	URL string `json:"url,omitempty"`
	// MimeType 是表情图片 MIME 类型（如 image/webp、image/png）；必填，由发送方提供。
	MimeType string `json:"mime_type"`
	// Width 是表情图片像素宽度；可选，由发送方提供。
	Width int64 `json:"width,omitempty"`
	// Height 是表情图片像素高度；可选，由发送方提供。
	Height int64 `json:"height,omitempty"`
	// Alt 是表情图片的替代文本说明；可选，由发送方提供。
	Alt string `json:"alt,omitempty"`
}

// SetReactionRequest 是代写消息表情反应添加或移除的请求体。
type SetReactionRequest struct {
	// EventFederationID 是本次反应事件的联邦 ID（幂等键）；必填，由边车提供。
	EventFederationID string `json:"event_federation_id"`
	// SenderFederationID 是操作用户的联邦地址；必填，由边车提供。
	SenderFederationID string `json:"sender_federation_id"`
	// Emoji 是表情符号或规范短码（聚合与移除的规范键）；必填，由边车提供。
	Emoji string `json:"emoji"`
	// Action 指定添加（add）或移除（remove）；必填，由边车提供。
	Action ReactionAction `json:"action"`
	// Seq 是持有方分配的房间序号（>= 1）；必填，由边车提供。
	Seq int64 `json:"seq"`
	// Media 是自定义图片表情的可选媒体元数据（由接收方边车填充签名代理 URL）；可选，普通 Unicode 表情或 remove 可省略。
	Media *ReactionMedia `json:"media,omitempty"`
}

// ReactionRecord 表示消息表情反应执行后的当前状态。
type ReactionRecord struct {
	// MessageFederationID 是目标联邦消息 ID；必填，由站点返回。
	MessageFederationID string `json:"message_federation_id"`
	// SenderFederationID 是操作用户的联邦地址；必填，由站点返回。
	SenderFederationID string `json:"sender_federation_id"`
	// Emoji 是表情符号或规范短码；必填，由站点返回。
	Emoji string `json:"emoji"`
	// Active 表示执行后该反应是否处于激活状态；必填，由站点返回。
	Active bool `json:"active"`
	// Media 是自定义图片表情关联的媒体元数据；可选，普通表情或未持久化图片元数据时省略。
	Media *ReactionMedia `json:"media,omitempty"`
}

// MemberChangeRequest 是代写成员加入、离开、踢出、禁言或角色变更的请求体。
type MemberChangeRequest struct {
	// EventFederationID 是本次成员事件的联邦 ID（幂等键）；必填，由边车提供。
	EventFederationID string `json:"event_federation_id"`
	// Action 指定变更动作（join/leave/kick/mute/unmute/role）；必填，由边车提供。
	Action MemberChangeAction `json:"action"`
	// ActorFederationID 是执行该变更的操作者联邦地址；必填，由边车提供。
	ActorFederationID string `json:"actor_federation_id"`
	// Role 是加入或调整角色时的目标角色；可选，由边车提供。
	Role MemberRole `json:"role,omitempty"`
	// MutedUntil 是禁言截止的 RFC 3339 UTC 时间；可选，永久禁言或解除禁言时为 nil。
	MutedUntil *time.Time `json:"muted_until,omitempty"`
	// Reason 是踢出或禁言的原因说明；可选，由边车提供。
	Reason string `json:"reason,omitempty"`
	// IsBot 指示目标成员是否为机器人成员；可选，由边车提供。
	IsBot bool `json:"is_bot,omitempty"`
	// Seq 是持有方分配的房间序号（>= 1）；必填，由边车提供。
	Seq int64 `json:"seq"`
}

// RoomMember 表示房间内单个成员（本地用户或影子用户）的状态。
type RoomMember struct {
	// LocalUserID 是成员的本地用户 ID；必填，由站点返回。
	LocalUserID string `json:"local_user_id"`
	// FederationID 是远端影子用户的联邦地址（name@domain）；可选，影子用户必填。
	FederationID string `json:"federation_id,omitempty"`
	// IsShadow 指示该成员是否为影子用户；必填，由站点返回。
	IsShadow bool `json:"is_shadow"`
	// IsBot 指示该成员是否为机器人成员；可选，由站点返回。
	IsBot bool `json:"is_bot,omitempty"`
	// Role 是成员在房间内的当前角色；必填，由站点返回。
	Role MemberRole `json:"role"`
	// Active 指示成员当前是否仍在房间内；必填，由站点返回。
	Active bool `json:"active"`
	// Muted 指示成员当前是否被禁言；必填，由站点返回。
	Muted bool `json:"muted"`
	// MutedUntil 是禁言截止时间（RFC 3339 UTC）；可选，未设置期限或未禁言时为 nil。
	MutedUntil *time.Time `json:"muted_until,omitempty"`
}

// RoomMemberListResponse 是查询房间成员列表的响应体。
type RoomMemberListResponse struct {
	// Items 是房间成员列表；必填（空时为 []），由站点返回。
	Items []RoomMember `json:"items"`
}

// UpdateReadReceiptRequest 是同步远端成员已读水位的请求体。
type UpdateReadReceiptRequest struct {
	// FederationUserID 是远端用户的联邦地址；必填，由边车提供。
	FederationUserID string `json:"federation_user_id"`
	// LastReadSeq 是远端用户的已读房间序号水位（>= 1）；必填，由边车提供。
	LastReadSeq int64 `json:"last_read_seq"`
	// LastReadFederationID 是对应的最后一条已读消息联邦 ID；可选，由边车提供。
	LastReadFederationID string `json:"last_read_federation_id,omitempty"`
}

// ReadReceipt 表示房间内某远端成员的当前已读水位。
type ReadReceipt struct {
	// LocalRoomID 是本地房间 ID；必填，由站点返回。
	LocalRoomID string `json:"local_room_id"`
	// FederationUserID 是远端用户联邦地址；必填，由站点返回。
	FederationUserID string `json:"federation_user_id"`
	// LastReadSeq 是单调递增的已读房间序号；必填，由站点返回。
	LastReadSeq int64 `json:"last_read_seq"`
	// UpdatedAt 是水位更新时间（RFC 3339 UTC）；必填，由站点维护。
	UpdatedAt time.Time `json:"updated_at"`
}

// EphemeralEventRequest 是向站点推送瞬态事件（正在输入、在线状态或流式草稿）的请求体。
type EphemeralEventRequest struct {
	// Kind 指定瞬态事件类别（typing、presence 或 draft）；必填，由边车提供。
	Kind EphemeralKind `json:"kind"`
	// SenderFederationID 是事件来源远端用户地址；必填，由边车提供。
	SenderFederationID string `json:"sender_federation_id"`
	// Active 表示是否正在输入、是否在线或草稿是否活跃；必填，由边车提供。
	Active bool `json:"active"`
	// TTLMS 是瞬态状态建议有效期（单位：毫秒，> 0）；可选，由边车提供。
	TTLMS int64 `json:"ttl_ms,omitempty"`
	// TxnID 是流式草稿关联的事务 ID（用于与最终消息关联替换）；可选，仅 kind=draft 时必填。
	TxnID string `json:"txn_id,omitempty"`
	// Rev 是流式草稿按 txn_id 单调递增的修订号（>= 1）；可选，仅 kind=draft 时必填。
	Rev int64 `json:"rev,omitempty"`
	// Body 是流式草稿当前的累计全文；可选，仅 kind=draft 使用。
	Body string `json:"body,omitempty"`
	// Cancelled 表示发送方显式取消并清除该流式草稿；可选，仅 kind=draft 使用。
	Cancelled bool `json:"cancelled,omitempty"`
}

// UserPrivacySettings 表示本地用户的联邦隐私偏好设置。
type UserPrivacySettings struct {
	// AllowFederatedDM 表示是否允许同联邦房间的外站用户发起私聊（默认 true）；必填，由站点维护。
	AllowFederatedDM bool `json:"allow_federated_dm"`
	// ShareReadReceipts 表示是否允许跨站外发已读水位；必填，由站点维护。
	ShareReadReceipts bool `json:"share_read_receipts"`
	// SharePresence 表示是否允许跨站外发在线状态；必填，由站点维护。
	SharePresence bool `json:"share_presence"`
}

// LocalUser 表示站点查询接口返回的本地用户资料与隐私设置。
type LocalUser struct {
	// LocalUserID 是站点本地用户 ID；必填，由站点返回。
	LocalUserID string `json:"local_user_id"`
	// DisplayName 是展示昵称；必填，由站点返回。
	DisplayName string `json:"display_name"`
	// AvatarURL 是头像 URL；可选，由站点返回。
	AvatarURL string `json:"avatar_url,omitempty"`
	// AvatarMediaID 是站点托管的本地头像媒体 ID，供边车经媒体代理对外提供；可选，由站点返回。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Bio 是用户简介；可选，由站点返回。
	Bio string `json:"bio,omitempty"`
	// IsShadow 指示该用户是否为影子用户；必填，由站点返回。
	IsShadow bool `json:"is_shadow"`
	// IsBot 指示该用户是否为机器人成员；可选，由站点返回。
	IsBot bool `json:"is_bot,omitempty"`
	// Badges 是该用户在本站上的展示身份标签（如站长、管理员、版主等，文案由站点自定义）；可选，最多 4 个，仅作界面展示。
	Badges []ProfileBadge `json:"badges,omitempty"`
	// CanLogin 指示该用户是否允许登录；必填，当 IsShadow 为 true 时必须恒为 false。
	CanLogin bool `json:"can_login"`
	// IsSiteAdmin 指示该用户是否为站长，可以同意其他站点机器人的权限申请（ADR-0019）；可选，启用 ext.card 的站点须据实返回。
	IsSiteAdmin bool `json:"is_site_admin,omitempty"`
	// FederationID 是影子用户绑定的远端联邦地址；可选，影子用户必填。
	FederationID string `json:"federation_id,omitempty"`
	// Privacy 是用户的联邦隐私开关；必填，由站点返回。
	Privacy UserPrivacySettings `json:"privacy"`
}

// Room 表示站点本地房间的元信息与联邦状态。
type Room struct {
	// LocalRoomID 是站点本地房间 ID；必填，由站点返回。
	LocalRoomID string `json:"local_room_id"`
	// Name 是房间名称；必填，由站点返回。
	Name string `json:"name"`
	// Kind 是房间类别（group 或 direct）；必填，由站点返回。
	Kind RoomKind `json:"kind"`
	// Topic 是群简介；可选，由站点返回。
	Topic string `json:"topic,omitempty"`
	// AvatarURL 是群头像访问 URL；可选，由站点返回。
	AvatarURL string `json:"avatar_url,omitempty"`
	// AvatarMediaID 是站点托管的群头像媒体 ID（本地或联邦格式）；可选，由站点返回。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Access 是房间的当前准入策略快照；声明 core.room.access 或 ext.directory 的站点必须返回，缺省按仅邀请且不列入目录处理。
	Access *RoomAccessPolicy `json:"access,omitempty"`
	// Pins 是房间的当前置顶列表；可选，声明 ext.pin 且收到过置顶快照的站点返回。
	Pins *RoomPins `json:"pins,omitempty"`
	// Federated 表示房间当前是否开启联邦；必填，由站点返回。
	Federated bool `json:"federated"`
	// FederationRoomID 是绑定的联邦房间 ID；可选，开启联邦或历史归档房间必填。
	FederationRoomID string `json:"federation_room_id,omitempty"`
	// Role 表示本站在该房间中的联邦角色（none/owner/mirror）；必填，由站点返回。
	Role FederationRole `json:"role"`
	// OwnerDomain 是持有方服务器域名；可选，开启联邦时必填。
	OwnerDomain string `json:"owner_domain,omitempty"`
	// ReadOnly 指示退出联邦后的镜像房间是否处于只读归档状态；必填，由站点维护。
	ReadOnly bool `json:"read_only"`
	// PredecessorFederationRoomID 是本房间所续建的原房间 ID；可选，仅续建房间返回，供界面展示关联。
	PredecessorFederationRoomID string `json:"predecessor_federation_room_id,omitempty"`
	// SuccessorFederationRoomID 是取代本房间的续建房间 ID；可选，仅已归档且有续建房间时返回，供界面引导用户前往。
	SuccessorFederationRoomID string `json:"successor_federation_room_id,omitempty"`
}

// RoomListResponse 是分页查询已绑定联邦房间映射的响应体（供边车重建持有方与镜像方映射）。
type RoomListResponse struct {
	// Items 是本页联邦房间记录；必填（空页为 []），由站点返回。
	Items []Room `json:"items"`
	// NextCursor 是下一页游标；必填，由站点返回。
	NextCursor string `json:"next_cursor"`
	// HasMore 指示是否存在下一页；必填，由站点返回。
	HasMore bool `json:"has_more"`
}

// EnableFederationRequest 是为本地房间开启或更新联邦配置的请求体。
type EnableFederationRequest struct {
	// ActorLocalUserID 是发起操作的本地用户 ID；必填，不得为影子用户。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// FederationRoomID 是绑定给该房间的联邦房间 ID（<ulid>@<creator_domain>）；必填，由边车提供。
	FederationRoomID string `json:"federation_room_id"`
	// Role 是本站在该房间中的联邦角色（owner 或 mirror）；必填，由边车提供。
	Role FederationRole `json:"role"`
	// OwnerDomain 是持有方服务器域名；必填，由边车提供。
	OwnerDomain string `json:"owner_domain"`
}

// ContinueRoomRequest 是 POST /rooms/{room_id}/continuation 的请求体：由本站续建持有方已失联的镜像房间（ADR-0016）。
type ContinueRoomRequest struct {
	// ActorLocalUserID 是发起续建的本地用户 ID；必填，不得为影子用户，须为原房间的活跃成员，在新房间中成为群主。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// FederationRoomID 是新房间的联邦房间 ID（<ulid>@<本站域名>）；必填，由边车生成，站点按其幂等。
	FederationRoomID string `json:"federation_room_id"`
	// OwnerDomain 是新房间的持有方域名，即本站域名；必填，由边车提供。
	OwnerDomain string `json:"owner_domain"`
}

// SetRoomSuccessorRequest 是 PUT /rooms/{room_id}/successor 的请求体：把房间归档并指向续建房间（ADR-0016）。
type SetRoomSuccessorRequest struct {
	// SuccessorFederationRoomID 是续建房间的联邦房间 ID；必填，站点必须持久化。
	SuccessorFederationRoomID string `json:"successor_federation_room_id"`
	// SuccessorOwnerDomain 是续建房间的持有方域名；必填，用于提示用户房间现由哪个站点持有。
	SuccessorOwnerDomain string `json:"successor_owner_domain"`
	// Reason 是归档说明；可选，由发起操作的管理员填写。
	Reason string `json:"reason,omitempty"`
}

// InviteRemoteUserRequest 是邀请远端用户加入联邦房间的请求体。
type InviteRemoteUserRequest struct {
	// ActorLocalUserID 是发起邀请的本地用户 ID；必填，不得为影子用户。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// TargetFederationID 是被邀请远端用户的联邦地址（name@domain）；必填，由调用方提供。
	TargetFederationID string `json:"target_federation_id"`
	// TxnID 是本次邀请的事务幂等键；必填，由调用方提供。
	TxnID string `json:"txn_id"`
}

// InvitationRecord 表示已受理的远端邀请记录。
type InvitationRecord struct {
	// InvitationID 是站点分配的邀请记录 ID；必填，按 TxnID 幂等稳定。
	InvitationID string `json:"invitation_id"`
	// LocalRoomID 是本地房间 ID；必填，由站点返回。
	LocalRoomID string `json:"local_room_id"`
	// FederationRoomID 是联邦房间 ID；必填，由站点返回。
	FederationRoomID string `json:"federation_room_id"`
	// TargetFederationID 是被邀请的远端用户地址；必填，由站点返回。
	TargetFederationID string `json:"target_federation_id"`
	// TxnID 是关联的事务幂等键；必填，由站点返回。
	TxnID string `json:"txn_id"`
	// CreatedAt 是邀请创建时间（RFC 3339 UTC）；必填，由站点维护。
	CreatedAt time.Time `json:"created_at"`
}

// OpenDirectMessageRequest 是发起跨站私聊的请求体。
type OpenDirectMessageRequest struct {
	// InitiatorLocalUserID 是发起私聊的本地用户 ID；必填，不得为影子用户。
	InitiatorLocalUserID string `json:"initiator_local_user_id"`
	// TargetFederationID 是对端用户的联邦地址（name@domain）；必填，由调用方提供。
	TargetFederationID string `json:"target_federation_id"`
	// FederationRoomID 是发起方分配的私聊联邦房间 ID；必填，由调用方提供。
	FederationRoomID string `json:"federation_room_id"`
	// TxnID 是本次发起的事务幂等键；必填，由调用方提供。
	TxnID string `json:"txn_id"`
}

// TextMessageContent 是 kizuna.message.text 的负载：发件箱 payload、WriteMessageRequest.content
// 与 MessageRecord.content 使用同一结构。
type TextMessageContent struct {
	// Body 是消息纯文本；必填且非空，由发送方生成。
	Body string `json:"body"`
	// ReplyTo 是被引用消息的联邦 ID；可选，使用 core.reply 能力时填写。
	ReplyTo string `json:"reply_to,omitempty"`
	// ThreadRoot 是所属话题线程的根消息联邦 ID；可选，使用 ext.thread 能力时填写。
	ThreadRoot string `json:"thread_root,omitempty"`
	// Mentions 是结构化提及列表；可选，使用 core.mention 能力时填写。
	Mentions *Mentions `json:"mentions,omitempty"`
	// Forwarded 是转发来源摘要（不含联邦地址）；可选，使用 ext.forward 能力时填写。
	Forwarded *ForwardedInfo `json:"forwarded,omitempty"`
}

// RoomFederatedPayload 是 kizuna.room.federated 发件箱事件的 payload。
type RoomFederatedPayload struct {
	// FederationRoomID 是房间绑定的联邦房间 ID（<ulid>@<creator_domain>）；必填，取自开启联邦时边车提供的值。
	FederationRoomID string `json:"federation_room_id"`
	// Role 是本站在该房间中的联邦角色（owner 或 mirror）；必填。
	Role FederationRole `json:"role"`
	// OwnerDomain 是持有方服务器域名；必填。
	OwnerDomain string `json:"owner_domain"`
}

// RoomUnfederatedPayload 是 kizuna.room.unfederate 发件箱事件的 payload。
type RoomUnfederatedPayload struct {
	// FederationRoomID 是退出联邦的房间所绑定的联邦房间 ID；必填。
	FederationRoomID string `json:"federation_room_id"`
}

// RoomTransferPayload 是 kizuna.room.transfer 发件箱事件的 payload，由持有方站点的群主或管理员发起归属移交时写入。
type RoomTransferPayload struct {
	// TargetFederationID 是接任群主的远端用户联邦地址；必填，须为房间的活跃成员，其所在服务器成为新持有方。
	TargetFederationID string `json:"target_federation_id"`
}

// RoomTombstonePayload 是 kizuna.room.tombstone 发件箱事件的 payload，由持有方站点的群主或管理员归档房间时写入。
type RoomTombstonePayload struct {
	// SuccessorFederationRoomID 是续建房间的联邦房间 ID；必填。
	SuccessorFederationRoomID string `json:"successor_federation_room_id"`
	// SuccessorOwnerDomain 是续建房间的当前持有方域名；可选，省略时取续建房间 ID 的域名。
	SuccessorOwnerDomain string `json:"successor_owner_domain,omitempty"`
	// Reason 是给各参与站点用户看的归档说明；可选，最多 1024 字节。
	Reason string `json:"reason,omitempty"`
}

// RoomInvitePayload 是 kizuna.room.invite 发件箱事件的 payload，由站点受理邀请时写入。
type RoomInvitePayload struct {
	// InvitationID 是站点分配的邀请记录 ID；必填，与 InvitationRecord.InvitationID 一致。
	InvitationID string `json:"invitation_id"`
	// TargetFederationID 是被邀请用户的联邦地址（name@domain）；必填。
	TargetFederationID string `json:"target_federation_id"`
}

// MemberChangePayload 是 kizuna.member.join 与 kizuna.member.leave 发件箱事件的 payload，
// 描述联邦房间内本地用户的成员变更；操作者由 OutboxEvent.ActorLocalUserID 给出。
type MemberChangePayload struct {
	// TargetLocalUserID 是发生变更的本地用户 ID；必填，不得为影子用户。
	TargetLocalUserID string `json:"target_local_user_id"`
	// Role 是加入时的目标角色；可选，缺省为 member，仅 kizuna.member.join 使用。
	Role MemberRole `json:"role,omitempty"`
}

// MediaThumbnail 描述视频封面或文件预览引用的独立缩略图媒体元数据（ADR-0012）。
type MediaThumbnail struct {
	// MediaID 是缩略图媒体标识（本地站点媒体 ID 或 <id>@<origin_domain> 联邦媒体 ID）；必填，由发送方提供。
	MediaID string `json:"media_id"`
	// URL 是经接收方边车签名的本地媒体代理访问地址；可选，出站时清除，入站时由接收方边车填充。
	URL string `json:"url,omitempty"`
	// MimeType 是缩略图 MIME 类型（如 image/jpeg、image/webp）；必填，由发送方提供。
	MimeType string `json:"mime_type"`
	// Size 是缩略图字节大小；可选（> 0），由发送方提供。
	Size int64 `json:"size,omitempty"`
	// Width 是缩略图像素宽度；可选，由发送方提供。
	Width int64 `json:"width,omitempty"`
	// Height 是缩略图像素高度；可选，由发送方提供。
	Height int64 `json:"height,omitempty"`
	// SHA256 是缩略图原始字节的 64 位小写十六进制 SHA-256 摘要；可选，由发送方提供。
	SHA256 string `json:"sha256,omitempty"`
}

// MediaItem 描述消息或贴纸中的单个媒体附件元数据。
type MediaItem struct {
	// MediaID 是媒体标识（本地站点媒体 ID 或 <id>@<origin_domain> 联邦媒体 ID）；必填，由发送方生成。
	MediaID string `json:"media_id"`
	// URL 是经接收方边车签名的本地媒体代理访问地址；可选，由接收方边车填充，被拒收占位时置空。
	URL string `json:"url,omitempty"`
	// Kind 是媒体条目类型（image/video/audio/voice/file）；可选，缺省按 mime_type 推断（ADR-0012）。
	Kind MediaKind `json:"kind,omitempty"`
	// Name 是文件原始名称（如 report.pdf、voice.ogg）；可选，由发送方提供。
	Name string `json:"name,omitempty"`
	// MimeType 是媒体 MIME 类型（如 image/png、audio/ogg、application/pdf）；必填，由发送方提供。
	MimeType string `json:"mime_type"`
	// Size 是媒体字节大小；必填（>= 1），由发送方提供。
	Size int64 `json:"size"`
	// Width 是图片或视频像素宽度；可选，由发送方提供。
	Width int64 `json:"width,omitempty"`
	// Height 是图片或视频像素高度；可选，由发送方提供。
	Height int64 `json:"height,omitempty"`
	// DurationMS 是语音、音频或视频时长（单位：毫秒）；可选，由发送方提供。
	DurationMS int64 `json:"duration_ms,omitempty"`
	// Waveform 是语音波形振幅采样数组（使用指针以保持 MediaItem 可比较性）；可选，由发送方提供。
	Waveform *[]int64 `json:"waveform,omitempty"`
	// SHA256 是媒体原始字节的 64 位小写十六进制 SHA-256 摘要；可选，由发送方提供，接收方边车落盘校验（ADR-0012）。
	SHA256 string `json:"sha256,omitempty"`
	// Thumbnail 是视频封面或文件预览引用的独立缩略图；可选，由发送方提供（ADR-0012）。
	Thumbnail *MediaThumbnail `json:"thumbnail,omitempty"`
	// Alt 是媒体替代文本说明；可选，由发送方提供。
	Alt string `json:"alt,omitempty"`
	// Unavailable 表示该条目因超出接收方边车媒体策略而降级为占位，整条消息照常写入；可选，仅由接收方边车设置。
	Unavailable bool `json:"unavailable,omitempty"`
	// UnavailableReason 说明条目被接收方策略拒收的原因（如 size_exceeded、mime_not_allowed）；可选，仅由接收方边车设置。
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// MediaMessageContent 是 kizuna.message.media 的负载。
type MediaMessageContent struct {
	// Items 是本条消息包含的媒体条目列表；必填且非空，由发送方提供。
	Items []MediaItem `json:"items"`
	// Caption 是附带文字说明；可选，由发送方提供。
	Caption string `json:"caption,omitempty"`
	// ReplyTo 是被引用消息的联邦 ID；可选，由发送方提供。
	ReplyTo string `json:"reply_to,omitempty"`
	// ThreadRoot 是所属话题线程的根消息联邦 ID；可选，使用 ext.thread 能力时填写。
	ThreadRoot string `json:"thread_root,omitempty"`
	// Mentions 是结构化提及列表；可选，使用 core.mention 能力时填写。
	Mentions *Mentions `json:"mentions,omitempty"`
	// Forwarded 是转发来源摘要（不含联邦地址）；可选，使用 ext.forward 能力时填写。
	Forwarded *ForwardedInfo `json:"forwarded,omitempty"`
}

// StickerContent 是 kizuna.ext.sticker 的负载。
type StickerContent struct {
	// StickerID 是贴纸在包内的标识；必填，由发送方提供。
	StickerID string `json:"sticker_id"`
	// PackID 是贴纸包标识；可选，由发送方提供。
	PackID string `json:"pack_id,omitempty"`
	// MediaID 是贴纸图片的媒体标识；必填，由发送方提供。
	MediaID string `json:"media_id"`
	// URL 是经接收方边车签名的本地媒体代理访问地址；可选，由接收方边车填充。
	URL string `json:"url,omitempty"`
	// MimeType 是贴纸图片 MIME 类型；必填，由发送方提供。
	MimeType string `json:"mime_type"`
	// Width 是贴纸像素宽度；可选，由发送方提供。
	Width int64 `json:"width,omitempty"`
	// Height 是贴纸像素高度；可选，由发送方提供。
	Height int64 `json:"height,omitempty"`
	// Alt 是贴纸替代描述；可选，由发送方提供。
	Alt string `json:"alt,omitempty"`
	// ReplyTo 是被引用消息的联邦 ID；可选，由发送方提供。
	ReplyTo string `json:"reply_to,omitempty"`
	// ThreadRoot 是所属话题线程的根消息联邦 ID；可选，使用 ext.thread 能力时填写。
	ThreadRoot string `json:"thread_root,omitempty"`
	// Forwarded 是转发来源摘要（不含联邦地址）；可选，使用 ext.forward 能力时填写。
	Forwarded *ForwardedInfo `json:"forwarded,omitempty"`
}

// MessageEditPayload 是 kizuna.message.edit 的负载。
type MessageEditPayload struct {
	// TargetFederationID 是被编辑原消息的联邦 ID；必填，由发送方提供。
	TargetFederationID string `json:"target"`
	// Content 是编辑后的新消息内容 JSON 对象；必填，由发送方提供。
	Content json.RawMessage `json:"content"`
	// FallbackText 是编辑后的纯文本回退摘要；可选，缺省取外层事件 fallback_text。
	FallbackText string `json:"fallback_text,omitempty"`
}

// MessageRedactPayload 是 kizuna.message.redact 的负载。
type MessageRedactPayload struct {
	// TargetFederationID 是被撤回原消息的联邦 ID；必填，由发送方提供。
	TargetFederationID string `json:"target"`
	// Reason 是可选撤回原因说明；可选，由发送方提供。
	Reason string `json:"reason,omitempty"`
}

// ReactionSetPayload 是 kizuna.ext.reaction.set 的负载。
type ReactionSetPayload struct {
	// TargetFederationID 是目标消息的联邦 ID；必填，由发送方提供。
	TargetFederationID string `json:"target"`
	// Emoji 是表情符号或规范短码（聚合与移除的规范键）；必填，由发送方提供。
	Emoji string `json:"emoji"`
	// Action 指定添加（add）或移除（remove）；必填，由发送方提供。
	Action ReactionAction `json:"action"`
	// Media 是自定义图片表情的可选媒体元数据；可选，普通 Unicode 表情或 remove 时可省略。
	Media *ReactionMedia `json:"media,omitempty"`
}

// PatContent 是 kizuna.ext.pat 的负载（拍一拍系统提示类事件）。
type PatContent struct {
	// TargetFederationID 是被拍用户的联邦地址；必填，由发送方提供。
	TargetFederationID string `json:"target"`
	// Action 是动作动词（如「拍了拍」）；可选，由发送方提供。
	Action string `json:"action,omitempty"`
	// Suffix 是动作后缀文案；可选，由发送方提供。
	Suffix string `json:"suffix,omitempty"`
}

// PollOption 描述投票中的单个候选项。
type PollOption struct {
	// ID 是选项在投票内的唯一标识；必填，由创建方提供。
	ID string `json:"id"`
	// Text 是选项展示文案；必填，由创建方提供。
	Text string `json:"text"`
}

// PollOptionTally 描述持有方计票后的单个选项得票数。
type PollOptionTally struct {
	// OptionID 是候选项标识；必填，由持有方计算。
	OptionID string `json:"option_id"`
	// Votes 是该选项当前有效得票数；必填，由持有方计算。
	Votes int64 `json:"votes"`
}

// PollCreateContent 是 kizuna.ext.poll.create 的负载。
type PollCreateContent struct {
	// Question 是投票题目；必填，由创建方提供。
	Question string `json:"question"`
	// Options 是投票候选项列表（至少 2 项）；必填，由创建方提供。
	Options []PollOption `json:"options"`
	// MultiSelect 表示是否允许多选；必填，由创建方提供。
	MultiSelect bool `json:"multi_select"`
	// ClosesAt 是计划截止时间（RFC 3339 UTC）；可选，为 nil 表示不限时。
	ClosesAt *time.Time `json:"closes_at,omitempty"`
}

// PollVoteContent 是 kizuna.ext.poll.vote 的负载。
type PollVoteContent struct {
	// PollFederationID 是对应 kizuna.ext.poll.create 事件的联邦 ID；必填，由投票方提供。
	PollFederationID string `json:"poll_id"`
	// OptionIDs 是所选候选项 ID 列表；必填且非空，由投票方提供。
	OptionIDs []string `json:"option_ids"`
	// Tally 是持有方定序后附带的权威计票结果；可选，由持有方填充。
	Tally []PollOptionTally `json:"tally,omitempty"`
	// TotalVoters 是持有方定序后统计的总参与投票人数；可选，由持有方填充。
	TotalVoters int64 `json:"total_voters,omitempty"`
}

// PollCloseContent 是 kizuna.ext.poll.close 的负载。
type PollCloseContent struct {
	// PollFederationID 是对应 kizuna.ext.poll.create 事件的联邦 ID；必填，由关闭方提供。
	PollFederationID string `json:"poll_id"`
	// Tally 是持有方计票产生的最终得票结果；可选，由持有方填充。
	Tally []PollOptionTally `json:"tally,omitempty"`
	// TotalVoters 是最终参与投票总人数；可选，由持有方填充。
	TotalVoters int64 `json:"total_voters,omitempty"`
	// ClosedAt 是投票实际截止时间（RFC 3339 UTC）；可选，由持有方填充。
	ClosedAt *time.Time `json:"closed_at,omitempty"`
}

// ReadAdvancePayload 是 kizuna.read.advance 的负载。
type ReadAdvancePayload struct {
	// LastReadSeq 是已读到的最高房间序号（>= 1）；必填，由发送方提供。
	LastReadSeq int64 `json:"last_read_seq"`
	// LastReadFederationID 是对应的最后一条已读消息联邦 ID；可选，由发送方提供。
	LastReadFederationID string `json:"last_read_federation_id,omitempty"`
}

// UserProfilePayload 是 kizuna.user.profile 用户级事件的负载。
type UserProfilePayload struct {
	// DisplayName 是用户最新展示昵称；必填，由来源方提供。
	DisplayName string `json:"display_name"`
	// AvatarMediaID 是用户头像媒体标识；可选，由来源方提供。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
	// Bio 是用户最新个人简介；可选，由来源方提供。
	Bio string `json:"bio,omitempty"`
	// IsBot 指示该用户是否为机器人成员；可选，由来源方提供。
	IsBot bool `json:"is_bot,omitempty"`
	// Badges 是该用户在来源站点上的展示身份标签；可选，最多 4 个，仅作界面展示。
	Badges []ProfileBadge `json:"badges,omitempty"`
}

// RoomUpdatePayload 是 kizuna.room.update 的负载，携带群资料全量快照。
type RoomUpdatePayload struct {
	// Name 是群名称；必填且非空，由发起方提供。
	Name string `json:"name"`
	// Topic 是群简介；可选，由发起方提供。
	Topic string `json:"topic,omitempty"`
	// AvatarMediaID 是群头像媒体标识（本地媒体 ID 或 <id>@<origin_domain>）；可选，由发起方提供。
	AvatarMediaID string `json:"avatar_media_id,omitempty"`
}

// RoomAccessPayload 是 kizuna.room.access 的负载，携带房间准入策略全量快照。
type RoomAccessPayload struct {
	// JoinRule 是入群规则（invite 默认 / knock / public）；必填，由发起方提供。
	JoinRule JoinRule `json:"join_rule"`
	// Listed 表示房间是否列入房间目录；必填，由发起方提供。
	Listed bool `json:"listed"`
	// BotAdmission 表示是否允许机器人成员加入该房间；必填，由发起方提供。
	BotAdmission bool `json:"bot_admission"`
}

// UserDeletedPayload 是 kizuna.user.deleted 用户级事件的负载。
type UserDeletedPayload struct {
	// PlaceholderName 是建议对端使用的匿名占位名；可选，缺省为「已注销用户」。
	PlaceholderName string `json:"placeholder_name,omitempty"`
}

// GovernanceMemberPayload 是 kizuna.member.kick、kizuna.member.mute 与 kizuna.member.role 的负载。
type GovernanceMemberPayload struct {
	// TargetFederationID 是目标成员的联邦地址；必填，由持有方管理员提供。
	TargetFederationID string `json:"target"`
	// Role 是 kizuna.member.role 时的目标角色；可选，仅角色变更使用。
	Role MemberRole `json:"role,omitempty"`
	// Muted 是 kizuna.member.mute 时是否禁言（false 表示解除禁言）；可选，仅禁言变更使用。
	Muted bool `json:"muted,omitempty"`
	// MutedUntil 是禁言截止时间（RFC 3339 UTC）；可选，为 nil 表示永久禁言或解禁。
	MutedUntil *time.Time `json:"muted_until,omitempty"`
	// Reason 是治理操作原因说明；可选，由操作者提供。
	Reason string `json:"reason,omitempty"`
}

// RoomInviteRevokePayload 是 kizuna.room.invite.revoke 的负载，用于持有方管理员撤销远端邀请。
type RoomInviteRevokePayload struct {
	// TargetFederationID 是被撤销邀请用户的联邦地址；必填，由持有方管理员提供。
	TargetFederationID string `json:"target"`
	// InvitationID 是被撤销的原始邀请 ID；可选，由持有方提供。
	InvitationID string `json:"invitation_id,omitempty"`
	// Reason 是撤销原因说明；可选，由操作者提供。
	Reason string `json:"reason,omitempty"`
}

// KnockRequest 是 POST /rooms/{room_id}/knocks 的请求体：边车把一份待审入群申请推送给持有方站点（ADR-0015）。
type KnockRequest struct {
	// KnockID 是申请的联邦 ID（<ulid>@<持有方域名>）；必填，由持有方边车生成，站点按其幂等去重并在审批时原样带回。
	KnockID string `json:"knock_id"`
	// ApplicantFederationID 是申请人的联邦地址；必填。申请人尚不是成员，站点不得因此创建影子用户。
	ApplicantFederationID string `json:"applicant_federation_id"`
	// DisplayName 是申请人昵称；可选，由申请方站点提供，仅供审批界面展示。
	DisplayName string `json:"display_name,omitempty"`
	// IsBot 表示申请人是否为机器人；必填。
	IsBot bool `json:"is_bot"`
	// Reason 是申请理由；可选，由申请人填写，最多 1024 字节。
	Reason string `json:"reason,omitempty"`
	// CreatedAt 是申请提交时间（RFC 3339 UTC）；必填。
	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt 是申请过期时间（RFC 3339 UTC）；必填，到期后审批不再生效，站点应自行移除该申请。
	ExpiresAt time.Time `json:"expires_at"`
}

// RoomKnockDecisionPayload 是 kizuna.room.knock.decision 发件箱事件的 payload，由持有方站点的群主或管理员审批时写入。
type RoomKnockDecisionPayload struct {
	// KnockID 是被审批的申请 ID；必填，取自 KnockRequest.KnockID。
	KnockID string `json:"knock_id"`
	// Decision 是审批结果（approve 或 reject）；必填。
	Decision KnockDecision `json:"decision"`
	// Reason 是审批说明；可选，仅拒绝时转告申请方站点，最多 1024 字节。
	Reason string `json:"reason,omitempty"`
}

// KnockResultRequest 是 POST /knock-results 的请求体：边车通知申请方站点申请未获批准。
type KnockResultRequest struct {
	// KnockID 是申请的联邦 ID；必填，与本地接口 POST /local/v1/rooms/knock 返回的 knock_id 一致，站点按其幂等去重。
	KnockID string `json:"knock_id"`
	// FederationRoomID 是申请加入的联邦房间 ID；必填。
	FederationRoomID string `json:"federation_room_id"`
	// ApplicantLocalUserID 是申请人的本地用户 ID；必填。
	ApplicantLocalUserID string `json:"applicant_local_user_id"`
	// Status 是申请终态（rejected 或 expired）；必填。
	Status KnockResultStatus `json:"status"`
	// Reason 是持有方给出的说明；可选。
	Reason string `json:"reason,omitempty"`
}

// DMOpenPayload 是 kizuna.dm.open 发件箱事件的 payload。
type DMOpenPayload struct {
	// TargetFederationID 是对端用户的联邦地址；必填，由发起方提供。
	TargetFederationID string `json:"target_federation_id"`
	// FederationRoomID 是发起方分配的私聊联邦房间 ID；必填，由发起方提供。
	FederationRoomID string `json:"federation_room_id"`
}

// EphemeralOutboxPayload 是 kizuna.ephemeral.typing、kizuna.ephemeral.presence 与 kizuna.ephemeral.draft 发件箱事件的 payload。
type EphemeralOutboxPayload struct {
	// Active 表示是否正在输入、是否在线或草稿是否活跃；必填，由发送方提供。
	Active bool `json:"active"`
	// TTLMS 是瞬态状态建议有效期（单位：毫秒）；可选，由发送方提供。
	TTLMS int64 `json:"ttl_ms,omitempty"`
	// TxnID 是流式草稿关联的事务 ID；可选，仅 kizuna.ephemeral.draft 必填。
	TxnID string `json:"txn_id,omitempty"`
	// Rev 是流式草稿单调递增的修订号；可选，仅 kizuna.ephemeral.draft 必填。
	Rev int64 `json:"rev,omitempty"`
	// Body 是流式草稿的累计全文；可选，仅 kizuna.ephemeral.draft 使用。
	Body string `json:"body,omitempty"`
	// Cancelled 表示显式取消并清除该流式草稿；可选，仅 kizuna.ephemeral.draft 使用。
	Cancelled bool `json:"cancelled,omitempty"`
}
