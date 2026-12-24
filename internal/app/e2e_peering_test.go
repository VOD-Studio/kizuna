package app_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
)

// acceptPeering 以无白名单对端的状态启动节点，并开启对接申请。
func (n *node) acceptPeering(maxPending, burst int, applicants ...*node) {
	n.t.Helper()
	n.configure()
	n.cfg.Peering = config.Peering{AcceptRequests: true, MaxPending: maxPending, Rate: 0.001, Burst: burst}
	for _, p := range applicants {
		n.cfg.Peering.InsecureDomains = append(n.cfg.Peering.InsecureDomains, p.addr)
	}
	n.start()
	n.t.Cleanup(n.stop)
}

func (n *node) requestPeering(target *node, message string) (int, adapterv1.ErrorCode, string) {
	n.t.Helper()
	var out struct {
		federation.PeeringResult
		Error adapterv1.ErrorDetail `json:"error"`
	}
	req := app.RequestPeeringRequest{Domain: target.addr, Endpoint: "http://" + target.addr, Message: message, AllowInsecureHTTP: true}
	code := n.local(http.MethodPost, app.PathPeerRequest, req, &out)
	return code, out.Error.Code, out.Status
}

func (n *node) peerRequests() []federation.PeerRequestInfo {
	n.t.Helper()
	var out struct {
		Items []federation.PeerRequestInfo `json:"items"`
	}
	if code := n.local(http.MethodGet, app.PathPeerRequests, nil, &out); code != http.StatusOK {
		n.t.Fatalf("list peering requests = %d", code)
	}
	return out.Items
}

func (n *node) peerDomains() []string {
	n.t.Helper()
	var out struct {
		Items []federation.PeerInfo `json:"items"`
	}
	n.local(http.MethodGet, app.PathPeers, nil, &out)
	domains := make([]string, 0, len(out.Items))
	for _, p := range out.Items {
		domains = append(domains, p.Domain)
	}
	return domains
}

// signedAs 返回以 domain 名义、用 n 的密钥签名的客户端，对端只有 target。
func (n *node) signedAs(domain string, target *node) *s2s.Client {
	n.t.Helper()
	peers, err := s2s.NewPeers([]config.Peer{{Domain: target.addr, Endpoint: "http://" + target.addr, AllowInsecureHTTP: true}})
	if err != nil {
		n.t.Fatal(err)
	}
	km, err := keys.NewManager(n.cfg.Keys.File)
	if err != nil {
		n.t.Fatal(err)
	}
	return s2s.NewClient(peers, s2s.NewSigner(domain, km, time.Now), s2s.NewHTTPClient(5*time.Second))
}

// impersonate 返回以 victim 的域名与密钥 ID、但用 n 的私钥签名的客户端。
func (n *node) impersonate(victim, target *node) *s2s.Client {
	n.t.Helper()
	own, err := keys.Load(n.cfg.Keys.File)
	if err != nil {
		n.t.Fatal(err)
	}
	stolen, err := keys.Load(victim.cfg.Keys.File)
	if err != nil {
		n.t.Fatal(err)
	}
	raw, err := os.ReadFile(n.cfg.Keys.File)
	if err != nil {
		n.t.Fatal(err)
	}
	forged := *n
	cfg := *n.cfg
	cfg.Keys.File = filepath.Join(n.t.TempDir(), "forged.json")
	forged.cfg = &cfg
	if err := os.WriteFile(cfg.Keys.File, bytes.ReplaceAll(raw, []byte(own.Keys[0].KID), []byte(stolen.Keys[0].KID)), 0o600); err != nil {
		n.t.Fatal(err)
	}
	return forged.signedAs(victim.addr, target)
}

func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != code {
		t.Errorf("%s = %v, want %s", what, err, code)
	}
}

// TestE2EPeeringApproval 验证未对接的站点提交申请、待审期间读不到任何数据、批准后双方可建立联邦房间。
func TestE2EPeeringApproval(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	a.acceptPeering(10, 10, b)
	b.configure()
	b.start()
	t.Cleanup(b.stop)
	fedRoom := a.federate()
	a.setAccess(refsite.DefaultRoomID, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, Listed: true})

	if code, errCode, status := b.requestPeering(a, "你好"); code != http.StatusOK || status != protocol.PeeringPending {
		t.Fatalf("peering request = %d %s %q", code, errCode, status)
	}
	if code, _, status := b.requestPeering(a, "希望联通"); code != http.StatusOK || status != protocol.PeeringPending {
		t.Fatalf("repeated peering request = %d %q", code, status)
	}
	reqs := a.peerRequests()
	if len(reqs) != 1 || reqs[0].Domain != b.addr || reqs[0].Endpoint != "http://"+b.addr || reqs[0].Message != "希望联通" || reqs[0].Status != "pending" {
		t.Fatalf("peering requests on A = %+v", reqs)
	}

	ctx, client := context.Background(), b.signedAs(b.addr, a)
	_, err := client.Profile(ctx, a.user(refsite.DefaultLocalUserID))
	wantCode(t, "profile while pending", err, protocol.CodePeerNotAllowed)
	_, err = client.Directory(ctx, a.addr, "", 10)
	wantCode(t, "directory while pending", err, protocol.CodePeerNotAllowed)
	_, err = client.Backfill(ctx, a.addr, fedRoom, 0, 10)
	wantCode(t, "backfill while pending", err, protocol.CodePeerNotAllowed)
	_, _, body, err := client.OpenMedia(ctx, a.addr, "avatar_1@"+a.addr, http.MethodGet, "")
	if err == nil {
		_ = body.Close()
	}
	wantCode(t, "media while pending", err, protocol.CodePeerNotAllowed)

	if code := a.local(http.MethodPost, app.PathPeerRequests+"/"+b.addr+"/approve", nil, nil); code != http.StatusOK {
		t.Fatalf("approve = %d", code)
	}
	if reqs := a.peerRequests(); len(reqs) != 0 {
		t.Fatalf("requests after approval = %+v", reqs)
	}
	if code, errCode, status := b.requestPeering(a, ""); code != http.StatusOK || status != protocol.PeeringAccepted {
		t.Fatalf("peering request after approval = %d %s %q", code, errCode, status)
	}

	code, errCode, joined := b.joinRoom(refsite.DefaultLocalUserID, fedRoom)
	if code != http.StatusOK || joined.LocalRoomID == "" {
		t.Fatalf("join after approval = %d %s %+v", code, errCode, joined)
	}
	a.send(refsite.DefaultRoomID, "from-a", "hello from A")
	b.wantBodies(joined.LocalRoomID, "hello from A")
	b.send(joined.LocalRoomID, "from-b", "hello from B")
	eventually(t, "A receives B's message", func() error {
		msgs, err := a.messages(refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			if m.Body == "hello from B" {
				return nil
			}
		}
		return errors.New("not received")
	})
}

// TestE2EPeeringRefusals 验证默认关闭、伪造域名、容量上限、拒绝与限流。
func TestE2EPeeringRefusals(t *testing.T) {
	a, b, c, d := newNode(t, "A", true), newNode(t, "B", true), newNode(t, "C", true), newNode(t, "D", true)
	a.acceptPeering(1, 6, b, c)
	for _, n := range []*node{b, c, d} {
		n.configure()
		n.start()
		t.Cleanup(n.stop)
	}

	// 默认不受理；失败的申请不会把对方留在自己的白名单里。
	if code, errCode, _ := b.requestPeering(c, ""); code != http.StatusForbidden || errCode != protocol.CodePeerNotAllowed {
		t.Fatalf("request to a server not accepting peering = %d %s", code, errCode)
	}
	if peers := b.peerDomains(); len(peers) != 0 {
		t.Fatalf("B still trusts %v after a failed request", peers)
	}

	// 与 A 启动同一秒的签名会被拒绝并由客户端重签一次，等过这一秒以便精确计算令牌。
	time.Sleep(1100 * time.Millisecond)
	ctx := context.Background()
	// 令牌 1：B 冒充 C，连密钥 ID 也照抄，只有私钥不同。
	_, err := b.impersonate(c, a).PeeringRequest(ctx, a.addr, protocol.PeeringRequest{Server: c.addr})
	wantCode(t, "forged domain", err, protocol.CodeSignatureInvalid)
	// 令牌 2：签名域名与申请域名不一致。
	_, err = b.signedAs(b.addr, a).PeeringRequest(ctx, a.addr, protocol.PeeringRequest{Server: c.addr})
	wantCode(t, "mismatched server", err, protocol.CodeInvalidRequest)
	// 令牌 3：D 未获联调放行，其内网地址不会被抓取。
	_, err = d.signedAs(d.addr, a).PeeringRequest(ctx, a.addr, protocol.PeeringRequest{Server: d.addr})
	wantCode(t, "private address", err, protocol.CodeKeyNotFound)
	if reqs := a.peerRequests(); len(reqs) != 0 {
		t.Fatalf("refused requests were stored: %+v", reqs)
	}

	// 令牌 4：B 占满待审列表；令牌 5：C 因容量被拒。
	if code, errCode, status := b.requestPeering(a, ""); code != http.StatusOK || status != protocol.PeeringPending {
		t.Fatalf("request = %d %s %q", code, errCode, status)
	}
	if code, errCode, _ := c.requestPeering(a, ""); code != http.StatusServiceUnavailable || errCode != protocol.CodeServiceUnavailable {
		t.Fatalf("request over capacity = %d %s", code, errCode)
	}
	if code := a.local(http.MethodPost, app.PathPeerRequests+"/"+b.addr+"/reject", nil, nil); code != http.StatusOK {
		t.Fatalf("reject = %d", code)
	}
	if code := a.local(http.MethodPost, app.PathPeerRequests+"/"+c.addr+"/approve", nil, nil); code != http.StatusNotFound {
		t.Fatalf("approve an unknown request = %d", code)
	}
	// 令牌 6：被拒绝后再次申请；令牌耗尽后一律限流。
	if code, errCode, _ := b.requestPeering(a, ""); code != http.StatusForbidden || errCode != protocol.CodePeerNotAllowed {
		t.Fatalf("request after rejection = %d %s", code, errCode)
	}
	if code, errCode, _ := c.requestPeering(a, ""); code != http.StatusTooManyRequests || errCode != protocol.CodeRateLimited {
		t.Fatalf("request over the rate limit = %d %s", code, errCode)
	}
}
