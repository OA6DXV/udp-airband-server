package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	must(t, err)
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestSQLiteRuntime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state?mode=rwc", "localdb.sqlite")
	s, err := Open(path)
	must(t, err)
	at := time.Now().Truncate(time.Minute).UnixMilli()
	for _, p := range []Point{{at - retentionMS - 1000, 4}, {at - 60000, 1}, {at, 12}, {at + 5, 0}} {
		must(t, s.recordUsers(p.At, p.Count))
	}
	if got := s.History(); !reflect.DeepEqual(got, []Point{{at - 60000, 1}, {at + 5, 0}}) {
		t.Fatalf("history: %+v", got)
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("twr-%d", i)
			for n := int64(1); n <= 100; n++ {
				s.RecordHeard(name, n)
			}
		}()
	}
	wg.Wait()
	must(t, s.Close())
	s = testStore(t, path)
	for i := 0; i < 10; i++ {
		if got := s.LastHeard(fmt.Sprintf("twr-%d", i)); got != 100 {
			t.Fatalf("last heard: %v", got)
		}
	}
	for pragma, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "user_version": "7", "integrity_check": "ok"} {
		var got string
		must(t, s.DB.QueryRow("PRAGMA "+pragma).Scan(&got))
		if got != want {
			t.Errorf("%s=%s", pragma, got)
		}
	}
}

func TestSingletonUpgrade(t *testing.T) {
	file := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open("sqlite3", file)
	must(t, err)
	_, err = db.Exec(`CREATE TABLE admin_users (
 id INTEGER PRIMARY KEY CHECK(id = 1),username TEXT,password_hash TEXT,enabled INTEGER,
 failed_attempts INTEGER, challenge_required INTEGER,last_failure_at INTEGER,last_login_at INTEGER,
 created_at INTEGER,updated_at INTEGER);
 INSERT INTO admin_users VALUES(1,'old','hash',1,0,0,NULL,NULL,10,11);
 CREATE TABLE admin_sessions (
 token_hash TEXT PRIMARY KEY,admin_id INTEGER NOT NULL REFERENCES admin_users(id) ON DELETE CASCADE,
 created_at INTEGER NOT NULL,last_seen_at INTEGER NOT NULL,expires_at INTEGER NOT NULL);
 INSERT INTO admin_sessions VALUES('session',1,10,11,12);`)
	must(t, err)
	must(t, db.Close())
	s := testStore(t, file)
	_, err = s.DB.Exec(`INSERT INTO admin_users(username,password_hash,created_at,updated_at) VALUES('new','hash',13,14)`)
	must(t, err)
	var username string
	must(t, s.DB.QueryRow("SELECT username FROM admin_users u JOIN admin_sessions s ON u.id=s.admin_id WHERE token_hash='session'").Scan(&username))
	if username != "old" {
		t.Fatal("migration dropped session")
	}
}

func TestLegacyMergeAndBackup(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.sqlite")
	files := map[string]string{
		"user-history.json": `[{"at":12,"count":3},{"at":12,"count":1},{"at":13,"count":0}]`,
		"last-heard.json":   `{"alpha":300,"bad":0,"beta":"200"}`,
		"geo-cache.json":    `{"8.8.8.0":{"countryCode":"pe","country":"Peru","city":"Cusco","source":"ipwhois","lookedUpAt":500}}`,
	}
	for f, value := range files {
		must(t, os.WriteFile(filepath.Join(dir, f), []byte(value), 0600))
	}
	info, err := InspectLegacy(dir, file)
	must(t, err)
	if info.Action != "migrate" || info.Reason != "sqlite_missing" {
		t.Errorf("inspection: %+v", info)
	}
	s, err := Open(file)
	must(t, err)
	s.RecordHeard("beta", 400)
	_, err = s.DB.Exec(putGeo, "8.8.8.0", "PE", "Peru", "Lima", 600, "ipwhois")
	must(t, err)
	must(t, s.Close())
	result, err := Migrate(dir, file)
	must(t, err)
	if result.GeoCache != 1 || result.LastHeard != 2 || result.UserHistory != 2 {
		t.Fatalf("result: %+v", result)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(result.BackupDir, name))
		must(t, err)
		if string(got) != want {
			t.Errorf("backup mismatch for %s", name)
		}
	}
	info, err = InspectLegacy(dir, file)
	must(t, err)
	if info.Action != "none" {
		t.Fatalf("files left: %+v", info)
	}
	s = testStore(t, file)
	if s.LastHeard("alpha") != 300 || s.LastHeard("beta") != 400 {
		t.Error("last heard merge")
	}
	var peak int
	must(t, s.DB.QueryRow("SELECT count FROM user_history WHERE at=12").Scan(&peak))
	if peak != 3 {
		t.Error("lost history count")
	}
	data, err := json.Marshal(s.GeoStats("history", nil))
	must(t, err)
	if !strings.Contains(string(data), "Lima") {
		t.Fatal("lost newest geo record")
	}
}

func TestInvalidLegacyDoesNotModifyDatabase(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "runtime.sqlite")
	source := filepath.Join(dir, "last-heard.json")
	must(t, os.WriteFile(source, []byte("[]"), 0600))
	if _, err := Migrate(dir, file); err == nil {
		t.Fatal("invalid JSON unexpectedly migrated")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("database created")
	}
	if _, err := os.Stat(source); err != nil {
		t.Error("original removed")
	}
}

func TestLayoutExport(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "streams.json")
	original := []byte(`{"version":"preserved","streams":[{"name":"third"},{"name":"first","extra":200},{"name":"second"}]}`)
	must(t, os.WriteFile(file, original, 0600))
	dbFile := filepath.Join(dir, "legacy.sqlite")
	db, err := sql.Open("sqlite3", dbFile)
	must(t, err)
	_, err = db.Exec(`CREATE TABLE stream_layout(stream_name TEXT,section_id TEXT,sort_order INT);
 CREATE TABLE stream_sections(id TEXT,name TEXT,sort_order INT);
 INSERT INTO stream_sections VALUES('sec2','Lima Feeder',2),('sec1','CuscoFeeder',1);
 INSERT INTO stream_layout VALUES('second','sec2',2),('first','sec1',1),('removed','sec1',3);`)
	must(t, err)
	must(t, db.Close())
	validate := func(data []byte) error {
		var got struct {
			Version  string
			Sections []legacySection
			Streams  []struct {
				Name, SectionID string
				Extra           int
			}
		}
		must(t, json.Unmarshal(data, &got))
		if got.Version != "preserved" || got.Sections[0].ID != "cusco" || got.Streams[0].SectionID != "cusco" || got.Streams[0].Extra != 200 || got.Streams[1].SectionID != "lima" || got.Streams[2].Name != "third" {
			t.Errorf("export: %+v", got)
		}
		return nil
	}
	result, err := ExportLayout(file, dbFile, validate)
	must(t, err)
	backup, err := os.ReadFile(result.BackupPath)
	must(t, err)
	if string(backup) != string(original) || result.Streams != 3 || result.Sections != 2 {
		t.Fatal("backup or count mismatch")
	}
	if _, err := ExportLayout(file, dbFile, validate); err == nil {
		t.Fatal("replaced existing sections")
	}
}
