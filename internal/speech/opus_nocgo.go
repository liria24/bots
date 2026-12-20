//go:build !cgo || noopus

package speech

import "errors"

const maxOpusPacketBytes = 4000

// OpusEncoder encodes PCM audio into 4-byte little-endian length-prefixed
// raw Opus frames compatible with disgo voice.NewOpusReader.
type OpusEncoder interface {
	EncodePCM48kStereo(pcm []byte) ([]byte, error)
	EncodePCM48kMono(pcm []byte) ([]byte, error)
	EncodeFloat32_24kMono(samples []float32, gain float64) ([]byte, error)
}

type noopOpusEncoder struct{}

// NewOpusEncoder returns a fallback encoder when built without CGO/libopus.
func NewOpusEncoder() OpusEncoder {
	return &noopOpusEncoder{}
}

func (*noopOpusEncoder) EncodePCM48kStereo(_ []byte) ([]byte, error) {
	return nil, errors.New("opus: built without CGO/libopus; rebuild with CGO_ENABLED=1 and libopus-dev")
}

func (*noopOpusEncoder) EncodePCM48kMono(_ []byte) ([]byte, error) {
	return nil, errors.New("opus: built without CGO/libopus; rebuild with CGO_ENABLED=1 and libopus-dev")
}

func (*noopOpusEncoder) EncodeFloat32_24kMono(_ []float32, _ float64) ([]byte, error) {
	return nil, errors.New("opus: built without CGO/libopus; rebuild with CGO_ENABLED=1 and libopus-dev")
}
