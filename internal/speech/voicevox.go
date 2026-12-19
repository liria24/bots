package speech

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/liria24/bots/internal/platform/store"
)

const (
	// DefaultTTSCacheMaxBytes caps /data/tts_cache.db at 128 MiB via LRU eviction.
	DefaultTTSCacheMaxBytes int64 = 128 * 1024 * 1024
	maxSynthesisWAVBytes    int64 = 16 * 1024 * 1024
)

var ErrUnsupportedStyle = errors.New("speech: speaker style ID is outside the 0.vvm whitelist (3, 1, 7, 5)")

// Synthesizer synthesizes short text chunks into length-prefixed Opus frame blobs.
type Synthesizer interface {
	Synthesize(ctx context.Context, text string, styleID int, speedScale float64, volumePercent int) (opusBlob []byte, cacheHit bool, err error)
}

// VoicevoxClient synthesizes speech via VOICEVOX Engine requesting 48 kHz stereo PCM directly,
// encodes in-process to Raw Opus frames via libopus, and caches results in tts_cache.db.
type VoicevoxClient struct {
	baseURL    string
	httpClient *http.Client
	wakeup     *WakeupGate
	encoder    OpusEncoder
	store      *store.Store
	maxCache   int64
	logger     *slog.Logger
	nowFn      func() time.Time
}

// VoicevoxOption customizes VoicevoxClient.
type VoicevoxOption func(*VoicevoxClient)

// WithOpusEncoder injects a custom OpusEncoder (useful for tests without CGO).
func WithOpusEncoder(enc OpusEncoder) VoicevoxOption {
	return func(c *VoicevoxClient) {
		if enc != nil {
			c.encoder = enc
		}
	}
}

// WithCacheLimit overrides the LRU cache byte ceiling in tts_cache.db.
func WithCacheLimit(maxBytes int64) VoicevoxOption {
	return func(c *VoicevoxClient) {
		if maxBytes > 0 {
			c.maxCache = maxBytes
		}
	}
}

// WithVoicevoxHTTPClient overrides the HTTP client shared with WakeupGate.
func WithVoicevoxHTTPClient(client *http.Client) VoicevoxOption {
	return func(c *VoicevoxClient) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// NewVoicevoxClient creates a VOICEVOX client backed by WakeupGate and tts_cache.db.
func NewVoicevoxClient(
	baseURL string,
	wakeup *WakeupGate,
	st *store.Store,
	logger *slog.Logger,
	opts ...VoicevoxOption,
) *VoicevoxClient {
	if logger == nil {
		logger = slog.Default()
	}
	client := NewVoicevoxHTTPClient()
	if wakeup != nil && wakeup.httpClient != nil {
		client = wakeup.httpClient
	}
	c := &VoicevoxClient{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient: client,
		wakeup:     wakeup,
		encoder:    NewOpusEncoder(),
		store:      st,
		maxCache:   DefaultTTSCacheMaxBytes,
		logger:     logger.With(slog.String("component", "speech-voicevox")),
		nowFn:      time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// CacheKey computes the deterministic SHA-256 cache key for a chunk synthesis request.
func CacheKey(text string, styleID int, speedScale float64, volumePercent int) (cacheKey string, textHash string) {
	volPct := NormalizeVolumePercent(volumePercent)
	th := sha256.Sum256([]byte(text))
	textHash = hex.EncodeToString(th[:])
	full := sha256.Sum256([]byte(fmt.Sprintf("v2|48k_stereo|%d|%.2f|vol%d|%s", styleID, speedScale, volPct, text)))
	cacheKey = hex.EncodeToString(full[:])
	return cacheKey, textHash
}

// Synthesize converts a single chunk (strictly <= 100 runes) into 4-byte length-prefixed Opus frames.
// Cache hits in tts_cache.db return immediately WITHOUT waking VOICEVOX.
func (c *VoicevoxClient) Synthesize(ctx context.Context, text string, styleID int, speedScale float64, volumePercent int) ([]byte, bool, error) {
	if _, ok := ValidateStyleID(styleID); !ok {
		return nil, false, fmt.Errorf("%w: got %d", ErrUnsupportedStyle, styleID)
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, false, errors.New("speech: empty synthesis text")
	}
	if utf8.RuneCountInString(trimmed) > HardMaxChunkRunes {
		return nil, false, fmt.Errorf("speech: chunk exceeds hard cap (%d runes)", HardMaxChunkRunes)
	}
	if speedScale < 0.5 || speedScale > 2.0 {
		speedScale = 1.0
	}
	volPct := NormalizeVolumePercent(volumePercent)

	cacheKey, textHash := CacheKey(trimmed, styleID, speedScale, volPct)
	now := c.nowFn().UTC()

	// Check tts_cache.db FIRST — cache hits play immediately without waking Serverless VOICEVOX.
	if c.store != nil {
		if hit, err := c.store.GetAudioCache(ctx, cacheKey, now); err == nil && hit != nil && len(hit.OpusBlob) > 0 {
			return hit.OpusBlob, true, nil
		}
	}

	if c.baseURL == "" {
		return nil, false, errors.New("speech: VOICEVOX_URL is not configured")
	}
	if c.wakeup != nil {
		if err := c.wakeup.EnsureAwake(ctx); err != nil {
			return nil, false, err
		}
	}

	queryJSON, err := c.audioQuery(ctx, trimmed, styleID, speedScale)
	if err != nil {
		if _, ok := err.(*retryableWakeupError); ok && c.wakeup != nil {
			c.wakeup.MarkPossiblySleeping()
			if wakeErr := c.wakeup.EnsureAwake(ctx); wakeErr != nil {
				return nil, false, wakeErr
			}
			queryJSON, err = c.audioQuery(ctx, trimmed, styleID, speedScale)
		}
		if err != nil {
			return nil, false, err
		}
	}
	wavBytes, err := c.synthesis(ctx, styleID, queryJSON)
	if err != nil {
		var rErr *retryableWakeupError
		if errors.As(err, &rErr) && c.wakeup != nil {
			c.wakeup.MarkPossiblySleeping()
			if wakeErr := c.wakeup.EnsureAwake(ctx); wakeErr != nil {
				return nil, false, wakeErr
			}
			wavBytes, err = c.synthesis(ctx, styleID, queryJSON)
		}
		if err != nil {
			return nil, false, err
		}
	}
	if c.wakeup != nil {
		c.wakeup.MarkAwake()
	}
	pcm, err := ParsePCM48kStereoWAV(wavBytes)
	if err != nil {
		return nil, false, fmt.Errorf("voicevox wav decode: %w", err)
	}
	pcm = ScalePCM16LE(pcm, EffectiveVolumeGain(volPct))
	opusBlob, err := c.encoder.EncodePCM48kStereo(pcm)
	if err != nil {
		return nil, false, fmt.Errorf("opus encode: %w", err)
	}

	if c.store != nil {
		if err := c.store.PutAudioCache(ctx, store.AudioCacheEntry{
			CacheKey:       cacheKey,
			StyleID:        styleID,
			SpeedScale:     speedScale,
			TextHash:       textHash,
			OpusBlob:       opusBlob,
			ByteSize:       int64(len(opusBlob)),
			LastAccessedAt: now,
			CreatedAt:      now,
		}, c.maxCache); err != nil {
			c.logger.Warn("failed to write tts_cache.db", slog.Any("err", err))
		}
	}
	return opusBlob, false, nil
}

func (c *VoicevoxClient) audioQuery(ctx context.Context, text string, styleID int, speedScale float64) ([]byte, error) {
	u, err := url.Parse(c.baseURL + "/audio_query")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("text", text)
	q.Set("speaker", strconv.Itoa(styleID))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		wrapped := fmt.Errorf("voicevox /audio_query: %w", err)
		if ctx.Err() == nil {
			return nil, &retryableWakeupError{err: wrapped}
		}
		return nil, wrapped
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		statusErr := fmt.Errorf("voicevox /audio_query HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		switch resp.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, &retryableWakeupError{err: statusErr}
		default:
			return nil, statusErr
		}
	}

	var payload map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("voicevox decode /audio_query: %w", err)
	}
	// Request 48 kHz stereo PCM directly from VOICEVOX so no ffmpeg or resampler is required.
	payload["outputSamplingRate"] = ExpectedSampleRate
	payload["outputStereo"] = true
	payload["speedScale"] = speedScale

	out, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("voicevox encode modified audio_query: %w", err)
	}
	return out, nil
}

type retryableWakeupError struct {
	err error
}

func (e *retryableWakeupError) Error() string {
	return e.err.Error()
}

func (e *retryableWakeupError) Unwrap() error {
	return e.err
}

func (c *VoicevoxClient) synthesis(ctx context.Context, styleID int, queryJSON []byte) ([]byte, error) {
	u, err := url.Parse(c.baseURL + "/synthesis")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("speaker", strconv.Itoa(styleID))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(queryJSON))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "audio/wav")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		wrapped := fmt.Errorf("voicevox /synthesis: %w", err)
		if ctx.Err() == nil {
			return nil, &retryableWakeupError{err: wrapped}
		}
		return nil, wrapped
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		statusErr := fmt.Errorf("voicevox /synthesis HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		switch resp.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, &retryableWakeupError{err: statusErr}
		default:
			return nil, statusErr
		}
	}

	wavBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxSynthesisWAVBytes+1))
	if err != nil {
		return nil, fmt.Errorf("voicevox read /synthesis wav: %w", err)
	}
	if int64(len(wavBytes)) > maxSynthesisWAVBytes {
		return nil, errors.New("voicevox /synthesis wav exceeded 16 MiB limit")
	}
	return wavBytes, nil
}
