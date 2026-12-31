// Package audio implements the existing float32 LE and ADP1 wire formats.
package audio

import (
	"encoding/binary"
	"math"
	"time"
)

var steps = [...]int{
	7, 8, 9, 10, 11, 12, 13, 14, 16, 17,
	19, 21, 23, 25, 28, 31, 34, 37, 41, 45,
	50, 55, 60, 66, 73, 80, 88, 97, 107, 118,
	130, 143, 157, 173, 190, 209, 230, 253, 279, 307,
	337, 371, 408, 449, 494, 544, 598, 658, 724, 796,
	876, 963, 1060, 1166, 1282, 1411, 1552, 1707, 1878, 2066,
	2272, 2499, 2749, 3024, 3327, 3660, 4026, 4428, 4871, 5358,
	5894, 6484, 7132, 7845, 8630, 9493, 10442, 11487, 12635, 13899,
	15289, 16818, 18500, 20350, 22385, 24623, 27086, 29794, 32767,
}
var indexChanges = [...]int{-1, -1, -1, -1, 2, 4, 6, 8}

type channelState struct {
	predictor, index int
	previous         float64
	initialized      bool
}

type Encoder struct {
	rate, channels, maxFrames int
	sequence                  uint32
	last                      time.Time
	state                     [2]channelState
}

// NewEncoder requires a validated mono or stereo stream. Each UDP receiver
// owns one encoder, regardless of the number of listeners.
func NewEncoder(rate, channels, frameMS int, sequence uint32) *Encoder {
	return &Encoder{rate: rate, channels: channels, maxFrames: max(2, (rate*frameMS+500)/1000), sequence: sequence}
}

func sample(b []byte) float64 {
	return float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
}

func Peak(pcm []byte) float32 {
	var peak float64
	for len(pcm) >= 4 {
		v := math.Abs(sample(pcm))
		if v > peak && !math.IsInf(v, 0) {
			peak = v
		}
		pcm = pcm[4:]
	}
	return float32(min(1, peak))
}

// Append splits at complete channel frames, including the short tail of each
// datagram immediately. The next burst resets the filter, not the sequence.
func (e *Encoder) Append(dst, pcm []byte, now time.Time) []byte {
	stride := 4 * e.channels
	if len(pcm) == 0 || len(pcm)%stride != 0 {
		return dst
	}
	if now.Sub(e.last) > 500*time.Millisecond {
		e.state = [2]channelState{}
	}
	e.last = now
	for len(pcm) > 0 {
		frames := min(len(pcm)/stride, e.maxFrames)
		dst = e.appendFrame(dst, pcm[:frames*stride], frames)
		pcm = pcm[frames*stride:]
	}
	return dst
}

func (e *Encoder) appendFrame(dst, pcm []byte, frames int) []byte {
	header := 20 + 4*e.channels
	payload := ((frames-1)*e.channels + 1) / 2
	start := len(dst)
	dst = append(dst, make([]byte, header+payload)...)
	b := dst[start:]
	copy(b, "ADP1")
	b[4], b[5] = byte(e.channels), 4
	le := binary.LittleEndian
	le.PutUint16(b[6:], uint16(header))
	le.PutUint32(b[8:], uint32(e.rate))
	le.PutUint32(b[12:], e.sequence)
	e.sequence++
	le.PutUint16(b[16:], uint16(frames))
	le.PutUint16(b[18:], uint16(payload))
	for i := 0; i < len(pcm)/4; i++ {
		ch := i % e.channels
		s := &e.state[ch]
		value := s.filtered(sample(pcm[4*i:]))
		if i < e.channels {
			s.predictor = value
			le.PutUint16(b[20+4*ch:], uint16(value))
			b[22+4*ch] = byte(s.index)
			continue
		}
		n := i - e.channels
		b[header+n/2] |= s.nibble(value) << (4 * (n % 2))
	}
	return dst
}

func (s *channelState) filtered(x float64) int {
	if s.initialized {
		// Match the JS encoder's separately rounded multiplication and addition.
		x = s.previous + float64(0.62*(x-s.previous))
	}
	s.initialized = true
	s.previous = x
	// Math.round in JavaScript rounds negative ties toward positive infinity.
	return int(math.Floor(max(-1.0, min(1.0, x))*32767 + 0.5))
}

func (s *channelState) nibble(value int) byte {
	step := steps[s.index]
	diff := value - s.predictor
	code := 0
	if diff < 0 {
		code = 8
		diff = -diff
	}
	delta := step >> 3
	for mask := 4; mask > 0; mask >>= 1 {
		if diff >= step {
			code |= mask
			diff -= step
			delta += step
		}
		step >>= 1
	}
	if code&8 != 0 {
		delta = -delta
	}
	s.predictor = max(-32768, min(32767, s.predictor+delta))
	s.index = max(0, min(len(steps)-1, s.index+indexChanges[code&7]))
	return byte(code)
}
