// Package config 加载并校验边车的 YAML 配置文件。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/VOD-Studio/kizuna/internal/fedid"
)

// SecretEnv 是适配接口共享密钥的环境变量名；未配置 site.secret_file 时从这里读取。
const SecretEnv = "KIZUNA_ADAPTER_SECRET" //nolint:gosec // 这是环境变量名，不是密钥本身。

// minSecretLen 是共享密钥的最小长度，低于此长度的密钥容易被内网中的其他进程暴力猜测。
const minSecretLen = 32

// Config 是边车的完整配置。
type Config struct {
	// Server 描述本服务器在联邦中的身份与监听地址。
	Server Server `yaml:"server"`
	// Site 描述同机站点后端的适配接口。
	Site Site `yaml:"site"`
	// Storage 描述 SQLite 数据库与快照。
	Storage Storage `yaml:"storage"`
	// Keys 描述服务器签名密钥文件。
	Keys Keys `yaml:"keys"`
	// Peers 是对端白名单；不在名单中的服务器一律拒绝。
	Peers []Peer `yaml:"peers"`
	// Log 描述日志输出。
	Log Log `yaml:"log"`
	// Tuning 是投递与轮询的时间参数，生产环境保持默认即可。
	Tuning Tuning `yaml:"tuning"`
	// Media 描述边车媒体代理的大小、类型与缓存上限。
	Media Media `yaml:"media"`
	// Limits 描述本服务器作为持有方对外声明并校验的内容上限（默认 0 表示不设限，ADR-0011）。
	Limits Limits `yaml:"limits"`
	// RateLimit 描述入站 S2S 分组限流与持有方单用户提交频率（ADR-0011）。
	RateLimit RateLimit `yaml:"rate_limit"`
	// Peering 描述是否以及如何受理其他服务器的对接申请（ADR-0014）。
	Peering Peering `yaml:"peering"`
}

// Peering 描述对接申请端点。
type Peering struct {
	// AcceptRequests 开启对接申请端点，默认 false；关闭时仍可由本站向对端申请。
	AcceptRequests bool `yaml:"accept_requests"`
	// MaxPending 是待审列表的容量上限，默认 100；达到后新申请返回 503。
	MaxPending int `yaml:"max_pending"`
	// Rate 是全部来源合计每秒允许的申请数，默认 0.1（约每分钟 6 次）。
	Rate float64 `yaml:"rate"`
	// Burst 是申请令牌桶容量，默认 10。
	Burst int `yaml:"burst"`
	// InsecureDomains 是允许以明文 HTTP 与内网地址验证的申请域名，仅限联调期（ADR-0006）。
	InsecureDomains []string `yaml:"insecure_domains"`
}

// Server 描述本服务器的联邦身份。
type Server struct {
	// Domain 是本服务器的联邦域名，出现在所有用户、房间、事件 ID 与密钥 ID 中；必填。
	Domain string `yaml:"domain"`
	// PublicURL 是对端访问本边车的外部 origin（如 https://site-a.example，不带路径），用于 well-known 与签名目标 URI 还原；必填。
	PublicURL string `yaml:"public_url"`
	// Listen 是服务器间协议监听地址，默认 0.0.0.0:8448。
	Listen string `yaml:"listen"`
	// LocalListen 是推送、控制与健康检查的内网监听地址，默认 127.0.0.1:8449；不得暴露到公网。
	LocalListen string `yaml:"local_listen"`
}

// Site 描述同机站点的适配接口。
type Site struct {
	// AdapterURL 是站点适配接口基址（如 http://127.0.0.1:8080/adapter/v1）；必填。
	AdapterURL string `yaml:"adapter_url"`
	// SecretFile 是共享密钥文件路径；为空时读取环境变量 KIZUNA_ADAPTER_SECRET。
	SecretFile string `yaml:"secret_file"`
	// Secret 是加载后的共享密钥，不从 YAML 读取，避免把密钥写进配置文件。
	Secret string `yaml:"-"`
}

// Storage 描述边车存储。
type Storage struct {
	// Path 是 SQLite 数据库文件路径，默认 /var/lib/kizuna/kizuna.db。
	Path string `yaml:"path"`
	// Snapshot 描述定时一致性快照。
	Snapshot Snapshot `yaml:"snapshot"`
}

// Snapshot 描述 VACUUM INTO 定时快照。
type Snapshot struct {
	// Dir 是快照目录；为空时关闭定时快照。
	Dir string `yaml:"dir"`
	// Interval 是快照间隔，默认 6h。
	Interval time.Duration `yaml:"interval"`
	// Keep 是保留的最新快照数量，默认 8。
	Keep int `yaml:"keep"`
}

// Keys 描述服务器签名密钥。
type Keys struct {
	// File 是密钥集 JSON 文件路径（由 `kizuna keys` 子命令维护），默认 /var/lib/kizuna/keys.json。
	File string `yaml:"file"`
}

// Peer 是一个白名单对端。
type Peer struct {
	// Domain 是对端联邦域名；必填，且与对端 well-known 文档中的 server 一致。
	Domain string `yaml:"domain"`
	// Endpoint 是对端边车的 origin（如 https://site-b.example），well-known 与服务器间协议都挂在它下面；必填。
	Endpoint string `yaml:"endpoint"`
	// AllowInsecureHTTP 允许该对端使用明文 HTTP，仅限联调期（ADR-0006）。
	AllowInsecureHTTP bool `yaml:"allow_insecure_http"`
}

// Log 描述日志输出。
type Log struct {
	// Level 是 debug、info、warn 或 error，默认 info。
	Level string `yaml:"level"`
	// Format 是 json 或 text，默认 json。
	Format string `yaml:"format"`
}

// Tuning 是投递、轮询与重试的时间参数。
type Tuning struct {
	// OutboxWait 是发件箱长轮询等待时间，默认 25s，上限 30s。
	OutboxWait time.Duration `yaml:"outbox_wait"`
	// RetryBase 是指数退避的初始间隔，默认 1s。
	RetryBase time.Duration `yaml:"retry_base"`
	// RetryMax 是指数退避的最大间隔，默认 10m。
	RetryMax time.Duration `yaml:"retry_max"`
	// RequestTimeout 是单次服务器间请求与适配接口请求的超时，默认 30s。
	RequestTimeout time.Duration `yaml:"request_timeout"`
	// ProfileRefreshTTL 是影子用户远端资料的定期重拉与头像签名续签周期；默认 6h（且缺省不超过 media.url_ttl 的一半）。
	ProfileRefreshTTL time.Duration `yaml:"profile_refresh_ttl"`
	// DraftMaxFPS 是流式草稿出站节流帧率上限（帧/秒），默认 4；超频推送自动合并。
	DraftMaxFPS float64 `yaml:"draft_max_fps"`
	// DraftMaxBytes 是流式草稿累计全文上限（字节），默认 16384（16 KiB）；超出后停发草稿，最终消息仍正常发送。
	DraftMaxBytes int `yaml:"draft_max_bytes"`
	// KnockTTL 是持有方保留待审入群申请的时长，默认 168h（7 天）；到期后通知申请方。
	KnockTTL time.Duration `yaml:"knock_ttl"`
}

// Media 描述边车媒体代理配置。
type Media struct {
	// MaxFileBytes 是单个媒体文件的字节上限，默认 10 MiB。
	MaxFileBytes int64 `yaml:"max_file_bytes"`
	// MaxCacheBytes 是媒体代理本地磁盘缓存的总字节上限，默认 128 MiB。
	MaxCacheBytes int64 `yaml:"max_cache_bytes"`
	// CacheDir 是媒体磁盘缓存目录；留空时默认使用 storage.path 同目录下的 media-cache。
	CacheDir string `yaml:"cache_dir"`
	// FetchTimeout 是单次流式媒体拉取与写入的超时上限，默认 5m。
	FetchTimeout time.Duration `yaml:"fetch_timeout"`
	// AllowedMIME 是允许代理的 MIME 类型白名单；为空时默认允许常见图片类型。
	AllowedMIME []string `yaml:"allowed_mime"`
	// ProxyBaseURL 是签发给本地站点访问代理媒体的基址（不含尾部斜杠）；为空时自动使用 http://<local_listen>。
	ProxyBaseURL string `yaml:"proxy_base_url"`
	// PublicURL 是可选的独立对外媒体域名 origin（如 https://media.site-a.example，ADR-0012）；
	// 设置后边车签发的媒体链接指向该独立域名的 /media/{media_id}，与主站 Cookie 隔离。
	PublicURL string `yaml:"public_url"`
	// Listen 是可选的独立媒体代理 HTTP 监听地址（如 0.0.0.0:8450）；仅暴露签名媒体路由，不含本地管理接口。
	Listen string `yaml:"listen"`
	// URLTTL 是签名媒体访问地址的有效期，默认 24h。
	URLTTL time.Duration `yaml:"url_ttl"`
}

// Limits 描述持有方对本站房间内容长度的字节上限（UTF-8 字节数，0 表示不设限，ADR-0011）。
type Limits struct {
	// MaxRoomNameBytes 是群名称最大 UTF-8 字节数；0 表示不设限。
	MaxRoomNameBytes int `yaml:"max_room_name_bytes"`
	// MaxRoomTopicBytes 是群简介最大 UTF-8 字节数；0 表示不设限。
	MaxRoomTopicBytes int `yaml:"max_room_topic_bytes"`
	// MaxMessageBodyBytes 是文本消息正文或媒体说明最大 UTF-8 字节数；0 表示不设限。
	MaxMessageBodyBytes int `yaml:"max_message_body_bytes"`
}

// RateLimitGroup 描述单个令牌桶限流分组的填充速率与突发容量。
type RateLimitGroup struct {
	// Rate 是每秒补充的令牌数（> 0）。
	Rate float64 `yaml:"rate"`
	// Burst 是令牌桶容量上限（>= 1）。
	Burst int `yaml:"burst"`
}

// RateLimit 描述入站 S2S 按对端 × 端点分组的令牌桶限流与持有方单用户提交频率（ADR-0011）。
type RateLimit struct {
	// Submit 限制每个对端向 submit / dm/open 端点的入站速率。
	Submit RateLimitGroup `yaml:"submit"`
	// Deliver 限制每个对端向 events/deliver 端点的入站速率。
	Deliver RateLimitGroup `yaml:"deliver"`
	// Backfill 限制每个对端向 backfill 端点的入站速率。
	Backfill RateLimitGroup `yaml:"backfill"`
	// Ephemeral 限制每个对端向 ephemeral 端点的入站速率（超限静默丢弃返回 204）。
	Ephemeral RateLimitGroup `yaml:"ephemeral"`
	// Media 限制每个对端向 media 端点的入站速率。
	Media RateLimitGroup `yaml:"media"`
	// Profile 限制每个对端向 profile 端点的入站速率。
	Profile RateLimitGroup `yaml:"profile"`
	// UserSubmit 限制持有方单个用户在房间内的提交频率（经 well-known.limits 公开）。
	UserSubmit RateLimitGroup `yaml:"user_submit"`
}

// Load 读取并校验配置文件，同时加载共享密钥。
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // 配置路径由运维在命令行指定，属于可信输入。
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	if err := cfg.loadSecret(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Parse 解析 YAML 并填充默认值、执行校验；不加载共享密钥。
func Parse(raw []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	setDefault(&c.Server.Listen, "0.0.0.0:8448")
	setDefault(&c.Server.LocalListen, "127.0.0.1:8449")
	setDefault(&c.Storage.Path, "/var/lib/kizuna/kizuna.db")
	setDefault(&c.Keys.File, "/var/lib/kizuna/keys.json")
	setDefault(&c.Log.Level, "info")
	setDefault(&c.Log.Format, "json")
	if c.Storage.Snapshot.Interval == 0 {
		c.Storage.Snapshot.Interval = 6 * time.Hour
	}
	if c.Storage.Snapshot.Keep == 0 {
		c.Storage.Snapshot.Keep = 8
	}
	if c.Tuning.OutboxWait == 0 {
		c.Tuning.OutboxWait = 25 * time.Second
	}
	if c.Tuning.RetryBase == 0 {
		c.Tuning.RetryBase = time.Second
	}
	if c.Tuning.RetryMax == 0 {
		c.Tuning.RetryMax = 10 * time.Minute
	}
	if c.Tuning.RequestTimeout == 0 {
		c.Tuning.RequestTimeout = 30 * time.Second
	}
	if c.Media.MaxFileBytes == 0 {
		c.Media.MaxFileBytes = 10 << 20
	}
	if c.Media.MaxCacheBytes == 0 {
		c.Media.MaxCacheBytes = 128 << 20
	}
	if c.Media.CacheDir == "" {
		c.Media.CacheDir = filepath.Join(filepath.Dir(c.Storage.Path), "media-cache")
	}
	if c.Media.FetchTimeout == 0 {
		c.Media.FetchTimeout = 5 * time.Minute
	}
	if len(c.Media.AllowedMIME) == 0 {
		c.Media.AllowedMIME = []string{"image/jpeg", "image/png", "image/gif", "image/webp", "image/avif"}
	}
	if c.Media.URLTTL == 0 {
		c.Media.URLTTL = 24 * time.Hour
	}
	if c.Tuning.ProfileRefreshTTL == 0 {
		ttl := 6 * time.Hour
		if half := c.Media.URLTTL / 2; half > 0 && half < ttl {
			ttl = half
		}
		c.Tuning.ProfileRefreshTTL = ttl
	}
	if c.Tuning.KnockTTL == 0 {
		c.Tuning.KnockTTL = 7 * 24 * time.Hour
	}
	if c.Tuning.DraftMaxFPS == 0 {
		c.Tuning.DraftMaxFPS = 4
	}
	if c.Tuning.DraftMaxBytes == 0 {
		c.Tuning.DraftMaxBytes = 16 << 10
	}
	setDefaultRate(&c.RateLimit.Submit, 2000, 4000)
	setDefaultRate(&c.RateLimit.Deliver, 2000, 4000)
	setDefaultRate(&c.RateLimit.Backfill, 500, 1000)
	setDefaultRate(&c.RateLimit.Ephemeral, 2000, 4000)
	setDefaultRate(&c.RateLimit.Media, 500, 1000)
	setDefaultRate(&c.RateLimit.Profile, 500, 1000)
	setDefaultRate(&c.RateLimit.UserSubmit, 500, 1000)
	if c.Peering.MaxPending == 0 {
		c.Peering.MaxPending = 100
	}
	if c.Peering.Rate == 0 {
		c.Peering.Rate = 0.1
	}
	if c.Peering.Burst == 0 {
		c.Peering.Burst = 10
	}
	c.Media.ProxyBaseURL = strings.TrimRight(c.Media.ProxyBaseURL, "/")
	c.Media.PublicURL = strings.TrimRight(c.Media.PublicURL, "/")
	c.Server.PublicURL = strings.TrimRight(c.Server.PublicURL, "/")
	c.Site.AdapterURL = strings.TrimRight(c.Site.AdapterURL, "/")
	for i := range c.Peers {
		c.Peers[i].Endpoint = strings.TrimRight(c.Peers[i].Endpoint, "/")
	}
}

func setDefault(field *string, value string) {
	if *field == "" {
		*field = value
	}
}

func setDefaultRate(g *RateLimitGroup, rate float64, burst int) {
	if g.Rate == 0 {
		g.Rate = rate
	}
	if g.Burst == 0 {
		g.Burst = burst
	}
}

// Validate 校验配置的完整性与安全约束，返回汇总后的全部问题。
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if !fedid.ValidDomain(c.Server.Domain) {
		add("server.domain %q 不是合法的小写域名", c.Server.Domain)
	}
	// 收到请求时用 public_url 的 origin 加请求路径还原签名覆盖的 @target-uri，因此 public_url 不能带路径。
	if u, err := url.Parse(c.Server.PublicURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || !isOrigin(u) {
		add("server.public_url %q 必须是不带路径的 http(s) origin", c.Server.PublicURL)
	}
	for name, addr := range map[string]string{"server.listen": c.Server.Listen, "server.local_listen": c.Server.LocalListen} {
		if _, _, err := net.SplitHostPort(addr); err != nil {
			add("%s %q 不是 host:port", name, addr)
		}
	}
	if c.Server.Listen == c.Server.LocalListen {
		add("server.listen 与 server.local_listen 不能相同：本地接口不得与公网协议共用端口")
	}
	if u, err := url.Parse(c.Site.AdapterURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		add("site.adapter_url %q 必须是 http(s) 地址", c.Site.AdapterURL)
	}
	if c.Storage.Path == "" {
		add("storage.path 不能为空")
	}
	if c.Storage.Snapshot.Interval < time.Minute {
		add("storage.snapshot.interval 不能小于 1m")
	}
	if c.Storage.Snapshot.Keep < 1 {
		add("storage.snapshot.keep 至少为 1")
	}
	if c.Keys.File == "" {
		add("keys.file 不能为空")
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		add("log.level %q 只能是 debug、info、warn、error", c.Log.Level)
	}
	if c.Log.Format != "json" && c.Log.Format != "text" {
		add("log.format %q 只能是 json 或 text", c.Log.Format)
	}
	if c.Tuning.OutboxWait < 0 || c.Tuning.OutboxWait > 30*time.Second {
		add("tuning.outbox_wait 必须在 0 到 30s 之间")
	}
	if c.Tuning.RetryBase <= 0 || c.Tuning.RetryMax < c.Tuning.RetryBase {
		add("tuning.retry_base 必须为正且不大于 tuning.retry_max")
	}
	if c.Tuning.RequestTimeout <= 0 {
		add("tuning.request_timeout 必须为正")
	}
	if c.Tuning.ProfileRefreshTTL <= 0 {
		add("tuning.profile_refresh_ttl 必须为正")
	}
	if c.Tuning.KnockTTL <= 0 {
		add("tuning.knock_ttl 必须为正")
	}
	if c.Peering.MaxPending < 0 || c.Peering.Rate < 0 || c.Peering.Burst < 0 {
		add("peering.max_pending、peering.rate 与 peering.burst 必须为正")
	}
	for _, d := range c.Peering.InsecureDomains {
		if !fedid.ValidDomain(d) {
			add("peering.insecure_domains 中的 %q 不是合法域名", d)
		}
	}
	if c.Tuning.DraftMaxFPS <= 0 {
		add("tuning.draft_max_fps 必须为正")
	}
	if c.Tuning.DraftMaxBytes <= 0 {
		add("tuning.draft_max_bytes 必须为正")
	}
	if c.Media.MaxFileBytes <= 0 {
		add("media.max_file_bytes 必须为正")
	}
	if c.Media.MaxCacheBytes < c.Media.MaxFileBytes {
		add("media.max_cache_bytes 不能小于 media.max_file_bytes")
	}
	if c.Media.FetchTimeout <= 0 {
		add("media.fetch_timeout 必须为正")
	}
	if c.Media.URLTTL <= 0 {
		add("media.url_ttl 必须为正")
	}
	if c.Media.ProxyBaseURL != "" {
		if u, err := url.Parse(c.Media.ProxyBaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("media.proxy_base_url %q 必须是 http(s) 地址", c.Media.ProxyBaseURL)
		}
	}
	if c.Media.PublicURL != "" {
		if u, err := url.Parse(c.Media.PublicURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || !isOrigin(u) {
			add("media.public_url %q 必须是不带路径的 http(s) origin", c.Media.PublicURL)
		}
	}
	if c.Media.Listen != "" {
		if _, _, err := net.SplitHostPort(c.Media.Listen); err != nil {
			add("media.listen %q 不是 host:port", c.Media.Listen)
		}
		if c.Media.Listen == c.Server.Listen || c.Media.Listen == c.Server.LocalListen {
			add("media.listen 不能与 server.listen 或 server.local_listen 共用端口")
		}
	}
	if c.Limits.MaxRoomNameBytes < 0 || c.Limits.MaxRoomTopicBytes < 0 || c.Limits.MaxMessageBodyBytes < 0 {
		add("limits 字节上限不能为负数")
	}
	for name, g := range map[string]RateLimitGroup{
		"rate_limit.submit":      c.RateLimit.Submit,
		"rate_limit.deliver":     c.RateLimit.Deliver,
		"rate_limit.backfill":    c.RateLimit.Backfill,
		"rate_limit.ephemeral":   c.RateLimit.Ephemeral,
		"rate_limit.media":       c.RateLimit.Media,
		"rate_limit.profile":     c.RateLimit.Profile,
		"rate_limit.user_submit": c.RateLimit.UserSubmit,
	} {
		if g.Rate <= 0 || g.Burst < 1 {
			add("%s 必须设置正的 rate 与至少为 1 的 burst", name)
		}
	}

	seen := make(map[string]bool, len(c.Peers))
	for i, p := range c.Peers {
		prefix := fmt.Sprintf("peers[%d]", i)
		if !fedid.ValidDomain(p.Domain) {
			add("%s.domain %q 不是合法的小写域名", prefix, p.Domain)
		}
		if p.Domain == c.Server.Domain {
			add("%s.domain 不能是本服务器自己", prefix)
		}
		if seen[p.Domain] {
			add("%s.domain %q 重复", prefix, p.Domain)
		}
		seen[p.Domain] = true
		u, err := url.Parse(p.Endpoint)
		switch {
		case err != nil || u.Host == "" || !isOrigin(u):
			add("%s.endpoint %q 必须是不带路径的 origin", prefix, p.Endpoint)
		case u.Scheme == "http" && !p.AllowInsecureHTTP:
			add("%s.endpoint 使用明文 HTTP，但未设置 allow_insecure_http（ADR-0006）", prefix)
		case u.Scheme != "http" && u.Scheme != "https":
			add("%s.endpoint 必须使用 https（或显式放行的 http）", prefix)
		}
	}
	return errors.Join(errs...)
}

func isOrigin(u *url.URL) bool {
	return u.Path == "" && u.RawQuery == "" && u.Fragment == "" && u.User == nil
}

func (c *Config) loadSecret() error {
	if c.Site.SecretFile != "" {
		raw, err := os.ReadFile(c.Site.SecretFile)
		if err != nil {
			return fmt.Errorf("read site.secret_file: %w", err)
		}
		c.Site.Secret = strings.TrimSpace(string(raw))
	} else {
		c.Site.Secret = strings.TrimSpace(os.Getenv(SecretEnv))
	}
	if len(c.Site.Secret) < minSecretLen {
		return fmt.Errorf("适配接口共享密钥至少 %d 个字符（site.secret_file 或环境变量 %s）", minSecretLen, SecretEnv)
	}
	return nil
}

// Peer 按域名查找白名单对端。
func (c *Config) Peer(domain string) (Peer, bool) {
	for _, p := range c.Peers {
		if p.Domain == domain {
			return p, true
		}
	}
	return Peer{}, false
}

// InsecurePeers 返回所有开启了明文 HTTP 例外的对端域名，用于启动与健康检查告警。
func (c *Config) InsecurePeers() []string {
	var out []string
	for _, p := range c.Peers {
		if p.AllowInsecureHTTP {
			out = append(out, p.Domain)
		}
	}
	return out
}
