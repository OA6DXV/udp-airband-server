package audio

/*
#cgo linux LDFLAGS: -l:libopus.so.0
#cgo !linux LDFLAGS: -lopus
#include <stdint.h>
#include <stddef.h>

// libopus0 supplies the runtime ABI, without requiring libopus-dev headers.
typedef struct OpusEncoder OpusEncoder;
extern OpusEncoder *opus_encoder_create(int32_t, int, int, int *);
extern void opus_encoder_destroy(OpusEncoder *);
extern int opus_encoder_ctl(OpusEncoder *, int, ...);
extern int opus_encode_float(OpusEncoder *, const float *, int, unsigned char *, int32_t);
extern const char *opus_strerror(int);

enum { OPUS_APPLICATION_VOIP = 2048, OPUS_SET_BITRATE = 4002, OPUS_GET_LOOKAHEAD = 4027, OPUS_SET_FORCE_CHANNELS = 4022 };
static OpusEncoder *configure(int rate, int channels, int bitrate, int *lookahead, int *status) {
    OpusEncoder *e = opus_encoder_create(rate, channels, OPUS_APPLICATION_VOIP, status);
    if (!e) return NULL;
    *status = opus_encoder_ctl(e, OPUS_SET_BITRATE, bitrate);
    if (*status == 0) *status = opus_encoder_ctl(e, OPUS_GET_LOOKAHEAD, lookahead);
    if (*status == 0 && channels == 2)
        *status = opus_encoder_ctl(e, OPUS_SET_FORCE_CHANNELS, 2);
    if (*status != 0) {
        opus_encoder_destroy(e);
        return NULL;
    }
    return e;
}
*/
import "C"

import "fmt"

// Only the owning Receiver can access the codec, under its media lock.
type opusEncoder struct {
	ptr                *C.OpusEncoder
	samples, lookahead int
	frame              []float32
	packet             []byte
}

func newOpusEncoder(rate, channels int) (*opusEncoder, error) {
	if !SupportsOpus(rate, channels) {
		return nil, fmt.Errorf("unsupported Opus format: %d Hz, %d channels", rate, channels)
	}
	var status, lookahead C.int
	ptr := C.configure(C.int(rate), C.int(channels), C.int(OpusBitrate(rate, channels)), &lookahead, &status)
	if ptr == nil {
		return nil, fmt.Errorf("configure libopus: %s", C.GoString(C.opus_strerror(status)))
	}
	return &opusEncoder{ptr: ptr, samples: rate / 50, lookahead: int(lookahead),
		frame: make([]float32, rate/50*channels), packet: make([]byte, 4000)}, nil
}

func (e *opusEncoder) close() {
	C.opus_encoder_destroy(e.ptr)
	e.ptr = nil
}

// The packet storage is reused on the next call. The transport copies each
// encoded payload into its own immutable frame before broadcasting.
func (e *opusEncoder) encode() ([]byte, error) {
	n := C.opus_encode_float(e.ptr, (*C.float)(&e.frame[0]), C.int(e.samples),
		(*C.uchar)(&e.packet[0]), C.int32_t(len(e.packet)))
	if n < 0 {
		return nil, fmt.Errorf("encode libopus: %s", C.GoString(C.opus_strerror(n)))
	}
	return e.packet[:n], nil
}
