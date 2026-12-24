package s2s

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// nonPublicPrefixes 是标准库分类之外仍不应从公网申请触达的特殊用途地址段。
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

func isPublicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Discovery 在对接申请中向尚不可信的域名抓取 well-known（ADR-0014）。
type Discovery struct {
	insecure map[string]bool
	guarded  *http.Client
	open     *http.Client
}

// NewDiscovery 创建抓取器；insecureDomains 中的域名允许明文 HTTP 与非公网地址，仅限联调。
func NewDiscovery(insecureDomains []string, timeout time.Duration) *Discovery {
	d := &Discovery{insecure: make(map[string]bool, len(insecureDomains)), guarded: NewHTTPClient(timeout), open: NewHTTPClient(timeout)}
	for _, domain := range insecureDomains {
		d.insecure[domain] = true
	}
	transport := d.guarded.Transport.(*http.Transport)
	// 必须直连：经代理时拨号目标是代理地址，下面的检查会失去意义。
	transport.Proxy = nil
	transport.DisableKeepAlives = true
	// Control 在 DNS 解析之后、连接之前执行，因此域名解析到内网地址或重绑定同样会被拒绝。
	transport.DialContext = (&net.Dialer{Timeout: timeout, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !isPublicAddr(ap.Addr()) {
			return fmt.Errorf("refusing to connect to non-public address %s", address)
		}
		return nil
	}}).DialContext
	return d
}

// discovered 是从申请域名取得的公钥与端点，实现 KeySource。
type discovered struct {
	origin string
	keys   map[string]store.PeerKey
	now    time.Time
}

func (d discovered) Key(_ context.Context, _, kid string) ([]byte, error) {
	k, ok := d.keys[kid]
	if !ok || !usableKey(k, d.now) {
		return nil, ErrKeyNotFound
	}
	return ed25519.PublicKey(k.PublicKey), nil
}

func (d *Discovery) fetch(ctx context.Context, domain string, now time.Time) (discovered, error) {
	origin, client := "https://"+domain, d.guarded
	if d.insecure[domain] {
		origin, client = "http://"+domain, d.open
	}
	wk, _, err := fetchWellKnown(ctx, client, origin, domain)
	if err != nil {
		return discovered{}, err
	}
	endpoint, err := endpointOrigin(wk.Endpoints[protocol.Version], d.insecure[domain])
	if err != nil {
		return discovered{}, fmt.Errorf("well-known from %s: %w", domain, err)
	}
	return discovered{origin: endpoint, keys: decodeKeys(domain, wk.Keys, now), now: now}, nil
}

// endpointOrigin 从 well-known 的 endpoints.v1 还原边车 origin。
func endpointOrigin(endpoint string, allowHTTP bool) (string, error) {
	base, ok := strings.CutSuffix(strings.TrimRight(endpoint, "/"), protocol.PathPrefix)
	u, err := url.Parse(base)
	if !ok || err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("endpoints.v1 is not a usable origin")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !allowHTTP) {
		return "", errors.New("endpoints.v1 must use https")
	}
	return base, nil
}
