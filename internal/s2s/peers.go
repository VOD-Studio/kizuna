// Package s2s 实现服务器间协议的传输层：对端白名单、公钥缓存、请求签名与验签、客户端与服务端路由。
package s2s

import (
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/VOD-Studio/kizuna/internal/config"
)

// Peer 是一个白名单对端。
type Peer struct {
	Domain   string
	Endpoint *url.URL
	Insecure bool
}

// Peers 是并发安全的对端白名单与服务器屏蔽表。
type Peers struct {
	mu       sync.RWMutex
	byDomain map[string]Peer
	blocked  map[string]bool
}

// NewPeers 由配置构建对端白名单。
func NewPeers(cfgs []config.Peer) (*Peers, error) {
	p := &Peers{
		byDomain: make(map[string]Peer, len(cfgs)),
		blocked:  make(map[string]bool),
	}
	for _, c := range cfgs {
		if err := p.Add(c); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Add 校验并添加或更新一个白名单对端。
func (p *Peers) Add(c config.Peer) error {
	u, err := url.Parse(strings.TrimRight(c.Endpoint, "/"))
	if err != nil {
		return err
	}
	if u.Scheme == "http" && !c.AllowInsecureHTTP {
		return errors.New("peer " + c.Domain + " uses http without allow_insecure_http")
	}
	if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return errors.New("peer " + c.Domain + " endpoint must be a valid http(s) origin")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byDomain[c.Domain] = Peer{Domain: c.Domain, Endpoint: u, Insecure: c.AllowInsecureHTTP}
	return nil
}

// Remove 从白名单中移除一个对端域名。
func (p *Peers) Remove(domain string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, existed := p.byDomain[domain]
	delete(p.byDomain, domain)
	return existed
}

// SetBlocked 标记或解除整台服务器的屏蔽状态。
func (p *Peers) SetBlocked(domain string, blocked bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if blocked {
		p.blocked[domain] = true
	} else {
		delete(p.blocked, domain)
	}
}

// IsBlocked 判断服务器域名当前是否处于屏蔽状态。
func (p *Peers) IsBlocked(domain string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.blocked[domain]
}

// Get 返回白名单中的对端。
func (p *Peers) Get(domain string) (Peer, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	peer, ok := p.byDomain[domain]
	return peer, ok
}

// Allowed 判断 domain 是否在白名单中。
func (p *Peers) Allowed(domain string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.byDomain[domain]
	return ok
}

// Domains 按字典序返回全部对端域名。
func (p *Peers) Domains() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.byDomain))
	for d := range p.byDomain {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// List 按字典序返回全部白名单对端快照。
func (p *Peers) List() []Peer {
	p.mu.RLock()
	defer p.mu.RUnlock()
	domains := make([]string, 0, len(p.byDomain))
	for d := range p.byDomain {
		domains = append(domains, d)
	}
	sort.Strings(domains)
	out := make([]Peer, 0, len(domains))
	for _, d := range domains {
		out = append(out, p.byDomain[d])
	}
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

// NewMediaHTTPClient 返回媒体流式传输使用的 HTTP 客户端：不跟随重定向、仅约束响应头超时，
// 响应体读取时长由请求上下文控制，避免大文件被固定 Client.Timeout 中断。
func NewMediaHTTPClient(headerTimeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 8
	transport.ResponseHeaderTimeout = headerTimeout
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirect
		},
	}
}
