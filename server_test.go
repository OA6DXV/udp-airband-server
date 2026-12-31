package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OA6DXV/udp-airband-server/internal/config"
	"github.com/OA6DXV/udp-airband-server/internal/storage"
	"github.com/gorilla/websocket"
)

func TestSections(t *testing.T) {
	raw := []byte(`{"sections":[{"id":"a","name":"First"},{"id":"b","name":"Second"}],"streams":[
 {"name":"other","udpPort":9104,"sampleRate":8000,"channels":1},
 {"name":"b","sectionId":"b","udpPort":9103,"sampleRate":8000,"channels":1},
 {"name":"a2","sectionId":"a","udpPort":"9102","sampleRate":16000,"channels":2},
 {"name":"a1","sectionId":"a","udpPort":9101,"sampleRate":8000,"channels":1}]}`)
	c, err := parseCatalog(raw, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"a2", "a1", "b", "other"} {
		if c.Streams[i].Name != name {
			t.Fatal(c.Streams)
		}
	}
	for _, bad := range [][2]string{{"9101", "9104"}, {"a1", "a2"}, {"other", "multi"}, {"Second", "FIRST"}, {`"sectionId":"a"`, `"sectionId":"missing"`}} {
		if _, err := parseCatalog(bytes.Replace(raw, []byte(bad[0]), []byte(bad[1]), 1), "127.0.0.1"); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}
func TestLastHeard(t *testing.T) {
	for sec, want := range map[int64]string{0: "Now", 2: "Now", 3: "3s ago", 20: "20s ago", 86401: "24h ago", 172800: "48h ago", 172801: "2d ago"} {
		if label, age := heard(1, 1+sec*1000); label != want || age != sec {
			t.Fatal(label, age)
		}
	}
	if label, age := heard(0, 1000); label != "never" || age != nil {
		t.Fatal(label, age)
	}
}

func localUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func testServer(t *testing.T) (*server, string, descriptor) {
	t.Helper()
	dir := t.TempDir()
	c := config.Config{Base: "/radio/", UDPHost: "127.0.0.1", Streams: filepath.Join(dir, "streams.json")}
	db, err := storage.Open(filepath.Join(dir, "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reserved := localUDP(t)
	d := descriptor{Name: "tower", Label: "Tower <&> </script>", SectionID: "lima", Host: c.UDPHost, Port: reserved.LocalAddr().(*net.UDPAddr).Port, Rate: 8000, Channels: 1}
	b := []byte(jsonText(catalog{[]section{{"lima", "Lima <Center>"}}, []descriptor{d}}))
	if err = os.WriteFile(c.Streams, b, 0600); err != nil {
		t.Fatal(err)
	}
	reserved.Close()
	db.RecordHeard(d.Name, time.Now().Add(-74*time.Hour).UnixMilli())
	s, err := newServer(c, db)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s)
	t.Cleanup(func() { h.Close(); s.close() })
	return s, h.URL, d
}

func TestPlayerArtwork(t *testing.T) {
	_, base, _ := testServer(t)
	for _, path := range []string{"/radio/assets/tower.png", "/apple-touch-icon.png", "/radio/apple-touch-icon-precomposed.png"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || err != nil || img.Bounds().Dx() != 256 || img.Bounds().Dy() != 256 {
			t.Fatalf("invalid artwork at %s: %s, %v", path, resp.Status, err)
		}
	}
}

func TestPublicPages(t *testing.T) {
	_, base, _ := testServer(t)
	for path, want := range map[string]string{"/": "3d ago", "/radio/": "Lima &lt;Center&gt;", "/radio/tower/": `<base href="/radio/">`, "/multi": `\u003c/script\u003e`, "/radio/assets/audio-worklet.mjs": "AudioWorkletProcessor"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || !bytes.Contains(b, []byte(want)) || bytes.Contains(b, []byte("Tower <&>")) {
			t.Fatalf("bad response %s expected %q: %v", path, want, err)
		}
	}
	for _, path := range []string{"/admin", "/api/state", "/web/list.html", "/assets/../admin/admin.js", "/invalid"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatal(path, resp.StatusCode)
		}
	}
}

func TestLivePortRollback(t *testing.T) {
	s, base, d := testServer(t)
	url := "ws" + strings.TrimPrefix(base, "http") + "/radio/tower/"
	dial := func(mode string) *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial(url+mode+"?clientId=local-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		return conn
	}
	control := dial("control")
	var msg object
	if err := control.ReadJSON(&msg); err != nil || msg["type"] != "config" {
		t.Fatal(msg, err)
	}
	raw := dial("audio")
	source := localUDP(t)
	data := []byte{0, 0, 0, 63}
	check := func() {
		t.Helper()
		if _, err := source.WriteToUDP(data, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.Port}); err != nil {
			t.Fatal(err)
		}
		kind, msg, err := raw.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(msg, data) {
			t.Fatal("raw delivery", msg, err)
		}
	}
	check()
	changed, occupied := d, d
	changed.Rate = 16000
	occupied.Name = "blocked"
	occupied.Port = source.LocalAddr().(*net.UDPAddr).Port
	layout := catalog{s.sections, []descriptor{changed, occupied}}
	before, _ := os.ReadFile(s.cfg.Streams)
	if _, status, err := s.replace(json.RawMessage(jsonText(layout))); err == nil || status != 409 {
		t.Fatal("expected bind failure", status, err)
	}
	after, _ := os.ReadFile(s.cfg.Streams)
	if !bytes.Equal(before, after) {
		t.Fatal("failed update changed file")
	}
	check()
	layout.Streams = layout.Streams[:1]
	layout.Streams[0] = d
	layout.Streams[0].Label = "Renamed"
	if _, _, err := s.replace(json.RawMessage(jsonText(layout))); err != nil {
		t.Fatal(err)
	}
	if err := control.ReadJSON(&msg); err != nil || msg["type"] != "streamUpdated" {
		t.Fatal(msg, err)
	}
	check()
	s.tick(time.Now(), 1)
	if err := control.ReadJSON(&msg); err != nil || msg["hasUdp"] != true || msg["activeListeners"] != float64(1) || msg["listenerBitsPerSecond"].(float64) <= 0 {
		t.Fatal(fmt.Sprint(msg), err)
	}
	layout.Streams[0] = changed
	if _, _, err := s.replace(json.RawMessage(jsonText(layout))); err != nil {
		t.Fatal(err)
	}
	if err := control.ReadJSON(&msg); err != nil || msg["type"] != "streamUnavailable" {
		t.Fatal(msg, err)
	}
}
