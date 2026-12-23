package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"
	"github.com/liria24/bots/internal/platform/store"
)

func TestMain(m *testing.M) {
	if os.Getenv("TEST_FAKE_OPENJTALK") == "1" {
		runFakeOpenJTalkHelper()
		return
	}
	if os.Getenv("TEST_VV_HELPER") == "1" {
		runVoicevoxHelperProcess()
		return
	}
	if os.Getenv("TEST_OJT_HELPER") == "1" {
		runOpenJTalkHelperProcess()
		return
	}
	os.Exit(m.Run())
}

func runFakeOpenJTalkHelper() {
	if os.Getenv("TEST_FAKE_OPENJTALK_OVERFLOW") == "1" {
		buf := make([]byte, 64*1024)
		for i := 0; i < 512; i++ { // 32 MiB
			if _, err := os.Stdout.Write(buf); err != nil {
				return
			}
		}
		return
	}
	stdinBytes, _ := io.ReadAll(os.Stdin)
	if logPath := os.Getenv("TEST_FAKE_OPENJTALK_LOG"); logPath != "" {
		rec := struct {
			Args  []string `json:"args"`
			Stdin string   `json:"stdin"`
			Env   []string `json:"env"`
		}{
			Args:  os.Args[1:],
			Stdin: string(stdinBytes),
			Env:   os.Environ(),
		}
		data, _ := json.Marshal(rec)
		_ = os.WriteFile(logPath, data, 0o600)
	}
	wav := makeTestWAV48kMono(4)
	samplePos, sampleNeg := int16(10000), int16(-10000)
	binary.LittleEndian.PutUint16(wav[44:46], uint16(samplePos))
	binary.LittleEndian.PutUint16(wav[46:48], uint16(sampleNeg))
	_, _ = os.Stdout.Write(wav)
}

type fakeVoiceConn struct {
	voice.Conn
	openCh      chan snowflake.ID
	closeCh     chan struct{}
	openGate    chan struct{}
	openErr     error
	providerSeq atomic.Int32
	gateway     voice.Gateway
	udp         voice.UDPConn
	onClose     func(context.Context)
}

func (f *fakeVoiceConn) Open(ctx context.Context, channelID snowflake.ID, _, _ bool) error {
	f.openCh <- channelID
	if f.openGate != nil {
		select {
		case <-f.openGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.openErr
}

func (f *fakeVoiceConn) Close(ctx context.Context) {
	if f.onClose != nil {
		f.onClose(ctx)
	}
	f.closeCh <- struct{}{}
}

func (f *fakeVoiceConn) SetOpusFrameProvider(_ voice.OpusFrameProvider) {
	f.providerSeq.Add(1)
}

func (f *fakeVoiceConn) Gateway() voice.Gateway { return f.gateway }
func (f *fakeVoiceConn) UDP() voice.UDPConn     { return f.udp }

type fakeVoiceMgr struct {
	mu      sync.Mutex
	conn    *fakeVoiceConn
	factory func(guildID snowflake.ID) voice.Conn
}

func (m *fakeVoiceMgr) CreateConn(guildID snowflake.ID) voice.Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.factory != nil {
		return m.factory(guildID)
	}
	return m.conn
}
func (m *fakeVoiceMgr) GetConn(_ snowflake.ID) voice.Conn { return m.conn }
func (m *fakeVoiceMgr) Close(_ context.Context)           {}

type fakeOpusEncoder struct {
	lastMonoPCM      []byte
	lastStereoPCM    []byte
	lastFloat24k     []float32
	lastFloat24kGain float64
}

func makeDummyOpusLE32(frames int) []byte {
	var buf bytes.Buffer
	for i := 0; i < frames; i++ {
		frame := []byte{0xF8, 0xFF, 0xFE}
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(frame)))
		buf.Write(hdr[:])
		buf.Write(frame)
	}
	return buf.Bytes()
}

func makeDummyOpusBE16(frames int) []byte {
	var buf bytes.Buffer
	for i := 0; i < frames; i++ {
		frame := []byte{0xF8, 0xFF, 0xFE}
		var hdr [2]byte
		binary.BigEndian.PutUint16(hdr[:], uint16(len(frame)))
		buf.Write(hdr[:])
		buf.Write(frame)
	}
	return buf.Bytes()
}

func (e *fakeOpusEncoder) EncodePCM48kStereo(pcm []byte) ([]byte, error) {
	e.lastStereoPCM = append([]byte(nil), pcm...)
	return makeDummyOpusLE32(2), nil
}

func (e *fakeOpusEncoder) EncodePCM48kMono(pcm []byte) ([]byte, error) {
	e.lastMonoPCM = append([]byte(nil), pcm...)
	return makeDummyOpusLE32(2), nil
}

func (e *fakeOpusEncoder) EncodeFloat32_24kMono(samples []float32, gain float64) ([]byte, error) {
	e.lastFloat24k = append([]float32(nil), samples...)
	e.lastFloat24kGain = gain
	return makeDummyOpusLE32(2), nil
}

func makeTestWAV(samples int, channels uint16) []byte {
	dataLen := samples * int(channels) * 2
	buf := make([]byte, 44+dataLen)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataLen))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], channels)
	binary.LittleEndian.PutUint32(buf[24:28], 48000)
	binary.LittleEndian.PutUint32(buf[28:32], 48000*uint32(channels)*2)
	binary.LittleEndian.PutUint16(buf[32:34], channels*2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataLen))
	return buf
}

func makeTestWAV48kStereo(samples int) []byte { return makeTestWAV(samples, 2) }
func makeTestWAV48kMono(samples int) []byte   { return makeTestWAV(samples, 1) }

func TestVoicevoxV1TTS1RTTAndStreamingTalkCatalog(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	var (
		versionCalls atomic.Int32
		ttsCalls     atomic.Int32
		useBE16      atomic.Bool
		lastAuth     atomic.Value
		lastReqBody  atomic.Value
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/version":
			if versionCalls.Add(1) < 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tts":
			lastAuth.Store(r.Header.Get("Authorization"))
			body, _ := io.ReadAll(r.Body)
			lastReqBody.Store(string(body))
			if ttsCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if useBE16.Load() {
				w.Header().Set("Content-Type", "application/x-opus-framed")
				_, _ = w.Write(makeDummyOpusBE16(2))
				return
			}
			w.Header().Set("Content-Type", "application/x-length-prefixed-opus")
			_, _ = w.Write(makeDummyOpusLE32(2))
		case r.Method == http.MethodGet && r.URL.Path == "/speakers":
			// PR7-H1: VOICEVOX 0.17.x returns "streaming_talk" for talk models.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"name":"ずんだもん","speaker_uuid":"uuid-z","styles":[{"id":3,"name":"ノーマル","type":"streaming_talk"}]},
				{"name":"冥鳴ひまり","speaker_uuid":"uuid-h","styles":[{"id":14,"name":"ノーマル","type":"talk"},{"id":999,"name":"歌","type":"frame_decode"},{"id":998,"name":"教師","type":"singing_teacher"}]}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cat := NewSpeakerCatalog(st, nil)
	tracker := NewPrewarmTracker(30 * time.Second)
	gate := NewWakeupGate(srv.URL, nil, WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, time.Second))
	vv := NewVoicevoxClient(srv.URL, gate, st, nil,
		WithVoicevoxAPIKey("secret-tok"),
		WithSpeakerCatalog(cat),
		WithPrewarmTracker(tracker),
	)

	blob1, hit1, err := vv.Synthesize(ctx, SynthesisRequest{
		Text: "こんにちは", StyleID: 14, SpeedScale: 1.2, PitchScale: 0.5, VolumePercent: 150,
	})
	if err != nil || hit1 || len(blob1) == 0 {
		t.Fatalf("synthesis failed: hit=%v len=%d err=%v", hit1, len(blob1), err)
	}
	if auth, _ := lastAuth.Load().(string); auth != "Bearer secret-tok" {
		t.Fatalf("expected Bearer auth header, got %q", auth)
	}
	var parsed v1TTSRequest
	if err := json.Unmarshal([]byte(lastReqBody.Load().(string)), &parsed); err != nil {
		t.Fatalf("unmarshal /v1/tts body: %v", err)
	}
	if parsed.StyleID != 14 || parsed.OutputFormat != "length_prefixed_opus" || math.Abs(parsed.PitchScale-0.15) > 1e-9 || math.Abs(parsed.VolumeScale-0.60) > 1e-9 {
		t.Fatalf("unexpected /v1/tts payload: %+v", parsed)
	}

	callsBefore := ttsCalls.Load()
	if blob2, hit2, err := vv.Synthesize(ctx, SynthesisRequest{
		Text: "こんにちは", StyleID: 14, SpeedScale: 1.2, PitchScale: 0.5, VolumePercent: 150,
	}); err != nil || !hit2 || !bytes.Equal(blob1, blob2) || ttsCalls.Load() != callsBefore {
		t.Fatalf("expected cache hit without calling /v1/tts: hit=%v err=%v calls=%d/%d", hit2, err, ttsCalls.Load(), callsBefore)
	}

	useBE16.Store(true)
	blobBE, hitBE, err := vv.Synthesize(ctx, SynthesisRequest{
		Text: "フレーム変換テスト", StyleID: 14, SpeedScale: 1.0, VolumePercent: 100,
	})
	if err != nil || hitBE || !bytes.Equal(blobBE, makeDummyOpusLE32(2)) {
		t.Fatalf("BE16 transcode failed: hit=%v err=%v", hitBE, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !cat.IsSynced() {
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := cat.Lookup(3); !ok {
		t.Fatal("PR7-H1: expected streaming_talk style 3 included in dynamic catalog")
	}
	if _, ok := cat.Lookup(14); !ok {
		t.Fatal("expected talk style 14 included in dynamic catalog")
	}
	if _, ok := cat.Lookup(999); ok {
		t.Fatal("expected frame_decode style 999 excluded")
	}
	if _, ok := cat.Lookup(998); ok {
		t.Fatal("expected singing_teacher style 998 excluded")
	}
}

func TestSpeakersFallbackPrewarmRollbackAndUnloadSleepGuard(t *testing.T) {
	var (
		prewarmBodies []prewarmRequest
		unloadCalls   atomic.Int32
		mu            sync.Mutex
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case r.URL.Path == "/speakers":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/v1/speakers":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"name":"ずんだもん","speaker_uuid":"z","styles":[{"id":3,"name":"ノーマル","type":"streaming_talk"}]}]`))
		case r.URL.Path == "/v1/prewarm":
			var req prewarmRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			prewarmBodies = append(prewarmBodies, req)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/v1/unload":
			unloadCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	tracker := NewPrewarmTracker(30*time.Second, clock)
	gate := NewWakeupGate(srv.URL, nil, WithWakeupClock(clock), WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, time.Second))
	cat := NewSpeakerCatalog(nil, nil)
	vv := NewVoicevoxClient(srv.URL, gate, nil, nil, WithSpeakerCatalog(cat), WithPrewarmTracker(tracker), WithVoicevoxClock(clock))

	if err := vv.UnloadAll(context.Background()); err != nil || unloadCalls.Load() != 0 {
		t.Fatalf("UnloadAll while sleeping must skip HTTP: err=%v calls=%d", err, unloadCalls.Load())
	}
	if err := vv.SyncCatalog(context.Background()); err != nil || len(cat.All()) != 1 || cat.All()[0].ID != 3 {
		t.Fatalf("SyncCatalog fallback failed: err=%v catalog=%+v", err, cat.All())
	}

	// M-1: Lease rollback restores availability when HTTP prewarm fails; does not clobber newer success.
	lease1, ok := tracker.TryAcquirePrewarm(3)
	if !ok {
		t.Fatal("first prewarm acquire should succeed")
	}
	if _, ok := tracker.TryAcquirePrewarm(3); ok {
		t.Fatal("second acquire within 30s must be suppressed")
	}
	tracker.Rollback(lease1)
	lease2, ok := tracker.TryAcquirePrewarm(3)
	if !ok {
		t.Fatal("expected immediate re-acquire after Rollback")
	}
	now = now.Add(5 * time.Second)
	tracker.RecordActivity(3) // newer success supersedes lease2
	tracker.Rollback(lease2)
	if _, ok := tracker.TryAcquirePrewarm(3); ok {
		t.Fatal("stale rollback must not clobber newer RecordActivity")
	}
	now = now.Add(31 * time.Second)

	if err := vv.Prewarm(context.Background(), []int{3}, false); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	if err := vv.UnloadAll(context.Background()); err != nil || unloadCalls.Load() != 1 {
		t.Fatalf("UnloadAll awake failed: err=%v calls=%d", err, unloadCalls.Load())
	}
	if _, ok := tracker.TryAcquirePrewarm(3); !ok {
		t.Fatal("expected tracker reset after UnloadAll")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prewarmBodies) != 1 || prewarmBodies[0].Unclaimed || prewarmBodies[0].StyleIDs[0] != 3 {
		t.Fatalf("unexpected prewarm bodies: %+v", prewarmBodies)
	}
}

func TestOpenJTalkProviderSubprocessArgsAndClampingAndAlphaOmission(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "ojt.json")
	t.Setenv("DISCORD_TOKEN", "secret-token-should-not-leak")
	t.Setenv("OAUTH_STATE_SECRET", "secret-oauth-should-not-leak")

	enc := &fakeOpusEncoder{}
	p := NewOpenJTalkProvider(OpenJTalkConfig{
		BinaryPath:     os.Args[0],
		DicDir:         "/dic/path",
		VoiceDir:       "/voices",
		MaxConcurrency: 2,
		OpusEncoder:    enc,
		testEnv: []string{
			"TEST_FAKE_OPENJTALK=1",
			"TEST_FAKE_OPENJTALK_LOG=" + logPath,
		},
	}, nil)

	blob, err := p.SynthesizeRaw(context.Background(), SynthesisRequest{
		Provider: ProviderOpenJTalk, VoiceID: "mei_happy", Text: "おはよう\nございます\r\nテスト",
		SpeedScale: 5.0, PitchScale: -99, AlphaScale: nil, VolumePercent: 100,
	})
	if err != nil || len(blob) == 0 {
		t.Fatalf("OpenJTalk SynthesizeRaw failed: len=%d err=%v", len(blob), err)
	}
	if got := int16(binary.LittleEndian.Uint16(enc.lastMonoPCM[0:2])); got != 4000 {
		t.Fatalf("expected scaled mono sample 4000, got %d", got)
	}
	var rec struct {
		Args  []string `json:"args"`
		Stdin string   `json:"stdin"`
		Env   []string `json:"env"`
	}
	raw, _ := os.ReadFile(logPath)
	_ = json.Unmarshal(raw, &rec)
	envJoined := strings.Join(rec.Env, "\n")
	if strings.Contains(envJoined, "DISCORD_TOKEN=") || strings.Contains(envJoined, "OAUTH_STATE_SECRET=") || strings.Contains(envJoined, "secret-token-should-not-leak") {
		t.Fatalf("parent secrets leaked into open_jtalk env: %s", envJoined)
	}
	argsJoined := strings.Join(rec.Args, " ")
	if !strings.Contains(argsJoined, "-r 2.00") || !strings.Contains(argsJoined, "-fm -12.00") || strings.Contains(argsJoined, " -a ") {
		t.Fatalf("unexpected args: %q", argsJoined)
	}
	if !strings.Contains(argsJoined, "-ow /dev/stdout") || strings.Contains(rec.Stdin, "\n") {
		t.Fatalf("unexpected stdout/stdin: args=%q stdin=%q", argsJoined, rec.Stdin)
	}

	alpha := 0.99
	if _, err := p.SynthesizeRaw(context.Background(), SynthesisRequest{
		Provider: ProviderOpenJTalk, VoiceID: "takumi_sad", Text: "てすと", SpeedScale: 1.0, AlphaScale: &alpha, VolumePercent: 100,
	}); err != nil {
		t.Fatalf("OpenJTalk with alpha failed: %v", err)
	}
	raw, _ = os.ReadFile(logPath)
	_ = json.Unmarshal(raw, &rec)
	if !strings.Contains(strings.Join(rec.Args, " "), "-a 0.700") {
		t.Fatalf("expected clamped -a 0.700, got %v", rec.Args)
	}
	if _, err := p.SynthesizeRaw(context.Background(), SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "../../etc/passwd", Text: "bad"}); err == nil {
		t.Fatal("expected traversal voice ID rejected")
	}
	if _, err := p.SynthesizeRaw(context.Background(), SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", Text: strings.Repeat("あ", HardMaxChunkRunes+1)}); err == nil {
		t.Fatal("expected >HardMaxChunkRunes rejected")
	}

	pOverflow := NewOpenJTalkProvider(OpenJTalkConfig{
		BinaryPath:     os.Args[0],
		DicDir:         "/dic/path",
		VoiceDir:       "/voices",
		MaxConcurrency: 1,
		Timeout:        10 * time.Second,
		OpusEncoder:    enc,
		testEnv: []string{
			"TEST_FAKE_OPENJTALK=1",
			"TEST_FAKE_OPENJTALK_OVERFLOW=1",
		},
	}, nil)
	start := time.Now()
	_, err = pOverflow.SynthesizeRaw(context.Background(), SynthesisRequest{
		Provider: ProviderOpenJTalk, VoiceID: "mei_normal", Text: "テスト",
	})
	if err == nil || !strings.Contains(err.Error(), "16 MiB") {
		t.Fatalf("expected 16 MiB overflow error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("expected early abort on overflow, took %v", elapsed)
	}
}

func TestAssignOpenJTalkVoiceForUserDeterminismAndDistribution(t *testing.T) {
	v1, p1 := AssignOpenJTalkVoiceForUser("1234567890")
	v2, p2 := AssignOpenJTalkVoiceForUser("1234567890")
	if v1 != v2 || p1 != p2 {
		t.Fatalf("expected deterministic mapping, got (%s,%v) vs (%s,%v)", v1, p1, v2, p2)
	}
	seen := make(map[string]bool)
	for i := 0; i < 200; i++ {
		v, pitch := AssignOpenJTalkVoiceForUser("user-" + string(rune('a'+(i%26))) + "-" + time.Unix(int64(i), 0).String())
		if _, ok := LookupOpenJTalkVoice(v); !ok || pitch < -2.0 || pitch > 2.0 {
			t.Fatalf("invalid assignment voice=%s pitch=%v", v, pitch)
		}
		seen[v] = true
	}
	if len(seen) < 8 {
		t.Fatalf("expected good distribution across 10 voices, got %d", len(seen))
	}
}

func TestRandomVoicePoolFilteringAndCollisionAvoidance(t *testing.T) {
	ojtPool := RandomVoicePool(ProviderOpenJTalk, nil)
	if len(ojtPool) != 6 {
		t.Fatalf("expected 6 curated Open JTalk voices, got %d", len(ojtPool))
	}
	for _, c := range ojtPool {
		if strings.Contains(c.VoiceID, "angry") || strings.Contains(c.VoiceID, "sad") {
			t.Fatalf("special style %q must be excluded from random pool", c.VoiceID)
		}
	}

	// VOICEVOX stays strictly within bundled 0.vvm clear styles [3,2,8,10,1,0].
	vvPool := RandomVoicePool(ProviderVoicevox, nil)
	allowedVV := map[int]bool{3: true, 2: true, 8: true, 10: true, 1: true, 0: true}
	for _, c := range vvPool {
		if !allowedVV[c.StyleID] {
			t.Fatalf("VOICEVOX random pool must stay inside 0.vvm clear styles, got %d", c.StyleID)
		}
	}

	// Custom catalog with none of the 0.vvm IDs falls back to clear styles excluding whisper/crying/etc.
	cat := NewSpeakerCatalog(nil, nil)
	_ = cat.UpdateFromSpeakers(context.Background(), []Style{
		{ID: 50, SpeakerName: "A", StyleName: "ノーマル"},
		{ID: 51, SpeakerName: "A", StyleName: "ささやき"},
		{ID: 52, SpeakerName: "A", StyleName: "泣き"},
		{ID: 53, SpeakerName: "B", StyleName: "元気"},
	})
	customVV := RandomVoicePool(ProviderVoicevox, cat)
	if len(customVV) != 2 || customVV[0].StyleID != 50 || customVV[1].StyleID != 53 {
		t.Fatalf("expected only clear custom styles [50, 53], got %+v", customVV)
	}

	// PickRandomVoiceCandidate prefers unused candidates and excludes previous voice on reroll.
	used := map[RandomVoiceCandidate]int{
		ojtPool[0]: 2,
		ojtPool[1]: 2,
		ojtPool[2]: 1,
		ojtPool[3]: 1,
		ojtPool[4]: 1,
	}
	pick, ok := PickRandomVoiceCandidate(ojtPool, used, nil, nil)
	if !ok || pick != ojtPool[5] {
		t.Fatalf("expected least-used candidate %+v, got %+v (ok=%v)", ojtPool[5], pick, ok)
	}
	excl := ojtPool[5]
	pick2, ok := PickRandomVoiceCandidate(ojtPool, used, &excl, nil)
	if !ok || pick2 == excl {
		t.Fatalf("expected reroll to exclude %+v, got %+v (ok=%v)", excl, pick2, ok)
	}
}

type stubProvider struct {
	name  string
	calls atomic.Int32
}

func (p *stubProvider) Name() string { return p.name }
func (p *stubProvider) SynthesizeRaw(_ context.Context, _ SynthesisRequest) ([]byte, error) {
	p.calls.Add(1)
	if p.name == ProviderOpenJTalk {
		return makeDummyOpusLE32(1), nil
	}
	return makeDummyOpusLE32(2), nil
}

func TestRouterMultiProviderAndV3CacheKeyIsolation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	ojt := &stubProvider{name: ProviderOpenJTalk}
	vv := &stubProvider{name: ProviderVoicevox}
	router := NewRouter(st, nil, nil, ojt, vv)
	defer router.Shutdown(ctx)

	reqOJT := SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", Text: "おはよう", SpeedScale: 1.0, VolumePercent: 100}
	reqVV := SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "おはよう", SpeedScale: 1.0, VolumePercent: 100}

	b1, h1, err := router.Synthesize(ctx, reqOJT)
	if err != nil || h1 || len(b1) == 0 {
		t.Fatalf("ojt miss failed: hit=%v err=%v", h1, err)
	}
	b2, h2, err := router.Synthesize(ctx, reqVV)
	if err != nil || h2 || bytes.Equal(b1, b2) {
		t.Fatalf("voicevox separate cache key failed: hit=%v err=%v", h2, err)
	}
	if _, h, err := router.Synthesize(ctx, reqOJT); err != nil || !h {
		t.Fatalf("expected ojt hit: %v", err)
	}
	if _, h, err := router.Synthesize(ctx, reqVV); err != nil || !h {
		t.Fatalf("expected vv hit: %v", err)
	}
	if ojt.calls.Load() != 1 || vv.calls.Load() != 1 {
		t.Fatalf("expected 1 call each, got ojt=%d vv=%d", ojt.calls.Load(), vv.calls.Load())
	}
}

func TestSanitizeDiscordSpoilerLinksEmojiAndDictionaryAndChunkCap(t *testing.T) {
	raw := "> ## **重要** ||ネタバレ https://secret.example|| [公式サイト](https://example.com) <:super_zunda:123> ~~取消~~"
	got := SanitizeDiscordText(raw)
	want := "重要 伏せ字 公式サイト super zunda 取消"
	if got != want {
		t.Fatalf("SanitizeDiscordText(%q) = %q, want %q", raw, got, want)
	}
	if err := ValidateDictPattern("", false); err == nil {
		t.Fatal("expected empty dict pattern rejected")
	}
	if err := ValidateDictPattern(".*", true); err == nil {
		t.Fatal("expected empty-matching regex rejected")
	}
	if _, err := ValidateAndCompileDictEntry(store.TTSDictEntry{Pattern: ".*", IsRegex: true}); err == nil {
		t.Fatal("expected empty-matching regex rejected by ValidateAndCompileDictEntry")
	}
	if err := ValidateDictPattern("[invalid", true); err == nil {
		t.Fatal("expected invalid regex rejected")
	}
	rules := []DictRule{
		{Pattern: "VRChat", Reading: "ブイアールチャット"},
		{Pattern: "VRC", Reading: "ブイアールシー"},
		{Pattern: `(?i)w{2,}`, Reading: "わらわら", IsRegex: true},
	}
	chunks := ChunkTextWithDictionary("VRChat楽しいwww VRC最高", DefaultMaxChunkRunes, rules)
	if len(chunks) != 1 || chunks[0] != "ブイアールチャット楽しいわらわら ブイアールシー最高" {
		t.Fatalf("unexpected dictionary chunk output: %+v", chunks)
	}
	many := make([]string, 8)
	for i := range many {
		many[i] = strings.Repeat("あ", HardMaxChunkRunes)
	}
	capped := CapMessageChunks(many, DefaultMaxMessageChunks)
	if len(capped) != DefaultMaxMessageChunks || !strings.HasSuffix(capped[len(capped)-1], "以下省略") || utf8.RuneCountInString(capped[len(capped)-1]) > HardMaxChunkRunes {
		t.Fatalf("unexpected capped chunks: %+v", capped)
	}
}

type fakeInspector struct {
	stageChannels map[snowflake.ID]bool
	memberCounts  map[snowflake.ID]int
	members       map[snowflake.ID]map[snowflake.ID]bool
}

func (f *fakeInspector) IsStageChannel(channelID snowflake.ID) bool {
	return f.stageChannels[channelID]
}
func (f *fakeInspector) NonBotMemberCount(_ snowflake.ID, channelID snowflake.ID) (int, bool) {
	c, ok := f.memberCounts[channelID]
	return c, ok
}
func (f *fakeInspector) IsMemberInChannel(_ snowflake.ID, channelID, userID snowflake.ID) (bool, bool) {
	if f.members == nil {
		return false, false
	}
	return f.members[channelID][userID], true
}

type blockingSynth struct {
	started   chan struct{}
	cancelled chan struct{}
	blob      []byte
}

func (b *blockingSynth) Synthesize(ctx context.Context, _ SynthesisRequest) ([]byte, bool, error) {
	if b.started != nil {
		select {
		case b.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		close(b.cancelled)
		return nil, false, ctx.Err()
	}
	return b.blob, false, nil
}

func TestPipelineRejoinCancelsStaleOpenAndForcedMoveEmptyUnload(t *testing.T) {
	ctx := context.Background()
	blob := makeDummyOpusLE32(2)
	p := NewPipeline(&blockingSynth{blob: blob}, nil)
	p.silenceFn = func() time.Duration { return 0 }

	var unloadCount atomic.Int32
	p.SetOnAllSessionsClosed(func(_ context.Context) {
		unloadCount.Add(1)
	})

	gate1 := make(chan struct{})
	conn1 := &fakeVoiceConn{openCh: make(chan snowflake.ID, 4), closeCh: make(chan struct{}, 4), openGate: gate1}
	conn2 := &fakeVoiceConn{openCh: make(chan snowflake.ID, 4), closeCh: make(chan struct{}, 4)}
	var connSeq atomic.Int32
	mgr := &fakeVoiceMgr{factory: func(_ snowflake.ID) voice.Conn {
		if connSeq.Add(1) == 1 {
			return conn1
		}
		return conn2
	}}
	botID := snowflake.ID(900)
	p.SetVoiceManager(mgr, botID)

	guildID := snowflake.ID(1)
	vc1 := snowflake.ID(10)
	vc2 := snowflake.ID(20)
	vcEmpty := snowflake.ID(40)
	vcStage := snowflake.ID(30)
	tc1 := snowflake.ID(100)

	ins := &fakeInspector{
		stageChannels: map[snowflake.ID]bool{vcStage: true},
		memberCounts:  map[snowflake.ID]int{vc1: 1, vc2: 2, vcEmpty: 0, vcStage: 1},
	}
	p.SetInspector(ins)

	// PR7-H4: Start Join to vc1 that blocks in conn1.Open; immediately replace with Join to vc2.
	ready1 := make(chan error, 1)
	if err := p.Join(ctx, guildID, vc1, tc1, nil, func(err error) { ready1 <- err }); err != nil {
		t.Fatalf("Join 1: %v", err)
	}
	<-conn1.openCh

	ready2 := make(chan error, 1)
	if err := p.Join(ctx, guildID, vc2, tc1, nil, func(err error) { ready2 <- err }); err != nil {
		t.Fatalf("Join 2: %v", err)
	}
	// Stale conn1.Open MUST cancel immediately and MUST NOT tear down new vc2 session or trigger unload.
	if err1 := <-ready1; !errors.Is(err1, context.Canceled) {
		t.Fatalf("PR7-H4: expected stale open cancelled, got %v", err1)
	}
	<-conn2.openCh
	if err2 := <-ready2; err2 != nil {
		t.Fatalf("Join 2 failed: %v", err2)
	}
	if gotVC, _, ok := p.MonitoredChannels(guildID); !ok || gotVC != vc2 || unloadCount.Load() != 0 {
		t.Fatalf("PR7-H4: stale open damaged active session: vc=%s ok=%v unloads=%d", gotVC, ok, unloadCount.Load())
	}

	// M-3: Forced move to empty VC auto-leaves immediately AND fires onAllSessionsClosed!
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: &vcEmpty}, true)
	<-conn2.closeCh
	waitForAtomic(t, &unloadCount, 1)
	if _, _, ok := p.MonitoredChannels(guildID); ok {
		t.Fatal("M-3: expected auto-leave when moved to empty VC")
	}

	// Forced move to Stage channel + Skip cancellation.
	conn3 := &fakeVoiceConn{openCh: make(chan snowflake.ID, 4), closeCh: make(chan struct{}, 4)}
	mgr.mu.Lock()
	mgr.factory = func(_ snowflake.ID) voice.Conn { return conn3 }
	mgr.mu.Unlock()
	r3 := make(chan error, 1)
	_ = p.Join(ctx, guildID, vc1, tc1, nil, func(err error) { r3 <- err })
	<-conn3.openCh
	<-r3
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: &vcStage}, true)
	<-conn3.closeCh
	waitForAtomic(t, &unloadCount, 2)

	// Skip cancels in-flight synthesis immediately.
	bs := &blockingSynth{started: make(chan struct{}, 1), cancelled: make(chan struct{})}
	pSkip := NewPipeline(bs, nil)
	connSkip := &fakeVoiceConn{openCh: make(chan snowflake.ID, 4), closeCh: make(chan struct{}, 4)}
	pSkip.SetVoiceManager(&fakeVoiceMgr{conn: connSkip}, botID)
	rSkip := make(chan error, 1)
	_ = pSkip.Join(ctx, guildID, vc1, tc1, map[snowflake.ID]struct{}{500: {}}, func(err error) { rSkip <- err })
	<-connSkip.openCh
	<-rSkip
	if _, err := pSkip.EnqueueText(guildID, tc1, "テスト", SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal"}, nil, 90, true); err != nil {
		t.Fatalf("EnqueueText: %v", err)
	}
	<-bs.started
	pSkip.Skip(guildID)
	select {
	case <-bs.cancelled:
	case <-time.After(time.Second):
		t.Fatal("expected /skip to cancel in-flight synthesis")
	}
	pSkip.Shutdown(context.Background())
}

func TestWakeupGateDecoupledCallerCancelAndV1TTS503Recovery(t *testing.T) {
	var versionCalls atomic.Int32
	var ttsMode atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			if versionCalls.Add(1) == 1 {
				time.Sleep(40 * time.Millisecond)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/tts":
			if ttsMode.CompareAndSwap(1, 0) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("sleeping"))
				return
			}
			w.Header().Set("Content-Type", "application/x-length-prefixed-opus")
			_, _ = w.Write(makeDummyOpusLE32(1))
		}
	}))
	defer srv.Close()

	gate := NewWakeupGate(srv.URL, nil, WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, time.Second))
	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel1()
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()

	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)
	go func() { errCh1 <- gate.EnsureAwake(ctx1) }()
	go func() { errCh2 <- gate.EnsureAwake(ctx2) }()

	if err1 := <-errCh1; !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("expected caller 1 deadline exceeded, got %v", err1)
	}
	if err2 := <-errCh2; err2 != nil {
		t.Fatalf("expected caller 2 to succeed despite caller 1 cancellation, got %v", err2)
	}

	vv := NewVoicevoxClient(srv.URL, gate, nil, nil)
	ttsMode.Store(1)
	if _, _, err := vv.Synthesize(context.Background(), SynthesisRequest{Text: "テスト", StyleID: 3, SpeedScale: 1.0, VolumePercent: 100}); err != nil {
		t.Fatalf("expected /v1/tts 503 recovery, got %v", err)
	}
}

func TestWakeupGateRefCountCancelsWhenAllWaitersLeave(t *testing.T) {
	var blocking atomic.Bool
	blocking.Store(true)
	var versionAttempts atomic.Int32
	probeStarted := make(chan struct{}, 4)
	probeCanceled := make(chan struct{})
	var closeCancelOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		versionAttempts.Add(1)
		if blocking.Load() {
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			closeCancelOnce.Do(func() { close(probeCanceled) })
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`"0.17.1"`))
	}))
	defer srv.Close()

	gate := NewWakeupGate(srv.URL, nil, WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, 5*time.Second))
	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)
	go func() { errCh1 <- gate.EnsureAwake(ctx1) }()
	go func() { errCh2 <- gate.EnsureAwake(ctx2) }()

	<-probeStarted
	cancel1()
	if err1 := <-errCh1; !errors.Is(err1, context.Canceled) {
		t.Fatalf("expected caller 1 context.Canceled, got %v", err1)
	}
	select {
	case <-probeCanceled:
		t.Fatal("shared probe must NOT cancel while caller 2 is still waiting")
	case <-time.After(30 * time.Millisecond):
	}
	cancel2()
	if err2 := <-errCh2; !errors.Is(err2, context.Canceled) {
		t.Fatalf("expected caller 2 context.Canceled, got %v", err2)
	}
	select {
	case <-probeCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected shared probeCtx cancelled promptly when all waiters left")
	}
	blocking.Store(false)
	ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
	defer cancel3()
	if err := gate.EnsureAwake(ctx3); err != nil {
		t.Fatalf("expected fresh flight to succeed, got %v", err)
	}
}

func waitForAtomic(t *testing.T, v *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if v.Load() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for atomic count %d, got %d", want, v.Load())
}

func TestParseWAVMonoAndStereoValidation(t *testing.T) {
	bad := makeTestWAV48kStereo(100)
	binary.LittleEndian.PutUint32(bad[24:28], 24000)
	if _, err := ParsePCM48kStereoWAV(bad); err == nil {
		t.Fatal("expected 24kHz stereo WAV rejected")
	}
	mono := makeTestWAV48kMono(100)
	if pcm, err := ParsePCM48kMonoWAV(mono); err != nil || len(pcm) != 200 {
		t.Fatalf("expected 200 bytes mono PCM, got len=%d err=%v", len(pcm), err)
	}
}

func TestPipelineShutdownSkipsCallbacksAndJoinIfNotConnected(t *testing.T) {
	ctx := context.Background()
	p := NewPipeline(&blockingSynth{blob: makeDummyOpusLE32(1)}, nil)
	p.silenceFn = func() time.Duration { return 0 }

	var closedCalls, leftCalls atomic.Int32
	p.SetOnAllSessionsClosed(func(_ context.Context) { closedCalls.Add(1) })
	p.SetOnSessionLeft(func(_ snowflake.ID) { leftCalls.Add(1) })

	conn := &fakeVoiceConn{openCh: make(chan snowflake.ID, 4), closeCh: make(chan struct{}, 4)}
	p.SetVoiceManager(&fakeVoiceMgr{conn: conn}, snowflake.ID(900))

	ready := make(chan error, 1)
	joined, err := p.JoinIfNotConnected(ctx, 1, 10, 100, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err })
	if err != nil || !joined {
		t.Fatalf("first JoinIfNotConnected failed: joined=%v err=%v", joined, err)
	}
	<-conn.openCh
	<-ready

	// Second JoinIfNotConnected on the same guild must NOT overwrite the existing session.
	joined2, err := p.JoinIfNotConnected(ctx, 1, 20, 200, nil, nil)
	if err != nil || joined2 {
		t.Fatalf("expected duplicate JoinIfNotConnected skipped, got joined=%v err=%v", joined2, err)
	}
	if vc, tc, ok := p.MonitoredChannels(1); !ok || vc != 10 || tc != 100 {
		t.Fatalf("existing session was modified: vc=%d tc=%d ok=%v", vc, tc, ok)
	}

	snaps := p.ActiveSessions()
	if len(snaps) != 1 || snaps[0].GuildID != 1 || snaps[0].VoiceChannelID != 10 || snaps[0].TextChannelID != 100 {
		t.Fatalf("unexpected ActiveSessions snapshot: %+v", snaps)
	}

	p.Shutdown(ctx)
	<-conn.closeCh
	if closedCalls.Load() != 0 || leftCalls.Load() != 0 {
		t.Fatalf("Shutdown must NOT fire onAllSessionsClosed (%d) or onSessionLeft (%d)", closedCalls.Load(), leftCalls.Load())
	}
}

type recordingProvider struct {
	name   string
	mu     sync.Mutex
	speeds []float64
	texts  []string
	done   chan struct{}
	target int
}

func (p *recordingProvider) Name() string { return p.name }
func (p *recordingProvider) SynthesizeRaw(_ context.Context, req SynthesisRequest) ([]byte, error) {
	p.mu.Lock()
	p.speeds = append(p.speeds, req.SpeedScale)
	p.texts = append(p.texts, req.Text)
	n := len(p.speeds)
	p.mu.Unlock()
	if p.target > 0 && n == p.target && p.done != nil {
		close(p.done)
	}
	return makeDummyOpusLE32(1), nil
}

func TestBurstSpeedBoostPerMessageAndCacheBehavior(t *testing.T) {
	if got := BurstSpeedBoostMultiplier(0); got != 1.0 {
		t.Fatalf("pending 0 = %v", got)
	}
	if got := BurstSpeedBoostMultiplier(1); got != 1.0 {
		t.Fatalf("pending 1 = %v", got)
	}
	if got := BurstSpeedBoostMultiplier(2); got != 1.15 {
		t.Fatalf("pending 2 = %v", got)
	}
	if got := BurstSpeedBoostMultiplier(3); got != 1.15 {
		t.Fatalf("pending 3 = %v", got)
	}
	if got := BurstSpeedBoostMultiplier(4); got != 1.30 {
		t.Fatalf("pending 4 = %v", got)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	prov := &recordingProvider{name: ProviderOpenJTalk}
	router := NewRouter(st, nil, nil, prov)
	defer router.Shutdown(ctx)

	// Normal speed cache miss -> cached.
	baseReq := SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", Text: "キャッシュ済み", SpeedScale: 1.0, VolumePercent: 100}
	if _, hit, err := router.Synthesize(ctx, baseReq); err != nil || hit {
		t.Fatalf("seed cache: hit=%v err=%v", hit, err)
	}
	// Boosted request for already-cached text -> immediate cache HIT without invoking provider!
	boostedHitReq := baseReq
	boostedHitReq.SpeedBoostMultiplier = 1.30
	if _, hit, err := router.Synthesize(ctx, boostedHitReq); err != nil || !hit {
		t.Fatalf("expected cache hit at normal speed before boost: hit=%v err=%v", hit, err)
	}
	if len(prov.speeds) != 1 {
		t.Fatalf("expected provider not called on cache hit, got %d calls", len(prov.speeds))
	}

	// Short chunk (<= 20 runes) skips burst boost so reusable short phrases always populate normal cache.
	shortMissReq := SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", Text: "未キャッシュ", SpeedScale: 1.0, VolumePercent: 100, SpeedBoostMultiplier: 1.30}
	if _, hit, err := router.Synthesize(ctx, shortMissReq); err != nil || hit {
		t.Fatalf("short miss failed: hit=%v err=%v", hit, err)
	}
	if math.Abs(prov.speeds[1]-1.0) > 1e-9 {
		t.Fatalf("expected short chunk (<=20 runes) to skip boost (1.0), got %v", prov.speeds[1])
	}
	if _, hit, err := router.Synthesize(ctx, shortMissReq); err != nil || !hit {
		t.Fatalf("expected short chunk cached for subsequent burst hit, got hit=%v err=%v", hit, err)
	}

	// Longer chunk (>= 21 runes) boosted cache miss -> synthesized at boosted speed AND NOT written to cache.
	missReq := SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", Text: "これは二十一文字以上の長い未キャッシュ文章のテストです", SpeedScale: 1.0, VolumePercent: 100, SpeedBoostMultiplier: 1.30}
	if _, hit, err := router.Synthesize(ctx, missReq); err != nil || hit {
		t.Fatalf("boosted miss failed: hit=%v err=%v", hit, err)
	}
	if math.Abs(prov.speeds[2]-1.30) > 1e-9 {
		t.Fatalf("expected boosted speed 1.30 for >=21 rune chunk, got %v", prov.speeds[2])
	}
	normalKey, _ := CacheKeyV3(missReq)
	if cached, err := st.GetAudioCache(ctx, normalKey, time.Now()); err != nil || cached != nil {
		t.Fatalf("boosted miss must NOT pollute cache, got entry=%+v err=%v", cached, err)
	}

	// Multi-chunk message evaluated once per message in runSessionWorker:
	// with 4 remaining messages queued behind it, every >=21-rune chunk receives 1.30x (clamped at 2.00).
	rec := &recordingProvider{name: ProviderOpenJTalk, done: make(chan struct{}), target: 2}
	r2 := NewRouter(st, nil, nil, rec)
	defer r2.Shutdown(ctx)
	p := NewPipeline(r2, nil)
	p.silenceFn = func() time.Duration { return 0 }
	sess := &guildSession{
		guildID: 1,
		queue:   NewGuildQueue(MaxGuildQueueSize),
		ctx:     ctx,
		stream:  newSessionOpusProvider(),
	}
	_ = sess.queue.Push(UtteranceTask{
		Request: SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", SpeedScale: 1.0, VolumePercent: 100},
		Chunks:  []string{"これは一つ目の長いテストチャンク文章になりますよ", "これは二つ目の長いテストチャンク文章になりますよ"},
	})
	for i := 0; i < 4; i++ {
		_ = sess.queue.Push(UtteranceTask{
			Request: SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", SpeedScale: 1.0, VolumePercent: 100},
			Chunks:  []string{"待機"},
		})
	}
	// Pop only the first task inside worker to verify both chunks share 1.30x even before other tasks drain.
	workerCtx, workerCancel := context.WithCancel(ctx)
	go func() {
		for {
			select {
			case <-workerCtx.Done():
				return
			default:
				_, _ = sess.stream.ProvideOpusFrame()
				time.Sleep(time.Millisecond)
			}
		}
	}()
	go p.runSessionWorker(workerCtx, sess)
	select {
	case <-rec.done:
	case <-time.After(2 * time.Second):
		workerCancel()
		t.Fatal("timed out waiting for multi-chunk boosted synthesis")
	}
	workerCancel()
	rec.mu.Lock()
	if len(rec.speeds) < 2 || math.Abs(rec.speeds[0]-1.30) > 1e-9 || math.Abs(rec.speeds[1]-1.30) > 1e-9 {
		t.Fatalf("expected both chunks of message to use identical 1.30x boost, got %v", rec.speeds)
	}
	rec.mu.Unlock()
}

type spyVoiceUDP struct {
	voice.UDPConn
	record func(string)
}

func (u *spyVoiceUDP) Close() error {
	u.record("udp.Close")
	return nil
}

type spyVoiceGateway struct {
	voice.Gateway
	record func(string)
}

func (g *spyVoiceGateway) Close() {
	g.record("gateway.Close")
}

type orderRecordingSynth struct {
	started chan struct{}
	record  func(string)
}

func (s *orderRecordingSynth) Synthesize(ctx context.Context, _ SynthesisRequest) ([]byte, bool, error) {
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	s.record("synthCanceled")
	return nil, false, ctx.Err()
}

func TestPipelineDisconnectClosesWorkerUDPAndGatewayBeforeConnClose(t *testing.T) {
	var (
		mu       sync.Mutex
		events   []string
		closeRem time.Duration
		hadDL    bool
	)
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	synth := &orderRecordingSynth{
		started: make(chan struct{}, 1),
		record:  record,
	}
	p := NewPipeline(synth, nil)
	p.silenceFn = func() time.Duration { return 0 }

	conn := &fakeVoiceConn{
		openCh:  make(chan snowflake.ID, 1),
		closeCh: make(chan struct{}, 1),
		udp:     &spyVoiceUDP{record: record},
		gateway: &spyVoiceGateway{record: record},
		onClose: func(ctx context.Context) {
			if dl, ok := ctx.Deadline(); ok {
				mu.Lock()
				hadDL = true
				closeRem = time.Until(dl)
				mu.Unlock()
			}
			record("conn.Close")
		},
	}
	p.SetVoiceManager(&fakeVoiceMgr{conn: conn}, snowflake.ID(900))

	ctx := context.Background()
	ready := make(chan error, 1)
	if err := p.Join(ctx, 1, 10, 100, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-conn.openCh
	if err := <-ready; err != nil {
		t.Fatalf("Join ready: %v", err)
	}

	if _, err := p.EnqueueText(1, 100, "切断テスト", SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal"}, nil, 90, true); err != nil {
		t.Fatalf("EnqueueText: %v", err)
	}
	select {
	case <-synth.started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for synthesis start")
	}

	if !p.Leave(ctx, 1) {
		t.Fatal("Leave returned false")
	}
	select {
	case <-conn.closeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for conn.Close")
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"synthCanceled", "udp.Close", "gateway.Close", "conn.Close"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected teardown order: got %v, want %v", events, want)
	}
	if !hadDL || closeRem <= 0 || closeRem > voiceCloseTimeout {
		t.Fatalf("expected conn.Close context deadline within (0, %s], hadDL=%v rem=%s", voiceCloseTimeout, hadDL, closeRem)
	}
}

func TestPipelineRapidForcedMoveKeepsLatestConnAndHandlesNilMgr(t *testing.T) {
	ctx := context.Background()
	guildID := snowflake.ID(700)
	botID := snowflake.ID(999)
	vc1 := snowflake.ID(101)
	vc2 := snowflake.ID(102)
	vc3 := snowflake.ID(103)

	var mu sync.Mutex
	var conns []*fakeVoiceConn
	var closeCounts []int
	mgr := &fakeVoiceMgr{
		factory: func(_ snowflake.ID) voice.Conn {
			mu.Lock()
			idx := len(conns)
			closeCounts = append(closeCounts, 0)
			c := &fakeVoiceConn{
				openCh:  make(chan snowflake.ID, 4),
				closeCh: make(chan struct{}, 4),
				onClose: func(_ context.Context) {
					mu.Lock()
					closeCounts[idx]++
					mu.Unlock()
				},
			}
			conns = append(conns, c)
			mu.Unlock()
			return c
		},
	}

	p := NewPipeline(&blockingSynth{}, nil)
	p.SetVoiceManager(mgr, botID)
	defer p.Shutdown(ctx)

	ready := make(chan error, 1)
	if err := p.Join(ctx, guildID, vc1, snowflake.ID(500), map[snowflake.ID]struct{}{snowflake.ID(1): {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if err := <-ready; err != nil {
		t.Fatalf("Join open: %v", err)
	}
	<-conns[0].openCh

	// Trigger rapid back-to-back forced moves VC1 -> VC2 -> VC3.
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: &vc2}, true)
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: &vc3}, true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(conns)
		var last *fakeVoiceConn
		if n > 0 {
			last = conns[n-1]
		}
		mu.Unlock()
		if last != nil && last.providerSeq.Load() > 0 {
			p.mu.Lock()
			sess := p.sessions[guildID]
			moving := sess != nil && sess.moving
			curVC := snowflake.ID(0)
			if sess != nil {
				curVC = sess.voiceChannelID
			}
			p.mu.Unlock()
			if !moving && curVC == vc3 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	total := len(conns)
	if total < 2 {
		mu.Unlock()
		t.Fatalf("expected >= 2 conns created during move sequence, got %d", total)
	}
	// Every earlier conn must be closed exactly once; the latest conn must stay open.
	for i := 0; i < total-1; i++ {
		if closeCounts[i] != 1 {
			mu.Unlock()
			t.Fatalf("expected conn[%d] closed exactly once, got %d", i, closeCounts[i])
		}
	}
	if closeCounts[total-1] != 0 {
		mu.Unlock()
		t.Fatalf("expected latest conn[%d] open, got closeCount=%d", total-1, closeCounts[total-1])
	}
	mu.Unlock()

	// Nil voice manager during forced move must NOT stick sess.moving = true.
	p.SetVoiceManager(nil, botID)
	vc4 := snowflake.ID(104)
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: &vc4}, true)
	p.mu.Lock()
	if sess := p.sessions[guildID]; sess != nil && sess.moving {
		p.mu.Unlock()
		t.Fatal("expected sess.moving to remain false when VoiceManager is nil")
	}
	p.mu.Unlock()
}

func TestPipelineJoinLeaveRaceClosesConnOnce(t *testing.T) {
	ctx := context.Background()
	guildID := snowflake.ID(701)
	vcID := snowflake.ID(201)

	openStarted := make(chan struct{})
	releaseOpen := make(chan struct{})
	var closeCount atomic.Int32
	conn := &fakeVoiceConn{
		openCh:   make(chan snowflake.ID, 1),
		closeCh:  make(chan struct{}, 2),
		openGate: releaseOpen,
		onClose: func(_ context.Context) {
			closeCount.Add(1)
		},
	}
	mgr := &fakeVoiceMgr{
		factory: func(_ snowflake.ID) voice.Conn {
			return conn
		},
	}

	p := NewPipeline(&blockingSynth{}, nil)
	p.SetVoiceManager(mgr, snowflake.ID(999))
	defer p.Shutdown(ctx)

	ready := make(chan error, 1)
	go func() {
		<-conn.openCh
		close(openStarted)
	}()
	if err := p.Join(ctx, guildID, vcID, snowflake.ID(301), map[snowflake.ID]struct{}{snowflake.ID(1): {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-openStarted

	// Leave while conn.Open is still blocked.
	if !p.Leave(ctx, guildID) {
		t.Fatal("expected Leave to return true")
	}
	close(releaseOpen)

	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for join ready callback")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && closeCount.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if got := closeCount.Load(); got != 1 {
		t.Fatalf("expected raced voice.Conn closed exactly once, got %d", got)
	}
}

func TestDictBoundedExpansionAndSanitizeControlCombining(t *testing.T) {
	// Literal 1 -> 128 rule on long input must stop strictly at MaxDictResultRunes.
	repl128 := strings.Repeat("あ", MaxDictReplacementRunes)
	longIn := strings.Repeat("a", 500)
	got := ApplyDictRules(longIn, []DictRule{{Pattern: "a", Replacement: repl128}})
	if n := utf8.RuneCountInString(got); n != MaxDictResultRunes {
		t.Fatalf("expected literal bounded expansion to %d runes, got %d", MaxDictResultRunes, n)
	}

	// Regex capture-group expansion must preserve capture semantics and cap at MaxDictResultRunes.
	compiled, err := ValidateAndCompileDictEntry(store.TTSDictEntry{
		Pattern:     `(x+)`,
		Replacement: "${1}" + strings.Repeat("い", 120),
		IsRegex:     true,
	})
	if err != nil {
		t.Fatalf("compile regex rule: %v", err)
	}
	gotRe := ApplyDictRules(strings.Repeat("x ", 100), []DictRule{compiled})
	if n := utf8.RuneCountInString(gotRe); n > MaxDictResultRunes {
		t.Fatalf("expected regex bounded expansion <= %d runes, got %d", MaxDictResultRunes, n)
	}
	if !strings.HasPrefix(gotRe, "xい") {
		t.Fatalf("expected capture group preserved at start, got %q", gotRe[:min(len(gotRe), 20)])
	}

	// Zero-width/BiDi format controls stripped; leading combining marks stripped; consecutive marks capped at 2;
	// Japanese voiced mark (か + U+3099) preserved.
	raw := "\u0300\u0301こ\u200bん\uFEFFに\u202Eち\u2066は\u0007 か\u3099 a\u0300\u0301\u0302\u0303\u0304"
	cleaned := SanitizeDiscordText(raw)
	want := "こんにちは か\u3099 a\u0300\u0301"
	if cleaned != want {
		t.Fatalf("unexpected sanitized output:\ngot:  %q\nwant: %q", cleaned, want)
	}
}

type prefetchSpySynth struct {
	mu      sync.Mutex
	calls   []string
	started map[string]chan struct{}
	gate    map[string]chan struct{}
}

func (s *prefetchSpySynth) Synthesize(ctx context.Context, req SynthesisRequest) ([]byte, bool, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req.Text)
	stCh := s.started[req.Text]
	gCh := s.gate[req.Text]
	s.mu.Unlock()
	if stCh != nil {
		select {
		case stCh <- struct{}{}:
		default:
		}
	}
	if gCh != nil {
		select {
		case <-gCh:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	return makeDummyOpusLE32(2), false, nil
}

type callbackInspector struct {
	p      *Pipeline
	called atomic.Bool
}

func (ci *callbackInspector) IsStageChannel(_ snowflake.ID) bool {
	_, _, _ = ci.p.MonitoredChannels(901)
	ci.called.Store(true)
	return false
}

func (ci *callbackInspector) NonBotMemberCount(_, _ snowflake.ID) (int, bool) {
	_, _, _ = ci.p.MonitoredChannels(901)
	return 2, true
}

func TestLayer4ZeroCopyLockFreePrefetchAsyncCacheAndGain(t *testing.T) {
	// 1. Zero-copy utteranceOpusProvider returns exact subslices & plain io.EOF.
	blob := makeDummyOpusLE32(2)
	u := newUtteranceOpusProvider(blob)
	f1, err := u.ProvideOpusFrame()
	if err != nil || len(f1) == 0 || &f1[0] != &blob[4] {
		t.Fatalf("expected zero-copy subslice for frame 1, got len=%d err=%v", len(f1), err)
	}
	if _, err := u.ProvideOpusFrame(); err != nil {
		t.Fatalf("frame 2 err: %v", err)
	}
	if _, err := u.ProvideOpusFrame(); err != io.EOF {
		t.Fatalf("expected plain io.EOF, got %v", err)
	}
	if _, err := newUtteranceOpusProvider([]byte{1, 0}).ProvideOpusFrame(); err != io.ErrUnexpectedEOF {
		t.Fatal("expected truncated header to return io.ErrUnexpectedEOF")
	}

	// 2. Concurrent lock-free sessionOpusProvider swap/read/skip/close.
	sp := newSessionOpusProvider()
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			sp.SetUtterance(newUtteranceOpusProvider(blob))
			if i%5 == 0 {
				sp.SkipCurrent()
			}
		}
	})
	wg.Go(func() {
		for range 500 {
			_, _ = sp.ProvideOpusFrame()
		}
	})
	wg.Wait()
	sp.Close()
	if _, err := sp.ProvideOpusFrame(); err != io.EOF {
		t.Fatalf("expected io.EOF after Close, got %v", err)
	}

	// 3. Depth-1 chunk prefetch overlaps chunk 2 synthesis with chunk 1 playback and cancels on Skip.
	ctx := context.Background()
	spy := &prefetchSpySynth{
		started: map[string]chan struct{}{"c1": make(chan struct{}, 1), "c2": make(chan struct{}, 1)},
		gate:    map[string]chan struct{}{"c2": make(chan struct{})},
	}
	p := NewPipeline(spy, nil)
	p.silenceFn = func() time.Duration { return 0 }
	sessCtx, sessCancel := context.WithCancel(ctx)
	sess := &guildSession{
		guildID:        901,
		voiceChannelID: 902,
		textChannelID:  903,
		queue:          NewGuildQueue(MaxGuildQueueSize),
		ctx:            sessCtx,
		cancel:         sessCancel,
		stream:         newSessionOpusProvider(),
	}
	playDone := make(chan error, 1)
	go func() {
		playDone <- p.playOne(ctx, sess, UtteranceTask{
			Request: SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal"},
			Chunks:  []string{"c1", "c2", "c3"},
		})
	}()
	select {
	case <-spy.started["c2"]:
	case <-time.After(2 * time.Second):
		t.Fatal("expected chunk c2 prefetched while c1 is playing")
	}
	sess.skipGen.Add(1)
	sess.mu.Lock()
	cancel := sess.synthCancel
	sess.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	select {
	case <-playDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected playOne to exit promptly after cancel")
	}
	spy.mu.Lock()
	if len(spy.calls) != 2 {
		t.Fatalf("expected c3 never synthesized after cancel, got calls=%v", spy.calls)
	}
	spy.mu.Unlock()

	// 4. HandleVoiceStateUpdate calls inspector outside p.mu (no deadlock calling MonitoredChannels).
	vc1 := snowflake.ID(902)
	vc2 := snowflake.ID(904)
	botID := snowflake.ID(999)
	ci := &callbackInspector{p: p}
	p.SetVoiceManager(&fakeVoiceMgr{conn: &fakeVoiceConn{openCh: make(chan snowflake.ID, 2), closeCh: make(chan struct{}, 2)}}, botID)
	p.SetInspector(ci)
	p.mu.Lock()
	p.sessions[901] = sess
	sess.vcMembers = map[snowflake.ID]map[snowflake.ID]struct{}{vc1: {1: {}}}
	p.mu.Unlock()
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: 901, UserID: botID, ChannelID: &vc2}, true)
	if !ci.called.Load() {
		t.Fatal("expected inspector invoked on forced move")
	}
	p.Shutdown(ctx)

	// 5. Router async cache write serves in-flight hit immediately and drains on Shutdown.
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)
	rp := &recordingProvider{name: ProviderOpenJTalk}
	router := NewRouter(st, nil, nil, rp)
	req := SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal", Text: "非同期テスト", SpeedScale: 1.0, VolumePercent: 100}
	if _, hit, err := router.Synthesize(ctx, req); err != nil || hit {
		t.Fatalf("initial miss failed: hit=%v err=%v", hit, err)
	}
	if _, hit, err := router.Synthesize(ctx, req); err != nil || !hit {
		t.Fatalf("expected immediate cache hit via in-flight/DB: hit=%v err=%v", hit, err)
	}
	router.Shutdown(ctx)
	key, _ := CacheKeyV3(req)
	if got, err := st.GetAudioCache(ctx, key, time.Now()); err != nil || got == nil {
		t.Fatalf("expected async write drained into SQLite on Shutdown, got=%+v err=%v", got, err)
	}

	// 6. readBoundedOpusBody handles Content-Length > 0, chunked (-1), and oversized rejection.
	sample := []byte("0123456789abcdef")
	if got, err := readBoundedOpusBody(bytes.NewReader(sample), int64(len(sample)), 64); err != nil || !bytes.Equal(got, sample) {
		t.Fatalf("known Content-Length read failed: got=%q err=%v", got, err)
	}
	if got, err := readBoundedOpusBody(bytes.NewReader(sample), -1, 64); err != nil || !bytes.Equal(got, sample) {
		t.Fatalf("chunked read failed: got=%q err=%v", got, err)
	}
	if _, err := readBoundedOpusBody(bytes.NewReader(sample), int64(len(sample)), 8); err == nil {
		t.Fatal("expected oversized Content-Length rejected")
	}
	if _, err := readBoundedOpusBody(bytes.NewReader(sample), -1, 8); err == nil {
		t.Fatal("expected oversized chunked body rejected")
	}

	// 7. ScalePCM16LEInPlace Q15 exact value, clamping, zero gain, identity gain, negative samples.
	pcm := make([]byte, 8)
	neg10k := int16(-10000)
	min16 := int16(-32768)
	binary.LittleEndian.PutUint16(pcm[0:2], 10000)
	binary.LittleEndian.PutUint16(pcm[2:4], uint16(neg10k))
	binary.LittleEndian.PutUint16(pcm[4:6], 32767)
	binary.LittleEndian.PutUint16(pcm[6:8], uint16(min16))

	ScalePCM16LEInPlace(pcm, 1.0)
	if int16(binary.LittleEndian.Uint16(pcm[0:2])) != 10000 {
		t.Fatal("identity gain modified sample")
	}
	ScalePCM16LEInPlace(pcm, 0.40)
	if got := int16(binary.LittleEndian.Uint16(pcm[0:2])); got != 4000 {
		t.Fatalf("expected 10000*0.40 == 4000, got %d", got)
	}
	if got := int16(binary.LittleEndian.Uint16(pcm[2:4])); got != -4000 {
		t.Fatalf("expected -10000*0.40 == -4000, got %d", got)
	}
	ScalePCM16LEInPlace(pcm, 10.0)
	if got := int16(binary.LittleEndian.Uint16(pcm[4:6])); got != 32767 {
		t.Fatalf("expected positive clamp 32767, got %d", got)
	}
	if got := int16(binary.LittleEndian.Uint16(pcm[6:8])); got != -32768 {
		t.Fatalf("expected negative clamp -32768, got %d", got)
	}
	ScalePCM16LEInPlace(pcm, 0)
	if !bytes.Equal(pcm, make([]byte, 8)) {
		t.Fatalf("expected zero gain to clear pcm, got %v", pcm)
	}
}

func TestLayer5TextProcessingParity(t *testing.T) {
	plain := "今日はいい天気ですね。明日も晴れるといいな。"
	if got := SanitizeDiscordText(plain); got != plain {
		t.Fatalf("plain fast path altered text: got %q want %q", got, plain)
	}
	rich := "```\ncode\n``` `inline` ||secret|| [リンク](https://example.com) <https://a.test> https://b.test <:wave_hand:123> <@456> **太字** __下線__ ~~取消~~ *斜体* ❗❗"
	gotRich := SanitizeDiscordText(rich)
	for _, want := range []string{"コード省略", "伏せ字", "リンク", "URL省略", "wave hand", "太字", "下線", "取消", "斜体", "！"} {
		if !strings.Contains(gotRich, want) {
			t.Fatalf("missing %q in sanitized output %q", want, gotRich)
		}
	}
	if strings.Contains(gotRich, "！！") {
		t.Fatalf("expected deduplicated exclamation in %q", gotRich)
	}

	// Byte-offset hard split on multi-byte UTF-8 text without punctuation must preserve all runes.
	longJP := strings.Repeat("あいうえお", 30) // 150 runes
	chunks := chunkSanitizedText(longJP, 60)
	if len(chunks) != 3 || strings.Join(chunks, "") != longJP {
		t.Fatalf("unexpected chunk split: count=%d totalLen=%d want=%d", len(chunks), len(strings.Join(chunks, "")), len(longJP))
	}
	for i, c := range chunks {
		if !utf8.ValidString(c) {
			t.Fatalf("chunk %d invalid UTF-8", i)
		}
	}
}

func BenchmarkSanitizeDiscordTextPlain(b *testing.B) {
	plain := "今日はいい天気ですね。明日も晴れるといいな。ボイスチャンネルで少し話しましょう。"
	for i := 0; i < b.N; i++ {
		_ = SanitizeDiscordText(plain)
	}
}

func BenchmarkChunkTextWithRules(b *testing.B) {
	rules := []DictRule{
		{Pattern: "VRChat", Replacement: "ブイアールチャット"},
		{Pattern: "VC", Replacement: "ブイシー"},
	}
	text := "VRChatのVCで今日のアップデートについて話しましょう。とても面白い機能が増えました！"
	for i := 0; i < b.N; i++ {
		_ = ChunkTextWithRules(text, rules, DefaultMaxChunkRunes)
	}
}

func TestReadBoundedOpusBody(t *testing.T) {
	payload := []byte("0123456789abcdef")

	// Exact Content-Length fast path.
	got, err := readBoundedOpusBody(bytes.NewReader(payload), int64(len(payload)), 64)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("exact length: got=%q err=%v", got, err)
	}

	// Unknown Content-Length (-1) path.
	got, err = readBoundedOpusBody(bytes.NewReader(payload), -1, 64)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("unknown length: got=%q err=%v", got, err)
	}

	// Content-Length exceeds maxBytes.
	if _, err := readBoundedOpusBody(bytes.NewReader(payload), 100, 64); err == nil {
		t.Fatal("expected error for Content-Length > maxBytes")
	}

	// Unknown length exceeds maxBytes.
	if _, err := readBoundedOpusBody(bytes.NewReader(bytes.Repeat([]byte("a"), 65)), -1, 64); err == nil {
		t.Fatal("expected error for unknown-length body > maxBytes")
	}

	// Truncated body shorter than Content-Length.
	if _, err := readBoundedOpusBody(bytes.NewReader(payload[:5]), int64(len(payload)), 64); err == nil {
		t.Fatal("expected error for truncated body")
	}

	// Body with extra trailing bytes beyond positive Content-Length (still within maxBytes).
	got, err = readBoundedOpusBody(bytes.NewReader(payload), 10, 64)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("extra trailing within limit: got=%q err=%v", got, err)
	}

	// Body with extra trailing bytes exceeding maxBytes.
	if _, err := readBoundedOpusBody(bytes.NewReader(bytes.Repeat([]byte("x"), 65)), 10, 64); err == nil {
		t.Fatal("expected error for trailing bytes pushing past maxBytes")
	}
}

func TestPipelineSkipCurrentPreservesQueueAndSkipClearsAll(t *testing.T) {
	ctx := context.Background()
	guildID := snowflake.ID(900)
	vcID := snowflake.ID(901)
	tcID := snowflake.ID(902)
	botID := snowflake.ID(999)

	var (
		mu      sync.Mutex
		seen    []string
		started = make(chan string, 4)
		blockCh = make(chan struct{})
	)
	synth := &sequenceBlockingSynth{
		onSynth: func(ctx context.Context, req SynthesisRequest) ([]byte, bool, error) {
			mu.Lock()
			seen = append(seen, req.Text)
			mu.Unlock()
			started <- req.Text
			if req.Text == "first" || req.Text == "clear1" {
				select {
				case <-blockCh:
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			}
			return makeDummyOpusLE32(1), false, nil
		},
	}

	p := NewPipeline(synth, nil)
	p.silenceFn = func() time.Duration { return 0 }
	conn := &drainingFakeVoiceConn{
		fakeVoiceConn: fakeVoiceConn{openCh: make(chan snowflake.ID, 4), closeCh: make(chan struct{}, 4)},
		stopCh:        make(chan struct{}),
	}
	defer close(conn.stopCh)
	p.SetVoiceManager(&fakeVoiceMgr{factory: func(_ snowflake.ID) voice.Conn { return conn }}, botID)
	defer p.Shutdown(context.Background())

	ready := make(chan error, 1)
	if err := p.Join(ctx, guildID, vcID, tcID, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-conn.openCh
	<-ready

	req := SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: DefaultOpenJTalkVoiceID}
	if _, err := p.EnqueueText(guildID, tcID, "first", req, nil, 90, true); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnqueueText(guildID, tcID, "second", req, nil, 90, true); err != nil {
		t.Fatal(err)
	}

	if got := <-started; got != "first" {
		t.Fatalf("expected first started, got %q", got)
	}
	if !p.SkipCurrent(guildID) {
		t.Fatal("expected SkipCurrent to return true")
	}
	select {
	case got := <-started:
		if got != "second" {
			t.Fatalf("expected second to play after SkipCurrent, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second message after SkipCurrent")
	}

	// Verify Skip clears pending queue.
	if _, err := p.EnqueueText(guildID, tcID, "clear1", req, nil, 90, true); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnqueueText(guildID, tcID, "clear2", req, nil, 90, true); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-started:
		if got != "clear1" {
			t.Fatalf("expected clear1 started, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for clear1 to start")
	}
	if !p.Skip(guildID) {
		t.Fatal("expected Skip to return true")
	}
	select {
	case unexpected := <-started:
		t.Fatalf("expected queue cleared by Skip, but got %q", unexpected)
	case <-time.After(150 * time.Millisecond):
	}
}

type drainingFakeVoiceConn struct {
	fakeVoiceConn
	stopCh chan struct{}
}

func (d *drainingFakeVoiceConn) SetOpusFrameProvider(prov voice.OpusFrameProvider) {
	d.fakeVoiceConn.SetOpusFrameProvider(prov)
	go func() {
		for {
			select {
			case <-d.stopCh:
				return
			default:
				if _, err := prov.ProvideOpusFrame(); err != nil {
					time.Sleep(time.Millisecond)
				}
			}
		}
	}()
}

type sequenceBlockingSynth struct {
	onSynth func(ctx context.Context, req SynthesisRequest) ([]byte, bool, error)
}

func (s *sequenceBlockingSynth) Synthesize(ctx context.Context, req SynthesisRequest) ([]byte, bool, error) {
	return s.onSynth(ctx, req)
}

func TestNormalizedPitchScaleConversion(t *testing.T) {
	cases := []struct {
		provider string
		native   float64
		norm     float64
	}{
		{ProviderOpenJTalk, 0, 0},
		{ProviderOpenJTalk, 12, 5},
		{ProviderOpenJTalk, -12, -5},
		{ProviderOpenJTalk, 6, 2.5},
		{ProviderOpenJTalk, 99, 5},
		{ProviderChibi, 0, 0},
		{ProviderChibi, 6, 5},
		{ProviderChibi, -3, -2.5},
		{ProviderVoicevox, 0, 0},
		{ProviderVoicevox, 0.15, 5},
		{ProviderVoicevox, -0.075, -2.5},
		{ProviderVoicevox, -1.0, -5},
	}
	for _, tc := range cases {
		got := NormalizePitchToScale(tc.provider, tc.native)
		if math.Abs(got-tc.norm) > 1e-6 {
			t.Fatalf("NormalizePitchToScale(%s, %v) = %v, want %v", tc.provider, tc.native, got, tc.norm)
		}
		if math.Signbit(got) && got == 0 {
			t.Fatalf("NormalizePitchToScale(%s, %v) returned -0.0", tc.provider, tc.native)
		}
	}

	// Denormalization + clamping + rounding.
	if got := DenormalizePitchFromScale(ProviderOpenJTalk, 5); got != 12 {
		t.Fatalf("openjtalk +5 => %v", got)
	}
	if got := DenormalizePitchFromScale(ProviderChibi, -5); got != -6 {
		t.Fatalf("chibi -5 => %v", got)
	}
	if got := DenormalizePitchFromScale(ProviderVoicevox, 2.5); got != 0.075 {
		t.Fatalf("voicevox +2.5 => %v", got)
	}
	if got := DenormalizePitchFromScale(ProviderVoicevox, 99); got != 0.15 {
		t.Fatalf("voicevox clamp => %v", got)
	}
	if got := DenormalizePitchFromScale(ProviderOpenJTalk, math.Copysign(0, -1)); got != 0 || math.Signbit(got) {
		t.Fatalf("expected +0.0, got %v", got)
	}
}

func TestSpeakerCatalogGrouping(t *testing.T) {
	cat := NewSpeakerCatalog(nil, nil)
	if err := cat.UpdateFromSpeakers(context.Background(), []Style{
		{ID: 1, SpeakerName: "ずんだもん", StyleName: "あまあま", SpeakerUUID: "z"},
		{ID: 3, SpeakerName: "ずんだもん", StyleName: "ノーマル", SpeakerUUID: "z"},
		{ID: 2, SpeakerName: "四国めたん", StyleName: "ノーマル", SpeakerUUID: "m"},
		{ID: 8, SpeakerName: "春日部つむぎ", StyleName: "あまあま", SpeakerUUID: "t"},
	}); err != nil {
		t.Fatalf("UpdateFromSpeakers: %v", err)
	}

	groups := cat.Speakers()
	if len(groups) != 3 {
		t.Fatalf("expected 3 speaker groups, got %d", len(groups))
	}
	if groups[0].SpeakerName != "ずんだもん" || groups[0].PreferredStyle().ID != 3 {
		t.Fatalf("expected zundamon first with preferred style 3, got %+v", groups[0])
	}
	if groups[1].SpeakerName != "四国めたん" || groups[1].PreferredStyle().ID != 2 {
		t.Fatalf("expected metan second with preferred style 2, got %+v", groups[1])
	}
	if groups[2].SpeakerName != "春日部つむぎ" || groups[2].PreferredStyle().ID != 8 {
		t.Fatalf("expected tsumugi third falling back to first style 8, got %+v", groups[2])
	}
	zStyles := cat.StylesForSpeaker("ずんだもん")
	if len(zStyles) != 2 || zStyles[0].ID != 1 || zStyles[1].ID != 3 {
		t.Fatalf("unexpected zundamon styles: %+v", zStyles)
	}
}

type immediateSynth struct {
	called chan string
	blob   []byte
}

func (s *immediateSynth) Synthesize(_ context.Context, req SynthesisRequest) ([]byte, bool, error) {
	if s.called != nil {
		select {
		case s.called <- req.Text:
		default:
		}
	}
	return s.blob, false, nil
}

type stubCloseGateway struct {
	voice.Gateway
	closeFn func()
}

func (g *stubCloseGateway) Close() {
	if g.closeFn != nil {
		g.closeFn()
	}
}

func TestShouldRecoverVoiceGatewayClose(t *testing.T) {
	recoverable := []struct {
		name string
		err  error
	}{
		{"4006 direct", &websocket.CloseError{Code: 4006, Text: "Session is no longer valid."}},
		{"4006 wrapped", fmt.Errorf("failed to open voice gateway connection: %w", &websocket.CloseError{Code: 4006, Text: "Session is no longer valid."})},
		{"4009", &websocket.CloseError{Code: 4009, Text: "Session timeout"}},
		{"4011", &websocket.CloseError{Code: 4011, Text: "Server not found"}},
		{"4015", &websocket.CloseError{Code: 4015, Text: "Voice server crashed"}},
		{"1006", &websocket.CloseError{Code: 1006, Text: "abnormal closure"}},
		{"EOF", io.EOF},
		{"generic timeout", errors.New("dial timeout")},
	}
	for _, tc := range recoverable {
		if !ShouldRecoverVoiceGatewayClose(tc.err) {
			t.Fatalf("expected recoverable for %s (%v)", tc.name, tc.err)
		}
	}

	nonRecoverable := []struct {
		name string
		err  error
	}{
		{"nil", nil},
		{"context.Canceled", context.Canceled},
		{"net.ErrClosed", net.ErrClosed},
		{"ErrGatewayPayload", discord.ErrGatewayPayload},
		{"4014 direct", &websocket.CloseError{Code: 4014, Text: "Disconnected"}},
		{"4014 wrapped", fmt.Errorf("wrapped: %w", &websocket.CloseError{Code: 4014, Text: "Disconnected"})},
		{"4022", &websocket.CloseError{Code: 4022, Text: "Call terminated"}},
		{"4004", &websocket.CloseError{Code: 4004, Text: "Auth failed"}},
		{"4016", &websocket.CloseError{Code: 4016, Text: "Unknown encryption mode"}},
		{"4017", &websocket.CloseError{Code: 4017, Text: "DAVE required"}},
		{"4021", &websocket.CloseError{Code: 4021, Text: "Rate limited"}},
		{"ErrGatewayAlreadyConnected", discord.ErrGatewayAlreadyConnected},
	}
	for _, tc := range nonRecoverable {
		if ShouldRecoverVoiceGatewayClose(tc.err) {
			t.Fatalf("expected non-recoverable for %s (%v)", tc.name, tc.err)
		}
	}
}

func TestPipelineRecoverVoiceConnFreshSessionAndPlayback(t *testing.T) {
	ctx := context.Background()
	guildID := snowflake.ID(810)
	botID := snowflake.ID(999)
	vcID := snowflake.ID(101)
	tcID := snowflake.ID(501)

	synth := &immediateSynth{
		called: make(chan string, 2),
		blob:   makeDummyOpusLE32(1),
	}
	p := NewPipeline(synth, nil)
	p.silenceFn = func() time.Duration { return 0 }
	p.disconnectAckWait = 250 * time.Millisecond
	p.recoverBackoffs = []time.Duration{0, 10 * time.Millisecond, 10 * time.Millisecond}

	var leftCalls, allClosedCalls atomic.Int32
	p.SetOnSessionLeft(func(snowflake.ID) { leftCalls.Add(1) })
	p.SetOnAllSessionsClosed(func(context.Context) { allClosedCalls.Add(1) })

	var (
		mu       sync.Mutex
		events   []string
		connIdx  int
		conns    []*fakeVoiceConn
		conn1Cls = make(chan struct{}, 1)
	)
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	mgr := &fakeVoiceMgr{
		factory: func(_ snowflake.ID) voice.Conn {
			mu.Lock()
			connIdx++
			idx := connIdx
			c := &fakeVoiceConn{
				openCh:  make(chan snowflake.ID, 4),
				closeCh: make(chan struct{}, 4),
				onClose: func(_ context.Context) {
					record(fmt.Sprintf("conn%d.Close", idx))
					if idx == 1 {
						select {
						case conn1Cls <- struct{}{}:
						default:
						}
					}
				},
			}
			conns = append(conns, c)
			events = append(events, fmt.Sprintf("conn%d.Create", idx))
			mu.Unlock()
			return c
		},
	}
	p.SetVoiceManager(mgr, botID)
	defer p.Shutdown(ctx)

	ready := make(chan error, 1)
	if err := p.Join(ctx, guildID, vcID, tcID, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if err := <-ready; err != nil {
		t.Fatalf("Join ready: %v", err)
	}
	conn1 := conns[0]
	<-conn1.openCh

	cause := fmt.Errorf("failed to open voice gateway connection: %w", &websocket.CloseError{Code: 4006, Text: "Session is no longer valid."})
	if !p.RecoverVoiceConn(guildID, conn1, cause) {
		t.Fatal("expected RecoverVoiceConn to handle 4006")
	}

	select {
	case <-conn1Cls:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for conn1.Close")
	}

	// Ensure conn2 waits for disconnect ACK before being created.
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	createdBeforeAck := len(conns)
	mu.Unlock()
	if createdBeforeAck != 1 {
		t.Fatalf("expected conn2 to wait for disconnect ACK, got %d conns", createdBeforeAck)
	}

	// Echo VOICE_STATE_UPDATE(channel_id=nil) to unblock fresh join without tearing down session.
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: nil}, true)

	deadline := time.Now().Add(2 * time.Second)
	var conn2 *fakeVoiceConn
	for time.Now().Before(deadline) {
		mu.Lock()
		if len(conns) >= 2 {
			conn2 = conns[1]
		}
		mu.Unlock()
		if conn2 != nil && conn2.providerSeq.Load() > 0 {
			p.mu.Lock()
			sess := p.sessions[guildID]
			moving := sess != nil && sess.moving
			p.mu.Unlock()
			if !moving {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if conn2 == nil {
		t.Fatal("expected conn2 created after disconnect ACK")
	}
	select {
	case gotVC := <-conn2.openCh:
		if gotVC != vcID {
			t.Fatalf("expected conn2 opened on VC %d, got %d", vcID, gotVC)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for conn2.Open")
	}
	if conn2.providerSeq.Load() == 0 {
		t.Fatal("expected SetOpusFrameProvider called on conn2")
	}
	if leftCalls.Load() != 0 || allClosedCalls.Load() != 0 {
		t.Fatalf("expected no leave/empty callbacks during recovery, got left=%d allClosed=%d", leftCalls.Load(), allClosedCalls.Load())
	}

	mu.Lock()
	seq := strings.Join(events, ",")
	mu.Unlock()
	want := "conn1.Create,conn1.Close,conn2.Create"
	if seq != want {
		t.Fatalf("unexpected recovery order: got %q, want %q", seq, want)
	}

	// Verify subsequent TTS playback works cleanly on recovered session.
	if _, err := p.EnqueueText(guildID, tcID, "復旧テスト", SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal"}, nil, 90, true); err != nil {
		t.Fatalf("EnqueueText after recovery: %v", err)
	}
	select {
	case got := <-synth.called:
		if got != "復旧テスト" {
			t.Fatalf("unexpected synthesized text: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for synthesis on recovered session")
	}
}

func TestPipelineRecoverVoiceConnRetriesAndExhaustion(t *testing.T) {
	t.Run("recovers after transient failure", func(t *testing.T) {
		ctx := context.Background()
		guildID := snowflake.ID(811)
		botID := snowflake.ID(999)
		vcID := snowflake.ID(101)

		p := NewPipeline(&immediateSynth{blob: makeDummyOpusLE32(1)}, nil)
		p.disconnectAckWait = 30 * time.Millisecond
		p.recoverBackoffs = []time.Duration{0, 10 * time.Millisecond, 10 * time.Millisecond}

		var leftCalls, allClosedCalls atomic.Int32
		p.SetOnSessionLeft(func(snowflake.ID) { leftCalls.Add(1) })
		p.SetOnAllSessionsClosed(func(context.Context) { allClosedCalls.Add(1) })

		var (
			mu          sync.Mutex
			conns       []*fakeVoiceConn
			closeCounts = map[int]int{}
		)
		mgr := &fakeVoiceMgr{
			factory: func(_ snowflake.ID) voice.Conn {
				mu.Lock()
				idx := len(conns) + 1
				var openErr error
				if idx == 2 {
					openErr = errors.New("transient failure")
				}
				c := &fakeVoiceConn{
					openCh:  make(chan snowflake.ID, 2),
					closeCh: make(chan struct{}, 2),
					openErr: openErr,
					onClose: func(_ context.Context) {
						mu.Lock()
						closeCounts[idx]++
						mu.Unlock()
					},
				}
				conns = append(conns, c)
				mu.Unlock()
				return c
			},
		}
		p.SetVoiceManager(mgr, botID)
		defer p.Shutdown(ctx)

		ready := make(chan error, 1)
		if err := p.Join(ctx, guildID, vcID, 500, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
			t.Fatalf("Join: %v", err)
		}
		<-ready
		<-conns[0].openCh

		if !p.RecoverVoiceConn(guildID, conns[0], &websocket.CloseError{Code: 4006}) {
			t.Fatal("expected RecoverVoiceConn true")
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := len(conns)
			var c3 *fakeVoiceConn
			if n >= 3 {
				c3 = conns[2]
			}
			mu.Unlock()
			if c3 != nil && c3.providerSeq.Load() > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(conns) != 3 {
			t.Fatalf("expected 3 conns (initial + failed retry + success), got %d", len(conns))
		}
		if closeCounts[1] != 1 || closeCounts[2] != 1 || closeCounts[3] != 0 {
			t.Fatalf("unexpected closeCounts: %+v", closeCounts)
		}
		if leftCalls.Load() != 0 || allClosedCalls.Load() != 0 {
			t.Fatalf("expected session preserved, got left=%d allClosed=%d", leftCalls.Load(), allClosedCalls.Load())
		}
	})

	t.Run("tears down when retries exhausted", func(t *testing.T) {
		ctx := context.Background()
		guildID := snowflake.ID(812)
		botID := snowflake.ID(999)
		vcID := snowflake.ID(101)

		p := NewPipeline(&immediateSynth{blob: makeDummyOpusLE32(1)}, nil)
		p.disconnectAckWait = 20 * time.Millisecond
		p.recoverBackoffs = []time.Duration{0, 10 * time.Millisecond}

		leftCh := make(chan snowflake.ID, 2)
		allClosedCh := make(chan struct{}, 2)
		p.SetOnSessionLeft(func(gid snowflake.ID) { leftCh <- gid })
		p.SetOnAllSessionsClosed(func(context.Context) { allClosedCh <- struct{}{} })

		var (
			mu    sync.Mutex
			conns []*fakeVoiceConn
		)
		mgr := &fakeVoiceMgr{
			factory: func(_ snowflake.ID) voice.Conn {
				mu.Lock()
				var openErr error
				if len(conns) >= 1 {
					openErr = errors.New("persistent failure")
				}
				c := &fakeVoiceConn{
					openCh:  make(chan snowflake.ID, 2),
					closeCh: make(chan struct{}, 2),
					openErr: openErr,
				}
				conns = append(conns, c)
				mu.Unlock()
				return c
			},
		}
		p.SetVoiceManager(mgr, botID)
		defer p.Shutdown(ctx)

		ready := make(chan error, 1)
		if err := p.Join(ctx, guildID, vcID, 500, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
			t.Fatalf("Join: %v", err)
		}
		<-ready
		<-conns[0].openCh

		if !p.RecoverVoiceConn(guildID, conns[0], &websocket.CloseError{Code: 4006}) {
			t.Fatal("expected RecoverVoiceConn true")
		}

		select {
		case gid := <-leftCh:
			if gid != guildID {
				t.Fatalf("unexpected left guildID: %d", gid)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for onSessionLeft after retry exhaustion")
		}
		select {
		case <-allClosedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for onAllSessionsClosed after retry exhaustion")
		}
		if got := p.ActiveSessionCount(); got != 0 {
			t.Fatalf("expected 0 active sessions, got %d", got)
		}
	})
}

func TestPipelineRecoverVoiceConnEmptyVCNonRecoverableStaleAndWrapper(t *testing.T) {
	t.Run("aborts on empty VC without creating new conn", func(t *testing.T) {
		ctx := context.Background()
		guildID := snowflake.ID(813)
		botID := snowflake.ID(999)
		vcID := snowflake.ID(101)

		p := NewPipeline(&immediateSynth{blob: makeDummyOpusLE32(1)}, nil)
		p.disconnectAckWait = 20 * time.Millisecond
		p.recoverBackoffs = []time.Duration{0}
		p.SetInspector(&fakeInspector{memberCounts: map[snowflake.ID]int{vcID: 0}})

		leftCh := make(chan struct{}, 1)
		allClosedCh := make(chan struct{}, 1)
		p.SetOnSessionLeft(func(snowflake.ID) { leftCh <- struct{}{} })
		p.SetOnAllSessionsClosed(func(context.Context) { allClosedCh <- struct{}{} })

		var createCalls atomic.Int32
		conn1 := &fakeVoiceConn{openCh: make(chan snowflake.ID, 2), closeCh: make(chan struct{}, 2)}
		mgr := &fakeVoiceMgr{factory: func(_ snowflake.ID) voice.Conn {
			createCalls.Add(1)
			return conn1
		}}
		p.SetVoiceManager(mgr, botID)
		defer p.Shutdown(ctx)

		ready := make(chan error, 1)
		if err := p.Join(ctx, guildID, vcID, 500, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
			t.Fatalf("Join: %v", err)
		}
		<-ready
		<-conn1.openCh

		if !p.RecoverVoiceConn(guildID, conn1, &websocket.CloseError{Code: 4006}) {
			t.Fatal("expected RecoverVoiceConn true")
		}
		select {
		case <-leftCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for empty-VC leave")
		}
		select {
		case <-allClosedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for empty-VC allClosed")
		}
		if createCalls.Load() != 1 {
			t.Fatalf("expected no replacement conn created for empty VC, got %d", createCalls.Load())
		}
	})

	t.Run("non-recoverable 4014 returns false and stale conns suppressed", func(t *testing.T) {
		ctx := context.Background()
		guildID := snowflake.ID(814)
		botID := snowflake.ID(999)
		vcID := snowflake.ID(101)

		p := NewPipeline(&immediateSynth{blob: makeDummyOpusLE32(1)}, nil)
		conn1 := &fakeVoiceConn{openCh: make(chan snowflake.ID, 2), closeCh: make(chan struct{}, 2)}
		staleConn := &fakeVoiceConn{openCh: make(chan snowflake.ID, 2), closeCh: make(chan struct{}, 2)}
		p.SetVoiceManager(&fakeVoiceMgr{conn: conn1}, botID)

		ready := make(chan error, 1)
		if err := p.Join(ctx, guildID, vcID, 500, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
			t.Fatalf("Join: %v", err)
		}
		<-ready
		<-conn1.openCh

		// Non-recoverable 4014 lets disgo close normally without setting moving=true.
		if p.RecoverVoiceConn(guildID, conn1, &websocket.CloseError{Code: 4014, Text: "Disconnected"}) {
			t.Fatal("expected RecoverVoiceConn to return false for 4014")
		}
		p.mu.Lock()
		moving := p.sessions[guildID].moving
		p.mu.Unlock()
		if moving {
			t.Fatal("expected sess.moving to stay false after 4014")
		}

		// Stale superseded conn is suppressed (returns true).
		if !p.RecoverVoiceConn(guildID, staleConn, &websocket.CloseError{Code: 4006}) {
			t.Fatal("expected stale conn close to be suppressed")
		}

		// After Leave, close on old conn is suppressed.
		p.Leave(ctx, guildID)
		if !p.RecoverVoiceConn(guildID, conn1, &websocket.CloseError{Code: 4006}) {
			t.Fatal("expected post-Leave conn close to be suppressed")
		}

		// During Shutdown, close is suppressed.
		p.Shutdown(ctx)
		if !p.RecoverVoiceConn(guildID, conn1, &websocket.CloseError{Code: 4006}) {
			t.Fatal("expected Shutdown conn close to be suppressed")
		}
	})

	t.Run("conn wrapper intercepts 4006 and delegates 4014", func(t *testing.T) {
		ctx := context.Background()
		guildID := snowflake.ID(815)
		botID := snowflake.ID(999)
		vcID := snowflake.ID(101)

		p := NewPipeline(&immediateSynth{blob: makeDummyOpusLE32(1)}, nil)
		p.disconnectAckWait = 20 * time.Millisecond
		p.recoverBackoffs = []time.Duration{0}

		var (
			mu            sync.Mutex
			capturedClose voice.CloseHandlerFunc
			stateUpdates  []*snowflake.ID
			removedCalls  atomic.Int32
			createCalls   atomic.Int32
			realConn      voice.Conn
			fakeConn2     = &fakeVoiceConn{openCh: make(chan snowflake.ID, 2), closeCh: make(chan struct{}, 2)}
		)

		factory := newRecoveringConnCreateFuncWithGateway(p, func(_ godave.Session, _ voice.EventHandlerFunc, closeHandler voice.CloseHandlerFunc, _ ...voice.GatewayConfigOpt) voice.Gateway {
			mu.Lock()
			capturedClose = closeHandler
			mu.Unlock()
			return &stubCloseGateway{}
		})

		stateUpdateFn := func(_ context.Context, _ snowflake.ID, chID *snowflake.ID, _, _ bool) error {
			mu.Lock()
			stateUpdates = append(stateUpdates, chID)
			mu.Unlock()
			return nil
		}
		removeFn := func() { removedCalls.Add(1) }

		mgr := &fakeVoiceMgr{factory: func(gid snowflake.ID) voice.Conn {
			n := createCalls.Add(1)
			if n == 1 {
				realConn = factory(gid, botID, stateUpdateFn, removeFn)
				// Seed channel ID on realConn without waiting for a live Discord gateway handshake.
				realConn.HandleVoiceStateUpdate(gateway.EventVoiceStateUpdate{
					VoiceState: discord.VoiceState{GuildID: gid, UserID: botID, ChannelID: &vcID, SessionID: "s1"},
				})
				return realConn
			}
			return fakeConn2
		}}
		p.SetVoiceManager(mgr, botID)
		defer p.Shutdown(ctx)

		// Inject session bound to realConn directly to avoid blocking on real disgo Open().
		sCtx, sCancel := context.WithCancel(context.Background())
		sess := &guildSession{
			guildID:        guildID,
			voiceChannelID: vcID,
			textChannelID:  500,
			moveGen:        1,
			queue:          NewGuildQueue(MaxGuildQueueSize),
			ctx:            sCtx,
			cancel:         sCancel,
			vcMembers:      map[snowflake.ID]map[snowflake.ID]struct{}{vcID: {42: {}}},
			conn:           mgr.CreateConn(guildID),
		}
		p.mu.Lock()
		p.sessions[guildID] = sess
		p.mu.Unlock()

		mu.Lock()
		cb := capturedClose
		mu.Unlock()
		if cb == nil {
			t.Fatal("expected gateway close handler captured")
		}

		// 4006 must be intercepted by RecoverVoiceConn (creating fakeConn2) instead of disgo's same-channel Open.
		cb(nil, &websocket.CloseError{Code: 4006, Text: "Session is no longer valid."})
		select {
		case gotVC := <-fakeConn2.openCh:
			if gotVC != vcID {
				t.Fatalf("expected recovery open on %d, got %d", vcID, gotVC)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for wrapper-triggered recovery conn2.Open")
		}
		if createCalls.Load() != 2 {
			t.Fatalf("expected 2 CreateConn calls after 4006 recovery, got %d", createCalls.Load())
		}
		mu.Lock()
		for _, chID := range stateUpdates {
			if chID != nil && *chID == vcID {
				mu.Unlock()
				t.Fatal("disgo same-channel reopen should not have been invoked for 4006")
			}
		}
		mu.Unlock()

		// Test 4014 and 4004 delegation on a fresh wrapped conn.
		// Under disgo v0.21.0 (PR #693), 4014 (Disconnected) invokes handleDisconnected()
		// and keeps the conn open awaiting move/kick VoiceStateUpdate (removeFn not called),
		// while non-recoverable codes like 4004 (AuthenticationFailed) close and call removeFn.
		removedCalls.Store(0)
		var capturedDelegateClose voice.CloseHandlerFunc
		factoryClose := newRecoveringConnCreateFuncWithGateway(p, func(_ godave.Session, _ voice.EventHandlerFunc, closeHandler voice.CloseHandlerFunc, _ ...voice.GatewayConfigOpt) voice.Gateway {
			capturedDelegateClose = closeHandler
			return &stubCloseGateway{}
		})
		connClose := factoryClose(guildID, botID, stateUpdateFn, removeFn)
		p.mu.Lock()
		sess.moving = false
		sess.setConn(connClose)
		p.mu.Unlock()

		capturedDelegateClose(nil, &websocket.CloseError{Code: 4014, Text: "Disconnected"})
		if removedCalls.Load() != 0 {
			t.Fatalf("expected disgo v0.21.0 handleDisconnected to keep conn open on 4014, got removeFn calls=%d", removedCalls.Load())
		}

		capturedDelegateClose(nil, &websocket.CloseError{Code: 4004, Text: "Authentication failed"})
		if removedCalls.Load() != 1 {
			t.Fatalf("expected disgo default closeHandler to run and call removeFn on 4004, got %d", removedCalls.Load())
		}
	})
}

func TestSessionOpusProviderDetachesMalformedAndPlayOneTimesOut(t *testing.T) {
	// Malformed utterance blob (truncated packet length header) must detach immediately and return io.EOF.
	stream := newSessionOpusProvider()
	stream.SetUtterance(newUtteranceOpusProvider([]byte{0xFF, 0xFF}))
	frame, err := stream.ProvideOpusFrame()
	if !errors.Is(err, io.EOF) || frame != nil {
		t.Fatalf("expected detached io.EOF on malformed blob, got frame=%v err=%v", frame, err)
	}
	if stream.current.Load() != nil {
		t.Fatal("expected errored utterance detached from sessionOpusProvider")
	}

	// playOne must time out cleanly if prov.Done() never closes (e.g. stalled DAVE session).
	p := NewPipeline(&immediateSynth{blob: makeDummyOpusLE32(1)}, nil)
	p.silenceFn = func() time.Duration { return 0 }
	p.playbackTimeoutFn = func([]byte) time.Duration { return 40 * time.Millisecond }
	sCtx, sCancel := context.WithCancel(context.Background())
	defer sCancel()
	sess := &guildSession{
		guildID:        snowflake.ID(901),
		voiceChannelID: snowflake.ID(101),
		textChannelID:  snowflake.ID(501),
		queue:          NewGuildQueue(MaxGuildQueueSize),
		ctx:            sCtx,
		cancel:         sCancel,
		stream:         newSessionOpusProvider(),
	}
	err = p.playOne(sCtx, sess, UtteranceTask{
		Request: SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal"},
		Chunks:  []string{"タイムアウトテスト"},
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected playback timeout error, got %v", err)
	}
}

func TestChunkerPreservesSpacesInLongSentences(t *testing.T) {
	longEN := "This is a very long English sentence with many words that definitely exceeds ninety runes in total length for TTS testing"
	chunks := ChunkTextWithRules(longEN, nil, 90)
	if len(chunks) < 2 {
		t.Fatalf("expected long English sentence split into >=2 chunks, got %v", chunks)
	}
	joined := strings.Join(chunks, " ")
	if joined != longEN {
		t.Fatalf("expected spaces preserved across long English chunking:\ngot:  %q\nwant: %q", joined, longEN)
	}

	jp := "こんにちは、今日はとてもいい天気ですね、散歩に行きましょう、公園でコーヒーを飲んでゆっくり休んでから家に帰ります、明日も早いので早めに寝ましょう、明後日は友達と映画を見に行く予定なので楽しみです、準備もしっかり済ませておきます"
	jpChunks := ChunkTextWithRules(jp, nil, 90)
	if len(jpChunks) < 2 || strings.Contains(jpChunks[0], "、 ") {
		t.Fatalf("expected Japanese comma-delimited clauses joined without extra spaces: %v", jpChunks)
	}
}

type truncatedBodyRoundTripper struct {
	calls atomic.Int32
}

func (rt *truncatedBodyRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/version" {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`"0.17.1"`)),
			Request:    r,
		}, nil
	}
	if rt.calls.Add(1) == 1 {
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write([]byte{1, 2})
			_ = pw.CloseWithError(errors.New("simulated mid-body socket reset"))
		}()
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 100,
			Header:        http.Header{"Content-Type": {"application/x-length-prefixed-opus"}},
			Body:          pr,
			Request:       r,
		}, nil
	}
	blob := makeDummyOpusLE32(1)
	return &http.Response{
		StatusCode:    http.StatusOK,
		ContentLength: int64(len(blob)),
		Header:        http.Header{"Content-Type": {"application/x-length-prefixed-opus"}},
		Body:          io.NopCloser(bytes.NewReader(blob)),
		Request:       r,
	}, nil
}

func TestVoicevoxMidBodyResetRetriesAsTransportError(t *testing.T) {
	rt := &truncatedBodyRoundTripper{}
	httpClient := &http.Client{Transport: rt}
	gate := NewWakeupGate("http://127.0.0.1:1", nil, WithWakeupHTTPClient(httpClient), WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, time.Second))
	vv := NewVoicevoxClient("http://127.0.0.1:1", gate, nil, nil, WithVoicevoxHTTPClient(httpClient))

	blob, _, err := vv.Synthesize(context.Background(), SynthesisRequest{Text: "テスト", StyleID: 3})
	if err != nil || len(blob) == 0 {
		t.Fatalf("expected retry success after mid-body socket reset, got len=%d err=%v", len(blob), err)
	}
	if rt.calls.Load() < 2 {
		t.Fatalf("expected >=2 /v1/tts attempts, got %d", rt.calls.Load())
	}
}

func TestPipelineVoiceServerUpdateMigrationAndAllClosedTOCTOU(t *testing.T) {
	ctx := context.Background()
	guildID := snowflake.ID(920)
	botID := snowflake.ID(999)
	vcID := snowflake.ID(101)

	p := NewPipeline(&immediateSynth{blob: makeDummyOpusLE32(1)}, nil)
	p.disconnectAckWait = 20 * time.Millisecond
	p.switchAckWait = 20 * time.Millisecond
	p.recoverBackoffs = []time.Duration{0}

	var (
		mu    sync.Mutex
		conns []*fakeVoiceConn
	)
	mgr := &fakeVoiceMgr{factory: func(_ snowflake.ID) voice.Conn {
		c := &fakeVoiceConn{openCh: make(chan snowflake.ID, 2), closeCh: make(chan struct{}, 2)}
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		return c
	}}
	p.SetVoiceManager(mgr, botID)
	defer p.Shutdown(ctx)

	var allClosedCalls atomic.Int32
	p.SetOnAllSessionsClosed(func(context.Context) { allClosedCalls.Add(1) })

	ready := make(chan error, 1)
	if err := p.Join(ctx, guildID, vcID, 500, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready <- err }); err != nil {
		t.Fatalf("Join: %v", err)
	}
	<-ready
	<-conns[0].openCh

	// Initial voice server info is stored without triggering recovery.
	ep1 := "sg1.discord.media:443"
	ep2 := "sg2.discord.media:443"
	p.HandleVoiceServerUpdate(guildID, &ep1, "tok1")
	// Mid-call migration triggers clean recovery (conn2 created and opened on same VC).
	p.HandleVoiceServerUpdate(guildID, &ep2, "tok2")

	waitUntil(t, 2*time.Second, "conn2 opened after voice server migration", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(conns) >= 2 && conns[1].providerSeq.Load() > 0
	})

	// Leave guild 920 and immediately join guild 921; stale onAllSessionsClosed must NOT fire!
	p.Leave(ctx, guildID)
	ready2 := make(chan error, 1)
	if err := p.Join(ctx, snowflake.ID(921), vcID, 500, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready2 <- err }); err != nil {
		t.Fatalf("second Join: %v", err)
	}
	<-ready2
	time.Sleep(60 * time.Millisecond)
	if allClosedCalls.Load() != 0 {
		t.Fatalf("expected stale onAllSessionsClosed suppressed after concurrent Join, got %d", allClosedCalls.Load())
	}

	// Same-VC Join reopens when existing session's stream was closed.
	p.mu.Lock()
	sess921 := p.sessions[snowflake.ID(921)]
	p.mu.Unlock()
	sess921.getStream().Close()
	beforeConns := func() int { mu.Lock(); defer mu.Unlock(); return len(conns) }()
	ready3 := make(chan error, 1)
	if err := p.Join(ctx, snowflake.ID(921), vcID, 500, map[snowflake.ID]struct{}{42: {}}, func(err error) { ready3 <- err }); err != nil {
		t.Fatalf("reopen Join: %v", err)
	}
	<-ready3
	if after := func() int { mu.Lock(); defer mu.Unlock(); return len(conns) }(); after <= beforeConns {
		t.Fatalf("expected same-VC Join with closed stream to open a fresh conn (%d -> %d)", beforeConns, after)
	}
}

type blockingRawProvider struct {
	name      string
	calls     atomic.Int32
	started   chan SynthesisRequest
	release   chan struct{}
	canceled  chan struct{}
	blob      []byte
	mu        sync.Mutex
	seenReqs  []SynthesisRequest
	closeOnce sync.Once
}

func (p *blockingRawProvider) Name() string { return p.name }
func (p *blockingRawProvider) SynthesizeRaw(ctx context.Context, req SynthesisRequest) ([]byte, error) {
	p.calls.Add(1)
	p.mu.Lock()
	p.seenReqs = append(p.seenReqs, req)
	p.mu.Unlock()
	if p.started != nil {
		select {
		case p.started <- req:
		default:
		}
	}
	if p.release != nil {
		select {
		case <-p.release:
		case <-ctx.Done():
			if p.canceled != nil {
				p.closeOnce.Do(func() { close(p.canceled) })
			}
			return nil, ctx.Err()
		}
	}
	if p.blob != nil {
		return p.blob, nil
	}
	return makeDummyOpusLE32(2), nil
}

type mockOpusRescaler struct {
	mu     sync.Mutex
	ratios []float64
	err    error
}

func (m *mockOpusRescaler) RescaleOpus24kMono(blob []byte, gainRatio float64) ([]byte, error) {
	m.mu.Lock()
	m.ratios = append(m.ratios, gainRatio)
	m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	// Encode gain marker cleanly inside a valid 1-frame LE32 Opus blob so callers can distinguish rescaled outputs.
	marker := byte(math.Round(gainRatio * 100))
	frame := []byte{0xF8, marker, 0xFE}
	var out bytes.Buffer
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(frame)))
	out.Write(hdr[:])
	out.Write(frame)
	return out.Bytes(), nil
}

func TestRouterSingleflightCoalescingCancelAndTelemetry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	tel := NewTelemetryCollector(TelemetryCollectorConfig{Store: st})
	prov := &blockingRawProvider{
		name:    ProviderVoicevox,
		started: make(chan SynthesisRequest, 4),
		release: make(chan struct{}),
		blob:    makeDummyOpusLE32(2),
	}
	router := NewRouter(st, nil, []RouterOption{WithRouterTelemetry(tel)}, prov)
	defer router.Shutdown(ctx)

	req := SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "同時リクエストテスト", SpeedScale: 1.0, VolumePercent: 100}

	type res struct {
		blob []byte
		hit  bool
		err  error
	}
	ch1 := make(chan res, 1)
	ch2 := make(chan res, 1)
	go func() {
		b, h, e := router.Synthesize(ctx, req)
		ch1 <- res{b, h, e}
	}()
	<-prov.started
	go func() {
		b, h, e := router.Synthesize(ctx, req)
		ch2 <- res{b, h, e}
	}()
	// Give follower a moment to attach to the in-flight entry.
	time.Sleep(30 * time.Millisecond)
	close(prov.release)

	r1, r2 := <-ch1, <-ch2
	if r1.err != nil || r2.err != nil {
		t.Fatalf("coalesced calls failed: r1=%v r2=%v", r1.err, r2.err)
	}
	if prov.calls.Load() != 1 {
		t.Fatalf("expected exactly 1 backend synthesis call, got %d", prov.calls.Load())
	}
	if r1.hit == r2.hit {
		t.Fatalf("expected exactly one leader (hit=false) and one follower (hit=true), got r1=%v r2=%v", r1.hit, r2.hit)
	}
	telResp, err := tel.Snapshot(ctx)
	if err != nil {
		t.Fatalf("tel.Snapshot: %v", err)
	}
	snap := telResp.CurrentWindow.Providers[ProviderVoicevox]
	if snap.Requests != 2 || snap.CacheHits != 1 {
		t.Fatalf("unexpected telemetry after coalesced flight: %+v", snap)
	}

	// Waiter-refcounted cancellation: canceling 1 of 2 waiters keeps flight alive; canceling all cancels backend.
	provCancel := &blockingRawProvider{
		name:     ProviderVoicevox,
		started:  make(chan SynthesisRequest, 4),
		release:  make(chan struct{}),
		canceled: make(chan struct{}),
	}
	rCancel := NewRouter(nil, nil, nil, provCancel)
	defer rCancel.Shutdown(ctx)

	reqC := SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "キャンセル検証", SpeedScale: 1.0, VolumePercent: 100}
	ctxA, cancelA := context.WithCancel(ctx)
	ctxB, cancelB := context.WithCancel(ctx)
	errA := make(chan error, 1)
	errB := make(chan error, 1)
	go func() { _, _, e := rCancel.Synthesize(ctxA, reqC); errA <- e }()
	<-provCancel.started
	go func() { _, _, e := rCancel.Synthesize(ctxB, reqC); errB <- e }()
	time.Sleep(25 * time.Millisecond)

	cancelA()
	if e := <-errA; !errors.Is(e, context.Canceled) {
		t.Fatalf("expected waiter A canceled, got %v", e)
	}
	select {
	case <-provCancel.canceled:
		t.Fatal("backend flight must NOT cancel while waiter B is still attached")
	case <-time.After(30 * time.Millisecond):
	}
	cancelB()
	if e := <-errB; !errors.Is(e, context.Canceled) {
		t.Fatalf("expected waiter B canceled, got %v", e)
	}
	select {
	case <-provCancel.canceled:
	case <-time.After(time.Second):
		t.Fatal("expected backend flight canceled promptly when all waiters left")
	}
}

func TestRouterCacheAdmissionAndCanonicalVol100Rescale(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	rescaler := &mockOpusRescaler{}
	prov := &blockingRawProvider{
		name:    ProviderVoicevox,
		started: make(chan SynthesisRequest, 4),
		release: make(chan struct{}),
	}
	router := NewRouter(st, nil, []RouterOption{WithRouterOpusRescaler(rescaler), WithSyncCacheWrites()}, prov)
	defer router.Shutdown(ctx)

	// 1. Concurrent misses at VolumePercent=80 and VolumePercent=120 coalesce into ONE vol100 VOICEVOX synthesis!
	req80 := SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "おつかれ", SpeedScale: 1.0, VolumePercent: 80}
	req120 := SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "おつかれ", SpeedScale: 1.0, VolumePercent: 120}

	type res struct {
		blob []byte
		hit  bool
		err  error
	}
	c80 := make(chan res, 1)
	c120 := make(chan res, 1)
	go func() { b, h, e := router.Synthesize(ctx, req80); c80 <- res{b, h, e} }()
	firstReq := <-prov.started
	if firstReq.VolumePercent != DefaultVolumePercent {
		t.Fatalf("expected canonical vol100 sent to VOICEVOX, got vol=%d", firstReq.VolumePercent)
	}
	go func() { b, h, e := router.Synthesize(ctx, req120); c120 <- res{b, h, e} }()
	time.Sleep(25 * time.Millisecond)
	close(prov.release)

	r80, r120 := <-c80, <-c120
	if r80.err != nil || r120.err != nil {
		t.Fatalf("cross-volume coalesced synth failed: r80=%v r120=%v", r80.err, r120.err)
	}
	if prov.calls.Load() != 1 {
		t.Fatalf("expected 1 canonical VOICEVOX call across vol80 & vol120 guilds, got %d", prov.calls.Load())
	}
	if bytes.Equal(r80.blob, r120.blob) {
		t.Fatal("expected vol80 and vol120 guilds to receive distinct rescaled blobs")
	}

	// 2. Subsequent guild at VolumePercent=75 hits canonical vol100 cache with 0 backend calls!
	req75 := SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "おつかれ", SpeedScale: 1.0, VolumePercent: 75}
	b75, hit75, err := router.Synthesize(ctx, req75)
	if err != nil || !hit75 || len(b75) == 0 || prov.calls.Load() != 1 {
		t.Fatalf("expected vol75 cache hit via vol100 rescale: hit=%v calls=%d err=%v", hit75, prov.calls.Load(), err)
	}

	// 3. Long one-off chunk (> 55 runes) skips SQLite cache admission.
	prov2 := &blockingRawProvider{name: ProviderVoicevox}
	router2 := NewRouter(st, nil, []RouterOption{WithSyncCacheWrites()}, prov2)
	defer router2.Shutdown(ctx)

	longText := strings.Repeat("あ", maxCacheableChunkRunes+5)
	longReq := SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: longText, SpeedScale: 1.0, VolumePercent: 100}
	if _, hit, err := router2.Synthesize(ctx, longReq); err != nil || hit {
		t.Fatalf("long chunk synth failed: hit=%v err=%v", hit, err)
	}
	longKey, _ := CacheKeyV3(longReq)
	if cached, err := st.GetAudioCache(ctx, longKey, time.Now()); err != nil || cached != nil {
		t.Fatalf("expected >%d-rune chunk NOT admitted to cache, got entry=%+v err=%v", maxCacheableChunkRunes, cached, err)
	}
}

func TestChunkerPostDictRepetitionCapDuplicatePlaceholderAndSymbolSkip(t *testing.T) {
	if DefaultMaxMessageChunks != 3 {
		t.Fatalf("expected DefaultMaxMessageChunks=3, got %d", DefaultMaxMessageChunks)
	}

	// Adjacent duplicate placeholders collapse into a single spoken token.
	if got := SanitizeDiscordText("https://a.example https://b.example https://c.example"); got != "URL省略" {
		t.Fatalf("expected duplicate URLs collapsed to single URL省略, got %q", got)
	}
	if got := SanitizeDiscordText("```\na\n``` ```\nb\n```"); got != "コード省略" {
		t.Fatalf("expected duplicate code blocks collapsed to single コード省略, got %q", got)
	}
	if got := SanitizeDiscordText("||secret1|| ||secret2||"); got != "伏せ字" {
		t.Fatalf("expected duplicate spoilers collapsed to single 伏せ字, got %q", got)
	}

	// Digits are never capped; non-digit runs >= 5 cap to 4; regex dict runs BEFORE capping.
	rules := []DictRule{
		{Pattern: `w{5,}`, Reading: "だいそうげん", IsRegex: true},
	}
	chunks := ChunkTextWithDictionary("100000円 あああああああ wwwwww", DefaultMaxChunkRunes, rules)
	if len(chunks) != 1 || chunks[0] != "100000円 ああああ だいそうげん" {
		t.Fatalf("unexpected post-dict normalized chunk: %+v", chunks)
	}

	// Symbol/punctuation-only chunks are skipped.
	for _, symOnly := range []string{"...", "???", "！！！", "・・・"} {
		if got := ChunkTextWithDictionary(symOnly, DefaultMaxChunkRunes, nil); len(got) != 0 {
			t.Fatalf("expected symbol-only %q skipped, got %+v", symOnly, got)
		}
	}
}

func TestPipelineJustInTimePrefetchSkipsNextChunkOnEarlySkip(t *testing.T) {
	ctx := context.Background()
	longBlob := makeDummyOpusLE32(200) // 200 * 20ms = 4s (> chunkPrefetchLead=2s)
	var (
		mu       sync.Mutex
		calls    []string
		c1Played = make(chan struct{}, 1)
	)
	synth := &sequenceBlockingSynth{
		onSynth: func(_ context.Context, req SynthesisRequest) ([]byte, bool, error) {
			mu.Lock()
			calls = append(calls, req.Text)
			mu.Unlock()
			if req.Text == "long1" {
				select {
				case c1Played <- struct{}{}:
				default:
				}
				return longBlob, false, nil
			}
			return makeDummyOpusLE32(2), false, nil
		},
	}
	p := NewPipeline(synth, nil)
	p.silenceFn = func() time.Duration { return 0 }
	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()
	sess := &guildSession{
		guildID:        950,
		voiceChannelID: 951,
		textChannelID:  952,
		queue:          NewGuildQueue(MaxGuildQueueSize),
		ctx:            sessCtx,
		cancel:         sessCancel,
		stream:         newSessionOpusProvider(),
	}

	done := make(chan error, 1)
	go func() {
		done <- p.playOne(ctx, sess, UtteranceTask{
			Request: SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mei_normal"},
			Chunks:  []string{"long1", "c2"},
		})
	}()
	<-c1Played
	// Skip 60ms into the 4s chunk (well before the 2s JiT prefetch timer fires).
	time.Sleep(60 * time.Millisecond)
	sess.skipGen.Add(1)
	sess.stream.SkipCurrent()
	sess.mu.Lock()
	cancel := sess.synthCancel
	sess.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for playOne after early skip")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0] != "long1" {
		t.Fatalf("expected JiT prefetch NOT to synthesize c2 on early skip, got calls=%v", calls)
	}
}

func TestVoicevoxPrewarmModelIDExtractionAndConcurrencyBound(t *testing.T) {
	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
		ttsHits     atomic.Int32
	)
	entered := make(chan struct{}, 8)
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
		case "/v1/prewarm":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"results":[{"style_id":3,"model_id":"0.vvm","status":"loaded"}]}`))
		case "/v1/tts":
			ttsHits.Add(1)
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			entered <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "application/x-length-prefixed-opus")
			_, _ = w.Write(makeDummyOpusLE32(1))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var (
		modelsMu sync.Mutex
		models   []string
	)
	gate := NewWakeupGate(srv.URL, nil)
	vv := NewVoicevoxClient(srv.URL, gate, nil, nil,
		WithVoicevoxMaxConcurrency(2),
		WithVoicevoxOnModelUsed(func(modelID string) {
			modelsMu.Lock()
			models = append(models, modelID)
			modelsMu.Unlock()
		}),
	)

	// 1. Prewarm extracts actual results[].model_id ("0.vvm") rather than style:3 / speaker UUID.
	if err := vv.Prewarm(context.Background(), []int{3}, true); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	modelsMu.Lock()
	if len(models) != 1 || models[0] != "0.vvm" {
		modelsMu.Unlock()
		t.Fatalf("expected onModelUsed([\"0.vvm\"]), got %v", models)
	}
	modelsMu.Unlock()

	// 2. MaxConcurrency=2 caps concurrent /v1/tts requests at 2; canceled waiter aborts cleanly without hitting /v1/tts.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Go(func() {
			_, err := vv.SynthesizeRaw(context.Background(), SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "並行テスト"})
			errs <- err
		})
	}
	<-entered
	<-entered
	time.Sleep(30 * time.Millisecond)
	if got := inFlight.Load(); got != 2 {
		t.Fatalf("expected exactly 2 in-flight /v1/tts calls under MaxConcurrency=2, got %d", got)
	}

	cancelCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := vv.SynthesizeRaw(cancelCtx, SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "タイムアウト待ち"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected queued caller context deadline exceeded, got %v", err)
	}

	close(release)
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("SynthesizeRaw failed: %v", e)
		}
	}
	if maxInFlight.Load() != 2 {
		t.Fatalf("expected maxInFlight == 2, got %d", maxInFlight.Load())
	}
	if ttsHits.Load() != 3 {
		t.Fatalf("expected 3 /v1/tts hits (canceled waiter skipped), got %d", ttsHits.Load())
	}
}
