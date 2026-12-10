// Package keys 管理本服务器的 Ed25519 签名密钥集，并实现 ADR-0002 的三阶段轮换。
//
// 密钥集保存为 JSON 文件（权限 0600），任一时刻恰好一把 active 密钥用于签名；
// verify_only 密钥只发布在 well-known 供对端验签，用于轮换的预发布与重叠期。
package keys

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/VOD-Studio/kizuna/internal/fedid"
)

// 密钥状态，取值与 well-known 文档一致。
const (
	StatusActive     = "active"
	StatusVerifyOnly = "verify_only"
)

// AlgEd25519 是唯一支持的签名算法标识。
const AlgEd25519 = "ed25519"

// Key 是密钥集中的一把密钥。
type Key struct {
	// KID 是密钥 ID，满足 [A-Za-z0-9._-]{1,64}。
	KID string `json:"kid"`
	// Alg 恒为 ed25519。
	Alg string `json:"alg"`
	// Seed 是 32 字节私钥种子的 base64url 编码（无填充）。
	Seed string `json:"seed"`
	// Status 是 active 或 verify_only。
	Status string `json:"status"`
	// NotBefore 是密钥生效时间。
	NotBefore time.Time `json:"not_before"`
	// ExpiresAt 是可选的失效时间；零值表示不过期。
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// PrivateKey 由种子派生 Ed25519 私钥。
func (k Key) PrivateKey() (ed25519.PrivateKey, error) {
	seed, err := base64.RawURLEncoding.DecodeString(k.Seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("key %s: invalid seed", k.KID)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// PublicKey 返回公钥。
func (k Key) PublicKey() (ed25519.PublicKey, error) {
	priv, err := k.PrivateKey()
	if err != nil {
		return nil, err
	}
	return priv.Public().(ed25519.PublicKey), nil
}

// Set 是持久化的密钥集。
type Set struct {
	Keys []Key `json:"keys"`
}

// Validate 校验密钥集：kid 唯一且合法、种子有效、恰好一把 active 密钥。
func (s Set) Validate() error {
	active := 0
	seen := map[string]bool{}
	for _, k := range s.Keys {
		if !fedid.ValidKID(k.KID) {
			return fmt.Errorf("invalid kid %q", k.KID)
		}
		if seen[k.KID] {
			return fmt.Errorf("duplicate kid %q", k.KID)
		}
		seen[k.KID] = true
		if k.Alg != AlgEd25519 {
			return fmt.Errorf("key %s: unsupported alg %q", k.KID, k.Alg)
		}
		if _, err := k.PrivateKey(); err != nil {
			return err
		}
		switch k.Status {
		case StatusActive:
			active++
		case StatusVerifyOnly:
		default:
			return fmt.Errorf("key %s: invalid status %q", k.KID, k.Status)
		}
	}
	if active != 1 {
		return fmt.Errorf("key set must contain exactly one active key, found %d", active)
	}
	return nil
}

// Active 返回 active 密钥。
func (s Set) Active() (Key, error) {
	for _, k := range s.Keys {
		if k.Status == StatusActive {
			return k, nil
		}
	}
	return Key{}, errors.New("no active key")
}

// Load 读取并校验密钥集文件。
func Load(path string) (Set, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // 路径来自运维配置。
	if err != nil {
		return Set{}, fmt.Errorf("read key set: %w", err)
	}
	var s Set
	if err := json.Unmarshal(raw, &s); err != nil {
		return Set{}, fmt.Errorf("parse key set: %w", err)
	}
	if err := s.Validate(); err != nil {
		return Set{}, fmt.Errorf("key set %s: %w", path, err)
	}
	return s, nil
}

// Save 原子写入密钥集：先写同目录临时文件并 fsync，再重命名覆盖。
func Save(path string, s Set) error {
	if err := s.Validate(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".keys-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func newKey(status string, now time.Time, validFor time.Duration) (Key, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return Key{}, err
	}
	var suffix [2]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return Key{}, err
	}
	k := Key{
		KID:       "ed25519-" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(suffix[:]),
		Alg:       AlgEd25519,
		Seed:      base64.RawURLEncoding.EncodeToString(seed),
		Status:    status,
		NotBefore: now.UTC().Truncate(time.Second),
	}
	if validFor > 0 {
		k.ExpiresAt = k.NotBefore.Add(validFor)
	}
	return k, nil
}

// Init 创建只含一把 active 密钥的新密钥集；文件已存在时失败，避免误覆盖现有身份。
func Init(path string, now time.Time, validFor time.Duration) (Key, error) {
	if _, err := os.Stat(path); err == nil {
		return Key{}, fmt.Errorf("key set %s already exists", path)
	}
	k, err := newKey(StatusActive, now, validFor)
	if err != nil {
		return Key{}, err
	}
	return k, Save(path, Set{Keys: []Key{k}})
}

// Prepare 进入轮换阶段 1：新增一把 verify_only 密钥，先发布给对端缓存。
func Prepare(path string, now time.Time, validFor time.Duration) (Key, error) {
	s, err := Load(path)
	if err != nil {
		return Key{}, err
	}
	k, err := newKey(StatusVerifyOnly, now, validFor)
	if err != nil {
		return Key{}, err
	}
	s.Keys = append(s.Keys, k)
	return k, Save(path, s)
}

// Activate 进入轮换阶段 2：把 kid 设为 active，原 active 密钥降为 verify_only 进入重叠期。
func Activate(path, kid string) error {
	s, err := Load(path)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(s.Keys, func(k Key) bool { return k.KID == kid })
	if idx < 0 {
		return fmt.Errorf("key %s not found", kid)
	}
	for i := range s.Keys {
		if s.Keys[i].Status == StatusActive {
			s.Keys[i].Status = StatusVerifyOnly
		}
	}
	s.Keys[idx].Status = StatusActive
	return Save(path, s)
}

// Retire 进入轮换阶段 3：删除一把非 active 密钥。
func Retire(path, kid string) error {
	s, err := Load(path)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(s.Keys, func(k Key) bool { return k.KID == kid })
	if idx < 0 {
		return fmt.Errorf("key %s not found", kid)
	}
	if s.Keys[idx].Status == StatusActive {
		return fmt.Errorf("key %s is active; activate another key first", kid)
	}
	s.Keys = slices.Delete(s.Keys, idx, idx+1)
	return Save(path, s)
}

// Manager 在运行期持有密钥集，并在文件变更后重新加载（无需重启即可完成轮换）。
type Manager struct {
	path string

	mu      sync.RWMutex
	set     Set
	modTime time.Time
	signer  signing
}

type signing struct {
	kid  string
	priv ed25519.PrivateKey
}

// Published 是一把发布在 well-known 中的公钥。
type Published struct {
	KID       string
	PublicKey ed25519.PublicKey
	Status    string
	NotBefore time.Time
	ExpiresAt time.Time
}

// NewManager 加载密钥集文件。
func NewManager(path string) (*Manager, error) {
	m := &Manager{path: path}
	if err := m.reload(); err != nil {
		return nil, err
	}
	return m, nil
}

// ReloadIfChanged 在文件修改时间变化时重新加载；加载失败时保留旧密钥集并返回错误。
func (m *Manager) ReloadIfChanged() (bool, error) {
	info, err := os.Stat(m.path)
	if err != nil {
		return false, err
	}
	m.mu.RLock()
	unchanged := info.ModTime().Equal(m.modTime)
	m.mu.RUnlock()
	if unchanged {
		return false, nil
	}
	return true, m.reload()
}

func (m *Manager) reload() error {
	info, err := os.Stat(m.path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("key set %s is accessible by group or others (mode %o)", m.path, info.Mode().Perm())
	}
	s, err := Load(m.path)
	if err != nil {
		return err
	}
	active, err := s.Active()
	if err != nil {
		return err
	}
	priv, err := active.PrivateKey()
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.set, m.modTime = s, info.ModTime()
	m.signer = signing{kid: active.KID, priv: priv}
	m.mu.Unlock()
	return nil
}

// Signer 返回当前 active 密钥的 kid 与私钥。
func (m *Manager) Signer() (string, ed25519.PrivateKey) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.signer.kid, m.signer.priv
}

// Published 返回 now 时刻应在 well-known 中发布的公钥：全部未过期的密钥，含预发布的 verify_only 密钥。
func (m *Manager) Published(now time.Time) []Published {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Published, 0, len(m.set.Keys))
	for _, k := range m.set.Keys {
		if !k.ExpiresAt.IsZero() && !now.Before(k.ExpiresAt) {
			continue
		}
		pub, err := k.PublicKey()
		if err != nil {
			continue
		}
		out = append(out, Published{KID: k.KID, PublicKey: pub, Status: k.Status, NotBefore: k.NotBefore, ExpiresAt: k.ExpiresAt})
	}
	return out
}
