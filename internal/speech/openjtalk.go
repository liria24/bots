package speech

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	DefaultOpenJTalkBin      = "open_jtalk"
	DefaultOpenJTalkDicDir   = "/var/lib/mecab/dic/open-jtalk/naist-jdic"
	DefaultOpenJTalkVoiceDir = "/usr/share/hts-voice"
	defaultOpenJTalkTimeout  = 15 * time.Second
	maxOpenJTalkStderrBytes  = 4096
)

// OpenJTalkConfig configures the built-in local Open JTalk synthesizer.
type OpenJTalkConfig struct {
	BinaryPath     string
	WorkerBin      string
	SocketPath     string
	DicDir         string
	VoiceDir       string
	MaxConcurrency int
	Timeout        time.Duration
	IdleTTL        time.Duration
	StopGrace      time.Duration
	LogLevel       slog.Level
	OpusEncoder    OpusEncoder

	// Unexported test hooks (never set in production).
	supervisor *OpenJTalkSupervisor
	testEnv    []string
}

// OpenJTalkProvider synthesizes speech locally using the resident `ojt-worker` UDS subprocess
// when available, falling back to the `open_jtalk` CLI binary otherwise.
type OpenJTalkProvider struct {
	binaryPath string
	dicDir     string
	voiceDir   string
	timeout    time.Duration
	encoder    OpusEncoder
	supervisor *OpenJTalkSupervisor
	logger     *slog.Logger
	sem        chan struct{}
	testEnv    []string
	nowFn      func() time.Time

	activityMu   sync.Mutex
	inFlight     int
	lastActivity time.Time
}

// NewOpenJTalkProvider creates a bounded-concurrency Open JTalk SpeechProvider.
func NewOpenJTalkProvider(cfg OpenJTalkConfig, logger *slog.Logger) *OpenJTalkProvider {
	if logger == nil {
		logger = slog.Default()
	}
	bin := cmp.Or(strings.TrimSpace(cfg.BinaryPath), DefaultOpenJTalkBin)
	dic := cmp.Or(strings.TrimSpace(cfg.DicDir), DefaultOpenJTalkDicDir)
	voiceDir := cmp.Or(strings.TrimSpace(cfg.VoiceDir), DefaultOpenJTalkVoiceDir)
	conc := cfg.MaxConcurrency
	if conc <= 0 {
		conc = 2
	}
	if conc > 4 {
		conc = 4
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultOpenJTalkTimeout
	}
	enc := cfg.OpusEncoder
	if enc == nil {
		enc = NewOpusEncoder()
	}
	l := logger.With(slog.String("component", "speech-openjtalk"))
	sup := cfg.supervisor
	if sup == nil {
		if wb := strings.TrimSpace(cfg.WorkerBin); wb != "" && !strings.EqualFold(wb, "none") {
			if fi, err := os.Stat(wb); err == nil && !fi.IsDir() {
				sup = NewOpenJTalkSupervisor(OpenJTalkSupervisorConfig{
					BinaryPath: wb,
					SocketPath: cfg.SocketPath,
					DicDir:     dic,
					VoiceDir:   voiceDir,
					IdleTTL:    cfg.IdleTTL,
					StopGrace:  cfg.StopGrace,
					LogLevel:   cfg.LogLevel,
				}, logger)
			} else {
				l.Debug("ojt-worker binary not found; falling back to open_jtalk CLI", slog.String("worker_bin", wb))
			}
		}
	}
	return &OpenJTalkProvider{
		binaryPath: bin,
		dicDir:     dic,
		voiceDir:   voiceDir,
		timeout:    timeout,
		encoder:    enc,
		supervisor: sup,
		logger:     l,
		sem:        make(chan struct{}, conc),
		testEnv:    append([]string(nil), cfg.testEnv...),
		nowFn:      time.Now,
	}
}

// UsingWorker reports whether this provider dispatches synthesis to the resident ojt-worker subprocess.
func (p *OpenJTalkProvider) UsingWorker() bool {
	return p != nil && p.supervisor != nil
}

// Supervisor returns the managed OpenJTalkSupervisor (nil when using CLI fallback).
func (p *OpenJTalkProvider) Supervisor() *OpenJTalkSupervisor {
	if p == nil {
		return nil
	}
	return p.supervisor
}

// ScheduleStop schedules graceful shutdown of the resident ojt-worker subprocess after StopGrace.
func (p *OpenJTalkProvider) ScheduleStop() {
	if p != nil && p.supervisor != nil {
		p.supervisor.ScheduleStop()
	}
}

// CancelScheduledStop cancels a pending zero-VC stop timer on the resident ojt-worker supervisor.
func (p *OpenJTalkProvider) CancelScheduledStop() {
	if p != nil && p.supervisor != nil {
		p.supervisor.CancelScheduledStop()
	}
}

// ScheduleIdleStop implements IdleManagedProvider.
func (p *OpenJTalkProvider) ScheduleIdleStop(_ context.Context) {
	p.ScheduleStop()
}

// CancelIdleStop implements IdleManagedProvider.
func (p *OpenJTalkProvider) CancelIdleStop() {
	p.CancelScheduledStop()
}

func (p *OpenJTalkProvider) beginActivity() func() {
	now := p.nowFn()
	p.activityMu.Lock()
	p.inFlight++
	p.lastActivity = now
	p.activityMu.Unlock()
	return func() {
		doneAt := p.nowFn()
		p.activityMu.Lock()
		if p.inFlight > 0 {
			p.inFlight--
		}
		p.lastActivity = doneAt
		p.activityMu.Unlock()
	}
}

// TryEvictIfIdleFor stops ojt-worker only when already running, idle (no in-flight requests),
// and unused for at least minIdle. Registered as a passive victim in EngineArbiter so Open JTalk
// never evicts voicevox-go.
func (p *OpenJTalkProvider) TryEvictIfIdleFor(ctx context.Context, minIdle time.Duration) bool {
	if p == nil || p.supervisor == nil || !p.supervisor.IsRunning() {
		return false
	}
	p.activityMu.Lock()
	if p.inFlight > 0 || (minIdle > 0 && !p.lastActivity.IsZero() && p.nowFn().Sub(p.lastActivity) < minIdle) {
		p.activityMu.Unlock()
		return false
	}
	p.activityMu.Unlock()
	return p.supervisor.TryStopIfRunning(ctx)
}

var (
	_ IdleManagedProvider = (*OpenJTalkProvider)(nil)
	_ EvictableEngine     = (*OpenJTalkProvider)(nil)
)

// Name returns ProviderOpenJTalk.
func (p *OpenJTalkProvider) Name() string {
	return ProviderOpenJTalk
}

// SynthesizeRaw runs `open_jtalk` safely without a shell, reads 48 kHz mono WAV from stdout,
// applies calibrated volume scaling, and encodes directly into length-prefixed Opus frames.
func (p *OpenJTalkProvider) SynthesizeRaw(ctx context.Context, req SynthesisRequest) ([]byte, error) {
	req.Provider = ProviderOpenJTalk
	norm := NormalizeRequest(req)
	voice, ok := LookupOpenJTalkVoice(norm.VoiceID)
	if !ok {
		return nil, fmt.Errorf("openjtalk: unknown voice ID %q", norm.VoiceID)
	}

	normalizedText := normalizeOpenJTalkInput(norm.Text)
	if normalizedText == "" {
		return nil, errors.New("openjtalk: empty synthesis text")
	}
	if utf8.RuneCountInString(normalizedText) > HardMaxChunkRunes {
		return nil, fmt.Errorf("openjtalk: chunk exceeds hard cap (%d runes)", HardMaxChunkRunes)
	}

	// Acquire concurrency semaphore respecting caller context.
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	endActivity := p.beginActivity()
	defer endActivity()

	if p.supervisor != nil {
		start := time.Now()
		blob, err := p.synthesizeViaWorker(ctx, voice, normalizedText, norm)
		if err == nil {
			if sink := metricsSinkFromContext(ctx); sink != nil {
				sink.SynthMs = time.Since(start).Milliseconds()
			}
		}
		return blob, err
	}
	synthStart := time.Now()

	voicePath := filepath.Join(p.voiceDir, filepath.FromSlash(voice.RelPath))
	args := []string{
		"-x", p.dicDir,
		"-m", voicePath,
		"-r", fmt.Sprintf("%.2f", norm.SpeedScale),
		"-fm", fmt.Sprintf("%.2f", norm.PitchScale),
	}
	// Omit -a when unset so each .htsvoice model uses its own optimal default all-pass constant.
	if norm.AlphaScale != nil {
		args = append(args, "-a", fmt.Sprintf("%.3f", *norm.AlphaScale))
	}
	args = append(args, "-ow", "/dev/stdout")

	runCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, p.binaryPath, args...)
	// Restrict child environment to a minimal allowlist so parent secrets never leak to open_jtalk.
	cmdEnv := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"LC_ALL=C.UTF-8",
		"LANG=C.UTF-8",
	}
	if len(p.testEnv) > 0 {
		cmdEnv = append(cmdEnv, p.testEnv...)
	}
	cmd.Env = cmdEnv
	cmd.Stdin = strings.NewReader(normalizedText)

	stdout := &limitedBuffer{
		limit:         maxSynthesisWAVBytes,
		errOnOverflow: true,
		onOverflow:    cancel,
	}
	stdout.buf.Grow(64 * 1024)
	stderr := &limitedBuffer{limit: maxOpenJTalkStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		if stdout.overflow {
			return nil, errors.New("openjtalk wav output exceeded 16 MiB limit")
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("openjtalk exec failed: %w (%s)", err, errMsg)
		}
		return nil, fmt.Errorf("openjtalk exec failed: %w", err)
	}
	if stdout.overflow {
		return nil, errors.New("openjtalk wav output exceeded 16 MiB limit")
	}

	pcm, err := ParsePCM48kMonoWAV(stdout.Bytes())
	if err != nil {
		return nil, fmt.Errorf("openjtalk wav decode: %w", err)
	}
	ScalePCM16LEInPlace(pcm, EffectiveVolumeGain(norm.VolumePercent))
	opusBlob, err := p.encoder.EncodePCM48kMono(pcm)
	if err != nil {
		return nil, fmt.Errorf("openjtalk opus encode: %w", err)
	}
	if sink := metricsSinkFromContext(ctx); sink != nil {
		sink.SynthMs = time.Since(synthStart).Milliseconds()
	}
	return opusBlob, nil
}

type ojtWorkerTTSRequest struct {
	Text         string   `json:"text"`
	VoiceRelPath string   `json:"voice_rel_path"`
	SpeedScale   float64  `json:"speed_scale"`
	PitchScale   float64  `json:"pitch_scale"`
	AlphaScale   *float64 `json:"alpha_scale,omitempty"`
	VolumeGain   float64  `json:"volume_gain"`
}

func (p *OpenJTalkProvider) synthesizeViaWorker(ctx context.Context, voice OpenJTalkVoice, text string, norm SynthesisRequest) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	gen, err := p.supervisor.ensureRunningGen(runCtx)
	if err != nil {
		return nil, err
	}

	opusBlob, err := p.postWorkerTTS(runCtx, voice, text, norm)
	if err != nil && ctx.Err() == nil && isEmbeddedRetryable(err) {
		if recErr := p.supervisor.RecoverFromError(runCtx, gen); recErr != nil {
			return nil, recErr
		}
		opusBlob, err = p.postWorkerTTS(runCtx, voice, text, norm)
	}
	if err != nil {
		return nil, err
	}
	return opusBlob, nil
}

func (p *OpenJTalkProvider) postWorkerTTS(ctx context.Context, voice OpenJTalkVoice, text string, norm SynthesisRequest) ([]byte, error) {
	payload := ojtWorkerTTSRequest{
		Text:         text,
		VoiceRelPath: voice.RelPath,
		SpeedScale:   norm.SpeedScale,
		PitchScale:   norm.PitchScale,
		AlphaScale:   norm.AlphaScale,
		VolumeGain:   EffectiveVolumeGain(norm.VolumePercent),
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("openjtalk marshal /v1/tts: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/tts", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-length-prefixed-opus")

	resp, err := p.supervisor.HTTPClient().Do(req)
	if err != nil {
		return nil, &voicevoxTransportError{op: "ojt /v1/tts", err: err}
	}
	defer drainAndCloseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, &voicevoxHTTPError{
			op:     "ojt /v1/tts",
			status: resp.StatusCode,
			body:   strings.TrimSpace(string(body)),
		}
	}

	raw, err := readBoundedOpusBody(resp.Body, resp.ContentLength, maxSynthesisOpusBytes)
	if err != nil {
		if !errors.Is(err, errOpusBodyTooLarge) {
			return nil, &voicevoxTransportError{op: "ojt /v1/tts", err: err}
		}
		return nil, err
	}
	return normalizeOpusResponse(resp.Header.Get("Content-Type"), raw)
}

// Shutdown stops the resident ojt-worker subprocess (if any) and closes the OpusEncoder.
func (p *OpenJTalkProvider) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	var errs []error
	if p.supervisor != nil {
		if err := p.supervisor.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if cl, ok := p.encoder.(io.Closer); ok {
		if err := cl.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close releases resources held by the resident worker and underlying OpusEncoder.
func (p *OpenJTalkProvider) Close() error {
	if p == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.Shutdown(ctx)
}

func normalizeOpenJTalkInput(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	s = whitespacePattern.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

var errLimitedBufferOverflow = errors.New("output buffer limit exceeded")

type limitedBuffer struct {
	buf           bytes.Buffer
	limit         int64
	overflow      bool
	errOnOverflow bool
	onOverflow    func()
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	rem := b.limit - int64(b.buf.Len())
	if rem <= 0 {
		b.overflow = true
		if b.onOverflow != nil {
			b.onOverflow()
		}
		if b.errOnOverflow {
			return 0, errLimitedBufferOverflow
		}
		return len(p), nil
	}
	if int64(len(p)) > rem {
		b.overflow = true
		_, _ = b.buf.Write(p[:int(rem)])
		if b.onOverflow != nil {
			b.onOverflow()
		}
		if b.errOnOverflow {
			return int(rem), errLimitedBufferOverflow
		}
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

var _ io.Writer = (*limitedBuffer)(nil)
