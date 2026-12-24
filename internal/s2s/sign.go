package s2s

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/httpsig"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// 签名策略参数（ADR-0002）。
const (
	signatureLabel    = "sig1"
	signatureLifetime = 300 * time.Second
	clockSkew         = 300 * time.Second
	minNonceLen       = 22 // 16 字节的 base64url 编码长度
	maxNonceLen       = 128
)

// requiredComponents 是每个服务器间请求必须签名的组件。
var requiredComponents = []string{"@method", "@target-uri", "content-digest"}

// Signer 为出站请求添加 Content-Digest 与 RFC 9421 签名。
type Signer struct {
	domain string
	keys   *keys.Manager
	now    func() time.Time
}

// NewSigner 创建签名器。
func NewSigner(domain string, km *keys.Manager, now func() time.Time) *Signer {
	return &Signer{domain: domain, keys: km, now: now}
}

// Sign 为 req 签名；body 是请求体（GET 为 nil，仍发送空串摘要）。
func (s *Signer) Sign(req *http.Request, body []byte) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	kid, priv := s.keys.Signer()
	created := s.now().Unix()
	req.Header.Set(httpsig.HeaderContentDigest, httpsig.ContentDigest(body))
	params := []httpsig.Param{
		{Name: "created", Value: created},
		{Name: "expires", Value: created + int64(signatureLifetime/time.Second)},
		{Name: "nonce", Value: base64.RawURLEncoding.EncodeToString(nonce[:])},
		{Name: "keyid", Value: fedid.KeyID(s.domain, kid)},
		{Name: "alg", Value: keys.AlgEd25519},
	}
	input, sig, err := httpsig.Sign(httpsig.Message{Method: req.Method, TargetURI: req.URL, Header: req.Header},
		signatureLabel, requiredComponents, params, priv)
	if err != nil {
		return err
	}
	req.Header.Set(httpsig.HeaderSignatureInput, input)
	req.Header.Set(httpsig.HeaderSignature, sig)
	return nil
}

// KeySource 查找对端公钥。
type KeySource interface {
	Key(ctx context.Context, domain, kid string) ([]byte, error)
}

// keyCacheSource 把 KeyCache 适配为 KeySource。
type keyCacheSource struct{ c *KeyCache }

func (k keyCacheSource) Key(ctx context.Context, domain, kid string) ([]byte, error) {
	return k.c.Key(ctx, domain, kid)
}

// Verifier 按 ADR-0002 的顺序校验入站请求：白名单 → 时间窗 → 摘要 → 公钥 → 签名 → nonce。
type Verifier struct {
	// startedAt 是防重放集合开始记录的 Unix 秒：更早签发的签名是否用过已无从判断，一律拒绝。
	startedAt    int64
	replay       *replaySet
	publicOrigin *url.URL
	peers        *Peers
	keys         KeySource
	now          func() time.Time
	onBlocked    func(domain string)
}

// NewVerifier 创建验签器；publicOrigin 是本服务器对外 origin，用于还原 @target-uri。
func NewVerifier(publicOrigin *url.URL, peers *Peers, kc *KeyCache, now func() time.Time) *Verifier {
	return &Verifier{
		startedAt: now().Unix(), replay: newReplaySet(),
		publicOrigin: publicOrigin, peers: peers, keys: keyCacheSource{kc}, now: now,
	}
}

// SetBlockedHook 注册收到已屏蔽服务器请求时的回调（用于审计日志与 Prometheus 指标）。
func (v *Verifier) SetBlockedHook(fn func(domain string)) {
	v.onBlocked = fn
}

// Verify 校验请求并返回已认证的来源服务器域名。
func (v *Verifier) Verify(r *http.Request, body []byte) (string, *protocol.Error) {
	sig, domain, kid, perr := parseSignature(r)
	if perr != nil {
		return "", perr
	}
	// 先白名单后验签：白名单外的域名不会触发任何对外公钥抓取。
	if !v.peers.Allowed(domain) {
		return "", protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %s is not allowed", domain)
	}
	if v.peers.IsBlocked(domain) {
		if v.onBlocked != nil {
			v.onBlocked(domain)
		}
		return "", protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %s is blocked", domain)
	}
	if perr := v.check(r, body, sig, domain, kid, v.keys); perr != nil {
		return "", perr
	}
	return domain, nil
}

// VerifyApplicant 校验白名单外服务器的对接申请：公钥直接取自申请域名的 well-known，
// 验签通过即证明域名所有权（ADR-0014）。返回申请域名与其边车 origin。
func (v *Verifier) VerifyApplicant(r *http.Request, body []byte, server string, d *Discovery) (string, string, *protocol.Error) {
	sig, domain, kid, perr := parseSignature(r)
	if perr != nil {
		return "", "", perr
	}
	if domain != server {
		return "", "", protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "server does not match the signing domain")
	}
	src := applicantKeys{discovery: d, now: v.now()}
	if perr := v.check(r, body, sig, domain, kid, &src); perr != nil {
		return "", "", perr
	}
	return domain, src.found.origin, nil
}

// applicantKeys 在签名的本地检查全部通过后才抓取申请域名的 well-known。
type applicantKeys struct {
	discovery *Discovery
	now       time.Time
	found     discovered
}

func (a *applicantKeys) Key(ctx context.Context, domain, kid string) ([]byte, error) {
	found, err := a.discovery.fetch(ctx, domain, a.now)
	if err != nil {
		return nil, err
	}
	a.found = found
	return found.Key(ctx, domain, kid)
}

// parseSignature 解析唯一的签名及其 keyid，不做任何信任判断。
func parseSignature(r *http.Request) (httpsig.Signature, string, string, *protocol.Error) {
	var none httpsig.Signature
	sigInput, sigValue, digest := r.Header.Get(httpsig.HeaderSignatureInput), r.Header.Get(httpsig.HeaderSignature), r.Header.Get(httpsig.HeaderContentDigest)
	if sigInput == "" || sigValue == "" || digest == "" {
		return none, "", "", protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureMissing, false, "Signature-Input, Signature and Content-Digest are required")
	}
	sigs, err := httpsig.Parse(sigInput, sigValue)
	if err != nil || len(sigs) != 1 {
		return none, "", "", protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureInvalid, false, "exactly one well-formed signature is required")
	}
	sig := sigs[0]

	keyID, _ := sig.String("keyid")
	domain, kid, err := fedid.ParseKeyID(keyID)
	if err != nil {
		return none, "", "", protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureInvalid, false, "invalid keyid")
	}
	return sig, domain, kid, nil
}

// check 按时间窗 → 摘要 → 公钥 → 签名 → nonce 的顺序校验，任何本地检查都先于公钥抓取。
func (v *Verifier) check(r *http.Request, body []byte, sig httpsig.Signature, domain, kid string, source KeySource) *protocol.Error {
	alg, _ := sig.String("alg")
	created, hasCreated := sig.Int("created")
	expires, hasExpires := sig.Int("expires")
	nonce, _ := sig.String("nonce")
	if alg != keys.AlgEd25519 || !hasCreated || !hasExpires || len(nonce) < minNonceLen || len(nonce) > maxNonceLen || !base64URL(nonce) {
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureInvalid, false, "alg, created, expires and nonce are required")
	}
	for _, c := range requiredComponents {
		if !slices.Contains(sig.Components, c) {
			return protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureInvalid, false, "component %s must be signed", c)
		}
	}
	if expires <= created || expires-created > int64(signatureLifetime/time.Second) {
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureInvalid, false, "signature lifetime must be within 300s")
	}
	now := v.now()
	if delta := now.Unix() - created; delta > int64(clockSkew/time.Second) || -delta > int64(clockSkew/time.Second) || now.Unix() > expires {
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureExpired, true, "signature outside the allowed time window")
	}
	// created 精确到秒，无法区分启动那一秒内的先后，因此同一秒也拒绝；对端以新的 created 重签即可通过。
	if created <= v.startedAt {
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureExpired, true, "signature predates this server's start, sign the request again")
	}

	if err := httpsig.VerifyContentDigest(r.Header.Get(httpsig.HeaderContentDigest), body); err != nil {
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureInvalid, false, "content digest mismatch")
	}
	pub, err := source.Key(r.Context(), domain, kid)
	if err != nil {
		// 未知 kid 与 well-known 暂时不可达都按可重试处理：对端刷新密钥或恢复后即可通过。
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeKeyNotFound, true, "key %s of %s is not available", kid, domain)
	}
	target, err := url.Parse(v.publicOrigin.String() + requestURI(r))
	if err != nil {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid request uri")
	}
	if err := httpsig.VerifyEd25519(httpsig.Message{Method: r.Method, TargetURI: target, Header: r.Header}, sig, ed25519.PublicKey(pub)); err != nil {
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeSignatureInvalid, false, "signature verification failed")
	}

	if !v.replay.add(domain, nonce, time.Unix(expires, 0), now) {
		return protocol.Errorf(http.StatusUnauthorized, protocol.CodeReplayDetected, false, "nonce already used")
	}
	return nil
}

func requestURI(r *http.Request) string {
	if r.RequestURI != "" && strings.HasPrefix(r.RequestURI, "/") {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

func base64URL(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}
