package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ADPCMFrameMS = 40
	OpusFrameMS  = 20
	opusGrace    = 10 * time.Second
	gapTolerance = 60 * time.Millisecond
)

type subscription struct{ send func([]byte) bool }
type audience map[*subscription]struct{}

// Receiver owns one UDP input. Socket lifetime is separate from the listener
// and codec state so a failed port swap can be rolled back without dropping clients.
type Receiver struct {
	addr           *net.UDPAddr
	rate, channels int
	onPacket       func(int, float32)

	socketMu sync.Mutex
	conn     *net.UDPConn
	done     chan struct{}

	mu        sync.Mutex
	stopped   bool
	listeners map[string]audience
	adpcm     *Encoder
	opus      *opusSession
	drops     atomic.Uint64
	log       func(string, string, map[string]any)
}

// Listen accepts little-endian float32 samples interleaved per channel. The
// onPacket callback runs once per complete datagram on the UDP reader goroutine.
func Listen(host string, port, rate, channels int, onPacket func(int, float32)) (*Receiver, error) {
	if channels < 1 || channels > 2 || rate < 1000 || rate > 96000 {
		return nil, fmt.Errorf("invalid UDP PCM format: %d Hz, %d channels", rate, channels)
	}
	addr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	r := &Receiver{addr: addr, rate: rate, channels: channels, onPacket: onPacket,
		listeners: map[string]audience{"raw": {}, "adpcm": {}, "opus-live": {}},
		adpcm:     NewEncoder(rate, channels, ADPCMFrameMS, 0)}
	if err := r.Rebind(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Receiver) Port() int { return r.addr.Port }

func (r *Receiver) Rebind() error {
	r.socketMu.Lock()
	defer r.socketMu.Unlock()
	if r.stopped {
		return net.ErrClosed
	}
	if r.conn != nil {
		return nil
	}
	conn, err := net.ListenUDP("udp4", r.addr)
	if err != nil {
		return err
	}
	if r.addr.Port == 0 {
		r.addr.Port = conn.LocalAddr().(*net.UDPAddr).Port
	}
	r.conn = conn
	r.done = make(chan struct{})
	go r.read(conn, r.done)
	return nil
}

func (r *Receiver) read(conn *net.UDPConn, done chan struct{}) {
	defer close(done)
	buf := make([]byte, 65536)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			r.mu.Lock()
			r.event("error", "udp_socket_error", map[string]any{"error": err.Error()})
			r.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if n == 0 || n%(4*r.channels) != 0 {
			continue
		}
		now := time.Now()
		if r.onPacket != nil {
			r.onPacket(n, Peak(buf[:n]))
		}
		r.distribute(buf[:n], now)
	}
}

func (r *Receiver) distribute(pcm []byte, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.listeners["raw"]) > 0 {
		r.broadcast("raw", bytes.Clone(pcm))
	}
	if len(r.listeners["adpcm"]) > 0 {
		// Every ADP1 frame is one WebSocket message, even when a single
		// datagram contains a batch of many frames or ends in a short tail.
		batch := r.adpcm.Append(nil, pcm, now)
		for len(batch) > 0 {
			size := int(binary.LittleEndian.Uint16(batch[6:])) + int(binary.LittleEndian.Uint16(batch[18:]))
			r.broadcast("adpcm", batch[:size:size])
			batch = batch[size:]
		}
	}
	if r.opus != nil {
		r.opusInput(pcm, now)
	}
}

func (r *Receiver) closeSocket() {
	if r.conn != nil {
		r.conn.Close()
		<-r.done
		r.conn = nil
	}
}

// Close stops UDP input but preserves sessions for Rebind.
func (r *Receiver) Close() {
	r.socketMu.Lock()
	defer r.socketMu.Unlock()
	r.closeSocket()
}

// Shutdown permanently releases the socket, subscribers, timers and codec.
func (r *Receiver) Shutdown() {
	r.socketMu.Lock()
	defer r.socketMu.Unlock()
	r.closeSocket()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.closeOpus("stream_closed")
	clear(r.listeners)
}

// Subscribe invokes send synchronously for the Opus configuration and then
// for immutable audio frames. The callback must enqueue without blocking or
// calling back into Receiver. A nil frame signals a fatal codec error.
// Return false to remove a failed subscriber. Unsubscribe is idempotent.
func (r *Receiver) Subscribe(mode string, send func([]byte) bool) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil, net.ErrClosed
	}
	clients := r.listeners[mode]
	if clients == nil || send == nil {
		return nil, fmt.Errorf("invalid audio subscription: %s", mode)
	}
	if mode == "opus-live" {
		if err := r.startOpus(); err != nil {
			return nil, err
		}
		if !send(opusConfig(r.rate, r.channels)) {
			r.scheduleExpiry()
			return nil, net.ErrClosed
		}
	}
	client := &subscription{send: send}
	clients[client] = struct{}{}
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.detach(mode, client)
	}, nil
}

func (r *Receiver) detach(mode string, client *subscription) {
	clients := r.listeners[mode]
	delete(clients, client)
	if mode == "opus-live" {
		r.scheduleExpiry()
	}
}

func (r *Receiver) broadcast(mode string, frame []byte) {
	for client := range r.listeners[mode] {
		if !client.send(frame) {
			r.detach(mode, client)
		}
	}
}

func (r *Receiver) SetLogger(log func(level, event string, fields map[string]any)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = log
}

func (r *Receiver) event(level, name string, fields map[string]any) {
	if r.log != nil {
		r.log(level, name, fields)
	}
}
