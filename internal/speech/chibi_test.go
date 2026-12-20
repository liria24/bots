package speech

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liria24/bots/internal/platform/store"
)

type fakeChibiEngine struct {
	mu         sync.Mutex
	voices     []string
	calls      int
	lastText   string
	lastVoice  int
	lastPitch  float32
	closed     atomic.Bool
	onClose    func()
	synthGate  chan struct{}
	synthStart chan struct{}
}

func (f *fakeChibiEngine) SampleRate() int { return 24000 }
func (f *fakeChibiEngine) Voices() []string {
	return append([]string(nil), f.voices...)
}
func (f *fakeChibiEngine) Synthesize(text string, voiceIndex int, _, pitchShift, _ float32, _ uint32) ([]float32, error) {
	f.mu.Lock()
	f.calls++
	f.lastText = text
	f.lastVoice = voiceIndex
	f.lastPitch = pitchShift
	st := f.synthStart
	g := f.synthGate
	f.mu.Unlock()
	if st != nil {
		select {
		case st <- struct{}{}:
		default:
		}
	}
	if g != nil {
		<-g
	}
	// 240 samples (10ms @ 24kHz) gentle ramp.
	out := make([]float32, 240)
	for i := range out {
		out[i] = float32(0.2 * math.Sin(2*math.Pi*440*float64(i)/24000.0))
	}
	return out, nil
}
func (f *fakeChibiEngine) Close() error {
	f.closed.Store(true)
	if f.onClose != nil {
		f.onClose()
	}
	return nil
}

func TestPreprocessChibiText(t *testing.T) {
	// Fraction expansion preserves dates, URLs, zero denominators, and normalizes NFKC.
	cases := map[string]string{
		"1/4の確率":        "4分の1の確率",
		"本日は１／４で晴れ":     "本日は4分の1で晴れ",
		"約2/3が賛成":       "約3分の2が賛成",
		"2026/12/20の予定": "2026/12/20の予定",
		"12/20/2026":    "12/20/2026",
		"v1/2テスト":       "v1/2テスト",
		"1/0エラー":        "1/0エラー",
	}
	for in, want := range cases {
		if got := preprocessChibiText(in); got != want {
			t.Fatalf("preprocessChibiText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestChibiProviderLazyLifecycleAndRouterCacheIsolation(t *testing.T) {
	var opens atomic.Int32
	var closes atomic.Int32
	var current atomic.Pointer[fakeChibiEngine]

	enc := &fakeOpusEncoder{}
	chibi := NewChibiProvider(ChibiConfig{
		IdleTTL:        80 * time.Millisecond,
		StopGrace:      50 * time.Millisecond,
		MaxConcurrency: 2,
		OpusEncoder:    enc,
		opener: func(_, _, _ string) (chibiEngine, error) {
			opens.Add(1)
			eng := &fakeChibiEngine{
				voices:     []string{"yamato", "mio"},
				synthStart: make(chan struct{}, 1),
				synthGate:  make(chan struct{}),
				onClose:    func() { closes.Add(1) },
			}
			current.Store(eng)
			return eng, nil
		},
	}, nil)
	defer func() { _ = chibi.Close() }()

	if chibi.IsLoaded() {
		t.Fatal("expected ChibiProvider unloaded initially")
	}

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	ojt := &stubProvider{name: ProviderOpenJTalk}
	vv := &stubProvider{name: ProviderVoicevox}
	router := NewRouter(st, nil, nil, ojt, chibi, vv)
	defer router.Shutdown(ctx)

	// CacheKeyV3 isolates chibi from openjtalk and voicevox.
	kOJT, _ := CacheKeyV3(SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: "mio", Text: "こんにちは"})
	kChibi, _ := CacheKeyV3(SynthesisRequest{Provider: ProviderChibi, VoiceID: "mio", Text: "こんにちは"})
	kVV, _ := CacheKeyV3(SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "こんにちは"})
	if kOJT == kChibi || kVV == kChibi {
		t.Fatalf("expected distinct CacheKeyV3 keys: ojt=%s chibi=%s vv=%s", kOJT, kChibi, kVV)
	}

	// Pre-seed cache for chibi -> Router cache hit must NOT load Chibi models.
	reqCached := SynthesisRequest{Provider: ProviderChibi, VoiceID: "mio", Text: "キャッシュ済み", SpeedScale: 1.0, VolumePercent: 100}
	keyCached, hashCached := CacheKeyV3(reqCached)
	if err := st.PutAudioCache(ctx, store.AudioCacheEntry{
		CacheKey: keyCached, Provider: ProviderChibi, VoiceID: "mio", TextHash: hashCached,
		OpusBlob: makeDummyOpusLE32(1), ByteSize: 8, LastAccessedAt: time.Now(), CreatedAt: time.Now(),
	}, DefaultTTSCacheMaxBytes); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := router.Synthesize(ctx, reqCached); err != nil || !hit {
		t.Fatalf("expected cache hit for chibi: hit=%v err=%v", hit, err)
	}
	if chibi.IsLoaded() || opens.Load() != 0 {
		t.Fatal("cache hit must not load Chibi models")
	}

	// Cache miss triggers lazy load; UnloadNow while in-flight defers close until synthesis finishes.
	errCh := make(chan error, 1)
	go func() {
		_, _, sErr := router.Synthesize(ctx, SynthesisRequest{
			Provider: ProviderChibi, VoiceID: "mio", Text: "確率1/4です", SpeedScale: 1.0, PitchScale: 2.0, VolumePercent: 100,
		})
		errCh <- sErr
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && current.Load() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	eng := current.Load()
	if eng == nil {
		t.Fatal("expected Chibi engine opened on cache miss")
	}
	<-eng.synthStart

	// Request unload while synthesis is still in-flight -> must NOT close yet.
	chibi.UnloadNow()
	if eng.closed.Load() {
		t.Fatal("engine must not close while synthesis is in-flight")
	}
	close(eng.synthGate)
	if err := <-errCh; err != nil {
		t.Fatalf("chibi synth failed: %v", err)
	}
	if !eng.closed.Load() || chibi.IsLoaded() {
		t.Fatal("expected deferred unload to close engine immediately after in-flight call returned")
	}
	if eng.lastText != "確率4分の1です" || eng.lastVoice != 1 {
		t.Fatalf("unexpected synth args: text=%q voice=%d", eng.lastText, eng.lastVoice)
	}
	if len(enc.lastFloat24k) != 240 || enc.lastFloat24kGain != EffectiveVolumeGain(100) {
		t.Fatalf("expected direct 24kHz float32 encode (len=240, gain=%v), got len=%d gain=%v",
			EffectiveVolumeGain(100), len(enc.lastFloat24k), enc.lastFloat24kGain)
	}
	wantPitch := float32(2.0 * math.Ln2 / 12.0)
	if math.Abs(float64(eng.lastPitch-wantPitch)) > 1e-5 {
		t.Fatalf("unexpected pitchShift: got %v want %v", eng.lastPitch, wantPitch)
	}

	// Prewarm + ScheduleUnload + CancelScheduledUnload + IdleTTL auto-unload.
	if err := chibi.Prewarm(ctx); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	if !chibi.IsLoaded() || opens.Load() != 2 {
		t.Fatalf("expected second open on Prewarm, loaded=%v opens=%d", chibi.IsLoaded(), opens.Load())
	}
	chibi.ScheduleUnload()
	chibi.CancelScheduledUnload()
	time.Sleep(60 * time.Millisecond)
	if !chibi.IsLoaded() {
		t.Fatal("CancelScheduledUnload should prevent early stopTimer unload")
	}
	time.Sleep(60 * time.Millisecond)
	if chibi.IsLoaded() || closes.Load() != 2 {
		t.Fatalf("expected idle TTL auto-unload, loaded=%v closes=%d", chibi.IsLoaded(), closes.Load())
	}
}

func TestChibiTryUnloadIfIdleForAndBeforeLoad(t *testing.T) {
	now := time.Unix(1750000000, 0).UTC()
	var beforeLoadCalls atomic.Int32
	var closes atomic.Int32
	var current atomic.Pointer[fakeChibiEngine]

	chibi := NewChibiProvider(ChibiConfig{
		IdleTTL:     time.Minute,
		StopGrace:   time.Minute,
		OpusEncoder: &fakeOpusEncoder{},
		BeforeLoad: func(_ context.Context) {
			beforeLoadCalls.Add(1)
		},
		nowFn: func() time.Time { return now },
		opener: func(_, _, _ string) (chibiEngine, error) {
			eng := &fakeChibiEngine{
				voices:     []string{"mio"},
				synthStart: make(chan struct{}, 1),
				synthGate:  make(chan struct{}),
				onClose:    func() { closes.Add(1) },
			}
			current.Store(eng)
			return eng, nil
		},
	}, nil)
	defer func() { _ = chibi.Close() }()

	// Cold prewarm invokes BeforeLoad once.
	if err := chibi.Prewarm(context.Background()); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	if beforeLoadCalls.Load() != 1 || !chibi.IsLoaded() {
		t.Fatalf("expected BeforeLoad called once and loaded, calls=%d loaded=%v", beforeLoadCalls.Load(), chibi.IsLoaded())
	}
	// Warm prewarm does not re-invoke BeforeLoad.
	if err := chibi.Prewarm(context.Background()); err != nil {
		t.Fatalf("warm Prewarm: %v", err)
	}
	if beforeLoadCalls.Load() != 1 {
		t.Fatalf("expected BeforeLoad skipped when already loaded, got %d", beforeLoadCalls.Load())
	}

	// Within cooldown -> refused.
	now = now.Add(10 * time.Second)
	if chibi.TryUnloadIfIdleFor(20 * time.Second) {
		t.Fatal("expected TryUnloadIfIdleFor false within cooldown")
	}

	// Past cooldown while idle -> unloads.
	now = now.Add(15 * time.Second)
	if !chibi.TryUnloadIfIdleFor(20 * time.Second) {
		t.Fatal("expected TryUnloadIfIdleFor true after cooldown")
	}
	if chibi.IsLoaded() || closes.Load() != 1 {
		t.Fatalf("expected unloaded, loaded=%v closes=%d", chibi.IsLoaded(), closes.Load())
	}

	// In-flight synthesis prevents TryUnloadIfIdleFor even after cooldown.
	errCh := make(chan error, 1)
	go func() {
		_, err := chibi.SynthesizeRaw(context.Background(), SynthesisRequest{Provider: ProviderChibi, VoiceID: "mio", Text: "テスト"})
		errCh <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if eng := current.Load(); eng != nil && !eng.closed.Load() {
			select {
			case <-eng.synthStart:
				goto started
			default:
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
started:
	now = now.Add(time.Minute)
	if chibi.TryUnloadIfIdleFor(20 * time.Second) {
		t.Fatal("expected TryUnloadIfIdleFor false while synthesis is in-flight")
	}
	close(current.Load().synthGate)
	if err := <-errCh; err != nil {
		t.Fatalf("SynthesizeRaw: %v", err)
	}
	if beforeLoadCalls.Load() != 2 {
		t.Fatalf("expected BeforeLoad invoked on second cold load, got %d", beforeLoadCalls.Load())
	}
}
