package media_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/media"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

type stubBlob struct {
	ContentType string
	Data        []byte
}

type stubPeers struct {
	allowed map[string]bool
	blocked map[string]bool
}

func (s stubPeers) Allowed(domain string) bool   { return s.allowed[domain] }
func (s stubPeers) IsBlocked(domain string) bool { return s.blocked[domain] }

type stubRemote struct {
	calls          atomic.Int32
	blobs          map[string]stubBlob
	disableRange   bool
	rejectHead405  bool
	fetchBlockCh   chan struct{}
	fetchStartedCh chan struct{}
}

func (s *stubRemote) OpenMedia(_ context.Context, _, mediaID, method, rangeHeader string) (int, http.Header, io.ReadCloser, error) {
	s.calls.Add(1)
	if s.fetchStartedCh != nil {
		select {
		case s.fetchStartedCh <- struct{}{}:
		default:
		}
	}
	if s.fetchBlockCh != nil {
		<-s.fetchBlockCh
	}
	if method == http.MethodHead && s.rejectHead405 {
		return 0, nil, nil, protocol.Errorf(http.StatusMethodNotAllowed, protocol.CodeInvalidRequest, false, "head not allowed")
	}
	b, ok := s.blobs[mediaID]
	if !ok {
		return 0, nil, nil, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "not found")
	}
	if s.disableRange {
		hdr := make(http.Header)
		hdr.Set("Content-Type", b.ContentType)
		if method == http.MethodHead {
			return http.StatusOK, hdr, io.NopCloser(bytes.NewReader(nil)), nil
		}
		return http.StatusOK, hdr, io.NopCloser(bytes.NewReader(b.Data)), nil
	}
	return serveStubBytes(b.ContentType, b.Data, method, rangeHeader)
}

type stubLocal struct {
	calls atomic.Int32
	blobs map[string]stubBlob
}

func (s *stubLocal) OpenMedia(_ context.Context, localID, method, rangeHeader string) (int, http.Header, io.ReadCloser, error) {
	s.calls.Add(1)
	b, ok := s.blobs[localID]
	if !ok {
		return 0, nil, nil, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "not found")
	}
	return serveStubBytes(b.ContentType, b.Data, method, rangeHeader)
}

func serveStubBytes(contentType string, data []byte, method, rangeHeader string) (int, http.Header, io.ReadCloser, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/media", nil)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	rec.Header().Set("Content-Type", contentType)
	http.ServeContent(rec, req, "", time.Time{}, bytes.NewReader(data))
	res := rec.Result()
	return res.StatusCode, res.Header, res.Body, nil
}

// minimalPNG 是一个合法 PNG 文件头加少量数据，满足 MIME 与内容嗅探。
var minimalPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}

// minimalMP4 是一段以 ftyp 盒子开头的合法 MP4 字节流。
var minimalMP4 = append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'}, bytes.Repeat([]byte("0123456789abcdef"), 64)...)

func TestMediaProxySignatureBearerLimitsDiskCacheAndAntiOpenProxy(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	png1 := append(append([]byte(nil), minimalPNG...), make([]byte, 30)...)
	png2 := append(append([]byte(nil), minimalPNG...), make([]byte, 35)...)
	tooBig := append(append([]byte(nil), minimalPNG...), make([]byte, 200)...)

	remote := &stubRemote{blobs: map[string]stubBlob{
		"img1@site-b.example": {ContentType: "image/png", Data: png1},
		"img2@site-b.example": {ContentType: "image/png", Data: png2},
		"big@site-b.example":  {ContentType: "image/png", Data: tooBig},
		"html@site-b.example": {ContentType: "image/png", Data: []byte("<html><script>alert(1)</script></html>")},
		"svg@site-b.example":  {ContentType: "image/png", Data: []byte("  <svg onload=alert(1)></svg>")},
		"pdf@site-b.example":  {ContentType: "application/pdf", Data: []byte("%PDF-1.7")},
	}}
	local := &stubLocal{blobs: map[string]stubBlob{
		"av1": {ContentType: "image/png", Data: png1},
	}}
	peers := stubPeers{
		allowed: map[string]bool{"site-b.example": true, "blocked.example": true},
		blocked: map[string]bool{"blocked.example": true},
	}

	cacheDir := t.TempDir()
	const secret = "media-test-secret-0123456789abcdef"
	p := media.New(media.Options{
		Domain:        "site-a.example",
		Secret:        secret,
		ProxyBaseURL:  "http://127.0.0.1:8449",
		CacheDir:      cacheDir,
		URLTTL:        time.Hour,
		MaxFileBytes:  64,
		MaxCacheBytes: 64, // 最多容纳 1 张 png，写入第 2 张时淘汰第 1 张
		AllowedMIME:   []string{"image/png"},
		Local:         local,
		Remote:        remote,
		Peers:         peers,
		Now:           func() time.Time { return now },
	})
	defer p.Close()

	mux := http.NewServeMux()
	mux.Handle("GET /local/v1/media/{media_id}", p)

	// 1. 合法签名 URL 拉取并落盘缓存，二次访问命中磁盘缓存不回源。
	signed := p.SignURL("img1@site-b.example")
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), png1) {
			t.Fatalf("signed media GET status = %d, len = %d", rec.Code, rec.Body.Len())
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Accept-Ranges") != "bytes" {
			t.Fatalf("missing security or range headers: %v", rec.Header())
		}
	}
	if remote.calls.Load() != 1 {
		t.Fatalf("expected disk cache hit on second request, remote calls = %d", remote.calls.Load())
	}

	// 2. 篡改签名或过期必须被拒（403）；Bearer 共享密钥鉴权永不过期，错误密钥返回 401。
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/local/v1/media/img1@site-b.example?exp=9999999999&sig=tampered", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tampered signature status = %d, want 403", rec.Code)
	}
	now = now.Add(2 * time.Hour)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expired signature status = %d, want 403", rec.Code)
	}

	bearerReq := httptest.NewRequest(http.MethodGet, "/local/v1/media/img1@site-b.example", nil)
	bearerReq.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+secret)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, bearerReq)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), png1) {
		t.Fatalf("bearer auth after expiry: status=%d len=%d", rec.Code, rec.Body.Len())
	}

	badBearerReq := httptest.NewRequest(http.MethodGet, "/local/v1/media/img1@site-b.example", nil)
	badBearerReq.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+"wrong-secret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, badBearerReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer auth status = %d, want 401", rec.Code)
	}
	now = now.Add(-2 * time.Hour)

	// 3. 磁盘缓存重启恢复：用同一 CacheDir 创建新 Proxy，命中已有缓存且不回源。
	pRestarted := media.New(media.Options{
		Domain: "site-a.example", Secret: secret, ProxyBaseURL: "http://127.0.0.1:8449",
		CacheDir: cacheDir, URLTTL: time.Hour, MaxFileBytes: 64, MaxCacheBytes: 64,
		AllowedMIME: []string{"image/png"}, Local: local, Remote: remote, Peers: peers,
		Now: func() time.Time { return now },
	})
	defer pRestarted.Close()
	if items, used := pRestarted.CacheStats(); items != 1 || used != int64(len(png1)) {
		t.Fatalf("restarted cache stats = (%d, %d), want (1, %d)", items, used, len(png1))
	}

	// 4. 缓存上限：拉取第 2 张图片后淘汰第 1 张，缓存字节数不超过上限。
	u2, _ := url.Parse(p.SignURL("img2@site-b.example"))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u2.RequestURI(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("img2 status = %d, want 200", rec.Code)
	}
	items, used := p.CacheStats()
	if items != 1 || used > 64 {
		t.Fatalf("cache stats after eviction = (%d, %d), want (1, <=64)", items, used)
	}

	// 5. 文件大小限制（413）与 MIME/HTML/SVG 内容嗅探限制（415）。
	for _, tc := range []struct {
		id   string
		want int
	}{
		{"big@site-b.example", http.StatusRequestEntityTooLarge},
		{"pdf@site-b.example", http.StatusUnsupportedMediaType},
		{"html@site-b.example", http.StatusUnsupportedMediaType},
		{"svg@site-b.example", http.StatusUnsupportedMediaType},
	} {
		uu, _ := url.Parse(p.SignURL(tc.id))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, uu.RequestURI(), nil))
		if rec.Code != tc.want {
			t.Errorf("media %s status = %d, want %d (body=%s)", tc.id, rec.Code, tc.want, rec.Body.String())
		}
	}

	// 6. 严禁开放代理：非白名单服务器、被屏蔽服务器，以及通过 S2S 借本站拉取第三方媒体均被拒绝。
	for _, id := range []string{"x@evil.example", "x@blocked.example"} {
		uu, _ := url.Parse(p.SignURL(id))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, uu.RequestURI(), nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("open proxy %s status = %d, want 403", id, rec.Code)
		}
	}
	s2sRec := httptest.NewRecorder()
	p.ServeS2SHTTP(s2sRec, httptest.NewRequest(http.MethodGet, "/_kizuna/v1/media/img1@site-b.example", nil), "site-b.example", "img1@site-b.example")
	if s2sRec.Code != http.StatusForbidden {
		t.Fatalf("ServeS2SHTTP for non-local media = %d, want 403", s2sRec.Code)
	}
	s2sOK := httptest.NewRecorder()
	s2sReq := httptest.NewRequest(http.MethodGet, "/_kizuna/v1/media/av1@site-a.example", nil)
	s2sReq.Header.Set("Range", "bytes=0-7")
	p.ServeS2SHTTP(s2sOK, s2sReq, "site-b.example", "av1@site-a.example")
	if s2sOK.Code != http.StatusPartialContent || !bytes.Equal(s2sOK.Body.Bytes(), png1[:8]) {
		t.Fatalf("ServeS2SHTTP range for local media = status=%d body=%x", s2sOK.Code, s2sOK.Body.Bytes())
	}
}

func TestMediaProxyRangeStreamingSniffGuardAndLegacyFallback(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	const secret = "range-test-secret-0123456789abcdef"

	// 1. 支持 Range 的上游：首块、中段拖动、HEAD、416 与伪装 HTML 中段 Range 防绕过。
	disguisedHTML := append([]byte("<html><script>alert(1)</script></html>"), bytes.Repeat([]byte("A"), 200)...)
	remote := &stubRemote{blobs: map[string]stubBlob{
		"vid1@site-b.example": {ContentType: "video/mp4", Data: minimalMP4},
		"xss@site-b.example":  {ContentType: "video/mp4", Data: disguisedHTML},
	}}
	peers := stubPeers{allowed: map[string]bool{"site-b.example": true}}
	p := media.New(media.Options{
		Domain: "site-a.example", Secret: secret, ProxyBaseURL: "http://127.0.0.1:8449",
		CacheDir: t.TempDir(), MaxFileBytes: 1 << 20, MaxCacheBytes: 1 << 20,
		AllowedMIME: []string{"video/mp4"}, Remote: remote, Peers: peers,
		Now: func() time.Time { return now },
	})
	defer p.Close()

	mux := http.NewServeMux()
	mux.Handle("GET /local/v1/media/{media_id}", p)

	doReq := func(method, mediaID, rng string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/local/v1/media/"+mediaID, nil)
		req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+secret)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1a. 尝试用中段 Range 绕过 HTML 嗅探：必须先探测首 512 字节并拒绝 415。
	xssRec := doReq(http.MethodGet, "xss@site-b.example", "bytes=100-150")
	if xssRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("mid-file range on disguised HTML status = %d, want 415", xssRec.Code)
	}

	// 1b. 中段 Range（首次）：触发一次首块嗅探 + 透传目标分片。
	midRec := doReq(http.MethodGet, "vid1@site-b.example", "bytes=100-199")
	if midRec.Code != http.StatusPartialContent || !bytes.Equal(midRec.Body.Bytes(), minimalMP4[100:200]) {
		t.Fatalf("mid range status=%d len=%d range=%q", midRec.Code, midRec.Body.Len(), midRec.Header().Get("Content-Range"))
	}
	callsAfterFirstSeek := remote.calls.Load()

	// 1c. 再次拖动到另一中段：复用 verifiedMeta，仅发 1 次上游请求（不再重复探测首块）。
	seekRec := doReq(http.MethodGet, "vid1@site-b.example", "bytes=300-399")
	if seekRec.Code != http.StatusPartialContent || !bytes.Equal(seekRec.Body.Bytes(), minimalMP4[300:400]) {
		t.Fatalf("second seek status=%d len=%d", seekRec.Code, seekRec.Body.Len())
	}
	if remote.calls.Load() != callsAfterFirstSeek+1 {
		t.Fatalf("expected 1 upstream call on cached verifiedMeta, got %d -> %d", callsAfterFirstSeek, remote.calls.Load())
	}

	// 1d. 越界 Range 返回 416。
	oobRec := doReq(http.MethodGet, "vid1@site-b.example", "bytes=999999-1000000")
	if oobRec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("out-of-range status = %d, want 416", oobRec.Code)
	}

	// 1e. HEAD 探测返回 200、Accept-Ranges 与完整 Content-Length（含上游 405 HEAD 降级探测）。
	remote.rejectHead405 = true
	headRec := doReq(http.MethodHead, "vid1@site-b.example", "")
	if headRec.Code != http.StatusOK || headRec.Header().Get("Accept-Ranges") != "bytes" || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD fallback status=%d headers=%v bodyLen=%d", headRec.Code, headRec.Header(), headRec.Body.Len())
	}

	// 1f. 完整范围 Range (`bytes=0-`) 边播边落盘，后续请求直接命中磁盘缓存不再回源。
	fullRangeRec := doReq(http.MethodGet, "vid1@site-b.example", "bytes=0-")
	if fullRangeRec.Code != http.StatusPartialContent || !bytes.Equal(fullRangeRec.Body.Bytes(), minimalMP4) {
		t.Fatalf("open-ended range status=%d len=%d want %d", fullRangeRec.Code, fullRangeRec.Body.Len(), len(minimalMP4))
	}
	callsBeforeHit := remote.calls.Load()
	cachedSeek := doReq(http.MethodGet, "vid1@site-b.example", "bytes=50-99")
	if cachedSeek.Code != http.StatusPartialContent || !bytes.Equal(cachedSeek.Body.Bytes(), minimalMP4[50:100]) {
		t.Fatalf("cached seek status=%d len=%d", cachedSeek.Code, cachedSeek.Body.Len())
	}
	if remote.calls.Load() != callsBeforeHit {
		t.Fatalf("expected zero upstream calls after opportunistic cache commit, got %d -> %d", callsBeforeHit, remote.calls.Load())
	}

	// 2. 不支持 Range 的旧版上游（仅返回 200）：自动降级为流式落盘 + 本地 http.ServeContent 切片返回 206。
	legacyRemote := &stubRemote{
		disableRange: true,
		blobs:        map[string]stubBlob{"legacy@site-b.example": {ContentType: "video/mp4", Data: minimalMP4}},
	}
	pLegacy := media.New(media.Options{
		Domain: "site-a.example", Secret: secret, ProxyBaseURL: "http://127.0.0.1:8449",
		CacheDir: t.TempDir(), MaxFileBytes: 1 << 20, MaxCacheBytes: 1 << 20,
		AllowedMIME: []string{"video/mp4"}, Remote: legacyRemote, Peers: peers,
		Now: func() time.Time { return now },
	})
	defer pLegacy.Close()
	legacyMux := http.NewServeMux()
	legacyMux.Handle("GET /local/v1/media/{media_id}", pLegacy)

	req := httptest.NewRequest(http.MethodGet, "/local/v1/media/legacy@site-b.example", nil)
	req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+secret)
	req.Header.Set("Range", "bytes=24-63")
	rec := httptest.NewRecorder()
	legacyMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), minimalMP4[24:64]) {
		t.Fatalf("legacy fallback status=%d len=%d range=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Range"))
	}
	if legacyRemote.calls.Load() != 1 {
		t.Fatalf("legacy fallback calls = %d, want 1", legacyRemote.calls.Load())
	}
}

func TestMediaProxySingleflightDeduplicatesConcurrentFetches(t *testing.T) {
	const secret = "sf-test-secret-0123456789abcdef0"
	remote := &stubRemote{
		blobs:          map[string]stubBlob{"hot@site-b.example": {ContentType: "image/png", Data: minimalPNG}},
		fetchBlockCh:   make(chan struct{}),
		fetchStartedCh: make(chan struct{}, 4),
	}
	p := media.New(media.Options{
		Domain: "site-a.example", Secret: secret, ProxyBaseURL: "http://127.0.0.1:8449",
		CacheDir: t.TempDir(), MaxFileBytes: 1 << 20, MaxCacheBytes: 1 << 20,
		AllowedMIME: []string{"image/png"}, Remote: remote,
		Peers: stubPeers{allowed: map[string]bool{"site-b.example": true}},
	})
	defer p.Close()
	mux := http.NewServeMux()
	mux.Handle("GET /local/v1/media/{media_id}", p)

	var wg sync.WaitGroup
	const concurrency = 4
	results := make([]int, concurrency)
	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/local/v1/media/hot@site-b.example", nil)
			req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+secret)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			results[idx] = rec.Code
		}(i)
	}
	<-remote.fetchStartedCh
	time.Sleep(20 * time.Millisecond)
	close(remote.fetchBlockCh)
	wg.Wait()

	for i, code := range results {
		if code != http.StatusOK {
			t.Errorf("worker %d status = %d, want 200", i, code)
		}
	}
	if remote.calls.Load() != 1 {
		t.Fatalf("singleflight upstream calls = %d, want 1", remote.calls.Load())
	}
}
