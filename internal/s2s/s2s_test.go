package s2s

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/httpsig"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
	"github.com/VOD-Studio/kizuna/internal/store/sqlite"
)

type fakeHandler struct {
	Handler
	mu      sync.Mutex
	origins []string
}

func (h *fakeHandler) record(origin string) {
	h.mu.Lock()
	h.origins = append(h.origins, origin)
	h.mu.Unlock()
}

func (h *fakeHandler) Submit(_ context.Context, origin, _ string, ev protocol.Event) (protocol.Event, *protocol.Error) {
	h.record(origin)
	ev.Seq = 7
	return ev, nil
}

func (h *fakeHandler) Deliver(_ context.Context, origin string, events []protocol.Event) protocol.DeliverResponse {
	h.record(origin)
	resp := protocol.DeliverResponse{}
	for _, e := range events {
		resp.Accepted = append(resp.Accepted, e.ID)
	}
	return resp
}

func (h *fakeHandler) Backfill(_ context.Context, origin, _ string, after int64, _ int) (protocol.BackfillResponse, *protocol.Error) {
	h.record(origin)
	return protocol.BackfillResponse{HasMore: after < 5}, nil
}

func (h *fakeHandler) Profile(_ context.Context, origin, user string) (protocol.Profile, *protocol.Error) {
	h.record(origin)
	return protocol.Profile{FederationID: user, DisplayName: "Alice"}, nil
}

func (h *fakeHandler) ServeMedia(w http.ResponseWriter, r *http.Request, origin, mediaID string) {
	h.record(origin)
	if strings.HasPrefix(mediaID, "large@") {
		const largeSize = 18 << 20 // 超过旧版 16 MiB JSON 响应体上限，验证流式媒体不受其截断。
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.FormatInt(largeSize, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		chunk := bytes.Repeat([]byte("M"), 64<<10)
		for written := int64(0); written < largeSize; written += int64(len(chunk)) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte("0123456789abcdef")))
}

func (h *fakeHandler) Ephemeral(_ context.Context, origin string, _ protocol.EphemeralEvent) *protocol.Error {
	h.record(origin)
	return nil
}

func (h *fakeHandler) DMOpen(_ context.Context, origin string, _ protocol.DMOpenRequest) (protocol.DMOpenResponse, *protocol.Error) {
	h.record(origin)
	return protocol.DMOpenResponse{Allowed: true}, nil
}

// testServer 是一个具备身份（密钥、well-known）与服务端路由的测试服务器。
type testServer struct {
	domain  string
	url     *url.URL
	keys    *keys.Manager
	keyFile string
	srv     *httptest.Server
	store   store.Store
	h       *fakeHandler
	clock   *clock
	mux     *routedHandler
}

type routedHandler struct {
	mu sync.RWMutex
	h  http.Handler
}

func (r *routedHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	h := r.h
	r.mu.RUnlock()
	h.ServeHTTP(w, req)
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestServer(t *testing.T, clk *clock) *testServer {
	t.Helper()
	ts := &testServer{h: &fakeHandler{}, clock: clk, mux: &routedHandler{h: http.NotFoundHandler()}}
	ts.srv = httptest.NewServer(ts.mux)
	t.Cleanup(ts.srv.Close)
	ts.url, _ = url.Parse(ts.srv.URL)
	ts.domain = ts.url.Host
	dir := t.TempDir()
	ts.keyFile = filepath.Join(dir, "keys.json")
	if _, err := keys.Init(ts.keyFile, clk.Now(), 0); err != nil {
		t.Fatal(err)
	}
	var err error
	if ts.keys, err = keys.NewManager(ts.keyFile); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(context.Background(), filepath.Join(dir, "kizuna.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ts.store = db
	return ts
}

// connect 让 ts 信任 peers 中的服务器，并挂载服务端路由。
func (ts *testServer) connect(t *testing.T, peers ...*testServer) (*Client, *Peers) {
	t.Helper()
	cfgs := make([]config.Peer, 0, len(peers))
	for _, p := range peers {
		cfgs = append(cfgs, config.Peer{Domain: p.domain, Endpoint: p.srv.URL, AllowInsecureHTTP: true})
	}
	pp, err := NewPeers(cfgs)
	if err != nil {
		t.Fatal(err)
	}
	hc := NewHTTPClient(5 * time.Second)
	kc := NewKeyCache(pp, hc, ts.store, ts.clock.Now)
	v := NewVerifier(ts.url, pp, kc, ts.clock.Now)
	ts.clock.Advance(time.Second) // 启动那一秒签发的签名会被拒绝。
	srv := NewServer(v, ts.h, func() protocol.WellKnown {
		return BuildWellKnown(ts.domain, ts.srv.URL, ts.keys, protocol.Implemented, ts.clock.Now())
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ts.mux.mu.Lock()
	ts.mux.h = srv.Routes()
	ts.mux.mu.Unlock()
	return NewClient(pp, NewSigner(ts.domain, ts.keys, ts.clock.Now), hc), pp
}

func sampleEvent(origin string) protocol.Event {
	return protocol.Event{
		ID: "01J9Z8M1A2B3C4D5E6F7G8H9JK@" + origin, Type: "kizuna.message.text",
		Room: "01J9Z8K7M6N5P4Q3R2S1T0VWXY@" + origin, Sender: "alice@" + origin,
		OriginTS: 1, Content: json.RawMessage(`{"body":"hi"}`), FallbackText: "hi",
	}
}

func TestSignedRequestsRoundTrip(t *testing.T) {
	clk := &clock{now: time.Now().UTC()}
	a, b := newTestServer(t, clk), newTestServer(t, clk)
	clientA, _ := a.connect(t, b)
	b.connect(t, a)
	ctx := context.Background()

	ev, err := clientA.Submit(ctx, b.domain, "R@x", sampleEvent(a.domain))
	if err != nil || ev.Seq != 7 {
		t.Fatalf("Submit = %+v, %v", ev, err)
	}
	if _, err := clientA.Deliver(ctx, b.domain, []protocol.Event{sampleEvent(a.domain)}); err != nil {
		t.Fatal(err)
	}
	bf, err := clientA.Backfill(ctx, b.domain, "R@x", 3, 10)
	if err != nil || !bf.HasMore || bf.Events == nil {
		t.Fatalf("Backfill = %+v, %v", bf, err)
	}
	p, err := clientA.Profile(ctx, "alice@"+b.domain)
	if err != nil || p.DisplayName != "Alice" {
		t.Fatalf("Profile = %+v, %v", p, err)
	}
	status, hdr, body, err := clientA.OpenMedia(ctx, b.domain, "clip@"+b.domain, http.MethodGet, "bytes=2-5")
	if err != nil {
		t.Fatalf("OpenMedia range: %v", err)
	}
	part, _ := io.ReadAll(body)
	_ = body.Close()
	if status != http.StatusPartialContent || string(part) != "2345" || hdr.Get("Content-Range") != "bytes 2-5/16" {
		t.Fatalf("OpenMedia range = status=%d part=%q range=%q", status, string(part), hdr.Get("Content-Range"))
	}
	headStatus, headHdr, headBody, err := clientA.OpenMedia(ctx, b.domain, "clip@"+b.domain, http.MethodHead, "")
	if err != nil {
		t.Fatalf("OpenMedia head: %v", err)
	}
	_ = headBody.Close()
	if headStatus != http.StatusOK || headHdr.Get("Accept-Ranges") != "bytes" || headHdr.Get("Content-Length") != "16" {
		t.Fatalf("OpenMedia head = status=%d accept=%q len=%q", headStatus, headHdr.Get("Accept-Ranges"), headHdr.Get("Content-Length"))
	}
	largeStatus, _, largeBody, err := clientA.OpenMedia(ctx, b.domain, "large@"+b.domain, http.MethodGet, "")
	if err != nil {
		t.Fatalf("OpenMedia >16MiB stream: %v", err)
	}
	largeN, copyErr := io.Copy(io.Discard, largeBody)
	_ = largeBody.Close()
	if copyErr != nil || largeStatus != http.StatusOK || largeN != 18<<20 {
		t.Fatalf("OpenMedia >16MiB = status=%d n=%d err=%v", largeStatus, largeN, copyErr)
	}
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	if len(b.h.origins) != 7 {
		t.Fatalf("handler calls = %v", b.h.origins)
	}
	for _, o := range b.h.origins {
		if o != a.domain {
			t.Fatalf("authenticated origin = %q, want %q", o, a.domain)
		}
	}

	if _, err := clientA.Deliver(ctx, "stranger.example", nil); AsError(err).Code != protocol.CodePeerNotAllowed {
		t.Fatalf("deliver to non-peer err = %v", err)
	}
}

// signedRequest 构造一个已签名但未发送的请求，便于重放与篡改。
func signedRequest(t *testing.T, signer *Signer, target string, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := signer.Sign(req, body); err != nil {
		t.Fatal(err)
	}
	return req
}

func send(t *testing.T, req *http.Request, body []byte) *protocol.Error {
	t.Helper()
	req.Body = io.NopCloser(bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	return protocol.DecodeError(resp.StatusCode, raw)
}

func TestVerifierRejectsAttacks(t *testing.T) {
	clk := &clock{now: time.Now().UTC()}
	a, b, mallory := newTestServer(t, clk), newTestServer(t, clk), newTestServer(t, clk)
	a.connect(t, b)
	b.connect(t, a)
	body, _ := json.Marshal(protocol.DeliverRequest{Events: []protocol.Event{sampleEvent(a.domain)}})
	target := b.srv.URL + protocol.PathPrefix + "/events/deliver"
	signerA := NewSigner(a.domain, a.keys, clk.Now)

	expectCode := func(name string, got *protocol.Error, want string) {
		t.Helper()
		if got == nil || got.Code != want {
			t.Errorf("%s: got %v, want %s", name, got, want)
		}
	}

	// 合法请求通过，同一请求原样重放被拒。
	req := signedRequest(t, signerA, target, body)
	if err := send(t, req, body); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
	expectCode("replay", send(t, req, body), protocol.CodeReplayDetected)

	// 篡改正文：摘要不符。
	req = signedRequest(t, signerA, target, body)
	expectCode("tampered body", send(t, req, bytes.Replace(body, []byte(`"hi"`), []byte(`"ha"`), 1)), protocol.CodeSignatureInvalid)

	// 改写摘要以匹配篡改后的正文：签名覆盖了摘要，验签失败。
	tampered := bytes.Replace(body, []byte(`"hi"`), []byte(`"ha"`), 1)
	req = signedRequest(t, signerA, target, body)
	req.Header.Set(httpsig.HeaderContentDigest, httpsig.ContentDigest(tampered))
	expectCode("re-digested body", send(t, req, tampered), protocol.CodeSignatureInvalid)

	// 签名指向其他路径：@target-uri 不符。
	req = signedRequest(t, signerA, b.srv.URL+protocol.PathPrefix+"/rooms/X/submit", body)
	req.URL, _ = url.Parse(target)
	expectCode("wrong target", send(t, req, body), protocol.CodeSignatureInvalid)

	// 冒充：mallory 用自己的密钥签名却声称是 a（kid 不同：a 从未发布过该 kid）。
	impostor := NewSigner(a.domain, mallory.keys, clk.Now)
	expectCode("forged unknown kid", send(t, signedRequest(t, impostor, target, body), body), protocol.CodeKeyNotFound)

	// 冒充：mallory 复用 a 已发布的 kid，但私钥不同。
	aSet, err := keys.Load(a.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	forgedSet, err := keys.Load(mallory.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	forgedSet.Keys[0].KID = aSet.Keys[0].KID
	forgedFile := filepath.Join(t.TempDir(), "forged.json")
	if err := keys.Save(forgedFile, forgedSet); err != nil {
		t.Fatal(err)
	}
	forged, err := keys.NewManager(forgedFile)
	if err != nil {
		t.Fatal(err)
	}
	expectCode("forged same kid", send(t, signedRequest(t, NewSigner(a.domain, forged, clk.Now), target, body), body), protocol.CodeSignatureInvalid)

	// 白名单外的服务器。
	stranger := NewSigner(mallory.domain, mallory.keys, clk.Now)
	expectCode("not allowed", send(t, signedRequest(t, stranger, target, body), body), protocol.CodePeerNotAllowed)

	// 缺少签名头。
	plain, _ := http.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	expectCode("unsigned", send(t, plain, body), protocol.CodeSignatureMissing)

	// 过期：签名在 b 的时钟看来已超出时间窗。
	old := &clock{now: clk.Now().Add(-10 * time.Minute)}
	expectCode("expired", send(t, signedRequest(t, NewSigner(a.domain, a.keys, old.Now), target, body), body), protocol.CodeSignatureExpired)

	// 未知 kid：a 换成从未发布的新密钥签名（b 的缓存在 30 秒内不会强制刷新）。
	if _, err := keys.Prepare(a.keyFile, clk.Now(), 0); err != nil {
		t.Fatal(err)
	}
	set, _ := keys.Load(a.keyFile)
	if err := keys.Activate(a.keyFile, set.Keys[1].KID); err != nil {
		t.Fatal(err)
	}
	if err := keys.Retire(a.keyFile, set.Keys[0].KID); err != nil {
		t.Fatal(err)
	}
	rotated, err := keys.NewManager(a.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	expectCode("unknown kid", send(t, signedRequest(t, NewSigner(a.domain, rotated, clk.Now), target, body), body), protocol.CodeKeyNotFound)

	// 30 秒后允许强制刷新：b 重新抓取 well-known 后接受新密钥。
	a.keys = rotated
	a.connect(t, b)
	clk.Advance(31 * time.Second)
	if err := send(t, signedRequest(t, NewSigner(a.domain, rotated, clk.Now), target, body), body); err != nil {
		t.Fatalf("rotated key after refresh rejected: %v", err)
	}
}

func TestKeyCacheHonoursWellKnownIdentityAndExpiry(t *testing.T) {
	clk := &clock{now: time.Now().UTC()}
	a, b := newTestServer(t, clk), newTestServer(t, clk)
	a.connect(t, b)
	pp, _ := NewPeers([]config.Peer{{Domain: "impostor.example", Endpoint: a.srv.URL, AllowInsecureHTTP: true}})
	kc := NewKeyCache(pp, NewHTTPClient(5*time.Second), nil, clk.Now)
	if _, _, err := kc.FetchWellKnown(context.Background(), "impostor.example"); err == nil || !strings.Contains(err.Error(), "declares server") {
		t.Fatalf("well-known served for another domain accepted: %v", err)
	}

	if got := cacheTTL("public, max-age=120"); got != 2*time.Minute {
		t.Fatalf("cacheTTL = %v", got)
	}
	if got := cacheTTL("max-age=99999"); got != time.Hour {
		t.Fatalf("cacheTTL cap = %v", got)
	}

	if _, err := NewPeers([]config.Peer{{Domain: "x.example", Endpoint: "http://x.example"}}); err == nil {
		t.Fatal("http peer without escape hatch accepted")
	}

	// 对端返回重定向时不跟随。
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.example/", http.StatusFound)
	}))
	defer redirector.Close()
	ru, _ := url.Parse(redirector.URL)
	rp, _ := NewPeers([]config.Peer{{Domain: ru.Host, Endpoint: redirector.URL, AllowInsecureHTTP: true}})
	c := NewClient(rp, NewSigner(a.domain, a.keys, clk.Now), NewHTTPClient(5*time.Second))
	if _, err := c.Deliver(context.Background(), ru.Host, []protocol.Event{sampleEvent(a.domain)}); err == nil || !AsError(err).Retryable {
		t.Fatalf("redirect err = %v", err)
	}
}

func TestExpiredKeyIsRejected(t *testing.T) {
	clk := &clock{now: time.Now().UTC()}
	a, b := newTestServer(t, clk), newTestServer(t, clk)
	// a 换成 2 小时后过期的密钥。
	expiring := filepath.Join(t.TempDir(), "expiring.json")
	if _, err := keys.Init(expiring, clk.Now(), 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	km, err := keys.NewManager(expiring)
	if err != nil {
		t.Fatal(err)
	}
	a.keys = km
	a.connect(t, b)
	b.connect(t, a)
	body, _ := json.Marshal(protocol.DeliverRequest{Events: []protocol.Event{sampleEvent(a.domain)}})
	target := b.srv.URL + protocol.PathPrefix + "/events/deliver"

	if err := send(t, signedRequest(t, NewSigner(a.domain, km, clk.Now), target, body), body); err != nil {
		t.Fatalf("valid key rejected: %v", err)
	}
	// 3 小时后：b 的缓存已过期并重新抓取，a 的 well-known 不再发布该密钥；即便仍有缓存，也按 expires_at 拒绝。
	clk.Advance(3 * time.Hour)
	got := send(t, signedRequest(t, NewSigner(a.domain, km, clk.Now), target, body), body)
	if got == nil || got.Code != protocol.CodeKeyNotFound {
		t.Fatalf("expired key: got %v, want KEY_NOT_FOUND", got)
	}
}
