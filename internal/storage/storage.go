// Package storage persists runtime metrics and the Web Admin database using
// the same SQLite schema and timestamps as UDP Airband Server 2.0.
package storage

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var schema string

//go:embed migrate_admin.sql
var migrateAdmin string

type Store struct {
	DB *sql.DB
	// Set before calling ConfigureGeo or recording any activity.
	Log func(event string, fields map[string]any)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	geo    geoService

	mu           sync.RWMutex
	heard, dirty map[string]int64
}

func Open(file string) (*Store, error) {
	absolute, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(absolute, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: absolute, RawQuery: "_journal_mode=WAL&_foreign_keys=on&_busy_timeout=5000&_txlock=immediate"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{DB: db, heard: make(map[string]int64), dirty: make(map[string]int64)}
	if err = s.initialize(); err != nil {
		db.Close()
		return nil, fmt.Errorf("opening %s: %w", file, err)
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.wg.Add(1)
	go s.writeLoop()
	return s, nil
}

func (s *Store) initialize() error {
	var result string
	if err := s.DB.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("SQLite integrity check failed: %s", result)
	}
	var version int
	if err := s.DB.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 7 {
		return fmt.Errorf("unsupported newer schema version %d", version)
	}
	if err := transaction(s.DB, func(tx *sql.Tx) error {
		_, err := tx.Exec(schema)
		return err
	}); err != nil {
		return err
	}
	if err := s.upgradeAdmin(); err != nil {
		return err
	}
	rows, err := s.DB.Query("SELECT stream_name,last_heard_at FROM last_heard")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var at int64
		if err = rows.Scan(&name, &at); err != nil {
			return err
		}
		s.heard[name] = at
	}
	return rows.Err()
}

func (s *Store) upgradeAdmin() error {
	var ddl string
	var hasDeleted bool
	if err := s.DB.QueryRow(`SELECT sql, EXISTS(SELECT 1 FROM pragma_table_info('admin_users') WHERE name='deleted_at')
 FROM sqlite_master WHERE type='table' AND name='admin_users'`).Scan(&ddl, &hasDeleted); err != nil {
		return err
	}
	if hasDeleted && !regexp.MustCompile(`(?i)CHECK\s*\(\s*id\s*=\s*1\s*\)`).MatchString(ddl) {
		return nil
	}
	// The singleton schema must be rebuilt without cascading into sessions.
	if _, err := s.DB.Exec("PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	err := transaction(s.DB, func(tx *sql.Tx) error {
		if _, err := tx.Exec(migrateAdmin); err != nil {
			return err
		}
		var violations int
		if err := tx.QueryRow("SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&violations); err != nil {
			return err
		}
		if violations != 0 {
			return errors.New("SQLite admin migration failed foreign key check")
		}
		return nil
	})
	_, restoreErr := s.DB.Exec("PRAGMA foreign_keys=ON")
	return errors.Join(err, restoreErr)
}

func transaction(db *sql.DB, run func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) warn(event string, err error) {
	if err != nil && s.Log != nil {
		s.Log(event, map[string]any{"error": err.Error()})
	}
}

func (s *Store) Close() error {
	// Stop accepting new asynchronous observations before waiting for workers.
	s.geo.mu.Lock()
	s.cancel()
	s.geo.mu.Unlock()
	s.wg.Wait()
	return errors.Join(s.flush(), s.DB.Close())
}

func (s *Store) LastHeard(name string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.heard[name]
}

// Never wait for disk I/O on a receiver goroutine.
func (s *Store) RecordHeard(name string, at int64) {
	s.mu.Lock()
	s.heard[name], s.dirty[name] = at, at
	s.mu.Unlock()
}

func (s *Store) writeLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.warn("last_heard_store_write_failed", s.flush())
		}
	}
}

const putHeard = `INSERT INTO last_heard(stream_name,last_heard_at) VALUES(?,?)
 ON CONFLICT(stream_name) DO UPDATE SET last_heard_at=excluded.last_heard_at`

func (s *Store) flush() error {
	s.mu.Lock()
	pending := s.dirty
	if len(pending) == 0 {
		s.mu.Unlock()
		return nil
	}
	s.dirty = make(map[string]int64)
	s.mu.Unlock()
	err := transaction(s.DB, func(tx *sql.Tx) error {
		for name, at := range pending {
			if _, err := tx.Exec(putHeard, name, at); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.mu.Lock()
		for name := range pending {
			s.dirty[name] = s.heard[name]
		}
		s.mu.Unlock()
	}
	return err
}

type Point struct {
	At    int64 `json:"at"`
	Count int   `json:"count"`
}

const retentionMS = 12 * 60 * 60 * 1000

func (s *Store) RecordUsers(count int) {
	s.warn("user_history_save_failed", s.recordUsers(time.Now().UnixMilli(), count))
}

func (s *Store) recordUsers(at int64, count int) error {
	return transaction(s.DB, func(tx *sql.Tx) error {
		// Replace the current minute's last sample and expire the old window.
		if _, err := tx.Exec(`DELETE FROM user_history WHERE at < ? OR
 (at=(SELECT MAX(at) FROM user_history) AND at/60000=?)`, at-retentionMS, at/60000); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO user_history(at,count) VALUES(?,?) ON CONFLICT(at) DO UPDATE SET count=excluded.count`, at, max(0, count))
		return err
	})
}

func (s *Store) History() []Point {
	history := []Point{}
	rows, err := s.DB.Query("SELECT at,count FROM user_history WHERE at>=? ORDER BY at", time.Now().UnixMilli()-retentionMS)
	if err != nil {
		s.warn("user_history_load_failed", err)
		return history
	}
	defer rows.Close()
	for rows.Next() {
		var p Point
		if err = rows.Scan(&p.At, &p.Count); err != nil {
			s.warn("user_history_load_failed", err)
			break
		}
		history = append(history, p)
	}
	s.warn("user_history_load_failed", rows.Err())
	return history
}
