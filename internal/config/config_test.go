package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validYAML = `
server:
  domain: site-a.example
  public_url: https://site-a.example/
site:
  adapter_url: http://127.0.0.1:8080/adapter/v1
peers:
  - domain: site-b.example
    endpoint: https://site-b.example
  - domain: site-c.example
    endpoint: http://site-c.example:8080
    allow_insecure_http: true
`

func TestParseAppliesDefaults(t *testing.T) {
	cfg, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.PublicURL != "https://site-a.example" || cfg.Server.Listen != "0.0.0.0:8448" || cfg.Server.LocalListen != "127.0.0.1:8449" {
		t.Fatalf("server defaults: %+v", cfg.Server)
	}
	if cfg.Tuning.OutboxWait != 25*time.Second || cfg.Tuning.RetryMax != 10*time.Minute || cfg.Storage.Snapshot.Keep != 8 {
		t.Fatalf("tuning/storage defaults: %+v %+v", cfg.Tuning, cfg.Storage)
	}
	if cfg.Media.FetchTimeout != 5*time.Minute || cfg.Media.CacheDir != "/var/lib/kizuna/media-cache" {
		t.Fatalf("media defaults: %+v", cfg.Media)
	}
	if cfg.Tuning.ProfileRefreshTTL != 6*time.Hour {
		t.Fatalf("profile_refresh_ttl default = %v, want 6h", cfg.Tuning.ProfileRefreshTTL)
	}
	shortTTL, err := Parse([]byte(validYAML + "media:\n  url_ttl: 2h\n"))
	if err != nil || shortTTL.Tuning.ProfileRefreshTTL != time.Hour {
		t.Fatalf("short url_ttl clamping: cfg=%+v err=%v", shortTTL, err)
	}
	if got := cfg.InsecurePeers(); len(got) != 1 || got[0] != "site-c.example" {
		t.Fatalf("InsecurePeers = %v", got)
	}
	if p, ok := cfg.Peer("site-b.example"); !ok || p.Endpoint != "https://site-b.example" {
		t.Fatalf("Peer lookup = %+v %v", p, ok)
	}
	if _, ok := cfg.Peer("site-z.example"); ok {
		t.Fatal("unknown peer found")
	}
}

func TestValidateRejectsUnsafeConfigs(t *testing.T) {
	cases := map[string]struct {
		yaml string
		want string
	}{
		"http peer without escape hatch": {strings.Replace(validYAML, "    allow_insecure_http: true\n", "", 1), "allow_insecure_http"},
		"peer equals self":               {strings.Replace(validYAML, "domain: site-b.example", "domain: site-a.example", 1), "本服务器自己"},
		"duplicate peer":                 {strings.Replace(validYAML, "domain: site-c.example", "domain: site-b.example", 1), "重复"},
		"uppercase domain":               {strings.Replace(validYAML, "domain: site-a.example", "domain: Site-A.example", 1), "server.domain"},
		"unknown field":                  {validYAML + "unknown: 1\n", "field unknown"},
	}
	for name, tc := range cases {
		_, err := Parse([]byte(tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, tc.want)
		}
	}

	shared := strings.Replace(validYAML, "  public_url: https://site-a.example/\n", "  public_url: https://site-a.example/\n  listen: 127.0.0.1:9000\n  local_listen: 127.0.0.1:9000\n", 1)
	if _, err := Parse([]byte(shared)); err == nil || !strings.Contains(err.Error(), "不能相同") {
		t.Fatalf("shared listener err = %v", err)
	}
}

func TestLoadSecretFromFileOrEnv(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "kizuna.yaml")
	if err := os.WriteFile(cfgPath, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(SecretEnv, "short")
	if _, err := Load(cfgPath); err == nil {
		t.Fatal("Load accepted a short secret")
	}

	t.Setenv(SecretEnv, strings.Repeat("e", 40))
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Site.Secret != strings.Repeat("e", 40) {
		t.Fatal("secret not loaded from env")
	}

	secretPath := filepath.Join(dir, "secret")
	if err := os.WriteFile(secretPath, []byte(strings.Repeat("f", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withFile := strings.Replace(validYAML, "  adapter_url: http://127.0.0.1:8080/adapter/v1\n",
		"  adapter_url: http://127.0.0.1:8080/adapter/v1\n  secret_file: "+secretPath+"\n", 1)
	if err := os.WriteFile(cfgPath, []byte(withFile), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Site.Secret != strings.Repeat("f", 40) {
		t.Fatalf("secret from file = %q", cfg.Site.Secret)
	}
}

// TestExampleConfigParses 保证部署示例与配置解析保持同步。
func TestExampleConfigParses(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("deploy/config.example.yaml no longer parses: %v", err)
	}
	if cfg.Server.Domain != "site-a.example" || len(cfg.Peers) != 1 || cfg.Storage.Snapshot.Dir == "" {
		t.Fatalf("unexpected example config: %+v", cfg)
	}
}
