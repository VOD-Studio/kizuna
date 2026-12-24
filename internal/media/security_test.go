package media_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/media"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestMediaProxySHA256DedupSafeHeadersAndPublicHandler(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	const secret = "media-sec-secret-0123456789abcdef"

	pdfBytes := []byte("%PDF-1.7 identical content for dedup test")
	htmlBytes := []byte("<html><body><script>alert(1)</script></body></html>")
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`)
	pngBytes := append(append([]byte(nil), minimalPNG...), []byte("safe-image-data")...)

	remote := &stubRemote{blobs: map[string]stubBlob{
		"dup1@site-b.example": {ContentType: "application/pdf", Data: pdfBytes},
		"dup2@site-b.example": {ContentType: "application/pdf", Data: pdfBytes},
		"doc@site-b.example":  {ContentType: "application/pdf", Data: []byte("%PDF-1.7 replaced payload")},
		"html@site-b.example": {ContentType: "text/html; charset=utf-8", Data: htmlBytes},
		"svg@site-b.example":  {ContentType: "image/svg+xml", Data: svgBytes},
		"img@site-b.example":  {ContentType: "image/png", Data: pngBytes},
	}}
	peers := stubPeers{allowed: map[string]bool{"site-b.example": true}}

	p := media.New(media.Options{
		Domain:        "site-a.example",
		Secret:        secret,
		ProxyBaseURL:  "http://127.0.0.1:8449",
		PublicURL:     "https://media.site-a.example",
		CacheDir:      t.TempDir(),
		URLTTL:        time.Hour,
		MaxFileBytes:  4096,
		MaxCacheBytes: 4096,
		AllowedMIME:   []string{"image/png", "application/pdf", "text/html", "image/svg+xml"},
		Remote:        remote,
		Peers:         peers,
		Now:           func() time.Time { return now },
	})
	defer p.Close()

	pubHandler := p.PublicHandler()

	// 1. 独立媒体域名签发 /media/{media_id}，且按内容 SHA-256 去重磁盘缓存。
	pdfHash := sha256Hex(pdfBytes)
	url1 := p.SignURLWithOptions("dup1@site-b.example", media.SignOptions{
		Kind:   adapterv1.MediaKindFile,
		Name:   "report.pdf",
		SHA256: pdfHash,
	})
	if !strings.HasPrefix(url1, "https://media.site-a.example/media/") {
		t.Fatalf("expected dedicated public media URL, got %q", url1)
	}
	u1, _ := url.Parse(url1)
	rec1 := httptest.NewRecorder()
	pubHandler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, u1.RequestURI(), nil))
	if rec1.Code != http.StatusOK || !bytes.Equal(rec1.Body.Bytes(), pdfBytes) {
		t.Fatalf("dup1 status=%d body=%q", rec1.Code, rec1.Body.String())
	}
	if disp := rec1.Header().Get("Content-Disposition"); !strings.HasPrefix(disp, "attachment") || !strings.Contains(disp, "report.pdf") {
		t.Fatalf("expected attachment disposition with filename, got %q", disp)
	}
	if rec1.Header().Get("X-Content-Type-Options") != "nosniff" || rec1.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatalf("missing security headers: %v", rec1.Header())
	}

	url2 := p.SignURLWithOptions("dup2@site-b.example", media.SignOptions{
		Kind:   adapterv1.MediaKindFile,
		Name:   "copy.pdf",
		SHA256: pdfHash,
	})
	u2, _ := url.Parse(url2)
	rec2 := httptest.NewRecorder()
	pubHandler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, u2.RequestURI(), nil))
	if rec2.Code != http.StatusOK || !bytes.Equal(rec2.Body.Bytes(), pdfBytes) {
		t.Fatalf("dup2 status=%d body=%q", rec2.Code, rec2.Body.String())
	}
	items, used := p.CacheStats()
	if items != 2 || used != int64(len(pdfBytes)) {
		t.Fatalf("deduplicated cache stats = (%d, %d), want (2, %d)", items, used, len(pdfBytes))
	}

	// 2. 预期 SHA-256 与实际字节不符时必须拒收（422），且不写入缓存。
	badURL := p.SignURLWithOptions("doc@site-b.example", media.SignOptions{
		Kind:   adapterv1.MediaKindFile,
		Name:   "tampered.pdf",
		SHA256: pdfHash,
	})
	uBad, _ := url.Parse(badURL)
	recBad := httptest.NewRecorder()
	pubHandler.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, uBad.RequestURI(), nil))
	if recBad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("tampered sha256 status = %d, want 422 (body=%s)", recBad.Code, recBad.Body.String())
	}

	// 3. HTML 与 SVG 即使在白名单内，也必须强制 Content-Disposition: attachment + nosniff + 沙箱 CSP，绝不内联。
	for _, tc := range []struct {
		id   string
		name string
	}{
		{"html@site-b.example", "page.html"},
		{"svg@site-b.example", "vector.svg"},
	} {
		su := p.SignURLWithOptions(tc.id, media.SignOptions{Name: tc.name})
		uu, _ := url.Parse(su)
		rec := httptest.NewRecorder()
		pubHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, uu.RequestURI(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", tc.id, rec.Code)
		}
		if disp := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(disp, "attachment") {
			t.Errorf("%s must not be inline, Content-Disposition = %q", tc.id, disp)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s missing nosniff", tc.id)
		}
		if rec.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
			t.Errorf("%s missing sandbox CSP, got %q", tc.id, rec.Header().Get("Content-Security-Policy"))
		}
	}

	// 4. 安全图片（非 kind=file）允许内联（无 attachment），但仍携带 nosniff 与沙箱 CSP。
	imgU, _ := url.Parse(p.SignURLWithOptions("img@site-b.example", media.SignOptions{Kind: adapterv1.MediaKindImage}))
	recImg := httptest.NewRecorder()
	pubHandler.ServeHTTP(recImg, httptest.NewRequest(http.MethodGet, imgU.RequestURI(), nil))
	if recImg.Code != http.StatusOK {
		t.Fatalf("img status = %d, want 200", recImg.Code)
	}
	if disp := recImg.Header().Get("Content-Disposition"); disp != "" {
		t.Errorf("inline image should not have Content-Disposition, got %q", disp)
	}
	if recImg.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Errorf("inline image missing sandbox CSP")
	}

	// 5. 独立对外媒体处理器拒绝 Bearer 鉴权（只接受签名链接）。
	bearerReq := httptest.NewRequest(http.MethodGet, "/media/img@site-b.example", nil)
	bearerReq.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+secret)
	recBearer := httptest.NewRecorder()
	pubHandler.ServeHTTP(recBearer, bearerReq)
	if recBearer.Code != http.StatusForbidden {
		t.Fatalf("public media handler must reject bearer auth, status = %d, want 403", recBearer.Code)
	}
}
