//go:build cgo && !noopus

package speech

/*
#cgo pkg-config: opus
#include <opus/opus.h>

static inline int set_opus_bitrate(OpusEncoder *enc, opus_int32 bitrate) {
	return opus_encoder_ctl(enc, OPUS_SET_BITRATE(bitrate));
}

static inline int reset_opus_encoder(OpusEncoder *enc) {
	return opus_encoder_ctl(enc, OPUS_RESET_STATE);
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

const (
	opusFrameSamplesPerChannel = 960 // 20ms at 48kHz
	opusStereoChannels         = 2
	opusMonoChannels           = 1
	maxOpusPacketBytes         = 4000
	defaultOpusBitrate         = 64000
	opusEncoderPoolCap         = 4
)

// OpusEncoder encodes 48 kHz 16-bit PCM bytes into 4-byte little-endian length-prefixed
// raw Opus frames compatible with disgo voice.NewOpusReader.
type OpusEncoder interface {
	EncodePCM48kStereo(pcm []byte) ([]byte, error)
	EncodePCM48kMono(pcm []byte) ([]byte, error)
}

type cgoOpusEncoder struct {
	mu         sync.RWMutex
	closed     bool
	monoPool   chan *C.OpusEncoder
	stereoPool chan *C.OpusEncoder
}

// NewOpusEncoder creates an in-process pooled libopus encoder via CGO.
func NewOpusEncoder() OpusEncoder {
	return &cgoOpusEncoder{
		monoPool:   make(chan *C.OpusEncoder, opusEncoderPoolCap),
		stereoPool: make(chan *C.OpusEncoder, opusEncoderPoolCap),
	}
}

func (e *cgoOpusEncoder) poolFor(channels int) chan *C.OpusEncoder {
	if channels == opusMonoChannels {
		return e.monoPool
	}
	return e.stereoPool
}

func (e *cgoOpusEncoder) acquire(channels int, application C.int) (*C.OpusEncoder, error) {
	pool := e.poolFor(channels)
	e.mu.RLock()
	closed := e.closed
	var enc *C.OpusEncoder
	if !closed {
		select {
		case enc = <-pool:
		default:
		}
	}
	e.mu.RUnlock()

	if enc != nil {
		if ctl := C.reset_opus_encoder(enc); ctl == C.OPUS_OK {
			return enc, nil
		}
		C.opus_encoder_destroy(enc)
	}

	var errCode C.int
	enc = C.opus_encoder_create(C.opus_int32(ExpectedSampleRate), C.int(channels), application, &errCode)
	if errCode != C.OPUS_OK || enc == nil {
		return nil, fmt.Errorf("opus_encoder_create failed: code %d", int(errCode))
	}
	if ctl := C.set_opus_bitrate(enc, C.opus_int32(defaultOpusBitrate)); ctl != C.OPUS_OK {
		C.opus_encoder_destroy(enc)
		return nil, fmt.Errorf("opus set bitrate failed: code %d", int(ctl))
	}
	return enc, nil
}

func (e *cgoOpusEncoder) release(channels int, enc *C.OpusEncoder) {
	if enc == nil {
		return
	}
	pool := e.poolFor(channels)
	e.mu.RLock()
	if !e.closed {
		select {
		case pool <- enc:
			e.mu.RUnlock()
			return
		default:
		}
	}
	e.mu.RUnlock()
	C.opus_encoder_destroy(enc)
}

// Close destroys all pooled libopus encoder instances.
func (e *cgoOpusEncoder) Close() error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	for _, pool := range []chan *C.OpusEncoder{e.monoPool, e.stereoPool} {
		for {
			select {
			case enc := <-pool:
				C.opus_encoder_destroy(enc)
			default:
				goto nextPool
			}
		}
	nextPool:
	}
	return nil
}

func (e *cgoOpusEncoder) EncodePCM48kStereo(pcm []byte) ([]byte, error) {
	return e.encodePCM48k(pcm, opusStereoChannels, C.OPUS_APPLICATION_VOIP)
}

func (e *cgoOpusEncoder) EncodePCM48kMono(pcm []byte) ([]byte, error) {
	return e.encodePCM48k(pcm, opusMonoChannels, C.OPUS_APPLICATION_AUDIO)
}

func (e *cgoOpusEncoder) encodePCM48k(pcm []byte, channels int, application C.int) ([]byte, error) {
	if len(pcm) == 0 {
		return nil, errors.New("opus: empty PCM buffer")
	}

	enc, err := e.acquire(channels, application)
	if err != nil {
		return nil, err
	}
	defer e.release(channels, enc)

	frameBytes := opusFrameSamplesPerChannel * channels * 2
	var frameBuf [opusFrameSamplesPerChannel * opusStereoChannels * 2]byte
	var packetBuf [maxOpusPacketBytes]byte
	var lenPrefix [4]byte
	var out bytes.Buffer
	numFrames := (len(pcm) + frameBytes - 1) / frameBytes
	out.Grow(numFrames*160 + 64)

	for offset := 0; offset < len(pcm); offset += frameBytes {
		end := offset + frameBytes
		var framePtr *C.opus_int16
		if end <= len(pcm) {
			framePtr = (*C.opus_int16)(unsafe.Pointer(&pcm[offset]))
		} else {
			tail := frameBuf[:frameBytes]
			clear(tail)
			copy(tail, pcm[offset:])
			framePtr = (*C.opus_int16)(unsafe.Pointer(&tail[0]))
		}

		n := C.opus_encode(
			enc,
			framePtr,
			C.int(opusFrameSamplesPerChannel),
			(*C.uchar)(unsafe.Pointer(&packetBuf[0])),
			C.opus_int32(len(packetBuf)),
		)
		if n < 0 {
			return nil, fmt.Errorf("opus_encode failed: code %d", int(n))
		}

		binary.LittleEndian.PutUint32(lenPrefix[:], uint32(n))
		out.Write(lenPrefix[:])
		out.Write(packetBuf[:int(n)])
	}
	return out.Bytes(), nil
}
