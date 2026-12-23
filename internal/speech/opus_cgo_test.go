//go:build cgo && !noopus

package speech

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func countLE32OpusFrames(t *testing.T, blob []byte) int {
	t.Helper()
	if err := validateLE32OpusStream(blob); err != nil {
		t.Fatalf("invalid LE32 opus stream: %v", err)
	}
	offset := 0
	frames := 0
	for offset < len(blob) {
		pktLen := int(binary.LittleEndian.Uint32(blob[offset : offset+4]))
		offset += 4 + pktLen
		frames++
	}
	return frames
}

func TestCGOOpusEncoderPoolReuseResetAndClose(t *testing.T) {
	enc := NewOpusEncoder().(*cgoOpusEncoder)
	defer func() { _ = enc.Close() }()

	// Build 2x 20ms mono 48kHz PCM frames (one loud tone-like square wave, one silence).
	frameBytes := opusFrameSamplesPerChannel * opusMonoChannels * 2
	loud := make([]byte, frameBytes*2)
	for i := 0; i+1 < len(loud); i += 2 {
		v := int16(8000)
		if (i/64)%2 == 0 {
			v = -8000
		}
		binary.LittleEndian.PutUint16(loud[i:i+2], uint16(v))
	}
	silence := make([]byte, frameBytes*2)

	// Encode silence on a fresh encoder as reference.
	refSilence, err := enc.EncodePCM48kMono(silence)
	if err != nil || len(refSilence) == 0 {
		t.Fatalf("reference silence encode failed: %v", err)
	}
	if len(enc.monoPool) != 1 {
		t.Fatalf("expected 1 pooled mono encoder after encode, got %d", len(enc.monoPool))
	}

	// Dirty the pooled encoder with loud PCM, then encode silence again -> OPUS_RESET_STATE must match fresh encoder output.
	if _, err := enc.EncodePCM48kMono(loud); err != nil {
		t.Fatalf("loud encode failed: %v", err)
	}
	afterReset, err := enc.EncodePCM48kMono(silence)
	if err != nil {
		t.Fatalf("silence after reset failed: %v", err)
	}
	if !bytes.Equal(refSilence, afterReset) {
		t.Fatalf("expected OPUS_RESET_STATE to match fresh encoder output (len %d vs %d)", len(refSilence), len(afterReset))
	}
	if len(enc.monoPool) != 1 {
		t.Fatalf("expected pooled mono encoder reused (pool len 1), got %d", len(enc.monoPool))
	}

	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(enc.monoPool) != 0 || len(enc.stereoPool) != 0 || len(enc.mono24kPool) != 0 {
		t.Fatalf("expected empty pools after Close, got mono=%d stereo=%d mono24k=%d",
			len(enc.monoPool), len(enc.stereoPool), len(enc.mono24kPool))
	}
}

func TestCGOOpusEncoder24kFloatBatchComplexitySignalAndClose(t *testing.T) {
	enc := NewOpusEncoder().(*cgoOpusEncoder)
	defer func() { _ = enc.Close() }()

	// Verify OPUS_SET_COMPLEXITY(defaultOpusComplexity) and OPUS_SET_SIGNAL(OPUS_SIGNAL_VOICE) across all 3 encoder pools.
	if _, err := enc.EncodePCM48kMono(make([]byte, opusFrameSamplesPerChannel*2)); err != nil {
		t.Fatalf("warm 48k mono: %v", err)
	}
	if _, err := enc.EncodePCM48kStereo(make([]byte, opusFrameSamplesPerChannel*2*2)); err != nil {
		t.Fatalf("warm 48k stereo: %v", err)
	}
	if _, err := enc.EncodeFloat32_24kMono(make([]float32, opusFrameSamples24k), 1.0); err != nil {
		t.Fatalf("warm 24k mono: %v", err)
	}

	for _, pool := range []struct {
		name string
		ch   int
		rate int
	}{
		{"48k mono", opusMonoChannels, ExpectedSampleRate},
		{"48k stereo", opusStereoChannels, ExpectedSampleRate},
		{"24k mono", opusMonoChannels, chibiOpusSampleRate},
	} {
		p := enc.poolFor(pool.rate, pool.ch)
		rawEnc := <-p
		comp, err := opusEncoderComplexity(rawEnc)
		if err != nil || comp != defaultOpusComplexity {
			p <- rawEnc
			t.Fatalf("%s complexity = %d err=%v, want %d", pool.name, comp, err, defaultOpusComplexity)
		}
		sig, err := opusEncoderSignal(rawEnc)
		if err != nil || sig != opusSignalVoice {
			p <- rawEnc
			t.Fatalf("%s signal = %d err=%v, want %d", pool.name, sig, err, opusSignalVoice)
		}
		p <- rawEnc
	}

	// Encode >2.2s audio (110 full frames + 123 tail samples = 111 frames) -> forces >1 batch call.
	totalSamples := 110*opusFrameSamples24k + 123
	wave := make([]float32, totalSamples)
	for i := range wave {
		wave[i] = float32(0.4 * math.Sin(2*math.Pi*440*float64(i)/float64(chibiOpusSampleRate)))
	}
	blob, err := enc.EncodeFloat32_24kMono(wave, 1.0)
	if err != nil {
		t.Fatalf("EncodeFloat32_24kMono multi-batch failed: %v", err)
	}
	if gotFrames := countLE32OpusFrames(t, blob); gotFrames != 111 {
		t.Fatalf("expected 111 frames, got %d", gotFrames)
	}

	// Clamping + NaN + zero/negative/NaN gain handling.
	hot := []float32{2.5, -2.5, float32(math.NaN()), 0.5}
	hotBlob, err := enc.EncodeFloat32_24kMono(hot, 1.0)
	if err != nil {
		t.Fatalf("EncodeFloat32_24kMono hot clamp failed: %v", err)
	}
	if gotFrames := countLE32OpusFrames(t, hotBlob); gotFrames != 1 {
		t.Fatalf("expected 1 frame for hot clamp, got %d", gotFrames)
	}

	silence := make([]float32, opusFrameSamples24k*2)
	refZero, err := enc.EncodeFloat32_24kMono(silence, 1.0)
	if err != nil {
		t.Fatalf("refZero failed: %v", err)
	}
	for _, g := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		got, err := enc.EncodeFloat32_24kMono(wave[:opusFrameSamples24k*2], g)
		if err != nil {
			t.Fatalf("EncodeFloat32_24kMono gain=%v failed: %v", g, err)
		}
		if !bytes.Equal(refZero, got) {
			t.Fatalf("expected gain=%v to encode identically to silence (len %d vs %d)", g, len(got), len(refZero))
		}
	}

	// Pool reuse + OPUS_RESET_STATE determinism.
	if len(enc.mono24kPool) != 1 {
		t.Fatalf("expected 1 pooled 24k mono encoder, got %d", len(enc.mono24kPool))
	}
	if _, err := enc.EncodeFloat32_24kMono(wave[:opusFrameSamples24k*2], 1.0); err != nil {
		t.Fatalf("dirty 24k encoder: %v", err)
	}
	afterReset, err := enc.EncodeFloat32_24kMono(silence, 1.0)
	if err != nil {
		t.Fatalf("silence after reset 24k failed: %v", err)
	}
	if !bytes.Equal(refZero, afterReset) {
		t.Fatalf("expected 24k OPUS_RESET_STATE to match fresh silence output")
	}

	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(enc.monoPool) != 0 || len(enc.stereoPool) != 0 || len(enc.mono24kPool) != 0 || len(enc.dec24kPool) != 0 {
		t.Fatalf("expected all pools empty after Close, got mono=%d stereo=%d mono24k=%d dec24k=%d",
			len(enc.monoPool), len(enc.stereoPool), len(enc.mono24kPool), len(enc.dec24kPool))
	}
}

func TestCGOOpusRescale24kMono(t *testing.T) {
	enc := NewOpusEncoder().(*cgoOpusEncoder)
	defer func() { _ = enc.Close() }()

	if _, ok := any(enc).(OpusRescaler); !ok {
		t.Fatal("expected *cgoOpusEncoder to implement OpusRescaler")
	}

	// Build a 10-frame (200ms) 24kHz mono 440Hz sine wave at 0.4 amplitude.
	totalSamples := 10 * opusFrameSamples24k
	wave := make([]float32, totalSamples)
	for i := range wave {
		wave[i] = float32(0.4 * math.Sin(2*math.Pi*440*float64(i)/float64(chibiOpusSampleRate)))
	}
	baseBlob, err := enc.EncodeFloat32_24kMono(wave, 1.0)
	if err != nil {
		t.Fatalf("EncodeFloat32_24kMono: %v", err)
	}
	baseFrames := countLE32OpusFrames(t, baseBlob)
	if baseFrames != 10 {
		t.Fatalf("expected 10 base frames, got %d", baseFrames)
	}

	// Unity gain fast path returns exact identical bytes without allocating decoder.
	sameBlob, err := enc.RescaleOpus24kMono(baseBlob, 1.0)
	if err != nil || !bytes.Equal(sameBlob, baseBlob) {
		t.Fatalf("expected unity gain fast path identical bytes, err=%v", err)
	}

	// Half gain & 1.5x gain preserve frame count and decode cleanly.
	halfBlob, err := enc.RescaleOpus24kMono(baseBlob, 0.5)
	if err != nil {
		t.Fatalf("RescaleOpus24kMono(0.5): %v", err)
	}
	if got := countLE32OpusFrames(t, halfBlob); got != baseFrames {
		t.Fatalf("half gain frame count = %d, want %d", got, baseFrames)
	}
	if bytes.Equal(halfBlob, baseBlob) {
		t.Fatal("expected 0.5x rescaled opus stream to differ from base stream")
	}

	boostBlob, err := enc.RescaleOpus24kMono(baseBlob, 1.5)
	if err != nil {
		t.Fatalf("RescaleOpus24kMono(1.5): %v", err)
	}
	if got := countLE32OpusFrames(t, boostBlob); got != baseFrames {
		t.Fatalf("1.5x gain frame count = %d, want %d", got, baseFrames)
	}

	zeroBlob, err := enc.RescaleOpus24kMono(baseBlob, 0)
	if err != nil {
		t.Fatalf("RescaleOpus24kMono(0): %v", err)
	}
	if got := countLE32OpusFrames(t, zeroBlob); got != baseFrames {
		t.Fatalf("zero gain frame count = %d, want %d", got, baseFrames)
	}

	if len(enc.dec24kPool) != 1 || len(enc.mono24kPool) != 1 {
		t.Fatalf("expected pooled decoder & 24k encoder reused (len 1 each), got dec=%d enc=%d",
			len(enc.dec24kPool), len(enc.mono24kPool))
	}

	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(enc.dec24kPool) != 0 || len(enc.mono24kPool) != 0 {
		t.Fatalf("expected pools drained after Close, got dec=%d enc=%d", len(enc.dec24kPool), len(enc.mono24kPool))
	}
}
