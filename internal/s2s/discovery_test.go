package s2s

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestIsPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"93.184.216.34": true, "2606:2800:220:1::1": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false, "169.254.169.254": false,
		"100.64.0.1": false, "0.0.0.0": false, "224.0.0.1": false, "255.255.255.255": false,
		"::1": false, "::": false, "fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "64:ff9b::a00:1": false,
	} {
		if got := isPublicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isPublicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestEndpointOrigin(t *testing.T) {
	for _, c := range []struct {
		endpoint  string
		allowHTTP bool
		want      string
	}{
		{"https://kizuna.site-b.example/_kizuna/v1", false, "https://kizuna.site-b.example"},
		{"https://site-b.example:8448/_kizuna/v1/", false, "https://site-b.example:8448"},
		{"http://site-b.example/_kizuna/v1", true, "http://site-b.example"},
		{"http://site-b.example/_kizuna/v1", false, ""},
		{"https://site-b.example", false, ""},
		{"https://site-b.example/prefix/_kizuna/v1", false, ""},
		{"https://user@site-b.example/_kizuna/v1", false, ""},
		{"file:///_kizuna/v1", true, ""},
		{"", true, ""},
	} {
		got, err := endpointOrigin(c.endpoint, c.allowHTTP)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("endpointOrigin(%q, %v) = %q, %v; want %q", c.endpoint, c.allowHTTP, got, err, c.want)
		}
	}
}

// TestDiscoveryRefusesPrivateTargets 验证未放行的域名解析到内网地址时在建立连接前即被拒绝。
func TestDiscoveryRefusesPrivateTargets(t *testing.T) {
	d := NewDiscovery(nil, time.Second)
	for _, domain := range []string{"127.0.0.1:1", "localhost:1"} {
		if _, err := d.fetch(context.Background(), domain, time.Now()); err == nil || !strings.Contains(err.Error(), "non-public address") {
			t.Errorf("fetch(%s) = %v, want a non-public address error", domain, err)
		}
	}
}
