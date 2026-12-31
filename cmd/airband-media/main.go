// airband-media receives UDP for the Node server. Control travels on stdin
// as JSON lines. Stdout is reserved for binary events, never log messages.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OA6DXV/udp-airband-server/internal/audio"
)

type command struct {
	Op                            string
	ID                            uint32
	Host                          string
	Port, Rate, Channels, FrameMS int
	Sequence                      uint32
	Enabled                       bool
}

type receiver struct {
	conn    *net.UDPConn
	enabled atomic.Bool
	done    chan struct{}
}

type events struct {
	mu  sync.Mutex
	out io.Writer
}

const header = 9

// Each event has a kind, a little-endian receiver id and a payload length.
// Write a whole datagram under one lock, even for concurrent sources.
func (e *events) send(kind byte, id uint32, b []byte) {
	b[0] = kind
	binary.LittleEndian.PutUint32(b[1:], id)
	binary.LittleEndian.PutUint32(b[5:], uint32(len(b)-header))
	e.mu.Lock()
	_, err := e.out.Write(b)
	e.mu.Unlock()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func (e *events) reply(kind byte, id uint32, message string) {
	e.send(kind, id, append(make([]byte, header), message...))
}

func listen(c command) (*receiver, error) {
	if c.Channels < 1 || c.Channels > 2 || c.Rate < 1000 || c.Rate > 96000 || c.FrameMS < 1 || c.FrameMS > 100 {
		return nil, errors.New("invalid stream format")
	}
	addr, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return nil, err
	}
	r := &receiver{conn: conn, done: make(chan struct{})}
	r.enabled.Store(c.Enabled)
	return r, nil
}

func (r *receiver) read(c command, out *events) {
	defer close(r.done)
	encoder := audio.NewEncoder(c.Rate, c.Channels, c.FrameMS, c.Sequence)
	// Peak and PCM length precede the original bytes. ADP1 frames are
	// self-delimiting and follow only when Normal has subscribers.
	const offset = header + 8
	buf := make([]byte, offset+65536, 96*1024)
	for {
		n, err := r.conn.Read(buf[offset : offset+65536])
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			out.reply('E', c.ID, err.Error())
			continue
		}
		if n == 0 || n%(4*c.Channels) != 0 {
			continue
		}
		pcm := buf[offset : offset+n]
		binary.LittleEndian.PutUint32(buf[header:], math.Float32bits(audio.Peak(pcm)))
		binary.LittleEndian.PutUint32(buf[header+4:], uint32(n))
		packet := buf[:offset+n]
		if r.enabled.Load() {
			packet = encoder.Append(packet, pcm, time.Now())
		}
		out.send('M', c.ID, packet)
	}
}

func (r *receiver) close() {
	r.conn.Close()
	<-r.done
}

func run(input io.Reader, output io.Writer) error {
	sockets := make(map[uint32]*receiver)
	defer func() {
		for _, r := range sockets {
			r.close()
		}
	}()
	out := &events{out: output}
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		var c command
		if err := json.Unmarshal(scanner.Bytes(), &c); err != nil {
			return err
		}
		r := sockets[c.ID]
		switch c.Op {
		case "bind":
			if r != nil {
				return fmt.Errorf("duplicate receiver %d", c.ID)
			}
			r, err := listen(c)
			if err != nil {
				out.reply('E', c.ID, err.Error())
				continue
			}
			sockets[c.ID] = r
			out.reply('B', c.ID, strconv.Itoa(r.conn.LocalAddr().(*net.UDPAddr).Port))
			go r.read(c, out)
		case "adpcm":
			if r != nil {
				r.enabled.Store(c.Enabled)
				out.reply('A', c.ID, "")
			}
		case "close":
			if r != nil {
				r.close()
				delete(sockets, c.ID)
			}
			out.reply('C', c.ID, "")
		default:
			return fmt.Errorf("unknown command %q", c.Op)
		}
	}
	return scanner.Err()
}

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
