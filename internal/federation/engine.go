// Package federation 是边车的联邦引擎：消费站点发件箱、持有方定序、镜像方提交、投递与补发、
// 按序应用到本地站点，以及服务器间协议端点的业务处理。
//
// 可靠性模型：一切进入本服务器的事件都先在同一个 SQLite 事务里落库并推进游标，再由后台工作者
// 异步执行网络操作（投递、提交、补发、写入站点）。网络失败只会推迟、不会丢失；所有写入都按事件 ID 幂等。
package federation

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/media"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// Site 是引擎依赖的站点适配接口子集（由 site.Client 实现）。
type Site interface {
	Capabilities(ctx context.Context) (adapterv1.CapabilitiesResponse, error)
	PollOutbox(ctx context.Context, after string, limit int, wait time.Duration) (adapterv1.OutboxResponse, error)
	UpsertShadowUser(ctx context.Context, req adapterv1.UpsertShadowUserRequest) (adapterv1.ShadowUser, error)
	ListShadowUsers(ctx context.Context, after string, limit int) (adapterv1.ShadowUserListResponse, error)
	AnonymizeShadowUser(ctx context.Context, federationID string, req adapterv1.AnonymizeShadowUserRequest) (adapterv1.ShadowUser, error)
	UpsertMirrorRoom(ctx context.Context, req adapterv1.UpsertMirrorRoomRequest) (adapterv1.MirrorRoom, error)
	WriteMessage(ctx context.Context, localRoomID string, req adapterv1.WriteMessageRequest) (adapterv1.MessageRecord, error)
	AckMessage(ctx context.Context, localRoomID string, req adapterv1.AckMessageRequest) (adapterv1.MessageRecord, error)
	RejectMessage(ctx context.Context, localRoomID string, req adapterv1.RejectMessageRequest) error
	EditMessage(ctx context.Context, localRoomID, federationID string, req adapterv1.EditMessageRequest) (adapterv1.MessageRecord, error)
	RedactMessage(ctx context.Context, localRoomID, federationID string, req adapterv1.RedactMessageRequest) (adapterv1.MessageRecord, error)
	SetReaction(ctx context.Context, localRoomID, federationID string, req adapterv1.SetReactionRequest) (adapterv1.ReactionRecord, error)
	ListRoomMessages(ctx context.Context, localRoomID, after string, limit int) (adapterv1.MessageListResponse, error)
	ApplyMemberChange(ctx context.Context, localRoomID, target string, req adapterv1.MemberChangeRequest) (adapterv1.RoomMember, error)
	UpdateRoomState(ctx context.Context, localRoomID string, req adapterv1.UpdateRoomStateRequest) (adapterv1.Room, error)
	UpdateReadReceipt(ctx context.Context, localRoomID string, req adapterv1.UpdateReadReceiptRequest) (adapterv1.ReadReceipt, error)
	PushEphemeral(ctx context.Context, localRoomID string, req adapterv1.EphemeralEventRequest) error
	GetLocalUser(ctx context.Context, localUserID string) (adapterv1.LocalUser, error)
	ListBotCommands(ctx context.Context, localUserID, localRoomID string) (adapterv1.BotCommandListResponse, error)
	ListBotFunctions(ctx context.Context) (adapterv1.BotFunctionListResponse, error)
	PreviewBotFunction(ctx context.Context, name string, call adapterv1.BotFunctionCall) (adapterv1.BotFunctionPreview, error)
	ExecuteBotFunction(ctx context.Context, name string, call adapterv1.BotFunctionCall) (adapterv1.BotFunctionResult, error)
	ListFederatedRooms(ctx context.Context, after string, limit int) (adapterv1.RoomListResponse, error)
	GetRoom(ctx context.Context, localRoomID string) (adapterv1.Room, error)
	ListRoomMembers(ctx context.Context, localRoomID string) (adapterv1.RoomMemberListResponse, error)
	EnableFederation(ctx context.Context, localRoomID string, req adapterv1.EnableFederationRequest) (adapterv1.Room, error)
	ContinueRoom(ctx context.Context, localRoomID string, req adapterv1.ContinueRoomRequest) (adapterv1.Room, error)
	SetRoomSuccessor(ctx context.Context, localRoomID string, req adapterv1.SetRoomSuccessorRequest) (adapterv1.Room, error)
	DisableFederation(ctx context.Context, localRoomID, actorLocalUserID string) (adapterv1.Room, error)
	OpenDirectMessage(ctx context.Context, req adapterv1.OpenDirectMessageRequest) (adapterv1.Room, error)
	PushKnock(ctx context.Context, localRoomID string, req adapterv1.KnockRequest) error
	PushKnockResult(ctx context.Context, req adapterv1.KnockResultRequest) error
}

// Remote 是引擎依赖的服务器间客户端（由 s2s.Client 实现）；返回的错误应为 *protocol.Error。
type Remote interface {
	Submit(ctx context.Context, owner, room string, ev protocol.Event) (protocol.Event, error)
	SubmitBatch(ctx context.Context, owner string, events []protocol.Event) (protocol.SubmitBatchResponse, error)
	Deliver(ctx context.Context, peer string, events []protocol.Event) (protocol.DeliverResponse, error)
	Backfill(ctx context.Context, owner, room string, after int64, limit int) (protocol.BackfillResponse, error)
	Profile(ctx context.Context, user string) (protocol.Profile, error)
	SendEphemeral(ctx context.Context, peer string, ev protocol.EphemeralEvent) error
	DMOpen(ctx context.Context, peer string, req protocol.DMOpenRequest) (protocol.DMOpenResponse, error)
	Knock(ctx context.Context, owner, room string, req protocol.KnockRequest) (protocol.KnockResponse, error)
	Transfer(ctx context.Context, peer, room string, req protocol.TransferRequest) (protocol.TransferResponse, error)
	KnockResult(ctx context.Context, peer string, req protocol.KnockResult) error
	Directory(ctx context.Context, peer, after string, limit int) (protocol.DirectoryResponse, error)
	BotCommands(ctx context.Context, peer, room, user string) (protocol.BotCommandsResponse, error)
	BotGrants(ctx context.Context, peer, bot, room string) (protocol.GrantState, error)
	RequestBotGrants(ctx context.Context, peer, bot string, req protocol.GrantRequest) (protocol.GrantState, error)
	WithdrawBotGrants(ctx context.Context, peer, bot, room, by string) (protocol.GrantState, error)
	ReleaseBotGrants(ctx context.Context, peer, bot string, req protocol.GrantReleaseRequest) (protocol.GrantState, error)
	CallBotFunction(ctx context.Context, peer, bot string, req protocol.CallRequest) (protocol.CallState, error)
	PeeringRequest(ctx context.Context, peer string, req protocol.PeeringRequest) (protocol.PeeringResponse, error)
}

// Options 配置联邦引擎。
type Options struct {
	// Domain 是本服务器的联邦域名。
	Domain string
	// Peers 是白名单对端域名；每个对端有独立的投递、提交与补发工作者。
	Peers   []string
	PeerSet *s2s.Peers
	Media   *media.Proxy
	Metrics *Metrics
	Store   store.Store
	Site    Site
	Remote  Remote
	// PeerCapabilities 返回对端 well-known 声明的能力；为 nil 时视为对端未声明任何可选能力。
	PeerCapabilities func(ctx context.Context, domain string) ([]string, error)
	Log              *slog.Logger
	// Now 返回当前时间，测试可注入。
	Now func() time.Time
	// OutboxWait 是发件箱长轮询等待时间。
	OutboxWait time.Duration
	// RetryBase 与 RetryMax 是指数退避的初始与最大间隔。
	RetryBase time.Duration
	RetryMax  time.Duration
	// ProfileRefreshTTL 是远端影子用户资料的定期重拉周期，默认 6h。
	ProfileRefreshTTL time.Duration
	// DraftMaxFPS 是流式草稿出站节流上限（帧/秒），默认 4。
	DraftMaxFPS float64
	// DraftMaxBytes 是流式草稿累计全文上限（字节），默认 48 KiB。
	DraftMaxBytes int
	// Limits 是持有方内容字节上限配置（默认 0 不设限，ADR-0011）。
	Limits config.Limits
	// UserSubmitRate 与 UserSubmitBurst 是持有方单用户提交令牌桶参数（0 表示不限流，ADR-0011）。
	UserSubmitRate  float64
	UserSubmitBurst int
	// KnockTTL 是持有方保留待审入群申请的时长，默认 7 天（ADR-0015）。
	KnockTTL time.Duration
	// MaxPeerRequests 是待审对接申请的数量上限，默认 100（ADR-0014）。
	MaxPeerRequests int
}

// Engine 是联邦引擎。
type Engine struct {
	domain            string
	peersMu           sync.RWMutex
	peers             []string
	peerSet           *s2s.Peers
	media             *media.Proxy
	metrics           *Metrics
	store             store.Store
	site              Site
	remote            Remote
	peerCaps          func(ctx context.Context, domain string) ([]string, error)
	log               *slog.Logger
	now               func() time.Time
	wait              time.Duration
	base              time.Duration
	max               time.Duration
	profileRefreshTTL time.Duration
	drafts            *draftManager
	limits            config.Limits
	userSubmitLimiter *s2s.TokenBucketLimiter

	knockTTL        time.Duration
	maxPeerRequests int

	knockWake    chan struct{}
	transferWake chan struct{}
	applyWake    chan struct{}
	cardWake     chan struct{}
	refreshWake  chan struct{}
	deliverWake  map[string]chan struct{}
	submitWake   map[string]chan struct{}
	backfillWake map[string]chan struct{}
	peerCancel   map[string]context.CancelFunc
	runCtx       context.Context
	peerWG       sync.WaitGroup

	waker outboxWaker

	capsMu    sync.RWMutex
	siteCaps  []string
	siteKnown bool
	// siteErr 记录站点适配接口最近一次能力查询的结果，供健康检查使用。
	siteErr error
}

// New 创建引擎；调用 Run 启动后台工作者。
func New(o Options) *Engine {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Metrics == nil {
		o.Metrics = NewMetrics()
	}
	profileTTL := o.ProfileRefreshTTL
	if profileTTL <= 0 {
		profileTTL = 6 * time.Hour
	}
	draftFPS := o.DraftMaxFPS
	if draftFPS <= 0 {
		draftFPS = 4
	}
	draftMaxBytes := o.DraftMaxBytes
	if draftMaxBytes <= 0 {
		draftMaxBytes = 48 << 10
	}
	knockTTL := o.KnockTTL
	if knockTTL <= 0 {
		knockTTL = 7 * 24 * time.Hour
	}
	maxPeerRequests := o.MaxPeerRequests
	if maxPeerRequests <= 0 {
		maxPeerRequests = 100
	}
	nowFn := func() time.Time { return o.Now().UTC() }
	e := &Engine{
		domain: o.Domain, peers: slices.Clone(o.Peers), peerSet: o.PeerSet, media: o.Media, metrics: o.Metrics,
		store: o.Store, site: o.Site, remote: o.Remote, peerCaps: o.PeerCapabilities,
		log: o.Log, now: nowFn, wait: o.OutboxWait, base: o.RetryBase, max: o.RetryMax,
		profileRefreshTTL: profileTTL,
		drafts:            newDraftManager(draftFPS, draftMaxBytes),
		limits:            o.Limits,
		userSubmitLimiter: s2s.NewTokenBucketLimiter(o.UserSubmitRate, o.UserSubmitBurst, nowFn),
		knockTTL:          knockTTL,
		maxPeerRequests:   maxPeerRequests,
		knockWake:         make(chan struct{}, 1),
		transferWake:      make(chan struct{}, 1),
		cardWake:          make(chan struct{}, 1),
		applyWake:         make(chan struct{}, 1), refreshWake: make(chan struct{}, 1),
		deliverWake: map[string]chan struct{}{}, submitWake: map[string]chan struct{}{},
		backfillWake: map[string]chan struct{}{}, peerCancel: map[string]context.CancelFunc{},
	}
	for _, p := range e.peers {
		e.deliverWake[p] = make(chan struct{}, 1)
		e.submitWake[p] = make(chan struct{}, 1)
		e.backfillWake[p] = make(chan struct{}, 1)
	}
	return e
}

// Domain 返回本服务器域名。
func (e *Engine) Domain() string { return e.domain }

// Metrics 返回引擎的 Prometheus 指标收集器。
func (e *Engine) Metrics() *Metrics { return e.metrics }

// Run 启动全部后台工作者，阻塞到 ctx 取消。
func (e *Engine) Run(ctx context.Context) error {
	e.refreshCapabilities(ctx)
	if err := e.startup(ctx); err != nil {
		return err
	}
	e.peersMu.Lock()
	e.runCtx = ctx
	initialPeers := slices.Clone(e.peers)
	e.peersMu.Unlock()

	var wg sync.WaitGroup
	start := func(name string, fn func(context.Context)) {
		wg.Go(func() {
			defer e.log.Debug("worker stopped", "worker", name)
			fn(ctx)
		})
	}
	start("outbox", e.runOutbox)
	start("apply", func(ctx context.Context) { e.loop(ctx, e.applyWake, e.applyStep) })
	start("profiles", func(ctx context.Context) { e.loop(ctx, e.refreshWake, e.refreshProfilesStep) })
	start("knocks", func(ctx context.Context) { e.loop(ctx, e.knockWake, e.knockStep) })
	start("transfers", func(ctx context.Context) { e.loop(ctx, e.transferWake, e.transferStep) })
	start("cards", func(ctx context.Context) { e.loop(ctx, e.cardWake, e.cardStep) })
	start("capabilities", e.runCapabilityRefresh)
	start("maintenance", e.runMaintenance)
	for _, p := range initialPeers {
		e.ensurePeerWorkers(ctx, p)
	}
	<-ctx.Done()
	e.drafts.stopAll()
	e.peersMu.Lock()
	for p, cancel := range e.peerCancel {
		cancel()
		delete(e.peerCancel, p)
	}
	e.peersMu.Unlock()
	wg.Wait()
	e.peerWG.Wait()
	return nil
}

// ensurePeerWorkers 为指定对端域名按需创建唤醒通道并启动投递/提交/补发工作者。
func (e *Engine) ensurePeerWorkers(_ context.Context, peer string) { //nolint:contextcheck // 后台对端工作者生命周期绑定引擎 Run 上下文，而非单次 HTTP 请求上下文。
	e.peersMu.Lock()
	defer e.peersMu.Unlock()
	if !slices.Contains(e.peers, peer) {
		e.peers = append(e.peers, peer)
	}
	if _, ok := e.deliverWake[peer]; !ok {
		e.deliverWake[peer] = make(chan struct{}, 1)
		e.submitWake[peer] = make(chan struct{}, 1)
		e.backfillWake[peer] = make(chan struct{}, 1)
	}
	parent := e.runCtx
	if parent == nil {
		return
	}
	// pctx 故意派生自引擎生命周期上下文 parent。
	if _, running := e.peerCancel[peer]; running {
		return
	}
	pctx, cancel := context.WithCancel(parent) //nolint:gosec // cancel 保存在 e.peerCancel，由 stopPeerWorkers 或 Run 退出统一调用。
	e.peerCancel[peer] = cancel
	pipe := newPipeline()
	dw, sw, bw := e.deliverWake[peer], e.submitWake[peer], e.backfillWake[peer]
	e.peerWG.Go(func() { e.loop(pctx, dw, func(c context.Context) bool { return e.deliverStep(c, peer, pipe) }) })
	e.peerWG.Go(func() { e.loop(pctx, sw, func(c context.Context) bool { return e.submitStep(c, peer) }) })
	e.peerWG.Go(func() { e.loop(pctx, bw, func(c context.Context) bool { return e.backfillStep(c, peer) }) })
}

// stopPeerWorkers 停止指定对端的工作者。
func (e *Engine) stopPeerWorkers(peer string) {
	e.peersMu.Lock()
	defer e.peersMu.Unlock()
	if cancel, ok := e.peerCancel[peer]; ok {
		cancel()
		delete(e.peerCancel, peer)
	}
	e.peers = slices.DeleteFunc(e.peers, func(d string) bool { return d == peer })
}

// startup 在工作者启动前执行：必要时从站点重建映射，并标记所有镜像房间需要追平。
func (e *Engine) startup(ctx context.Context) error {
	var rooms int
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		rooms, _, _, err = tx.CountMappings(ctx)
		return err
	}); err != nil {
		return err
	}
	if rooms == 0 {
		if _, err := e.RebuildMappings(ctx); err != nil {
			// 站点暂时不可达时不阻止启动：映射会在首次需要时按房间状态重新建立。
			e.log.Warn("mapping rebuild at startup failed", "error", err)
		}
	}
	// 加载持久化的动态白名单对端与服务器屏蔽表，保持重启后状态一致。
	var (
		dynPeers []store.DynamicPeer
		blocks   []store.Block
	)
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		if dynPeers, err = tx.ListDynamicPeers(ctx); err != nil {
			return err
		}
		blocks, err = tx.ListBlocks(ctx)
		return err
	}); err != nil {
		return err
	}
	for _, dp := range dynPeers {
		if e.peerSet != nil {
			if err := e.peerSet.Add(config.Peer{Domain: dp.Domain, Endpoint: dp.Endpoint, AllowInsecureHTTP: dp.AllowInsecureHTTP}); err != nil {
				e.log.Warn("restore dynamic peer failed", "domain", dp.Domain, "error", err)
				continue
			}
		}
		e.ensurePeerWorkers(ctx, dp.Domain)
	}
	for _, b := range blocks {
		if b.Kind == store.BlockKindServer && e.peerSet != nil {
			e.peerSet.SetBlocked(b.Target, true)
		}
	}
	now := e.now()
	return e.store.Update(ctx, func(tx store.Tx) error {
		all, err := tx.ListRooms(ctx)
		if err != nil {
			return err
		}
		for _, r := range all {
			if r.Role == store.RoleMirror && r.State == store.RoomActive && !r.BackfillNeeded {
				r.BackfillNeeded, r.BackfillAttempts, r.BackfillNextAt, r.UpdatedAt = true, 0, time.Time{}, now
				if err := tx.UpdateRoom(ctx, r); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// loop 反复执行 step：有进展时立即继续，否则等待唤醒或轮询间隔（用于拾取到期的退避任务）。
func (e *Engine) loop(ctx context.Context, wake <-chan struct{}, step func(context.Context) bool) {
	tick := min(e.base, time.Second)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-timer.C:
		}
		for ctx.Err() == nil {
			if !step(ctx) {
				break
			}
		}
		timer.Reset(tick)
	}
}

func notify(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// wakeApply 在有新事件定序后唤醒写站点的工作者；其中可能有卡片答复，因此一并唤醒执行。
func (e *Engine) wakeApply() {
	notify(e.applyWake)
	notify(e.cardWake)
}

func (e *Engine) wakeDeliver(p string) {
	e.peersMu.RLock()
	ch := e.deliverWake[p]
	e.peersMu.RUnlock()
	notify(ch)
}

func (e *Engine) wakeSubmit(p string) {
	e.peersMu.RLock()
	ch := e.submitWake[p]
	e.peersMu.RUnlock()
	notify(ch)
}

func (e *Engine) wakeBackfill(p string) {
	e.peersMu.RLock()
	ch := e.backfillWake[p]
	e.peersMu.RUnlock()
	notify(ch)
}

// backoff 返回第 attempts 次失败后的等待时间：指数增长、上限 RetryMax、±20% 抖动。
func (e *Engine) backoff(attempts int) time.Duration {
	d := e.base
	for i := 1; i < attempts && d < e.max; i++ {
		d *= 2
	}
	d = min(d, e.max)
	jitter := time.Duration(float64(d) * (rand.Float64()*0.4 - 0.2)) //nolint:gosec // 抖动不需要密码学随机数。
	return d + jitter
}

// retryDelay 计算下一次重试等待时长：取指数退避与对端 Retry-After 的较大者（ADR-0011）。
func (e *Engine) retryDelay(attempts int, retryAfter time.Duration) time.Duration {
	return max(e.backoff(attempts), retryAfter)
}

// refreshCapabilities 查询站点能力；失败时保留上次结果。
func (e *Engine) refreshCapabilities(ctx context.Context) {
	caps, err := e.site.Capabilities(ctx)
	e.capsMu.Lock()
	defer e.capsMu.Unlock()
	e.siteErr = err
	if err != nil {
		e.log.Warn("site capabilities unavailable", "error", err)
		return
	}
	e.siteCaps, e.siteKnown = caps.Capabilities, true
}

// capabilityInterval 是站点正常时查询能力的间隔，capabilityRetryMax 是站点不可用时重试的最大间隔。
const (
	capabilityInterval = 5 * time.Minute
	capabilityRetryMax = 15 * time.Second
)

// runCapabilityRefresh 定期查询站点能力。就绪检查沿用最近一次结果，因此失败后很快重试，
// 站点重启完就能恢复就绪，不必等到下一次定期查询。
func (e *Engine) runCapabilityRefresh(ctx context.Context) {
	for failures := 0; ; {
		delay := capabilityInterval
		if e.SiteStatus() != nil {
			failures++
			delay = min(e.backoff(failures), capabilityRetryMax)
		} else {
			failures = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			e.refreshCapabilities(ctx)
		}
	}
}

// Capabilities 返回本服务器对外声明的能力：边车自身的传输能力，以及本版本已实现且站点也支持的能力。
func (e *Engine) Capabilities() []string {
	e.capsMu.RLock()
	defer e.capsMu.RUnlock()
	out := slices.Clone(protocol.SidecarCapabilities)
	for _, c := range protocol.Implemented {
		if slices.Contains(e.siteCaps, c) {
			out = append(out, c)
		}
	}
	return out
}

// peerCapable 判断对端是否声明了某能力；能力未知（well-known 不可达）时按不支持处理。
func (e *Engine) peerCapable(ctx context.Context, peer, capability string) bool {
	if e.peerCaps == nil {
		return false
	}
	caps, err := e.peerCaps(ctx, peer)
	return err == nil && slices.Contains(caps, capability)
}

// siteDeclares 判断站点适配接口是否声明了某能力，含只在本机使用、不对外声明的能力。
func (e *Engine) siteDeclares(capability string) bool {
	e.capsMu.RLock()
	defer e.capsMu.RUnlock()
	return slices.Contains(e.siteCaps, capability)
}

func (e *Engine) capable(capability string) bool {
	return slices.Contains(e.Capabilities(), capability)
}

// SiteStatus 返回站点适配接口最近一次能力查询的错误（nil 表示正常）。
func (e *Engine) SiteStatus() error {
	e.capsMu.RLock()
	defer e.capsMu.RUnlock()
	return e.siteErr
}

func (e *Engine) runMaintenance(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.closeExpiredPollsStep(ctx)
			e.closeExpiredCards(ctx)
			e.purgeKnocks(ctx)
			e.purgeTransfers(ctx)
			e.purgePeerRequests(ctx)
		}
	}
}

// deadLetter 记录一条死信；调用方负责在同一事务内推进游标。
func deadLetter(ctx context.Context, tx store.Tx, now time.Time, dl store.DeadLetter) error {
	dl.CreatedAt = now
	return tx.AddDeadLetter(ctx, dl)
}
