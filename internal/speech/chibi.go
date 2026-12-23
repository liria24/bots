package speech

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"
)

const (
	DefaultChibiModelsDir       = "/var/lib/chibi"
	DefaultChibiTTSFile         = "chibi-tts-int8.gguf"
	DefaultChibiYomiFile        = "chibi-yomi-int8.gguf"
	DefaultChibiWordsFile       = "words.tsv"
	DefaultChibiIdleTTL         = 30 * time.Second
	DefaultChibiStopGrace       = 15 * time.Second
	DefaultSingleEngineCooldown = 20 * time.Second
	DefaultChibiMaxConc         = 2
	defaultChibiPitchRange      = 1.0
	chibiExpectedRate           = 24000
)

// ChibiConfig configures the in-process lazy-loaded Chibi-TTS + Chibi-Yomi provider.
type ChibiConfig struct {
	ModelsDir      string
	TTSModelFile   string
	YomiModelFile  string
	WordsFile      string
	IdleTTL        time.Duration
	StopGrace      time.Duration
	MaxConcurrency int
	OpusEncoder    OpusEncoder
	BeforeLoad     func(ctx context.Context)

	opener chibiOpener
	nowFn  func() time.Time
}

// ChibiProvider synthesizes Japanese speech using Chibi-TTS + Chibi-Yomi with on-demand
// mmap loading and automatic munmap unloading after idle TTL or zero active voice channels.
type ChibiProvider struct {
	ttsPath     string
	yomiPath    string
	wordsPath   string
	idleTTL     time.Duration
	stopGrace   time.Duration
	sem         chan struct{}
	encoder     OpusEncoder
	ownsEncoder bool
	beforeLoad  func(ctx context.Context)
	opener      chibiOpener
	nowFn       func() time.Time
	logger      *slog.Logger

	loadSF singleflight.Group

	mu            sync.Mutex
	engine        chibiEngine
	inFlight      int
	lastActivity  time.Time
	unloadPending bool
	closed        bool
	idleTimer     *time.Timer
	idleGen       uint64
	stopTimer     *time.Timer
	stopGen       uint64
}

// NewChibiProvider creates a ChibiProvider in unloaded state (zero mapped model memory).
func NewChibiProvider(cfg ChibiConfig, logger *slog.Logger) *ChibiProvider {
	if logger == nil {
		logger = slog.Default()
	}
	modelsDir := cmp.Or(strings.TrimSpace(cfg.ModelsDir), DefaultChibiModelsDir)
	ttsFile := cmp.Or(strings.TrimSpace(cfg.TTSModelFile), DefaultChibiTTSFile)
	yomiFile := cmp.Or(strings.TrimSpace(cfg.YomiModelFile), DefaultChibiYomiFile)
	wordsFile := cmp.Or(strings.TrimSpace(cfg.WordsFile), DefaultChibiWordsFile)
	idleTTL := cfg.IdleTTL
	if idleTTL <= 0 {
		idleTTL = DefaultChibiIdleTTL
	}
	stopGrace := cfg.StopGrace
	if stopGrace <= 0 {
		stopGrace = DefaultChibiStopGrace
	}
	maxConc := cfg.MaxConcurrency
	if maxConc < 1 || maxConc > 4 {
		maxConc = DefaultChibiMaxConc
	}
	enc := cfg.OpusEncoder
	ownsEnc := false
	if enc == nil {
		enc = NewOpusEncoder()
		ownsEnc = true
	}
	opener := cfg.opener
	if opener == nil {
		opener = openNativeChibiEngine
	}
	nowFn := cfg.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}

	wordsPath := ""
	if wordsFile != "none" && wordsFile != "" {
		wordsPath = filepath.Join(modelsDir, wordsFile)
	}

	return &ChibiProvider{
		ttsPath:     filepath.Join(modelsDir, ttsFile),
		yomiPath:    filepath.Join(modelsDir, yomiFile),
		wordsPath:   wordsPath,
		idleTTL:     idleTTL,
		stopGrace:   stopGrace,
		sem:         make(chan struct{}, maxConc),
		encoder:     enc,
		ownsEncoder: ownsEnc,
		beforeLoad:  cfg.BeforeLoad,
		opener:      opener,
		nowFn:       nowFn,
		logger:      logger.With(slog.String("component", "speech-chibi")),
	}
}

// Name returns ProviderChibi.
func (p *ChibiProvider) Name() string {
	return ProviderChibi
}

// IsLoaded reports whether the Chibi GGUF models are currently mapped in memory.
func (p *ChibiProvider) IsLoaded() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	loaded := p.engine != nil
	p.mu.Unlock()
	return loaded
}

// Prewarm loads the Chibi models on demand without blocking on synthesis, then arms the idle timer.
func (p *ChibiProvider) Prewarm(ctx context.Context) error {
	if p == nil {
		return nil
	}
	eng, release, err := p.ensureLoaded(ctx)
	if err != nil {
		return err
	}
	release(eng, true)
	return nil
}

// SynthesizeRaw synthesizes a single normalized text chunk into 4-byte LE length-prefixed 48 kHz Opus frames.
func (p *ChibiProvider) SynthesizeRaw(ctx context.Context, req SynthesisRequest) ([]byte, error) {
	norm := req
	norm.Provider = ProviderChibi
	norm = NormalizeRequest(norm)
	if norm.Text == "" {
		return nil, errors.New("chibi: empty synthesis text")
	}
	if utf8.RuneCountInString(norm.Text) > HardMaxChunkRunes {
		return nil, fmt.Errorf("chibi: chunk exceeds hard cap (%d runes)", HardMaxChunkRunes)
	}

	text := preprocessChibiText(norm.Text)
	if text == "" {
		return nil, errors.New("chibi: empty synthesis text after normalization")
	}

	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	eng, release, err := p.ensureLoaded(ctx)
	if err != nil {
		return nil, err
	}
	defer release(eng, true)

	voiceIdx := resolveChibiVoiceIndex(eng.Voices(), norm.VoiceID)
	pitchShift := float32(norm.PitchScale * math.Ln2 / 12.0)

	if sr := eng.SampleRate(); sr != 0 && sr != chibiExpectedRate {
		return nil, fmt.Errorf("chibi: unexpected sample rate %d (expected %d)", sr, chibiExpectedRate)
	}
	gain := EffectiveVolumeGain(norm.VolumePercent)
	synthStart := p.nowFn()
	if opusEng, ok := eng.(chibiOpusSynthesizer); ok {
		opusBlob, err := opusEng.SynthesizeToOpus(text, voiceIdx, float32(norm.SpeedScale), pitchShift, defaultChibiPitchRange, 0, gain, p.encoder)
		if err != nil {
			return nil, fmt.Errorf("chibi synthesize: %w", err)
		}
		if sink := metricsSinkFromContext(ctx); sink != nil {
			sink.SynthMs = p.nowFn().Sub(synthStart).Milliseconds()
		}
		return opusBlob, nil
	}

	samples, err := eng.Synthesize(text, voiceIdx, float32(norm.SpeedScale), pitchShift, defaultChibiPitchRange, 0)
	if err != nil {
		return nil, fmt.Errorf("chibi synthesize: %w", err)
	}
	if len(samples) == 0 {
		return nil, errors.New("chibi: empty PCM output")
	}
	opusBlob, err := p.encoder.EncodeFloat32_24kMono(samples, gain)
	if err != nil {
		return nil, fmt.Errorf("chibi opus encode: %w", err)
	}
	if sink := metricsSinkFromContext(ctx); sink != nil {
		sink.SynthMs = p.nowFn().Sub(synthStart).Milliseconds()
	}
	return opusBlob, nil
}

func resolveChibiVoiceIndex(voices []string, want string) int {
	target := strings.ToLower(strings.TrimSpace(want))
	for i, v := range voices {
		if strings.ToLower(strings.TrimSpace(v)) == target {
			return i
		}
	}
	for i, v := range voices {
		if strings.ToLower(strings.TrimSpace(v)) == DefaultChibiVoiceID {
			return i
		}
	}
	return 0
}

func (p *ChibiProvider) ensureLoaded(ctx context.Context) (chibiEngine, func(chibiEngine, bool), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil, errors.New("chibi: provider is closed")
	}
	if p.engine != nil {
		eng := p.engine
		p.inFlight++
		p.lastActivity = p.nowFn()
		p.unloadPending = false
		p.cancelStopTimerLocked()
		p.mu.Unlock()
		return eng, p.releaseEngine, nil
	}
	p.mu.Unlock()

	ch := p.loadSF.DoChan("load", func() (any, error) {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errors.New("chibi: provider is closed")
		}
		if p.engine != nil {
			eng := p.engine
			p.mu.Unlock()
			return eng, nil
		}
		p.mu.Unlock()

		// Invoke single-engine mutual exclusion hook outside p.mu to prevent cross-provider deadlocks.
		if p.beforeLoad != nil {
			p.beforeLoad(context.Background())
		}

		eng, err := p.opener(p.ttsPath, p.yomiPath, p.wordsPath)
		if err != nil {
			return nil, err
		}

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = eng.Close()
			return nil, errors.New("chibi: provider is closed")
		}
		if p.engine != nil {
			existing := p.engine
			p.mu.Unlock()
			_ = eng.Close()
			return existing, nil
		}
		p.engine = eng
		p.lastActivity = p.nowFn()
		p.unloadPending = false
		p.resetIdleTimerLocked()
		p.mu.Unlock()
		p.logger.Info("chibi models mapped on demand",
			slog.Int("sample_rate", eng.SampleRate()),
			slog.Int("voices", len(eng.Voices())),
		)
		return eng, nil
	})

	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, nil, res.Err
		}
	}

	p.mu.Lock()
	if p.closed || p.engine == nil {
		p.mu.Unlock()
		return nil, nil, errors.New("chibi: engine unloaded during startup")
	}
	eng := p.engine
	p.inFlight++
	p.lastActivity = p.nowFn()
	p.unloadPending = false
	p.cancelStopTimerLocked()
	p.mu.Unlock()
	return eng, p.releaseEngine, nil
}

func (p *ChibiProvider) releaseEngine(eng chibiEngine, hadActivity bool) {
	var toClose chibiEngine
	p.mu.Lock()
	if p.inFlight > 0 {
		p.inFlight--
	}
	if p.engine == eng {
		if hadActivity {
			p.lastActivity = p.nowFn()
		}
		if p.unloadPending && p.inFlight == 0 {
			toClose = p.engine
			p.engine = nil
			p.unloadPending = false
			p.cancelIdleTimerLocked()
			p.cancelStopTimerLocked()
		} else if hadActivity && !p.unloadPending {
			p.resetIdleTimerLocked()
		}
	}
	p.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
		p.logger.Info("chibi models unmapped")
	}
}

func (p *ChibiProvider) resetIdleTimerLocked() {
	if p.idleTTL <= 0 || p.closed || p.engine == nil {
		return
	}
	if p.idleTimer != nil {
		p.idleTimer.Stop()
	}
	p.idleGen++
	gen := p.idleGen
	p.idleTimer = time.AfterFunc(p.idleTTL, func() {
		p.unloadIfIdleGen(gen)
	})
}

func (p *ChibiProvider) cancelIdleTimerLocked() {
	p.idleGen++
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
}

func (p *ChibiProvider) cancelStopTimerLocked() {
	p.stopGen++
	if p.stopTimer != nil {
		p.stopTimer.Stop()
		p.stopTimer = nil
	}
}

func (p *ChibiProvider) unloadIfIdleGen(gen uint64) {
	var toClose chibiEngine
	p.mu.Lock()
	if p.idleGen != gen || p.engine == nil {
		p.mu.Unlock()
		return
	}
	p.idleTimer = nil
	if p.inFlight > 0 {
		p.unloadPending = true
		p.mu.Unlock()
		return
	}
	toClose = p.engine
	p.engine = nil
	p.unloadPending = false
	p.cancelStopTimerLocked()
	p.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
		p.logger.Info("chibi models unmapped after idle TTL")
	}
}

func (p *ChibiProvider) unloadIfStopGen(gen uint64) {
	var toClose chibiEngine
	p.mu.Lock()
	if p.stopGen != gen || p.engine == nil {
		p.mu.Unlock()
		return
	}
	p.stopTimer = nil
	if p.inFlight > 0 {
		p.unloadPending = true
		p.mu.Unlock()
		return
	}
	toClose = p.engine
	p.engine = nil
	p.unloadPending = false
	p.cancelIdleTimerLocked()
	p.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
		p.logger.Info("chibi models unmapped after zero active voice channels")
	}
}

// ScheduleUnload schedules unmapping Chibi models after StopGrace (called when active VC count hits 0).
func (p *ChibiProvider) ScheduleUnload() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.engine == nil {
		return
	}
	if p.stopTimer != nil {
		p.stopTimer.Stop()
	}
	p.stopGen++
	gen := p.stopGen
	p.stopTimer = time.AfterFunc(p.stopGrace, func() {
		p.unloadIfStopGen(gen)
	})
}

// CancelScheduledUnload cancels a pending zero-VC unload timer (called when joining a VC).
func (p *ChibiProvider) CancelScheduledUnload() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.cancelStopTimerLocked()
	p.mu.Unlock()
}

// UnloadNow immediately unmaps Chibi models if idle, or defers unmap until in-flight calls complete.
func (p *ChibiProvider) UnloadNow() {
	if p == nil {
		return
	}
	var toClose chibiEngine
	p.mu.Lock()
	p.cancelIdleTimerLocked()
	p.cancelStopTimerLocked()
	if p.engine != nil {
		if p.inFlight > 0 {
			p.unloadPending = true
		} else {
			toClose = p.engine
			p.engine = nil
			p.unloadPending = false
		}
	}
	p.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
		p.logger.Info("chibi models unmapped")
	}
}

// TryUnloadIfIdleFor immediately unmaps Chibi models only when loaded, idle (no in-flight calls),
// and unused for at least minIdle. Returns true if the models were unmapped.
func (p *ChibiProvider) TryUnloadIfIdleFor(minIdle time.Duration) bool {
	if p == nil {
		return false
	}
	var toClose chibiEngine
	p.mu.Lock()
	if p.engine == nil || p.inFlight > 0 {
		p.mu.Unlock()
		return false
	}
	if minIdle > 0 && !p.lastActivity.IsZero() && p.nowFn().Sub(p.lastActivity) < minIdle {
		p.mu.Unlock()
		return false
	}
	toClose = p.engine
	p.engine = nil
	p.unloadPending = false
	p.cancelIdleTimerLocked()
	p.cancelStopTimerLocked()
	p.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
		p.logger.Info("chibi models unmapped for single-engine mode")
		return true
	}
	return false
}

// ScheduleIdleStop implements IdleManagedProvider.
func (p *ChibiProvider) ScheduleIdleStop(_ context.Context) {
	p.ScheduleUnload()
}

// CancelIdleStop implements IdleManagedProvider.
func (p *ChibiProvider) CancelIdleStop() {
	p.CancelScheduledUnload()
}

// TryEvictIfIdleFor implements EvictableEngine without waking unloaded models.
func (p *ChibiProvider) TryEvictIfIdleFor(_ context.Context, minIdle time.Duration) bool {
	return p.TryUnloadIfIdleFor(minIdle)
}

var (
	_ IdleManagedProvider = (*ChibiProvider)(nil)
	_ EvictableEngine     = (*ChibiProvider)(nil)
)

// Close marks the provider closed, unmaps any loaded models (or defers until in-flight calls finish),
// and closes its OpusEncoder if owned by this provider.
func (p *ChibiProvider) Close() error {
	if p == nil {
		return nil
	}
	var toClose chibiEngine
	p.mu.Lock()
	p.closed = true
	p.cancelIdleTimerLocked()
	p.cancelStopTimerLocked()
	if p.engine != nil {
		if p.inFlight > 0 {
			p.unloadPending = true
		} else {
			toClose = p.engine
			p.engine = nil
			p.unloadPending = false
		}
	}
	p.mu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
	}
	if p.ownsEncoder {
		if cl, ok := p.encoder.(io.Closer); ok {
			return cl.Close()
		}
	}
	return nil
}
