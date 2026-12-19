package speech

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// MaxGuildQueueSize bounds per-guild pending messages during Serverless cold start.
	MaxGuildQueueSize = 32

	defaultWakeupInitialDelay = 250 * time.Millisecond
	defaultWakeupMaxDelay     = 2 * time.Second
	defaultWakeupTimeout      = 35 * time.Second
	defaultIdleConnTimeout    = 15 * time.Second
	defaultWakeupAwakeTTL     = 5 * time.Minute
)

var (
	ErrGuildQueueFull = errors.New("speech: guild utterance queue full (32)")
)

// NewVoicevoxHTTPClient builds an HTTP client configured specifically for Railway Serverless
// sleep protection: IdleConnTimeout=15s closes sockets promptly when idle, and DialContext
// fails fast (2s) so WireGuard cold-start `connection refused` errors retry cleanly.
func NewVoicevoxHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   2 * time.Second,
		KeepAlive: 15 * time.Second,
	}
	tr := &http.Transport{
		DialContext:         dialer.DialContext,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     defaultIdleConnTimeout,
	}
	return &http.Client{
		Timeout:   25 * time.Second,
		Transport: tr,
	}
}

type wakeupFlight struct {
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	done    chan struct{}
	err     error
}

// WakeupGate handles Railway Serverless VOICEVOX cold-start waking via GET /version
// with exponential backoff absorbing initial WireGuard TCP `connection refused` responses.
// Periodic background health checks are deliberately NEVER executed so VOICEVOX can sleep.
type WakeupGate struct {
	baseURL      string
	httpClient   *http.Client
	initialDelay time.Duration
	maxDelay     time.Duration
	maxWait      time.Duration
	awakeTTL     time.Duration
	nowFn        func() time.Time
	awakeMu      sync.Mutex
	lastSuccess  time.Time
	logger       *slog.Logger

	flightMu sync.Mutex
	flight   *wakeupFlight
}

// WakeupOption configures WakeupGate.
type WakeupOption func(*WakeupGate)

// WithWakeupBackoff overrides cold-start backoff timings (primarily for tests).
func WithWakeupBackoff(initial, maxDelay, maxWait time.Duration) WakeupOption {
	return func(w *WakeupGate) {
		if initial > 0 {
			w.initialDelay = initial
		}
		if maxDelay > 0 {
			w.maxDelay = maxDelay
		}
		if maxWait > 0 {
			w.maxWait = maxWait
		}
	}
}

// WithWakeupHTTPClient overrides the HTTP client used by WakeupGate.
func WithWakeupHTTPClient(client *http.Client) WakeupOption {
	return func(w *WakeupGate) {
		if client != nil {
			w.httpClient = client
		}
	}
}

// WithWakeupAwakeTTL overrides how long VOICEVOX is assumed awake after a successful request,
// skipping redundant GET /version probes during active conversations. Non-positive disables caching.
func WithWakeupAwakeTTL(d time.Duration) WakeupOption {
	return func(w *WakeupGate) {
		w.awakeTTL = d
	}
}

// WithWakeupClock overrides the clock used for awake-TTL tracking (primarily for tests).
func WithWakeupClock(now func() time.Time) WakeupOption {
	return func(w *WakeupGate) {
		if now != nil {
			w.nowFn = now
		}
	}
}

// NewWakeupGate creates a cold-start WakeupGate for VOICEVOX.
func NewWakeupGate(baseURL string, logger *slog.Logger, opts ...WakeupOption) *WakeupGate {
	if logger == nil {
		logger = slog.Default()
	}
	w := &WakeupGate{
		baseURL:      strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient:   NewVoicevoxHTTPClient(),
		initialDelay: defaultWakeupInitialDelay,
		maxDelay:     defaultWakeupMaxDelay,
		maxWait:      defaultWakeupTimeout,
		awakeTTL:     defaultWakeupAwakeTTL,
		nowFn:        time.Now,
		logger:       logger.With(slog.String("component", "speech-wakeup")),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
}

// MarkAwake records that VOICEVOX responded successfully just now.
func (w *WakeupGate) MarkAwake() {
	now := w.now()
	w.awakeMu.Lock()
	w.lastSuccess = now
	w.awakeMu.Unlock()
}

// MarkPossiblySleeping clears the cached awake timestamp so the next EnsureAwake probes GET /version.
func (w *WakeupGate) MarkPossiblySleeping() {
	w.awakeMu.Lock()
	w.lastSuccess = time.Time{}
	w.awakeMu.Unlock()
}

// IsRecentlyAwake reports whether VOICEVOX responded within awakeTTL.
func (w *WakeupGate) IsRecentlyAwake() bool {
	if w.awakeTTL <= 0 {
		return false
	}
	now := w.now()
	w.awakeMu.Lock()
	last := w.lastSuccess
	w.awakeMu.Unlock()
	if last.IsZero() {
		return false
	}
	return now.Sub(last) < w.awakeTTL
}

func (w *WakeupGate) now() time.Time {
	if w.nowFn != nil {
		return w.nowFn()
	}
	return time.Now()
}

// EnsureAwake probes GET /version with exponential backoff until VOICEVOX responds HTTP 200
// or maxWait / all waiting callers cancel. Concurrent callers share a single reference-counted
// probe flight: cancelling one caller never aborts others, and once the last waiter leaves,
// the shared probe context is cancelled immediately so VOICEVOX can begin idling.
func (w *WakeupGate) EnsureAwake(ctx context.Context) error {
	if w.baseURL == "" {
		return errors.New("speech: VOICEVOX_URL is not configured")
	}
	if w.IsRecentlyAwake() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	w.flightMu.Lock()
	if w.IsRecentlyAwake() {
		w.flightMu.Unlock()
		return nil
	}
	f := w.flight
	if f == nil {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), w.maxWait)
		f = &wakeupFlight{
			ctx:     probeCtx,
			cancel:  probeCancel,
			waiters: 1,
			done:    make(chan struct{}),
		}
		w.flight = f
		go w.runWakeupFlight(f)
	} else {
		f.waiters++
	}
	w.flightMu.Unlock()

	select {
	case <-f.done:
		w.releaseWaiter(f)
		return f.err
	case <-ctx.Done():
		w.releaseWaiter(f)
		return ctx.Err()
	}
}

func (w *WakeupGate) releaseWaiter(f *wakeupFlight) {
	var cancel context.CancelFunc
	w.flightMu.Lock()
	f.waiters--
	if f.waiters == 0 && w.flight == f {
		w.flight = nil
		cancel = f.cancel
	}
	w.flightMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (w *WakeupGate) runWakeupFlight(f *wakeupFlight) {
	defer f.cancel()
	f.err = w.probeLoop(f.ctx)

	w.flightMu.Lock()
	if w.flight == f {
		w.flight = nil
	}
	w.flightMu.Unlock()

	close(f.done)
}

func (w *WakeupGate) probeLoop(probeCtx context.Context) error {
	delay := w.initialDelay
	attempts := 0
	var lastErr error

	for {
		attempts++
		if err := w.probeVersion(probeCtx); err == nil {
			w.MarkAwake()
			if attempts > 1 {
				w.logger.Info("voicevox container awake", slog.Int("attempts", attempts))
			}
			return nil
		} else {
			lastErr = err
		}

		if probeCtx.Err() != nil {
			return fmt.Errorf("voicevox wakeup timed out after %d attempt(s): %w (last: %v)", attempts, probeCtx.Err(), lastErr)
		}

		timer := time.NewTimer(delay)
		select {
		case <-probeCtx.Done():
			timer.Stop()
			return fmt.Errorf("voicevox wakeup timed out after %d attempt(s): %w (last: %v)", attempts, probeCtx.Err(), lastErr)
		case <-timer.C:
		}

		delay *= 2
		if delay > w.maxDelay {
			delay = w.maxDelay
		}
	}
}

func (w *WakeupGate) probeVersion(ctx context.Context) error {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, w.baseURL+"/version", nil)
	if err != nil {
		return err
	}
	resp, err := w.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

// UtteranceTask represents a queued TTS message (one or more prosody chunks) for synthesis/playback.
type UtteranceTask struct {
	Text          string
	Chunks        []string
	StyleID       int
	SpeedScale    float64
	VolumePercent int
}

// GuildQueue is a per-guild bounded FIFO queue (capacity 32) that buffers incoming chat utterances
// while Serverless VOICEVOX is waking up or prior audio is playing.
type GuildQueue struct {
	mu       sync.Mutex
	capacity int
	items    []UtteranceTask
	signalCh chan struct{}
}

// NewGuildQueue initializes a GuildQueue with capacity (default 32).
func NewGuildQueue(capacity int) *GuildQueue {
	if capacity <= 0 {
		capacity = MaxGuildQueueSize
	}
	return &GuildQueue{
		capacity: capacity,
		items:    make([]UtteranceTask, 0, capacity),
		signalCh: make(chan struct{}, 1),
	}
}

// Push appends task if below capacity; returns ErrGuildQueueFull when full.
func (q *GuildQueue) Push(task UtteranceTask) error {
	q.mu.Lock()
	if len(q.items) >= q.capacity {
		q.mu.Unlock()
		return ErrGuildQueueFull
	}
	q.items = append(q.items, task)
	q.mu.Unlock()

	select {
	case q.signalCh <- struct{}{}:
	default:
	}
	return nil
}

// Pop removes and returns the oldest queued item, or (UtteranceTask{}, false) if empty.
func (q *GuildQueue) Pop() (UtteranceTask, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return UtteranceTask{}, false
	}
	item := q.items[0]
	// Shift and clear trailing slot to allow GC.
	copy(q.items, q.items[1:])
	q.items[len(q.items)-1] = UtteranceTask{}
	q.items = q.items[:len(q.items)-1]
	return item, true
}

// Clear drops all queued items (used on /skip or VC disconnect).
func (q *GuildQueue) Clear() {
	q.mu.Lock()
	clear(q.items)
	q.items = q.items[:0]
	q.mu.Unlock()
}

// Len returns the number of currently buffered items.
func (q *GuildQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Wait blocks until an item is available or ctx is cancelled.
func (q *GuildQueue) Wait(ctx context.Context) (UtteranceTask, bool) {
	for {
		if item, ok := q.Pop(); ok {
			return item, true
		}
		select {
		case <-ctx.Done():
			return UtteranceTask{}, false
		case <-q.signalCh:
		}
	}
}
