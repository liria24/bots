package speech

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/liria24/bots/internal/platform/store"
)

const (
	// DefaultTTSCacheMaxBytes caps /data/tts_cache.db at 256 MiB via Window-LRU + time-decaying LFU.
	DefaultTTSCacheMaxBytes int64 = 256 * 1024 * 1024

	// minBurstBoostRunes excludes short reusable phrases (<= 20 runes) from burst speed-boost
	// so hype/chat bursts still hit and populate normal-speed cache entries.
	minBurstBoostRunes = 21
	// maxCacheableChunkRunes skips caching long one-off sentences (> 55 runes) to avoid
	// SQLite write/WAL/Window churn for ultra-low-repeat utterances.
	maxCacheableChunkRunes = 55
	// maxCacheableOpusBytes bounds the largest individual Opus blob admitted to tts_cache.db.
	maxCacheableOpusBytes = 32 * 1024

	MinSpeedScale = 0.50
	MaxSpeedScale = 2.00

	MinOpenJTalkPitch = -12.0
	MaxOpenJTalkPitch = 12.0

	MinChibiPitch = -6.0
	MaxChibiPitch = 6.0

	MinVoicevoxPitch = -0.15
	MaxVoicevoxPitch = 0.15

	MinOpenJTalkAlpha = 0.40
	MaxOpenJTalkAlpha = 0.70

	MinNormalizedPitch = -5.0
	MaxNormalizedPitch = 5.0
)

// ErrUnknownProvider is returned when a synthesis request specifies an unregistered provider.
var ErrUnknownProvider = errors.New("speech: unknown TTS provider")

// ErrOpusRescaleUnsupported is returned when in-process libopus rescaling is unavailable.
var ErrOpusRescaleUnsupported = errors.New("speech: opus rescaling unavailable without CGO/libopus")

// OpusRescaler rescales a 4-byte LE length-prefixed 24 kHz mono Opus stream by linear gainRatio.
type OpusRescaler interface {
	RescaleOpus24kMono(blob []byte, gainRatio float64) ([]byte, error)
}

// SynthesisRequest describes a single chunk synthesis request routed to a SpeechProvider.
type SynthesisRequest struct {
	Provider             string
	VoiceID              string
	StyleID              int
	Text                 string
	SpeedScale           float64
	PitchScale           float64
	AlphaScale           *float64
	VolumePercent        int
	SpeedBoostMultiplier float64 // transient per-message burst boost; excluded from CacheKeyV3
}

// BurstSpeedBoostMultiplier returns a temporary playback speed multiplier based on the number of
// remaining queued messages after popping the current message.
func BurstSpeedBoostMultiplier(pending int) float64 {
	switch {
	case pending >= 4:
		return 1.30
	case pending >= 2:
		return 1.15
	default:
		return 1.0
	}
}

func clampFinite(v, lo, hi, fallback float64, requirePositive bool) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || (requirePositive && v <= 0) {
		return fallback
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ClampSpeedScale clamps speed_scale to [0.50, 2.00], defaulting invalid/non-positive values to 1.00.
func ClampSpeedScale(v float64) float64 {
	return clampFinite(v, MinSpeedScale, MaxSpeedScale, 1.0, true)
}

// ClampOpenJTalkPitch clamps Open JTalk additional half-tone (-fm) to [-12.0, +12.0].
func ClampOpenJTalkPitch(v float64) float64 {
	return clampFinite(v, MinOpenJTalkPitch, MaxOpenJTalkPitch, 0.0, false)
}

// ClampChibiPitch clamps Chibi-TTS pitch shift in semitones to [-6.0, +6.0].
func ClampChibiPitch(v float64) float64 {
	return clampFinite(v, MinChibiPitch, MaxChibiPitch, 0.0, false)
}

// ClampVoicevoxPitch clamps VOICEVOX pitch_scale to [-0.15, +0.15].
func ClampVoicevoxPitch(v float64) float64 {
	return clampFinite(v, MinVoicevoxPitch, MaxVoicevoxPitch, 0.0, false)
}

// ClampOpenJTalkAlpha clamps Open JTalk all-pass constant (-a) to [0.40, 0.70].
func ClampOpenJTalkAlpha(v float64) float64 {
	return clampFinite(v, MinOpenJTalkAlpha, MaxOpenJTalkAlpha, 0.55, false)
}

func providerPitchMax(provider string) float64 {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderVoicevox:
		return MaxVoicevoxPitch
	case ProviderChibi:
		return MaxChibiPitch
	default:
		return MaxOpenJTalkPitch
	}
}

// NormalizePitchToScale maps a provider-native pitch value into the unified [-5.0, +5.0] UI scale.
func NormalizePitchToScale(provider string, nativePitch float64) float64 {
	if math.IsNaN(nativePitch) || math.IsInf(nativePitch, 0) {
		return 0.0
	}
	maxNative := providerPitchMax(provider)
	if nativePitch < -maxNative {
		nativePitch = -maxNative
	} else if nativePitch > maxNative {
		nativePitch = maxNative
	}
	norm := (nativePitch / maxNative) * MaxNormalizedPitch
	norm = math.Round(norm*100) / 100
	if math.Abs(norm) < 1e-9 {
		return 0.0
	}
	return norm
}

// DenormalizePitchFromScale maps a unified [-5.0, +5.0] UI pitch value into provider-native units.
func DenormalizePitchFromScale(provider string, normPitch float64) float64 {
	if math.IsNaN(normPitch) || math.IsInf(normPitch, 0) {
		return 0.0
	}
	if normPitch < MinNormalizedPitch {
		normPitch = MinNormalizedPitch
	} else if normPitch > MaxNormalizedPitch {
		normPitch = MaxNormalizedPitch
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	maxNative := providerPitchMax(prov)
	native := (normPitch / MaxNormalizedPitch) * maxNative
	if prov == ProviderVoicevox {
		native = math.Round(native*1000) / 1000
	} else {
		native = math.Round(native*100) / 100
	}
	if math.Abs(native) < 1e-9 {
		return 0.0
	}
	return native
}

// NormalizeRequest normalizes provider name, text whitespace, voice/style defaults, and acoustic clamps.
func NormalizeRequest(req SynthesisRequest) SynthesisRequest {
	out := req
	out.Provider = cmp.Or(strings.ToLower(strings.TrimSpace(out.Provider)), DefaultProvider)
	out.Text = strings.TrimSpace(out.Text)
	out.SpeedScale = ClampSpeedScale(out.SpeedScale)
	out.VolumePercent = NormalizeVolumePercent(out.VolumePercent)
	if math.IsNaN(out.SpeedBoostMultiplier) || math.IsInf(out.SpeedBoostMultiplier, 0) || out.SpeedBoostMultiplier <= 1.0 {
		out.SpeedBoostMultiplier = 0
	}

	switch out.Provider {
	case ProviderVoicevox:
		out.PitchScale = ClampVoicevoxPitch(out.PitchScale)
		if out.StyleID < 0 {
			out.StyleID = DefaultStyleID
		}
		out.VoiceID = ""
		out.AlphaScale = nil
	case ProviderChibi:
		out.VoiceID = cmp.Or(strings.ToLower(strings.TrimSpace(out.VoiceID)), DefaultChibiVoiceID)
		out.PitchScale = ClampChibiPitch(out.PitchScale)
		out.AlphaScale = nil
	default:
		out.VoiceID = cmp.Or(strings.TrimSpace(out.VoiceID), DefaultOpenJTalkVoiceID)
		out.PitchScale = ClampOpenJTalkPitch(out.PitchScale)
		if out.AlphaScale != nil {
			a := ClampOpenJTalkAlpha(*out.AlphaScale)
			out.AlphaScale = &a
		}
	}
	return out
}

// CacheKeyV3 computes the deterministic SHA-256 cache key isolating provider, voice/style,
// clamped acoustic parameters, volume, and normalized text.
func CacheKeyV3(req SynthesisRequest) (cacheKey string, textHash string) {
	norm := NormalizeRequest(req)
	th := sha256.Sum256([]byte(norm.Text))
	textHash = hex.EncodeToString(th[:])

	voiceKey := norm.VoiceID
	if norm.Provider == ProviderVoicevox {
		voiceKey = fmt.Sprintf("style:%d", norm.StyleID)
	}
	alphaKey := "default"
	if norm.AlphaScale != nil {
		alphaKey = fmt.Sprintf("%.3f", *norm.AlphaScale)
	}

	rawKey := fmt.Sprintf("v3|%s|%s|spd%.2f|pit%.3f|alp%s|vol%d|%s",
		norm.Provider,
		voiceKey,
		norm.SpeedScale,
		norm.PitchScale,
		alphaKey,
		norm.VolumePercent,
		norm.Text,
	)
	full := sha256.Sum256([]byte(rawKey))
	cacheKey = hex.EncodeToString(full[:])
	return cacheKey, textHash
}

// SpeechProvider synthesizes a normalized text chunk directly into 4-byte LE length-prefixed Opus frames.
type SpeechProvider interface {
	Name() string
	SynthesizeRaw(ctx context.Context, req SynthesisRequest) ([]byte, error)
}

// Synthesizer synthesizes short text chunks into length-prefixed Opus frame blobs with caching.
type Synthesizer interface {
	Synthesize(ctx context.Context, req SynthesisRequest) (opusBlob []byte, cacheHit bool, err error)
}

const (
	cacheWriteQueueSize  = 64
	synthFlightMaxBudget = 2 * time.Minute
)

type cacheWriteJob struct {
	entry store.AudioCacheEntry
	seq   uint64
}

type inFlightWrite struct {
	blob []byte
	seq  uint64
}

type synthFlight struct {
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	done    chan struct{}
	blob    []byte
	err     error
}

// Router dispatches SynthesisRequests to registered SpeechProviders backed by tts_cache.db.
type Router struct {
	providers       map[string]SpeechProvider
	store           store.AudioCacheStore
	maxCache        int64
	logger          *slog.Logger
	nowFn           func() time.Time
	telemetry       *TelemetryCollector
	rescaler        OpusRescaler
	syncCacheWrites bool

	flightsMu sync.Mutex
	flights   map[string]*synthFlight

	inFlightMu     sync.RWMutex
	inFlightWrites map[string]inFlightWrite
	writeSeq       uint64
	cacheWriteCh   chan cacheWriteJob
	closed         atomic.Bool
	shutdownOnce   sync.Once
	writeWG        sync.WaitGroup
}

// RouterOption customizes Router.
type RouterOption func(*Router)

// WithSyncCacheWrites persists newly synthesized Opus blobs synchronously on Synthesize
// instead of spawning a background writer goroutine (intended for temporary one-shot routers).
func WithSyncCacheWrites() RouterOption {
	return func(r *Router) {
		r.syncCacheWrites = true
	}
}

// WithRouterCacheLimit overrides the byte ceiling enforced on tts_cache.db.
func WithRouterCacheLimit(maxBytes int64) RouterOption {
	return func(r *Router) {
		if maxBytes > 0 {
			r.maxCache = maxBytes
		}
	}
}

// WithRouterClock overrides the clock used for cache timestamps.
func WithRouterClock(now func() time.Time) RouterOption {
	return func(r *Router) {
		if now != nil {
			r.nowFn = now
		}
	}
}

// WithRouterTelemetry attaches a lock-free TelemetryCollector to record synthesis metrics.
func WithRouterTelemetry(c *TelemetryCollector) RouterOption {
	return func(r *Router) {
		r.telemetry = c
	}
}

// WithRouterOpusRescaler enables cross-guild canonical vol100 VOICEVOX cache sharing by rescaling
// cached 24 kHz mono Opus streams in-process (~1.5 ms) for guilds configured with VolumePercent != 100.
func WithRouterOpusRescaler(rescaler OpusRescaler) RouterOption {
	return func(r *Router) {
		r.rescaler = rescaler
	}
}

// NewRouter creates a multi-provider Synthesizer router.
func NewRouter(st store.AudioCacheStore, logger *slog.Logger, opts []RouterOption, providers ...SpeechProvider) *Router {
	if logger == nil {
		logger = slog.Default()
	}
	r := &Router{
		providers: make(map[string]SpeechProvider, len(providers)),
		store:     st,
		maxCache:  DefaultTTSCacheMaxBytes,
		logger:    logger.With(slog.String("component", "speech-router")),
		nowFn:     time.Now,
		flights:   make(map[string]*synthFlight),
	}
	for _, p := range providers {
		if p != nil {
			r.providers[strings.ToLower(p.Name())] = p
		}
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	if !r.syncCacheWrites && r.store != nil {
		r.inFlightWrites = make(map[string]inFlightWrite)
		r.cacheWriteCh = make(chan cacheWriteJob, cacheWriteQueueSize)
		r.writeWG.Go(r.runCacheWriter)
	}
	return r
}

func (r *Router) runCacheWriter() {
	for job := range r.cacheWriteCh {
		wCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := r.store.PutAudioCache(wCtx, job.entry, r.maxCache); err != nil {
			r.logger.Warn("failed to write tts_cache.db", slog.Any("err", err))
		}
		cancel()

		r.inFlightMu.Lock()
		if cur, ok := r.inFlightWrites[job.entry.CacheKey]; ok && cur.seq == job.seq {
			delete(r.inFlightWrites, job.entry.CacheKey)
		}
		r.inFlightMu.Unlock()
	}
}

// Shutdown drains pending asynchronous tts_cache.db writes before store closure.
func (r *Router) Shutdown(ctx context.Context) {
	if r == nil {
		return
	}
	r.shutdownOnce.Do(func() {
		r.inFlightMu.Lock()
		r.closed.Store(true)
		if r.cacheWriteCh != nil {
			close(r.cacheWriteCh)
		}
		r.inFlightMu.Unlock()
	})
	done := make(chan struct{})
	go func() {
		r.writeWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Synthesize resolves cache first (never waking voicevox-go on cache hit), coalesces concurrent
// identical misses across guilds via waiter-refcounted singleflight, shares canonical vol100
// VOICEVOX entries across guilds via fast in-process Opus rescaling, and persists eligible results.
func (r *Router) Synthesize(ctx context.Context, req SynthesisRequest) ([]byte, bool, error) {
	norm := NormalizeRequest(req)
	if norm.Text == "" {
		return nil, false, errors.New("speech: empty synthesis text")
	}
	runeCount := utf8.RuneCountInString(norm.Text)
	if runeCount > HardMaxChunkRunes {
		return nil, false, fmt.Errorf("speech: chunk exceeds hard cap (%d runes)", HardMaxChunkRunes)
	}

	provider, ok := r.providers[norm.Provider]
	if !ok {
		return nil, false, fmt.Errorf("%w: %q", ErrUnknownProvider, norm.Provider)
	}

	// Only apply burst speed-boost to longer chunks so short high-reuse phrases (<= 20 runes)
	// always hit and populate the normal-speed cache during active multi-VC chat bursts.
	boosted := norm.SpeedBoostMultiplier > 1.0 && runeCount >= minBurstBoostRunes

	useCanonicalVol := norm.Provider == ProviderVoicevox && r.rescaler != nil
	needsRescale := useCanonicalVol && norm.VolumePercent != DefaultVolumePercent

	lookupReq := norm
	if useCanonicalVol {
		lookupReq.VolumePercent = DefaultVolumePercent
	}

	cacheKey, textHash := CacheKeyV3(lookupReq)
	start := r.nowFn()
	now := start.UTC()

	if cachedBlob, ok := r.lookupCache(ctx, cacheKey, now); ok {
		if !needsRescale {
			r.telemetry.Record(norm.Provider, true, nil, r.nowFn().Sub(start).Milliseconds(), nil, cachedBlob)
			return cachedBlob, true, nil
		}
		if rescaled, err := r.rescaler.RescaleOpus24kMono(cachedBlob, float64(norm.VolumePercent)/float64(DefaultVolumePercent)); err == nil {
			r.telemetry.Record(norm.Provider, true, nil, r.nowFn().Sub(start).Milliseconds(), nil, rescaled)
			return rescaled, true, nil
		} else if !errors.Is(err, ErrOpusRescaleUnsupported) {
			r.logger.Warn("failed to rescale cached opus blob; falling back to direct synthesis",
				slog.Int("volume_percent", norm.VolumePercent),
				slog.Any("err", err),
			)
		}
		// Fallback when rescaler cannot handle the cached stream: disable canonical volume path for this call.
		useCanonicalVol = false
		needsRescale = false
		lookupReq = norm
		cacheKey, textHash = CacheKeyV3(norm)
		if exactBlob, exactOK := r.lookupCache(ctx, cacheKey, now); exactOK {
			r.telemetry.Record(norm.Provider, true, nil, r.nowFn().Sub(start).Milliseconds(), nil, exactBlob)
			return exactBlob, true, nil
		}
	}

	var (
		synthReq     SynthesisRequest
		flightKey    string
		shouldCache  bool
		rescaleAfter bool
	)
	if boosted {
		synthReq = norm
		synthReq.SpeedScale = ClampSpeedScale(norm.SpeedScale * norm.SpeedBoostMultiplier)
		// Key includes effective speed & volume so boosted misses never collide with normal cache flights.
		flightKey = fmt.Sprintf("boost|%s|spd%.2f|vol%d", cacheKey, synthReq.SpeedScale, synthReq.VolumePercent)
		shouldCache = false
		rescaleAfter = false
	} else {
		synthReq = lookupReq
		flightKey = fmt.Sprintf("norm|%s|spd%.2f|vol%d", cacheKey, synthReq.SpeedScale, synthReq.VolumePercent)
		shouldCache = r.store != nil && runeCount <= maxCacheableChunkRunes
		rescaleAfter = needsRescale
	}

	opusBlob, coalescedHit, err := r.synthesizeCoalesced(ctx, flightKey, provider, synthReq, cacheKey, textHash, shouldCache, start, now)
	if err != nil {
		return nil, false, err
	}

	if rescaleAfter {
		rescaled, rErr := r.rescaler.RescaleOpus24kMono(opusBlob, float64(norm.VolumePercent)/float64(DefaultVolumePercent))
		if rErr == nil {
			return rescaled, coalescedHit, nil
		}
		if !errors.Is(rErr, ErrOpusRescaleUnsupported) {
			r.logger.Warn("failed to rescale synthesized opus blob; falling back to direct synthesis",
				slog.Int("volume_percent", norm.VolumePercent),
				slog.Any("err", rErr),
			)
		}
		directBlob, dErr := provider.SynthesizeRaw(ctx, norm)
		if dErr != nil {
			return nil, false, dErr
		}
		return directBlob, false, nil
	}

	return opusBlob, coalescedHit, nil
}

func (r *Router) lookupCache(ctx context.Context, cacheKey string, now time.Time) ([]byte, bool) {
	if r.cacheWriteCh != nil {
		r.inFlightMu.RLock()
		pending, ok := r.inFlightWrites[cacheKey]
		r.inFlightMu.RUnlock()
		if ok && len(pending.blob) > 0 {
			return pending.blob, true
		}
	}
	if r.store != nil {
		if hit, err := r.store.GetAudioCache(ctx, cacheKey, now); err == nil && hit != nil && len(hit.OpusBlob) > 0 {
			return hit.OpusBlob, true
		}
	}
	return nil, false
}

func (r *Router) synthesizeCoalesced(
	ctx context.Context,
	flightKey string,
	provider SpeechProvider,
	synthReq SynthesisRequest,
	cacheKey string,
	textHash string,
	shouldCache bool,
	start time.Time,
	now time.Time,
) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	r.flightsMu.Lock()
	f, joined := r.flights[flightKey]
	if joined {
		f.waiters++
	} else {
		fCtx, fCancel := context.WithTimeout(context.Background(), synthFlightMaxBudget)
		f = &synthFlight{
			ctx:     fCtx,
			cancel:  fCancel,
			waiters: 1,
			done:    make(chan struct{}),
		}
		r.flights[flightKey] = f
		go r.runSynthFlight(flightKey, f, provider, synthReq, cacheKey, textHash, shouldCache, start, now)
	}
	r.flightsMu.Unlock()

	select {
	case <-f.done:
		r.releaseFlightWaiter(flightKey, f)
		if f.err != nil {
			if joined {
				r.telemetry.Record(synthReq.Provider, false, f.err, r.nowFn().Sub(start).Milliseconds(), nil, nil)
			}
			return nil, false, f.err
		}
		if joined {
			// Followers reuse the leader's inference without double-counting SynthMsSum or VVMLoads.
			r.telemetry.Record(synthReq.Provider, true, nil, r.nowFn().Sub(start).Milliseconds(), nil, f.blob)
			return f.blob, true, nil
		}
		return f.blob, false, nil
	case <-ctx.Done():
		r.releaseFlightWaiter(flightKey, f)
		return nil, false, ctx.Err()
	}
}

func (r *Router) releaseFlightWaiter(flightKey string, f *synthFlight) {
	var cancel context.CancelFunc
	r.flightsMu.Lock()
	f.waiters--
	if f.waiters == 0 && r.flights[flightKey] == f {
		delete(r.flights, flightKey)
		cancel = f.cancel
	}
	r.flightsMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *Router) runSynthFlight(
	flightKey string,
	f *synthFlight,
	provider SpeechProvider,
	synthReq SynthesisRequest,
	cacheKey string,
	textHash string,
	shouldCache bool,
	start time.Time,
	now time.Time,
) {
	defer f.cancel()

	var sink *SynthesisMetrics
	synthCtx := f.ctx
	if r.telemetry != nil {
		sink = &SynthesisMetrics{}
		synthCtx = withMetricsSink(f.ctx, sink)
	}
	opusBlob, err := provider.SynthesizeRaw(synthCtx, synthReq)
	r.telemetry.Record(synthReq.Provider, false, err, r.nowFn().Sub(start).Milliseconds(), sink, opusBlob)
	if err == nil && shouldCache && len(opusBlob) > 0 && len(opusBlob) <= maxCacheableOpusBytes {
		r.enqueueCacheWrite(f.ctx, synthReq, cacheKey, textHash, opusBlob, now)
	}

	f.blob = opusBlob
	f.err = err

	r.flightsMu.Lock()
	if r.flights[flightKey] == f {
		delete(r.flights, flightKey)
	}
	r.flightsMu.Unlock()

	close(f.done)
}

func (r *Router) enqueueCacheWrite(
	ctx context.Context,
	norm SynthesisRequest,
	cacheKey string,
	textHash string,
	opusBlob []byte,
	now time.Time,
) {
	entry := store.AudioCacheEntry{
		CacheKey:       cacheKey,
		Provider:       norm.Provider,
		VoiceID:        norm.VoiceID,
		StyleID:        norm.StyleID,
		SpeedScale:     norm.SpeedScale,
		TextHash:       textHash,
		OpusBlob:       opusBlob,
		ByteSize:       int64(len(opusBlob)),
		LastAccessedAt: now,
		CreatedAt:      now,
		ScoreUpdatedAt: now,
	}
	if r.syncCacheWrites || r.cacheWriteCh == nil {
		if err := r.store.PutAudioCache(ctx, entry, r.maxCache); err != nil {
			r.logger.Warn("failed to write tts_cache.db", slog.Any("err", err))
		}
		return
	}
	r.inFlightMu.Lock()
	if !r.closed.Load() {
		r.writeSeq++
		seq := r.writeSeq
		select {
		case r.cacheWriteCh <- cacheWriteJob{entry: entry, seq: seq}:
			r.inFlightWrites[cacheKey] = inFlightWrite{blob: opusBlob, seq: seq}
		default:
			r.logger.Debug("dropping async tts cache write: queue full", slog.String("cache_key", cacheKey[:min(len(cacheKey), 12)]))
		}
	}
	r.inFlightMu.Unlock()
}
