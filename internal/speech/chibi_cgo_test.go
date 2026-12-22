//go:build cgo && !nochibi

package speech

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestChibiCGOIntegrationLoadSynthesizeUnloadReload(t *testing.T) {
	modelsDir := cmp.Or(os.Getenv("CHIBI_MODELS_DIR"), DefaultChibiModelsDir)
	if _, err := os.Stat(filepath.Join(modelsDir, DefaultChibiTTSFile)); err != nil {
		t.Skipf("chibi models not present in %s: %v", modelsDir, err)
	}

	enc := NewOpusEncoder()
	p := NewChibiProvider(ChibiConfig{
		ModelsDir:      modelsDir,
		IdleTTL:        5 * time.Minute,
		StopGrace:      15 * time.Second,
		MaxConcurrency: 2,
		OpusEncoder:    enc,
	}, nil)
	defer func() {
		_ = p.Close()
		if cl, ok := enc.(interface{ Close() error }); ok {
			_ = cl.Close()
		}
	}()

	if p.IsLoaded() {
		t.Fatal("expected ChibiProvider unloaded before first synthesis")
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, tc := range []struct {
		voice string
		text  string
	}{
		{"mio", "本日は1/4の確率で晴れです。"},
		{"yamato", "Chibi-TTSのテスト音声です。"},
	} {
		wg.Go(func() {
			blob, err := p.SynthesizeRaw(ctx, SynthesisRequest{
				Provider:      ProviderChibi,
				VoiceID:       tc.voice,
				Text:          tc.text,
				SpeedScale:    1.0,
				PitchScale:    0.0,
				VolumePercent: 100,
			})
			if err != nil {
				errs <- err
				return
			}
			if len(blob) == 0 {
				errs <- os.ErrInvalid
				return
			}
			if err := validateLE32OpusStream(blob); err != nil {
				errs <- err
				return
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent chibi synthesis failed: %v", err)
	}

	if !p.IsLoaded() {
		t.Fatal("expected ChibiProvider loaded after synthesis")
	}

	p.UnloadNow()
	if p.IsLoaded() {
		t.Fatal("expected ChibiProvider unloaded after UnloadNow")
	}

	// Reload and synthesize again to verify clean munmap -> mmap cycle.
	blob, err := p.SynthesizeRaw(ctx, SynthesisRequest{
		Provider:      ProviderChibi,
		VoiceID:       "mio",
		Text:          "再ロードの確認です。",
		SpeedScale:    1.1,
		PitchScale:    1.0,
		VolumePercent: 100,
	})
	if err != nil || len(blob) == 0 {
		t.Fatalf("reload synthesis failed: len=%d err=%v", len(blob), err)
	}
	if err := validateLE32OpusStream(blob); err != nil {
		t.Fatalf("reload opus validation failed: %v", err)
	}
}
