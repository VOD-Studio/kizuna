package s2s

import (
	"math"
	"sync"
	"time"

	"github.com/VOD-Studio/kizuna/internal/config"
)

// 入站 S2S 端点分组与单用户提交限流标识（ADR-0011）。
const (
	GroupSubmit     = "submit"
	GroupDeliver    = "deliver"
	GroupBackfill   = "backfill"
	GroupEphemeral  = "ephemeral"
	GroupMedia      = "media"
	GroupProfile    = "profile"
	GroupUserSubmit = "user_submit"
)

type bucketState struct {
	tokens   float64
	lastTime time.Time
}

// TokenBucketLimiter 是按字符串键隔离的进程内令牌桶限流器。
type TokenBucketLimiter struct {
	rate  float64
	burst float64
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucketState
}

// NewTokenBucketLimiter 创建按 key 隔离的令牌桶限流器；rate<=0 或 burst<=0 时返回 nil（不限流）。
func NewTokenBucketLimiter(rate float64, burst int, now func() time.Time) *TokenBucketLimiter {
	if rate <= 0 || burst < 1 {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return &TokenBucketLimiter{
		rate:    rate,
		burst:   float64(burst),
		now:     now,
		buckets: make(map[string]*bucketState),
	}
}

// Allow 尝试为 key 消耗 1 枚令牌；超限时返回 false 及距下一枚可用令牌的准确等待时长。
func (l *TokenBucketLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.buckets) >= 8192 {
		// 懒清理长期未活动且已满桶的键，避免内存无限增长。
		idleThreshold := time.Duration(math.Ceil(l.burst/l.rate*float64(time.Second))) + time.Minute
		for k, b := range l.buckets {
			if now.Sub(b.lastTime) >= idleThreshold {
				delete(l.buckets, k)
			}
		}
	}

	b, ok := l.buckets[key]
	if !ok {
		b = &bucketState{tokens: l.burst, lastTime: now}
		l.buckets[key] = b
	} else {
		if elapsed := now.Sub(b.lastTime); elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed.Seconds()*l.rate)
			b.lastTime = now
		}
	}

	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return true, 0
	}
	deficit := 1.0 - b.tokens
	waitSec := deficit / l.rate
	wait := time.Duration(math.Ceil(waitSec * float64(time.Second)))
	if wait < time.Second {
		wait = time.Second
	}
	return false, wait
}

// GroupLimiter 按 (peer_domain, endpoint_group) 独立执行入站限流，各分组配额互不干扰（ADR-0011）。
type GroupLimiter struct {
	groups  map[string]*TokenBucketLimiter
	onLimit func(group string)
}

// NewGroupLimiter 按配置构建六组 S2S 入站限流器。
func NewGroupLimiter(cfg config.RateLimit, now func() time.Time, onLimit func(group string)) *GroupLimiter {
	return &GroupLimiter{
		groups: map[string]*TokenBucketLimiter{
			GroupSubmit:    NewTokenBucketLimiter(cfg.Submit.Rate, cfg.Submit.Burst, now),
			GroupDeliver:   NewTokenBucketLimiter(cfg.Deliver.Rate, cfg.Deliver.Burst, now),
			GroupBackfill:  NewTokenBucketLimiter(cfg.Backfill.Rate, cfg.Backfill.Burst, now),
			GroupEphemeral: NewTokenBucketLimiter(cfg.Ephemeral.Rate, cfg.Ephemeral.Burst, now),
			GroupMedia:     NewTokenBucketLimiter(cfg.Media.Rate, cfg.Media.Burst, now),
			GroupProfile:   NewTokenBucketLimiter(cfg.Profile.Rate, cfg.Profile.Burst, now),
		},
		onLimit: onLimit,
	}
}

// Allow 检查对端 peer 在分组 group 内是否还有可用配额。
func (g *GroupLimiter) Allow(peer, group string) (bool, time.Duration) {
	if g == nil {
		return true, 0
	}
	lim := g.groups[group]
	if lim == nil {
		return true, 0
	}
	ok, wait := lim.Allow(peer)
	if !ok && g.onLimit != nil {
		g.onLimit(group)
	}
	return ok, wait
}
