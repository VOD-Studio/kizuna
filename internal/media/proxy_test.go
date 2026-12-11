package media_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VOD-Studio/kizuna/internal/media"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

type stubPeers struct {
	allowed map[string]bool
	blocked map[string]bool
}

func (s stubPeers) Allowed(domain string) bool   { return s.allowed[domain] }
func (s stubPeers) IsBlocked(domain string) bool { return s.blocked[domain] }

type stubRemote struct {
	calls atomic.Int32
	blobs map[string]media.Blob
}

func (s *stubRemote) GetMedia(_ context.Context, _, mediaID string, maxBytes int64) (string, []byte, error) {
	s.calls.Add(1)
	b, ok := s.blobs[mediaID]
	if !ok {
		return "", nil, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "not found")
	}
	if int64(len(b.Data)) > maxBytes {
		return "", nil, protocol.Errorf(http.StatusRequestEntityTooLarge, protocol.CodePayloadTooLarge, false, "too large")
	}
	return b.ContentType, b.Data, nil
}

type stubLocal struct {
	blobs map[string]media.Blob
}

func (s stubLocal) GetMedia(_ context.Context, localID string, _ int64) (string, []byte, error) {
	b, ok := s.blobs[localID]
	if !ok {
		return "", nil, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "not found")
	}
	return b.ContentType, b.Data, nil
}

// minimalPNG 是一个合法 PNG 文件头加少量数据，满足 MIME 与内容嗅探。
var minimalPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}

func TestMediaProxySignatureLimitsCacheAndAntiOpenProxy(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	png1 := append(append([]byte(nil), minimalPNG...), make([]byte, 30)...)
	png2 := append(append([]byte(nil), minimalPNG...), make([]byte, 35)...)
	tooBig := append(append([]byte(nil), minimalPNG...), make([]byte, 200)...)

	remote := &stubRemote{blobs: map[string]media.Blob{
		"img1@site-b.example": {ContentType: "image/png", Data: png1},
		"img2@site-b.example": {ContentType: "image/png", Data: png2},
		"big@site-b.example":  {ContentType: "image/png", Data: tooBig},
		"html@site-b.example": {ContentType: "image/png", Data: []byte("<html><script>alert(1)</script></html>")},
		"pdf@site-b.example":  {ContentType: "application/pdf", Data: []byte("%PDF-1.7")},
	}}
	local := stubLocal{blobs: map[string]media.Blob{
		"av1": {ContentType: "image/png", Data: png1},
	}}
	peers := stubPeers{
		allowed: map[string]bool{"site-b.example": true, "blocked.example": true},
		blocked: map[string]bool{"blocked.example": true},
	}

	p := media.New(media.Options{
		Domain:        "site-a.example",
		Secret:        "media-test-secret-0123456789abcdef",
		ProxyBaseURL:  "http://127.0.0.1:8449",
		URLTTL:        time.Hour,
		MaxFileBytes:  64,
		MaxCacheBytes: 64, // 最多容纳 1 张 png，写入第 2 张时淘汰第 1 张
		AllowedMIME:   []string{"image/png"},
		Local:         local,
		Remote:        remote,
		Peers:         peers,
		Now:           func() time.Time { return now },
	})

	mux := http.NewServeMux()
	mux.Handle("GET /local/v1/media/{media_id}", p)

	// 1. 合法签名 URL 拉取并缓存，二次访问命中缓存不回源。
	signed := p.SignURL("img1@site-b.example")
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("signed media GET status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing nosniff header")
		}
	}
	if remote.calls.Load() != 1 {
		t.Fatalf("expected cache hit on second request, remote calls = %d", remote.calls.Load())
	}

	// 2. 篡改签名或过期必须被拒（403）。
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
	now = now.Add(-2 * time.Hour)

	// 3. 缓存上限：拉取第 2 张图片后淘汰第 1 张，缓存字节数不超过上限。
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

	// 4. 文件大小限制（413）与 MIME/内容嗅探限制（415）。
	for _, tc := range []struct {
		id   string
		want int
	}{
		{"big@site-b.example", http.StatusRequestEntityTooLarge},
		{"pdf@site-b.example", http.StatusUnsupportedMediaType},
		{"html@site-b.example", http.StatusUnsupportedMediaType},
	} {
		uu, _ := url.Parse(p.SignURL(tc.id))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, uu.RequestURI(), nil))
		if rec.Code != tc.want {
			t.Errorf("media %s status = %d, want %d (body=%s)", tc.id, rec.Code, tc.want, rec.Body.String())
		}
	}

	// 5. 严禁开放代理：非白名单服务器、被屏蔽服务器，以及通过 S2S 借本站拉取第三方媒体均被拒绝。
	for _, id := range []string{"x@evil.example", "x@blocked.example"} {
		uu, _ := url.Parse(p.SignURL(id))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, uu.RequestURI(), nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("open proxy %s status = %d, want 403", id, rec.Code)
		}
	}
	if _, perr := p.ServeS2S(context.Background(), "site-b.example", "img1@site-b.example"); perr == nil || perr.Status != http.StatusForbidden {
		t.Fatalf("ServeS2S for non-local media = %v, want 403", perr)
	}
	if blob, perr := p.ServeS2S(context.Background(), "site-b.example", "av1@site-a.example"); perr != nil || blob.ContentType != "image/png" {
		t.Fatalf("ServeS2S for local media failed: blob=%+v err=%v", blob, perr)
	}
}
