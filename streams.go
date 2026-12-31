package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/OA6DXV/udp-airband-server/internal/audio"
	"github.com/OA6DXV/udp-airband-server/internal/config"
	"github.com/OA6DXV/udp-airband-server/internal/storage"
)

type object = map[string]any
type section struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type descriptor struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Host      string `json:"udpHost"`
	SectionID string `json:"sectionId,omitempty"`
	Port      int    `json:"udpPort"`
	Rate      int    `json:"sampleRate"`
	Channels  int    `json:"channels"`
}
type catalog struct {
	Sections []section    `json:"sections"`
	Streams  []descriptor `json:"streams"`
}

var validName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]*$")

func parseCatalog(data []byte, host string) (catalog, error) {
	var raw struct {
		Sections json.RawMessage              `json:"sections"`
		Streams  []map[string]json.RawMessage `json:"streams"`
	}
	c := catalog{Sections: []section{}}
	if err := json.Unmarshal(data, &raw); err != nil {
		return c, err
	}
	if raw.Sections != nil && (json.Unmarshal(raw.Sections, &c.Sections) != nil || c.Sections == nil) {
		return c, errors.New("Sections must be an array.")
	}
	if len(raw.Streams) == 0 {
		return c, errors.New("expected a non-empty streams array")
	}
	groups := map[string][]descriptor{"": nil}
	titles := map[string]bool{}
	for i := range c.Sections {
		sec := &c.Sections[i]
		sec.ID = strings.TrimSpace(sec.ID)
		sec.Name = strings.TrimSpace(sec.Name)
		if !validName.MatchString(sec.ID) || len(sec.ID) > 80 {
			return c, errors.New("Each section needs a valid ID.")
		}
		if sec.Name == "" || len(utf16.Encode([]rune(sec.Name))) > 80 {
			return c, errors.New("Section names must contain 1 to 80 characters.")
		}
		if _, exists := groups[sec.ID]; exists {
			return c, fmt.Errorf("Duplicate section ID %q.", sec.ID)
		}
		if titles[strings.ToLower(sec.Name)] {
			return c, fmt.Errorf("Duplicate section name %q.", sec.Name)
		}
		titles[strings.ToLower(sec.Name)] = true
		groups[sec.ID] = nil
	}
	names, inputs := map[string]bool{}, map[string]bool{}
	for _, entry := range raw.Streams {
		// The previous admin also accepted numeric fields supplied as strings.
		for _, k := range []string{"udpPort", "sampleRate", "channels"} {
			if b := entry[k]; len(b) > 0 && b[0] == '"' {
				var v json.Number
				if err := json.Unmarshal(b, &v); err != nil {
					return c, err
				}
				entry[k] = json.RawMessage(v)
			}
		}
		var d descriptor
		b, err := json.Marshal(entry)
		if err != nil {
			return c, err
		}
		if err = json.Unmarshal(b, &d); err != nil {
			return c, err
		}
		d.Name = strings.TrimSpace(d.Name)
		d.Label = strings.TrimSpace(d.Label)
		d.SectionID = strings.TrimSpace(d.SectionID)
		if d.Label == "" {
			d.Label = d.Name
		}
		if d.Host == "" {
			d.Host = host
		}
		input := fmt.Sprintf("%s:%d", d.Host, d.Port)
		switch {
		case !validName.MatchString(d.Name) || d.Name == "multi":
			return c, fmt.Errorf("Invalid stream name %q", d.Name)
		case names[d.Name]:
			return c, fmt.Errorf("Duplicate stream name %q", d.Name)
		case inputs[input]:
			return c, fmt.Errorf("Duplicate UDP input %s", input)
		case d.Port < 1 || d.Port > 65535:
			return c, fmt.Errorf("Stream %q has invalid udpPort", d.Name)
		case d.Rate < 1000 || d.Rate > 96000:
			return c, fmt.Errorf("Stream %q sampleRate must be an integer from 1000 to 96000 Hz", d.Name)
		case d.Channels != 1 && d.Channels != 2:
			return c, fmt.Errorf("Stream %q channels must be 1 or 2", d.Name)
		}
		if _, exists := groups[d.SectionID]; !exists {
			return c, fmt.Errorf("Unknown section ID %q.", d.SectionID)
		}
		groups[d.SectionID] = append(groups[d.SectionID], d)
		names[d.Name], inputs[input] = true, true
	}
	for _, sec := range c.Sections {
		c.Streams = append(c.Streams, groups[sec.ID]...)
	}
	c.Streams = append(c.Streams, groups[""]...)
	return c, nil
}

func (d descriptor) public() object {
	return object{"name": d.Name, "label": d.Label, "sampleRate": d.Rate, "channels": d.Channels, "sectionId": d.SectionID}
}
func (d descriptor) sameTransport(other descriptor) bool {
	d.Label, d.SectionID = other.Label, other.SectionID
	return d == other
}
func (d descriptor) mode() string {
	if d.Channels == 1 {
		return "mono"
	}
	return "stereo"
}

type stream struct {
	descriptor
	input   *audio.Receiver
	enabled atomic.Bool
	// Packet callbacks must never wait for the catalog lock during a port swap.
	metrics        sync.Mutex
	last, received int64
	peak           float32
	clients        map[*peer]bool
	listeners      map[string]*listener
}

type server struct {
	cfg       config.Config
	db        *storage.Store
	started   time.Time
	id        string
	mu        sync.Mutex
	closing   bool
	wg        sync.WaitGroup
	streams   []*stream
	sections  []section
	names     map[string]*stream
	status    map[*peer]bool
	visitors  map[string]*visitor
	lastStats time.Time
}

func newServer(c config.Config, db *storage.Store) (*server, error) {
	b, err := os.ReadFile(c.Streams)
	if os.IsNotExist(err) {
		logf("warn", "streams_config_missing path=%q fallback=/test", c.Streams)
		b = []byte(`{"streams":[{"name":"test","label":"Testing UDP Input","udpPort":8690,"sampleRate":8000,"channels":1}]}`)
	} else if err != nil {
		return nil, err
	}
	layout, err := parseCatalog(b, c.UDPHost)
	if err != nil {
		return nil, err
	}
	s := &server{cfg: c, db: db, started: time.Now(), lastStats: time.Now(), id: randomID(), names: map[string]*stream{}, status: map[*peer]bool{}, visitors: map[string]*visitor{}}
	if _, _, err = s.apply(layout, false); err != nil {
		return nil, err
	}
	db.RecordUsers(0)
	return s, nil
}
func (s *server) listen(d descriptor) (*stream, error) {
	t := &stream{descriptor: d, clients: map[*peer]bool{}, listeners: map[string]*listener{}, last: s.db.LastHeard(d.Name)}
	r, err := audio.Listen(d.Host, d.Port, d.Rate, d.Channels, func(_ int, peak float32) {
		if !t.enabled.Load() {
			return
		}
		now := time.Now().UnixMilli()
		t.metrics.Lock()
		t.last, t.received = now, now
		t.peak = max(t.peak*.75, peak)
		t.metrics.Unlock()
		s.db.RecordHeard(d.Name, now)
	})
	if err != nil {
		return nil, fmt.Errorf("UDP error on %s: %w", d.Name, err)
	}
	r.SetLogger(func(level, event string, fields object) { fields["stream"] = d.Name; logFields(level, event, fields) })
	t.input = r
	return t, nil
}
func (s *server) replace(data json.RawMessage) (object, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update(data)
}
func (s *server) reload() (object, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := os.ReadFile(s.cfg.Streams)
	if os.IsNotExist(err) {
		return nil, 404, err
	}
	if err != nil {
		return nil, 400, err
	}
	return s.update(b)
}
func (s *server) update(data []byte) (object, int, error) {
	if s.closing {
		return nil, 503, errors.New("server stopping")
	}
	layout, err := parseCatalog(data, s.cfg.UDPHost)
	if err != nil {
		return nil, 400, err
	}
	return s.apply(layout, true)
}

// Stage replacement inputs before publishing the new catalog. Only relinquish
// old ports needed by the new inputs. Rebind them on any failure, keeping
// their original subscriptions, encoders and control sockets.
func (s *server) apply(layout catalog, save bool) (object, int, error) {
	next := make([]*stream, len(layout.Streams))
	retained := map[*stream]bool{}
	ports := map[int]bool{}
	scope := "none"
	if len(next) != len(s.streams) {
		scope = "structural"
	}
	changed := !slices.Equal(layout.Sections, s.sections)
	for i, d := range layout.Streams {
		t := s.names[d.Name]
		if t == nil || !t.sameTransport(d) {
			ports[d.Port] = true
			scope = "structural"
			continue
		}
		if d.Label != t.Label && scope == "none" {
			scope = "label"
		}
		if i >= len(s.streams) || s.streams[i] != t || t.SectionID != d.SectionID {
			changed = true
		}
		retained[t] = true
		next[i] = t
	}
	var released, created []*stream
	for _, t := range s.streams {
		if !retained[t] && ports[t.Port] {
			t.input.Close()
			released = append(released, t)
		}
	}
	rollback := func(code int, cause error) (object, int, error) {
		for _, t := range created {
			t.input.Shutdown()
		}
		for _, t := range released {
			if err := t.input.Rebind(); err != nil {
				cause = errors.Join(cause, fmt.Errorf("restore %s: %w", t.Name, err))
				code = 500
			}
		}
		return nil, code, cause
	}
	for i, t := range next {
		if t != nil {
			continue
		}
		fresh, err := s.listen(layout.Streams[i])
		if err != nil {
			return rollback(409, err)
		}
		next[i] = fresh
		created = append(created, fresh)
	}
	if save {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		if err := enc.Encode(layout); err != nil {
			return rollback(500, err)
		}
		if err := config.Save(s.cfg.Streams, b.Bytes()); err != nil {
			return rollback(500, err)
		}
	}
	if save && (scope == "structural" || changed) {
		entries := make([]object, len(next))
		for i, d := range layout.Streams {
			entries[i] = d.public()
		}
		event := object{"type": "streamCatalogChanged", "streams": entries, "sections": layout.Sections}
		for p := range s.status {
			p.json(event)
		}
		for _, t := range s.streams {
			for p := range t.clients {
				if p.monitor {
					p.json(event)
				}
			}
		}
	}
	byName := make(map[string]*stream, len(next))
	for i, t := range next {
		d := layout.Streams[i]
		if d != t.descriptor {
			t.descriptor = d
			for p := range t.clients {
				if p.mode == "control" {
					p.json(object{"type": "streamUpdated", "stream": d.public()})
				}
			}
		}
		t.enabled.Store(true)
		byName[d.Name] = t
	}
	for _, t := range s.streams {
		if retained[t] {
			continue
		}
		reason := "removed"
		if byName[t.Name] != nil {
			reason = "configuration_changed"
		}
		t.enabled.Store(false)
		for p := range t.clients {
			if p.mode == "control" {
				p.json(object{"type": "streamUnavailable", "reason": reason, "stream": t.public(), "redirectTo": s.cfg.Base})
				p.finish()
			} else {
				p.stop()
			}
		}
		t.input.Shutdown()
	}
	s.names, s.streams, s.sections = byName, next, layout.Sections
	if save {
		logf("info", "streams_reloaded count=%d retained=%d replaced=%d", len(next), len(retained), len(created))
	}
	return object{"ok": true, "changeScope": scope, "message": fmt.Sprintf("%d stream(s) applied. %d unchanged inputs kept online.", len(next), len(retained)), "streams": s.adminStreams(true), "sections": s.sections}, 200, nil
}
