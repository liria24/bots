//go:build cgo && !noopus

package speech

/*
#cgo pkg-config: opus
#include <opus/opus.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

static inline int set_opus_bitrate(OpusEncoder *enc, opus_int32 bitrate) {
	return opus_encoder_ctl(enc, OPUS_SET_BITRATE(bitrate));
}

static inline int set_opus_complexity(OpusEncoder *enc, opus_int32 complexity) {
	return opus_encoder_ctl(enc, OPUS_SET_COMPLEXITY(complexity));
}

static inline int set_opus_signal_voice(OpusEncoder *enc) {
	return opus_encoder_ctl(enc, OPUS_SET_SIGNAL(OPUS_SIGNAL_VOICE));
}

static inline int get_opus_complexity(OpusEncoder *enc, opus_int32 *out) {
	return opus_encoder_ctl(enc, OPUS_GET_COMPLEXITY(out));
}

static inline int get_opus_signal(OpusEncoder *enc, opus_int32 *out) {
	return opus_encoder_ctl(enc, OPUS_GET_SIGNAL(out));
}

static inline int reset_opus_encoder(OpusEncoder *enc) {
	return opus_encoder_ctl(enc, OPUS_RESET_STATE);
}

static inline void write_le32(unsigned char *dst, uint32_t v) {
	dst[0] = (unsigned char)(v & 0xffu);
	dst[1] = (unsigned char)((v >> 8) & 0xffu);
	dst[2] = (unsigned char)((v >> 16) & 0xffu);
	dst[3] = (unsigned char)((v >> 24) & 0xffu);
}

static inline int encode_f32_24k_mono_batch(
	OpusEncoder *enc,
	const float *samples,
	size_t n_samples,
	float gain,
	size_t max_frames,
	unsigned char *out_buf,
	size_t out_cap,
	size_t *out_written,
	size_t *out_frames
) {
	const size_t frame_samples = 480;
	const size_t max_pkt = 4000;
	float frame[480];
	size_t offset = 0;
	size_t pos = 0;
	size_t frames = 0;

	if (!(gain > 0.0f) || gain != gain) {
		gain = 0.0f;
	}

	while (frames < max_frames && offset < n_samples) {
		if (pos + 4 + max_pkt > out_cap) {
			break;
		}
		size_t remain = n_samples - offset;
		size_t copy_n = remain < frame_samples ? remain : frame_samples;
		if (gain == 0.0f) {
			memset(frame, 0, sizeof(frame));
		} else {
			for (size_t i = 0; i < copy_n; i++) {
				float s = samples[offset + i] * gain;
				if (s != s) {
					s = 0.0f;
				} else if (s > 1.0f) {
					s = 1.0f;
				} else if (s < -1.0f) {
					s = -1.0f;
				}
				frame[i] = s;
			}
			if (copy_n < frame_samples) {
				memset(frame + copy_n, 0, (frame_samples - copy_n) * sizeof(float));
			}
		}

		opus_int32 n = opus_encode_float(enc, frame, (int)frame_samples, out_buf + pos + 4, (opus_int32)max_pkt);
		if (n < 0) {
			*out_written = pos;
			*out_frames = frames;
			return (int)n;
		}
		write_le32(out_buf + pos, (uint32_t)n);
		pos += 4 + (size_t)n;
		offset += frame_samples;
		frames++;
	}

	*out_written = pos;
	*out_frames = frames;
	return 0;
}

static inline int encode_pcm_48k_batch(
	OpusEncoder *enc,
	const unsigned char *pcm,
	size_t pcm_bytes,
	int channels,
	size_t max_frames,
	unsigned char *out_buf,
	size_t out_cap,
	size_t *out_written,
	size_t *out_frames
) {
	const int frame_samples = 960;
	const size_t max_pkt = 4000;
	size_t frame_bytes = (size_t)frame_samples * (size_t)channels * 2;
	opus_int16 frame[960 * 2];
	size_t offset = 0;
	size_t pos = 0;
	size_t frames = 0;

	while (frames < max_frames && offset < pcm_bytes) {
		if (pos + 4 + max_pkt > out_cap) {
			break;
		}
		size_t remain = pcm_bytes - offset;
		if (remain >= frame_bytes) {
			memcpy(frame, pcm + offset, frame_bytes);
		} else {
			memset(frame, 0, frame_bytes);
			memcpy(frame, pcm + offset, remain);
		}

		opus_int32 n = opus_encode(enc, frame, frame_samples, out_buf + pos + 4, (opus_int32)max_pkt);
		if (n < 0) {
			*out_written = pos;
			*out_frames = frames;
			return (int)n;
		}
		write_le32(out_buf + pos, (uint32_t)n);
		pos += 4 + (size_t)n;
		offset += frame_bytes;
		frames++;
	}

	*out_written = pos;
	*out_frames = frames;
	return 0;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"unsafe"
)

const (
	opusFrameSamplesPerChannel = 960 // 20ms at 48kHz
	opusFrameSamples24k        = 480 // 20ms at 24kHz
	chibiOpusSampleRate        = 24000
	opusStereoChannels         = 2
	opusMonoChannels           = 1
	maxOpusPacketBytes         = 4000
	defaultOpusBitrate         = 64000
	defaultOpusBitrate24kMono  = 48000
	defaultOpusComplexity      = 5
	opusSignalVoice            = int(C.OPUS_SIGNAL_VOICE)
	opusMaxBatchFrames         = 100 // 2s max per CGO call
	opusEncoderPoolCap         = 4
)

func opusEncoderComplexity(enc *C.OpusEncoder) (int, error) {
	var val C.opus_int32
	if ctl := C.get_opus_complexity(enc, &val); ctl != C.OPUS_OK {
		return 0, fmt.Errorf("opus get complexity failed: code %d", int(ctl))
	}
	return int(val), nil
}

func opusEncoderSignal(enc *C.OpusEncoder) (int, error) {
	var val C.opus_int32
	if ctl := C.get_opus_signal(enc, &val); ctl != C.OPUS_OK {
		return 0, fmt.Errorf("opus get signal failed: code %d", int(ctl))
	}
	return int(val), nil
}

// OpusEncoder encodes PCM audio into 4-byte little-endian length-prefixed
// raw Opus frames compatible with disgo voice.NewOpusReader.
type OpusEncoder interface {
	EncodePCM48kStereo(pcm []byte) ([]byte, error)
	EncodePCM48kMono(pcm []byte) ([]byte, error)
	EncodeFloat32_24kMono(samples []float32, gain float64) ([]byte, error)
}

type cgoOpusEncoder struct {
	mu          sync.RWMutex
	closed      bool
	monoPool    chan *C.OpusEncoder
	stereoPool  chan *C.OpusEncoder
	mono24kPool chan *C.OpusEncoder
}

// NewOpusEncoder creates an in-process pooled libopus encoder via CGO.
func NewOpusEncoder() OpusEncoder {
	return &cgoOpusEncoder{
		monoPool:    make(chan *C.OpusEncoder, opusEncoderPoolCap),
		stereoPool:  make(chan *C.OpusEncoder, opusEncoderPoolCap),
		mono24kPool: make(chan *C.OpusEncoder, opusEncoderPoolCap),
	}
}

func (e *cgoOpusEncoder) poolFor(sampleRate, channels int) chan *C.OpusEncoder {
	if sampleRate == chibiOpusSampleRate && channels == opusMonoChannels {
		return e.mono24kPool
	}
	if channels == opusMonoChannels {
		return e.monoPool
	}
	return e.stereoPool
}

func (e *cgoOpusEncoder) acquire(sampleRate, channels int, application C.int, bitrate int) (*C.OpusEncoder, error) {
	pool := e.poolFor(sampleRate, channels)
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
	enc = C.opus_encoder_create(C.opus_int32(sampleRate), C.int(channels), application, &errCode)
	if errCode != C.OPUS_OK || enc == nil {
		return nil, fmt.Errorf("opus_encoder_create failed: code %d", int(errCode))
	}
	if ctl := C.set_opus_bitrate(enc, C.opus_int32(bitrate)); ctl != C.OPUS_OK {
		C.opus_encoder_destroy(enc)
		return nil, fmt.Errorf("opus set bitrate failed: code %d", int(ctl))
	}
	if ctl := C.set_opus_complexity(enc, C.opus_int32(defaultOpusComplexity)); ctl != C.OPUS_OK {
		C.opus_encoder_destroy(enc)
		return nil, fmt.Errorf("opus set complexity failed: code %d", int(ctl))
	}
	if ctl := C.set_opus_signal_voice(enc); ctl != C.OPUS_OK {
		C.opus_encoder_destroy(enc)
		return nil, fmt.Errorf("opus set signal voice failed: code %d", int(ctl))
	}
	return enc, nil
}

func (e *cgoOpusEncoder) release(sampleRate, channels int, enc *C.OpusEncoder) {
	if enc == nil {
		return
	}
	pool := e.poolFor(sampleRate, channels)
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
	for _, pool := range []chan *C.OpusEncoder{e.monoPool, e.stereoPool, e.mono24kPool} {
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

	enc, err := e.acquire(ExpectedSampleRate, channels, application, defaultOpusBitrate)
	if err != nil {
		return nil, err
	}
	defer e.release(ExpectedSampleRate, channels, enc)

	frameBytes := opusFrameSamplesPerChannel * channels * 2
	numFrames := (len(pcm) + frameBytes - 1) / frameBytes
	minFree := maxOpusPacketBytes + 4
	out := make([]byte, 0, max(numFrames*160+minFree, minFree))

	for offset := 0; offset < len(pcm); {
		if cap(out)-len(out) < minFree {
			remFrames := (len(pcm) - offset + frameBytes - 1) / frameBytes
			grown := make([]byte, len(out), len(out)+max(remFrames*160+minFree, minFree))
			copy(grown, out)
			out = grown
		}
		tail := out[len(out):cap(out)]
		var written C.size_t
		var frames C.size_t
		rc := C.encode_pcm_48k_batch(
			enc,
			(*C.uchar)(unsafe.Pointer(&pcm[offset])),
			C.size_t(len(pcm)-offset),
			C.int(channels),
			C.size_t(opusMaxBatchFrames),
			(*C.uchar)(unsafe.Pointer(&tail[0])),
			C.size_t(len(tail)),
			&written,
			&frames,
		)
		runtime.KeepAlive(pcm)
		runtime.KeepAlive(out)
		if rc != 0 {
			return nil, fmt.Errorf("opus_encode failed: code %d", int(rc))
		}
		if frames == 0 {
			return nil, errors.New("opus: batch encode produced zero frames")
		}
		out = out[:len(out)+int(written)]
		offset += int(frames) * frameBytes
	}
	return out, nil
}

func (e *cgoOpusEncoder) EncodeFloat32_24kMono(samples []float32, gain float64) ([]byte, error) {
	if len(samples) == 0 {
		return nil, errors.New("opus: empty float32 buffer")
	}

	enc, err := e.acquire(chibiOpusSampleRate, opusMonoChannels, C.OPUS_APPLICATION_AUDIO, defaultOpusBitrate24kMono)
	if err != nil {
		return nil, err
	}
	defer e.release(chibiOpusSampleRate, opusMonoChannels, enc)

	fGain := float32(0)
	if gain > 0 && !math.IsNaN(gain) && !math.IsInf(gain, 0) {
		fGain = float32(gain)
	}

	numFrames := (len(samples) + opusFrameSamples24k - 1) / opusFrameSamples24k
	minFree := maxOpusPacketBytes + 4
	out := make([]byte, 0, max(numFrames*160+minFree, minFree))

	for sampleOffset := 0; sampleOffset < len(samples); {
		if cap(out)-len(out) < minFree {
			remFrames := (len(samples) - sampleOffset + opusFrameSamples24k - 1) / opusFrameSamples24k
			grown := make([]byte, len(out), len(out)+max(remFrames*160+minFree, minFree))
			copy(grown, out)
			out = grown
		}
		tail := out[len(out):cap(out)]
		var written C.size_t
		var frames C.size_t
		rc := C.encode_f32_24k_mono_batch(
			enc,
			(*C.float)(unsafe.Pointer(&samples[sampleOffset])),
			C.size_t(len(samples)-sampleOffset),
			C.float(fGain),
			C.size_t(opusMaxBatchFrames),
			(*C.uchar)(unsafe.Pointer(&tail[0])),
			C.size_t(len(tail)),
			&written,
			&frames,
		)
		runtime.KeepAlive(samples)
		runtime.KeepAlive(out)
		if rc != 0 {
			return nil, fmt.Errorf("opus_encode_float failed: code %d", int(rc))
		}
		if frames == 0 {
			return nil, errors.New("opus: float32 batch encode produced zero frames")
		}
		out = out[:len(out)+int(written)]
		sampleOffset += int(frames) * opusFrameSamples24k
	}
	return out, nil
}
