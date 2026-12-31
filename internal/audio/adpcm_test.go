package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func TestPeak(t *testing.T) {
	var b []byte
	for _, v := range []float32{0, 0.125, -0.75, float32(math.NaN()), float32(math.Inf(-1))} {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v))
	}
	if got := Peak(b); got != 0.75 {
		t.Fatalf("peak %v", got)
	}
	if Peak(binary.LittleEndian.AppendUint32(b, math.Float32bits(1.25))) != 1 {
		t.Fatal("unclipped peak")
	}
}

func TestBurstState(t *testing.T) {
	start := time.Unix(42, 0)
	pcm := make([]byte, 4*2*9)
	for i := 0; i < len(pcm); i += 8 {
		binary.LittleEndian.PutUint32(pcm[i:], math.Float32bits(.9))
		binary.LittleEndian.PutUint32(pcm[i+4:], math.Float32bits(-.9))
	}
	for _, gap := range []time.Duration{500 * time.Millisecond, 501 * time.Millisecond} {
		e := NewEncoder(8000, 2, 40, 0)
		if len(e.Append(nil, pcm[:4], start)) != 0 {
			t.Fatal("partial stereo frame accepted")
		}
		e.Append(nil, pcm, start)
		silence := make([]byte, len(pcm))
		got := e.Append(nil, silence, start.Add(gap))
		fresh := NewEncoder(8000, 2, 40, 1).Append(nil, silence, start)
		if bytes.Equal(got, fresh) != (gap > 500*time.Millisecond) {
			t.Errorf("wrong filter state at %v", gap)
		}
		if binary.LittleEndian.Uint32(got[12:]) != 1 {
			t.Fatal("sequence lost")
		}
	}
}
