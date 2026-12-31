package audio

import (
	"encoding/binary"
	"math"
	"time"
)

// SupportsOpus reports the formats advertised by the Low Data profile.
func SupportsOpus(rate, channels int) bool {
	return (rate == 8000 || rate == 16000) && (channels == 1 || channels == 2)
}

// OpusBitrate is the total bitrate in bits per second, including both channels.
func OpusBitrate(rate, channels int) int {
	if rate <= 8000 {
		return 20000 * channels
	}
	return 32000 * channels
}

func opusConfig(rate, channels int) []byte {
	const headSize = 19
	b := make([]byte, 13+headSize)
	le := binary.LittleEndian
	copy(b, "OPC1")
	le.PutUint32(b[4:], uint32(rate))
	b[8] = byte(channels)
	le.PutUint16(b[9:], OpusFrameMS)
	le.PutUint16(b[11:], headSize)
	head := b[13:]
	copy(head, "OpusHead")
	head[8], head[9] = 1, byte(channels)
	le.PutUint32(head[12:], uint32(rate))
	return b
}

type opusSession struct {
	encoder                                     *opusEncoder
	tail, expiry                                *time.Timer
	start, lastInput, end                       time.Time
	nextTimestampUS                             int64
	resume                                      bool
	sequence                                    uint32
	pending                                     int // samples per channel in encoder.frame
	inputSamples, encodedSamples, paddedSamples int64
	frames, resumedBursts, errors               int64
	maxBatch                                    int
	maxGap, maxEncode                           time.Duration
}

// Session state and all codec calls are protected by the receiver media lock.
func (r *Receiver) startOpus() error {
	if r.opus == nil {
		encoder, err := newOpusEncoder(r.rate, r.channels)
		if err != nil {
			return err
		}
		r.drops.Store(0)
		r.opus = &opusSession{encoder: encoder, start: time.Now()}
		r.event("info", "opus_encoder_start", map[string]any{"sampleRate": r.rate, "bitrate": OpusBitrate(r.rate, r.channels)})
	} else if r.opus.expiry != nil {
		r.opus.expiry.Stop()
		r.opus.expiry = nil
		r.event("debug", "opus_encoder_reused", map[string]any{})
	}
	return nil
}

func (r *Receiver) scheduleExpiry() {
	s := r.opus
	if s == nil || len(r.listeners["opus-live"]) != 0 || s.expiry != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(opusGrace, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.opus == s && s.expiry == timer && len(r.listeners["opus-live"]) == 0 {
			r.closeOpus("idle_timeout")
		}
	})
	s.expiry = timer
	r.event("info", "opus_encoder_grace", map[string]any{"graceMs": opusGrace.Milliseconds()})
}

func (r *Receiver) closeOpus(reason string) {
	s := r.opus
	if s == nil {
		return
	}
	if s.expiry != nil {
		s.expiry.Stop()
	}
	s.cancelTail()
	stats := r.diagnostics()
	stats["reason"] = reason
	s.encoder.close()
	r.opus = nil
	clear(r.listeners["opus-live"])
	r.event("info", "opus_encoder_stop", stats)
}

func (s *opusSession) cancelTail() {
	if s.tail != nil {
		s.tail.Stop()
		s.tail = nil
	}
}

// No independent playback clock here. Emit every complete 20 ms block as
// soon as the datagram arrives, carrying only the partial block forward.
func (r *Receiver) opusInput(pcm []byte, now time.Time) {
	s := r.opus
	s.cancelTail()
	if !s.end.IsZero() && now.After(s.end.Add(gapTolerance)) {
		if !r.finishBurst() {
			return
		}
	}
	count := len(pcm) / (4 * r.channels)
	duration := time.Duration(count) * time.Second / time.Duration(r.rate)
	s.inputSamples += int64(count)
	if !s.lastInput.IsZero() {
		s.maxGap = max(s.maxGap, now.Sub(s.lastInput))
	}
	s.lastInput = now
	if s.end.IsZero() {
		s.nextTimestampUS = max(s.nextTimestampUS, now.Sub(s.start).Round(time.Microsecond).Microseconds())
		s.resume = true
	}
	s.end = now.Add(duration)
	block := s.encoder.samples
	s.maxBatch = max(s.maxBatch, (count+s.pending)/block)
	for count > 0 {
		n := min(count, block-s.pending)
		out := s.encoder.frame[s.pending*r.channels : (s.pending+n)*r.channels]
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(pcm))
			pcm = pcm[4:]
		}
		s.pending += n
		count -= n
		if s.pending == block && !r.encodeOpus() {
			return
		}
	}
	if s.pending != 0 || s.encoder.lookahead != 0 {
		var timer *time.Timer
		timer = time.AfterFunc(duration+gapTolerance, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			// Stop does not wait for an expired callback. Ignore stale
			// timers from a previous burst, subscription or receiver.
			if r.opus == s && s.tail == timer {
				r.finishBurst()
			}
		})
		s.tail = timer
	}
}

// Flush the finite tail once, including codec lookahead even if the final
// packet aligned exactly to a block. An idle input produces no more traffic.
func (r *Receiver) finishBurst() bool {
	s := r.opus
	s.cancelTail()
	s.end = time.Time{}
	for remaining := s.pending + s.encoder.lookahead; remaining > 0; remaining -= s.encoder.samples {
		clear(s.encoder.frame[s.pending*r.channels:])
		if !r.encodeOpus() {
			return false
		}
	}
	return true
}

func (r *Receiver) encodeOpus() bool {
	s := r.opus
	start := time.Now()
	packet, err := s.encoder.encode()
	if err != nil {
		s.errors++
		r.event("error", "opus_encode_error", map[string]any{"error": err.Error()})
		for client := range r.listeners["opus-live"] {
			client.send(nil)
		}
		r.closeOpus("encode_error")
		return false
	}
	s.maxEncode = max(s.maxEncode, time.Since(start))
	s.frames++
	s.encodedSamples += int64(s.pending)
	s.paddedSamples += int64(s.encoder.samples - s.pending)
	s.pending = 0

	b := make([]byte, 17+len(packet))
	copy(b, "OPU2")
	binary.LittleEndian.PutUint32(b[4:], s.sequence)
	binary.LittleEndian.PutUint64(b[8:], math.Float64bits(float64(s.nextTimestampUS)))
	if s.resume {
		b[16] = 1
		s.resumedBursts++
		s.resume = false
	}
	copy(b[17:], packet)
	s.sequence++
	s.nextTimestampUS += OpusFrameMS * 1000
	r.broadcast("opus-live", b)
	return true
}

func (r *Receiver) RecordOpusDrop() { r.drops.Add(1) }

func (r *Receiver) Diagnostics() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.diagnostics()
}

func (r *Receiver) diagnostics() map[string]any {
	s := r.opus
	if s == nil {
		return nil
	}
	return map[string]any{
		"sampleRate": r.rate, "inputSamples": s.inputSamples, "encodedInputSamples": s.encodedSamples,
		"paddedSamples": s.paddedSamples, "pendingInputSamples": s.pending,
		"unaccountedInputSamples": s.inputSamples - s.encodedSamples - int64(s.pending),
		"encodedFrames":           s.frames, "silenceFrames": 0, "skippedSilenceFrames": 0,
		"resumedBursts": s.resumedBursts, "encodeErrors": s.errors, "droppedClientPackets": r.drops.Load(),
		"maxInputGapMs": float64(s.maxGap.Microseconds()) / 1000, "maxBatchFrames": s.maxBatch,
		"maxEncodeTimeMs": float64(s.maxEncode.Microseconds()) / 1000,
	}
}
