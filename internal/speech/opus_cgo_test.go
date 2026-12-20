//go:build cgo && !noopus

package speech

import (
	"bytes"
	"encoding/binary"
	"testing"
)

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
	if len(enc.monoPool) != 0 || len(enc.stereoPool) != 0 {
		t.Fatalf("expected empty pools after Close, got mono=%d stereo=%d", len(enc.monoPool), len(enc.stereoPool))
	}
}
