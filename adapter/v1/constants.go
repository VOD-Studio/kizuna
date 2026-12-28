package adapterv1

// 适配接口版本与鉴权常量。
const (
	// AdapterVersion 是当前适配接口契约的主版本号。
	AdapterVersion = "v1"

	// HeaderAuthorization 是适配接口共享密钥鉴权请求头名称。
	HeaderAuthorization = "Authorization"

	// AuthSchemeBearer 是 Authorization 请求头使用的前缀（含尾部空格）。
	AuthSchemeBearer = "Bearer "
)

// 标准联邦能力标识，用于 GET /capabilities 与 /.well-known/kizuna 能力协商。
const (
	CapabilityCoreText        = "core.text"
	CapabilityCoreMedia       = "core.media"
	CapabilityCoreMediaFile   = "core.media.file"
	CapabilityCoreMediaVoice  = "core.media.voice"
	CapabilityCoreReply       = "core.reply"
	CapabilityCoreEdit        = "core.edit"
	CapabilityCoreRedact      = "core.redact"
	CapabilityCoreRead        = "core.read"
	CapabilityCoreEphemeral   = "core.ephemeral"
	CapabilityCoreDM          = "core.dm"
	CapabilityCoreGovernance  = "core.governance"
	CapabilityCoreRoomProfile = "core.room.profile"
	CapabilityCoreRoomAccess  = "core.room.access"
	// CapabilityCoreRoomTransfer 表示站点支持已联邦房间在 owner 与 mirror 之间切换，可以作为归属移交的任一端。
	CapabilityCoreRoomTransfer = "core.room.transfer"
	// CapabilityCoreRoomContinuation 表示站点支持建立续建房间，并能把原房间归档后引导到续建房间。
	CapabilityCoreRoomContinuation = "core.room.continuation"
	CapabilityCoreBot              = "core.bot"
	CapabilityCoreMention          = "core.mention"
	CapabilityCoreDraft            = "core.draft"
	CapabilityExtReaction          = "ext.reaction"
	CapabilityExtSticker           = "ext.sticker"
	CapabilityExtPat               = "ext.pat"
	CapabilityExtPoll              = "ext.poll"
	CapabilityExtForward           = "ext.forward"
	CapabilityExtThread            = "ext.thread"
	CapabilityExtPin               = "ext.pin"
	CapabilityExtDirectory         = "ext.directory"
	// CapabilityExtBotCommands 表示站点能列出本站机器人在某个房间接受的命令。
	CapabilityExtBotCommands = "ext.bot.commands"
	// CapabilityExtCard 表示站点能显示卡片并让用户点击答复（ADR-0019）。
	CapabilityExtCard = "ext.card"
	// CapabilityExtBotFunctions 表示站点声明了对端机器人的功能清单，须与 ext.card 一起声明；边车只在本机使用它，不对外声明。
	CapabilityExtBotFunctions = "ext.bot.functions"
)

// v1 命名空间事件类型常量。
const (
	EventMessageText   = "kizuna.message.text"
	EventMessageMedia  = "kizuna.message.media"
	EventMessageEdit   = "kizuna.message.edit"
	EventMessageRedact = "kizuna.message.redact"
	// EventRoomFederated 仅在站点发件箱内通知本机边车开启联邦，不经 S2S 协议外发。
	EventRoomFederated    = "kizuna.room.federated"
	EventRoomUnfederated  = "kizuna.room.unfederate"
	EventRoomInvite       = "kizuna.room.invite"
	EventRoomInviteRevoke = "kizuna.room.invite.revoke"
	EventRoomUpdate       = "kizuna.room.update"
	EventRoomAccess       = "kizuna.room.access"
	EventRoomPins         = "kizuna.room.pins"
	// EventRoomKnockDecision 仅在持有方站点发件箱内通知本机边车入群申请的审批结果，不经 S2S 协议外发。
	EventRoomKnockDecision = "kizuna.room.knock.decision"
	// EventRoomTransfer 在站点发件箱中表示管理员发起归属移交（payload 为 RoomTransferPayload）；
	// 在 S2S 协议中是旧持有方定序的最后一个事件，内容由边车生成，不经适配接口原样传递。
	EventRoomTransfer = "kizuna.room.transfer"
	// EventRoomContinue 仅在站点发件箱内通知本机边车为失联持有方的房间发起续建，不经 S2S 协议外发。
	EventRoomContinue = "kizuna.room.continue"
	// EventRoomTombstone 在站点发件箱中表示持有方管理员把房间归档并指向续建房间（payload 为 RoomTombstonePayload）。
	EventRoomTombstone  = "kizuna.room.tombstone"
	EventMemberJoin     = "kizuna.member.join"
	EventMemberLeave    = "kizuna.member.leave"
	EventMemberKick     = "kizuna.member.kick"
	EventMemberMute     = "kizuna.member.mute"
	EventMemberRole     = "kizuna.member.role"
	EventDMOpen         = "kizuna.dm.open"
	EventReadAdvance    = "kizuna.read.advance"
	EventUserProfile    = "kizuna.user.profile"
	EventUserDeleted    = "kizuna.user.deleted"
	EventExtReactionSet = "kizuna.ext.reaction.set"
	EventExtSticker     = "kizuna.ext.sticker"
	EventExtPat         = "kizuna.ext.pat"
	EventExtPollCreate  = "kizuna.ext.poll.create"
	EventExtPollVote    = "kizuna.ext.poll.vote"
	EventExtPollClose   = "kizuna.ext.poll.close"
	// 卡片的 create 与 close 由持有方边车生成，站点只在发件箱里写 answer。
	EventExtCardCreate     = "kizuna.ext.card.create"
	EventExtCardAnswer     = "kizuna.ext.card.answer"
	EventExtCardClose      = "kizuna.ext.card.close"
	EventEphemeralTyping   = "kizuna.ephemeral.typing"
	EventEphemeralPresence = "kizuna.ephemeral.presence"
	EventEphemeralDraft    = "kizuna.ephemeral.draft"
)

// MaxPinnedMessages 是单个房间置顶列表的最大长度（条）；超出时持有方拒绝定序。
const MaxPinnedMessages = 100

// RoomKind 表示房间类别。
type RoomKind string

const (
	RoomKindGroup  RoomKind = "group"
	RoomKindDirect RoomKind = "direct"
)

// JoinRule 表示联邦群房间的入群规则。
type JoinRule string

const (
	JoinRuleInvite JoinRule = "invite"
	JoinRuleKnock  JoinRule = "knock"
	JoinRulePublic JoinRule = "public"
)

// KnockDecision 表示持有方站点对入群申请的审批结果。
type KnockDecision string

const (
	KnockDecisionApprove KnockDecision = "approve"
	KnockDecisionReject  KnockDecision = "reject"
)

// KnockResultStatus 表示未获批准的入群申请的终态；获批的申请以普通加入成员的形式体现，不另行通知。
type KnockResultStatus string

const (
	KnockResultRejected KnockResultStatus = "rejected"
	KnockResultExpired  KnockResultStatus = "expired"
)

// FederationRole 表示站点对某个房间的联邦归属角色。
type FederationRole string

const (
	FederationRoleNone   FederationRole = "none"
	FederationRoleOwner  FederationRole = "owner"
	FederationRoleMirror FederationRole = "mirror"
)

// MemberRole 表示成员在房间内的权限角色。
type MemberRole string

const (
	MemberRoleOwner  MemberRole = "owner"
	MemberRoleAdmin  MemberRole = "admin"
	MemberRoleMember MemberRole = "member"
)

// MemberChangeAction 表示持有方广播的成员变更动作。
type MemberChangeAction string

const (
	MemberActionJoin   MemberChangeAction = "join"
	MemberActionLeave  MemberChangeAction = "leave"
	MemberActionKick   MemberChangeAction = "kick"
	MemberActionMute   MemberChangeAction = "mute"
	MemberActionUnmute MemberChangeAction = "unmute"
	MemberActionRole   MemberChangeAction = "role"
)

// ReactionAction 表示表情反应操作类型。
type ReactionAction string

const (
	ReactionActionAdd    ReactionAction = "add"
	ReactionActionRemove ReactionAction = "remove"
)

// EphemeralKind 表示瞬态通道事件种类。
type EphemeralKind string

const (
	EphemeralKindTyping   EphemeralKind = "typing"
	EphemeralKindPresence EphemeralKind = "presence"
	EphemeralKindDraft    EphemeralKind = "draft"
)

// MediaKind 表示媒体条目的展示与交互类型。
type MediaKind string

const (
	MediaKindImage MediaKind = "image"
	MediaKindVideo MediaKind = "video"
	MediaKindAudio MediaKind = "audio"
	MediaKindVoice MediaKind = "voice"
	MediaKindFile  MediaKind = "file"
)

// ErrorCode 是适配接口统一机器可读错误码。
type ErrorCode string

const (
	ErrorCodeInvalidRequest        ErrorCode = "INVALID_REQUEST"
	ErrorCodeUnauthorized          ErrorCode = "UNAUTHORIZED"
	ErrorCodeForbidden             ErrorCode = "FORBIDDEN"
	ErrorCodeShadowUserForbidden   ErrorCode = "SHADOW_USER_FORBIDDEN"
	ErrorCodeNotFound              ErrorCode = "NOT_FOUND"
	ErrorCodeConflict              ErrorCode = "CONFLICT"
	ErrorCodeRoomArchived          ErrorCode = "ROOM_ARCHIVED"
	ErrorCodeDMForbidden           ErrorCode = "DM_FORBIDDEN"
	ErrorCodeCapabilityUnsupported ErrorCode = "CAPABILITY_UNSUPPORTED"
	ErrorCodeInternalError         ErrorCode = "INTERNAL_ERROR"
)
