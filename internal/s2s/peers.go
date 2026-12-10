// Package s2s 实现服务器间协议的传输层：对端白名单、公钥缓存、请求签名与验签、客户端与服务端路由。
package s2s

import (
	"errors"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/VOD-Studio/kizuna/internal/config"
)

// Peer 是一个白名单对端。
type Peer struct {
	Domain   string
	Endpoint *url.URL
	Insecure bool
}

// Peers 是不可变的对端白名单。
type Peers struct {
	byDomain map[string]Peer
}

// NewPeers 由配置构建对端白名单。
func NewPeers(cfgs []config.Peer) (*Peers, error) {
	p := &Peers{byDomain: make(map[string]Peer, len(cfgs))}
	for _, c := range cfgs {
		u, err := url.Parse(c.Endpoint)
		if err != nil {
			return nil, err
		}
		if u.Scheme == "http" && !c.AllowInsecureHTTP {
			return nil, errors.New("peer " + c.Domain + " uses http without allow_insecure_http")
		}
		p.byDomain[c.Domain] = Peer{Domain: c.Domain, Endpoint: u, Insecure: c.AllowInsecureHTTP}
	}
	return p, nil
}

// Get 返回白名单中的对端。
func (p *Peers) Get(domain string) (Peer, bool) {
	peer, ok := p.byDomain[domain]
	return peer, ok
}

// Allowed 判断 domain 是否在白名单中。
func (p *Peers) Allowed(domain string) bool {
	_, ok := p.byDomain[domain]
	return ok
}

// Domains 按字典序返回全部对端域名。
func (p *Peers) Domains() []string {
	out := make([]string, 0, len(p.byDomain))
	for d := range p.byDomain {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// errRedirect 阻止任何重定向：重定向可能把请求降级到明文或引向白名单外的地址（ADR-0006）。
var errRedirect = errors.New("s2s: redirects are not followed")

// NewHTTPClient 返回服务器间请求使用的 HTTP 客户端：不跟随重定向，带整体超时。
func NewHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 8
	transport.ResponseHeaderTimeout = timeout
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirect
		},
	}
}
