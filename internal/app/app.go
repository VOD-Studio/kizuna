// Package app 按配置装配边车的全部组件并运行服务器间监听与本地监听。
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/media"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store/sqlite"
)

// App 是一个完整装配的边车实例。
type App struct {
	cfg     *config.Config
	log     *slog.Logger
	now     func() time.Time
	db      *sqlite.DB
	keys    *keys.Manager
	peers   *s2s.Peers
	media   *media.Proxy
	metrics *federation.Metrics
	engine  *federation.Engine
	manage  *manage
	public  http.Handler
	local   http.Handler
}

// Option 调整装配（测试用）。
type Option func(*options)

type options struct {
	now func() time.Time
}

// WithClock 注入时钟。
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// New 按配置装配边车：打开存储、加载密钥、建立对端白名单与客户端、创建联邦引擎与两个监听的路由。
func New(ctx context.Context, cfg *config.Config, log *slog.Logger, opts ...Option) (*App, error) {
	o := options{now: time.Now}
	for _, opt := range opts {
		opt(&o)
	}
	db, err := sqlite.Open(ctx, cfg.Storage.Path)
	if err != nil {
		return nil, err
	}
	km, err := keys.NewManager(cfg.Keys.File)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("load keys (run `kizuna keys init` first): %w", err)
	}
	peers, err := s2s.NewPeers(cfg.Peers)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	publicOrigin, err := url.Parse(cfg.Server.PublicURL)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	httpClient := s2s.NewHTTPClient(cfg.Tuning.RequestTimeout)
	keyCache := s2s.NewKeyCache(peers, httpClient, db, o.now)
	remote := s2s.NewClient(peers, s2s.NewSigner(cfg.Server.Domain, km, o.now), httpClient)
	siteClient := site.NewClient(cfg.Site.AdapterURL, cfg.Site.Secret, cfg.Tuning.OutboxWait+cfg.Tuning.RequestTimeout)
	metrics := federation.NewMetrics()
	proxyBase := cfg.Media.ProxyBaseURL
	if proxyBase == "" {
		proxyBase = defaultLocalBaseURL(cfg.Server.LocalListen)
	}
	mediaProxy := media.New(media.Options{
		Domain:        cfg.Server.Domain,
		Secret:        cfg.Site.Secret,
		ProxyBaseURL:  proxyBase,
		PublicURL:     cfg.Media.PublicURL,
		CacheDir:      cfg.Media.CacheDir,
		FetchTimeout:  cfg.Media.FetchTimeout,
		URLTTL:        cfg.Media.URLTTL,
		MaxFileBytes:  cfg.Media.MaxFileBytes,
		MaxCacheBytes: cfg.Media.MaxCacheBytes,
		AllowedMIME:   cfg.Media.AllowedMIME,
		Local:         siteClient,
		Remote:        remote,
		Peers:         peers,
		Now:           o.now,
		OnMetric:      metrics.ObserveMedia,
	})
	engine := federation.New(federation.Options{
		Domain: cfg.Server.Domain, Peers: peers.Domains(), PeerSet: peers, Media: mediaProxy, Metrics: metrics,
		Store: db, Site: siteClient, Remote: remote, PeerCapabilities: keyCache.Capabilities, Log: log,
		Now: o.now, OutboxWait: cfg.Tuning.OutboxWait, RetryBase: cfg.Tuning.RetryBase, RetryMax: cfg.Tuning.RetryMax,
		ProfileRefreshTTL: cfg.Tuning.ProfileRefreshTTL,
		DraftMaxFPS:       cfg.Tuning.DraftMaxFPS,
		DraftMaxBytes:     cfg.Tuning.DraftMaxBytes,
		Limits:            cfg.Limits,
		UserSubmitRate:    cfg.RateLimit.UserSubmit.Rate,
		UserSubmitBurst:   cfg.RateLimit.UserSubmit.Burst,
		KnockTTL:          cfg.Tuning.KnockTTL,
		MaxPeerRequests:   cfg.Peering.MaxPending,
	})

	a := &App{cfg: cfg, log: log, now: o.now, db: db, keys: km, peers: peers, media: mediaProxy, metrics: metrics, engine: engine, manage: newManage(cfg.Site.Secret, o.now)}
	verifier := s2s.NewVerifier(publicOrigin, peers, keyCache, o.now)
	verifier.SetBlockedHook(func(domain string) {
		metrics.ObserveBlocked("server")
		log.Warn("dropped S2S request from blocked server", "peer", domain)
	})
	s2sServer := s2s.NewServer(verifier, engine, a.wellKnown, log)
	s2sServer.SetRateLimiter(s2s.NewGroupLimiter(cfg.RateLimit, o.now, metrics.ObserveRateLimited))
	if cfg.Peering.AcceptRequests {
		s2sServer.SetPeeringGate(&s2s.PeeringGate{
			Discovery: s2s.NewDiscovery(cfg.Peering.InsecureDomains, min(cfg.Tuning.RequestTimeout, 10*time.Second)),
			Limiter:   s2s.NewTokenBucketLimiter(cfg.Peering.Rate, cfg.Peering.Burst, o.now),
			OnLimited: metrics.ObserveRateLimited,
		})
	}
	a.public = a.publicRoutes(s2sServer.Routes())
	a.local = a.localRoutes()
	return a, nil
}

func defaultLocalBaseURL(localListen string) string {
	host, port, err := net.SplitHostPort(localListen)
	if err != nil {
		return "http://127.0.0.1:8449"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Engine 返回联邦引擎（测试与运维用）。
func (a *App) Engine() *federation.Engine { return a.engine }

// MediaHandler 返回面向独立媒体域名暴露的纯签名媒体处理器。
func (a *App) MediaHandler() http.Handler { return a.media.PublicHandler() }

func (a *App) wellKnown() protocol.WellKnown {
	limits := &protocol.WellKnownLimits{
		MaxRoomNameBytes:    a.cfg.Limits.MaxRoomNameBytes,
		MaxRoomTopicBytes:   a.cfg.Limits.MaxRoomTopicBytes,
		MaxMessageBodyBytes: a.cfg.Limits.MaxMessageBodyBytes,
		MaxMediaFileBytes:   a.media.MaxFileBytes(),
		AllowedMediaMIME:    a.media.AllowedMIME(),
		UserSubmitRate:      a.cfg.RateLimit.UserSubmit.Rate,
		UserSubmitBurst:     a.cfg.RateLimit.UserSubmit.Burst,
	}
	return s2s.BuildWellKnownWithLimits(a.cfg.Server.Domain, a.cfg.Server.PublicURL, a.keys, a.engine.Capabilities(), limits, a.now())
}

// Run 运行边车直到 ctx 取消。publicLn 与 localLn 为 nil 时按配置地址监听。
func (a *App) Run(ctx context.Context, publicLn, localLn net.Listener) error {
	defer a.db.Close()
	defer a.media.Close()
	if insecure := a.cfg.InsecurePeers(); len(insecure) > 0 {
		a.log.Warn("plain HTTP is allowed for some peers; use only during integration (ADR-0006)", "peers", insecure)
	}
	if insecure := a.cfg.Peering.InsecureDomains; a.cfg.Peering.AcceptRequests && len(insecure) > 0 {
		a.log.Warn("peering requests of some domains are verified over plain HTTP; use only during integration (ADR-0006)", "domains", insecure)
	}
	var (
		err error
		lc  net.ListenConfig
	)
	if publicLn == nil {
		if publicLn, err = lc.Listen(ctx, "tcp", a.cfg.Server.Listen); err != nil {
			return err
		}
	}
	if localLn == nil {
		if localLn, err = lc.Listen(ctx, "tcp", a.cfg.Server.LocalListen); err != nil {
			_ = publicLn.Close()
			return err
		}
	}

	var mediaLn net.Listener
	if a.cfg.Media.Listen != "" {
		if mediaLn, err = lc.Listen(ctx, "tcp", a.cfg.Media.Listen); err != nil {
			_ = publicLn.Close()
			_ = localLn.Close()
			return err
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	trackers := []*connTracker{newConnTracker(), newConnTracker()}
	servers := []*http.Server{
		{Handler: a.public, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: time.Minute, IdleTimeout: 2 * time.Minute, ConnState: trackers[0].hook},
		{Handler: a.local, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, ConnState: trackers[1].hook},
	}
	listeners := []net.Listener{publicLn, localLn}
	if mediaLn != nil {
		mt := newConnTracker()
		trackers = append(trackers, mt)
		servers = append(servers, &http.Server{
			Handler: a.media.PublicHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, ConnState: mt.hook,
		})
		listeners = append(listeners, mediaLn)
	}
	errs := make(chan error, len(servers)+2)
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Go(func() {
			if err := srv.Serve(listeners[i]); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- err
				cancel()
			}
		})
	}
	wg.Go(func() {
		if err := a.engine.Run(ctx); err != nil {
			errs <- err
			cancel()
		}
	})
	wg.Go(func() { a.runKeyReload(ctx) })
	wg.Go(func() { a.runSnapshots(ctx) })
	a.log.Info("kizuna sidecar started", "domain", a.cfg.Server.Domain, "public", publicLn.Addr().String(), "local", localLn.Addr().String())

	<-ctx.Done()
	// ctx 已取消；优雅停机需要一个仍然有效、带超时的上下文。
	shutdown, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	var stopping sync.WaitGroup
	for _, srv := range servers {
		stopping.Go(func() { _ = srv.Shutdown(shutdown) })
	}
	stopped := make(chan struct{})
	go func() { stopping.Wait(); close(stopped) }()
	// 已建立但尚未发出请求的连接（客户端连接池的预拨连接）没有进行中的工作，
	// http.Server 却要等它们 5 秒才视为空闲；在停机完成前持续关闭它们，进行中的请求仍按优雅停机等待完成。
	for drained := false; !drained; {
		for _, t := range trackers {
			t.closeNew()
		}
		select {
		case <-stopped:
			drained = true
		case <-time.After(100 * time.Millisecond):
		}
	}
	wg.Wait()
	close(errs)
	var first error
	for err := range errs {
		if first == nil {
			first = err
		}
	}
	a.log.Info("kizuna sidecar stopped")
	return first
}

// connTracker 记录连接状态，用于停机时关闭尚未发出请求的连接。
type connTracker struct {
	mu    sync.Mutex
	conns map[net.Conn]http.ConnState
}

func newConnTracker() *connTracker { return &connTracker{conns: map[net.Conn]http.ConnState{}} }

func (t *connTracker) hook(c net.Conn, state http.ConnState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if state == http.StateClosed || state == http.StateHijacked {
		delete(t.conns, c)
		return
	}
	t.conns[c] = state
}

func (t *connTracker) closeNew() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for c, state := range t.conns {
		if state == http.StateNew {
			_ = c.Close()
		}
	}
}

// runKeyReload 定期检查密钥文件，完成轮换无需重启。
func (a *App) runKeyReload(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if changed, err := a.keys.ReloadIfChanged(); err != nil {
				a.log.Error("reload key set failed; keeping the previous keys", "error", err)
			} else if changed {
				kid, _ := a.keys.Signer()
				a.log.Info("key set reloaded", "active_kid", kid)
			}
		}
	}
}

// runSnapshots 按间隔生成 VACUUM INTO 快照并只保留最新的若干份。
func (a *App) runSnapshots(ctx context.Context) {
	cfg := a.cfg.Storage.Snapshot
	if cfg.Dir == "" {
		return
	}
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := a.Snapshot(ctx); err != nil {
				a.log.Error("snapshot failed", "error", err)
			}
		}
	}
}

// Snapshot 立即生成一份快照并清理超出保留数量的旧快照。
func (a *App) Snapshot(ctx context.Context) error {
	cfg := a.cfg.Storage.Snapshot
	if cfg.Dir == "" {
		return errors.New("storage.snapshot.dir is not configured")
	}
	path := filepath.Join(cfg.Dir, "kizuna-"+a.now().UTC().Format("20060102T150405.000Z")+".db")
	if err := a.db.Snapshot(ctx, path); err != nil {
		return err
	}
	a.log.Info("snapshot written", "path", path)
	entries, err := os.ReadDir(cfg.Dir)
	if err != nil {
		return err
	}
	var snaps []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "kizuna-") && strings.HasSuffix(e.Name(), ".db") {
			snaps = append(snaps, e.Name())
		}
	}
	sort.Strings(snaps)
	for len(snaps) > cfg.Keep {
		if err := os.Remove(filepath.Join(cfg.Dir, snaps[0])); err != nil {
			return err
		}
		snaps = snaps[1:]
	}
	return nil
}
