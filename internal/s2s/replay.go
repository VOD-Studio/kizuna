package s2s

import (
	"crypto/sha256"
	"sync"
	"time"
)

// replayBucket 是防重放集合的分桶粒度：整桶过期、整桶丢弃，不逐条清理。
const replayBucket = 30 * time.Second

// replayKey 是 (来源域名, nonce) 的摘要：定长键让集合不持有请求头内存。
type replayKey [16]byte

// replaySet 是按签名过期时间分桶的进程内 nonce 集合（ADR-0017）。
// 签名过期后会先被时间窗拒绝，因此 nonce 只需保留到该签名的 expires。
type replaySet struct {
	mu      sync.Mutex
	buckets map[int64]map[replayKey]struct{}
	swept   int64
}

func newReplaySet() *replaySet {
	return &replaySet{buckets: map[int64]map[replayKey]struct{}{}}
}

// add 记录 (domain, nonce) 直到 expires；已存在时返回 false，表示重放。
// expires 是签名参数，同一签名重放时恒定，因此只需查它所在的一个桶。
func (s *replaySet) add(domain, nonce string, expires, now time.Time) bool {
	sum := sha256.Sum256([]byte(domain + "\x00" + nonce))
	key := replayKey(sum[:16])
	size := int64(replayBucket / time.Second)
	slot, current := expires.Unix()/size, now.Unix()/size

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.swept != current {
		for b := range s.buckets {
			if b < current {
				delete(s.buckets, b)
			}
		}
		s.swept = current
	}
	bucket := s.buckets[slot]
	if bucket == nil {
		bucket = map[replayKey]struct{}{}
		s.buckets[slot] = bucket
	}
	if _, seen := bucket[key]; seen {
		return false
	}
	bucket[key] = struct{}{}
	return true
}

// size 返回当前保留的 nonce 数量（测试用）。
func (s *replaySet) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, b := range s.buckets {
		n += len(b)
	}
	return n
}
