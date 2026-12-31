package main

import (
	"embed"
	"encoding/json"
	"html"
	"net/http"
	"strings"
	"text/template"
	"time"

	"github.com/gorilla/websocket"
)

//go:embed index.html assets admin web package.json
var files embed.FS

func read(name string) string {
	b, err := files.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

var version = func() string {
	var pkg struct{ Version string }
	if err := json.Unmarshal([]byte(read("package.json")), &pkg); err != nil {
		panic(err)
	}
	return pkg.Version
}()

// The templates reuse the original browser scripts verbatim. Dynamic labels
// and section names are escaped, paths are validated, and json.Marshal
// escapes script delimiters in the multistream data block.
var pages = template.Must(template.New("pages").Funcs(template.FuncMap{"escape": html.EscapeString}).ParseFS(files, "web/*.html"))
var player = read("index.html")

type card struct {
	Name, Label, Mode, Heard string
	Rate                     int
}
type group struct {
	Name, JSON string
	Cards      []card
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
func (s *server) listPage() object {
	s.mu.Lock()
	defer s.mu.Unlock()
	groups := make([]group, len(s.sections)+1)
	byID := map[string]int{"": len(s.sections)}
	for i, sec := range s.sections {
		groups[i].Name = sec.Name
		byID[sec.ID] = i
	}
	now := time.Now().UnixMilli()
	for _, t := range s.streams {
		g := &groups[byID[t.SectionID]]
		t.metrics.Lock()
		label, _ := heard(t.last, now)
		t.metrics.Unlock()
		g.Cards = append(g.Cards, card{t.Name, t.Label, t.mode(), label, t.Rate})
	}
	visible := make([]group, 0, len(groups))
	for _, g := range groups {
		if len(g.Cards) == 0 {
			continue
		}
		names := make([]string, len(g.Cards))
		for i, c := range g.Cards {
			names[i] = c.Name
		}
		g.JSON = jsonText(names)
		visible = append(visible, g)
	}
	return object{"Groups": visible, "Version": version, "Base": s.cfg.Base, "Multi": len(s.streams) > 1}
}
func (s *server) multiPage() object {
	s.mu.Lock()
	defer s.mu.Unlock()
	type entry struct {
		Name     string `json:"name"`
		Label    string `json:"label"`
		Rate     int    `json:"sampleRate"`
		Channels int    `json:"channels"`
	}
	data := make([]entry, len(s.streams))
	for i, t := range s.streams {
		data[i] = entry{t.Name, t.Label, t.Rate, t.Channels}
	}
	payload := struct {
		Streams []entry `json:"streams"`
		Version string  `json:"softwareVersion"`
	}{data, version}
	return object{"Version": version, "Base": s.cfg.Base, "JSON": jsonText(payload)}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if s.cfg.Base != "/" && strings.HasPrefix(path, s.cfg.Base) {
		path = "/" + strings.TrimPrefix(path, s.cfg.Base)
	}
	if len(path) > 1 {
		path = strings.TrimSuffix(path, "/")
	}
	if websocket.IsWebSocketUpgrade(r) {
		s.socket(w, r, path)
		return
	}
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline' https://static.cloudflareinsights.com; style-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss:; media-src 'self' blob:; worker-src 'none'; frame-ancestors 'none'; base-uri 'self'")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "text/html; charset=utf-8")
	switch path {
	case "/", "/multi":
		var err error
		if path == "/" {
			err = pages.ExecuteTemplate(w, "list.html", s.listPage())
		} else {
			err = pages.ExecuteTemplate(w, "multi.html", s.multiPage())
		}
		if err != nil {
			logf("debug", "page_render error=%q", err)
		}
		return
	case "/favicon.ico":
		path = "/assets/favicon.ico"
	case "/apple-touch-icon.png", "/apple-touch-icon-precomposed.png":
		path = "/assets/tower.png"
	}
	if strings.HasPrefix(path, "/assets/") {
		b, err := files.ReadFile(path[1:])
		if err == nil {
			switch {
			case strings.HasSuffix(path, ".ico"):
				h.Set("Content-Type", "image/x-icon")
				h.Set("Cache-Control", "public, max-age=86400")
			case strings.HasSuffix(path, ".png"):
				h.Set("Content-Type", "image/png")
				h.Set("Cache-Control", "public, max-age=86400")
			case strings.HasSuffix(path, ".css"):
				h.Set("Content-Type", "text/css; charset=utf-8")
			default:
				h.Set("Content-Type", "application/javascript; charset=utf-8")
			}
			w.Write(b)
			return
		}
	}
	s.mu.Lock()
	t := s.names[strings.TrimPrefix(path, "/")]
	s.mu.Unlock()
	if t != nil {
		w.Write([]byte(strings.NewReplacer("__APP_BASE_PATH__", s.cfg.Base, "__SOFTWARE_VERSION__", version).Replace(player)))
		return
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	http.Error(w, "not found", 404)
}
