//go:build cgo && !noopenjtalk

package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeEngineSynthesizeStreamAndLRUEviction(t *testing.T) {
	dicDir := defaultDicDir
	meiNormal := filepath.Join(defaultVoiceDir, "mei", "mei_normal.htsvoice")
	meiHappy := filepath.Join(defaultVoiceDir, "mei", "mei_happy.htsvoice")
	for _, p := range []string{dicDir, meiNormal, meiHappy} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("Open JTalk runtime asset missing (%s): %v", p, err)
		}
	}

	engIface, err := openNativeEngine(dicDir, 1)
	if err != nil {
		t.Fatalf("openNativeEngine: %v", err)
	}
	eng := engIface.(*nativeEngine)
	defer func() { _ = eng.Close() }()

	var out bytes.Buffer
	started := false
	err = eng.SynthesizeStream(meiNormal, "テスト音声です", 1.0, 0.0, nil, 0.40, func() {
		started = true
	}, func(chunk []byte) error {
		out.Write(chunk)
		return nil
	})
	if err != nil || !started || out.Len() == 0 {
		t.Fatalf("first synthesis failed: started=%v len=%d err=%v", started, out.Len(), err)
	}
	validateStream(t, out.Bytes())
	if eng.lru.Len() != 1 {
		t.Fatalf("expected LRU len 1, got %d", eng.lru.Len())
	}

	// Loading a second voice with maxVoices=1 must evict the first.
	alpha := 0.55
	out.Reset()
	err = eng.SynthesizeStream(meiHappy, "二つ目の声です", 1.1, 1.0, &alpha, 0.40, nil, func(chunk []byte) error {
		out.Write(chunk)
		return nil
	})
	if err != nil || out.Len() == 0 {
		t.Fatalf("second voice synthesis failed: len=%d err=%v", out.Len(), err)
	}
	validateStream(t, out.Bytes())
	if eng.lru.Len() != 1 {
		t.Fatalf("expected LRU capped at 1, got %d", eng.lru.Len())
	}
	if _, ok := eng.voices[meiNormal]; ok {
		t.Fatal("expected mei_normal evicted from LRU")
	}

	eng.UnloadVoices()
	if eng.lru.Len() != 0 {
		t.Fatalf("expected 0 cached voices after UnloadVoices, got %d", eng.lru.Len())
	}
}

func validateStream(t *testing.T, raw []byte) {
	t.Helper()
	offset := 0
	frames := 0
	for offset < len(raw) {
		if offset+4 > len(raw) {
			t.Fatalf("truncated 4-byte length prefix at %d", offset)
		}
		pktLen := int(binary.LittleEndian.Uint32(raw[offset : offset+4]))
		offset += 4
		if pktLen <= 0 || pktLen > 4000 || offset+pktLen > len(raw) {
			t.Fatalf("invalid packet length %d at offset %d (total %d)", pktLen, offset, len(raw))
		}
		offset += pktLen
		frames++
	}
	if frames == 0 {
		t.Fatal("expected at least 1 Opus frame")
	}
}
