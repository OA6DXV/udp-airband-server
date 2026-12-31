package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/OA6DXV/udp-airband-server/internal/storage"
)

type object = map[string]any
type Options struct {
	DB                      *sql.DB
	Assets                  fs.FS
	Version, DataDir        string
	InstanceID              string
	Secure                  bool
	SessionTTL, SessionIdle int
	State                   func() any
	Geo                     func(mode string) any
	Snapshot                func() any
	Replace                 func(json.RawMessage) (map[string]any, int, error)
	Reload                  func() (map[string]any, int, error)
	Restart                 func()
	Log                     func(string, ...any)
}

type Handler struct {
	Options
	trust              *storage.ProxyTrust
	cfg                authConfig
	dummyHash          string
	authMu, mutationMu sync.Mutex
	closeOnce          sync.Once
	stop, done         chan struct{}
}

func New(o Options) (*Handler, error) {
	cfg, err := loadConfig(o)
	if err != nil {
		return nil, err
	}
	proxies := os.Getenv("ADMIN_TRUSTED_PROXIES")
	if proxies == "" {
		proxies = "127.0.0.1,::1"
	}
	trust, err := storage.NewProxyTrust(proxies)
	if err != nil {
		return nil, err
	}
	// Unknown users still pay the full verification cost at login. A random
	// comparison value avoids running a 128 MiB scrypt operation at boot.
	dummy := encodePasswordHash(randomBytes(16), randomBytes(32))
	h := &Handler{Options: o, trust: trust, cfg: cfg, dummyHash: dummy, stop: make(chan struct{}), done: make(chan struct{})}
	if err = h.cleanup(); err != nil {
		return nil, err
	}
	go func() {
		defer close(h.done)
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-ticker.C:
				if err := h.cleanup(); err != nil && h.Log != nil {
					h.Log("webadmin_cleanup_failed error=%v", err)
				}
			}
		}
	}()
	return h, nil
}

func (h *Handler) Close() { h.closeOnce.Do(func() { close(h.stop); <-h.done }) }

func (h *Handler) SetupRequired() bool {
	var present bool
	err := h.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM admin_users WHERE enabled=1 AND deleted_at IS NULL)").Scan(&present)
	return err != nil || !present
}

func headers(w http.ResponseWriter, charts bool) {
	sources := "script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'"
	if charts {
		sources = "script-src 'self' https://www.gstatic.com https://www.google.com; style-src 'self' 'unsafe-inline' https://www.gstatic.com https://www.google.com; img-src 'self' data: https://www.gstatic.com https://www.google.com; connect-src 'self' https://www.gstatic.com https://www.google.com"
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; "+sources+"; worker-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func reject(w http.ResponseWriter) {
	respond(w, 403, object{"error": "Admin request rejected.", "code": "csrf_invalid"})
}

func readBody(w http.ResponseWriter, r *http.Request, size int64, dst any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, size))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		respond(w, 413, object{"error": "Request body is too large."})
		return false
	}
	if err != nil || json.Unmarshal(raw, dst) != nil {
		respond(w, 400, object{"error": "Request body must be valid JSON."})
		return false
	}
	return true
}

var assets = map[string]string{
	"/admin.css": "admin/admin.css", "/admin.js": "admin/admin.js", "/users.js": "admin/users.js",
	"/login.js": "admin/login.js", "/login.css": "admin/login.css", "/favicon.ico": "assets/favicon.ico",
	"/altcha.css": "web/altcha/external/altcha.css", "/altcha.js": "web/altcha/external/altcha.js",
	"/altcha-pbkdf2.js": "web/altcha/workers/pbkdf2.js",
}

func (h *Handler) serveAsset(w http.ResponseWriter, file string) error {
	b, err := fs.ReadFile(h.Assets, file)
	if err != nil {
		return err
	}
	types := map[string]string{".js": "application/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".html": "text/html; charset=utf-8", ".ico": "image/x-icon"}
	if file == "admin/users.html" {
		headers(w, true)
		b = []byte(strings.ReplaceAll(string(b), "__SOFTWARE_VERSION__", h.Version))
	}
	w.Header().Set("Content-Type", types[path.Ext(file)])
	w.Write(b)
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	headers(w, false)
	if err := h.route(w, r); err != nil {
		if h.Log != nil {
			h.Log("webadmin_request_failed method=%s path=%q error=%v", r.Method, r.URL.Path, err)
		}
		respond(w, 500, object{"error": "The admin request could not be completed."})
	}
}

func (h *Handler) route(w http.ResponseWriter, r *http.Request) error {
	p := r.URL.Path
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if file, ok := assets[p]; ok && r.Method == "GET" {
		return h.serveAsset(w, file)
	}
	route := r.Method + " " + p
	ctx := h.trust.Resolve(r)
	csrf := r.Header.Get("X-CSRF-Token")
	origin := r.Header.Get("Origin")
	sameOrigin := origin == "" || strings.EqualFold(origin, ctx.Origin)
	// Hold the mutation lock from session validation through the audit entry.
	// Login replacement and logout cannot orphan a concurrent config change.
	if route == "PUT /api/streams" || route == "POST /api/streams/reload" || route == "POST /api/restart" || route == "POST /api/auth/logout" {
		h.mutationMu.Lock()
		defer h.mutationMu.Unlock()
	}
	s, err := h.authenticate(r)
	if err != nil {
		return err
	}
	switch route {
	case "GET /":
		if s == nil {
			return h.serveAsset(w, "admin/login.html")
		}
		return h.serveAsset(w, "admin/index.html")
	case "GET /users":
		if s == nil {
			w.Header().Set("Location", "/")
			w.WriteHeader(302)
			return nil
		}
		return h.serveAsset(w, "admin/users.html")
	case "GET /api/auth/status":
		if s != nil {
			respond(w, 200, object{"authenticated": true, "csrfToken": s.csrf, "setupRequired": false, "username": s.username})
		} else {
			nonce := token(24)
			setCookie(w, loginCookie, nonce, 600, ctx.Secure)
			respond(w, 200, object{"authenticated": false, "loginCsrfToken": h.cfg.keyed("login-csrf:" + nonce), "setupRequired": h.SetupRequired()})
		}
		return nil
	case "GET /api/auth/challenge", "POST /api/auth/login":
		cookie, err := r.Cookie(loginCookie)
		if !sameOrigin || err != nil || cookie.Value == "" || !equal(csrf, h.cfg.keyed("login-csrf:"+cookie.Value)) {
			reject(w)
			return nil
		}
		if r.Method == "GET" {
			return h.challenge(w, ctx, r.URL.Query().Get("username"))
		}
		var body credentials
		if !readBody(w, r, 40<<10, &body) {
			return nil
		}
		return h.login(w, ctx, body)
	}
	if s == nil {
		respond(w, 401, object{"error": "Authentication required.", "code": "authentication_required"})
		return nil
	}
	if r.Method != "GET" && (!sameOrigin || !equal(csrf, s.csrf)) {
		reject(w)
		return nil
	}
	switch route {
	case "POST /api/auth/logout":
		if err = h.endSession(s.hash, "logout"); err != nil {
			return err
		}
		setCookie(w, sessionCookie, "", -1, ctx.Secure)
		respond(w, 200, object{"ok": true})
	case "GET /api/state":
		respond(w, 200, h.State())
	case "GET /api/users/geo":
		respond(w, 200, h.Geo(r.URL.Query().Get("mode")))
	case "PUT /api/streams", "POST /api/streams/reload":
		return h.streams(w, r, s)
	case "POST /api/restart":
		respond(w, 202, object{"ok": true, "message": "Restart requested.", "serverInstanceId": h.InstanceID})
		time.AfterFunc(150*time.Millisecond, h.Restart)
	default:
		respond(w, 404, object{"error": "Not found."})
	}
	return nil
}

func (h *Handler) streams(w http.ResponseWriter, r *http.Request, s *session) error {
	var base []byte
	var result object
	var err error
	var status int
	if r.Method == "PUT" {
		var body json.RawMessage
		if !readBody(w, r, 64<<10, &body) {
			return nil
		}
		base, err = json.Marshal(h.Snapshot())
		if err != nil {
			return err
		}
		result, status, err = h.Replace(body)
	} else {
		result, status, err = h.Reload()
	}
	if err != nil {
		if status < 400 || status >= 500 {
			return err
		}
		respond(w, status, object{"error": err.Error()})
		return nil
	}
	if r.Method == "PUT" {
		result["audit"], err = h.audit(s, base, result)
		if err != nil {
			return err
		}
	} else {
		n := sliceLength(result["streams"])
		plural := "s"
		if n == 1 {
			plural = ""
		}
		result["message"] = fmt.Sprintf("%d stream%s reloaded from disk.", n, plural)
	}
	respond(w, 200, result)
	return nil
}
