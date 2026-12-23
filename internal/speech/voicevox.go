package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/liria24/bots/internal/platform/store"
	"golang.org/x/sync/singleflight"
)

const (
	maxSynthesisWAVBytes   int64 = 16 * 1024 * 1024
	maxSynthesisOpusBytes  int64 = 8 * 1024 * 1024
	defaultVoicevoxBitrate       = 24000
	defaultCatalogSyncTTL        = 6 * time.Hour

	// DefaultPrewarmCooldown suppresses duplicate prewarms for the same style_id.
	DefaultPrewarmCooldown = 30 * time.Second
)

// ErrPolicyUnsupported is returned when voicevox-go does not expose PUT /v1/pool/policy (e.g. v0.4.0).
var ErrPolicyUnsupported = errors.New("speech: voicevox server does not support /v1/pool/policy")

// PrewarmLease represents an in-flight cooldown reservation that can be rolled back on failure.
type PrewarmLease struct {
	StyleID    int
	acquiredAt time.Time
	prev       time.Time
	hadPrev    bool
	valid      bool
}

// PrewarmTracker tracks per-style recent prewarm/synthesis timestamps to suppress redundant requests.
type PrewarmTracker struct {
	cooldown time.Duration
	nowFn    func() time.Time

	mu           sync.Mutex
	lastActivity map[int]time.Time
}

// NewPrewarmTracker creates a PrewarmTracker with the given cooldown (defaults to 30s).
func NewPrewarmTracker(cooldown time.Duration, nowFn ...func() time.Time) *PrewarmTracker {
	if cooldown <= 0 {
		cooldown = DefaultPrewarmCooldown
	}
	clock := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		clock = nowFn[0]
	}
	return &PrewarmTracker{
		cooldown:     cooldown,
		nowFn:        clock,
		lastActivity: make(map[int]time.Time),
	}
}

// RecordActivity records that styleID was just synthesized or explicitly prewarmed.
func (t *PrewarmTracker) RecordActivity(styleID int) {
	if t == nil {
		return
	}
	now := t.nowFn()
	t.mu.Lock()
	t.lastActivity[styleID] = now
	t.mu.Unlock()
}

// TryAcquirePrewarm reserves a cooldown slot if styleID has not been warmed/synthesized within
// the cooldown window. Call Rollback(lease) if the subsequent HTTP prewarm fails.
func (t *PrewarmTracker) TryAcquirePrewarm(styleID int) (PrewarmLease, bool) {
	if t == nil {
		return PrewarmLease{}, true
	}
	now := t.nowFn()
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, hadPrev := t.lastActivity[styleID]
	if hadPrev && now.Sub(prev) < t.cooldown {
		return PrewarmLease{}, false
	}
	t.lastActivity[styleID] = now
	return PrewarmLease{
		StyleID:    styleID,
		acquiredAt: now,
		prev:       prev,
		hadPrev:    hadPrev,
		valid:      true,
	}, true
}

// Rollback releases a previously acquired cooldown slot if no newer activity superseded it.
func (t *PrewarmTracker) Rollback(lease PrewarmLease) {
	if t == nil || !lease.valid {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, ok := t.lastActivity[lease.StyleID]
	if !ok || !cur.Equal(lease.acquiredAt) {
		return
	}
	if lease.hadPrev {
		t.lastActivity[lease.StyleID] = lease.prev
	} else {
		delete(t.lastActivity, lease.StyleID)
	}
}

// Reset clears recorded style timestamps (called after /v1/unload).
func (t *PrewarmTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.lastActivity)
	t.mu.Unlock()
}

func drainAndCloseBody(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64*1024))
	_ = body.Close()
}

// VoicevoxClient communicates with liry24/voicevox-go via its 1-RTT POST /v1/tts Opus endpoint,
// dynamic GET /speakers catalog sync, and smart /v1/prewarm + /v1/unload lifecycle hooks.
type VoicevoxClient struct {
	baseURL      string
	apiKey       string
	httpClient   *http.Client
	supervisor   *VoicevoxSupervisor
	wakeup       *WakeupGate
	catalog      *SpeakerCatalog
	prewarm      *PrewarmTracker
	store        store.AudioCacheStore
	maxCache     int64
	catalogTTL   time.Duration
	logger       *slog.Logger
	nowFn        func() time.Time
	beforeLoad   func(ctx context.Context)
	onModelUsed  func(modelKey string)
	policyWarned atomic.Bool
	syncSF       singleflight.Group
	synthSem     chan struct{}

	activityMu   sync.Mutex
	inFlight     int
	lastActivity time.Time
}

// VoicevoxOption customizes VoicevoxClient.
type VoicevoxOption func(*VoicevoxClient)

// WithCacheLimit overrides the byte ceiling in tts_cache.db.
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

// WithVoicevoxAPIKey configures optional Bearer token authentication matching VV_API_KEY.
func WithVoicevoxAPIKey(apiKey string) VoicevoxOption {
	return func(c *VoicevoxClient) {
		c.apiKey = strings.TrimSpace(apiKey)
	}
}

// WithSpeakerCatalog attaches a dynamic SpeakerCatalog updated whenever voicevox-go wakes.
func WithSpeakerCatalog(cat *SpeakerCatalog) VoicevoxOption {
	return func(c *VoicevoxClient) {
		c.catalog = cat
	}
}

// WithPrewarmTracker attaches a PrewarmTracker updated on synthesis, prewarm, and unload.
func WithPrewarmTracker(tracker *PrewarmTracker) VoicevoxOption {
	return func(c *VoicevoxClient) {
		c.prewarm = tracker
	}
}

// WithVoicevoxSupervisor switches VoicevoxClient into embedded UNIX-domain-socket subprocess mode.
func WithVoicevoxSupervisor(sup *VoicevoxSupervisor) VoicevoxOption {
	return func(c *VoicevoxClient) {
		if sup != nil {
			c.supervisor = sup
			c.baseURL = "http://unix"
			c.httpClient = sup.HTTPClient()
		}
	}
}

// WithVoicevoxClock overrides the clock used by VoicevoxClient (primarily for tests).
func WithVoicevoxClock(now func() time.Time) VoicevoxOption {
	return func(c *VoicevoxClient) {
		if now != nil {
			c.nowFn = now
		}
	}
}

// WithVoicevoxBeforeLoad registers a hook called before waking or spawning voicevox-go
// (e.g. to unload an idle peer engine in single-engine mode).
func WithVoicevoxBeforeLoad(fn func(ctx context.Context)) VoicevoxOption {
	return func(c *VoicevoxClient) {
		c.beforeLoad = fn
	}
}

// WithVoicevoxOnModelUsed registers a callback notified with a model key (X-VV-Model-Id,
// speaker UUID, or style ID fallback) after each synthesis or prewarm.
func WithVoicevoxOnModelUsed(fn func(modelKey string)) VoicevoxOption {
	return func(c *VoicevoxClient) {
		c.onModelUsed = fn
	}
}

// WithVoicevoxMaxConcurrency bounds concurrent POST /v1/tts synthesis requests sent to voicevox-go
// so simultaneous ONNX vocoder peak RAM stays bounded and VVM slots remain evictable under multi-VC load.
func WithVoicevoxMaxConcurrency(maxConc int) VoicevoxOption {
	return func(c *VoicevoxClient) {
		if maxConc >= 1 && maxConc <= 8 {
			c.synthSem = make(chan struct{}, maxConc)
		}
	}
}

// NewVoicevoxClient creates a voicevox-go client backed by WakeupGate and tts_cache.db.
func NewVoicevoxClient(
	baseURL string,
	wakeup *WakeupGate,
	st store.AudioCacheStore,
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
		store:      st,
		maxCache:   DefaultTTSCacheMaxBytes,
		catalogTTL: defaultCatalogSyncTTL,
		logger:     logger.With(slog.String("component", "speech-voicevox")),
		nowFn:      time.Now,
		synthSem:   make(chan struct{}, DefaultVoicevoxMaxConcurrency),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Name returns ProviderVoicevox.
func (c *VoicevoxClient) Name() string {
	return ProviderVoicevox
}

// Synthesize is a convenience wrapper routing through tts_cache.db and VoicevoxClient.
func (c *VoicevoxClient) Synthesize(ctx context.Context, req SynthesisRequest) ([]byte, bool, error) {
	req.Provider = ProviderVoicevox
	r := NewRouter(c.store, c.logger, []RouterOption{
		WithRouterCacheLimit(c.maxCache),
		WithRouterClock(c.nowFn),
		WithSyncCacheWrites(),
	}, c)
	return r.Synthesize(ctx, req)
}

type v1TTSRequest struct {
	Text            string  `json:"text"`
	StyleID         int     `json:"style_id"`
	SpeedScale      float64 `json:"speed_scale"`
	PitchScale      float64 `json:"pitch_scale"`
	IntonationScale float64 `json:"intonation_scale"`
	VolumeScale     float64 `json:"volume_scale"`
	OutputFormat    string  `json:"output_format"`
	OpusBitrate     int     `json:"opus_bitrate"`
	Stream          bool    `json:"stream,omitempty"`
}

func (c *VoicevoxClient) beginActivity() func() {
	c.activityMu.Lock()
	c.inFlight++
	c.lastActivity = c.nowFn()
	c.activityMu.Unlock()
	return func() {
		c.activityMu.Lock()
		if c.inFlight > 0 {
			c.inFlight--
		}
		c.lastActivity = c.nowFn()
		c.activityMu.Unlock()
	}
}

// TryUnloadIfIdleFor unloads/stops voicevox-go only when awake/running, idle (no in-flight requests),
// and unused for at least minIdle. Returns true if an unload/stop was performed.
func (c *VoicevoxClient) TryUnloadIfIdleFor(ctx context.Context, minIdle time.Duration) bool {
	if c == nil || c.baseURL == "" {
		return false
	}
	if c.supervisor != nil && !c.supervisor.IsRunning() {
		return false
	}
	if c.supervisor == nil && (c.wakeup == nil || !c.wakeup.IsRecentlyAwake()) {
		return false
	}
	c.activityMu.Lock()
	if c.inFlight > 0 || (minIdle > 0 && !c.lastActivity.IsZero() && c.nowFn().Sub(c.lastActivity) < minIdle) {
		c.activityMu.Unlock()
		return false
	}
	c.activityMu.Unlock()

	if c.supervisor != nil {
		return c.supervisor.TryStopIfRunning(ctx)
	}
	if err := c.UnloadAll(ctx); err == nil {
		return true
	}
	return false
}

// ScheduleIdleStop implements IdleManagedProvider.
func (c *VoicevoxClient) ScheduleIdleStop(ctx context.Context) {
	if c == nil {
		return
	}
	if c.supervisor != nil {
		c.supervisor.ScheduleStop()
		return
	}
	if err := c.UnloadAll(ctx); err != nil {
		c.logger.Debug("voicevox /v1/unload failed on zero active sessions", slog.Any("err", err))
	}
}

// CancelIdleStop implements IdleManagedProvider.
func (c *VoicevoxClient) CancelIdleStop() {
	if c != nil && c.supervisor != nil {
		c.supervisor.CancelScheduledStop()
	}
}

// TryEvictIfIdleFor implements EvictableEngine without waking a sleeping engine.
func (c *VoicevoxClient) TryEvictIfIdleFor(ctx context.Context, minIdle time.Duration) bool {
	return c.TryUnloadIfIdleFor(ctx, minIdle)
}

var (
	_ IdleManagedProvider = (*VoicevoxClient)(nil)
	_ EvictableEngine     = (*VoicevoxClient)(nil)
)

// SynthesizeRaw sends a 1-RTT POST /v1/tts request to voicevox-go and returns 4-byte LE
// length-prefixed Opus frames ready for disgo voice.NewOpusReader.
func (c *VoicevoxClient) SynthesizeRaw(ctx context.Context, req SynthesisRequest) ([]byte, error) {
	norm := req
	norm.Provider = ProviderVoicevox
	norm = NormalizeRequest(norm)
	if norm.Text == "" {
		return nil, errors.New("speech: empty synthesis text")
	}
	if utf8.RuneCountInString(norm.Text) > HardMaxChunkRunes {
		return nil, fmt.Errorf("speech: chunk exceeds hard cap (%d runes)", HardMaxChunkRunes)
	}
	if norm.StyleID < 0 {
		return nil, fmt.Errorf("speech: invalid voicevox style_id %d", norm.StyleID)
	}
	if c.baseURL == "" {
		return nil, errors.New("speech: VOICEVOX_URL is not configured")
	}

	if c.beforeLoad != nil {
		c.beforeLoad(ctx)
	}
	endActivity := c.beginActivity()
	defer endActivity()

	if c.synthSem != nil {
		select {
		case c.synthSem <- struct{}{}:
			defer func() { <-c.synthSem }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	var gen uint64
	if c.supervisor != nil {
		var err error
		gen, err = c.supervisor.ensureRunningGen(ctx)
		if err != nil {
			return nil, err
		}
	} else if c.wakeup != nil {
		if err := c.wakeup.EnsureAwake(ctx); err != nil {
			return nil, err
		}
	}

	opusBlob, modelID, err := c.postV1TTS(ctx, norm)
	if err != nil {
		if c.supervisor != nil {
			if ctx.Err() == nil && isEmbeddedRetryable(err) {
				if recErr := c.supervisor.RecoverFromError(ctx, gen); recErr != nil {
					return nil, recErr
				}
				opusBlob, modelID, err = c.postV1TTS(ctx, norm)
			}
		} else if c.wakeup != nil && isRemoteRetryable(err) {
			c.wakeup.MarkPossiblySleeping()
			if wakeErr := c.wakeup.EnsureAwake(ctx); wakeErr != nil {
				return nil, wakeErr
			}
			opusBlob, modelID, err = c.postV1TTS(ctx, norm)
		}
		if err != nil {
			return nil, err
		}
	}

	if c.supervisor == nil && c.wakeup != nil {
		c.wakeup.MarkAwake()
	}
	if c.prewarm != nil {
		c.prewarm.RecordActivity(norm.StyleID)
	}
	c.notifyModelUsed(modelID, norm.StyleID)
	c.SyncCatalogIfNeeded()
	return opusBlob, nil
}

func (c *VoicevoxClient) notifyModelUsed(modelID string, styleID int) {
	if c.onModelUsed == nil {
		return
	}
	key := strings.TrimSpace(modelID)
	if key == "" && c.catalog != nil {
		if st, ok := c.catalog.Lookup(styleID); ok && st.SpeakerUUID != "" {
			key = st.SpeakerUUID
		}
	}
	if key == "" {
		key = fmt.Sprintf("style:%d", styleID)
	}
	c.onModelUsed(key)
}

func (c *VoicevoxClient) postV1TTS(ctx context.Context, norm SynthesisRequest) ([]byte, string, error) {
	payload := v1TTSRequest{
		Text:            norm.Text,
		StyleID:         norm.StyleID,
		SpeedScale:      norm.SpeedScale,
		PitchScale:      norm.PitchScale,
		IntonationScale: 1.0,
		VolumeScale:     EffectiveVolumeGain(norm.VolumePercent),
		OutputFormat:    "length_prefixed_opus",
		OpusBitrate:     defaultVoicevoxBitrate,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("voicevox marshal /v1/tts: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/tts", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-opus-le32, application/x-length-prefixed-opus, application/x-opus-framed")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", &voicevoxTransportError{op: "/v1/tts", err: err}
	}
	defer drainAndCloseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, "", &voicevoxHTTPError{
			op:     "/v1/tts",
			status: resp.StatusCode,
			body:   strings.TrimSpace(string(body)),
		}
	}

	raw, err := readBoundedOpusBody(resp.Body, resp.ContentLength, maxSynthesisOpusBytes)
	if err != nil {
		if !errors.Is(err, errOpusBodyTooLarge) {
			return nil, "", &voicevoxTransportError{op: "/v1/tts", err: err}
		}
		return nil, "", err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	modelID := resp.Header.Get("X-VV-Model-Id")
	if modelID == "" {
		modelID = resp.Trailer.Get("X-VV-Model-Id")
	}
	if sink := metricsSinkFromContext(ctx); sink != nil {
		populateVoicevoxMetrics(sink, resp.Header, resp.Trailer)
	}

	opusBlob, err := normalizeOpusResponse(resp.Header.Get("Content-Type"), raw)
	if err != nil {
		return nil, "", err
	}
	return opusBlob, modelID, nil
}

func headerOrTrailer(h, tr http.Header, key string) string {
	if v := h.Get(key); v != "" {
		return v
	}
	return tr.Get(key)
}

func parseHeaderInt64(h, tr http.Header, key string) int64 {
	raw := strings.TrimSpace(headerOrTrailer(h, tr, key))
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func populateVoicevoxMetrics(sink *SynthesisMetrics, h, tr http.Header) {
	sink.LoadMs = parseHeaderInt64(h, tr, "X-VV-Load-Ms")
	sink.QueryMs = parseHeaderInt64(h, tr, "X-VV-Query-Ms")
	sink.SynthMs = parseHeaderInt64(h, tr, "X-VV-Synth-Ms")
	sink.OpusMs = parseHeaderInt64(h, tr, "X-VV-Opus-Ms")
	sink.AudioMs = parseHeaderInt64(h, tr, "X-VV-Audio-Ms")
	if hit := strings.TrimSpace(headerOrTrailer(h, tr, "X-VV-Slot-Hit")); hit == "1" || hit == "0" {
		sink.SlotHit = hit == "1"
		sink.SlotHitKnown = true
	}
	sink.ModelID = strings.TrimSpace(headerOrTrailer(h, tr, "X-VV-Model-Id"))
}

const (
	opusBodyInitialCap = 64 * 1024
	opusBodyMaxPoolCap = 256 * 1024
)

var opusBodyBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, opusBodyInitialCap))
	},
}

var errOpusBodyTooLarge = errors.New("voicevox /v1/tts response exceeded 8 MiB limit")

func readBoundedOpusBody(body io.Reader, contentLength, maxBytes int64) ([]byte, error) {
	if contentLength > maxBytes {
		return nil, errOpusBodyTooLarge
	}
	if contentLength > 0 {
		buf := make([]byte, int(contentLength))
		if _, err := io.ReadFull(body, buf); err != nil {
			return nil, fmt.Errorf("voicevox read /v1/tts body: %w", err)
		}
		var extra [1]byte
		n, extraErr := body.Read(extra[:])
		if n == 0 && (extraErr == nil || errors.Is(extraErr, io.EOF)) {
			return buf, nil
		}
		if n > 0 {
			if int64(len(buf))+int64(n) > maxBytes {
				return nil, errOpusBodyTooLarge
			}
			buf = append(buf, extra[:n]...)
			if extraErr == nil {
				remMax := maxBytes - int64(len(buf))
				tail, err := io.ReadAll(io.LimitReader(body, remMax+1))
				if err != nil {
					return nil, fmt.Errorf("voicevox read /v1/tts body: %w", err)
				}
				if int64(len(tail)) > remMax {
					return nil, errOpusBodyTooLarge
				}
				buf = append(buf, tail...)
			}
		}
		if extraErr != nil && !errors.Is(extraErr, io.EOF) {
			return nil, fmt.Errorf("voicevox read /v1/tts body: %w", extraErr)
		}
		return buf, nil
	}

	buf := opusBodyBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	_, err := buf.ReadFrom(io.LimitReader(body, maxBytes+1))
	if err != nil {
		if buf.Cap() <= opusBodyMaxPoolCap {
			buf.Reset()
			opusBodyBufPool.Put(buf)
		}
		return nil, fmt.Errorf("voicevox read /v1/tts body: %w", err)
	}
	if int64(buf.Len()) > maxBytes {
		if buf.Cap() <= opusBodyMaxPoolCap {
			buf.Reset()
			opusBodyBufPool.Put(buf)
		}
		return nil, errOpusBodyTooLarge
	}
	out := bytes.Clone(buf.Bytes())
	if buf.Cap() <= opusBodyMaxPoolCap {
		buf.Reset()
		opusBodyBufPool.Put(buf)
	}
	return out, nil
}

func normalizeOpusResponse(contentType string, raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("voicevox /v1/tts returned empty opus stream")
	}
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "application/x-opus-framed") {
		return transcodeBE16OpusToLE32(raw)
	}
	if err := validateLE32OpusStream(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func transcodeBE16OpusToLE32(raw []byte) ([]byte, error) {
	var out bytes.Buffer
	out.Grow(len(raw) + max(64, len(raw)/16))
	var hdr [4]byte

	offset := 0
	frames := 0
	for offset < len(raw) {
		if offset+2 > len(raw) {
			return nil, errors.New("opus-framed: truncated 2-byte length prefix")
		}
		pktLen := int(binary.BigEndian.Uint16(raw[offset : offset+2]))
		offset += 2
		if pktLen <= 0 || pktLen > maxOpusPacketBytes {
			return nil, fmt.Errorf("opus-framed: invalid packet length %d", pktLen)
		}
		if offset+pktLen > len(raw) {
			return nil, errors.New("opus-framed: truncated packet payload")
		}
		binary.LittleEndian.PutUint32(hdr[:], uint32(pktLen))
		out.Write(hdr[:])
		out.Write(raw[offset : offset+pktLen])
		offset += pktLen
		frames++
	}
	if frames == 0 {
		return nil, errors.New("opus-framed: stream contains no frames")
	}
	return out.Bytes(), nil
}

func validateLE32OpusStream(raw []byte) error {
	offset := 0
	frames := 0
	for offset < len(raw) {
		if offset+4 > len(raw) {
			return errors.New("length-prefixed-opus: truncated 4-byte length prefix")
		}
		pktLen := int(binary.LittleEndian.Uint32(raw[offset : offset+4]))
		offset += 4
		if pktLen <= 0 || pktLen > maxOpusPacketBytes {
			return fmt.Errorf("length-prefixed-opus: invalid packet length %d", pktLen)
		}
		if offset+pktLen > len(raw) {
			return errors.New("length-prefixed-opus: truncated packet payload")
		}
		offset += pktLen
		frames++
	}
	if frames == 0 {
		return errors.New("length-prefixed-opus: stream contains no frames")
	}
	return nil
}

type prewarmRequest struct {
	StyleIDs  []int `json:"style_ids"`
	Unclaimed bool  `json:"unclaimed"`
}

type prewarmResponseBody struct {
	Results []struct {
		ModelID string `json:"model_id"`
	} `json:"results"`
}

// Prewarm requests voicevox-go to preload styleIDs ahead of synthesis.
func (c *VoicevoxClient) Prewarm(ctx context.Context, styleIDs []int, unclaimed bool) error {
	if len(styleIDs) == 0 {
		return nil
	}
	if c.baseURL == "" {
		return errors.New("speech: VOICEVOX_URL is not configured")
	}

	if c.beforeLoad != nil {
		c.beforeLoad(ctx)
	}
	endActivity := c.beginActivity()
	defer endActivity()

	var gen uint64
	if c.supervisor != nil {
		var err error
		gen, err = c.supervisor.ensureRunningGen(ctx)
		if err != nil {
			return err
		}
	} else if c.wakeup != nil {
		if err := c.wakeup.EnsureAwake(ctx); err != nil {
			return err
		}
	}

	modelIDs, err := c.postPrewarm(ctx, styleIDs, unclaimed)
	if err != nil {
		if c.supervisor != nil {
			if ctx.Err() == nil && isEmbeddedRetryable(err) {
				if recErr := c.supervisor.RecoverFromError(ctx, gen); recErr != nil {
					return recErr
				}
				modelIDs, err = c.postPrewarm(ctx, styleIDs, unclaimed)
			}
		} else if c.wakeup != nil && isRemoteRetryable(err) {
			c.wakeup.MarkPossiblySleeping()
			if wakeErr := c.wakeup.EnsureAwake(ctx); wakeErr != nil {
				return wakeErr
			}
			modelIDs, err = c.postPrewarm(ctx, styleIDs, unclaimed)
		}
		if err != nil {
			return err
		}
	}

	if c.supervisor == nil && c.wakeup != nil {
		c.wakeup.MarkAwake()
	}
	if c.prewarm != nil {
		for _, id := range styleIDs {
			c.prewarm.RecordActivity(id)
		}
	}
	if len(modelIDs) > 0 {
		for _, mid := range modelIDs {
			c.notifyModelUsed(mid, 0)
		}
	} else {
		for _, id := range styleIDs {
			c.notifyModelUsed("", id)
		}
	}
	c.SyncCatalogIfNeeded()
	return nil
}

func (c *VoicevoxClient) postPrewarm(ctx context.Context, styleIDs []int, unclaimed bool) ([]string, error) {
	bodyBytes, err := json.Marshal(prewarmRequest{
		StyleIDs:  styleIDs,
		Unclaimed: unclaimed,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/prewarm", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &voicevoxTransportError{op: "/v1/prewarm", err: err}
	}
	defer drainAndCloseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, &voicevoxHTTPError{
			op:     "/v1/prewarm",
			status: resp.StatusCode,
			body:   strings.TrimSpace(string(body)),
		}
	}

	var parsed prewarmResponseBody
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&parsed); err != nil {
		return nil, nil
	}
	var modelIDs []string
	seen := make(map[string]struct{}, len(parsed.Results))
	for _, r := range parsed.Results {
		mid := strings.TrimSpace(r.ModelID)
		if mid == "" {
			continue
		}
		if _, dup := seen[mid]; dup {
			continue
		}
		seen[mid] = struct{}{}
		modelIDs = append(modelIDs, mid)
	}
	return modelIDs, nil
}

type unloadRequest struct {
	All bool `json:"all"`
}

// UnloadAll sends POST /v1/unload {"all": true} ONLY if voicevox-go is currently running
// (embedded mode) or was recently awake (remote Serverless mode).
func (c *VoicevoxClient) UnloadAll(ctx context.Context) error {
	if c.baseURL == "" {
		return nil
	}
	if c.supervisor != nil {
		if !c.supervisor.IsRunning() {
			return nil
		}
	} else if c.wakeup != nil && !c.wakeup.IsRecentlyAwake() {
		return nil
	}

	bodyBytes, err := json.Marshal(unloadRequest{All: true})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/unload", bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("voicevox /v1/unload: %w", err)
	}
	defer drainAndCloseBody(resp.Body)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("voicevox /v1/unload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if c.prewarm != nil {
		c.prewarm.Reset()
	}
	return nil
}

// UpdatePoolPolicy pushes a dynamic residency policy to PUT /v1/pool/policy ONLY when
// voicevox-go is already running (embedded) or recently awake (remote). Never wakes a sleeping server.
func (c *VoicevoxClient) UpdatePoolPolicy(ctx context.Context, policy VoicevoxPoolPolicy) error {
	if c == nil || c.baseURL == "" {
		return nil
	}
	if c.supervisor != nil {
		if !c.supervisor.IsRunning() {
			return nil
		}
	} else if c.wakeup != nil && !c.wakeup.IsRecentlyAwake() {
		return nil
	}

	bodyBytes, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("voicevox marshal /v1/pool/policy: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+"/v1/pool/policy", bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("voicevox PUT /v1/pool/policy: %w", err)
	}
	defer drainAndCloseBody(resp.Body)

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		if c.policyWarned.CompareAndSwap(false, true) {
			c.logger.Debug("voicevox server does not support PUT /v1/pool/policy; ignoring dynamically", slog.Int("status", resp.StatusCode))
		}
		return ErrPolicyUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("voicevox PUT /v1/pool/policy HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

type apiSpeakerStyle struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type apiSpeaker struct {
	Name        string            `json:"name"`
	SpeakerUUID string            `json:"speaker_uuid"`
	Styles      []apiSpeakerStyle `json:"styles"`
}

func isTalkStyleType(styleType string) bool {
	return styleType == "" ||
		strings.EqualFold(styleType, "talk") ||
		strings.EqualFold(styleType, "streaming_talk")
}

// FetchSpeakers fetches available talk styles (including "streaming_talk" from VOICEVOX 0.17.x)
// from GET /speakers, falling back to GET /v1/speakers on 404.
func (c *VoicevoxClient) FetchSpeakers(ctx context.Context) ([]Style, error) {
	if c.baseURL == "" {
		return nil, errors.New("speech: VOICEVOX_URL is not configured")
	}

	styles, status, err := c.fetchSpeakersPath(ctx, "/speakers")
	if status == http.StatusNotFound {
		styles, _, err = c.fetchSpeakersPath(ctx, "/v1/speakers")
	}
	if err != nil {
		return nil, err
	}
	return styles, nil
}

func (c *VoicevoxClient) fetchSpeakersPath(ctx context.Context, path string) ([]Style, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, 0, err
	}
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("voicevox GET %s: %w", path, err)
	}
	defer drainAndCloseBody(resp.Body)

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, resp.StatusCode, fmt.Errorf("voicevox GET %s HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	styles, err := parseAPISpeakers(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("voicevox decode %s: %w", path, err)
	}
	return styles, resp.StatusCode, nil
}

func parseAPISpeakers(r io.Reader) ([]Style, error) {
	var speakers []apiSpeaker
	if err := json.NewDecoder(r).Decode(&speakers); err != nil {
		return nil, err
	}

	var styles []Style
	for _, sp := range speakers {
		for _, st := range sp.Styles {
			if !isTalkStyleType(st.Type) {
				continue
			}
			styles = append(styles, Style{
				ID:          st.ID,
				SpeakerName: sp.Name,
				StyleName:   st.Name,
				SpeakerUUID: sp.SpeakerUUID,
			})
		}
	}
	return styles, nil
}

// SyncCatalog fetches speakers from voicevox-go and updates the attached SpeakerCatalog + SQLite.
func (c *VoicevoxClient) SyncCatalog(ctx context.Context) error {
	if c.catalog == nil {
		return nil
	}
	styles, err := c.FetchSpeakers(ctx)
	if err != nil {
		return err
	}
	return c.catalog.UpdateFromSpeakers(ctx, styles)
}

// SyncCatalogIfNeeded triggers a non-blocking singleflight background speaker catalog refresh
// only when the catalog is missing/stale and voicevox-go is already known to be awake.
func (c *VoicevoxClient) SyncCatalogIfNeeded() {
	if c.catalog == nil || !c.catalog.NeedsSync(c.nowFn(), c.catalogTTL) {
		return
	}
	if c.supervisor != nil && !c.supervisor.IsRunning() {
		return
	}
	go func() {
		_, _, _ = c.syncSF.Do("sync-speakers", func() (any, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := c.SyncCatalog(ctx); err != nil {
				c.logger.Debug("background speaker catalog sync failed", slog.Any("err", err))
				return nil, err
			}
			c.logger.Info("synced dynamic voicevox speaker catalog", slog.Int("styles", len(c.catalog.All())))
			return nil, nil
		})
	}()
}

func (c *VoicevoxClient) applyAuth(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
}

type voicevoxTransportError struct {
	op  string
	err error
}

func (e *voicevoxTransportError) Error() string {
	return fmt.Sprintf("voicevox %s: %v", e.op, e.err)
}

func (e *voicevoxTransportError) Unwrap() error {
	return e.err
}

type voicevoxHTTPError struct {
	op     string
	status int
	body   string
}

func (e *voicevoxHTTPError) Error() string {
	return fmt.Sprintf("voicevox %s HTTP %d: %s", e.op, e.status, e.body)
}

func isEmbeddedRetryable(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *voicevoxHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.status == http.StatusServiceUnavailable && strings.Contains(httpErr.body, "worker_draining")
	}
	var trErr *voicevoxTransportError
	if errors.As(err, &trErr) {
		return errors.Is(trErr.err, io.EOF) ||
			errors.Is(trErr.err, io.ErrUnexpectedEOF) ||
			isSocketRetryableErrno(trErr.err)
	}
	return false
}

func isRemoteRetryable(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *voicevoxHTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.status {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	var trErr *voicevoxTransportError
	return errors.As(err, &trErr)
}
