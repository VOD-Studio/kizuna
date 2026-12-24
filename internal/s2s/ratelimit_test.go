package s2s

import (
	"testing"
	"time"

	"github.com/VOD-Studio/kizuna/internal/config"
)

func TestTokenBucketLimiterRetryAfterAndRefill(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	lim := NewTokenBucketLimiter(0.5, 2, func() time.Time { return now }) // 1 token every 2s, burst 2

	if ok, wait := lim.Allow("peer-a"); !ok || wait != 0 {
		t.Fatalf("1st allow = (%v, %v), want (true, 0)", ok, wait)
	}
	if ok, wait := lim.Allow("peer-a"); !ok || wait != 0 {
		t.Fatalf("2nd allow = (%v, %v), want (true, 0)", ok, wait)
	}
	ok, wait := lim.Allow("peer-a")
	if ok || wait != 2*time.Second {
		t.Fatalf("3rd allow = (%v, %v), want (false, 2s)", ok, wait)
	}

	// 不同键互不影响。
	if ok, wait := lim.Allow("peer-b"); !ok || wait != 0 {
		t.Fatalf("other key allow = (%v, %v), want (true, 0)", ok, wait)
	}

	// 前进 1 秒还不够 1 枚令牌，预期剩余等待 1 秒。
	now = now.Add(1 * time.Second)
	ok, wait = lim.Allow("peer-a")
	if ok || wait != 1*time.Second {
		t.Fatalf("after 1s allow = (%v, %v), want (false, 1s)", ok, wait)
	}

	// 再前进 1 秒后重新获得 1 枚令牌。
	now = now.Add(1 * time.Second)
	if ok, wait := lim.Allow("peer-a"); !ok || wait != 0 {
		t.Fatalf("after 2s allow = (%v, %v), want (true, 0)", ok, wait)
	}
}

func TestGroupLimiterIsolatesGroupsAndInvokesHook(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	limited := map[string]int{}
	gl := NewGroupLimiter(config.RateLimit{
		Submit:    config.RateLimitGroup{Rate: 10, Burst: 10},
		Deliver:   config.RateLimitGroup{Rate: 10, Burst: 10},
		Backfill:  config.RateLimitGroup{Rate: 10, Burst: 10},
		Ephemeral: config.RateLimitGroup{Rate: 0.5, Burst: 1},
		Media:     config.RateLimitGroup{Rate: 10, Burst: 10},
		Profile:   config.RateLimitGroup{Rate: 0.5, Burst: 1},
	}, func() time.Time { return now }, func(group string) {
		limited[group]++
	})

	if ok, _ := gl.Allow("site-b.example", GroupProfile); !ok {
		t.Fatal("first profile request should pass")
	}
	if ok, wait := gl.Allow("site-b.example", GroupProfile); ok || wait != 2*time.Second {
		t.Fatalf("second profile request = (%v, %v), want (false, 2s)", ok, wait)
	}
	// profile 超限不得影响 submit 分组。
	if ok, _ := gl.Allow("site-b.example", GroupSubmit); !ok {
		t.Fatal("submit group should remain unaffected when profile group is limited")
	}
	if limited[GroupProfile] != 1 || limited[GroupSubmit] != 0 {
		t.Fatalf("limited counts = %+v", limited)
	}
}
