package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	defaultDicDir     = "/var/lib/mecab/dic/open-jtalk/naist-jdic"
	defaultVoiceDir   = "/usr/share/hts-voice"
	defaultSocketMode = os.FileMode(0o600)
	defaultIdleTTL    = 45 * time.Second
	defaultLRUVoices  = 2

	maxRequestBodyBytes = 8 * 1024
	maxTextRunes        = 100
	maxTextBytes        = 1024

	minSpeedScale = 0.50
	maxSpeedScale = 2.00
	minPitchScale = -12.0
	maxPitchScale = 12.0
	minAlphaScale = 0.40
	maxAlphaScale = 0.70
	minVolumeGain = 0.0
	maxVolumeGain = 2.0
)

type synthEngine interface {
	SynthesizeStream(
		voicePath string,
		text string,
		speed float64,
		pitch float64,
		alpha *float64,
		gain float64,
		startResponse func(),
		writeChunk func([]byte) error,
	) error
	UnloadVoices()
	Close() error
}

type workerConfig struct {
	SocketPath string
	SocketMode os.FileMode
	DicDir     string
	VoiceDir   string
	IdleTTL    time.Duration
	WatchStdin bool
	LRUVoices  int
	LogLevel   slog.Level
}

func loadWorkerConfig() (workerConfig, error) {
	sockPath := strings.TrimSpace(os.Getenv("OJT_UNIX_SOCKET"))
	if sockPath == "" {
		return workerConfig{}, errors.New("OJT_UNIX_SOCKET is required")
	}

	sockMode := defaultSocketMode
	if raw := strings.TrimSpace(os.Getenv("OJT_UNIX_SOCKET_MODE")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 8, 32)
		if err != nil {
			return workerConfig{}, fmt.Errorf("invalid OJT_UNIX_SOCKET_MODE %q: %w", raw, err)
		}
		sockMode = os.FileMode(parsed) & os.ModePerm
	}

	idleTTL := defaultIdleTTL
	if raw := strings.TrimSpace(os.Getenv("OJT_IDLE_EXIT_TTL")); raw != "" {
		var d time.Duration
		if secs, err := strconv.Atoi(raw); err == nil {
			d = time.Duration(secs) * time.Second
		} else {
			d, err = time.ParseDuration(raw)
			if err != nil {
				return workerConfig{}, fmt.Errorf("invalid OJT_IDLE_EXIT_TTL %q: %w", raw, err)
			}
		}
		if d <= 0 {
			return workerConfig{}, fmt.Errorf("invalid OJT_IDLE_EXIT_TTL %q: must be positive", raw)
		}
		idleTTL = d
	}

	lruVoices := defaultLRUVoices
	if raw := strings.TrimSpace(os.Getenv("OJT_LRU_VOICES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return workerConfig{}, fmt.Errorf("invalid OJT_LRU_VOICES %q: %w", raw, err)
		}
		if n < 1 {
			n = 1
		}
		if n > 2 {
			n = 2
		}
		lruVoices = n
	}

	watchStdin := false
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OJT_WATCH_STDIN"))) {
	case "1", "true", "yes", "on":
		watchStdin = true
	}

	lvl := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OJT_LOG_LEVEL"))) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}

	dicDir := strings.TrimSpace(os.Getenv("OJT_DIC_DIR"))
	if dicDir == "" {
		dicDir = defaultDicDir
	}
	voiceDir := strings.TrimSpace(os.Getenv("OJT_VOICE_DIR"))
	if voiceDir == "" {
		voiceDir = defaultVoiceDir
	}

	return workerConfig{
		SocketPath: sockPath,
		SocketMode: sockMode,
		DicDir:     dicDir,
		VoiceDir:   voiceDir,
		IdleTTL:    idleTTL,
		WatchStdin: watchStdin,
		LRUVoices:  lruVoices,
		LogLevel:   lvl,
	}, nil
}

type ttsRequest struct {
	Text         string   `json:"text"`
	VoiceRelPath string   `json:"voice_rel_path"`
	SpeedScale   float64  `json:"speed_scale"`
	PitchScale   float64  `json:"pitch_scale"`
	AlphaScale   *float64 `json:"alpha_scale,omitempty"`
	VolumeGain   float64  `json:"volume_gain"`
}

type unloadRequest struct {
	All          bool `json:"all"`
	ExitWhenIdle bool `json:"exit_when_idle"`
}

type workerServer struct {
	voiceDir    string
	voiceDirAbs string
	engine      synthEngine
	idleTTL     time.Duration
	logger      *slog.Logger
	nowFn       func() time.Time
	triggerExit func()

	draining     atomic.Bool
	inFlightMu   sync.Mutex
	inFlight     int
	lastActivity time.Time
}

func newWorkerServer(voiceDir string, engine synthEngine, idleTTL time.Duration, logger *slog.Logger, triggerExit func()) (*workerServer, error) {
	if logger == nil {
		logger = slog.Default()
	}
	absDir, err := filepath.Abs(voiceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve voice dir: %w", err)
	}
	if realDir, err := filepath.EvalSymlinks(absDir); err == nil {
		absDir = realDir
	}
	if triggerExit == nil {
		triggerExit = func() {}
	}
	return &workerServer{
		voiceDir:     voiceDir,
		voiceDirAbs:  absDir,
		engine:       engine,
		idleTTL:      idleTTL,
		logger:       logger,
		nowFn:        time.Now,
		triggerExit:  triggerExit,
		lastActivity: time.Now(),
	}, nil
}

func (s *workerServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /v1/tts", s.handleTTS)
	mux.HandleFunc("POST /v1/unload", s.handleUnload)
	return mux
}

func (s *workerServer) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.draining.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"worker_draining"}`))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *workerServer) handleTTS(w http.ResponseWriter, r *http.Request) {
	if s.draining.Load() {
		w.Header().Set("Connection", "close")
		writeJSONError(w, http.StatusServiceUnavailable, "worker_draining", "worker is draining")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	if len(body) > maxRequestBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8 KiB limit")
		return
	}

	var req ttsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "invalid JSON payload")
		return
	}

	text := normalizeInputText(req.Text)
	if text == "" {
		writeJSONError(w, http.StatusBadRequest, "empty_text", "text must not be empty")
		return
	}
	if utf8.RuneCountInString(text) > maxTextRunes || len(text) > maxTextBytes {
		writeJSONError(w, http.StatusBadRequest, "text_too_long", "text exceeds length limit")
		return
	}

	voicePath, err := resolveVoicePath(s.voiceDirAbs, req.VoiceRelPath)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_voice", err.Error())
		return
	}

	speed := clampFloat(req.SpeedScale, minSpeedScale, maxSpeedScale, 1.0)
	pitch := clampFloat(req.PitchScale, minPitchScale, maxPitchScale, 0.0)
	gain := clampFloat(req.VolumeGain, minVolumeGain, maxVolumeGain, 0.40)
	var alpha *float64
	if req.AlphaScale != nil {
		a := clampFloat(*req.AlphaScale, minAlphaScale, maxAlphaScale, 0.55)
		alpha = &a
	}

	s.inFlightMu.Lock()
	if s.draining.Load() {
		s.inFlightMu.Unlock()
		w.Header().Set("Connection", "close")
		writeJSONError(w, http.StatusServiceUnavailable, "worker_draining", "worker is draining")
		return
	}
	s.inFlight++
	s.lastActivity = s.nowFn()
	s.inFlightMu.Unlock()
	defer func() {
		s.inFlightMu.Lock()
		if s.inFlight > 0 {
			s.inFlight--
		}
		s.lastActivity = s.nowFn()
		s.inFlightMu.Unlock()
	}()

	flusher, _ := w.(http.Flusher)
	started := false
	err = s.engine.SynthesizeStream(
		voicePath,
		text,
		speed,
		pitch,
		alpha,
		gain,
		func() {
			started = true
			w.Header().Set("Content-Type", "application/x-length-prefixed-opus")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		},
		func(chunk []byte) error {
			if _, wErr := w.Write(chunk); wErr != nil {
				return wErr
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		},
	)
	if err != nil {
		if !started {
			s.logger.Error("ojt-worker synthesis failed", slog.Any("err", err))
			writeJSONError(w, http.StatusInternalServerError, "synthesis_failed", "speech synthesis failed")
		} else {
			s.logger.Warn("ojt-worker streaming interrupted", slog.Any("err", err))
		}
	}
}

func (s *workerServer) handleUnload(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	if len(body) > maxRequestBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8 KiB limit")
		return
	}
	var req unloadRequest
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_json", "invalid JSON payload")
			return
		}
	}

	if req.All {
		s.engine.UnloadVoices()
	}

	if req.ExitWhenIdle {
		s.inFlightMu.Lock()
		s.draining.Store(true)
		s.inFlightMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"exiting":true}`))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		go s.triggerExit()
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"exiting":false}`))
}

func (s *workerServer) shouldIdleExit() bool {
	if s.idleTTL <= 0 {
		return false
	}
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if s.inFlight > 0 {
		return false
	}
	return s.nowFn().Sub(s.lastActivity) >= s.idleTTL
}

func resolveVoicePath(voiceDirAbs, relPath string) (string, error) {
	rel := strings.TrimSpace(relPath)
	if rel == "" || strings.ContainsRune(rel, '\x00') {
		return "", errors.New("voice_rel_path must not be empty")
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return "", errors.New("voice_rel_path must be relative")
	}
	for _, part := range strings.Split(strings.ReplaceAll(rel, `\`, "/"), "/") {
		if part == ".." {
			return "", errors.New("voice_rel_path must not contain '..'")
		}
	}
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if !strings.EqualFold(filepath.Ext(cleaned), ".htsvoice") {
		return "", errors.New("voice_rel_path must end with .htsvoice")
	}
	candidate := filepath.Join(voiceDirAbs, cleaned)
	relCheck, err := filepath.Rel(voiceDirAbs, candidate)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", errors.New("voice_rel_path escapes voice directory")
	}
	fi, err := os.Stat(candidate)
	if err != nil || !fi.Mode().IsRegular() {
		return "", errors.New("voice file not found or not a regular file")
	}
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", errors.New("voice file could not be resolved")
	}
	relReal, err := filepath.Rel(voiceDirAbs, realCandidate)
	if err != nil || relReal == "." || relReal == ".." || strings.HasPrefix(relReal, ".."+string(filepath.Separator)) {
		return "", errors.New("voice symlink escapes voice directory")
	}
	return realCandidate, nil
}

func normalizeInputText(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.Join(strings.Fields(s), " ")
}

func clampFloat(v, minV, maxV, def float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return def
	}
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

func writeJSONError(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":  code,
		"detail": detail,
	})
}

func main() {
	cfg, err := loadWorkerConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ojt-worker config error: %v\n", err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	engine, err := openNativeEngine(cfg.DicDir, cfg.LRUVoices)
	if err != nil {
		logger.Error("failed to open Open JTalk engine", slog.Any("err", err))
		os.Exit(1)
	}
	defer func() { _ = engine.Close() }()

	if err := os.MkdirAll(filepath.Dir(cfg.SocketPath), 0o700); err != nil {
		logger.Error("failed to create socket dir", slog.Any("err", err))
		os.Exit(1)
	}
	_ = os.Remove(cfg.SocketPath)

	ln, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		logger.Error("failed to listen on unix socket", slog.String("socket", cfg.SocketPath), slog.Any("err", err))
		os.Exit(1)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(cfg.SocketPath)
	}()
	if err := os.Chmod(cfg.SocketPath, cfg.SocketMode); err != nil {
		logger.Error("failed to chmod unix socket", slog.String("socket", cfg.SocketPath), slog.Any("err", err))
		os.Exit(1)
	}

	stopCh := make(chan struct{})
	var stopOnce sync.Once
	triggerStop := func() {
		stopOnce.Do(func() { close(stopCh) })
	}

	ws, err := newWorkerServer(cfg.VoiceDir, engine, cfg.IdleTTL, logger, triggerStop)
	if err != nil {
		logger.Error("failed to initialize worker server", slog.Any("err", err))
		os.Exit(1)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			ws.draining.Store(true)
			triggerStop()
		case <-stopCh:
		}
	}()

	if cfg.WatchStdin {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			ws.draining.Store(true)
			triggerStop()
		}()
	}

	go func() {
		poll := min(cfg.IdleTTL/4, time.Second)
		if poll < 50*time.Millisecond {
			poll = 50 * time.Millisecond
		}
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if ws.shouldIdleExit() {
					ws.inFlightMu.Lock()
					if ws.inFlight == 0 && ws.nowFn().Sub(ws.lastActivity) >= ws.idleTTL {
						ws.draining.Store(true)
						ws.inFlightMu.Unlock()
						triggerStop()
						return
					}
					ws.inFlightMu.Unlock()
				}
			}
		}
	}()

	srv := &http.Server{
		Handler:           ws.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("unix socket server error", slog.Any("err", err))
			triggerStop()
		}
	}()

	logger.Info("ojt-worker listening",
		slog.String("socket", cfg.SocketPath),
		slog.String("dic_dir", cfg.DicDir),
		slog.String("idle_ttl", cfg.IdleTTL.String()),
		slog.Int("lru_voices", cfg.LRUVoices),
	)

	<-stopCh
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
