package adapterv1

import (
	"encoding/json"
	"time"
)

// CardVersion 是当前的卡片格式版本。
const CardVersion = 1

// CardKind 表示卡片的用途。
type CardKind string

const (
	// CardKindGrant 是机器人的权限申请。
	CardKindGrant CardKind = "grant"
	// CardKindConfirm 是执行一项功能前的确认。
	CardKindConfirm CardKind = "confirm"
)

// CardBlockType 表示卡片元素的类型；CardBlockChecks 及以下可以由答复者填写。
type CardBlockType string

const (
	CardBlockText   CardBlockType = "text"
	CardBlockFields CardBlockType = "fields"
	CardBlockChecks CardBlockType = "checks"
	CardBlockChoice CardBlockType = "choice"
	CardBlockSwitch CardBlockType = "switch"
	CardBlockNumber CardBlockType = "number"
	CardBlockInput  CardBlockType = "input"
)

// CardAction 的 ID 固定为以下两个值。
const (
	CardApprove = "approve"
	CardReject  = "reject"
)

// 权限申请卡片中可填写元素的 ID。
const (
	CardValueFunctions = "functions"
	CardValueDuration  = "duration"
)

// CardStatus 是卡片的状态。
type CardStatus string

const (
	// CardPending 表示尚未答复。
	CardPending CardStatus = "pending"
	// CardAnswering 表示已有人答复，持有方正在处理。
	CardAnswering CardStatus = "answering"
	// CardApproved 与 CardRejected 是权限申请的答复结果；CardRejected 也用于不同意执行。
	CardApproved CardStatus = "approved"
	CardRejected CardStatus = "rejected"
	// CardDone 与 CardFailed 是功能的执行结果。
	CardDone   CardStatus = "done"
	CardFailed CardStatus = "failed"
	// CardExpired 表示到期仍无人答复。
	CardExpired CardStatus = "expired"
	// CardWithdrawn 表示答复前被撤回或失去意义。
	CardWithdrawn CardStatus = "withdrawn"
	// CardRevoked 表示曾经获准的权限已全部被收回。
	CardRevoked CardStatus = "revoked"
)

// CardContent 是 kizuna.ext.card.create 的内容，由持有方边车生成；站点原样保存，发出后不能编辑（ADR-0019）。
type CardContent struct {
	// Version 是卡片格式版本；必填。遇到不认识的版本时只显示 fallback_text。
	Version int `json:"version"`
	// Kind 是卡片用途（grant 或 confirm）；必填。
	Kind CardKind `json:"kind"`
	// Title 是标题；必填，最多 128 字节。
	Title string `json:"title"`
	// Image 是操作对象的图片；可选，权限申请省略。
	Image *CardImage `json:"image,omitempty"`
	// Blocks 是自上而下显示的元素；必填，最多 20 个。
	Blocks []CardBlock `json:"blocks"`
	// Actions 是按钮；必填。
	Actions []CardAction `json:"actions"`
	// Answerers 是可以答复的人；必填。
	Answerers CardAnswerers `json:"answerers"`
	// RequireOriginAdmin 表示答复时机器人来源站须复核答复者仍是该站管理员；可选，仅委托操作确认携带。站点原样保存。
	RequireOriginAdmin bool `json:"require_origin_admin,omitempty"`
	// RequestedBy 是发起人的联邦地址；可选，权限申请没有说明发起人时省略。
	RequestedBy string `json:"requested_by,omitempty"`
	// ExpiresAt 是答复期限（RFC 3339 UTC）；必填。
	ExpiresAt time.Time `json:"expires_at"`
	// ReplyTo 是叫机器人做事的消息；可选，仅执行确认携带。
	ReplyTo string `json:"reply_to,omitempty"`
	// Scope 是申请的范围（room 或 site）；可选，仅权限申请携带。
	Scope FunctionScope `json:"scope,omitempty"`
	// Function 是要执行的功能的名称，例如「禁言」；可选，仅执行确认携带。
	Function string `json:"function,omitempty"`
	// Subject 是这次操作的动宾说法，例如「禁言「路过」」，用来组成「正在…」「已…」；可选，仅执行确认携带。
	Subject string `json:"subject,omitempty"`
	// Continue 说明获准后会接着办理的原要求；可选，仅权限申请携带，省略表示获准后不会自动做任何事。
	Continue *CardContinue `json:"continue,omitempty"`
}

// CardContinue 是权限申请背后的原要求。它只供显示：是否接着办由机器人所在站点决定，获准不等于已经执行。
type CardContinue struct {
	// Until 是原要求的截止时间（RFC 3339 UTC）；必填。在此之后获准，原要求也不会补做。
	Until time.Time `json:"until"`
	// AskedBy 是提出要求的人的联邦地址；可选，为房间成员。
	AskedBy string `json:"asked_by,omitempty"`
	// Confirm 表示执行前还要请 AskedBy 确认；由持有方按功能的风险填写。
	Confirm bool `json:"confirm,omitempty"`
}

// CardImage 是卡片上的图片；User 与 MediaID 恰有一个。
type CardImage struct {
	// User 表示使用该用户的头像，值为联邦地址；可选。
	User string `json:"user,omitempty"`
	// MediaID 是持有方的联邦媒体 ID；可选。
	MediaID string `json:"media_id,omitempty"`
	// Alt 是图片的说明文字；使用 MediaID 时必填。
	Alt string `json:"alt,omitempty"`
	// URL 是经本机边车签名的访问地址；可选，由接收方边车为 MediaID 填写，不在服务器间传递。
	URL string `json:"url,omitempty"`
}

// CardBlock 是卡片中的一个元素；各字段是否出现取决于 Type。
type CardBlock struct {
	// Type 是元素类型；必填。遇到不认识的类型时整张卡片只显示 fallback_text。
	Type CardBlockType `json:"type"`
	// ID 是可填写元素在卡片内的唯一标识，也是答复里 values 的键；可填写元素必填。
	ID string `json:"id,omitempty"`
	// Label 是可填写元素的名称；可填写元素必填。
	Label string `json:"label,omitempty"`
	// Text 是 text 元素的正文。
	Text string `json:"text,omitempty"`
	// From 是说这句话的用户；可选，仅 text 元素。出现时须标明是对方的说法。
	From string `json:"from,omitempty"`
	// Items 是 fields 元素的明细。
	Items []CardField `json:"items,omitempty"`
	// Options 是 checks 与 choice 元素的选项。
	Options []CardOption `json:"options,omitempty"`
	// Value 是可填写元素的当前值；checks 为字符串数组，choice 与 input 为字符串，switch 为布尔值，number 为数字。
	Value json.RawMessage `json:"value,omitempty"`
	// Min、Max 与 Unit 用于 number 元素；可选。
	Min  *float64 `json:"min,omitempty"`
	Max  *float64 `json:"max,omitempty"`
	Unit string   `json:"unit,omitempty"`
	// MaxLength 是 input 元素的长度上限（字符）；input 必填。
	MaxLength int `json:"max_length,omitempty"`
}

// CardField 是一行明细。
type CardField struct {
	// Label 与 Value 都是纯文本；必填。
	Label string `json:"label"`
	Value string `json:"value"`
	// At 是 Value 所说的时间（RFC 3339 UTC）；可选。能按查看者的时区显示时用它代替 Value。
	At *time.Time `json:"at,omitempty"`
}

// CardOption 是一个选项。
type CardOption struct {
	// ID 是选项标识；必填。
	ID string `json:"id"`
	// Text 是选项名称；必填。
	Text string `json:"text"`
	// Hint 是补充说明；可选。
	Hint string `json:"hint,omitempty"`
}

// CardAction 是一个按钮。
type CardAction struct {
	// ID 为 approve 或 reject；必填。
	ID string `json:"id"`
	// Text 是按钮文字；必填。
	Text string `json:"text"`
	// Style 为 danger 时使用警示样式；可选。
	Style string `json:"style,omitempty"`
}

// CardAnswerers 说明谁可以答复；两个字段至少有一个。
type CardAnswerers struct {
	// Users 是可以答复的用户的联邦地址；可选。
	Users []string `json:"users,omitempty"`
	// SiteAdmin 是其站长可以答复的服务器，只会是持有方；可选。
	SiteAdmin string `json:"site_admin,omitempty"`
}

// CardAnswerContent 是 kizuna.ext.card.answer 的内容：用户所在站点核对登录状态后写入发件箱。
type CardAnswerContent struct {
	// CardID 是卡片（kizuna.ext.card.create）的联邦 ID；必填。
	CardID string `json:"card_id"`
	// Action 为 approve 或 reject；必填。
	Action string `json:"action"`
	// Values 是可填写元素的值，以元素 ID 为键；可选，同意时省略的元素采用卡片上的当前值。
	Values map[string]json.RawMessage `json:"values,omitempty"`
}

// CardCloseContent 是 kizuna.ext.card.close 的内容，由持有方边车生成。
type CardCloseContent struct {
	// CardID 是卡片的联邦 ID；必填。
	CardID string `json:"card_id"`
	CardResult
}

// CardResult 是一张卡片当前的结果。
type CardResult struct {
	// Status 是卡片状态；必填。
	Status CardStatus `json:"status"`
	// AnsweredBy 是答复者的联邦地址；可选，无人答复或经授权页面答复时省略。
	AnsweredBy string `json:"answered_by,omitempty"`
	// Values 是实际采用的值；可选。
	Values map[string]json.RawMessage `json:"values,omitempty"`
	// ExpiresAt 是授权到期时间（RFC 3339 UTC）；可选，仅有期限的 approved 携带。
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Note 是给成员看的结果说明；可选。
	Note string `json:"note,omitempty"`
	// At 是得出结果的时间（RFC 3339 UTC）；可选，旧版边车不提供。
	At *time.Time `json:"at,omitempty"`
	// EffectUntil 是执行结果持续到的时间（RFC 3339 UTC），例如解除禁言的时间；可选，仅 done 携带。
	EffectUntil *time.Time `json:"effect_until,omitempty"`
}

// CardState 是站点保存的卡片消息内容：收到时没有 Result，有人答复或得出结果后，边车用编辑消息接口写入带 Result 的完整内容。
type CardState struct {
	CardContent
	// Result 是卡片当前的结果；可选，省略表示尚未答复。
	Result *CardResult `json:"result,omitempty"`
}

// FunctionRisk 表示执行一项功能前是否需要确认。
type FunctionRisk string

const (
	// FunctionRiskWrite 直接执行；只有边车自带的功能可以使用。
	FunctionRiskWrite FunctionRisk = "write"
	// FunctionRiskConfirm 每次执行前先由叫机器人的人确认。
	FunctionRiskConfirm FunctionRisk = "confirm"
	// FunctionRiskDanger 同 confirm，并提示难以撤销。
	FunctionRiskDanger FunctionRisk = "danger"
)

// FunctionScope 表示一项功能作用的范围。
type FunctionScope string

const (
	// FunctionScopeRoom 作用于当前房间。
	FunctionScopeRoom FunctionScope = "room"
	// FunctionScopeSite 作用于持有方站点。
	FunctionScopeSite FunctionScope = "site"
)

// FunctionAsk 表示谁能叫机器人使用一项功能。
type FunctionAsk string

const (
	// FunctionAskRoomAdmin 是任一站点的群主或管理员；只有边车自带的功能可以使用。
	FunctionAskRoomAdmin FunctionAsk = "room_admin"
	// FunctionAskLocalAdmin 是持有方站点的群主或管理员。
	FunctionAskLocalAdmin FunctionAsk = "local_admin"
	// FunctionAskLocalUser 是持有方站点的任何成员，由站点核对权限。
	FunctionAskLocalUser FunctionAsk = "local_user"
)

// 参数的特殊格式。
const (
	// ParameterFormatUser 表示用户的联邦地址。
	ParameterFormatUser = "kizuna-user"
	// ParameterFormatMessage 表示消息的联邦 ID。
	ParameterFormatMessage = "kizuna-message"
)

// 边车自带的房间功能，可由站点在清单中显式开放。
const (
	BotFunctionMemberKick    = "member.kick"
	BotFunctionMemberMute    = "member.mute"
	BotFunctionMemberInvite  = "member.invite"
	BotFunctionMessageRedact = "message.redact"
	BotFunctionRoomUpdate    = "room.update"
	BotFunctionRoomPins      = "room.pins"
)

// 站点登记功能时的上限。
const (
	MaxBotFunctions                = 100
	MaxBotFunctionTitleBytes       = 64
	MaxBotFunctionDescriptionBytes = 512
	MaxBotFunctionCategoryBytes    = 64
)

// BotFunction 是持有方开放给其他站点机器人申请的一项功能（ADR-0019）。
type BotFunction struct {
	// Name 是功能名；必填，2–64 个小写字母、数字、`_` 或 `.`，以字母开头。`member.`、`message.` 与 `room.` 开头的名称留给边车。
	Name string `json:"name"`
	// Title 与 Description 是给人看的名称和说明；Title 必填，分别最多 64 与 512 字节。
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	// Parameters 描述参数；可选，没有参数时省略。
	Parameters *ParameterSchema `json:"parameters,omitempty"`
	// Risk 说明执行前是否需要确认；必填，站点功能不得为 write。
	Risk FunctionRisk `json:"risk"`
	// Scope 是作用范围；必填。
	Scope FunctionScope `json:"scope"`
	// Ask 说明谁能叫机器人使用；必填，站点功能只能是 local_admin 或 local_user。
	Ask FunctionAsk `json:"ask"`
	// Category 是供界面分组的文本；可选，最多 64 字节，不影响授权。
	Category string `json:"category,omitempty"`
	// Approval 表示允许普通成员申请单次审批；仅由边车根据 Builtins 与 Approval 清单设置，省略为 false。
	Approval bool `json:"approval,omitempty"`
	// Delegation 表示允许持有方授权时另行同意委托给机器人来源站管理员，不表示已经委托；仅由边车根据清单设置，省略为 false。
	Delegation bool `json:"delegation,omitempty"`
	// Automation 表示允许持有方授权时另行同意按事件守护规则免确认执行（仅内置恢复类功能）；仅由边车根据清单设置，省略为 false。
	Automation bool `json:"automation,omitempty"`
	// Revision 由边车按参数、风险、范围、调用资格和审批与委托策略计算，变化后已有授权不再包含该功能；站点登记时省略。
	Revision string `json:"revision,omitempty"`
}

// ParameterSchema 是参数的 JSON Schema 子集：顶层为 object，属性为 string、integer、number、boolean 或它们的 array。
type ParameterSchema struct {
	// Type 是值的类型；必填。
	Type string `json:"type"`
	// Title 与 Description 是给人看的名称和说明；可选。
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// Format 是字符串的特殊格式（kizuna-user 或 kizuna-message）；可选。
	Format string `json:"format,omitempty"`
	// Enum 是允许的字符串；可选。
	Enum []string `json:"enum,omitempty"`
	// Minimum 与 Maximum 是数字的范围；可选。
	Minimum *float64 `json:"minimum,omitempty"`
	Maximum *float64 `json:"maximum,omitempty"`
	// MaxLength 是字符串的长度上限（字符），MaxItems 是数组的长度上限；可选。
	MaxLength int `json:"maxLength,omitempty"`
	MaxItems  int `json:"maxItems,omitempty"`
	// Items 是数组元素的类型；array 必填。
	Items *ParameterSchema `json:"items,omitempty"`
	// Properties 是各参数的定义，Required 是必填参数名；仅顶层使用。卡片先按 Required 的顺序显示，其余按名称排序。
	Properties map[string]ParameterSchema `json:"properties,omitempty"`
	Required   []string                   `json:"required,omitempty"`
	// Editable 表示答复者可以在确认卡片上修改；可选，不能用于 array 与带 Format 的字符串。
	Editable bool `json:"editable,omitempty"`
}

// BotFunctionListResponse 是 GET /bot-functions 的响应。
type BotFunctionListResponse struct {
	// Builtins 是站点开放的内置房间功能名（BotFunctionMemberKick 等）；空数组或旧站省略均不开放内置功能。
	Builtins []string `json:"builtins,omitzero"`
	// Items 是站点开放的自定义功能；必填，没有时为空数组，最多 100 项。
	Items []BotFunction `json:"items"`
	// Approval 允许普通成员申请单次审批；可选，名称必须来自 Builtins。
	Approval []string `json:"approval,omitempty"`
	// Delegation 允许持有方授权时另行同意委托给机器人来源站管理员；可选，名称必须来自 Builtins。
	Delegation []string `json:"delegation,omitempty"`
	// Automation 允许持有方授权时另行同意按自动守护规则免确认执行；可选，名称必须来自 Builtins。
	Automation []string `json:"automation,omitempty"`
}

// BotFunctionCall 是预览与执行一项站点功能的请求体。站点须以 ActorLocalUserID 的身份核对权限并执行。
type BotFunctionCall struct {
	// CallID 是本次执行的联邦 ID，也是执行接口的幂等键；必填。
	CallID string `json:"call_id"`
	// BotFederationID 是提出操作的机器人的联邦地址；必填。
	BotFederationID string `json:"bot_federation_id"`
	// ActorLocalUserID 是叫机器人做事并负责确认的本地用户；必填。
	ActorLocalUserID string `json:"actor_local_user_id"`
	// LocalRoomID 是发生对话的本地房间；必填。
	LocalRoomID string `json:"local_room_id"`
	// Arguments 是已按 Parameters 校验过的参数；必填，没有参数时为空对象。
	Arguments json.RawMessage `json:"arguments"`
}

// BotFunctionPreview 是 POST /bot-functions/{name}/preview 的响应，用来生成确认卡片。内容对房间全体成员可见，执行前可能改动的参数不要写进标题。
type BotFunctionPreview struct {
	// Title 是卡片标题；可选，省略时用功能的 Title。
	Title string `json:"title,omitempty"`
	// Image 是操作对象的图片；可选。
	Image *CardImage `json:"image,omitempty"`
	// Fields 是不可修改参数的明细；可选，省略时由边车按参数定义逐项列出。
	Fields []CardField `json:"fields,omitempty"`
	// Approve 是同意按钮的文字；可选，最多 32 字节，省略时为「确认」。
	Approve string `json:"approve,omitempty"`
}

// BotFunctionResult 是 POST /bot-functions/{name}/execute 的响应。
type BotFunctionResult struct {
	// Status 为 done 或 failed；必填。
	Status CardStatus `json:"status"`
	// Note 是给成员看的结果说明；可选，最多 512 字节。
	Note string `json:"note,omitempty"`
}
