//go:build nodeparity

package audio

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Optional regression against the original encoders. Requires npm ci to build
// the Node reference addon. Run with go test -tags=nodeparity ./internal/audio.
func TestNodeParity(t *testing.T) {
	for _, rate := range []int{8000, 16000} {
		for _, channels := range []int{1, 2} {
			t.Run(fmt.Sprintf("%dHz/%dch", rate, channels), func(t *testing.T) {
				total := 101*(rate/50) - 1
				input := signalPCM(total, channels)
				r := receiver(t, rate, channels, nil)
				adpcm, _ := collect(t, r, "adpcm")
				opus, _ := collect(t, r, "opus-live")

				// Mix packet boundaries that split a block, align exactly, or
				// carry several blocks at once. Deliver a single burst.
				sizes := []int{1, 10, 150, 160, 161, 3, 10, 512, 1000, 11, 1000}
				var pieces []string
				now := time.Now()
				stride := 4 * channels
				for start := 0; start < total; {
					count := min(sizes[len(pieces)%len(sizes)], total-start)
					pieces = append(pieces, strconv.Itoa(count))
					r.distribute(input[stride*start:stride*(start+count)], now)
					start += count
				}
				r.mu.Lock()
				if !r.opus.end.IsZero() {
					r.finishBurst()
				}
				r.mu.Unlock()

				cmd := exec.Command("node", "-e", nodeReference, strconv.Itoa(rate), strconv.Itoa(channels), strings.Join(pieces, ","))
				cmd.Stdin = bytes.NewReader(input)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("Node reference: %v\n%s", err, out)
				}
				expected := strings.Fields(string(out))
				if got := len(adpcm) + len(opus); got != len(expected) {
					t.Fatalf("want %d frames, received %d", len(expected), got)
				}
				t.Logf("ADP1=%d OPC1=1 OPU2=%d", len(adpcm), len(opus)-1)
				for i, s := range expected {
					want, err := hex.DecodeString(s)
					if err != nil {
						t.Fatal(err)
					}
					var got []byte
					if len(adpcm) > 0 {
						got = packet(t, adpcm)
					} else {
						got = packet(t, opus)
					}
					// The two backends have different monotonic clocks. Only
					// ignore the absolute timestamp, tested in TestSharedOpusBurst.
					if string(want[:4]) == "OPU2" {
						copy(want[8:16], got[8:16])
					}
					if !bytes.Equal(got, want) {
						t.Fatalf("frame %d differs: %x vs %x", i, got, want)
					}
				}
			})
		}
	}
}

const nodeReference = `
const { createSharedOpus } = require('../../lib/compressed/shared-opus');
const { encodeAdpcmFrames } = require('../../lib/compressed/adpcm');
const [rate, channels, sizes] = process.argv.slice(1);
const stream = { sampleRate: Number(rate), channels: Number(channels), adpcmSequence: 0 };
const input = require('node:fs').readFileSync(0);
const frames = [];
let drain;
const shared = createSharedOpus({
  now: () => 0,
  setTimer(fn) { drain = fn; return fn; },
  clearTimer() {},
  sendWsBinary(_, b) { frames.push(b.toString('hex')); return true; }
});
shared.attach(stream, { socket: {} });
let offset = 0;
for (const n of sizes.split(',').map(Number)) {
  const block = input.subarray(offset, offset + 4 * channels * n);
  offset += block.length;
  for (const b of encodeAdpcmFrames(stream, block, 40)) console.log(b.toString('hex'));
  shared.writeInput(stream, block);
}
drain();
shared.closeStream(stream);
for (const b of frames) console.log(b);
`
