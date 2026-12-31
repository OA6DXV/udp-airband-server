package storage

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Old stream layout tables are consulted only by the explicit export tool.
type LayoutExport struct {
	BackupPath string `json:"backupPath"`
	Sections   int    `json:"sections"`
	Streams    int    `json:"streams"`
}

type legacySection struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type streamEntry = map[string]json.RawMessage

func ExportLayout(configFile, dbFile string, validate func([]byte) error) (LayoutExport, error) {
	var result LayoutExport
	original, err := os.ReadFile(configFile)
	if err != nil {
		return result, err
	}
	var config map[string]json.RawMessage
	if err = json.Unmarshal(original, &config); err != nil {
		return result, err
	}
	if _, ok := config["sections"]; ok {
		return result, errors.New("this file already defines sections; export refused")
	}
	var streams []streamEntry
	if err = json.Unmarshal(config["streams"], &streams); err != nil {
		return result, err
	}
	sections, ordered, err := legacyLayout(dbFile, streams)
	if err != nil {
		return result, err
	}
	if config["sections"], err = json.Marshal(sections); err != nil {
		return result, err
	}
	if config["streams"], err = json.Marshal(ordered); err != nil {
		return result, err
	}
	output, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return result, err
	}
	output = append(output, '\n')
	if err = validate(output); err != nil {
		return result, err
	}

	checkOriginal := func() error {
		actual, err := os.ReadFile(configFile)
		if err != nil {
			return err
		}
		if !bytes.Equal(original, actual) {
			return errors.New("configuration changed during export; retry")
		}
		return nil
	}
	if err = checkOriginal(); err != nil {
		return result, err
	}
	backupPath := fmt.Sprintf("%s.before-layout-export-%d", configFile, time.Now().UnixMilli())
	backup, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return result, err
	}
	if err = writeLayout(backup, original); err != nil {
		return result, err
	}
	temp, err := os.CreateTemp(filepath.Dir(configFile), filepath.Base(configFile)+".layout-export-*.tmp")
	if err != nil {
		return result, err
	}
	defer os.Remove(temp.Name())
	if err = writeLayout(temp, output); err != nil {
		return result, err
	}
	if err = checkOriginal(); err != nil {
		return result, err
	}
	if err = os.Rename(temp.Name(), configFile); err != nil {
		return result, err
	}
	return LayoutExport{backupPath, len(sections), len(ordered)}, nil
}

func writeLayout(file *os.File, data []byte) error {
	_, err := file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

func legacyLayout(file string, streams []streamEntry) ([]legacySection, []streamEntry, error) {
	absolute, err := filepath.Abs(file)
	if err != nil {
		return nil, nil, err
	}
	uri := url.URL{Scheme: "file", Path: absolute, RawQuery: "mode=ro&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var tables int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('stream_sections','stream_layout')`).Scan(&tables); err != nil {
		return nil, nil, err
	}
	if tables != 2 {
		return nil, nil, errors.New("no legacy stream layout found, no export is required")
	}
	sections, ids, err := legacySections(tx)
	if err != nil {
		return nil, nil, err
	}
	byName := make(map[string]int)
	for i, stream := range streams {
		var name string
		if err = json.Unmarshal(stream["name"], &name); err != nil {
			return nil, nil, err
		}
		if _, exists := byName[name]; exists {
			return nil, nil, fmt.Errorf("duplicate stream name %q", name)
		}
		byName[name] = i
	}
	rows, err := tx.Query("SELECT stream_name,section_id FROM stream_layout ORDER BY sort_order,stream_name COLLATE NOCASE")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	ordered := make([]streamEntry, 0, len(streams))
	for rows.Next() {
		var name string
		var section sql.NullString
		if err = rows.Scan(&name, &section); err != nil {
			return nil, nil, err
		}
		i, ok := byName[name]
		if !ok {
			continue
		}
		if id, exists := ids[section.String]; exists {
			streams[i]["sectionId"], err = json.Marshal(id)
			if err != nil {
				return nil, nil, err
			}
		}
		ordered = append(ordered, streams[i])
		delete(byName, name)
		streams[i] = nil
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	for _, entry := range streams {
		if entry != nil {
			ordered = append(ordered, entry)
		}
	}
	return sections, ordered, tx.Commit()
}

func legacySections(tx *sql.Tx) ([]legacySection, map[string]string, error) {
	rows, err := tx.Query("SELECT id,name FROM stream_sections ORDER BY sort_order,name COLLATE NOCASE")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	sections := []legacySection{}
	used, ids := map[string]bool{}, map[string]string{}
	nonID := regexp.MustCompile(`[^a-z0-9_-]+`)
	for rows.Next() {
		var old, name string
		if err = rows.Scan(&old, &name); err != nil {
			return nil, nil, err
		}
		normalized := strings.TrimSuffix(strings.ToLower(name), "feeder")
		id := strings.Trim(nonID.ReplaceAllString(normalized, "-"), "-")
		id = id[:min(len(id), 80)]
		if id == "" || used[id] {
			id = old
		}
		if used[id] {
			return nil, nil, errors.New("section ID collision during export")
		}
		used[id], ids[old] = true, id
		sections = append(sections, legacySection{id, name})
	}
	return sections, ids, rows.Err()
}
