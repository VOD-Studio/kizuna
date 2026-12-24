package s2s

import (
	"testing"
	"time"
)

func TestReplaySetKeepsNonceUntilExpiry(t *testing.T) {
	s := newReplaySet()
	now := time.Unix(1_796_911_430, 0)
	expires := now.Add(signatureLifetime)

	if !s.add("site-b.example", "nonce", expires, now) {
		t.Fatal("first use must be accepted")
	}
	if !s.add("site-c.example", "nonce", expires, now) {
		t.Fatal("nonces are scoped to the origin domain")
	}
	if s.add("site-b.example", "nonce", expires, expires) {
		t.Fatal("nonce must be remembered until its signature expires")
	}
	if !s.add("site-b.example", "other", expires.Add(signatureLifetime), expires.Add(replayBucket)) {
		t.Fatal("new nonce must be accepted")
	}
	if n := s.size(); n != 1 {
		t.Fatalf("expired nonces must be dropped, still holding %d", n)
	}
}
