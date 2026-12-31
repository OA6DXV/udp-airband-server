package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OA6DXV/udp-airband-server/internal/audio"
	"github.com/OA6DXV/udp-airband-server/internal/storage"
	"github.com/gorilla/websocket"
)

var clientPattern = regexp.MustCompile("^[a-zA-Z0-9_-]{8,80}$")

func randomID() string { var b [12]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func internalRelay(r *http.Request, id string) bool {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !net.ParseIP(host).IsLoopback() {
		return false
	}
	for _, key := range []string{"Forwarded", "X-Forwarded-For", "X-Real-IP", "Cf-Connecting-Ip", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		if r.Header.Values(key) != nil {
			return false
		}
	}
	return r.URL.Query().Get("internal") == "1" || strings.HasPrefix(id, "opus-mirror-")
}

type listener struct {
	count int
	bytes atomic.Int64
	bps   float64
}
type visitor struct {
	remote  string
	since   time.Time
	sockets int
	timer   *time.Timer
}
type peer struct {
	conn              *websocket.Conn
	mode, id, stream  string
	monitor, internal bool
	track             *listener
	unsubscribe       func()
	queue             chan []byte
	pending           atomic.Int64
	done              chan struct{}
	once              sync.Once
}

func (p *peer) stop() { p.once.Do(func() { close(p.done) }) }
func (p *peer) finish() {
	select {
	case p.queue <- nil:
	default:
		p.stop()
	}
}
func (p *peer) json(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		p.stop()
		return
	}
	p.enqueue(b)
}
func (p *peer) enqueue(b []byte) bool {
	if b == nil || p.pending.Add(int64(len(b))) > 1<<20 {
		logf("debug", "client_backpressure stream=%s mode=%s pendingBytes=%d", p.stream, p.mode, p.pending.Load())
		p.stop()
		return false
	}
	select {
	case <-p.done:
		return false
	case p.queue <- b:
		if p.track != nil {
			p.track.bytes.Add(int64(len(b)))
		}
		return true
	default:
		logf("debug", "client_queue_full stream=%s mode=%s packets=%d", p.stream, p.mode, len(p.queue))
		p.stop()
		return false
	}
}

func (p *peer) writer() {
	defer p.conn.Close()
	defer p.stop()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	kind := websocket.BinaryMessage
	if p.mode == "status" || p.mode == "control" {
		kind = websocket.TextMessage
	}
	for {
		select {
		case <-p.done:
			return
		case b := <-p.queue:
			if b == nil {
				return
			}
			p.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if p.conn.WriteMessage(kind, b) != nil {
				return
			}
			p.pending.Add(-int64(len(b)))
		case <-ticker.C:
			if p.conn.WriteControl(websocket.PingMessage, []byte(randomID()), time.Now().Add(5*time.Second)) != nil {
				return
			}
		}
	}
}

var upgrade = websocket.Upgrader{
	HandshakeTimeout: 5 * time.Second,
	// Public receive-only routes also support listeners behind a reverse proxy.
	CheckOrigin: func(*http.Request) bool { return true },
}

func (s *server) socket(w http.ResponseWriter, r *http.Request, path string) {
	q := r.URL.Query()
	id := strings.TrimSpace(q.Get("clientId"))
	if !clientPattern.MatchString(id) {
		id = randomID()
	}
	name, mode, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if path == "/status" {
		mode = "status"
	} else {
		switch mode {
		case "audio":
			mode = "raw"
		case "control", "adpcm", "opus-live":
		default:
			logf("debug", "websocket_rejected reason=unknown_profile")
			http.NotFound(w, r)
			return
		}
	}
	s.mu.Lock()
	t := s.names[name]
	if s.closing || (mode != "status" && t == nil) {
		s.mu.Unlock()
		logf("debug", "websocket_rejected reason=stream_unavailable mode=%s", mode)
		http.NotFound(w, r)
		return
	}
	// Commit the subscription before releasing the catalog lock. A status
	// snapshot taken immediately after a handshake must see this client.
	conn, err := upgrade.Upgrade(w, r, nil)
	if err != nil {
		s.mu.Unlock()
		return
	}
	p := &peer{conn: conn, id: id, mode: mode, monitor: mode == "control" && q.Get("monitor") == "1", internal: mode == "raw" && internalRelay(r, id), queue: make(chan []byte, 512), done: make(chan struct{})}
	if mode == "status" {
		s.status[p] = true
		p.json(s.listStatus(time.Now().UnixMilli()))
	} else {
		if mode == "control" {
			p.json(s.control(t))
		} else {
			if !p.internal {
				p.track = t.listeners[id]
				if p.track == nil {
					p.track = &listener{}
					t.listeners[id] = p.track
				}
				p.track.count++
			}
			send := p.enqueue
			if mode == "opus-live" {
				send = func(b []byte) bool {
					if b != nil && p.pending.Load() > 65536 {
						t.input.RecordOpusDrop()
						return true
					}
					return p.enqueue(b)
				}
			}
			p.unsubscribe, err = t.input.Subscribe(mode, send)
			if err != nil {
				t.untrack(p)
				s.mu.Unlock()
				conn.Close()
				return
			}
		}
		t.clients[p] = true
		if !p.internal && !p.monitor {
			s.connected(id, storage.RemoteAddress(r))
		}
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	started := time.Now()
	logf("debug", "websocket_open stream=%s mode=%s internal=%t monitor=%t", name, mode, p.internal, p.monitor)
	conn.SetReadLimit(65536)
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(60 * time.Second)) })
	go p.writer()
	for {
		if _, _, err = conn.ReadMessage(); err != nil {
			break
		}
	}
	code := 0
	if closeErr, ok := err.(*websocket.CloseError); ok {
		code = closeErr.Code
	}
	logf("debug", "websocket_close stream=%s mode=%s code=%d durationMs=%d pendingBytes=%d", name, mode, code, time.Since(started).Milliseconds(), p.pending.Load())
	p.stop()
	if p.unsubscribe != nil {
		p.unsubscribe()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode == "status" {
		delete(s.status, p)
		return
	}
	delete(t.clients, p)
	t.untrack(p)
	if !p.internal && !p.monitor {
		s.disconnected(p.id)
	}
}

func (t *stream) untrack(p *peer) {
	if p.track != nil {
		p.track.count--
		if p.track.count == 0 {
			delete(t.listeners, p.id)
		}
	}
}
func (s *server) connected(id, remote string) {
	v := s.visitors[id]
	safe := storage.SafeAddress(remote)
	if v == nil {
		v = &visitor{since: time.Now()}
		s.visitors[id] = v
		logf("info", "client_connected client=%s remote=%s activeClients=%d", id, safe, len(s.visitors))
		s.db.RecordUsers(len(s.visitors))
		s.db.Observe(remote)
	}
	if v.timer != nil {
		v.timer.Stop()
		v.timer = nil
	}
	v.sockets++
	v.remote = safe
}
func (s *server) disconnected(id string) {
	v := s.visitors[id]
	v.sockets--
	if v.sockets > 0 || s.closing {
		return
	}
	// Multiple tabs and profile changes share a client ID. A late timer must
	// never remove a newer connection or a newer pending disconnect.
	var timer *time.Timer
	timer = time.AfterFunc(2*time.Second, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || v.timer != timer || v.sockets != 0 {
			return
		}
		delete(s.visitors, id)
		logf("info", "client_disconnected client=%s remote=%s durationSec=%.0f activeClients=%d", id, v.remote, time.Since(v.since).Seconds(), len(s.visitors))
		s.db.RecordUsers(len(s.visitors))
	})
	v.timer = timer
}

func (s *server) control(t *stream) object {
	rate := 8000
	if t.Rate > 8000 {
		rate = 16000
	}
	return object{"type": "config", "name": t.Name, "label": t.Label, "sampleRate": t.Rate, "channels": t.Channels,
		"format": "f32le", "adpcmAvailable": true, "adpcmFrameMs": audio.ADPCMFrameMS,
		"opusRealtimeAvailable": audio.SupportsOpus(t.Rate, t.Channels), "opusRealtimeInputSampleRate": rate,
		"opusRealtimeBitrate": fmt.Sprintf("%dk", audio.OpusBitrate(t.Rate, t.Channels)/1000),
		"opusRealtimeFrameMs": audio.OpusFrameMS, "opusWorkletTargetLatencyMs": 100, "tlsEnabled": s.cfg.SSL, "softwareVersion": version, "serverInstanceId": s.id}
}
func (s *server) close() {
	s.mu.Lock()
	s.closing = true
	for _, v := range s.visitors {
		if v.timer != nil {
			v.timer.Stop()
		}
	}
	for p := range s.status {
		p.stop()
	}
	for _, t := range s.streams {
		for p := range t.clients {
			p.stop()
		}
		t.input.Shutdown()
	}
	s.mu.Unlock()
	s.wg.Wait()
	s.db.RecordUsers(0)
}
