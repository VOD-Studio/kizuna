package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// 站长的授权页面（ADR-0019）：由边车自己在公网监听上提供，站点不需要为它写界面。
// 没有密码：用本地接口或 CLI 取得一次性链接，打开后浏览器得到会话。
const (
	PathManage        = "/_kizuna/manage/"
	manageLinkTTL     = 15 * time.Minute
	manageSessionTTL  = 30 * 24 * time.Hour
	manageCookie      = "kizuna_manage"
	maxManageLinks    = 32
	maxManageBody     = 64 << 10
	manageAPI         = PathManage + "api/"
	manageContentRule = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// manage/kizuna-card.js 由 make card 从 packages/kizuna 生成，不要手工修改。
//
//go:embed manage
var manageFiles embed.FS

// manage 保存尚未使用的链接，并签发会话。链接只在内存里，重启即作废；会话由共享密钥派生的密钥签名，更换共享密钥会让全部会话失效。
type manage struct {
	key []byte
	now func() time.Time

	mu    sync.Mutex
	links map[string]time.Time
}

func newManage(secret string, now func() time.Time) *manage {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("kizuna manage session v1"))
	return &manage{key: mac.Sum(nil), now: now, links: map[string]time.Time{}}
}

// link 生成一个一次性的登录码；未用的链接过多时丢弃最早到期的。
func (m *manage) link() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	oldest := ""
	for code, exp := range m.links {
		if !now.Before(exp) {
			delete(m.links, code)
		} else if oldest == "" || exp.Before(m.links[oldest]) {
			oldest = code
		}
	}
	if len(m.links) >= maxManageLinks {
		delete(m.links, oldest)
	}
	code := rand.Text()
	m.links[code] = now.Add(manageLinkTTL)
	return code
}

func (m *manage) redeem(code string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	exp, ok := m.links[code]
	delete(m.links, code)
	return ok && m.now().Before(exp)
}

func (m *manage) sign(expires string) string {
	mac := hmac.New(sha256.New, m.key)
	mac.Write([]byte(expires))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (m *manage) session() string {
	expires := strconv.FormatInt(m.now().Add(manageSessionTTL).Unix(), 10)
	return expires + "." + m.sign(expires)
}

func (m *manage) valid(r *http.Request) bool {
	c, err := r.Cookie(manageCookie)
	if err != nil {
		return false
	}
	expires, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(m.sign(expires))) {
		return false
	}
	unix, err := strconv.ParseInt(expires, 10, 64)
	return err == nil && m.now().Unix() < unix
}

// publicRoutes 在服务器间协议之外挂载授权页面。
func (a *App) publicRoutes(s2sRoutes http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", s2sRoutes)
	mux.HandleFunc("GET "+PathManage+"{$}", manageFile("index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET "+PathManage+"manage.js", manageFile("manage.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET "+PathManage+"kizuna-card.js", manageFile("kizuna-card.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET "+PathManage+"manage.css", manageFile("manage.css", "text/css; charset=utf-8"))
	mux.HandleFunc("POST "+manageAPI+"login", a.manageGuard(a.handleManageLogin))
	mux.HandleFunc("GET "+manageAPI+"bots", a.manageGuard(a.manageSession(a.handleListBotGrants)))
	mux.HandleFunc("PUT "+manageAPI+"bots", a.manageGuard(a.manageSession(a.handleSetBotGrant)))
	mux.HandleFunc("POST "+manageAPI+"decide", a.manageGuard(a.manageSession(a.handleDecideBotGrant)))
	mux.HandleFunc("POST "+manageAPI+"calls/decide", a.manageGuard(a.manageSession(a.handleDecideBotCall)))
	return mux
}

func manageFile(name, contentType string) http.HandlerFunc {
	raw, err := manageFiles.ReadFile("manage/" + name)
	if err != nil {
		panic(err) // 内嵌文件缺失只可能是构建错误。
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", contentType)
		h.Set("Content-Security-Policy", manageContentRule)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		_, _ = w.Write(raw)
	}
}

// manageGuard 限制请求体，并只接受页面自己发出的请求：别的网站无法带上自定义请求头，也就无法借用站长的会话。
func (a *App) manageGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("X-Kizuna-Manage") != "1" {
			writeError(w, http.StatusForbidden, protocol.CodePermissionDenied, "requests must come from the manage page", false)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxManageBody)
		next(w, r)
	}
}

func (a *App) manageSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.manage.valid(r) {
			writeError(w, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized, "open a new link from the sidecar to sign in", false)
			return
		}
		next(w, r)
	}
}

func (a *App) handleManageLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !a.manage.redeem(req.Code) {
		writeError(w, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized, "the link has been used or has expired", false)
		return
	}
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // public_url 是明文 HTTP 时（仅联调，ADR-0006）浏览器不会回传 Secure Cookie。
		Name: manageCookie, Value: a.manage.session(), Path: PathManage, MaxAge: int(manageSessionTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: strings.HasPrefix(a.cfg.Server.PublicURL, "https://"),
	})
	a.log.Info("manage page signed in")
	w.WriteHeader(http.StatusNoContent)
}
