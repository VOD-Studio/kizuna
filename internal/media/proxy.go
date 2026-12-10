// Package media 实现边车媒体代理：按联邦媒体 ID 从本机站点或白名单对端拉取并缓存媒体，
// 严格执行大小限制、MIME 白名单与 LRU 缓存上限，对外签发 HMAC-SHA256 时效签名访问链接，
// 禁止被用作任意 URL 或非白名单服务器的开放代理。
package media

import (
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// Blob 是一份已通过类型与大小校验的媒体内容。
type Blob struct {
	ContentType string
	Data        []byte
}

// LocalFetcher 从本机站点适配接口拉取本地托管媒体。
type LocalFetcher interface {
	GetMedia(ctx context.Context, localMediaID string, maxBytes int64) (contentType string, data []byte, err error)
}

// RemoteFetcher 通过 RFC 9421 签名 S2S 端点从白名单对端拉取远端媒体。
type RemoteFetcher interface {
	GetMedia(ctx context.Context, peerDomain, mediaID string, maxBytes int64) (contentType string, data []byte, err error)
}

// PeerChecker 检查对端服务器是否在白名单中且未被屏蔽。
type PeerChecker interface {
	Allowed(domain string) bool
	IsBlocked(domain string) bool
}

// Options 配置媒体代理。
type Options struct {
	Domain        string
	Secret        string
	ProxyBaseURL  string
	URLTTL        time.Duration
	MaxFileBytes  int64
	MaxCacheBytes int64
	AllowedMIME   []string
	Local         LocalFetcher
	Remote        RemoteFetcher
	Peers         PeerChecker
	Now           func() time.Time
	// OnMetric 记录代理请求结果（hit / miss / rejected / error），可选。
	OnMetric func(result string)
}

type cacheEntry struct {
	key  string
	blob Blob
}

// Proxy 是带签名 URL 与 LRU 缓存上限的边车媒体代理。
type Proxy struct {
	domain        string
	signKey       []byte
	proxyBaseURL  string
	urlTTL        time.Duration
	maxFileBytes  int64
	maxCacheBytes int64
	allowedMIME   map[string]bool
	local         LocalFetcher
	remote        RemoteFetcher
	peers         PeerChecker
	now           func() time.Time
	onMetric      func(string)

	mu        sync.Mutex
	order     *list.List
	entries   map[string]*list.Element
	usedBytes int64
}

// New 创建媒体代理。
func New(o Options) *Proxy {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.URLTTL <= 0 {
		o.URLTTL = 24 * time.Hour
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = 10 << 20
	}
	if o.MaxCacheBytes <= 0 {
		o.MaxCacheBytes = 128 << 20
	}
	allowed := make(map[string]bool, len(o.AllowedMIME))
	if len(o.AllowedMIME) == 0 {
		for _, m := range []string{"image/jpeg", "image/png", "image/gif", "image/webp", "image/avif"} {
			allowed[m] = true
		}
	} else {
		for _, m := range o.AllowedMIME {
			allowed[strings.ToLower(strings.TrimSpace(m))] = true
		}
	}
	// 用域分离 HMAC 派生独立的媒体 URL 签名密钥，避免直接把共享密钥暴露在签名计算中。
	mac := hmac.New(sha256.New, []byte(o.Secret))
	_, _ = mac.Write([]byte("kizuna-media-proxy-v1|" + o.Domain))
	return &Proxy{
		domain:        o.Domain,
		signKey:       mac.Sum(nil),
		proxyBaseURL:  strings.TrimRight(o.ProxyBaseURL, "/"),
		urlTTL:        o.URLTTL,
		maxFileBytes:  o.MaxFileBytes,
		maxCacheBytes: o.MaxCacheBytes,
		allowedMIME:   allowed,
		local:         o.Local,
		remote:        o.Remote,
		peers:         o.Peers,
		now:           func() time.Time { return o.Now().UTC() },
		onMetric:      o.OnMetric,
		order:         list.New(),
		entries:       make(map[string]*list.Element),
	}
}

func (p *Proxy) metric(result string) {
	if p.onMetric != nil {
		p.onMetric(result)
	}
}

// ParseMediaID 严格校验联邦媒体 ID 格式 `<local_id>@<domain>`，阻止路径穿越与任意 URL 注入。
func ParseMediaID(mediaID string) (localID, domain string, err error) {
	if len(mediaID) == 0 || len(mediaID) > 256 || strings.ContainsAny(mediaID, "/\\ \t\r\n?&#") || strings.Contains(mediaID, "..") {
		return "", "", errors.New("invalid media_id syntax")
	}
	local, dom, ok := strings.Cut(mediaID, "@")
	if !ok || !fedid.ValidName(local) || !fedid.ValidDomain(dom) {
		return "", "", errors.New("media_id must be <name>@<domain>")
	}
	return local, dom, nil
}

// QualifyID 将站点本地媒体 ID 补全为 `<local_id>@<local_domain>`；若已是合法联邦媒体 ID 则原样保留。
func (p *Proxy) QualifyID(raw string) (string, error) {
	if _, _, err := ParseMediaID(raw); err == nil {
		return raw, nil
	}
	if !fedid.ValidName(raw) {
		return "", fmt.Errorf("invalid local media id %q", raw)
	}
	return raw + "@" + p.domain, nil
}

// SignURL 为指定联邦媒体 ID 生成带过期时间与 HMAC-SHA256 签名的本地代理访问地址。
func (p *Proxy) SignURL(mediaID string) string {
	exp := p.now().Add(p.urlTTL).Unix()
	sig := p.computeSig(mediaID, exp)
	return fmt.Sprintf("%s/local/v1/media/%s?exp=%d&sig=%s", p.proxyBaseURL, url.PathEscape(mediaID), exp, sig)
}

// VerifyURL 校验本地媒体代理访问请求的签名与有效期。
func (p *Proxy) VerifyURL(mediaID, expStr, sig string) error {
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp <= 0 {
		return errors.New("invalid exp parameter")
	}
	if p.now().Unix() > exp {
		return errors.New("signed media URL expired")
	}
	want := p.computeSig(mediaID, exp)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return errors.New("invalid media signature")
	}
	return nil
}

func (p *Proxy) computeSig(mediaID string, exp int64) string {
	mac := hmac.New(sha256.New, p.signKey)
	_, _ = fmt.Fprintf(mac, "%s|%d", mediaID, exp)
	return hex.EncodeToString(mac.Sum(nil))
}

// ServeS2S 响应来自已验签白名单对端的 `GET /_kizuna/v1/media/{media_id}` 请求。
// 严格禁止充当开放代理：只提供本服务器域名托管的媒体，拒绝代拉第三方服务器媒体。
func (p *Proxy) ServeS2S(ctx context.Context, _ string, mediaID string) (Blob, *protocol.Error) {
	localID, domain, err := ParseMediaID(mediaID)
	if err != nil {
		p.metric("rejected")
		return Blob{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid media_id: %v", err)
	}
	if domain != p.domain {
		p.metric("rejected")
		return Blob{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "open proxy forbidden: media %s is not hosted on %s", mediaID, p.domain)
	}
	return p.fetchLocal(ctx, localID)
}

// FetchLocalProxy 为本机站点/客户端提供已签名校验的媒体拉取与缓存。
func (p *Proxy) FetchLocalProxy(ctx context.Context, mediaID string) (Blob, *protocol.Error) {
	localID, domain, err := ParseMediaID(mediaID)
	if err != nil {
		p.metric("rejected")
		return Blob{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid media_id: %v", err)
	}
	if blob, ok := p.getCache(mediaID); ok {
		p.metric("hit")
		return blob, nil
	}
	var (
		blob Blob
		perr *protocol.Error
	)
	if domain == p.domain {
		blob, perr = p.fetchLocal(ctx, localID)
	} else {
		blob, perr = p.fetchRemote(ctx, domain, mediaID)
	}
	if perr != nil {
		return Blob{}, perr
	}
	p.metric("miss")
	p.putCache(mediaID, blob)
	return blob, nil
}

// ServeHTTP 处理 `GET /local/v1/media/{media_id}?exp=...&sig=...` 请求。
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mediaID := r.PathValue("media_id")
	q := r.URL.Query()
	if err := p.VerifyURL(mediaID, q.Get("exp"), q.Get("sig")); err != nil {
		p.metric("rejected")
		protocol.WriteError(w, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%v", err))
		return
	}
	blob, perr := p.FetchLocalProxy(r.Context(), mediaID)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	w.Header().Set("Content-Type", blob.ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob.Data)
}

func (p *Proxy) fetchLocal(ctx context.Context, localID string) (Blob, *protocol.Error) {
	if p.local == nil {
		p.metric("error")
		return Blob{}, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "local media fetcher unavailable")
	}
	ct, data, err := p.local.GetMedia(ctx, localID, p.maxFileBytes)
	if err != nil {
		return p.classifyFetchError(err)
	}
	return p.validateBlob(ct, data)
}

func (p *Proxy) fetchRemote(ctx context.Context, domain, mediaID string) (Blob, *protocol.Error) {
	if p.peers == nil || !p.peers.Allowed(domain) || p.peers.IsBlocked(domain) {
		p.metric("rejected")
		return Blob{}, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "open proxy forbidden: server %s is not an allowed peer", domain)
	}
	if p.remote == nil {
		p.metric("error")
		return Blob{}, protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "remote media fetcher unavailable")
	}
	ct, data, err := p.remote.GetMedia(ctx, domain, mediaID, p.maxFileBytes)
	if err != nil {
		return p.classifyFetchError(err)
	}
	return p.validateBlob(ct, data)
}

func (p *Proxy) classifyFetchError(err error) (Blob, *protocol.Error) {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		if pe.Status == http.StatusRequestEntityTooLarge || pe.Status == http.StatusForbidden {
			p.metric("rejected")
		} else {
			p.metric("error")
		}
		return Blob{}, pe
	}
	p.metric("error")
	return Blob{}, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "media unavailable: %v", err)
}

func (p *Proxy) validateBlob(contentType string, data []byte) (Blob, *protocol.Error) {
	if int64(len(data)) > p.maxFileBytes {
		p.metric("rejected")
		return Blob{}, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "media exceeds max file size %d bytes", p.maxFileBytes)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(contentType))
	} else {
		mediaType = strings.ToLower(mediaType)
	}
	if !p.allowedMIME[mediaType] {
		p.metric("rejected")
		return Blob{}, protocol.Errorf(http.StatusUnsupportedMediaType, protocol.CodeInvalidRequest, false, "media type %q is not allowed", mediaType)
	}
	// 防止恶意对端伪造 Content-Type 夹带 HTML/SVG/脚本等危险内容。
	sniffed := strings.ToLower(http.DetectContentType(data))
	if strings.HasPrefix(sniffed, "text/html") || strings.Contains(sniffed, "svg") || strings.Contains(sniffed, "javascript") {
		p.metric("rejected")
		return Blob{}, protocol.Errorf(http.StatusUnsupportedMediaType, protocol.CodeInvalidRequest, false, "media payload failed content inspection (%s)", sniffed)
	}
	return Blob{ContentType: mediaType, Data: data}, nil
}

func (p *Proxy) getCache(key string) (Blob, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	el, ok := p.entries[key]
	if !ok {
		return Blob{}, false
	}
	p.order.MoveToFront(el)
	return el.Value.(cacheEntry).blob, true
}

func (p *Proxy) putCache(key string, blob Blob) {
	size := int64(len(blob.Data))
	if size > p.maxCacheBytes {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if el, ok := p.entries[key]; ok {
		old := el.Value.(cacheEntry)
		p.usedBytes -= int64(len(old.blob.Data))
		el.Value = cacheEntry{key: key, blob: blob}
		p.usedBytes += size
		p.order.MoveToFront(el)
	} else {
		el := p.order.PushFront(cacheEntry{key: key, blob: blob})
		p.entries[key] = el
		p.usedBytes += size
	}
	for p.usedBytes > p.maxCacheBytes {
		back := p.order.Back()
		if back == nil {
			break
		}
		ev := back.Value.(cacheEntry)
		delete(p.entries, ev.key)
		p.order.Remove(back)
		p.usedBytes -= int64(len(ev.blob.Data))
	}
}

// CacheStats 返回当前缓存条目数与字节占用（供测试与指标使用）。
func (p *Proxy) CacheStats() (items int, usedBytes int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries), p.usedBytes
}
