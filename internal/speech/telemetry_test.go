package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/liria24/bots/internal/platform/store"
)

type stubMetricProvider struct {
	name    string
	blob    []byte
	err     error
	metrics *SynthesisMetrics
}

func (p *stubMetricProvider) Name() string { return p.name }

func (p *stubMetricProvider) SynthesizeRaw(ctx context.Context, _ SynthesisRequest) ([]byte, error) {
	if sink := metricsSinkFromContext(ctx); sink != nil && p.metrics != nil {
		*sink = *p.metrics
	}
	if p.err != nil {
		return nil, p.err
	}
	return p.blob, nil
}

func makeFakeLE32Opus(frames int) []byte {
	var buf bytes.Buffer
	pkt := []byte{0xF8, 0xFF, 0xFE}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(pkt)))
	for i := 0; i < frames; i++ {
		buf.Write(hdr[:])
		buf.Write(pkt)
	}
	return buf.Bytes()
}

func TestTelemetryRouterMetricsAndHeaderParsing(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	col := NewTelemetryCollector(TelemetryCollectorConfig{Store: st})

	// 1. Verify X-VV-* header/trailer parsing.
	sink := &SynthesisMetrics{}
	h := http.Header{}
	h.Set("X-VV-Load-Ms", "12")
	h.Set("X-VV-Slot-Hit", "0")
	h.Set("X-VV-Model-Id", "model-a")
	tr := http.Header{}
	tr.Set("X-VV-Query-Ms", "5")
	tr.Set("X-VV-Synth-Ms", "40")
	tr.Set("X-VV-Opus-Ms", "3")
	tr.Set("X-VV-Audio-Ms", "200")
	populateVoicevoxMetrics(sink, h, tr)
	if sink.LoadMs != 12 || sink.QueryMs != 5 || sink.SynthMs != 40 || sink.OpusMs != 3 ||
		sink.AudioMs != 200 || !sink.SlotHitKnown || sink.SlotHit || sink.ModelID != "model-a" {
		t.Fatalf("unexpected parsed metrics: %+v", sink)
	}

	// 2. Verify statm parser and LE32 frame counter.
	rssBytes, err := parseStatmRSSBytes("102400 2048 512 0 0 0 0\n", 4096)
	if err != nil || rssBytes != 2048*4096 {
		t.Fatalf("parseStatmRSSBytes = (%d, %v), want %d", rssBytes, err, 2048*4096)
	}
	blob5 := makeFakeLE32Opus(5)
	if got := CountLE32OpusFrames(blob5); got != 5 {
		t.Fatalf("CountLE32OpusFrames = %d, want 5", got)
	}

	// 3. Router records miss, cache hit, fallback audio_ms, RTF, and error.
	vvProv := &stubMetricProvider{
		name:    ProviderVoicevox,
		blob:    blob5, // 5 frames * 20ms = 100ms fallback when AudioMs == 0
		metrics: &SynthesisMetrics{LoadMs: 10, SynthMs: 50, SlotHitKnown: true, SlotHit: false},
	}
	ojtProv := &stubMetricProvider{name: ProviderOpenJTalk, err: errors.New("boom")}
	router := NewRouter(st, nil, []RouterOption{WithSyncCacheWrites(), WithRouterTelemetry(col)}, vvProv, ojtProv)

	if _, hit, err := router.Synthesize(ctx, SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "テスト"}); err != nil || hit {
		t.Fatalf("first synth hit=%v err=%v", hit, err)
	}
	if _, hit, err := router.Synthesize(ctx, SynthesisRequest{Provider: ProviderVoicevox, StyleID: 3, Text: "テスト"}); err != nil || !hit {
		t.Fatalf("second synth hit=%v err=%v", hit, err)
	}
	if _, _, err := router.Synthesize(ctx, SynthesisRequest{Provider: ProviderOpenJTalk, VoiceID: DefaultOpenJTalkVoiceID, Text: "エラー"}); err == nil {
		t.Fatal("expected error from failing openjtalk stub")
	}

	snap, err := col.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cw := snap.CurrentWindow
	if cw.Requests != 3 || cw.CacheHits != 1 || cw.Errors != 1 || cw.VVMLoads != 1 {
		t.Fatalf("unexpected current window counters: %+v", cw)
	}
	vvSum := cw.Providers[ProviderVoicevox]
	if vvSum.AudioMsSum != 200 || vvSum.SynthMsSum != 50 || vvSum.RTF != 0.25 {
		t.Fatalf("unexpected voicevox summary: %+v", vvSum)
	}
}

func TestTelemetryZeroWakeIdleSilentAndRollupRetention(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	now := time.Unix(1750003200, 0).UTC()
	var statusHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		statusHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"rss_mb":120.5,"loaded_slots":1,"evictions":0}`))
	}))
	defer srv.Close()

	// Stopped supervisor -> SampleOnce MUST make zero HTTP calls.
	vvSup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{BinaryPath: "/nonexistent/voicevox-go"}, logger)
	col := NewTelemetryCollector(TelemetryCollectorConfig{
		Store:              st,
		VoicevoxSupervisor: vvSup,
		Logger:             logger,
		Now:                func() time.Time { return now },
		ReadRSS:            func(pid int) (float64, error) { return 48.0, nil },
	})

	col.SampleOnce(ctx)
	if got := statusHits.Load(); got != 0 {
		t.Fatalf("expected ZERO HTTP /v1/status calls while stopped, got %d", got)
	}

	// Idle FlushWindow -> ZERO SQLite rows and ZERO slog output.
	if err := col.FlushWindow(ctx); err != nil {
		t.Fatal(err)
	}
	if logBuf.Len() != 0 {
		t.Fatalf("expected zero log output on idle FlushWindow, got %s", logBuf.String())
	}
	rows, err := st.QueryTTSTelemetryRollup(ctx, now.Add(-24*time.Hour))
	if err != nil || len(rows) != 0 {
		t.Fatalf("expected zero DB rows on idle FlushWindow, got %+v err=%v", rows, err)
	}

	// Seed an expired 100-day-old row to verify 90-day pruning during active flush.
	if err := st.InsertTTSTelemetryRollup(ctx, []store.TTSTelemetryRollupRow{
		{WindowStart: now.Add(-100 * 24 * time.Hour).Unix(), WindowSeconds: 3600, Provider: ProviderOpenJTalk, Requests: 1},
	}); err != nil {
		t.Fatal(err)
	}
	// Seed a 3-day-old row to verify last_24h vs last_7d aggregation split.
	if err := st.InsertTTSTelemetryRollup(ctx, []store.TTSTelemetryRollupRow{
		{WindowStart: now.Add(-3 * 24 * time.Hour).Unix(), WindowSeconds: 3600, Provider: ProviderChibi, Requests: 7, PeakActiveVCs: 2},
	}); err != nil {
		t.Fatal(err)
	}

	// Active window -> persists rollup, prunes >90d row, emits exactly 1 tts_telemetry_window log.
	col.ObserveActiveVCs(2)
	col.Record(ProviderVoicevox, false, nil, 120, &SynthesisMetrics{SynthMs: 80, AudioMs: 160, SlotHitKnown: true, SlotHit: false}, nil)
	now = now.Add(time.Hour)
	if err := col.FlushWindow(ctx); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(logBuf.String(), "tts_telemetry_window"); lines != 1 {
		t.Fatalf("expected 1 tts_telemetry_window log line, got %d (%s)", lines, logBuf.String())
	}

	// 100-day-old row must be pruned.
	allRows, err := st.QueryTTSTelemetryRollup(ctx, now.Add(-120*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(allRows) != 2 {
		t.Fatalf("expected 2 rows (3d + current) after pruning >90d row, got %+v", allRows)
	}

	resp, err := col.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Last24h.Requests != 1 || resp.Last7d.Requests != 8 {
		t.Fatalf("unexpected 24h/7d aggregates: 24h=%+v 7d=%+v", resp.Last24h, resp.Last7d)
	}
}
