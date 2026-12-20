package speech

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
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
	DicDir         string
	VoiceDir       string
	MaxConcurrency int
	Timeout        time.Duration
	OpusEncoder    OpusEncoder

	// Unexported test hook (never set in production).
	testEnv []string
}

// OpenJTalkProvider synthesizes speech locally using the `open_jtalk` CLI binary
// (48 kHz 16-bit mono WAV) and encodes directly via libopus without resampling.
type OpenJTalkProvider struct {
	binaryPath string
	dicDir     string
	voiceDir   string
	timeout    time.Duration
	encoder    OpusEncoder
	logger     *slog.Logger
	sem        chan struct{}
	testEnv    []string
}

// NewOpenJTalkProvider creates a bounded-concurrency Open JTalk SpeechProvider.
func NewOpenJTalkProvider(cfg OpenJTalkConfig, logger *slog.Logger) *OpenJTalkProvider {
	if logger == nil {
		logger = slog.Default()
	}
	bin := strings.TrimSpace(cfg.BinaryPath)
	if bin == "" {
		bin = DefaultOpenJTalkBin
	}
	dic := strings.TrimSpace(cfg.DicDir)
	if dic == "" {
		dic = DefaultOpenJTalkDicDir
	}
	voiceDir := strings.TrimSpace(cfg.VoiceDir)
	if voiceDir == "" {
		voiceDir = DefaultOpenJTalkVoiceDir
	}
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
	return &OpenJTalkProvider{
		binaryPath: bin,
		dicDir:     dic,
		voiceDir:   voiceDir,
		timeout:    timeout,
		encoder:    enc,
		logger:     logger.With(slog.String("component", "speech-openjtalk")),
		sem:        make(chan struct{}, conc),
		testEnv:    append([]string(nil), cfg.testEnv...),
	}
}

// Name returns ProviderOpenJTalk.
func (p *OpenJTalkProvider) Name() string {
	return ProviderOpenJTalk
}

// SynthesizeRaw runs `open_jtalk` safely without a shell, reads 48 kHz mono WAV from stdout,
// applies calibrated volume scaling, and encodes directly into length-prefixed Opus frames.
func (p *OpenJTalkProvider) SynthesizeRaw(ctx context.Context, req SynthesisRequest) ([]byte, error) {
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
	return opusBlob, nil
}

// Close releases resources held by the underlying OpusEncoder if it implements io.Closer.
func (p *OpenJTalkProvider) Close() error {
	if p == nil {
		return nil
	}
	if cl, ok := p.encoder.(io.Closer); ok {
		return cl.Close()
	}
	return nil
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
