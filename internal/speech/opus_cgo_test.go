//go:build cgo && !noopus

package speech

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/disgoorg/disgo/voice"
)

func TestCGOOpusEncoderMonoAndStereo(t *testing.T) {
	enc := NewOpusEncoder()

	// Exact 1 frame + partial frame for 48 kHz mono (1920 + 200 bytes -> 2 Opus frames).
	monoPCM := make([]byte, 1920+200)
	for i := 0; i < len(monoPCM); i += 2 {
		binary.LittleEndian.PutUint16(monoPCM[i:i+2], uint16(int16((i%64)*100)))
	}
	monoBlob, err := enc.EncodePCM48kMono(monoPCM)
	if err != nil {
		t.Fatalf("EncodePCM48kMono: %v", err)
	}
	if count := countOpusFrames(t, monoBlob); count != 2 {
		t.Fatalf("expected 2 mono opus frames, got %d", count)
	}

	// Exact 1 frame for 48 kHz stereo (3840 bytes -> 1 Opus frame).
	stereoPCM := make([]byte, 3840)
	stereoBlob, err := enc.EncodePCM48kStereo(stereoPCM)
	if err != nil {
		t.Fatalf("EncodePCM48kStereo: %v", err)
	}
	if count := countOpusFrames(t, stereoBlob); count != 1 {
		t.Fatalf("expected 1 stereo opus frame, got %d", count)
	}
}

func countOpusFrames(t *testing.T, blob []byte) int {
	t.Helper()
	r := voice.NewOpusReader(bytes.NewReader(blob))
	defer r.Close()
	count := 0
	for {
		frame, err := r.ProvideOpusFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return count
			}
			t.Fatalf("ProvideOpusFrame failed at %d: %v", count, err)
		}
		if len(frame) == 0 {
			t.Fatalf("empty opus frame at %d", count)
		}
		count++
	}
}
