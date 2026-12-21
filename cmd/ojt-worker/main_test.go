package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeEngine struct {
	unloads atomic.Int32
	closed  atomic.Bool
	lastReq struct {
		voicePath string
		text      string
		speed     float64
		pitch     float64
		alpha     *float64
		gain      float64
	}
}

func (f *fakeEngine) SynthesizeStream(
	voicePath string,
	text string,
	speed float64,
	pitch float64,
	alpha *float64,
	gain float64,
	startResponse func(),
	writeChunk func([]byte) error,
) error {
	f.lastReq.voicePath = voicePath
	f.lastReq.text = text
	f.lastReq.speed = speed
	f.lastReq.pitch = pitch
	f.lastReq.alpha = alpha
	f.lastReq.gain = gain
	if startResponse != nil {
		startResponse()
	}
	frame := []byte{0xF8, 0xFF, 0xFE}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(frame)))
	if err := writeChunk(append(hdr[:], frame...)); err != nil {
		return err
	}
	return writeChunk(append(hdr[:], frame...))
}

func (f *fakeEngine) UnloadVoices() {
	f.unloads.Add(1)
}

func (f *fakeEngine) Close() error {
	f.closed.Store(true)
	return nil
}

func TestWorkerServerEndpointsValidationAndIdleExit(t *testing.T) {
	voiceDir := t.TempDir()
	meiDir := filepath.Join(voiceDir, "mei")
	if err := os.MkdirAll(meiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	voiceFile := filepath.Join(meiDir, "mei_normal.htsvoice")
	if err := os.WriteFile(voiceFile, []byte("stub-voice"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := &fakeEngine{}
	exitCh := make(chan struct{}, 1)
	now := time.Unix(1750000000, 0).UTC()
	ws, err := newWorkerServer(voiceDir, eng, 30*time.Second, nil, func() {
		select {
		case exitCh <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	ws.nowFn = func() time.Time { return now }
	ws.lastActivity = now

	handler := ws.handler()

	// 1. /health OK.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("GET /health unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. /v1/tts rejects traversal and invalid extension.
	for _, bad := range []string{"../evil.htsvoice", "/etc/passwd", "mei/readme.txt", "mei/missing.htsvoice"} {
		body, _ := json.Marshal(ttsRequest{Text: "テスト", VoiceRelPath: bad})
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/tts", bytes.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for voice %q, got %d (%s)", bad, rec.Code, rec.Body.String())
		}
	}

	// 3. /v1/tts rejects empty and overly long text.
	for _, badText := range []string{"   ", strings.Repeat("あ", maxTextRunes+1)} {
		body, _ := json.Marshal(ttsRequest{Text: badText, VoiceRelPath: "mei/mei_normal.htsvoice"})
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/tts", bytes.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid text len=%d, got %d", len(badText), rec.Code)
		}
	}

	// 4. /v1/tts streams valid LE32 Opus frames and clamps parameters.
	alpha := 0.99
	body, _ := json.Marshal(ttsRequest{
		Text:         "おはよう\nテスト",
		VoiceRelPath: "mei/mei_normal.htsvoice",
		SpeedScale:   9.0,
		PitchScale:   -50.0,
		AlphaScale:   &alpha,
		VolumeGain:   0.40,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/tts", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/tts failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-length-prefixed-opus" {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	if rec.Body.Len() != 14 {
		t.Fatalf("expected 2x (4+3)=14 bytes streamed, got %d", rec.Body.Len())
	}
	if eng.lastReq.text != "おはよう テスト" || eng.lastReq.speed != maxSpeedScale || eng.lastReq.pitch != minPitchScale || eng.lastReq.alpha == nil || *eng.lastReq.alpha != maxAlphaScale {
		t.Fatalf("unexpected clamped req: %+v", eng.lastReq)
	}

	// 5. Idle exit check respects TTL.
	if ws.shouldIdleExit() {
		t.Fatal("shouldIdleExit must be false before TTL")
	}
	now = now.Add(31 * time.Second)
	if !ws.shouldIdleExit() {
		t.Fatal("shouldIdleExit must be true after TTL")
	}

	// 6. /v1/unload {all:true, exit_when_idle:true} unloads voices, marks draining, and triggers exit.
	unloadBody := []byte(`{"all":true,"exit_when_idle":true}`)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/unload", bytes.NewReader(unloadBody)))
	if rec.Code != http.StatusOK || eng.unloads.Load() != 1 || !ws.draining.Load() {
		t.Fatalf("POST /v1/unload unexpected: code=%d unloads=%d draining=%v", rec.Code, eng.unloads.Load(), ws.draining.Load())
	}
	select {
	case <-exitCh:
	case <-time.After(time.Second):
		t.Fatal("expected triggerExit called on exit_when_idle=true")
	}

	// 7. /health and /v1/tts return 503 worker_draining once draining.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "worker_draining") {
		t.Fatalf("expected 503 worker_draining on /health, got %d (%s)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/tts", bytes.NewReader(body)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on /v1/tts while draining, got %d", rec.Code)
	}
}

func TestLoadWorkerConfigLRUVoices(t *testing.T) {
	t.Setenv("OJT_UNIX_SOCKET", "/tmp/ojt-test.sock")

	t.Setenv("OJT_LRU_VOICES", "")
	cfg, err := loadWorkerConfig()
	if err != nil || cfg.LRUVoices != 3 {
		t.Fatalf("default LRUVoices = %d (err=%v), want 3", cfg.LRUVoices, err)
	}

	t.Setenv("OJT_LRU_VOICES", "0")
	cfg, err = loadWorkerConfig()
	if err != nil || cfg.LRUVoices != 1 {
		t.Fatalf("clamped low LRUVoices = %d (err=%v), want 1", cfg.LRUVoices, err)
	}

	t.Setenv("OJT_LRU_VOICES", "2")
	cfg, err = loadWorkerConfig()
	if err != nil || cfg.LRUVoices != 2 {
		t.Fatalf("LRUVoices=2 got %d (err=%v), want 2", cfg.LRUVoices, err)
	}

	t.Setenv("OJT_LRU_VOICES", "5")
	cfg, err = loadWorkerConfig()
	if err != nil || cfg.LRUVoices != 3 {
		t.Fatalf("clamped high LRUVoices = %d (err=%v), want 3", cfg.LRUVoices, err)
	}
}
