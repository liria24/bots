package speech

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liria24/bots/internal/platform/store"
)

const (
	defaultTelemetrySampleInterval = 60 * time.Second
	defaultTelemetryRollupInterval = time.Hour
	defaultTelemetryRetentionDays  = 90
	telemetryPruneInterval         = 24 * time.Hour
	latencyBucketCount             = 16
	opusFrameDurationMs            = 20
)

var latencyBucketBoundsMs = [latencyBucketCount]int64{
	10, 20, 40, 80, 120, 160, 250, 400, 600, 1000, 1500, 2500, 4000, 6000, 10000, 30000,
}

type metricsSinkKey struct{}

// SynthesisMetrics collects per-request timing/slot metadata from speech providers
// (e.g. X-VV-* headers from voicevox-go) without allocating when telemetry is absent.
type SynthesisMetrics struct {
	LoadMs       int64
	QueryMs      int64
	SynthMs      int64
	OpusMs       int64
	AudioMs      int64
	SlotHit      bool
	SlotHitKnown bool
	ModelID      string
}

func withMetricsSink(ctx context.Context, sink *SynthesisMetrics) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, metricsSinkKey{}, sink)
}

func metricsSinkFromContext(ctx context.Context) *SynthesisMetrics {
	if ctx == nil {
		return nil
	}
	sink, _ := ctx.Value(metricsSinkKey{}).(*SynthesisMetrics)
	return sink
}

func parseStatmRSSBytes(content string, pageSize int) (uint64, error) {
	if pageSize <= 0 {
		return 0, fmt.Errorf("invalid page size: %d", pageSize)
	}
	fields := strings.Fields(content)
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected statm format: %q", strings.TrimSpace(content))
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse resident pages from statm: %w", err)
	}
	return pages * uint64(pageSize), nil
}

// CountLE32OpusFrames counts valid 4-byte LE length-prefixed Opus packets inside blob.
func CountLE32OpusFrames(blob []byte) int {
	offset := 0
	frames := 0
	for offset+4 <= len(blob) {
		pktLen := int(binary.LittleEndian.Uint32(blob[offset : offset+4]))
		offset += 4
		if pktLen <= 0 || pktLen > maxOpusPacketBytes || offset+pktLen > len(blob) {
			break
		}
		offset += pktLen
		frames++
	}
	return frames
}

func latencyBucketIndex(ms int64) int {
	for i, bound := range latencyBucketBoundsMs {
		if ms <= bound {
			return i
		}
	}
	return latencyBucketCount - 1
}

func estimatePercentileMs(buckets [latencyBucketCount]uint64, p float64) int64 {
	var total uint64
	for _, c := range buckets {
		total += c
	}
	if total == 0 {
		return 0
	}
	target := uint64(math.Ceil(float64(total) * p))
	if target == 0 {
		target = 1
	}
	var cum uint64
	for i, c := range buckets {
		cum += c
		if cum >= target {
			return latencyBucketBoundsMs[i]
		}
	}
	return latencyBucketBoundsMs[latencyBucketCount-1]
}

func updateAtomicMaxInt64(dst *atomic.Int64, val int64) {
	for {
		cur := dst.Load()
		if val <= cur {
			return
		}
		if dst.CompareAndSwap(cur, val) {
			return
		}
	}
}

func updateAtomicMaxFloat64(dst *atomic.Uint64, val float64) {
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return
	}
	for {
		curBits := dst.Load()
		if val <= math.Float64frombits(curBits) {
			return
		}
		if dst.CompareAndSwap(curBits, math.Float64bits(val)) {
			return
		}
	}
}

type providerCounters struct {
	requests   atomic.Int64
	cacheHits  atomic.Int64
	errors     atomic.Int64
	synthMsSum atomic.Int64
	audioMsSum atomic.Int64
	loadMsSum  atomic.Int64
	vvmLoads   atomic.Int64
	hist       [latencyBucketCount]atomic.Uint64
}

type providerSnapshot struct {
	requests   int64
	cacheHits  int64
	errors     int64
	synthMsSum int64
	audioMsSum int64
	loadMsSum  int64
	vvmLoads   int64
	hist       [latencyBucketCount]uint64
}

func (c *providerCounters) swap() providerSnapshot {
	snap := providerSnapshot{
		requests:   c.requests.Swap(0),
		cacheHits:  c.cacheHits.Swap(0),
		errors:     c.errors.Swap(0),
		synthMsSum: c.synthMsSum.Swap(0),
		audioMsSum: c.audioMsSum.Swap(0),
		loadMsSum:  c.loadMsSum.Swap(0),
		vvmLoads:   c.vvmLoads.Swap(0),
	}
	for i := range c.hist {
		snap.hist[i] = c.hist[i].Swap(0)
	}
	return snap
}

func (c *providerCounters) read() providerSnapshot {
	snap := providerSnapshot{
		requests:   c.requests.Load(),
		cacheHits:  c.cacheHits.Load(),
		errors:     c.errors.Load(),
		synthMsSum: c.synthMsSum.Load(),
		audioMsSum: c.audioMsSum.Load(),
		loadMsSum:  c.loadMsSum.Load(),
		vvmLoads:   c.vvmLoads.Load(),
	}
	for i := range c.hist {
		snap.hist[i] = c.hist[i].Load()
	}
	return snap
}

// TelemetryProviderSummary aggregates telemetry statistics for a single provider or overall window.
type TelemetryProviderSummary struct {
	Requests     int64   `json:"requests"`
	CacheHits    int64   `json:"cache_hits"`
	CacheHitRate float64 `json:"cache_hit_rate"`
	Errors       int64   `json:"errors"`
	SynthMsSum   int64   `json:"synth_ms_sum"`
	AudioMsSum   int64   `json:"audio_ms_sum"`
	LoadMsSum    int64   `json:"load_ms_sum"`
	RTF          float64 `json:"rtf"`
	P50Ms        int64   `json:"p50_ms"`
	P95Ms        int64   `json:"p95_ms"`
	VVMLoads     int64   `json:"vvm_loads"`
	VVMEvictions int64   `json:"vvm_evictions"`
}

// TelemetryWindowSummary captures aggregated counts, latency, and peak RSS over a time range.
type TelemetryWindowSummary struct {
	WindowStart       int64                               `json:"window_start,omitempty"`
	WindowSeconds     int64                               `json:"window_seconds,omitempty"`
	Requests          int64                               `json:"requests"`
	CacheHits         int64                               `json:"cache_hits"`
	CacheHitRate      float64                             `json:"cache_hit_rate"`
	Errors            int64                               `json:"errors"`
	RTF               float64                             `json:"rtf"`
	P50Ms             int64                               `json:"p50_ms"`
	P95Ms             int64                               `json:"p95_ms"`
	VVMLoads          int64                               `json:"vvm_loads"`
	VVMEvictions      int64                               `json:"vvm_evictions"`
	PeakActiveVCs     int64                               `json:"peak_active_vcs"`
	PeakParentRSSMB   float64                             `json:"peak_parent_rss_mb"`
	PeakVoicevoxRSSMB float64                             `json:"peak_voicevox_rss_mb"`
	PeakOJTRSSMB      float64                             `json:"peak_ojt_rss_mb"`
	Providers         map[string]TelemetryProviderSummary `json:"providers,omitempty"`
}

// TelemetryRuntimeSnapshot captures current sleep-safe process RSS and residency state.
type TelemetryRuntimeSnapshot struct {
	Residency          ResidencySnapshot `json:"residency"`
	ParentRSSMB        float64           `json:"parent_rss_mb"`
	VoicevoxRunning    bool              `json:"voicevox_running"`
	VoicevoxRSSMB      float64           `json:"voicevox_rss_mb"`
	VoicevoxLoadedSlot int               `json:"voicevox_loaded_slots"`
	OJTRunning         bool              `json:"ojt_running"`
	OJTRSSMB           float64           `json:"ojt_rss_mb"`
}

// TelemetryResponse is served by GET /v1/telemetry.
type TelemetryResponse struct {
	Timestamp     string                   `json:"timestamp"`
	Runtime       TelemetryRuntimeSnapshot `json:"runtime"`
	CurrentWindow TelemetryWindowSummary   `json:"current_window"`
	Last24h       TelemetryWindowSummary   `json:"last_24h"`
	Last7d        TelemetryWindowSummary   `json:"last_7d"`
}

// TelemetryCollectorConfig configures TelemetryCollector.
type TelemetryCollectorConfig struct {
	Store               *store.Store
	Residency           *ResidencyController
	VoicevoxSupervisor  *VoicevoxSupervisor
	OpenJTalkSupervisor *OpenJTalkSupervisor
	Logger              *slog.Logger
	Now                 func() time.Time
	SampleInterval      time.Duration
	RollupInterval      time.Duration
	RetentionDays       int
	ReadRSS             func(pid int) (float64, error)
}

// TelemetryCollector tracks lock-free per-provider TTS metrics, samples RSS strictly without
// waking sleeping subprocesses, flushes active hourly rollups to SQLite, and emits silent-when-idle logs.
type TelemetryCollector struct {
	store          *store.Store
	residency      *ResidencyController
	vvSup          *VoicevoxSupervisor
	ojtSup         *OpenJTalkSupervisor
	logger         *slog.Logger
	nowFn          func() time.Time
	sampleInterval time.Duration
	rollupInterval time.Duration
	retentionDays  int
	readRSS        func(pid int) (float64, error)

	providers map[string]*providerCounters

	currentActiveVCs atomic.Int64
	peakActiveVCs    atomic.Int64
	liveParentRSS    atomic.Uint64
	liveVoicevoxRSS  atomic.Uint64
	liveOJTRSS       atomic.Uint64
	liveVVSlots      atomic.Int64
	peakParentRSS    atomic.Uint64
	peakVoicevoxRSS  atomic.Uint64
	peakOJTRSS       atomic.Uint64
	windowEvictions  atomic.Int64

	windowStartUnix atomic.Int64

	sampleMu        sync.Mutex
	lastVVPID       int
	lastVVEvictions uint64
	lastPruneUnix   int64
}

var knownTelemetryProviders = []string{ProviderOpenJTalk, ProviderChibi, ProviderVoicevox}

// NewTelemetryCollector creates a lock-free TTS telemetry collector.
func NewTelemetryCollector(cfg TelemetryCollectorConfig) *TelemetryCollector {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sampleInterval := cfg.SampleInterval
	if sampleInterval <= 0 {
		sampleInterval = defaultTelemetrySampleInterval
	}
	rollupInterval := cfg.RollupInterval
	if rollupInterval <= 0 {
		rollupInterval = defaultTelemetryRollupInterval
	}
	retentionDays := cfg.RetentionDays
	if retentionDays <= 0 {
		retentionDays = defaultTelemetryRetentionDays
	}
	readRSS := cfg.ReadRSS
	if readRSS == nil {
		readRSS = ReadProcessRSSMB
	}

	providers := make(map[string]*providerCounters, len(knownTelemetryProviders))
	for _, name := range knownTelemetryProviders {
		providers[name] = &providerCounters{}
	}

	c := &TelemetryCollector{
		store:          cfg.Store,
		residency:      cfg.Residency,
		vvSup:          cfg.VoicevoxSupervisor,
		ojtSup:         cfg.OpenJTalkSupervisor,
		logger:         logger.With(slog.String("component", "tts-telemetry")),
		nowFn:          nowFn,
		sampleInterval: sampleInterval,
		rollupInterval: rollupInterval,
		retentionDays:  retentionDays,
		readRSS:        readRSS,
		providers:      providers,
	}
	c.windowStartUnix.Store(truncateWindowStart(nowFn().UTC(), rollupInterval).Unix())
	return c
}

func truncateWindowStart(t time.Time, interval time.Duration) time.Time {
	if interval <= 0 {
		return t
	}
	return t.Truncate(interval)
}

func (c *TelemetryCollector) countersFor(provider string) *providerCounters {
	key := strings.ToLower(strings.TrimSpace(provider))
	if pc, ok := c.providers[key]; ok {
		return pc
	}
	return c.providers[ProviderOpenJTalk]
}

// ObserveActiveVCs updates current and window-peak active VC counts.
func (c *TelemetryCollector) ObserveActiveVCs(n int) {
	if c == nil {
		return
	}
	if n < 0 {
		n = 0
	}
	c.currentActiveVCs.Store(int64(n))
	updateAtomicMaxInt64(&c.peakActiveVCs, int64(n))
}

// Record updates lock-free atomic counters for a completed synthesis request.
func (c *TelemetryCollector) Record(provider string, cacheHit bool, err error, wallMs int64, sink *SynthesisMetrics, opusBlob []byte) {
	if c == nil {
		return
	}
	pc := c.countersFor(provider)
	pc.requests.Add(1)
	if cacheHit {
		pc.cacheHits.Add(1)
	}
	if err != nil {
		pc.errors.Add(1)
		return
	}

	audioMs := int64(0)
	synthMs := wallMs
	loadMs := int64(0)
	if sink != nil {
		if sink.AudioMs > 0 {
			audioMs = sink.AudioMs
		}
		if sink.SynthMs > 0 || sink.QueryMs > 0 || sink.OpusMs > 0 {
			synthMs = sink.SynthMs + sink.QueryMs + sink.OpusMs
		}
		if sink.LoadMs > 0 {
			loadMs = sink.LoadMs
		}
		if sink.SlotHitKnown && !sink.SlotHit {
			pc.vvmLoads.Add(1)
		}
	}
	if audioMs <= 0 && len(opusBlob) > 0 {
		audioMs = int64(CountLE32OpusFrames(opusBlob) * opusFrameDurationMs)
	}
	if synthMs < 0 {
		synthMs = 0
	}
	pc.synthMsSum.Add(synthMs)
	pc.audioMsSum.Add(audioMs)
	if loadMs > 0 {
		pc.loadMsSum.Add(loadMs)
	}
	if !cacheHit {
		pc.hist[latencyBucketIndex(max(wallMs, 0))].Add(1)
	}
}

type vvStatusTelemetry struct {
	RSSMB       float64 `json:"rss_mb"`
	LoadedSlots int     `json:"loaded_slots"`
	Evictions   uint64  `json:"evictions"`
}

// SampleOnce collects parent RSS and, ONLY when subprocesses are already running, child RSS
// and voicevox-go /v1/status metrics. Strictly never wakes sleeping workers.
func (c *TelemetryCollector) SampleOnce(ctx context.Context) {
	if c == nil {
		return
	}
	if parentRSS, err := c.readRSS(0); err == nil && parentRSS > 0 {
		c.liveParentRSS.Store(math.Float64bits(parentRSS))
		updateAtomicMaxFloat64(&c.peakParentRSS, parentRSS)
	}

	if c.vvSup != nil && c.vvSup.IsRunning() {
		pid := c.vvSup.PID()
		var childRSS float64
		if pid > 0 {
			if r, err := c.readRSS(pid); err == nil && r > 0 {
				childRSS = r
			}
		}

		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://unix/v1/status", nil)
		if err == nil {
			resp, doErr := c.vvSup.HTTPClient().Do(req)
			if doErr == nil {
				if resp.StatusCode == http.StatusOK {
					var st vvStatusTelemetry
					if decErr := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&st); decErr == nil {
						if childRSS <= 0 && st.RSSMB > 0 {
							childRSS = st.RSSMB
						}
						c.liveVVSlots.Store(int64(st.LoadedSlots))
						c.sampleMu.Lock()
						if pid != c.lastVVPID || st.Evictions < c.lastVVEvictions {
							c.lastVVPID = pid
							c.lastVVEvictions = st.Evictions
						} else if delta := st.Evictions - c.lastVVEvictions; delta > 0 {
							c.windowEvictions.Add(int64(delta))
							c.lastVVEvictions = st.Evictions
						}
						c.sampleMu.Unlock()
					}
				}
				drainAndCloseBody(resp.Body)
			}
		}
		cancel()

		if childRSS > 0 {
			c.liveVoicevoxRSS.Store(math.Float64bits(childRSS))
			updateAtomicMaxFloat64(&c.peakVoicevoxRSS, childRSS)
		}
	} else {
		c.liveVoicevoxRSS.Store(0)
		c.liveVVSlots.Store(0)
		c.sampleMu.Lock()
		c.lastVVPID = 0
		c.lastVVEvictions = 0
		c.sampleMu.Unlock()
	}

	if c.ojtSup != nil && c.ojtSup.IsRunning() {
		pid := c.ojtSup.PID()
		if pid > 0 {
			if r, err := c.readRSS(pid); err == nil && r > 0 {
				c.liveOJTRSS.Store(math.Float64bits(r))
				updateAtomicMaxFloat64(&c.peakOJTRSS, r)
			}
		}
	} else {
		c.liveOJTRSS.Store(0)
	}
}

// FlushWindow atomically rotates the current window counters. If no VCs were active and no
// requests occurred, it writes zero SQLite rows and emits zero log lines.
func (c *TelemetryCollector) FlushWindow(ctx context.Context) error {
	if c == nil {
		return nil
	}
	now := c.nowFn().UTC()
	oldStart := c.windowStartUnix.Swap(truncateWindowStart(now, c.rollupInterval).Unix())
	windowSec := now.Unix() - oldStart
	if windowSec <= 0 {
		windowSec = int64(c.rollupInterval / time.Second)
		if windowSec <= 0 {
			windowSec = 1
		}
	}

	curActive := c.currentActiveVCs.Load()
	peakActive := c.peakActiveVCs.Swap(curActive)
	if curActive > peakActive {
		peakActive = curActive
	}
	peakParent := math.Float64frombits(c.peakParentRSS.Swap(0))
	peakVV := math.Float64frombits(c.peakVoicevoxRSS.Swap(0))
	peakOJT := math.Float64frombits(c.peakOJTRSS.Swap(0))
	evictions := c.windowEvictions.Swap(0)

	snaps := make(map[string]providerSnapshot, len(knownTelemetryProviders))
	var totalReqs, totalHits, totalErrors, totalSynthMs, totalAudioMs, totalVVMLoads int64
	var totalHist [latencyBucketCount]uint64
	for _, name := range knownTelemetryProviders {
		s := c.providers[name].swap()
		snaps[name] = s
		totalReqs += s.requests
		totalHits += s.cacheHits
		totalErrors += s.errors
		totalSynthMs += s.synthMsSum
		totalAudioMs += s.audioMsSum
		totalVVMLoads += s.vvmLoads
		for i := range totalHist {
			totalHist[i] += s.hist[i]
		}
	}

	// Silent-when-idle invariant: zero DB writes and zero log lines when inactive.
	if peakActive == 0 && totalReqs == 0 && evictions == 0 {
		return nil
	}

	rows := make([]store.TTSTelemetryRollupRow, 0, len(knownTelemetryProviders))
	for _, name := range knownTelemetryProviders {
		s := snaps[name]
		if s.requests == 0 && s.errors == 0 && !(name == ProviderVoicevox && evictions > 0) {
			continue
		}
		var ev int64
		if name == ProviderVoicevox {
			ev = evictions
		}
		rows = append(rows, store.TTSTelemetryRollupRow{
			WindowStart:       oldStart,
			WindowSeconds:     windowSec,
			Provider:          name,
			Requests:          s.requests,
			CacheHits:         s.cacheHits,
			Errors:            s.errors,
			SynthMsSum:        s.synthMsSum,
			AudioMsSum:        s.audioMsSum,
			LoadMsSum:         s.loadMsSum,
			VVMLoads:          s.vvmLoads,
			VVMEvictions:      ev,
			P50Ms:             estimatePercentileMs(s.hist, 0.50),
			P95Ms:             estimatePercentileMs(s.hist, 0.95),
			PeakActiveVCs:     peakActive,
			PeakParentRSSMB:   peakParent,
			PeakVoicevoxRSSMB: peakVV,
			PeakOJTRSSMB:      peakOJT,
		})
	}
	if len(rows) == 0 {
		rows = append(rows, store.TTSTelemetryRollupRow{
			WindowStart:       oldStart,
			WindowSeconds:     windowSec,
			Provider:          ProviderOpenJTalk,
			PeakActiveVCs:     peakActive,
			PeakParentRSSMB:   peakParent,
			PeakVoicevoxRSSMB: peakVV,
			PeakOJTRSSMB:      peakOJT,
		})
	}

	var firstErr error
	if c.store != nil {
		if err := c.store.InsertTTSTelemetryRollup(ctx, rows); err != nil {
			c.logger.Warn("failed to persist tts telemetry rollup", slog.Any("err", err))
			firstErr = err
		}
		c.sampleMu.Lock()
		shouldPrune := c.lastPruneUnix == 0 || now.Unix()-c.lastPruneUnix >= int64(telemetryPruneInterval/time.Second)
		if shouldPrune {
			c.lastPruneUnix = now.Unix()
		}
		c.sampleMu.Unlock()
		if shouldPrune {
			cutoff := now.Add(-time.Duration(c.retentionDays) * 24 * time.Hour)
			if _, err := c.store.PruneTTSTelemetryRollup(ctx, cutoff); err != nil {
				c.logger.Warn("failed to prune old tts telemetry rollups", slog.Any("err", err))
			}
		}
	}

	var hitRate, rtf float64
	if totalReqs > 0 {
		hitRate = float64(totalHits) / float64(totalReqs)
	}
	if totalAudioMs > 0 {
		rtf = float64(totalSynthMs) / float64(totalAudioMs)
	}
	tier := TierSleep.String()
	if c.residency != nil {
		tier = c.residency.Snapshot().Tier
	}
	c.logger.Info("tts_telemetry_window",
		slog.Int64("window_start", oldStart),
		slog.Int64("window_seconds", windowSec),
		slog.String("tier", tier),
		slog.Int64("peak_active_vcs", peakActive),
		slog.Int64("requests", totalReqs),
		slog.Int64("cache_hits", totalHits),
		slog.Float64("cache_hit_rate", round3(hitRate)),
		slog.Int64("errors", totalErrors),
		slog.Float64("rtf", round3(rtf)),
		slog.Int64("p50_ms", estimatePercentileMs(totalHist, 0.50)),
		slog.Int64("p95_ms", estimatePercentileMs(totalHist, 0.95)),
		slog.Int64("vvm_loads", totalVVMLoads),
		slog.Int64("vvm_evictions", evictions),
		slog.Float64("peak_parent_rss_mb", round1(peakParent)),
		slog.Float64("peak_voicevox_rss_mb", round1(peakVV)),
		slog.Float64("peak_ojt_rss_mb", round1(peakOJT)),
	)
	return firstErr
}

// Run executes the periodic sampler and hourly rollup loop until ctx is canceled.
func (c *TelemetryCollector) Run(ctx context.Context) {
	if c == nil {
		return
	}
	sampleTicker := time.NewTicker(c.sampleInterval)
	defer sampleTicker.Stop()
	rollupTicker := time.NewTicker(c.rollupInterval)
	defer rollupTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sampleTicker.C:
			c.SampleOnce(ctx)
		case <-rollupTicker.C:
			fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = c.FlushWindow(fCtx)
			cancel()
		}
	}
}

// Snapshot returns live sleep-safe telemetry, the current in-progress window, and 24h/7d rollups.
func (c *TelemetryCollector) Snapshot(ctx context.Context) (TelemetryResponse, error) {
	now := c.nowFn().UTC()
	var resSnap ResidencySnapshot
	if c.residency != nil {
		resSnap = c.residency.Snapshot()
	} else {
		resSnap = ResidencySnapshot{Tier: TierSleep.String()}
	}

	vvRunning := c.vvSup != nil && c.vvSup.IsRunning()
	ojtRunning := c.ojtSup != nil && c.ojtSup.IsRunning()
	runtimeSnap := TelemetryRuntimeSnapshot{
		Residency:          resSnap,
		ParentRSSMB:        round1(math.Float64frombits(c.liveParentRSS.Load())),
		VoicevoxRunning:    vvRunning,
		VoicevoxRSSMB:      round1(math.Float64frombits(c.liveVoicevoxRSS.Load())),
		VoicevoxLoadedSlot: int(c.liveVVSlots.Load()),
		OJTRunning:         ojtRunning,
		OJTRSSMB:           round1(math.Float64frombits(c.liveOJTRSS.Load())),
	}

	cur := c.currentWindowSummary(now)

	var last24h, last7d TelemetryWindowSummary
	if c.store != nil {
		rows7d, err := c.store.QueryTTSTelemetryRollup(ctx, now.Add(-7*24*time.Hour))
		if err != nil {
			return TelemetryResponse{}, err
		}
		cutoff24h := now.Add(-24 * time.Hour).Unix()
		var rows24h []store.TTSTelemetryRollupRow
		for _, r := range rows7d {
			if r.WindowStart >= cutoff24h {
				rows24h = append(rows24h, r)
			}
		}
		last24h = aggregateRollupRows(rows24h)
		last7d = aggregateRollupRows(rows7d)
	}

	return TelemetryResponse{
		Timestamp:     now.Format(time.RFC3339),
		Runtime:       runtimeSnap,
		CurrentWindow: cur,
		Last24h:       last24h,
		Last7d:        last7d,
	}, nil
}

func (c *TelemetryCollector) currentWindowSummary(now time.Time) TelemetryWindowSummary {
	start := c.windowStartUnix.Load()
	sum := TelemetryWindowSummary{
		WindowStart:       start,
		WindowSeconds:     max(0, now.Unix()-start),
		PeakActiveVCs:     c.peakActiveVCs.Load(),
		PeakParentRSSMB:   round1(math.Float64frombits(c.peakParentRSS.Load())),
		PeakVoicevoxRSSMB: round1(math.Float64frombits(c.peakVoicevoxRSS.Load())),
		PeakOJTRSSMB:      round1(math.Float64frombits(c.peakOJTRSS.Load())),
		VVMEvictions:      c.windowEvictions.Load(),
		Providers:         make(map[string]TelemetryProviderSummary, len(knownTelemetryProviders)),
	}
	var synthSum, audioSum int64
	var totalHist [latencyBucketCount]uint64
	for _, name := range knownTelemetryProviders {
		s := c.providers[name].read()
		ps := TelemetryProviderSummary{
			Requests:   s.requests,
			CacheHits:  s.cacheHits,
			Errors:     s.errors,
			SynthMsSum: s.synthMsSum,
			AudioMsSum: s.audioMsSum,
			LoadMsSum:  s.loadMsSum,
			P50Ms:      estimatePercentileMs(s.hist, 0.50),
			P95Ms:      estimatePercentileMs(s.hist, 0.95),
			VVMLoads:   s.vvmLoads,
		}
		if name == ProviderVoicevox {
			ps.VVMEvictions = sum.VVMEvictions
		}
		if s.requests > 0 {
			ps.CacheHitRate = round3(float64(s.cacheHits) / float64(s.requests))
		}
		if s.audioMsSum > 0 {
			ps.RTF = round3(float64(s.synthMsSum) / float64(s.audioMsSum))
		}
		sum.Providers[name] = ps
		sum.Requests += s.requests
		sum.CacheHits += s.cacheHits
		sum.Errors += s.errors
		sum.VVMLoads += s.vvmLoads
		synthSum += s.synthMsSum
		audioSum += s.audioMsSum
		for i := range totalHist {
			totalHist[i] += s.hist[i]
		}
	}
	if sum.Requests > 0 {
		sum.CacheHitRate = round3(float64(sum.CacheHits) / float64(sum.Requests))
	}
	if audioSum > 0 {
		sum.RTF = round3(float64(synthSum) / float64(audioSum))
	}
	sum.P50Ms = estimatePercentileMs(totalHist, 0.50)
	sum.P95Ms = estimatePercentileMs(totalHist, 0.95)
	return sum
}

func aggregateRollupRows(rows []store.TTSTelemetryRollupRow) TelemetryWindowSummary {
	sum := TelemetryWindowSummary{
		Providers: make(map[string]TelemetryProviderSummary),
	}
	var synthSum, audioSum int64
	for _, r := range rows {
		ps := sum.Providers[r.Provider]
		ps.Requests += r.Requests
		ps.CacheHits += r.CacheHits
		ps.Errors += r.Errors
		ps.SynthMsSum += r.SynthMsSum
		ps.AudioMsSum += r.AudioMsSum
		ps.LoadMsSum += r.LoadMsSum
		ps.VVMLoads += r.VVMLoads
		ps.VVMEvictions += r.VVMEvictions
		if r.P50Ms > ps.P50Ms {
			ps.P50Ms = r.P50Ms
		}
		if r.P95Ms > ps.P95Ms {
			ps.P95Ms = r.P95Ms
		}
		sum.Providers[r.Provider] = ps

		sum.Requests += r.Requests
		sum.CacheHits += r.CacheHits
		sum.Errors += r.Errors
		sum.VVMLoads += r.VVMLoads
		sum.VVMEvictions += r.VVMEvictions
		synthSum += r.SynthMsSum
		audioSum += r.AudioMsSum
		if r.P50Ms > sum.P50Ms {
			sum.P50Ms = r.P50Ms
		}
		if r.P95Ms > sum.P95Ms {
			sum.P95Ms = r.P95Ms
		}
		if r.PeakActiveVCs > sum.PeakActiveVCs {
			sum.PeakActiveVCs = r.PeakActiveVCs
		}
		if r.PeakParentRSSMB > sum.PeakParentRSSMB {
			sum.PeakParentRSSMB = r.PeakParentRSSMB
		}
		if r.PeakVoicevoxRSSMB > sum.PeakVoicevoxRSSMB {
			sum.PeakVoicevoxRSSMB = r.PeakVoicevoxRSSMB
		}
		if r.PeakOJTRSSMB > sum.PeakOJTRSSMB {
			sum.PeakOJTRSSMB = r.PeakOJTRSSMB
		}
	}
	for name, ps := range sum.Providers {
		if ps.Requests > 0 {
			ps.CacheHitRate = round3(float64(ps.CacheHits) / float64(ps.Requests))
		}
		if ps.AudioMsSum > 0 {
			ps.RTF = round3(float64(ps.SynthMsSum) / float64(ps.AudioMsSum))
		}
		sum.Providers[name] = ps
	}
	if sum.Requests > 0 {
		sum.CacheHitRate = round3(float64(sum.CacheHits) / float64(sum.Requests))
	}
	if audioSum > 0 {
		sum.RTF = round3(float64(synthSum) / float64(audioSum))
	}
	sum.PeakParentRSSMB = round1(sum.PeakParentRSSMB)
	sum.PeakVoicevoxRSSMB = round1(sum.PeakVoicevoxRSSMB)
	sum.PeakOJTRSSMB = round1(sum.PeakOJTRSSMB)
	return sum
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
