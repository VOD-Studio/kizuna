package keys

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRotationLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

	first, err := Init(path, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Init(path, now, 0); err == nil {
		t.Fatal("Init overwrote an existing key set")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v, %v", info.Mode().Perm(), err)
	}

	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	kid, priv := m.Signer()
	if kid != first.KID || len(priv) != ed25519.PrivateKeySize {
		t.Fatalf("initial signer = %s", kid)
	}

	// 阶段 1：预发布。签名仍用旧密钥，新密钥以 verify_only 发布。
	next, err := Prepare(path, now.Add(time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := m.ReloadIfChanged(); err != nil || !changed {
		// 同一秒内写入可能保持 mtime；强制刷新 mtime 后重试。
		_ = os.Chtimes(path, now.Add(2*time.Hour), now.Add(2*time.Hour))
		if changed, err = m.ReloadIfChanged(); err != nil || !changed {
			t.Fatalf("reload after prepare = %v %v", changed, err)
		}
	}
	if kid, _ := m.Signer(); kid != first.KID {
		t.Fatalf("signer switched during pre-publish: %s", kid)
	}
	pub := m.Published(now)
	if len(pub) != 2 {
		t.Fatalf("published keys = %+v", pub)
	}

	// 阶段 2：切换。
	if err := Activate(path, next.KID); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, now.Add(3*time.Hour), now.Add(3*time.Hour))
	if _, err := m.ReloadIfChanged(); err != nil {
		t.Fatal(err)
	}
	if kid, _ := m.Signer(); kid != next.KID {
		t.Fatalf("signer after activate = %s, want %s", kid, next.KID)
	}
	if err := Retire(path, next.KID); err == nil {
		t.Fatal("retired the active key")
	}

	// 阶段 3：退场。
	if err := Retire(path, first.KID); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, now.Add(4*time.Hour), now.Add(4*time.Hour))
	if _, err := m.ReloadIfChanged(); err != nil {
		t.Fatal(err)
	}
	if pub := m.Published(now); len(pub) != 1 || pub[0].KID != next.KID || pub[0].Status != StatusActive {
		t.Fatalf("published after retire = %+v", pub)
	}
	if err := Activate(path, "missing"); err == nil {
		t.Fatal("activated a missing key")
	}
}

func TestValidityAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	k, err := Init(path, now, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !k.ExpiresAt.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("expires_at = %v", k.ExpiresAt)
	}
	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Published(now)) != 1 || len(m.Published(now.Add(25*time.Hour))) != 0 {
		t.Fatal("expired key still published")
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewManager(path); err == nil {
		t.Fatal("loaded a world-readable key set")
	}

	bad := Set{Keys: []Key{k, k}}
	if err := bad.Validate(); err == nil {
		t.Fatal("duplicate kid accepted")
	}
	k2 := k
	k2.KID = "other"
	if err := (Set{Keys: []Key{k, k2}}).Validate(); err == nil {
		t.Fatal("two active keys accepted")
	}
	k2.Seed = "short"
	k2.Status = StatusVerifyOnly
	if err := (Set{Keys: []Key{k, k2}}).Validate(); err == nil {
		t.Fatal("invalid seed accepted")
	}
}
