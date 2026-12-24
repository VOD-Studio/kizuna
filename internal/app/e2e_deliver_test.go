package app_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// interposer 是架在对端边车前的反向代理：保持原始 Host，签名仍然有效，可观察或拦截线上请求。
type interposer struct {
	mu sync.Mutex
	// intercept 返回 true 表示已代为响应，不再转发。
	intercept func(w http.ResponseWriter, r *http.Request, body []byte) bool
	// modify 改写对端响应，用于模拟旧版本对端。
	modify func(*http.Response) error
}

func (p *interposer) set(fn func(w http.ResponseWriter, r *http.Request, body []byte) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.intercept = fn
}

// interpose 让 n 的对外地址指向代理，边车自身改为监听内部地址；须在 configure 之后、start 之前调用。
func (n *node) interpose(t testing.TB) *interposer {
	t.Helper()
	inner := freeAddr(t)
	n.listenAddr = inner
	target, err := url.Parse("http://" + inner)
	if err != nil {
		t.Fatal(err)
	}
	p := &interposer{}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host
		},
		ModifyResponse: func(resp *http.Response) error {
			p.mu.Lock()
			fn := p.modify
			p.mu.Unlock()
			if fn == nil {
				return nil
			}
			return fn(resp)
		},
	}
	ln, err := net.Listen("tcp", n.addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // 测试服务器只监听回环地址。
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		p.mu.Lock()
		fn := p.intercept
		p.mu.Unlock()
		if fn != nil && fn(w, r, body) {
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return p
}

// federateExtraRooms 在 n 上新建并联邦 count 个房间，邀请 peer 的默认用户，返回 (本地房间, 联邦房间) 列表。
func (n *node) federateExtraRooms(t testing.TB, peer *node, count int) (local, fed []string) {
	t.Helper()
	user := refsite.DefaultLocalUserID
	for i := range count {
		id := fmt.Sprintf("extra-room-%d", i)
		if err := n.ref.CreateLocalRoom(id, id, user); err != nil {
			t.Fatal(err)
		}
		var room adapterv1.Room
		if code := n.local(http.MethodPost, "/local/v1/rooms/"+id+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
			t.Fatalf("federate %s: status %d", id, code)
		}
		conformanceInvite(t, n, id, user, peer.user(user), "invite-"+id)
		local, fed = append(local, id), append(fed, room.FederationRoomID)
	}
	return local, fed
}

func bodies(msgs []msg) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Body)
	}
	return out
}

// TestE2EDeliverMergesRoomsAndIsolatesFailures 验证多房间合并投递：一个房间持续失败时其余房间照常推进，
// 恢复后失败房间按序补齐，同一房间在对端的应用顺序与序号一致。
func TestE2EDeliverMergesRoomsAndIsolatesFailures(t *testing.T) {
	const rooms, perRoom = 8, 4
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	proxy := b.interpose(t)
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	local, fed := a.federateExtraRooms(t, b, rooms)
	mirrors := make([]string, rooms)
	eventually(t, "all mirrors ready", func() error {
		for i := range fed {
			var err error
			if mirrors[i], err = b.mirrorRoom(fed[i]); err != nil {
				return err
			}
		}
		return nil
	})

	// 先扣住在途投递，让全部房间在持有方积压，放行后剩余房间必然合并发送。
	// 对端对含有 fed[0] 的投递一律返回 500：合并请求整批失败，单独重发时也只有该房间失败。
	var (
		mu     sync.Mutex
		merged int
		gate   = make(chan struct{})
	)
	broken := func(r *http.Request, body []byte) bool {
		if r.URL.Path != protocol.PathPrefix+"/events/deliver" {
			return false
		}
		<-gate
		var req protocol.DeliverRequest
		_ = json.Unmarshal(body, &req)
		seen := map[string]bool{}
		for _, ev := range req.Events {
			seen[ev.Room] = true
		}
		mu.Lock()
		merged = max(merged, len(seen))
		mu.Unlock()
		return seen[fed[0]]
	}
	proxy.set(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if !broken(r, body) {
			return false
		}
		protocol.WriteError(w, protocol.Internal())
		return true
	})

	var want []string
	for m := range perRoom {
		want = append(want, fmt.Sprintf("m%d", m))
		for i := range rooms {
			if _, err := a.ref.LocalSendMessage(local[i], refsite.DefaultLocalUserID, fmt.Sprintf("txn-%d-%d", i, m), want[m]); err != nil {
				t.Fatal(err)
			}
		}
	}
	eventually(t, "owner sequences every message", func() error {
		for i := range rooms {
			msgs, err := a.messages(local[i])
			if err != nil {
				return err
			}
			if len(msgs) != perRoom || msgs[0].Seq == 0 {
				return fmt.Errorf("room %d not sequenced: %+v", i, msgs)
			}
		}
		return nil
	})
	close(gate)
	synced := func(i int) error {
		msgs, err := b.messages(mirrors[i])
		if err != nil {
			return err
		}
		if !slices.Equal(bodies(msgs), want) {
			return fmt.Errorf("room %d = %v", i, bodies(msgs))
		}
		return nil
	}
	eventually(t, "healthy rooms progress while one room fails", func() error {
		for i := 1; i < rooms; i++ {
			if err := synced(i); err != nil {
				return err
			}
		}
		return nil
	})
	if msgs, _ := b.messages(mirrors[0]); len(msgs) != 0 {
		t.Fatalf("broken room must not progress: %v", bodies(msgs))
	}
	mu.Lock()
	if merged < 2 {
		t.Errorf("deliveries to one peer were never merged across rooms")
	}
	mu.Unlock()

	proxy.set(nil)
	eventually(t, "failed room is redelivered in order", func() error { return synced(0) })
	for i := range rooms {
		owner, err := a.messages(local[i])
		if err != nil {
			t.Fatal(err)
		}
		mirror, err := b.messages(mirrors[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := sameHistory(owner, mirror, perRoom); err != nil {
			t.Errorf("room %d: %v", i, err)
		}
	}
}
