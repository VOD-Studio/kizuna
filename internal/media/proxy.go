// Package media 实现边车流式媒体代理：按联邦媒体 ID 从本机站点或白名单对端流式拉取媒体，
// 使用按内容哈希去重的磁盘 LRU 缓存与 HTTP Range / HEAD 透传避免大文件占用内存，
// 严格执行大小限制、MIME 白名单、内容嗅探、可选 SHA-256 校验与安全下载响应头，
// 对本机支持 HMAC-SHA256 时效签名 URL（可选独立对外媒体域名）与 Bearer 共享密钥双模式鉴权，禁止被用作开放代理。
package media

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

const (
	sniffBytes  = 512
	copyBufSize = 32 << 10
	verifiedTTL = 10 * time.Minute
	sandboxCSP  = "sandbox; default-src 'none'"
)

// inlineSafeMIME 定义允许在浏览器内联展示的安全媒体 MIME 白名单；
// 其余类型（含 text/html、image/svg+xml、application/pdf 等）以及 kind=file 一律强制附件下载（ADR-0012）。
var inlineSafeMIME = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/gif":  true,
	"image/webp": true,
	"image/avif": true,
	"video/mp4":  true,
	"video/webm": true,
	"audio/mpeg": true,
	"audio/ogg":  true,
	"audio/webm": true,
	"audio/wav":  true,
	"audio/mp4":  true,
	"audio/aac":  true,
	"audio/opus": true,
	"audio/flac": true,
}

// LocalFetcher 从本机站点适配接口流式拉取本地托管媒体（支持 GET / HEAD 与可选 Range 请求头）。
// 状态码为 200、206 或 416 时 err 为 nil，调用方负责关闭返回的 body（非 nil 时）。
type LocalFetcher interface {
	OpenMedia(ctx context.Context, localMediaID, method, rangeHeader string) (status int, headers http.Header, body io.ReadCloser, err error)
}

// RemoteFetcher 通过 RFC 9421 签名 S2S 端点从白名单对端流式拉取远端媒体（支持 GET / HEAD 与可选 Range 请求头）。
// 状态码为 200、206 或 416 时 err 为 nil，调用方负责关闭返回的 body（非 nil 时）。
type RemoteFetcher interface {
	OpenMedia(ctx context.Context, peerDomain, mediaID, method, rangeHeader string) (status int, headers http.Header, body io.ReadCloser, err error)
}

// PeerChecker 检查对端服务器是否在白名单中且未被屏蔽。
type PeerChecker interface {
	Allowed(domain string) bool
	IsBlocked(domain string) bool
}

// SignOptions 描述媒体代理链接签名与安全下载响应头所需的附加元数据（ADR-0012）。
type SignOptions struct {
	// Kind 指定媒体展示类型；为 file 时强制以附件下载返回。
	Kind adapterv1.MediaKind
	// Name 是原始文件名，附件下载时写入 Content-Disposition。
	Name string
	// SHA256 是期望的 64 位小写十六进制内容 SHA-256，落盘校验不一致时拒收。
	SHA256 string
}

// Options 配置流式媒体代理。
type Options struct {
	Domain        string
	Secret        string
	ProxyBaseURL  string
	PublicURL     string
	CacheDir      string
	FetchTimeout  time.Duration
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

// Proxy 是带内容哈希去重磁盘 LRU 缓存、HTTP Range 透传、安全下载头与双模式鉴权的边车流式媒体代理。
type Proxy struct {
	domain       string
	secret       string
	signKey      []byte
	proxyBaseURL string
	publicURL    string
	fetchTimeout time.Duration
	urlTTL       time.Duration
	maxFileBytes int64
	allowedMIME  map[string]bool
	local        LocalFetcher
	remote       RemoteFetcher
	peers        PeerChecker
	now          func() time.Time
	onMetric     func(string)

	cache     *diskCache
	flights   *flightGroup
	verified  *verifiedCache
	metaStore *mediaMetaCache
}

// New 创建流式媒体代理。
func New(o Options) *Proxy {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.URLTTL <= 0 {
		o.URLTTL = 24 * time.Hour
	}
	if o.FetchTimeout <= 0 {
		o.FetchTimeout = 5 * time.Minute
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

	dc, err := newDiskCache(o.CacheDir, o.MaxCacheBytes)
	if err != nil {
		// 配置路径不可写时回退到临时目录，确保测试或受限环境不崩溃。
		dc, _ = newDiskCache("", o.MaxCacheBytes)
	}

	return &Proxy{
		domain:       o.Domain,
		secret:       o.Secret,
		signKey:      mac.Sum(nil),
		proxyBaseURL: strings.TrimRight(o.ProxyBaseURL, "/"),
		publicURL:    strings.TrimRight(o.PublicURL, "/"),
		fetchTimeout: o.FetchTimeout,
		urlTTL:       o.URLTTL,
		maxFileBytes: o.MaxFileBytes,
		allowedMIME:  allowed,
		local:        o.Local,
		remote:       o.Remote,
		peers:        o.Peers,
		now:          func() time.Time { return o.Now().UTC() },
		onMetric:     o.OnMetric,
		cache:        dc,
		flights:      newFlightGroup(),
		verified:     newVerifiedCache(),
		metaStore:    newMediaMetaCache(),
	}
}

// Close 清理代理自行创建的临时缓存目录（显式配置的 CacheDir 保留供重启复用）。
func (p *Proxy) Close() error {
	if p.cache == nil {
		return nil
	}
	return p.cache.close()
}

func (p *Proxy) metric(result string) {
	if p.onMetric != nil {
		p.onMetric(result)
	}
}

// MaxFileBytes 返回单个媒体文件允许的最大字节数（用于 well-known.limits 公开）。
func (p *Proxy) MaxFileBytes() int64 { return p.maxFileBytes }

// AllowedMIME 返回排序后的允许代理 MIME 列表（用于 well-known.limits 公开）。
func (p *Proxy) AllowedMIME() []string {
	out := make([]string, 0, len(p.allowedMIME))
	for m := range p.allowedMIME {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// AcceptsPolicy 判断单个入站媒体条目是否满足接收方大小与 MIME 策略（ADR-0012）。
func (p *Proxy) AcceptsPolicy(mimeType string, size int64) (bool, string) {
	mt := normalizeMIME(mimeType)
	if mt == "" || !p.allowedMIME[mt] {
		return false, "mime_not_allowed"
	}
	if size > p.maxFileBytes {
		return false, "size_exceeded"
	}
	return true, ""
}

// RegisterMetadata 为媒体 ID 登记预期哈希、类型与文件名，供内网 Bearer 鉴权请求共享安全校验。
func (p *Proxy) RegisterMetadata(mediaID string, opts SignOptions) {
	opts = normalizeSignOptions(opts)
	p.metaStore.set(mediaID, opts)
}

func normalizeSignOptions(opts SignOptions) SignOptions {
	opts.SHA256 = strings.ToLower(strings.TrimSpace(opts.SHA256))
	opts.Name = sanitizeFilename(opts.Name)
	return opts
}

func normalizeMIME(contentType string) string {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(contentType))
	}
	return strings.ToLower(mt)
}

func isInlineSafeMIME(mediaType string) bool {
	return inlineSafeMIME[strings.ToLower(strings.TrimSpace(mediaType))]
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, name)
	if name == "." || name == ".." {
		return ""
	}
	if len(name) > 200 {
		name = name[:200]
	}
	return name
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
	return p.SignURLWithOptions(mediaID, SignOptions{})
}

// SignURLWithOptions 为指定联邦媒体 ID 生成签名访问地址，将可选 sha256、kind 与文件名纳入 HMAC 覆盖。
// 若配置了独立对外媒体域名 media.public_url，则生成指向 `<public_url>/media/<media_id>` 的链接。
func (p *Proxy) SignURLWithOptions(mediaID string, opts SignOptions) string {
	opts = normalizeSignOptions(opts)
	exp := p.now().Add(p.urlTTL).Unix()
	sig := p.computeSigWithOptions(mediaID, exp, opts)
	base := p.proxyBaseURL + "/local/v1/media/" + url.PathEscape(mediaID)
	if p.publicURL != "" {
		base = p.publicURL + "/media/" + url.PathEscape(mediaID)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s?exp=%d&sig=%s", base, exp, sig)
	if opts.SHA256 != "" {
		b.WriteString("&sha256=")
		b.WriteString(url.QueryEscape(opts.SHA256))
	}
	if opts.Kind != "" {
		b.WriteString("&kind=")
		b.WriteString(url.QueryEscape(string(opts.Kind)))
	}
	if opts.Name != "" {
		b.WriteString("&name=")
		b.WriteString(url.QueryEscape(opts.Name))
	}
	return b.String()
}

// VerifyURL 校验不带附加参数的本地媒体代理访问请求的签名与有效期。
func (p *Proxy) VerifyURL(mediaID, expStr, sig string) error {
	return p.VerifyURLWithOptions(mediaID, expStr, sig, SignOptions{})
}

// VerifyURLWithOptions 校验带附加元数据参数的签名与有效期。
func (p *Proxy) VerifyURLWithOptions(mediaID, expStr, sig string, opts SignOptions) error {
	opts = normalizeSignOptions(opts)
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp <= 0 {
		return errors.New("invalid exp parameter")
	}
	if p.now().Unix() > exp {
		return errors.New("signed media URL expired")
	}
	want := p.computeSigWithOptions(mediaID, exp, opts)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return errors.New("invalid media signature")
	}
	return nil
}

func (p *Proxy) computeSigWithOptions(mediaID string, exp int64, opts SignOptions) string {
	mac := hmac.New(sha256.New, p.signKey)
	if opts.SHA256 == "" && opts.Kind == "" && opts.Name == "" {
		_, _ = fmt.Fprintf(mac, "%s|%d", mediaID, exp)
	} else {
		_, _ = fmt.Fprintf(mac, "%s|%d|%s|%s|%s", mediaID, exp, opts.SHA256, opts.Kind, opts.Name)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// PublicHandler 返回面向独立对外媒体域名（media.listen）的纯媒体处理器：
// 仅暴露 `/media/{media_id}` 与 `/local/v1/media/{media_id}`，只接受 HMAC 签名链接，绝不接受共享密钥或管理端点。
func (p *Proxy) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	h := http.HandlerFunc(p.servePublicSigned)
	mux.Handle("GET /media/{media_id}", h)
	mux.Handle("GET /local/v1/media/{media_id}", h)
	return mux
}

func (p *Proxy) servePublicSigned(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		protocol.WriteError(w, protocol.Errorf(http.StatusMethodNotAllowed, protocol.CodeInvalidRequest, false, "method %s not allowed", r.Method))
		return
	}
	mediaID := r.PathValue("media_id")
	opts, err := p.verifySignedQuery(mediaID, r.URL.Query())
	if err != nil {
		p.metric("rejected")
		protocol.WriteError(w, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%v", err))
		return
	}
	p.serveMedia(w, r, mediaID, false, opts)
}

func (p *Proxy) verifySignedQuery(mediaID string, q url.Values) (SignOptions, error) {
	opts := normalizeSignOptions(SignOptions{
		Kind:   adapterv1.MediaKind(q.Get("kind")),
		Name:   q.Get("name"),
		SHA256: q.Get("sha256"),
	})
	if err := p.VerifyURLWithOptions(mediaID, q.Get("exp"), q.Get("sig"), opts); err != nil {
		return SignOptions{}, err
	}
	if opts.SHA256 == "" && opts.Kind == "" && opts.Name == "" {
		opts = p.metaStore.get(mediaID)
	}
	return opts, nil
}

// ServeHTTP 处理 `GET` / `HEAD /local/v1/media/{media_id}` 与 `/media/{media_id}` 请求。
// 鉴权支持两种方式：
// 1. 内网站点后端携带 `Authorization: Bearer <shared-secret>`（永不过期，适合同源代理与历史媒体）；
// 2. 查询参数 `?exp=<unix>&sig=<hmac>`（时效签名链接）。
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		protocol.WriteError(w, protocol.Errorf(http.StatusMethodNotAllowed, protocol.CodeInvalidRequest, false, "method %s not allowed", r.Method))
		return
	}
	mediaID := r.PathValue("media_id")
	var opts SignOptions
	if auth := r.Header.Get(adapterv1.HeaderAuthorization); auth != "" {
		token, ok := strings.CutPrefix(auth, adapterv1.AuthSchemeBearer)
		if !ok || p.secret == "" || subtle.ConstantTimeCompare([]byte(token), []byte(p.secret)) != 1 {
			p.metric("rejected")
			protocol.WriteError(w, protocol.Errorf(http.StatusUnauthorized, string(adapterv1.ErrorCodeUnauthorized), false, "invalid shared secret"))
			return
		}
		opts = p.metaStore.get(mediaID)
	} else {
		var err error
		opts, err = p.verifySignedQuery(mediaID, r.URL.Query())
		if err != nil {
			p.metric("rejected")
			protocol.WriteError(w, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%v", err))
			return
		}
	}
	p.serveMedia(w, r, mediaID, false, opts)
}

// ServeS2SHTTP 响应来自已验签白名单对端的 `GET` / `HEAD /_kizuna/v1/media/{media_id}` 请求。
// 严格禁止充当开放代理：只提供本服务器域名托管的媒体，拒绝代拉第三方服务器媒体。
func (p *Proxy) ServeS2SHTTP(w http.ResponseWriter, r *http.Request, _ string, mediaID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		protocol.WriteError(w, protocol.Errorf(http.StatusMethodNotAllowed, protocol.CodeInvalidRequest, false, "method %s not allowed", r.Method))
		return
	}
	p.serveMedia(w, r, mediaID, true, SignOptions{})
}

func (p *Proxy) serveMedia(w http.ResponseWriter, r *http.Request, mediaID string, localOnly bool, opts SignOptions) {
	localID, domain, err := ParseMediaID(mediaID)
	if err != nil {
		p.metric("rejected")
		protocol.WriteError(w, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid media_id: %v", err))
		return
	}
	if localOnly {
		if domain != p.domain {
			p.metric("rejected")
			protocol.WriteError(w, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "open proxy forbidden: media %s is not hosted on %s", mediaID, p.domain))
			return
		}
	} else if domain != p.domain {
		if p.peers == nil || !p.peers.Allowed(domain) || p.peers.IsBlocked(domain) {
			p.metric("rejected")
			protocol.WriteError(w, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "open proxy forbidden: server %s is not an allowed peer", domain))
			return
		}
	}

	// 大文件流式传输可能超过公网服务的默认 WriteTimeout，针对媒体端点单独延展写截止时间。
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(p.fetchTimeout))

	cacheControl := ""
	if !localOnly {
		cacheControl = "private, max-age=3600"
	}

	// 1. 优先命中本地磁盘缓存：校验预期 SHA-256（如有）后由 http.ServeContent 零跨网响应 200 / 206 / 416 / HEAD。
	if p.cache != nil {
		if f, meta, ok := p.cache.open(mediaID); ok {
			if opts.SHA256 != "" && meta.ContentSHA256 != "" && meta.ContentSHA256 != opts.SHA256 {
				_ = f.Close()
				p.metric("rejected")
				protocol.WriteError(w, protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeInvalidRequest, false, "media sha256 mismatch"))
				return
			}
			defer f.Close()
			p.metric("hit")
			serveFromSeeker(w, r, f, meta.ContentType, meta.ModTime, cacheControl, opts)
			return
		}
	}

	// 2. 携带预期 SHA-256 且尚未命中缓存时，先完整流式落盘校验全文件哈希，再按需服务 200/206/HEAD（ADR-0012）。
	if opts.SHA256 != "" {
		p.serveFullMiss(w, r, domain, localID, mediaID, cacheControl, opts)
		return
	}

	// 3. 未命中缓存且无哈希校验要求：HEAD 或带 Range 请求走流式透传。
	if r.Method == http.MethodHead || r.Header.Get("Range") != "" {
		p.serveRangeOrHeadMiss(w, r, domain, localID, mediaID, cacheControl, opts)
		return
	}

	// 4. 普通全量 GET：合并并发回源并流式写入磁盘 LRU 缓存后提供服务。
	p.serveFullMiss(w, r, domain, localID, mediaID, cacheControl, opts)
}

func writeSecurityHeaders(w http.ResponseWriter, contentType string, opts SignOptions) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", sandboxCSP)
	if opts.Kind == adapterv1.MediaKindFile || !isInlineSafeMIME(contentType) {
		disp := "attachment"
		if clean := sanitizeFilename(opts.Name); clean != "" {
			if formatted := mime.FormatMediaType("attachment", map[string]string{"filename": clean}); formatted != "" {
				disp = formatted
			}
		}
		w.Header().Set("Content-Disposition", disp)
	}
}

func serveFromSeeker(w http.ResponseWriter, r *http.Request, rs io.ReadSeeker, contentType string, modTime time.Time, cacheControl string, opts SignOptions) {
	w.Header().Set("Content-Type", contentType)
	writeSecurityHeaders(w, contentType, opts)
	w.Header().Set("Accept-Ranges", "bytes")
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	http.ServeContent(w, r, "", modTime, rs)
}

func (p *Proxy) openUpstream(ctx context.Context, domain, localID, mediaID, method, rangeHeader string) (int, http.Header, io.ReadCloser, *protocol.Error) {
	var (
		status int
		hdr    http.Header
		body   io.ReadCloser
		err    error
	)
	if domain == p.domain {
		if p.local == nil {
			p.metric("error")
			return 0, nil, nil, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "local media fetcher unavailable")
		}
		status, hdr, body, err = p.local.OpenMedia(ctx, localID, method, rangeHeader)
	} else {
		if p.remote == nil {
			p.metric("error")
			return 0, nil, nil, protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "remote media fetcher unavailable")
		}
		status, hdr, body, err = p.remote.OpenMedia(ctx, domain, mediaID, method, rangeHeader)
	}
	if err != nil {
		return 0, nil, nil, p.classifyFetchError(err)
	}
	return status, hdr, body, nil
}

func (p *Proxy) serveRangeOrHeadMiss(w http.ResponseWriter, r *http.Request, domain, localID, mediaID, cacheControl string, opts SignOptions) {
	fetchCtx, cancel := context.WithTimeout(r.Context(), p.fetchTimeout)
	defer cancel()

	rangeHeader := r.Header.Get("Range")
	status, hdr, body, perr := p.openUpstream(fetchCtx, domain, localID, mediaID, r.Method, rangeHeader)
	if perr != nil {
		// 部分站点后端仅注册 GET /media/{id} 未注册 HEAD：HEAD 返回 405 时自动降级为首块 Range 探测。
		if r.Method == http.MethodHead && perr.Status == http.StatusMethodNotAllowed {
			p.serveHeadViaRangeProbe(fetchCtx, w, r, domain, localID, mediaID, cacheControl, opts)
			return
		}
		protocol.WriteError(w, perr)
		return
	}
	if body != nil {
		defer body.Close()
	}

	if status == http.StatusRequestedRangeNotSatisfiable {
		if cr := hdr.Get("Content-Range"); cr != "" {
			w.Header().Set("Content-Range", cr)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", sandboxCSP)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}

	if r.Method == http.MethodHead {
		p.serveHeadUpstream(fetchCtx, w, domain, localID, mediaID, hdr, cacheControl, opts)
		return
	}

	if status == http.StatusPartialContent {
		p.servePartialUpstream(fetchCtx, w, domain, localID, mediaID, hdr, body, cacheControl, opts)
		return
	}

	// 上游未支持 Range（如旧版边车或仅返回 200 的站点）：流式落盘校验后用 http.ServeContent 切片返回 206。
	rs, meta, perr := p.streamBodyToDisk(mediaID, hdr.Get("Content-Type"), body, opts.SHA256)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	defer rs.Close()
	p.metric("miss")
	serveFromSeeker(w, r, rs, meta.ContentType, meta.ModTime, cacheControl, opts)
}

func (p *Proxy) serveHeadUpstream(ctx context.Context, w http.ResponseWriter, domain, localID, mediaID string, hdr http.Header, cacheControl string, opts SignOptions) {
	mediaType, perr := p.validateMIME(hdr.Get("Content-Type"))
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	totalSize := int64(-1)
	if rawLen := strings.TrimSpace(hdr.Get("Content-Length")); rawLen != "" {
		if n, err := strconv.ParseInt(rawLen, 10, 64); err == nil && n >= 0 {
			if n > p.maxFileBytes {
				p.metric("rejected")
				protocol.WriteError(w, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "media exceeds max file size %d bytes", p.maxFileBytes))
				return
			}
			totalSize = n
		}
	}
	if info, ok := p.verified.get(mediaID, p.now()); ok {
		if totalSize < 0 && info.totalSize >= 0 {
			totalSize = info.totalSize
		}
	} else {
		info, perr := p.verifyPrefix(ctx, domain, localID, mediaID)
		if perr != nil {
			protocol.WriteError(w, perr)
			return
		}
		if totalSize < 0 && info.totalSize >= 0 {
			totalSize = info.totalSize
		}
	}
	p.metric("miss")
	w.Header().Set("Content-Type", mediaType)
	writeSecurityHeaders(w, mediaType, opts)
	w.Header().Set("Accept-Ranges", "bytes")
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	if totalSize >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(totalSize, 10))
	}
	w.WriteHeader(http.StatusOK)
}

func (p *Proxy) serveHeadViaRangeProbe(ctx context.Context, w http.ResponseWriter, r *http.Request, domain, localID, mediaID, cacheControl string, opts SignOptions) {
	info, perr := p.verifyPrefix(ctx, domain, localID, mediaID)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	if p.cache != nil {
		if f, meta, ok := p.cache.open(mediaID); ok {
			defer f.Close()
			p.metric("miss")
			serveFromSeeker(w, r, f, meta.ContentType, meta.ModTime, cacheControl, opts)
			return
		}
	}
	p.metric("miss")
	w.Header().Set("Content-Type", info.contentType)
	writeSecurityHeaders(w, info.contentType, opts)
	w.Header().Set("Accept-Ranges", "bytes")
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	if info.totalSize >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(info.totalSize, 10))
	}
	w.WriteHeader(http.StatusOK)
}

func (p *Proxy) servePartialUpstream(ctx context.Context, w http.ResponseWriter, domain, localID, mediaID string, hdr http.Header, body io.Reader, cacheControl string, opts SignOptions) {
	mediaType, perr := p.validateMIME(hdr.Get("Content-Type"))
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	start, end, total, ok := parseContentRange(hdr.Get("Content-Range"))
	if !ok {
		p.metric("error")
		protocol.WriteError(w, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "upstream returned invalid Content-Range %q", hdr.Get("Content-Range")))
		return
	}
	if total > p.maxFileBytes {
		p.metric("rejected")
		protocol.WriteError(w, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "media exceeds max file size %d bytes", p.maxFileBytes))
		return
	}
	partLen := end - start + 1

	var headBuf []byte
	if start == 0 {
		wantSniff := min(partLen, int64(sniffBytes))
		headBuf = make([]byte, wantSniff)
		n, err := io.ReadFull(body, headBuf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			p.metric("error")
			protocol.WriteError(w, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "read media header: %v", err))
			return
		}
		headBuf = headBuf[:n]
		if perr := p.validateSniff(mediaType, headBuf); perr != nil {
			protocol.WriteError(w, perr)
			return
		}
		p.verified.set(mediaID, verifiedInfo{contentType: mediaType, totalSize: total, expiresAt: p.now().Add(verifiedTTL)})
	} else if _, ok := p.verified.get(mediaID, p.now()); !ok {
		if _, perr := p.verifyPrefix(ctx, domain, localID, mediaID); perr != nil {
			protocol.WriteError(w, perr)
			return
		}
	}

	// 若该 206 实际覆盖了整个文件 [0, total-1] 且可放入缓存，边向客户端透传边落盘并计算内容哈希。
	var (
		teeFile *os.File
		teePath string
		teeOK   bool
		hasher  = sha256.New()
	)
	if p.cache != nil && start == 0 && end == total-1 && total <= p.cache.maxBytes {
		if tf, err := p.cache.createTemp(); err == nil {
			teeFile = tf
			teePath = tf.Name()
			teeOK = true
			if len(headBuf) > 0 {
				_, _ = hasher.Write(headBuf)
				if _, err := teeFile.Write(headBuf); err != nil {
					teeOK = false
				}
			}
		}
	}
	defer func() {
		if teeFile != nil {
			_ = teeFile.Close()
		}
		if teePath != "" {
			_ = os.Remove(teePath)
		}
	}()

	p.metric("miss")
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	w.Header().Set("Content-Length", strconv.FormatInt(partLen, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	writeSecurityHeaders(w, mediaType, opts)
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	w.WriteHeader(http.StatusPartialContent)

	var written int64
	if len(headBuf) > 0 {
		n, err := w.Write(headBuf)
		written += int64(n)
		if err != nil {
			return
		}
	}
	remaining := partLen - int64(len(headBuf))
	if remaining > 0 {
		src := io.LimitReader(body, remaining)
		dst := io.Writer(w)
		if teeOK && teeFile != nil {
			dst = io.MultiWriter(w, teeFile, hasher)
		}
		buf := make([]byte, copyBufSize)
		n, err := io.CopyBuffer(dst, src, buf)
		written += n
		if err != nil {
			return
		}
	}
	if teeOK && teeFile != nil && written == total {
		if err := teeFile.Close(); err == nil {
			teeFile = nil
			contentSHA := hex.EncodeToString(hasher.Sum(nil))
			if stored, err := p.cache.put(mediaID, mediaType, contentSHA, teePath, total, p.now()); err == nil && stored {
				teePath = ""
			}
		}
	}
}

// verifyPrefix 通过 `Range: bytes=0-511` 探测并校验远端媒体的 MIME、总大小与首 512 字节内容嗅探，
// 防止中段 Range 透传绕过反 HTML/SVG/JS 嗅探检查。
func (p *Proxy) verifyPrefix(ctx context.Context, domain, localID, mediaID string) (verifiedInfo, *protocol.Error) {
	status, hdr, body, perr := p.openUpstream(ctx, domain, localID, mediaID, http.MethodGet, "bytes=0-511")
	if perr != nil {
		return verifiedInfo{}, perr
	}
	defer body.Close()

	mediaType, perr := p.validateMIME(hdr.Get("Content-Type"))
	if perr != nil {
		return verifiedInfo{}, perr
	}

	if status == http.StatusPartialContent {
		start, end, total, ok := parseContentRange(hdr.Get("Content-Range"))
		if !ok || start != 0 {
			p.metric("error")
			return verifiedInfo{}, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "upstream returned invalid prefix Content-Range %q", hdr.Get("Content-Range"))
		}
		if total > p.maxFileBytes {
			p.metric("rejected")
			return verifiedInfo{}, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "media exceeds max file size %d bytes", p.maxFileBytes)
		}
		want := min(end-start+1, int64(sniffBytes))
		buf := make([]byte, want)
		n, err := io.ReadFull(body, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			p.metric("error")
			return verifiedInfo{}, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "read media prefix: %v", err)
		}
		if perr := p.validateSniff(mediaType, buf[:n]); perr != nil {
			return verifiedInfo{}, perr
		}
		info := verifiedInfo{contentType: mediaType, totalSize: total, expiresAt: p.now().Add(verifiedTTL)}
		p.verified.set(mediaID, info)
		return info, nil
	}

	if status == http.StatusOK {
		// 上游不支持 Range：直接将本次 200 流落盘并完成全量校验，避免浪费传输。
		rs, meta, perr := p.streamBodyToDisk(mediaID, hdr.Get("Content-Type"), body, "")
		if perr != nil {
			return verifiedInfo{}, perr
		}
		_ = rs.Close()
		info := verifiedInfo{contentType: meta.ContentType, totalSize: meta.Size, expiresAt: p.now().Add(verifiedTTL)}
		p.verified.set(mediaID, info)
		return info, nil
	}

	p.metric("error")
	return verifiedInfo{}, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "unexpected upstream prefix status %d", status)
}

var errTooLargeForCache = errors.New("media exceeds cache capacity")

func (p *Proxy) serveFullMiss(w http.ResponseWriter, r *http.Request, domain, localID, mediaID, cacheControl string, opts SignOptions) {
	// 合并同一 media_id（及预期哈希）的并发回源，避免多路同时拉取大文件。
	flightKey := mediaID + "|" + opts.SHA256
	fetchErr := p.flights.do(r.Context(), flightKey, func(bgCtx context.Context) error {
		if p.cache != nil {
			if f, meta, ok := p.cache.open(mediaID); ok {
				_ = f.Close()
				if opts.SHA256 != "" && meta.ContentSHA256 != "" && meta.ContentSHA256 != opts.SHA256 {
					p.metric("rejected")
					return protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeInvalidRequest, false, "media sha256 mismatch")
				}
				return nil
			}
		}
		fetchCtx, cancel := context.WithTimeout(bgCtx, p.fetchTimeout)
		defer cancel()
		status, hdr, body, perr := p.openUpstream(fetchCtx, domain, localID, mediaID, http.MethodGet, "")
		if perr != nil {
			return perr
		}
		defer body.Close()
		if status != http.StatusOK {
			p.metric("error")
			return protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "unexpected upstream status %d", status)
		}
		rs, meta, stored, perr := p.streamBodyToDiskDetail(mediaID, hdr.Get("Content-Type"), body, opts.SHA256)
		if perr != nil {
			return perr
		}
		_ = rs.Close()
		p.verified.set(mediaID, verifiedInfo{contentType: meta.ContentType, totalSize: meta.Size, expiresAt: p.now().Add(verifiedTTL)})
		if !stored {
			return errTooLargeForCache
		}
		return nil
	})

	if errors.Is(fetchErr, errTooLargeForCache) {
		p.streamDirectUncached(w, r, domain, localID, mediaID, cacheControl, opts)
		return
	}
	if fetchErr != nil {
		var pe *protocol.Error
		if errors.As(fetchErr, &pe) {
			protocol.WriteError(w, pe)
			return
		}
		protocol.WriteError(w, protocol.Errorf(http.StatusGatewayTimeout, protocol.CodeNetwork, true, "media fetch interrupted: %v", fetchErr))
		return
	}
	if p.cache != nil {
		if f, meta, ok := p.cache.open(mediaID); ok {
			defer f.Close()
			if opts.SHA256 != "" && meta.ContentSHA256 != "" && meta.ContentSHA256 != opts.SHA256 {
				p.metric("rejected")
				protocol.WriteError(w, protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeInvalidRequest, false, "media sha256 mismatch"))
				return
			}
			p.metric("miss")
			serveFromSeeker(w, r, f, meta.ContentType, meta.ModTime, cacheControl, opts)
			return
		}
	}
	// 极端情况：刚写入即被并发淘汰，直接走流式回源。
	p.streamDirectUncached(w, r, domain, localID, mediaID, cacheControl, opts)
}

func (p *Proxy) streamDirectUncached(w http.ResponseWriter, r *http.Request, domain, localID, mediaID, cacheControl string, opts SignOptions) {
	fetchCtx, cancel := context.WithTimeout(r.Context(), p.fetchTimeout)
	defer cancel()
	status, hdr, body, perr := p.openUpstream(fetchCtx, domain, localID, mediaID, http.MethodGet, "")
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	defer body.Close()
	if status != http.StatusOK {
		p.metric("error")
		protocol.WriteError(w, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "unexpected upstream status %d", status))
		return
	}
	rs, meta, perr := p.streamBodyToDisk(mediaID, hdr.Get("Content-Type"), body, opts.SHA256)
	if perr != nil {
		protocol.WriteError(w, perr)
		return
	}
	defer rs.Close()
	p.metric("miss")
	serveFromSeeker(w, r, rs, meta.ContentType, meta.ModTime, cacheControl, opts)
}

type readSeekCloser interface {
	io.ReadSeeker
	io.Closer
}

func (p *Proxy) streamBodyToDisk(mediaID, rawContentType string, body io.Reader, expectedSHA256 string) (readSeekCloser, cacheMeta, *protocol.Error) {
	rs, meta, _, perr := p.streamBodyToDiskDetail(mediaID, rawContentType, body, expectedSHA256)
	return rs, meta, perr
}

// streamBodyToDiskDetail 流式读取上游响应体写入临时文件，同步完成 MIME、首 512 字节嗅探、maxFileBytes 与可选 SHA-256 校验；
// 落盘后若大小允许则按内容哈希去重原子提交到磁盘 LRU 缓存，否则返回关闭时自动删除的临时文件句柄。
func (p *Proxy) streamBodyToDiskDetail(mediaID, rawContentType string, body io.Reader, expectedSHA256 string) (readSeekCloser, cacheMeta, bool, *protocol.Error) {
	mediaType, perr := p.validateMIME(rawContentType)
	if perr != nil {
		return nil, cacheMeta{}, false, perr
	}
	headBuf := make([]byte, sniffBytes)
	headN, headErr := io.ReadFull(body, headBuf)
	if headErr != nil && !errors.Is(headErr, io.EOF) && !errors.Is(headErr, io.ErrUnexpectedEOF) {
		p.metric("error")
		return nil, cacheMeta{}, false, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "read media header: %v", headErr)
	}
	headBuf = headBuf[:headN]
	if int64(headN) > p.maxFileBytes {
		p.metric("rejected")
		return nil, cacheMeta{}, false, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "media exceeds max file size %d bytes", p.maxFileBytes)
	}
	if perr := p.validateSniff(mediaType, headBuf); perr != nil {
		return nil, cacheMeta{}, false, perr
	}

	tmpFile, err := p.cache.createTemp()
	if err != nil {
		p.metric("error")
		return nil, cacheMeta{}, false, protocol.Errorf(http.StatusInternalServerError, protocol.CodeInternalError, true, "create temp media file: %v", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := sha256.New()
	var total int64
	if headN > 0 {
		_, _ = hasher.Write(headBuf)
		n, err := tmpFile.Write(headBuf)
		if err != nil {
			cleanup()
			p.metric("error")
			return nil, cacheMeta{}, false, protocol.Errorf(http.StatusInternalServerError, protocol.CodeInternalError, true, "write temp media header: %v", err)
		}
		total += int64(n)
	}
	if headErr == nil {
		remainLimit := p.maxFileBytes - total + 1
		buf := make([]byte, copyBufSize)
		n, err := io.CopyBuffer(io.MultiWriter(tmpFile, hasher), io.LimitReader(body, remainLimit), buf)
		if err != nil {
			cleanup()
			p.metric("error")
			return nil, cacheMeta{}, false, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "stream media body: %v", err)
		}
		total += n
		if total > p.maxFileBytes {
			cleanup()
			p.metric("rejected")
			return nil, cacheMeta{}, false, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "media exceeds max file size %d bytes", p.maxFileBytes)
		}
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if expectedSHA256 != "" && actualSHA != strings.ToLower(strings.TrimSpace(expectedSHA256)) {
		cleanup()
		p.metric("rejected")
		return nil, cacheMeta{}, false, protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeInvalidRequest, false, "media sha256 mismatch: expected %s got %s", expectedSHA256, actualSHA)
	}

	now := p.now().Truncate(time.Second)
	meta := cacheMeta{MediaID: mediaID, ContentType: mediaType, ContentSHA256: actualSHA, Size: total, ModTime: now}
	p.verified.set(mediaID, verifiedInfo{contentType: mediaType, totalSize: total, expiresAt: p.now().Add(verifiedTTL)})

	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		p.metric("error")
		return nil, cacheMeta{}, false, protocol.Errorf(http.StatusInternalServerError, protocol.CodeInternalError, true, "close temp media file: %v", err)
	}

	if stored, err := p.cache.put(mediaID, mediaType, actualSHA, tmpPath, total, now); err == nil && stored {
		if f, cachedMeta, ok := p.cache.open(mediaID); ok {
			return f, cachedMeta, true, nil
		}
	}

	// 文件大于 maxCacheBytes（或入缓存失败）：打开临时文件并随 Close 自动删除。
	f, err := os.Open(tmpPath) //nolint:gosec // tmpPath 由同目录 os.CreateTemp 生成。
	if err != nil {
		_ = os.Remove(tmpPath)
		p.metric("error")
		return nil, cacheMeta{}, false, protocol.Errorf(http.StatusInternalServerError, protocol.CodeInternalError, true, "reopen temp media file: %v", err)
	}
	return &tempReadSeekCloser{File: f, path: tmpPath}, meta, false, nil
}

func (p *Proxy) classifyFetchError(err error) *protocol.Error {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		if pe.Status == http.StatusRequestEntityTooLarge || pe.Status == http.StatusForbidden {
			p.metric("rejected")
		} else {
			p.metric("error")
		}
		return pe
	}
	if se, ok := extractHTTPStatus(err); ok {
		switch se.status {
		case http.StatusNotFound:
			p.metric("error")
			return protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "media unavailable: %v", err)
		case http.StatusMethodNotAllowed:
			return protocol.Errorf(http.StatusMethodNotAllowed, protocol.CodeInvalidRequest, false, "method not allowed: %v", err)
		case http.StatusRequestEntityTooLarge:
			p.metric("rejected")
			return protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "%v", err)
		default:
			p.metric("error")
			return protocol.Errorf(se.status, protocol.CodeNetwork, se.retryable, "media unavailable: %v", err)
		}
	}
	p.metric("error")
	return protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "media unavailable: %v", err)
}

type httpStatusInfo struct {
	status    int
	retryable bool
}

// extractHTTPStatus 从 site.Error 等带 HTTPStatus 方法的错误中提取状态码，避免 media 与 site 循环依赖。
func extractHTTPStatus(err error) (httpStatusInfo, bool) {
	type statusCarrier interface {
		HTTPStatus() (status int, retryable bool)
	}
	var sc statusCarrier
	if errors.As(err, &sc) {
		st, retry := sc.HTTPStatus()
		if st > 0 {
			return httpStatusInfo{status: st, retryable: retry}, true
		}
	}
	return httpStatusInfo{}, false
}

func (p *Proxy) validateMIME(contentType string) (string, *protocol.Error) {
	mediaType := normalizeMIME(contentType)
	if !p.allowedMIME[mediaType] {
		p.metric("rejected")
		return "", protocol.Errorf(http.StatusUnsupportedMediaType, protocol.CodeInvalidRequest, false, "media type %q is not allowed", mediaType)
	}
	return mediaType, nil
}

// validateSniff 防止将 HTML/SVG/JS 伪装成安全内联图片/音视频 MIME；
// 若运维在白名单中显式放行了非内联类型（如 text/html、image/svg+xml），则允许通过但由 writeSecurityHeaders 强制附件下载。
func (p *Proxy) validateSniff(mediaType string, head []byte) *protocol.Error {
	if len(head) == 0 || !isInlineSafeMIME(mediaType) {
		return nil
	}
	sniffed := strings.ToLower(http.DetectContentType(head))
	if strings.HasPrefix(sniffed, "text/html") || strings.Contains(sniffed, "svg") || strings.Contains(sniffed, "javascript") {
		p.metric("rejected")
		return protocol.Errorf(http.StatusUnsupportedMediaType, protocol.CodeInvalidRequest, false, "media payload failed content inspection (%s)", sniffed)
	}
	trimmed := bytes.TrimSpace(head)
	if len(trimmed) >= 4 && strings.HasPrefix(strings.ToLower(string(trimmed[:min(len(trimmed), 64)])), "<svg") {
		p.metric("rejected")
		return protocol.Errorf(http.StatusUnsupportedMediaType, protocol.CodeInvalidRequest, false, "media payload failed content inspection (svg)")
	}
	return nil
}

// parseContentRange 解析标准 RFC 9110 `bytes <start>-<end>/<total>` 响应头。
func parseContentRange(raw string) (start, end, total int64, ok bool) {
	rest, hasPrefix := strings.CutPrefix(strings.TrimSpace(raw), "bytes ")
	if !hasPrefix {
		return 0, 0, 0, false
	}
	span, totalStr, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || totalStr == "*" {
		return 0, 0, 0, false
	}
	startStr, endStr, hasDash := strings.Cut(span, "-")
	if !hasDash {
		return 0, 0, 0, false
	}
	var err1, err2, err3 error
	start, err1 = strconv.ParseInt(startStr, 10, 64)
	end, err2 = strconv.ParseInt(endStr, 10, 64)
	total, err3 = strconv.ParseInt(totalStr, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	if start < 0 || end < start || total <= 0 || end >= total {
		return 0, 0, 0, false
	}
	return start, end, total, true
}

// CacheStats 返回当前磁盘缓存条目数与去重后的字节占用（供测试与指标使用）。
func (p *Proxy) CacheStats() (items int, usedBytes int64) {
	if p.cache == nil {
		return 0, 0
	}
	return p.cache.stats()
}
