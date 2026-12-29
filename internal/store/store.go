// Package store 定义边车的领域仓储接口（ADR-0005）。
//
// 业务逻辑只依赖本包的接口；SQL 方言与迁移放在各驱动子包中（当前为 sqlite）。
// 映射表（room_map、user_map、message_map）可以从站点适配接口重建；
// 房间状态、事件日志与投递游标不可从站点重建，持有方依靠快照保护。
package store

import (
	"context"
	"errors"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// ErrNotFound 表示查询的记录不存在。
var ErrNotFound = errors.New("store: not found")

// ErrConflict 表示写入违反唯一性约束（如同一房间序号已有不同事件）。
var ErrConflict = errors.New("store: conflict")

// Role 是本服务器在某个联邦房间中的角色。
type Role string

// 房间角色。
const (
	RoleOwner  Role = "owner"
	RoleMirror Role = "mirror"
)

// RoomState 是联邦房间在本服务器上的生命周期状态。
type RoomState string

// 房间状态。
const (
	// RoomActive 表示正常联邦中。
	RoomActive RoomState = "active"
	// RoomLeft 仅用于镜像方：本站已没有有效成员，等待再次被邀请。
	RoomLeft RoomState = "left"
	// RoomArchived 表示已退出联邦、只读归档。
	RoomArchived RoomState = "archived"
)

// Room 是一个联邦房间在本服务器上的状态。
type Room struct {
	// ID 是联邦房间 ID（<ulid>@<创建者域名>）；归属移交后域名与 OwnerDomain 不同。
	ID string
	// Role 是本服务器的角色。
	Role Role
	// OwnerDomain 是持有方域名。
	OwnerDomain string
	// Kind 是房间类别（group 或 direct）。
	Kind string
	// Name 是房间名称。
	Name string
	// Topic 是群简介。
	Topic string
	// AvatarMediaID 是群头像的联邦媒体 ID（<id>@<origin_domain>）。
	AvatarMediaID string
	// ProfileSeq 是已生效的群资料快照最高序号，用于防旧事件回滚。
	ProfileSeq int64
	// JoinRule 是入群规则（invite 默认 / knock / public）。
	JoinRule string
	// Listed 表示房间是否列入房间目录。
	Listed bool
	// BotAdmission 表示房间是否允许机器人成员加入（默认 false）。
	BotAdmission bool
	// AccessSeq 是已生效的准入策略快照最高序号，用于防旧事件回滚。
	AccessSeq int64
	// Pins 是当前置顶消息的联邦 ID，按展示顺序排列。
	Pins []string
	// PinsSeq 是已生效的置顶快照最高序号，用于防旧事件回滚。
	PinsSeq int64
	// Predecessor 是本房间所续建的原房间 ID；空表示不是续建房间。
	Predecessor string
	// Successor 是取代本房间的续建房间 ID。房间仍为 active 时，对镜像方是已分配但尚未完成的续建，
	// 对持有方是参与服务器报告的续建。
	Successor string
	// State 是生命周期状态。
	State RoomState
	// LastSeq 对持有方是最后分配的序号，对镜像方是已连续存储的最高序号。
	LastSeq int64
	// BaseSeq 是镜像方当前加入点减一；不可见区间的事件不会被请求或应用。
	BaseSeq int64
	// AppliedSeq 是已按序应用到本地站点的最高序号，恒不大于 LastSeq。
	AppliedSeq int64
	// ApplyAttempts、ApplyNextAt、ApplyError 记录应用到站点的退避状态。
	ApplyAttempts int
	ApplyNextAt   time.Time
	ApplyError    string
	// BackfillNeeded 表示镜像方检测到缺口或需要追平，等待向持有方补发。
	BackfillNeeded bool
	// BackfillAttempts 与 BackfillNextAt 记录补发的退避状态。
	BackfillAttempts int
	BackfillNextAt   time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Event 是事件日志中的一条持久化房间事件。
type Event struct {
	RoomID string
	Seq    int64
	// ID 是事件联邦 ID；无效墓碑使用合成 ID。
	ID     string
	Sender string
	TxnID  string
	Type   string
	// Body 是完整的 JSON 事件信封。
	Body []byte
	// Invalid 表示该序号上的事件无法解析或校验失败，以墓碑占位保持序号连续，应用时跳过。
	Invalid bool
}

// Member 是联邦房间成员的状态。
type Member struct {
	RoomID string
	// UserID 是成员联邦地址。
	UserID string
	// Domain 是成员所属服务器域名。
	Domain     string
	Role       string
	IsBot      bool
	Active     bool
	Muted      bool
	MutedUntil *time.Time
	// SinceSeq 是成员最近一次加入的事件序号；UpdatedSeq 是最近一次状态变更的序号。
	SinceSeq   int64
	UpdatedSeq int64
}

// RoomServer 是持有方为每个参与服务器维护的可见窗口与投递游标；
// 归属移出后旧持有方保留已关闭的窗口，用于投递完移交前的事件。
type RoomServer struct {
	RoomID string
	Server string
	// SinceSeq 与 UntilSeq 构成可见窗口；UntilSeq 为 0 表示窗口仍开放。
	SinceSeq int64
	UntilSeq int64
	// DeliveredSeq 是对端已确认的最高序号。
	DeliveredSeq  int64
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
}

// Delivery 是一个到期的投递任务：某房间需要向某服务器投递 (DeliveredSeq, EndSeq] 区间。
type Delivery struct {
	RoomServer
	// EndSeq 是本次可投递的最高序号：min(房间 LastSeq, 窗口 UntilSeq)。
	EndSeq int64
}

// SubmitItem 是镜像方等待提交给持有方的本地事件。
type SubmitItem struct {
	ID            int64
	RoomID        string
	Owner         string
	EventID       string
	Body          []byte
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	CreatedAt     time.Time
}

// DeadLetter 记录无法自动处理的事件，供运维排查。
type DeadLetter struct {
	ID int64
	// Kind 是来源环节，如 outbox、submit、deliver、apply。
	Kind      string
	RoomID    string
	EventID   string
	Peer      string
	Code      string
	Message   string
	Body      []byte
	CreatedAt time.Time
}

// UserMapping 是远端用户在本地站点的影子用户映射与资料缓存。
type UserMapping struct {
	FederationID  string
	LocalUserID   string
	DisplayName   string
	AvatarURL     string
	AvatarMediaID string
	// IsBot 标记该远端用户是否为机器人成员。
	IsBot bool
	// Badges 缓存该远端用户在来源站点上的展示身份标签。
	Badges []adapterv1.ProfileBadge
	// Anonymized 标记该远端账号已注销匿名化，定时与手动刷新均须跳过。
	Anonymized bool
	// ProfileStale 表示资料是回退值或被标记为立即重拉，需要后台重新拉取。
	ProfileStale    bool
	RefreshAttempts int
	NextRefreshAt   time.Time
	UpdatedAt       time.Time
}

// MessageMapping 是联邦消息与本地消息的映射。
type MessageMapping struct {
	FederationID   string
	RoomID         string
	LocalMessageID string
	Seq            int64
}

// PeerKey 是缓存的对端公钥。
type PeerKey struct {
	Domain    string
	KID       string
	PublicKey []byte
	Status    string
	// NotBefore 与 ExpiresAt 为零值表示未设置。
	NotBefore time.Time
	ExpiresAt time.Time
	FetchedAt time.Time
}

// Poll 描述一个联邦投票的权威状态。
type Poll struct {
	PollID      string
	RoomID      string
	Creator     string
	Question    string
	OptionsJSON string
	MultiSelect bool
	ClosesAt    time.Time
	Closed      bool
	ClosedAt    time.Time
	CreatedAt   time.Time
}

// PollVote 描述单个用户在投票中的当前选票。
type PollVote struct {
	PollID      string
	Voter       string
	OptionsJSON string
	UpdatedAt   time.Time
}

// BlockKind 表示屏蔽目标的类别（用户或整台服务器）。
type BlockKind string

const (
	BlockKindUser   BlockKind = "user"
	BlockKindServer BlockKind = "server"
)

// Block 表示一条本地自卫屏蔽记录。
type Block struct {
	Kind      BlockKind
	Target    string
	Reason    string
	CreatedAt time.Time
}

// UserDelivery 表示等待投递给指定对端的用户级事件（如 user.profile / user.deleted）。
type UserDelivery struct {
	ID            int64
	Peer          string
	EventID       string
	Body          []byte
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	CreatedAt     time.Time
}

// PeerRequestStatus 是对接申请的状态。
type PeerRequestStatus string

const (
	// PeerRequestPending 表示等待运维处理。
	PeerRequestPending PeerRequestStatus = "pending"
	// PeerRequestRejected 表示已被拒绝，同一域名的后续申请直接返回 403。
	PeerRequestRejected PeerRequestStatus = "rejected"
)

// PeerRequest 是一份已验证域名所有权的对接申请（ADR-0014）。
type PeerRequest struct {
	Domain    string
	Endpoint  string
	Message   string
	Status    PeerRequestStatus
	CreatedAt time.Time
	UpdatedAt time.Time
}

// DynamicPeer 表示通过内网管理接口动态维护的白名单对端。
type DynamicPeer struct {
	Domain            string
	Endpoint          string
	AllowInsecureHTTP bool
	CreatedAt         time.Time
}

// KnockDirection 区分入群申请中本站的角色。
type KnockDirection string

const (
	// KnockIn 表示本站是持有方，申请来自对端用户。
	KnockIn KnockDirection = "in"
	// KnockOut 表示本站是申请方，申请由本站用户提交。
	KnockOut KnockDirection = "out"
)

// Knock 是一份入群申请（ADR-0015）。
type Knock struct {
	Direction KnockDirection
	ID        string
	RoomID    string
	// Peer 是申请的另一方服务器：KnockIn 时为申请方，KnockOut 时为持有方。
	Peer        string
	UserID      string
	DisplayName string
	IsBot       bool
	Reason      string
	// Status 取 protocol.Knock* 常量。
	Status string
	// ResultReason 是拒绝说明。
	ResultReason string
	CreatedAt    time.Time
	ExpiresAt    time.Time
	UpdatedAt    time.Time
	// Notify 表示当前状态尚未通知到应知方；成功或永久失败后清除。
	Notify        bool
	Attempts      int
	NextAttemptAt time.Time
}

// TransferDirection 区分归属移交中本站的角色。
type TransferDirection string

const (
	// TransferOut 表示本站是（或曾是）移出方。
	TransferOut TransferDirection = "out"
	// TransferIn 表示本站是接任方。
	TransferIn TransferDirection = "in"
)

// TransferState 是归属移交在本站的进度。
type TransferState string

const (
	// TransferPreparing 表示移出方正在等待接任方就绪。
	TransferPreparing TransferState = "preparing"
	// TransferCommitted 表示移出方已定序移交事件，本站成为镜像方。
	TransferCommitted TransferState = "committed"
	// TransferImporting 表示接任方正在补齐日志并确认互通。
	TransferImporting TransferState = "importing"
	// TransferReady 表示接任方已就绪，等待移交事件。
	TransferReady TransferState = "ready"
	// TransferFailed 表示移交已终止，原因见 Code 与 Detail。
	TransferFailed TransferState = "failed"
)

// Transfer 是一次归属移交在本站的状态（ADR-0016）；每个房间每个方向最多一条。
type Transfer struct {
	RoomID    string
	Direction TransferDirection
	// Peer 是另一端服务器：移出时为新持有方，接任时为原持有方。
	Peer string
	// Target 是接任群主的用户；Actor 是发起移交的管理员，仅移出方记录。
	Target string
	Actor  string
	// Servers 是移交涉及的参与服务器（不含移出方）。
	Servers []string
	State   TransferState
	// Cursor 是接任方已补齐的历史最高序号。
	Cursor int64
	// Code 与 Detail 是最近一次失败的错误码与进度说明。
	Code          string
	Detail        string
	Attempts      int
	NextAttemptAt time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Store 是边车存储的入口。Update 与 View 不可嵌套调用。
type Store interface {
	// Update 在一个写事务中执行 fn；fn 返回错误时回滚。
	Update(ctx context.Context, fn func(Tx) error) error
	// View 在一个只读语义的事务中执行 fn。
	View(ctx context.Context, fn func(Tx) error) error
	// Snapshot 生成一致性快照到 path（文件不得已存在）。
	Snapshot(ctx context.Context, path string) error
	// Close 关闭存储。
	Close() error
}

// Tx 聚合事务内可用的全部仓储。
type Tx interface {
	// Savepoint 在事务内的保存点中执行 fn：fn 返回错误时只撤销 fn 的写入并原样返回该错误，外层事务可继续。
	Savepoint(ctx context.Context, fn func() error) error
	KVRepo
	RoomRepo
	EventRepo
	MemberRepo
	DeliveryRepo
	MappingRepo
	SecurityRepo
	PollRepo
	GovernanceRepo
	KnockRepo
	PeerRequestRepo
	TransferRepo
	GrantRepo
}

// KVRepo 保存零散的单值状态（如发件箱游标）与发件箱去重表。
type KVRepo interface {
	GetKV(ctx context.Context, key string) (string, bool, error)
	SetKV(ctx context.Context, key, value string) error
	// MarkOutboxSeen 记录发件箱事件已处理；首次记录返回 true。
	MarkOutboxSeen(ctx context.Context, eventID string, now time.Time) (bool, error)
	// DeleteOutboxSeen 删除发件箱去重记录（供死信重放使用）。
	DeleteOutboxSeen(ctx context.Context, eventID string) error
}

// RoomRepo 管理联邦房间状态。
type RoomRepo interface {
	GetRoom(ctx context.Context, roomID string) (Room, error)
	InsertRoom(ctx context.Context, r Room) error
	UpdateRoom(ctx context.Context, r Room) error
	ListRooms(ctx context.Context) ([]Room, error)
	// ListDirectoryRooms 返回本站持有、活跃且列入目录的群房间，按房间 ID 升序，从 after 之后开始。
	ListDirectoryRooms(ctx context.Context, after string, limit int) ([]Room, error)
	// ListRoomsToApply 返回存在未应用事件且退避已到期的房间。
	ListRoomsToApply(ctx context.Context, now time.Time) ([]Room, error)
	// ListRoomsToBackfill 返回由 owner 持有、需要补发且退避已到期的镜像房间。
	ListRoomsToBackfill(ctx context.Context, owner string, now time.Time) ([]Room, error)
}

// EventRepo 管理房间事件日志。
type EventRepo interface {
	// InsertEvent 写入事件；同一 (房间, 序号) 已存在同 ID 事件时返回 false，存在其他事件时返回 ErrConflict。
	InsertEvent(ctx context.Context, e Event, now time.Time) (bool, error)
	GetEvent(ctx context.Context, roomID string, seq int64) (Event, error)
	GetEventByID(ctx context.Context, eventID string) (Event, error)
	GetEventByTxn(ctx context.Context, roomID, sender, txnID string) (Event, error)
	// ListEvents 返回 (afterSeq, toSeq] 区间内按序号升序的事件，最多 limit 条。
	ListEvents(ctx context.Context, roomID string, afterSeq, toSeq int64, limit int) ([]Event, error)
	// CountEvents 统计序号不大于 toSeq 的有效事件与无效占位数量，用于确认日志完整。
	CountEvents(ctx context.Context, roomID string, toSeq int64) (valid, invalid int64, err error)
	// MaxStoredSeq 返回房间内已存储的最高序号（可能不连续）。
	MaxStoredSeq(ctx context.Context, roomID string) (int64, error)
}

// MemberRepo 管理联邦房间成员。
type MemberRepo interface {
	UpsertMember(ctx context.Context, m Member) error
	GetMember(ctx context.Context, roomID, userID string) (Member, error)
	ListMembers(ctx context.Context, roomID string, activeOnly bool) ([]Member, error)
	// CountActiveMembers 返回房间内所有参与站点的活跃成员总数。
	CountActiveMembers(ctx context.Context, roomID string) (int64, error)
	// UserSharesRoomWith 判断 userID 是否与 domain 所属服务器至少同在一个联邦房间。
	UserSharesRoomWith(ctx context.Context, userID, domain string) (bool, error)
	// UsersShareRoom 判断 userA 与 userB 是否至少同在一个活跃联邦房间内。
	UsersShareRoom(ctx context.Context, userA, userB string) (bool, error)
	// ListUserRooms 返回用户当前活跃所在的联邦房间 ID 列表。
	ListUserRooms(ctx context.Context, userID string) ([]string, error)
	// ListUserPeers 返回与用户共享联邦房间的对端服务器域名列表（不含本服务器域名）。
	ListUserPeers(ctx context.Context, userID, selfDomain string, activeOnly bool) ([]string, error)
}

// DeliveryRepo 管理持有方投递游标、镜像方提交队列与死信。
type DeliveryRepo interface {
	UpsertRoomServer(ctx context.Context, rs RoomServer) error
	GetRoomServer(ctx context.Context, roomID, server string) (RoomServer, error)
	ListRoomServers(ctx context.Context, roomID string) ([]RoomServer, error)
	// ListDueDeliveries 返回需要向 server 投递且退避已到期的房间，包含已移出但尚未投递完的房间。
	ListDueDeliveries(ctx context.Context, server string, now time.Time) ([]Delivery, error)
	EnqueueSubmit(ctx context.Context, item SubmitItem) error
	// ListDueSubmits 按入队顺序返回可提交给 owner 的条目；某房间的队首仍在退避时跳过该房间全部条目，保证房间内顺序。
	ListDueSubmits(ctx context.Context, owner string, now time.Time, limit int) ([]SubmitItem, error)
	// ListSubmitHeads 返回 owner 队列中每个房间最早的条目，不论是否到期。
	ListSubmitHeads(ctx context.Context, owner string) ([]SubmitItem, error)
	UpdateSubmit(ctx context.Context, item SubmitItem) error
	DeleteSubmit(ctx context.Context, id int64) error
	// ReassignSubmits 把房间内全部待提交事件改投给 owner 并清除退避，返回改投数量。
	ReassignSubmits(ctx context.Context, roomID, owner string) (int, error)
	CountSubmits(ctx context.Context) (int, error)
	AddDeadLetter(ctx context.Context, dl DeadLetter) error
	ListDeadLetters(ctx context.Context, limit int) ([]DeadLetter, error)
	DeleteRoomSubmits(ctx context.Context, roomID string) error
	GetDeadLetter(ctx context.Context, id int64) (DeadLetter, error)
	DeleteDeadLetter(ctx context.Context, id int64) error
	CountDeadLetters(ctx context.Context) (int, error)
	EnqueueUserDelivery(ctx context.Context, item UserDelivery) error
	ListDueUserDeliveries(ctx context.Context, peer string, now time.Time, limit int) ([]UserDelivery, error)
	UpdateUserDelivery(ctx context.Context, item UserDelivery) error
	DeleteUserDelivery(ctx context.Context, id int64) error
}

// MappingRepo 管理可从站点重建的 ID 映射。
type MappingRepo interface {
	SetRoomMapping(ctx context.Context, roomID, localRoomID string) error
	GetLocalRoomID(ctx context.Context, roomID string) (string, error)
	GetRoomIDByLocal(ctx context.Context, localRoomID string) (string, error)
	GetUserMapping(ctx context.Context, federationID string) (UserMapping, error)
	UpsertUserMapping(ctx context.Context, u UserMapping) error
	// ListUsersToRefresh 返回资料过期、退避到期或到达 TTL 刷新时间的未匿名影子用户。
	ListUsersToRefresh(ctx context.Context, now time.Time, limit int) ([]UserMapping, error)
	// MarkUsersForRefresh 将指定用户（或为空时全部未匿名已映射影子用户）标记为立即刷新，返回受影响数量。
	MarkUsersForRefresh(ctx context.Context, federationID string, now time.Time) (int, error)
	UpsertMessageMapping(ctx context.Context, m MessageMapping) error
	GetMessageMapping(ctx context.Context, federationID string) (MessageMapping, error)
	// ClearMappings 清空全部映射表，供重建流程使用。
	ClearMappings(ctx context.Context) error
	// CountMappings 返回房间、用户、消息三张映射表的行数。
	CountMappings(ctx context.Context) (rooms, users, messages int, err error)
}

// SecurityRepo 管理对端公钥缓存。
type SecurityRepo interface {
	ReplacePeerKeys(ctx context.Context, domain string, keys []PeerKey) error
	ListPeerKeys(ctx context.Context, domain string) ([]PeerKey, error)
}

// PollRepo 管理投票与选票状态。
type PollRepo interface {
	InsertPoll(ctx context.Context, p Poll) error
	GetPoll(ctx context.Context, pollID string) (Poll, error)
	ClosePoll(ctx context.Context, pollID string, closedAt time.Time) error
	UpsertPollVote(ctx context.Context, v PollVote) error
	ListPollVotes(ctx context.Context, pollID string) ([]PollVote, error)
	ListExpiredOpenPolls(ctx context.Context, now time.Time) ([]Poll, error)
}

// GovernanceRepo 管理屏蔽列表与运行时白名单对端。
type GovernanceRepo interface {
	UpsertBlock(ctx context.Context, b Block) error
	DeleteBlock(ctx context.Context, kind BlockKind, target string) error
	IsBlocked(ctx context.Context, kind BlockKind, target string) (bool, error)
	ListBlocks(ctx context.Context) ([]Block, error)
	UpsertDynamicPeer(ctx context.Context, p DynamicPeer) error
	DeleteDynamicPeer(ctx context.Context, domain string) error
	ListDynamicPeers(ctx context.Context) ([]DynamicPeer, error)
}

// KnockRepo 管理入群申请。
type KnockRepo interface {
	// UpsertKnock 按 (方向, 申请 ID) 写入或更新申请；同一用户在同一房间已有另一份待审申请时返回 ErrConflict。
	UpsertKnock(ctx context.Context, k Knock) error
	GetKnock(ctx context.Context, dir KnockDirection, id string) (Knock, error)
	GetPendingKnock(ctx context.Context, dir KnockDirection, roomID, userID string) (Knock, error)
	// ListRoomPendingKnocks 返回房间内全部待审申请。
	ListRoomPendingKnocks(ctx context.Context, dir KnockDirection, roomID string) ([]Knock, error)
	// ListExpiredKnocks 返回 before 之前到期的待审申请。
	ListExpiredKnocks(ctx context.Context, dir KnockDirection, before time.Time, limit int) ([]Knock, error)
	// ListKnocksToNotify 返回有通知待发送且退避已到期的申请。
	ListKnocksToNotify(ctx context.Context, now time.Time, limit int) ([]Knock, error)
	// DeleteSettledKnocks 删除 before 之前已有终态且无待发送通知的申请，返回删除数量。
	DeleteSettledKnocks(ctx context.Context, before time.Time) (int, error)
}

// PeerRequestRepo 管理对接申请。
type PeerRequestRepo interface {
	UpsertPeerRequest(ctx context.Context, r PeerRequest) error
	GetPeerRequest(ctx context.Context, domain string) (PeerRequest, error)
	ListPeerRequests(ctx context.Context) ([]PeerRequest, error)
	CountPeerRequests(ctx context.Context, status PeerRequestStatus) (int, error)
	DeletePeerRequest(ctx context.Context, domain string) error
	// DeleteStalePeerRequests 删除 before 之后再无更新的待审申请；已拒绝的申请长期保留。
	DeleteStalePeerRequests(ctx context.Context, before time.Time) error
}

// TransferRepo 管理归属移交。
type TransferRepo interface {
	UpsertTransfer(ctx context.Context, tr Transfer) error
	GetTransfer(ctx context.Context, roomID string, dir TransferDirection) (Transfer, error)
	ListTransfers(ctx context.Context) ([]Transfer, error)
	// ListDueTransfers 返回仍在准备且退避已到期的移交。
	ListDueTransfers(ctx context.Context, now time.Time) ([]Transfer, error)
	DeleteTransfer(ctx context.Context, roomID string, dir TransferDirection) error
	// DeleteStaleInboundTransfers 删除 before 之后再无移出方查询的接任准备。
	DeleteStaleInboundTransfers(ctx context.Context, before time.Time) error
}

// Grant 是某个远端机器人获准使用的一项功能（ADR-0019）。
type Grant struct {
	// ID 每次新授权时由存储生成，收回后重授同功能也不能复活未执行的旧操作。
	ID string
	// Delegated 仅在答复者对该项另行同意委托时为真。
	Delegated bool
	// Automated 仅在答复者对该项另行同意自动守护免确认执行时为真。
	Automated bool
	// Bot 是机器人的联邦地址。
	Bot string
	// RoomID 是适用的房间；空串表示本站持有的全部房间。
	RoomID string
	// Function 是功能名；Revision 是同意时的功能版本，与当前版本不同时授权不再有效。
	Function string
	Revision string
	// DisplayName 是机器人申请时自报的名字，只用于展示。
	DisplayName string
	// DecidedBy 是作出决定的人：联邦地址，或 "site"（授权页面与本地接口）。
	DecidedBy string
	// CardID 是据以获准的申请卡片；站长直接授予时为空。
	CardID string
	// ExpiresAt 是到期时间；零值表示没有期限。
	ExpiresAt time.Time
	UpdatedAt time.Time
}

// GrantFunction 是申请中的一项功能与当时的版本。
type GrantFunction struct {
	// Delegation 记录申请时是否提供了委托选项，旧申请默认没有。
	Delegation bool `json:"delegation,omitempty"`
	// Automation 记录申请时是否提供了自动规则免确认选项，旧申请默认没有。
	Automation bool   `json:"automation,omitempty"`
	Name       string `json:"name"`
	Revision   string `json:"revision"`
}

// GrantTicket 是机器人的一次权限申请；同一机器人在同一范围内只保留最近一次。
type GrantTicket struct {
	Bot string
	// RoomID 是申请的范围；空串表示本站持有的全部房间。
	RoomID      string
	DisplayName string
	Functions   []GrantFunction
	Reason      string
	// RequestedBy 是让机器人提出申请的用户；来源方没有说明时为空。
	RequestedBy string
	// CardID 是申请卡片；没有发到房间里时为空。
	CardID    string
	Status    string
	CreatedAt time.Time
	ExpiresAt time.Time
	UpdatedAt time.Time
}

// BotCall 是机器人请求执行的一项功能。
type BotCall struct {
	// ID 由机器人来源方生成，全局唯一。
	ID       string
	Bot      string
	RoomID   string
	Function string
	// Arguments 是参数 JSON；需要确认的，确认后替换为实际采用的值。
	Arguments string
	// AskedBy 是叫机器人做事的成员；MessageID 是作为依据的消息。
	AskedBy   string
	MessageID string
	// GrantID 绑定提出时的授权记录。Authority 为空表示按原成员资格，其他值为单次审批或委托。
	GrantID   string
	Authority string
	// CardID 是回传给来源方的首张卡片；单次审批通过后才会有本人确认卡 ConfirmationID。
	CardID         string
	ConfirmationID string
	Status         string
	// Summary 是这项操作的标题，Note 是结果说明，供站长查看。
	Summary   string
	Note      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Card 是本站作为持有方发出的一张卡片。
type Card struct {
	// ID 是卡片事件的联邦 ID。
	ID     string
	RoomID string
	Bot    string
	// Content 是卡片内容 JSON。
	Content string
	Status  string
	// Action、AnsweredBy 与 Values 是已采用的答复；尚未答复时为空。
	Action     string
	AnsweredBy string
	Values     string
	ExpiresAt  time.Time
	// NextAt 是执行失败后下次重试的时间。
	NextAt    time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// OpenCardFilter 限定要关闭的卡片。零值选中房间内所有未了结的卡片。
type OpenCardFilter struct {
	Bot        string // 只选这个机器人的卡片。
	RedactedID string // 被撤回的卡片本身，或以被撤消息为依据、仍在等人答复的操作。
}

// GrantRepo 保存机器人权限、执行记录与卡片（ADR-0019）；只有持有方写入。
type GrantRepo interface {
	PutGrant(ctx context.Context, g Grant) error
	DeleteGrant(ctx context.Context, bot, roomID, function string) error
	// ListGrants 返回授权，含已到期的；bot 为空时返回全部。
	ListGrants(ctx context.Context, bot string) ([]Grant, error)
	PutGrantTicket(ctx context.Context, t GrantTicket) error
	GetGrantTicket(ctx context.Context, bot, roomID string) (GrantTicket, error)
	// GetGrantTicketByCard 按申请卡片查找；已被新申请取代时返回 ErrNotFound。
	GetGrantTicketByCard(ctx context.Context, cardID string) (GrantTicket, error)
	// ListGrantTickets 返回全部待答复申请，按申请时间排列。
	ListGrantTickets(ctx context.Context) ([]GrantTicket, error)
	// PutBotCall 写入执行记录；已存在时更新参数、状态与说明。
	PutBotCall(ctx context.Context, c BotCall) error
	GetBotCall(ctx context.Context, id string) (BotCall, error)
	GetBotCallByCard(ctx context.Context, cardID string) (BotCall, error)
	// CountBotCalls 返回凭某条消息直接执行的次数与发出的卡片数。
	CountBotCalls(ctx context.Context, messageID string) (direct, cards int, err error)
	// CountRecentAutoCalls 返回自 since 起某机器人在某房间对该功能按自动规则执行的次数，用于防死循环限流。
	CountRecentAutoCalls(ctx context.Context, roomID, bot, function string, since time.Time) (int, error)
	// ListBotCalls 按时间倒序返回机器人最近的执行记录。
	ListBotCalls(ctx context.Context, bot string, limit int) ([]BotCall, error)
	// ListCallBots 返回有执行记录的机器人。
	ListCallBots(ctx context.Context) ([]string, error)
	PutCard(ctx context.Context, c Card) error
	GetCard(ctx context.Context, id string) (Card, error)
	// ListOpenCards 返回房间里符合条件且尚无结果的卡片。
	ListOpenCards(ctx context.Context, roomID string, filter OpenCardFilter) ([]Card, error)
	// ListExpiredCards 返回到期仍未答复的卡片。
	ListExpiredCards(ctx context.Context, now time.Time) ([]Card, error)
	// ListDueCards 返回已答复、等待执行且退避已到期的卡片。
	ListDueCards(ctx context.Context, now time.Time) ([]Card, error)
}
