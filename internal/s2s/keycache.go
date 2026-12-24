package s2s

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// 公钥缓存参数（ADR-0002）。
const (
	maxKeyCacheTTL     = time.Hour
	minForcedRefresh   = 30 * time.Second
	maxWellKnownBytes  = 64 << 10
	defaultKeyCacheTTL = time.Hour
)

// ErrKeyNotFound 表示对端没有发布可用于验签的该 kid。
var ErrKeyNotFound = errors.New("s2s: key not found")

type peerEntry struct {
	keys         map[string]store.PeerKey
	capabilities []string
	expiresAt    time.Time
	lastFetch    time.Time
}

// KeyCache 缓存对端 well-known 中的公钥与能力，命中未知 kid 时按域名限流强制刷新。
type KeyCache struct {
	peers *Peers
	http  *http.Client
	store store.Store
	now   func() time.Time

	mu      sync.Mutex
	entries map[string]*peerEntry
	// fetching 合并同一域名的并发刷新请求。
	fetching map[string]chan struct{}
}

// NewKeyCache 创建公钥缓存。
func NewKeyCache(peers *Peers, httpClient *http.Client, st store.Store, now func() time.Time) *KeyCache {
	return &KeyCache{peers: peers, http: httpClient, store: st, now: now, entries: map[string]*peerEntry{}, fetching: map[string]chan struct{}{}}
}

// Key 返回 domain 的 kid 公钥；缓存过期或未知 kid 时刷新 well-known。
func (c *KeyCache) Key(ctx context.Context, domain, kid string) (ed25519.PublicKey, error) {
	now := c.now()
	entry, err := c.entry(ctx, domain, false)
	if err != nil {
		return nil, err
	}
	k, ok := entry.keys[kid]
	if !ok {
		c.mu.Lock()
		canForce := now.Sub(entry.lastFetch) >= minForcedRefresh
		c.mu.Unlock()
		if !canForce {
			return nil, ErrKeyNotFound
		}
		if entry, err = c.entry(ctx, domain, true); err != nil {
			return nil, err
		}
		if k, ok = entry.keys[kid]; !ok {
			return nil, ErrKeyNotFound
		}
	}
	if !usableKey(k, now) {
		return nil, ErrKeyNotFound
	}
	return ed25519.PublicKey(k.PublicKey), nil
}

// usableKey 判断公钥此刻是否在有效期内；生效时间容忍 5 分钟时钟误差。
func usableKey(k store.PeerKey, now time.Time) bool {
	return (k.NotBefore.IsZero() || !now.Add(5*time.Minute).Before(k.NotBefore)) && (k.ExpiresAt.IsZero() || now.Before(k.ExpiresAt))
}

// decodeKeys 解析 well-known 中可用于验签的公钥，跳过格式不合规或已停用的条目。
func decodeKeys(domain string, published []protocol.WellKnownKey, now time.Time) map[string]store.PeerKey {
	out := make(map[string]store.PeerKey, len(published))
	for _, k := range published {
		pub, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.PublicKey, "="))
		if err != nil || len(pub) != ed25519.PublicKeySize || k.Alg != keys.AlgEd25519 || !fedid.ValidKID(k.KID) {
			continue
		}
		if k.Status != keys.StatusActive && k.Status != keys.StatusVerifyOnly {
			continue
		}
		out[k.KID] = store.PeerKey{Domain: domain, KID: k.KID, PublicKey: pub, Status: k.Status, NotBefore: k.NotBefore, ExpiresAt: k.ExpiresAt, FetchedAt: now}
	}
	return out
}

// Capabilities 返回对端声明的能力（可能为陈旧缓存）。
// 数据库只缓存公钥：重启后从库中恢复的条目没有能力信息，此时重新抓取 well-known。
func (c *KeyCache) Capabilities(ctx context.Context, domain string) ([]string, error) {
	entry, err := c.entry(ctx, domain, false)
	if err == nil && entry.capabilities == nil {
		entry, err = c.entry(ctx, domain, true)
	}
	if err != nil {
		return nil, err
	}
	return entry.capabilities, nil
}

func (c *KeyCache) entry(ctx context.Context, domain string, force bool) (*peerEntry, error) {
	for {
		now := c.now()
		c.mu.Lock()
		e := c.entries[domain]
		if e != nil && !force && now.Before(e.expiresAt) {
			c.mu.Unlock()
			return e, nil
		}
		if wait, busy := c.fetching[domain]; busy {
			c.mu.Unlock()
			select {
			case <-wait:
				force = false
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		c.fetching[domain] = done
		c.mu.Unlock()

		fresh, err := c.load(ctx, domain, e == nil && !force)
		c.mu.Lock()
		delete(c.fetching, domain)
		close(done)
		if err == nil {
			c.entries[domain] = fresh
		}
		c.mu.Unlock()
		if err != nil {
			// 刷新失败时，未过期太久的旧条目仍可用于验签，避免对端 well-known 短暂不可达导致全部请求被拒。
			if e != nil && now.Sub(e.expiresAt) < 24*time.Hour {
				return e, nil
			}
			return nil, err
		}
		return fresh, nil
	}
}

// load 优先使用数据库中未过期的缓存（进程重启后），否则抓取 well-known 并持久化。
func (c *KeyCache) load(ctx context.Context, domain string, allowStored bool) (*peerEntry, error) {
	now := c.now()
	if allowStored && c.store != nil {
		var stored []store.PeerKey
		if err := c.store.View(ctx, func(tx store.Tx) error {
			var err error
			stored, err = tx.ListPeerKeys(ctx, domain)
			return err
		}); err == nil && len(stored) > 0 && now.Sub(stored[0].FetchedAt) < maxKeyCacheTTL {
			e := &peerEntry{keys: map[string]store.PeerKey{}, expiresAt: stored[0].FetchedAt.Add(maxKeyCacheTTL), lastFetch: stored[0].FetchedAt}
			for _, k := range stored {
				e.keys[k.KID] = k
			}
			return e, nil
		}
	}

	wk, ttl, err := c.FetchWellKnown(ctx, domain)
	if err != nil {
		return nil, err
	}
	e := &peerEntry{keys: decodeKeys(domain, wk.Keys, now), capabilities: append([]string{}, wk.Capabilities...), expiresAt: now.Add(ttl), lastFetch: now}
	if c.store != nil {
		persisted := slices.Collect(maps.Values(e.keys))
		_ = c.store.Update(ctx, func(tx store.Tx) error { return tx.ReplacePeerKeys(ctx, domain, persisted) })
	}
	return e, nil
}

// FetchWellKnown 抓取并校验对端 well-known 文档，返回缓存时长。
func (c *KeyCache) FetchWellKnown(ctx context.Context, domain string) (protocol.WellKnown, time.Duration, error) {
	peer, ok := c.peers.Get(domain)
	if !ok {
		return protocol.WellKnown{}, 0, fmt.Errorf("peer %s is not allowed", domain)
	}
	return fetchWellKnown(ctx, c.http, peer.Endpoint.String(), domain)
}

func fetchWellKnown(ctx context.Context, client *http.Client, origin, domain string) (protocol.WellKnown, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+protocol.WellKnownPath, nil) //nolint:gosec // origin 是白名单端点；对接申请的域名由 Discovery 的客户端拒绝非公网地址。
	if err != nil {
		return protocol.WellKnown{}, 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req) //nolint:gosec // 同上。
	if err != nil {
		return protocol.WellKnown{}, 0, fmt.Errorf("fetch well-known from %s: %w", domain, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWellKnownBytes+1))
	if err != nil {
		return protocol.WellKnown{}, 0, err
	}
	if resp.StatusCode != http.StatusOK || len(raw) > maxWellKnownBytes {
		return protocol.WellKnown{}, 0, fmt.Errorf("well-known from %s: status %d", domain, resp.StatusCode)
	}
	var wk protocol.WellKnown
	if err := json.Unmarshal(raw, &wk); err != nil {
		return protocol.WellKnown{}, 0, fmt.Errorf("well-known from %s: %w", domain, err)
	}
	if wk.Server != domain {
		return protocol.WellKnown{}, 0, fmt.Errorf("well-known from %s declares server %q", domain, wk.Server)
	}
	return wk, cacheTTL(resp.Header.Get("Cache-Control")), nil
}

// cacheTTL 解析 Cache-Control 的 max-age，上限 1 小时。
func cacheTTL(header string) time.Duration {
	for part := range strings.SplitSeq(header, ",") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "max-age="); ok {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				return min(time.Duration(n)*time.Second, maxKeyCacheTTL)
			}
		}
	}
	return defaultKeyCacheTTL
}
