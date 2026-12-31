package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Inspection struct {
	Action, Reason, NewestJSON, NewestSQLite string
	Files                                    []string
}

func InspectLegacy(dataDir, file string) (Inspection, error) {
	result := Inspection{Action: "none"}
	var jsonTime, sqliteTime time.Time
	for _, name := range []string{"geo-cache.json", "last-heard.json", "user-history.json"} {
		path := filepath.Join(dataDir, name)
		stat, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return result, err
		}
		if !stat.Mode().IsRegular() {
			return result, fmt.Errorf("legacy JSON is not a regular file: %s", path)
		}
		result.Files = append(result.Files, path)
		if !stat.ModTime().Before(jsonTime) {
			result.NewestJSON, jsonTime = path, stat.ModTime()
		}
	}
	if len(result.Files) == 0 {
		return result, nil
	}
	for _, path := range []string{file, file + "-wal", file + "-shm"} {
		stat, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return result, err
		}
		if !stat.ModTime().Before(sqliteTime) {
			result.NewestSQLite, sqliteTime = path, stat.ModTime()
		}
	}
	switch {
	case result.NewestSQLite == "":
		result.Action, result.Reason = "migrate", "sqlite_missing"
	case jsonTime.After(sqliteTime):
		result.Action, result.Reason = "migrate", "json_newer_than_sqlite"
	default:
		result.Action, result.Reason = "archive", "sqlite_current"
	}
	return result, nil
}

// Archive moves only the inspected files, rolling back partial moves if a
// rename fails. Never overwrite a backup made in the same millisecond.
func Archive(dataDir string, files []string) (string, error) {
	parent := filepath.Join(dataDir, "legacy-json-backups")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Format("2006-01-02T15-04-05.000Z")
	dir := filepath.Join(parent, strings.ReplaceAll(stamp, ".", "-"))
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	for i, path := range files {
		if err := os.Rename(path, filepath.Join(dir, filepath.Base(path))); err != nil {
			for _, prev := range files[:i] {
				err = errors.Join(err, os.Rename(filepath.Join(dir, filepath.Base(prev)), prev))
			}
			return "", errors.Join(err, os.Remove(dir))
		}
	}
	return dir, nil
}

type Migration struct {
	BackupDir                        string
	UserHistory, LastHeard, GeoCache int
}

type legacyData struct {
	history []Point
	heard   map[string]int64
	geo     map[string]geoRecord
}

func legacyNumber(value any) (int64, bool) {
	var n float64
	switch v := value.(type) {
	case float64:
		n = v
	case string:
		var err error
		n, err = strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if math.IsNaN(n) || n >= math.MaxInt64 || n < math.MinInt64 {
		return 0, false
	}
	return int64(math.Floor(n)), true
}

func legacyString(value any) string {
	v, _ := value.(string)
	return strings.TrimSpace(v)
}

func readLegacy(files []string) (legacyData, error) {
	records := legacyData{heard: map[string]int64{}, geo: map[string]geoRecord{}}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			return records, err
		}
		var input any
		if err = json.Unmarshal(content, &input); err != nil {
			return records, fmt.Errorf("%s: %w", file, err)
		}
		if filepath.Base(file) == "user-history.json" {
			history, ok := input.([]any)
			if !ok {
				return records, fmt.Errorf("invalid user history JSON: %s", file)
			}
			for _, item := range history {
				p, _ := item.(map[string]any)
				at, a := legacyNumber(p["at"])
				count, c := legacyNumber(p["count"])
				if a && c {
					records.history = append(records.history, Point{at, int(max(0, count))})
				}
			}
			continue
		}
		entries, ok := input.(map[string]any)
		if !ok {
			return records, fmt.Errorf("invalid legacy JSON object: %s", file)
		}
		for key, item := range entries {
			if filepath.Base(file) == "last-heard.json" {
				if at, ok := legacyNumber(item); ok && at > 0 && key != "" {
					records.heard[key] = at
				}
				continue
			}
			entry, _ := item.(map[string]any)
			ip := legacyString(entry["anonymizedIp"])
			if ip == "" {
				ip = key
			}
			r := geoRecord{
				IP: SafeAddress(ip), Country: legacyString(entry["country"]), City: legacyString(entry["city"]),
				Code: strings.ToUpper(legacyString(entry["countryCode"])), Source: legacyString(entry["source"]),
			}
			r.At, _ = legacyNumber(entry["lookedUpAt"])
			if r.IP == "" || r.At <= 0 || r.Country == "" || r.City == "" || r.Source == "" {
				continue
			}
			if r.Country == "Local IP" || r.City == "Local IP" || r.Source == "local" {
				r.Code = ""
			}
			if r.At >= records.geo[r.IP].At {
				records.geo[r.IP] = r
			}
		}
	}
	return records, nil
}

func Migrate(dataDir, file string) (Migration, error) {
	var result Migration
	inspection, err := InspectLegacy(dataDir, file)
	if err != nil {
		return result, err
	}
	if len(inspection.Files) == 0 {
		return result, fmt.Errorf("no legacy JSON storage files were found in %s", dataDir)
	}
	source, err := readLegacy(inspection.Files)
	if err != nil {
		return result, err
	}
	s, err := Open(file)
	if err != nil {
		return result, err
	}
	err = transaction(s.DB, func(tx *sql.Tx) error {
		for _, p := range source.history {
			if _, err := tx.Exec(`INSERT INTO user_history(at,count) VALUES(?,?) ON CONFLICT(at) DO UPDATE SET count=max(user_history.count,excluded.count)`, p.At, p.Count); err != nil {
				return err
			}
		}
		for name, at := range source.heard {
			if _, err := tx.Exec(putHeard+" WHERE excluded.last_heard_at>last_heard.last_heard_at", name, at); err != nil {
				return err
			}
		}
		for _, r := range source.geo {
			if _, err := tx.Exec(putGeo, r.IP, r.Code, r.Country, r.City, r.At, r.Source); err != nil {
				return err
			}
		}
		return tx.QueryRow(`SELECT (SELECT COUNT(*) FROM user_history),(SELECT COUNT(*) FROM last_heard),(SELECT COUNT(*) FROM geo_cache)`).Scan(&result.UserHistory, &result.LastHeard, &result.GeoCache)
	})
	if err = errors.Join(err, s.Close()); err != nil {
		return result, err
	}
	result.BackupDir, err = Archive(dataDir, inspection.Files)
	return result, err
}
