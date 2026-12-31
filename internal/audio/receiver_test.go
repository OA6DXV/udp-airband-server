package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func receiver(t *testing.T, rate, channels int, onPacket func(int, float32)) *Receiver {
	t.Helper()
	r, err := Listen("127.0.0.1", 0, rate, channels, onPacket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	return r
}

func collect(t *testing.T, r *Receiver, mode string) (<-chan []byte, func()) {
	t.Helper()
	out := make(chan []byte, 1024)
	stop, err := r.Subscribe(mode, func(b []byte) bool {
		select {
		case out <- b:
			return true
		default:
			return false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return out, stop
}

func packet(t *testing.T, frames <-chan []byte) []byte {
	t.Helper()
	select {
	case b := <-frames:
		if len(b) == 0 {
			t.Fatal("unexpected codec failure")
		}
		return b
	case <-time.After(2 * time.Second):
		t.Fatal("no audio received")
	}
	return nil
}

func signalPCM(frames, channels int) []byte {
	pcm := make([]byte, 4*channels*frames)
	for i := 0; i < frames*channels; i++ {
		v := float32(.8 * math.Sin(.3*float64(i)))
		if i%channels == 1 {
			v *= -.5
		}
		binary.LittleEndian.PutUint32(pcm[4*i:], math.Float32bits(v))
	}
	return pcm
}

func TestUDPAndPortRollback(t *testing.T) {
	var packets atomic.Int32
	input := signalPCM(2000, 2)
	r := receiver(t, 16000, 2, func(n int, peak float32) {
		if n != len(input) || peak != Peak(input) {
			t.Error("unexpected PCM telemetry")
		}
		packets.Add(1)
	})
	raw, _ := collect(t, r, "raw")
	first, stop := collect(t, r, "adpcm")
	second, _ := collect(t, r, "adpcm")
	conn, err := net.DialUDP("udp4", nil, r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	send := func(b []byte) {
		if _, err := conn.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	send(nil)
	send(input[:4]) // half a stereo pair
	send(input)
	got := packet(t, raw)
	if !bytes.Equal(got, input) || packets.Load() != 1 {
		t.Fatal("invalid input leaked to RAW")
	}
	for i, n := range []int{640, 640, 640, 80} {
		a, b := packet(t, first), packet(t, second)
		if !bytes.Equal(a, b) || string(a[:4]) != "ADP1" || int(binary.LittleEndian.Uint16(a[16:])) != n || int(binary.LittleEndian.Uint32(a[12:])) != i {
			t.Fatalf("unexpected shared ADPCM frame %d", i)
		}
	}
	stop()
	stop()
	r.Close()
	other, err := net.ListenUDP("udp4", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := r.Rebind(); err == nil {
		t.Fatal("reused an occupied port")
	}
	other.Close()
	if err := r.Rebind(); err != nil {
		t.Fatal(err)
	}
	next := bytes.Clone(input)
	next[0] = 1
	send(next)
	if !bytes.Equal(packet(t, raw), next) || !bytes.Equal(got, input) {
		t.Fatal("RAW frames lost or overwritten")
	}
	if seq := binary.LittleEndian.Uint32(packet(t, second)[12:]); seq != 4 {
		t.Fatalf("ADPCM sequence restarted after rollback: %d", seq)
	}
	if len(first) != 0 || packets.Load() != 2 {
		t.Fatal("detached listener received input or wrong packet count")
	}
	r.Shutdown()
	if !errors.Is(r.Rebind(), net.ErrClosed) {
		t.Fatal("closed receiver can rebind")
	}
	if _, err := r.Subscribe("raw", func([]byte) bool { return true }); !errors.Is(err, net.ErrClosed) {
		t.Fatal("closed receiver accepted listener")
	}
}

func TestSharedOpusBurst(t *testing.T) {
	for _, rate := range []int{8000, 16000} {
		for _, channels := range []int{1, 2} {
			t.Run(fmt.Sprintf("%dHz/%dch", rate, channels), func(t *testing.T) {
				t.Parallel()
				r := receiver(t, rate, channels, nil)
				first, stop := collect(t, r, "opus-live")
				second, detach := collect(t, r, "opus-live")
				le := binary.LittleEndian
				cfg := packet(t, first)
				if !bytes.Equal(cfg, packet(t, second)) || len(cfg) != 32 || string(cfg[:4]) != "OPC1" || int(le.Uint32(cfg[4:])) != rate || int(cfg[8]) != channels || le.Uint16(cfg[9:]) != 20 || string(cfg[13:21]) != "OpusHead" || int(cfg[22]) != channels {
					t.Fatal("bad configuration")
				}
				now := time.Now()
				n := rate / 8
				r.distribute(signalPCM(n, channels), now)
				var prev float64
				// Six complete blocks and one finite tail for 125ms.
				for i := 0; i < 7; i++ {
					a, b := packet(t, first), packet(t, second)
					if !bytes.Equal(a, b) || len(a) <= 17 || string(a[:4]) != "OPU2" || int(le.Uint32(a[4:])) != i || (a[16] == 1) != (i == 0) {
						t.Fatalf("unexpected frame %d", i)
					}
					if channels == 2 && a[17]&4 == 0 {
						t.Fatal("stereo downmixed to mono")
					}
					stamp := math.Float64frombits(le.Uint64(a[8:]))
					if i > 0 && stamp-prev != 20000 {
						t.Fatalf("timestamp gap %v", stamp-prev)
					}
					prev = stamp
				}
				stats := r.Diagnostics()
				if stats["inputSamples"] != int64(n) || stats["encodedInputSamples"] != int64(n) || stats["encodedFrames"] != int64(7) || stats["unaccountedInputSamples"] != int64(0) || stats["maxBatchFrames"] != 6 {
					t.Fatalf("unexpected statistics: %v", stats)
				}
				stop()
				select {
				case <-second:
					t.Fatal("idle UDP generated Opus packets")
				case <-time.After(120 * time.Millisecond):
				}
				// A resumed isolated 20ms transmission must include encoder delay.
				r.distribute(signalPCM(rate/50, channels), now.Add(time.Minute))
				resumed := packet(t, second)
				if resumed[16] != 1 || le.Uint32(resumed[4:]) != 7 || math.Float64frombits(le.Uint64(resumed[8:]))-prev < 59e6 {
					t.Fatal("pause lost media time or sequence")
				}
				if le.Uint32(packet(t, second)[4:]) != 8 || len(first) != 0 {
					t.Fatal("missing tail or detached listener received audio")
				}
				detach()
				third, _ := collect(t, r, "opus-live")
				packet(t, third)
				r.distribute(signalPCM(rate/50, channels), now.Add(2*time.Minute))
				if le.Uint32(packet(t, third)[4:]) != 9 {
					t.Fatal("encoder not reused during grace")
				}
			})
		}
	}
}

func TestOpusFragmentation(t *testing.T) {
	r := receiver(t, 8000, 2, nil)
	if r.Diagnostics() != nil {
		t.Fatal("encoder created before subscription")
	}
	out, _ := collect(t, r, "opus-live")
	packet(t, out)
	now := time.Now()
	// 19 ms plus lookahead needs two packets; a second 1 ms burst must not
	// absorb the first when the operating system delays the drain callback.
	r.distribute(signalPCM(152, 2), now)
	r.distribute(signalPCM(8, 2), now.Add(time.Second))
	for i := 0; i < 3; i++ {
		if (packet(t, out)[16] == 1) != (i != 1) {
			t.Fatal("incorrect burst boundary")
		}
	}
	stats := r.Diagnostics()
	if stats["encodedInputSamples"] != int64(160) || stats["paddedSamples"] != int64(320) || stats["unaccountedInputSamples"] != int64(0) {
		t.Fatalf("bad frame accounting: %v", stats)
	}
}

func TestOpusExpiry(t *testing.T) {
	r := receiver(t, 8000, 1, nil)
	if opusGrace != 10*time.Second {
		t.Fatal("wrong grace period")
	}
	_, stop := collect(t, r, "opus-live")
	stop()
	r.mu.Lock()
	// Exercise the actual expiry callback without delaying the suite 10 s.
	r.opus.expiry.Reset(time.Millisecond)
	r.mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for r.Diagnostics() != nil {
		if time.Now().After(deadline) {
			t.Fatal("unused encoder still alive")
		}
		time.Sleep(time.Millisecond)
	}
	unsupported := receiver(t, 48000, 1, nil)
	for _, mode := range []string{"opus-live", "aac"} {
		if _, err := unsupported.Subscribe(mode, func([]byte) bool { return true }); err == nil {
			t.Fatalf("accepted unsupported %s", mode)
		}
	}
}

func TestConcurrentSubscriptionLifecycle(t *testing.T) {
	r := receiver(t, 8000, 1, nil)
	var wg sync.WaitGroup
	for _, mode := range []string{"raw", "adpcm", "opus-live"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				off, err := r.Subscribe(mode, func([]byte) bool { return true })
				if err != nil {
					t.Error(err)
					return
				}
				r.Diagnostics()
				off()
			}
		}()
	}
	input := signalPCM(160, 1)
	now := time.Now()
	for i := 0; i < 100; i++ {
		r.distribute(input, now.Add(time.Duration(i)*20*time.Millisecond))
	}
	wg.Wait()
}

func TestMaximumUDPDatagram(t *testing.T) {
	for _, rate := range []int{1000, 96000} {
		for _, channels := range []int{1, 2} {
			t.Run(fmt.Sprintf("%dHz/%dch", rate, channels), func(t *testing.T) {
				r := receiver(t, rate, channels, nil)
				raw, _ := collect(t, r, "raw")
				normal, _ := collect(t, r, "adpcm")
				// Largest legal IPv4 UDP payload, rounded down to whole channel frames.
				total := 65507 / (4 * channels)
				input := signalPCM(total, channels)
				conn, err := net.DialUDP("udp4", nil, r.addr)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if _, err = conn.Write(input); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(packet(t, raw), input) {
					t.Fatal("RAW payload truncated")
				}
				limit := rate * ADPCMFrameMS / 1000
				for offset := 0; offset < total; offset += limit {
					b := packet(t, normal)
					n := min(total-offset, limit)
					if int(binary.LittleEndian.Uint16(b[16:])) != n || int(b[4]) != channels || len(b) != 20+4*channels+((n-1)*channels+1)/2 {
						t.Fatalf("bad ADP1 boundary at %d/%d", offset, total)
					}
				}
			})
		}
	}
}
