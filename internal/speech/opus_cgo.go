//go:build cgo && !noopus

package speech

/*
#cgo pkg-config: opus
#include <opus/opus.h>

static inline int set_opus_bitrate(OpusEncoder *enc, opus_int32 bitrate) {
	return opus_encoder_ctl(enc, OPUS_SET_BITRATE(bitrate));
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"
)

const (
	opusFrameSamplesPerChannel = 960 // 20ms at 48kHz
	opusStereoChannels         = 2
	opusMonoChannels           = 1
	maxOpusPacketBytes         = 4000
	defaultOpusBitrate         = 64000
)

// OpusEncoder encodes 48 kHz 16-bit PCM bytes into 4-byte little-endian length-prefixed
// raw Opus frames compatible with disgo voice.NewOpusReader.
type OpusEncoder interface {
	EncodePCM48kStereo(pcm []byte) ([]byte, error)
	EncodePCM48kMono(pcm []byte) ([]byte, error)
}

type cgoOpusEncoder struct{}

// NewOpusEncoder creates an in-process libopus encoder via CGO.
func NewOpusEncoder() OpusEncoder {
	return &cgoOpusEncoder{}
}

func (e *cgoOpusEncoder) EncodePCM48kStereo(pcm []byte) ([]byte, error) {
	return encodePCM48k(pcm, opusStereoChannels, C.OPUS_APPLICATION_VOIP)
}

func (e *cgoOpusEncoder) EncodePCM48kMono(pcm []byte) ([]byte, error) {
	return encodePCM48k(pcm, opusMonoChannels, C.OPUS_APPLICATION_AUDIO)
}

func encodePCM48k(pcm []byte, channels int, application C.int) ([]byte, error) {
	if len(pcm) == 0 {
		return nil, errors.New("opus: empty PCM buffer")
	}

	var errCode C.int
	enc := C.opus_encoder_create(C.opus_int32(ExpectedSampleRate), C.int(channels), application, &errCode)
	if errCode != C.OPUS_OK || enc == nil {
		return nil, fmt.Errorf("opus_encoder_create failed: code %d", int(errCode))
	}
	defer C.opus_encoder_destroy(enc)

	if ctl := C.set_opus_bitrate(enc, C.opus_int32(defaultOpusBitrate)); ctl != C.OPUS_OK {
		return nil, fmt.Errorf("opus set bitrate failed: code %d", int(ctl))
	}

	frameBytes := opusFrameSamplesPerChannel * channels * 2
	frameBuf := make([]byte, frameBytes)
	var packetBuf [maxOpusPacketBytes]byte
	var lenPrefix [4]byte
	var out bytes.Buffer

	for offset := 0; offset < len(pcm); offset += frameBytes {
		end := offset + frameBytes
		var framePtr *C.opus_int16
		if end <= len(pcm) {
			framePtr = (*C.opus_int16)(unsafe.Pointer(&pcm[offset]))
		} else {
			clear(frameBuf)
			copy(frameBuf, pcm[offset:])
			framePtr = (*C.opus_int16)(unsafe.Pointer(&frameBuf[0]))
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
