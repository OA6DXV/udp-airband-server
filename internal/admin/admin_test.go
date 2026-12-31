package admin

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OA6DXV/udp-airband-server/internal/storage"
	altcha "github.com/altcha-org/altcha-lib-go/v2"
)

// A deterministic Node crypto.scryptSync('test-pass',Buffer.alloc(16,42),32,{N:1024}) test fixture.
const fixtureHash = "scrypt$ln=10,r=8,p=1$KioqKioqKioqKioqKioqKg$7ucCIBIjFLWUS1-0YSVKDidc7aTgfE2LCwx2_gg020s"

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func tempDB(t *testing.T) *sql.DB {
	t.Helper()
	st, err := storage.Open(filepath.Join(t.TempDir(), "test.sqlite"))
	must(t, err)
	t.Cleanup(func() { st.Close() })
	return st.DB
}

func TestAccountLifecycle(t *testing.T) {
	db := tempDB(t)
	if !verifyPassword("test-pass", fixtureHash) || verifyPassword("wrong", fixtureHash) {
		t.Fatal("password compatibility")
	}
	if _, err := newPassword("a", "1234"); err == nil {
		t.Fatal("short password accepted")
	}
	must(t, updateUser(db, "created", "test", fixtureHash))
	if err := updateUser(db, "created", "test", fixtureHash); err == nil {
		t.Fatal("duplicate username accepted")
	}
	must(t, Manage(db, []string{"--modifyuser", "TEST", "disable"}))
	must(t, Manage(db, []string{"--modifyuser=test", "enable"}))
	must(t, updateUser(db, "password_changed", "test", fixtureHash))
	must(t, updateUser(db, "deleted", "test", ""))
	if err := updateUser(db, "enabled", "test", ""); err == nil {
		t.Fatal("enabled deleted account")
	}
	must(t, updateUser(db, "created", "test", fixtureHash))
	var n int
	must(t, db.QueryRow("SELECT count(*) FROM admin_user_events").Scan(&n))
	if n != 6 {
		t.Fatalf("events %d", n)
	}
}

func TestSecrets(t *testing.T) {
	o := Options{DataDir: t.TempDir(), Secure: true}
	t.Setenv("ADMIN_AUTH_SECRET", "")
	t.Setenv("ADMIN_ALTCHA_SECRET", "")
	a, b, err := ensureSecrets(o)
	must(t, err)
	info, err := os.Stat(filepath.Join(o.DataDir, "admin-secrets.env"))
	must(t, err)
	if info.Mode().Perm() != 0600 || len(a) < 32 || len(b) < 32 || a == b {
		t.Fatal("invalid generated secrets")
	}
	x, y, err := ensureSecrets(o)
	must(t, err)
	if x != a || y != b {
		t.Fatal("credentials changed after restart")
	}
	t.Setenv("ADMIN_AUTH_SECRET", b)
	if _, err := loadConfig(o); err == nil {
		t.Fatal("equal secrets accepted")
	}
}

func TestAdminFlow(t *testing.T) {
	t.Setenv("ADMIN_ALTCHA_COUNTER_MIN", "1000")
	t.Setenv("ADMIN_ALTCHA_COUNTER_MAX", "1000")
	t.Setenv("ADMIN_ALTCHA_COST", "1000")
	t.Setenv("ADMIN_AUTH_SECRET", "")
	t.Setenv("ADMIN_ALTCHA_SECRET", "")
	db := tempDB(t)
	h, err := New(Options{DB: db, Assets: os.DirFS("../.."), Secure: true, DataDir: t.TempDir(), Log: t.Logf,
		State: func() any { return object{"ok": true} }, Snapshot: func() any { return object{"label": "before"} },
		Replace: func(raw json.RawMessage) (object, int, error) {
			return object{"streams": []int{1}, "sections": []string{}, "changeScope": "label"}, 200, nil
		},
	})
	must(t, err)
	defer h.Close()
	unknown, err := h.lookup("absent")
	must(t, err)
	if unknown.enabled || !strings.HasPrefix(unknown.hash, "scrypt$ln=17,r=8,p=1$") || len(unknown.hash) != len(fixtureHash) {
		t.Fatal("invalid dummy verification parameters")
	}
	if !h.SetupRequired() {
		t.Fatal("missing initial setup")
	}
	must(t, updateUser(db, "created", "radio", fixtureHash))
	if h.SetupRequired() {
		t.Fatal("user not found")
	}
	var cookie *http.Cookie
	var csrf string
	call := func(method, url string, body any, status int) (object, *http.Response) {
		t.Helper()
		b, err := json.Marshal(body)
		must(t, err)
		r := httptest.NewRequest(method, "https://localhost"+url, bytes.NewReader(b))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("Origin", "https://localhost")
		r.Header.Set("X-CSRF-Token", csrf)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s got %d, wanted %d", url, w.Code, status)
		}
		var result object
		if strings.Contains(w.Header().Get("Content-Type"), "json") {
			must(t, json.Unmarshal(w.Body.Bytes(), &result))
		}
		return result, w.Result()
	}
	call("GET", "/api/state", nil, 401)
	call("GET", "/users", nil, 302)
	call("GET", "/altcha-pbkdf2.js", nil, 200)
	status, res := call("GET", "/api/auth/status", nil, 200)
	cookie = res.Cookies()[0]
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("unsafe cookie")
	}
	call("POST", "/api/auth/login", nil, 403)
	csrf = status["loginCsrfToken"].(string)
	login := func(password, answer string, status int) (object, *http.Response) {
		t.Helper()
		return call("POST", "/api/auth/login", credentials{Username: "Radio", Password: password, Altcha: answer}, status)
	}
	for i := 1; i <= 3; i++ {
		body, _ := login("wrong", "", 401)
		if body["challengeRequired"] != (i == 3) {
			t.Fatalf("unexpected challenge at %d", i)
		}
	}
	login("test-pass", "", 403)
	answer := func() string {
		t.Helper()
		body, _ := call("GET", "/api/auth/challenge?username=radio", nil, 200)
		data, err := json.Marshal(body)
		must(t, err)
		var challenge altcha.Challenge
		must(t, json.Unmarshal(data, &challenge))
		solution, err := altcha.SolveChallenge(altcha.SolveChallengeOptions{Challenge: challenge, DeriveKey: altcha.DeriveKeyPBKDF2(), CounterStart: 1000})
		must(t, err)
		if solution == nil {
			t.Fatal("missing challenge solution")
		}
		b, err := json.Marshal(altcha.Payload{Challenge: challenge, Solution: *solution})
		must(t, err)
		return base64.StdEncoding.EncodeToString(b)
	}
	first := answer()
	login("wrong", first, 401)
	login("test-pass", first, 409)
	body, resp := login("test-pass", answer(), 200)
	cookie = resp.Cookies()[0]
	call("GET", "/api/state", nil, 200)
	call("PUT", "/api/streams", object{}, 403)
	csrf = body["csrfToken"].(string)
	changed, _ := call("PUT", "/api/streams", object{}, 200)
	if changed["audit"].(object)["changeCount"] != float64(1) {
		t.Fatal("missing audit")
	}
	var base string
	must(t, db.QueryRow("SELECT base_config_json FROM admin_change_sessions WHERE change_count=1").Scan(&base))
	if base != `{"label":"before"}` {
		t.Fatal("wrong audit snapshot")
	}
	call("POST", "/api/auth/logout", nil, 200)
	call("GET", "/api/state", nil, 401)
}

func TestRateLimitAndExpiry(t *testing.T) {
	db := tempDB(t)
	h := Handler{Options: Options{DB: db}, cfg: authConfig{ttl: 300, idle: 60}}
	now := time.Now().UnixMilli()
	for i := 0; i < 5; i++ {
		_, retry, err := h.rate(now, "login", "one", "client", limits{seconds: 60, addr: 4, account: 10})
		must(t, err)
		if (retry > 0) != (i == 4) {
			t.Fatal("wrong retry")
		}
	}
	must(t, updateUser(db, "created", "one", fixtureHash))
	u, err := h.lookup("one")
	must(t, err)
	must(t, h.startSession(u, "one", "127.0.0.1", "first", now-70000))
	must(t, h.cleanup())
	var reason string
	must(t, db.QueryRow("SELECT end_reason FROM admin_change_sessions").Scan(&reason))
	if reason != "idle_timeout" {
		t.Fatal(reason)
	}
	must(t, h.startSession(u, "one", "127.0.0.1", "second", now))
	must(t, h.startSession(u, "one", "127.0.0.1", "third", now))
	must(t, updateUser(db, "disabled", "one", ""))
	var active int
	must(t, db.QueryRow("SELECT count(*) FROM admin_sessions").Scan(&active))
	if active != 0 {
		t.Fatal("disabled account retained sessions")
	}
}
