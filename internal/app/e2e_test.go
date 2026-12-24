package app_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
	"github.com/VOD-Studio/kizuna/internal/store/sqlite"
)

const testSecret = "e2e-shared-secret-0123456789abcdef"

// node 是一个站点（内存参考站点）加一个边车。
type node struct {
	t       testing.TB
	name    string
	ref     *refsite.Site
	siteSrv *httptest.Server
	site    *site.Client
	addr    string // 服务器间监听地址，同时作为联邦域名
	// listenAddr 非空时覆盖服务器间监听地址（对外地址由测试代理占用）。
	listenAddr string
	localAddr  string
	dir        string
	cfg        *config.Config
	cancel     context.CancelFunc
	done       chan error
}

type testLogWriter struct {
	t    testing.TB
	name string
}

func (w testLogWriter) Write(p []byte) (int, error) {
	w.t.Logf("[%s] %s", w.name, strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// newNode 创建站点与边车；push 为 true 时站点额外启用推送路径。
func newNode(t testing.TB, name string, push bool) *node {
	t.Helper()
	n := &node{t: t, name: name, dir: t.TempDir(), done: make(chan error, 1)}
	n.addr = freeAddr(t)
	n.localAddr = freeAddr(t)
	opts := refsite.Options{Secret: testSecret}
	if push {
		opts.PushURL = "http://" + n.localAddr + app.PathPush
	}
	n.ref = refsite.New(opts)
	n.siteSrv = httptest.NewServer(n.ref.Handler())
	t.Cleanup(n.siteSrv.Close)
	n.site = site.NewClient(n.siteSrv.URL, testSecret, 5*time.Second)
	if _, err := keys.Init(filepath.Join(n.dir, "keys.json"), time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	return n
}

// nextPort 是下一个候选测试端口。端口在分配与监听之间是空闲的，若取自系统临时端口段，
// 会被并发的出站连接占走；因此从该段（Linux 默认 32768 起）以下顺序分配，起点按进程错开。
var nextPort atomic.Int32

func init() { nextPort.Store(int32(12000 + os.Getpid()%1000*20)) } //nolint:gosec // 结果恒小于 32768。

func freeAddr(t testing.TB) string {
	t.Helper()
	for range 2000 {
		port := 12000 + (nextPort.Add(1)-12000)%20000
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		return addr
	}
	t.Fatal("no free port for test")
	return ""
}

func (n *node) configure(peers ...*node) {
	var b strings.Builder
	fmt.Fprintf(&b, "server:\n  domain: %q\n  public_url: http://%s\n  listen: %s\n  local_listen: %s\n", n.addr, n.addr, n.addr, n.localAddr)
	fmt.Fprintf(&b, "site:\n  adapter_url: %s\n", n.siteSrv.URL)
	fmt.Fprintf(&b, "storage:\n  path: %s\n  snapshot:\n    dir: %s\n", filepath.Join(n.dir, "kizuna.db"), filepath.Join(n.dir, "snapshots"))
	fmt.Fprintf(&b, "keys:\n  file: %s\n", filepath.Join(n.dir, "keys.json"))
	b.WriteString("peers:\n")
	for _, p := range peers {
		fmt.Fprintf(&b, "  - domain: %q\n    endpoint: http://%s\n    allow_insecure_http: true\n", p.addr, p.addr)
	}
	b.WriteString("log:\n  level: warn\n  format: text\n")
	b.WriteString("tuning:\n  outbox_wait: 1s\n  retry_base: 50ms\n  retry_max: 400ms\n  request_timeout: 5s\n")
	cfg, err := config.Parse([]byte(b.String()))
	if err != nil {
		n.t.Fatal(err)
	}
	cfg.Site.Secret = testSecret
	n.cfg = cfg
}

func (n *node) start() {
	n.t.Helper()
	var log *slog.Logger
	if _, isBench := n.t.(*testing.B); isBench {
		log = slog.New(slog.DiscardHandler)
	} else {
		log = slog.New(slog.NewTextHandler(testLogWriter{n.t, n.name}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := app.New(ctx, n.cfg, log)
	if err != nil {
		cancel()
		n.t.Fatal(err)
	}
	var publicLn, localLn net.Listener
	deadline := time.Now().Add(5 * time.Second)
	for {
		publicLn, err = net.Listen("tcp", cmp.Or(n.listenAddr, n.addr))
		if err == nil {
			localLn, err = net.Listen("tcp", n.localAddr)
		}
		if err == nil || time.Now().After(deadline) {
			break
		}
		if publicLn != nil {
			_ = publicLn.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		cancel()
		n.t.Fatal(err)
	}
	n.cancel = cancel
	n.done = make(chan error, 1)
	go func() { n.done <- a.Run(ctx, publicLn, localLn) }()
}

func (n *node) stop() {
	n.t.Helper()
	if n.cancel == nil {
		return
	}
	n.cancel()
	n.cancel = nil
	started := time.Now()
	defer func() {
		if _, isBench := n.t.(*testing.B); !isBench {
			n.t.Logf("%s stop took %v", n.name, time.Since(started).Round(time.Millisecond))
		}
	}()
	select {
	case err := <-n.done:
		if err != nil {
			n.t.Errorf("%s stopped with error: %v", n.name, err)
		}
	case <-time.After(15 * time.Second):
		n.t.Fatalf("%s did not stop", n.name)
	}
}

func (n *node) local(method, path string, body any, out any) int {
	n.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, "http://"+n.localAddr+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+testSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		n.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func (n *node) user(id string) string { return id + "@" + n.addr }

func eventually(t testing.TB, what string, check func() error) {
	t.Helper()
	started := time.Now()
	deadline := started.Add(20 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		if last = check(); last == nil {
			if _, isBench := t.(*testing.B); !isBench {
				t.Logf("%s: %v", what, time.Since(started).Round(time.Millisecond))
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %v", what, last)
}

type msg struct {
	ID     string
	Seq    int64
	Body   string
	Sender string
	TxnID  string
}

func (n *node) messages(localRoom string) ([]msg, error) {
	var out []msg
	for after := ""; ; {
		page, err := n.site.ListRoomMessages(context.Background(), localRoom, after, 500)
		if err != nil {
			return nil, err
		}
		for _, m := range page.Items {
			var c adapterv1.TextMessageContent
			_ = json.Unmarshal(m.Content, &c)
			out = append(out, msg{ID: m.FederationID, Seq: m.Seq, Body: c.Body, Sender: m.SenderFederationID, TxnID: m.TxnID})
		}
		if !page.HasMore {
			break
		}
		after = page.NextCursor
	}
	slices.SortFunc(out, func(a, b msg) int { return int(a.Seq - b.Seq) })
	return out, nil
}

func (n *node) mirrorRoom(fedRoom string) (string, error) {
	page, err := n.site.ListFederatedRooms(context.Background(), "", 100)
	if err != nil {
		return "", err
	}
	for _, r := range page.Items {
		if r.FederationRoomID == fedRoom && r.Role == adapterv1.FederationRoleMirror {
			return r.LocalRoomID, nil
		}
	}
	return "", fmt.Errorf("%s has no mirror of %s", n.name, fedRoom)
}

func (n *node) member(localRoom, localUserID string) (adapterv1.RoomMember, error) {
	members, err := n.site.ListRoomMembers(context.Background(), localRoom)
	if err != nil {
		return adapterv1.RoomMember{}, err
	}
	for _, m := range members.Items {
		if m.LocalUserID == localUserID || m.FederationID == localUserID {
			return m, nil
		}
	}
	return adapterv1.RoomMember{}, fmt.Errorf("%s not in %s", localUserID, localRoom)
}

// sameHistory 断言两站看到的消息集合、序号与顺序完全一致，且没有重复。
func sameHistory(a, b []msg, want int) error {
	if len(a) != want || len(b) != want {
		return fmt.Errorf("message counts %d/%d, want %d", len(a), len(b), want)
	}
	seen := map[string]bool{}
	for i := range a {
		if a[i].ID == "" || a[i].ID != b[i].ID || a[i].Seq != b[i].Seq || a[i].Body != b[i].Body {
			return fmt.Errorf("history diverges at %d: %+v vs %+v", i, a[i], b[i])
		}
		if seen[a[i].ID] {
			return fmt.Errorf("duplicate message %s", a[i].ID)
		}
		seen[a[i].ID] = true
	}
	return nil
}

func TestTwoSidecarsEndToEnd(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", false)
	a.configure(b)
	b.configure(a)
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })
	ctx := context.Background()
	alice := refsite.DefaultLocalUserID // A 站的本地用户
	bob := refsite.DefaultLocalUserID   // B 站的本地用户（ID 相同，域名不同）

	// --- A 开启联邦并邀请 B 站用户 ---
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: alice}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	if !strings.HasSuffix(fedRoom, "@"+a.addr) {
		t.Fatalf("federation room %q not owned by A", fedRoom)
	}
	var again adapterv1.Room
	if a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: alice}, &again); again.FederationRoomID != fedRoom {
		t.Fatalf("federate is not idempotent: %q vs %q", again.FederationRoomID, fedRoom)
	}
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user(bob), "inv-1")

	var mirror string
	eventually(t, "B mirror room with bob as member", func() error {
		var err error
		if mirror, err = b.mirrorRoom(fedRoom); err != nil {
			return err
		}
		m, err := b.member(mirror, bob)
		if err != nil {
			return err
		}
		if !m.Active || m.IsShadow {
			return fmt.Errorf("bob membership on B = %+v", m)
		}
		// 快照导入：A 站的 alice 在 B 上是有效的影子成员。
		am, err := b.member(mirror, a.user(alice))
		if err != nil || !am.Active || !am.IsShadow {
			return fmt.Errorf("alice snapshot member on B = %+v, %w", am, err)
		}
		return nil
	})
	eventually(t, "bob joined as shadow member on A", func() error {
		m, err := a.member(refsite.DefaultRoomID, b.user(bob))
		if err != nil || !m.Active || !m.IsShadow {
			return fmt.Errorf("bob on A = %+v, %w", m, err)
		}
		return nil
	})

	// --- 两边交替发言：两站顺序一致，B 的待确认消息落定 ---
	for i := range 3 {
		if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, alice, fmt.Sprintf("a-%d", i), fmt.Sprintf("from A %d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := b.ref.LocalSendMessage(mirror, bob, fmt.Sprintf("b-%d", i), fmt.Sprintf("from B %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "consistent history after interleaved sends", func() error {
		ha, err := a.messages(refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		hb, err := b.messages(mirror)
		if err != nil {
			return err
		}
		if err := sameHistory(ha, hb, 6); err != nil {
			return err
		}
		for _, m := range hb {
			if strings.HasPrefix(m.Body, "from B") && (m.TxnID == "" || m.Sender != "") {
				return fmt.Errorf("bob's own message was not settled by echo acknowledgement: %+v", m)
			}
		}
		return nil
	})

	// --- 持有方本地成员变更：自行加入，以及把另一位本地用户拉入群（按邀请处理） ---
	for _, id := range []string{"carol", "dave"} {
		if err := a.ref.AddLocalUser(id, strings.ToUpper(id[:1])+id[1:]); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.ref.LocalJoinRoom(refsite.DefaultRoomID, alice, "carol", ""); err != nil {
		t.Fatal(err)
	}
	if err := a.ref.LocalJoinRoom(refsite.DefaultRoomID, "dave", "dave", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "A's local membership changes mirrored on B", func() error {
		for _, id := range []string{"carol", "dave"} {
			m, err := b.member(mirror, a.user(id))
			if err != nil || !m.Active || !m.IsShadow {
				return fmt.Errorf("%s on B = %+v, %w", id, m, err)
			}
		}
		u, err := b.site.GetLocalUser(ctx, mustShadow(t, b, a.user("carol")).LocalUserID)
		if err != nil || u.DisplayName != "Carol" {
			return fmt.Errorf("carol display name on B = %q, %w", u.DisplayName, err)
		}
		return nil
	})

	// --- 真实身份：A 上 bob 的影子用户使用 B 站资料中的昵称 ---
	eventually(t, "real display name for bob on A", func() error {
		u, err := a.site.GetLocalUser(ctx, mustShadow(t, a, b.user(bob)).LocalUserID)
		if err != nil {
			return err
		}
		if u.DisplayName != "Site Local User" {
			return fmt.Errorf("bob display name on A = %q", u.DisplayName)
		}
		return nil
	})

	// --- B 停机期间 A 继续发言；恢复后补齐，不丢不重 ---
	b.stop()
	for i := range 3 {
		if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, alice, fmt.Sprintf("a-down-%d", i), fmt.Sprintf("while B down %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	b.start()
	eventually(t, "B catches up after restart", func() error {
		ha, _ := a.messages(refsite.DefaultRoomID)
		hb, _ := b.messages(mirror)
		return sameHistory(ha, hb, 9)
	})

	// --- A 停机期间 B 继续发言；提交排队，A 恢复后定序 ---
	a.stop()
	for i := range 2 {
		if _, err := b.ref.LocalSendMessage(mirror, bob, fmt.Sprintf("b-down-%d", i), fmt.Sprintf("while A down %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	a.start()
	eventually(t, "queued submits sequenced after A restarts", func() error {
		ha, _ := a.messages(refsite.DefaultRoomID)
		hb, _ := b.messages(mirror)
		return sameHistory(ha, hb, 11)
	})

	// --- 删除 B 的映射表后重启：从站点重建，沿用原镜像房间 ---
	b.stop()
	clearMappings(t, b)
	b.start()
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, alice, "a-after-rebuild", "after rebuild"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "delivery into the original mirror room after mapping rebuild", func() error {
		page, err := b.site.ListFederatedRooms(ctx, "", 100)
		if err != nil {
			return err
		}
		if len(page.Items) != 1 || page.Items[0].LocalRoomID != mirror {
			return fmt.Errorf("B federated rooms after rebuild = %+v", page.Items)
		}
		ha, _ := a.messages(refsite.DefaultRoomID)
		hb, _ := b.messages(mirror)
		return sameHistory(ha, hb, 12)
	})

	// --- bob 离开：B 关窗，不再收到后续消息；再次被邀请后从新的加入点继续 ---
	if err := b.ref.LocalLeaveRoom(mirror, bob); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob left on A", func() error {
		m, err := a.member(refsite.DefaultRoomID, b.user(bob))
		if err != nil || m.Active {
			return fmt.Errorf("bob on A after leave = %+v, %w", m, err)
		}
		return nil
	})
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, alice, "a-private", "B must not see this"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if hb, _ := b.messages(mirror); len(hb) != 12 {
		t.Fatalf("B received %d messages after leaving, want 12", len(hb))
	}

	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user(bob), "inv-2")
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, alice, "a-welcome-back", "welcome back"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob rejoined and receives new messages only", func() error {
		m, err := b.member(mirror, bob)
		if err != nil || !m.Active {
			return fmt.Errorf("bob on B after re-invite = %+v, %w", m, err)
		}
		hb, err := b.messages(mirror)
		if err != nil {
			return err
		}
		if len(hb) != 13 || hb[12].Body != "welcome back" {
			return fmt.Errorf("B history after rejoin: %d messages, last %+v", len(hb), hb[len(hb)-1])
		}
		for _, m := range hb {
			if m.Body == "B must not see this" {
				return fmt.Errorf("message sent while B was outside the room leaked: %+v", m)
			}
		}
		return nil
	})

	var status app.Status
	if code := b.local(http.MethodGet, "/local/v1/status", nil, &status); code != http.StatusOK {
		t.Fatalf("status code %d", code)
	}
	if status.Stats.MirrorRooms != 1 || status.Stats.PendingSubmits != 0 || len(status.Warnings) == 0 {
		t.Fatalf("B status = %+v", status)
	}
}

// conformanceInvite 让 A 站本地用户通过适配接口邀请远端用户（站点写入发件箱）。
func conformanceInvite(t testing.TB, n *node, localRoom, actor, target, txn string) adapterv1.InvitationRecord {
	t.Helper()
	raw, _ := json.Marshal(adapterv1.InviteRemoteUserRequest{ActorLocalUserID: actor, TargetFederationID: target, TxnID: txn})
	req, _ := http.NewRequest(http.MethodPost, n.siteSrv.URL+"/rooms/"+localRoom+"/invitations", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+testSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var inv adapterv1.InvitationRecord
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("invite status %d", resp.StatusCode)
	}
	_ = json.NewDecoder(resp.Body).Decode(&inv)
	return inv
}

func mustShadow(t *testing.T, n *node, federationID string) adapterv1.ShadowUser {
	t.Helper()
	page, err := n.site.ListShadowUsers(context.Background(), "", 500)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range page.Items {
		if u.FederationID == federationID {
			return u
		}
	}
	t.Fatalf("%s has no shadow user for %s", n.name, federationID)
	return adapterv1.ShadowUser{}
}

func clearMappings(t *testing.T, n *node) {
	t.Helper()
	db, err := sqlite.Open(context.Background(), n.cfg.Storage.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(context.Background(), func(tx store.Tx) error { return tx.ClearMappings(context.Background()) }); err != nil {
		t.Fatal(err)
	}
}
