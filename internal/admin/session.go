package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"time"
)

const (
	sessionCookie = "udp_airband_admin_session"
	loginCookie   = "udp_airband_admin_login"
)

type session struct{ hash, csrf, username string }

type statement struct {
	query string
	args  []any
}

func transaction(db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func execute(tx *sql.Tx, statements ...statement) error {
	for _, s := range statements {
		if _, err := tx.Exec(s.query, s.args...); err != nil {
			return err
		}
	}
	return nil
}

func invalidate(tx *sql.Tx, id, now int64, reason string) error {
	return execute(tx,
		statement{"UPDATE admin_change_sessions SET ended_at=?,end_reason=? WHERE admin_id=? AND ended_at IS NULL", []any{now, reason, id}},
		statement{"DELETE FROM admin_sessions WHERE admin_id=?", []any{id}},
	)
}

func (h *Handler) endSession(hash, reason string) error {
	return transaction(h.DB, func(tx *sql.Tx) error {
		return execute(tx,
			statement{"UPDATE admin_change_sessions SET ended_at=?,end_reason=? WHERE token_hash=? AND ended_at IS NULL", []any{time.Now().UnixMilli(), reason, hash}},
			statement{"DELETE FROM admin_sessions WHERE token_hash=?", []any{hash}},
		)
	})
}

func (h *Handler) cleanup() error {
	now := time.Now().UnixMilli()
	idle := now - int64(h.cfg.idle)*1000
	oldest := now - int64(max(h.cfg.login.seconds, h.cfg.challenge.seconds))*1000
	return transaction(h.DB, func(tx *sql.Tx) error {
		return execute(tx,
			statement{`UPDATE admin_change_sessions SET ended_at=?,end_reason=CASE WHEN token_hash IN
    (SELECT token_hash FROM admin_sessions WHERE expires_at<?) THEN 'absolute_timeout' ELSE 'idle_timeout' END
    WHERE ended_at IS NULL AND token_hash IN (SELECT token_hash FROM admin_sessions WHERE expires_at<? OR last_seen_at<? ORDER BY expires_at LIMIT 500)`, []any{now, now, now, idle}},
			statement{"DELETE FROM admin_sessions WHERE rowid IN (SELECT rowid FROM admin_sessions WHERE expires_at<? OR last_seen_at<? ORDER BY expires_at LIMIT 500)", []any{now, idle}},
			statement{"DELETE FROM admin_rate_events WHERE id IN (SELECT id FROM admin_rate_events WHERE created_at<? ORDER BY created_at LIMIT 500)", []any{oldest}},
			statement{"DELETE FROM admin_altcha_challenges WHERE rowid IN (SELECT rowid FROM admin_altcha_challenges WHERE expires_at<? OR consumed_at IS NOT NULL ORDER BY expires_at LIMIT 500)", []any{now}},
		)
	})
}

func setCookie(w http.ResponseWriter, name, value string, maxAge int, secure bool) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, MaxAge: maxAge, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secure, Path: "/"})
}

func (h *Handler) authenticate(r *http.Request) (*session, error) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" || len(cookie.Value) > 128 {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	s := session{hash: digest(cookie.Value), csrf: h.cfg.keyed("csrf:" + cookie.Value)}
	var last, expires int64
	err = h.DB.QueryRow(`SELECT s.last_seen_at,s.expires_at,a.username FROM admin_sessions s JOIN admin_users a ON a.id=s.admin_id
 WHERE s.token_hash=? AND a.enabled=1 AND a.deleted_at IS NULL`, s.hash).Scan(&last, &expires, &s.username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if expires <= now {
		return nil, h.endSession(s.hash, "absolute_timeout")
	}
	if now-last > int64(h.cfg.idle)*1000 {
		return nil, h.endSession(s.hash, "idle_timeout")
	}
	if now-last >= 60000 {
		if _, err = h.DB.Exec("UPDATE admin_sessions SET last_seen_at=? WHERE token_hash=?", now, s.hash); err != nil {
			return nil, err
		}
	}
	return &s, nil
}

func (h *Handler) startSession(u user, account, addr, nonce string, now int64) error {
	hash := digest(nonce)
	return transaction(h.DB, func(tx *sql.Tx) error {
		// A password change or disable command may have completed during scrypt.
		res, err := tx.Exec(`UPDATE admin_users SET failed_attempts=0, challenge_required=0,last_failure_at=NULL,last_login_at=?,updated_at=?
   WHERE id=? AND enabled=1 AND password_hash=? AND deleted_at IS NULL`, now, now, u.id, u.hash)
		if err != nil {
			return err
		}
		if rows, _ := res.RowsAffected(); rows != 1 {
			return errors.New("account changed during login")
		}
		if err = invalidate(tx, u.id, now, "replaced"); err != nil {
			return err
		}
		return execute(tx,
			statement{"INSERT INTO admin_sessions (token_hash,admin_id,created_at,last_seen_at,expires_at) VALUES(?,?,?,?,?)", []any{hash, u.id, now, now, now + int64(h.cfg.ttl)*1000}},
			statement{"INSERT INTO admin_change_sessions (token_hash,admin_id,username,client_ip,started_at) VALUES(?,?,?,?,?)", []any{hash, u.id, u.name, addr, now}},
			statement{"DELETE FROM admin_rate_events WHERE category='login' AND scope='account' AND key_hash=?", []any{account}},
		)
	})
}

func sliceLength(v any) int {
	val := reflect.ValueOf(v)
	if val.Kind() != reflect.Slice && val.Kind() != reflect.Array {
		return 0
	}
	return val.Len()
}

func (h *Handler) audit(s *session, base []byte, result map[string]any) (map[string]any, error) {
	now := time.Now().UnixMilli()
	scope, _ := result["changeScope"].(string)
	if scope == "" {
		scope = "unknown"
	}
	detail, _ := json.Marshal(object{"changeScope": scope, "streamCount": sliceLength(result["streams"]), "sectionCount": sliceLength(result["sections"])})
	var id, count int64
	err := transaction(h.DB, func(tx *sql.Tx) error {
		err := tx.QueryRow(`UPDATE admin_change_sessions SET change_count=change_count+1,first_change_at=COALESCE(first_change_at,?),
   last_change_at=?,base_config_json=COALESCE(base_config_json,?) WHERE token_hash=? AND ended_at IS NULL RETURNING id,change_count`, now, now, string(base), s.hash).Scan(&id, &count)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO admin_change_events(change_session_id,created_at,action,details_json) VALUES(?,?,'streams_updated',?)", id, now, string(detail))
		return err
	})
	return map[string]any{"changeCount": count, "sessionId": id}, err
}
