package admin

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"time"

	"github.com/OA6DXV/udp-airband-server/internal/storage"
	altcha "github.com/altcha-org/altcha-lib-go/v2"
)

type user struct {
	id                int64
	name, hash        string
	enabled, requires bool
}

type credentials struct{ Username, Password, Altcha string }

func (h *Handler) lookup(name string) (user, error) {
	var u user
	err := h.DB.QueryRow(`SELECT id,username,password_hash,enabled,challenge_required FROM admin_users WHERE username=? COLLATE NOCASE AND deleted_at IS NULL`, name).
		Scan(&u.id, &u.name, &u.hash, &u.enabled, &u.requires)
	if errors.Is(err, sql.ErrNoRows) {
		return user{hash: h.dummyHash}, nil
	}
	return u, err
}

// Rate-limit independently by account and address, atomically recording both.
func (h *Handler) rate(now int64, category, account, ip string, l limits) (attempts, retry int, err error) {
	since := now - int64(l.seconds)*1000
	err = transaction(h.DB, func(tx *sql.Tx) error {
		var ips int
		var oldest sql.NullInt64
		err := tx.QueryRow(`SELECT count(CASE WHEN scope='ip' THEN 1 END),count(CASE WHEN scope='account' THEN 1 END),min(created_at)
   FROM admin_rate_events WHERE category=? AND created_at>=? AND ((scope='ip' AND key_hash=?) OR (scope='account' AND key_hash=?))`,
			category, since, ip, account).Scan(&ips, &attempts, &oldest)
		if err != nil {
			return err
		}
		if ips >= l.addr || attempts >= l.account {
			retry = max(1, int((oldest.Int64-since+999)/1000))
			return nil
		}
		attempts++
		_, err = tx.Exec("INSERT INTO admin_rate_events(category,scope,key_hash,created_at) VALUES(?,'ip',?,?),(?,'account',?,?)", category, ip, now, category, account, now)
		return err
	})
	return
}

func limited(w http.ResponseWriter, seconds int) {
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	respond(w, 429, object{"error": "Too many requests. Try again later.", "code": "rate_limited", "retryAfter": seconds})
}

const loginError = "Invalid username, password, or verification."

func (h *Handler) security(event, account, ip string) {
	if h.Log != nil {
		h.Log("%s account=%s remote=%s", event, account[:12], h.cfg.keyed("log-ip:" + ip)[:12])
	}
}

func (h *Handler) login(w http.ResponseWriter, ctx storage.RequestContext, body credentials) error {
	// Serialize scrypt to bound memory consumption even under parallel logins.
	h.authMu.Lock()
	defer h.authMu.Unlock()
	now := time.Now().UnixMilli()
	name := normalize(body.Username)
	account, ip := h.cfg.keyed("account:"+name), h.cfg.keyed("ip:"+ctx.ClientAddress)
	recent, retry, err := h.rate(now, "login", account, ip, h.cfg.login)
	if err != nil {
		return err
	}
	if retry > 0 {
		limited(w, retry)
		return nil
	}
	u, err := h.lookup(name)
	if err != nil {
		return err
	}
	if h.Secure && (u.requires || recent >= 4) {
		code, err := h.consume(account, body.Altcha, now)
		if err != nil {
			return err
		}
		if code != "" {
			status := 403
			if code == "challenge_unavailable" {
				status = 409
			}
			h.security("admin_login_challenge_rejected", account, ctx.ClientAddress)
			respond(w, status, object{"error": loginError, "challengeRequired": true, "code": code})
			return nil
		}
	}
	if !verifyPassword(body.Password, u.hash) || !u.enabled {
		required := recent >= 3
		if u.id != 0 {
			err = h.DB.QueryRow(`UPDATE admin_users SET failed_attempts=failed_attempts+1,
    challenge_required=CASE WHEN failed_attempts+1>=3 THEN 1 ELSE challenge_required END,
    last_failure_at=?,updated_at=? WHERE id=? RETURNING challenge_required`, now, now, u.id).Scan(&required)
			if err != nil {
				return err
			}
		}
		h.security("admin_login_failed", account, ctx.ClientAddress)
		respond(w, 401, object{"error": loginError, "challengeRequired": h.Secure && required, "code": "invalid_credentials"})
		return nil
	}
	nonce := token(32)
	h.mutationMu.Lock()
	defer h.mutationMu.Unlock()
	if err = h.startSession(u, account, ctx.ClientAddress, nonce, now); err != nil {
		return err
	}
	h.security("admin_login_succeeded", account, ctx.ClientAddress)
	setCookie(w, sessionCookie, nonce, h.cfg.ttl, ctx.Secure)
	respond(w, 200, object{"authenticated": true, "csrfToken": h.cfg.keyed("csrf:" + nonce)})
	return nil
}

// Keep the same canonical SHA-256 fingerprint as the Node implementation,
// including all parameters supplied by the widget, irrespective of key order.
func challengeHash(raw []byte) (string, error) {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", err
	}
	b, err := json.Marshal(object{"parameters": fields["parameters"], "signature": fields["signature"]})
	return digest(string(b)), err
}

func (h *Handler) challenge(w http.ResponseWriter, ctx storage.RequestContext, username string) error {
	now := time.Now()
	name := normalize(username)
	account, ip := h.cfg.keyed("account:"+name), h.cfg.keyed("ip:"+ctx.ClientAddress)
	u, err := h.lookup(name)
	if err != nil {
		return err
	}
	var attempts int
	err = h.DB.QueryRow("SELECT count(*) FROM admin_rate_events WHERE category='login' AND scope='account' AND key_hash=? AND created_at>=?", account, now.UnixMilli()-int64(h.cfg.login.seconds)*1000).Scan(&attempts)
	if err != nil {
		return err
	}
	if !h.Secure || (!u.requires && attempts < 3) {
		respond(w, 409, object{"error": "Verification is not required.", "code": "challenge_not_required"})
		return nil
	}
	_, retry, err := h.rate(now.UnixMilli(), "challenge", account, ip, h.cfg.challenge)
	if err != nil {
		return err
	}
	if retry > 0 {
		limited(w, retry)
		return nil
	}
	id := token(24)
	expires := now.Add(time.Duration(h.cfg.lifetime) * time.Second)
	n, err := rand.Int(rand.Reader, big.NewInt(int64(1+h.cfg.counterMax-h.cfg.counterMin)))
	if err != nil {
		return err
	}
	counter := h.cfg.counterMin + int(n.Int64())
	challenge, err := altcha.CreateChallenge(altcha.CreateChallengeOptions{
		Algorithm: "PBKDF2/SHA-256", Cost: h.cfg.cost, Counter: &counter, Data: object{"account": account, "challengeId": id, "purpose": "login"},
		DeriveKey: altcha.DeriveKeyPBKDF2(), ExpiresAt: &expires, HMACKeySignatureSecret: h.cfg.keySignature, HMACSignatureSecret: h.cfg.altcha,
	})
	if err != nil {
		return err
	}
	raw, err := json.Marshal(challenge)
	if err != nil {
		return err
	}
	hash, err := challengeHash(raw)
	if err != nil {
		return err
	}
	_, err = h.DB.Exec("INSERT INTO admin_altcha_challenges(id,purpose,account_key_hash,challenge_hash,created_at,expires_at) VALUES(?,'login',?,?,?,?)", id, account, hash, now.UnixMilli(), expires.UnixMilli())
	if err != nil {
		return err
	}
	h.security("admin_login_challenge_created", account, ctx.ClientAddress)
	respond(w, 200, challenge)
	return nil
}

func (h *Handler) consume(account, payload string, now int64) (string, error) {
	if payload == "" || len(payload) > 32768 {
		return "challenge_missing", nil
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "challenge_invalid", nil
	}
	var envelope struct {
		Challenge json.RawMessage
		Solution  *altcha.Solution
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Solution == nil {
		return "challenge_invalid", nil
	}
	var challenge altcha.Challenge
	if json.Unmarshal(envelope.Challenge, &challenge) != nil {
		return "challenge_invalid", nil
	}
	data := challenge.Parameters.Data
	id, _ := data["challengeId"].(string)
	if id == "" {
		return "challenge_binding_invalid", nil
	}
	hash, err := challengeHash(envelope.Challenge)
	if err != nil {
		return "challenge_invalid", nil
	}
	// Claim exactly once before checking binding and solution. This also
	// prevents retries with alternate answers across concurrent requests.
	var purpose, bound, expected string
	err = h.DB.QueryRow(`UPDATE admin_altcha_challenges SET consumed_at=? WHERE id=? AND consumed_at IS NULL AND expires_at>=?
  RETURNING purpose,account_key_hash,challenge_hash`, now, id, now).Scan(&purpose, &bound, &expected)
	if errors.Is(err, sql.ErrNoRows) {
		var expired bool
		err = h.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM admin_altcha_challenges WHERE id=? AND consumed_at IS NULL AND expires_at<?)", id, now).Scan(&expired)
		if expired {
			return "challenge_expired", err
		}
		return "challenge_unavailable", err
	}
	if err != nil {
		return "", err
	}
	issued, _ := data["account"].(string)
	if purpose != "login" || data["purpose"] != "login" || !equal(account, bound) || !equal(account, issued) || !equal(expected, hash) {
		return "challenge_binding_invalid", nil
	}
	result, err := altcha.VerifySolution(altcha.VerifySolutionOptions{
		Challenge: challenge, Solution: *envelope.Solution, DeriveKey: altcha.DeriveKeyPBKDF2(),
		HMACKeySignatureSecret: h.cfg.keySignature, HMACSignatureSecret: h.cfg.altcha,
	})
	if result.Expired {
		return "challenge_expired", nil
	}
	if err != nil || !result.Verified {
		return "challenge_invalid", nil
	}
	return "", nil
}
