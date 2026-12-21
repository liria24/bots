package speech

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	VoicevoxModeEmbedded = "embedded"
	VoicevoxModeRemote   = "remote"

	DefaultVoicevoxBin            = "/usr/local/bin/voicevox-go"
	DefaultVoicevoxModelsDir      = "/var/lib/voicevox/models"
	DefaultVoicevoxVVMTier        = "commercial"
	DefaultVoicevoxIdleTTL        = 30 * time.Second
	DefaultVoicevoxBaseIdleTTL    = 45 * time.Second
	DefaultVoicevoxStopGrace      = 15 * time.Second
	DefaultVoicevoxLazyCacheMaxMB = 512
	DefaultVoicevoxMaxRSSMB       = 384
	DefaultEmbeddedHTTPTimeout    = 70 * time.Second

	defaultHealthPollInterval   = 25 * time.Millisecond
	defaultStartupTimeout       = 5 * time.Second
	defaultUnloadTimeout        = 2 * time.Second
	defaultKillGrace            = 3 * time.Second
	defaultInitialCrashBackoff  = 1 * time.Second
	defaultMaxCrashBackoff      = 30 * time.Second
	defaultDumpSpeakersMaxBytes = 4 * 1024 * 1024
	stderrRingCapacity          = 16 * 1024
)

// ErrSupervisorClosed is returned when EnsureRunning is called after Supervisor.Shutdown.
var ErrSupervisorClosed = errors.New("speech: voicevox supervisor closed")

// SupervisorState enumerates the 4-state lifecycle of the managed voicevox-go subprocess.
type SupervisorState int

const (
	StateStopped SupervisorState = iota
	StateStarting
	StateRunning
	StateStopping
)

func (s SupervisorState) String() string {
	switch s {
	case StateStopped:
		return "stopped"
	case StateStarting:
		return "starting"
	case StateRunning:
		return "running"
	case StateStopping:
		return "stopping"
	default:
		return fmt.Sprintf("unknown(%d)", int(s))
	}
}

// VoicevoxSupervisorConfig configures the embedded on-demand voicevox-go UNIX-socket subprocess.
type VoicevoxSupervisorConfig struct {
	BinaryPath          string
	SocketPath          string
	ModelsDir           string
	OpenJTalkDicDir     string
	VVMTier             string
	VVMTierSet          bool
	LazyCacheDir        string
	LazyCacheMaxMB      int
	MaxRSSMB            int
	VVMBaseURL          string
	IdleTTL             time.Duration
	StopGrace           time.Duration
	LogLevel            slog.Level
	StartupTimeout      time.Duration
	HealthPollInterval  time.Duration
	InitialCrashBackoff time.Duration
	MaxCrashBackoff     time.Duration
	KillGrace           time.Duration
	OnExit              func()
	OnReady             func(ctx context.Context)

	// Unexported test hooks (never set in production).
	euidFn              func() int
	testArgs            []string
	testEnv             []string
	skipJemallocPreload bool
}

type managedProcess struct {
	gen           uint64
	cmd           *exec.Cmd
	parentW       *os.File
	closePipeOnce sync.Once
	stopStarted   atomic.Bool
	expectedStop  atomic.Bool
	stderr        *stderrRingBuffer
	waitDone      chan struct{}
	waitErr       error
}

func (mp *managedProcess) closePipe() {
	mp.closePipeOnce.Do(func() {
		if mp.parentW != nil {
			_ = mp.parentW.Close()
		}
	})
}

type startAttempt struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	canceled bool
	gen      uint64
	err      error
}

// VoicevoxSupervisor manages an on-demand local voicevox-go child process over a UNIX domain socket.
// Process memory drops strictly to 0 MB whenever stopped.
type VoicevoxSupervisor struct {
	cfg        VoicevoxSupervisorConfig
	logger     *slog.Logger
	transport  *http.Transport
	httpClient *http.Client
	nowFn      func() time.Time

	mu               sync.Mutex
	state            SupervisorState
	closed           bool
	genSeq           uint64
	proc             *managedProcess
	starting         *startAttempt
	stoppingDone     chan struct{}
	stopTimer        *time.Timer
	stopTimerGen     uint64
	crashCount       int
	nextStartAllowed time.Time
}

// NewVoicevoxSupervisor creates a supervisor wired to an HTTP client dialing over the configured UNIX socket.
func NewVoicevoxSupervisor(cfg VoicevoxSupervisorConfig, logger *slog.Logger) *VoicevoxSupervisor {
	if logger == nil {
		logger = slog.Default()
	}
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		cfg.BinaryPath = DefaultVoicevoxBin
	}
	if strings.TrimSpace(cfg.ModelsDir) == "" {
		cfg.ModelsDir = DefaultVoicevoxModelsDir
	}
	if strings.TrimSpace(cfg.OpenJTalkDicDir) == "" {
		cfg.OpenJTalkDicDir = DefaultOpenJTalkDicDir
	}
	if cfg.LazyCacheMaxMB <= 0 {
		cfg.LazyCacheMaxMB = DefaultVoicevoxLazyCacheMaxMB
	}
	if cfg.MaxRSSMB <= 0 {
		cfg.MaxRSSMB = DefaultVoicevoxMaxRSSMB
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = DefaultVoicevoxIdleTTL
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = DefaultVoicevoxStopGrace
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultStartupTimeout
	}
	if cfg.HealthPollInterval <= 0 {
		cfg.HealthPollInterval = defaultHealthPollInterval
	}
	if cfg.InitialCrashBackoff <= 0 {
		cfg.InitialCrashBackoff = defaultInitialCrashBackoff
	}
	if cfg.MaxCrashBackoff <= 0 {
		cfg.MaxCrashBackoff = defaultMaxCrashBackoff
	}
	if cfg.KillGrace <= 0 {
		cfg.KillGrace = defaultKillGrace
	}
	if cfg.euidFn == nil {
		cfg.euidFn = currentEUID
	}

	s := &VoicevoxSupervisor{
		cfg:    cfg,
		logger: logger.With(slog.String("component", "voicevox-supervisor")),
		nowFn:  time.Now,
		state:  StateStopped,
	}

	sockPath := s.ResolvedSocketPath()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			d.Timeout = 2 * time.Second
			return d.DialContext(ctx, "unix", sockPath)
		},
		DisableCompression:  true,
		ReadBufferSize:      32 * 1024,
		WriteBufferSize:     8 * 1024,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
	}
	s.transport = tr
	s.httpClient = &http.Client{
		Timeout:   DefaultEmbeddedHTTPTimeout,
		Transport: tr,
	}
	return s
}

func (s *VoicevoxSupervisor) shouldDropPrivileges() bool {
	return s.cfg.euidFn() == 0
}

// ResolvedSocketPath returns the UNIX domain socket path for the current effective UID.
func (s *VoicevoxSupervisor) ResolvedSocketPath() string {
	if p := strings.TrimSpace(s.cfg.SocketPath); p != "" {
		return p
	}
	euid := s.cfg.euidFn()
	if euid == 0 {
		return "/run/voicevox/voicevox.sock"
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("bots-voicevox-%d", euid), "run", "voicevox.sock")
}

// ResolvedCacheDir returns the lazy VVM cache directory for the current effective UID.
func (s *VoicevoxSupervisor) ResolvedCacheDir() string {
	if p := strings.TrimSpace(s.cfg.LazyCacheDir); p != "" {
		return p
	}
	euid := s.cfg.euidFn()
	if euid == 0 {
		return "/var/cache/voicevox/models"
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("bots-voicevox-%d", euid), "cache", "models")
}

// ResolvedSocketMode returns "0660" when dropping from root to UID 10001/GID 0, else "0600".
func (s *VoicevoxSupervisor) ResolvedSocketMode() string {
	if s.shouldDropPrivileges() {
		return "0660"
	}
	return "0600"
}

// ResolvedVVMTier returns the normalized VV_LAZY_VVM_TIER passed to voicevox-go.
func (s *VoicevoxSupervisor) ResolvedVVMTier() string {
	if !s.cfg.VVMTierSet && strings.TrimSpace(s.cfg.VVMTier) == "" {
		return DefaultVoicevoxVVMTier
	}
	tier := strings.ToLower(strings.TrimSpace(s.cfg.VVMTier))
	if tier == "none" {
		return ""
	}
	return tier
}

// BuildChildEnv constructs a strict allowlist environment slice from scratch (never inheriting os.Environ()).
func (s *VoicevoxSupervisor) BuildChildEnv(forDumpSpeakers bool) []string {
	cacheDir := s.ResolvedCacheDir()
	env := make([]string, 0, 24)
	env = append(env,
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/nonexistent",
		"TMPDIR="+cacheDir,
		"LANG=C.UTF-8",
		"VV_MODELS_DIR="+s.cfg.ModelsDir,
		"VV_LAZY_VVM_TIER="+s.ResolvedVVMTier(),
		"VV_LOG_LEVEL="+slogLevelName(s.cfg.LogLevel),
	)
	if !forDumpSpeakers {
		if !s.cfg.skipJemallocPreload {
			env = append(env,
				"LD_PRELOAD=libjemalloc.so.2",
				"MALLOC_CONF=dirty_decay_ms:1000,muzzy_decay_ms:0,narenas:2",
			)
		}
		env = append(env,
			"VV_UNIX_SOCKET="+s.ResolvedSocketPath(),
			"VV_UNIX_SOCKET_MODE="+s.ResolvedSocketMode(),
			"VV_WATCH_STDIN=true",
			"VV_IDLE_EXIT_TTL="+s.cfg.IdleTTL.String(),
			"VV_OPEN_JTALK_DIC_DIR="+s.cfg.OpenJTalkDicDir,
			"VV_LAZY_CACHE_DIR="+cacheDir,
			"VV_LAZY_CACHE_MAX_MB="+strconv.Itoa(s.cfg.LazyCacheMaxMB),
			"VV_CPU_NUM_THREADS=2",
			"VV_BASE_SLOTS=1",
			"VV_MAX_SLOTS=2",
			"VV_BASE_IDLE_TTL="+DefaultVoicevoxBaseIdleTTL.String(),
			"VV_BURST_IDLE_TTL=45s",
			"VV_UNCLAIMED_PREWARM_TTL=30s",
			"VV_MAX_RSS_MB="+strconv.Itoa(s.cfg.MaxRSSMB),
			"VV_CORE_ORT_ARENA=disabled",
			"VV_CORE_ARENA_SHRINK=true",
			"VV_CORE_GLOBAL_THREADS=2",
			"VV_CORE_TALK_ONLY=true",
			"VV_CORE_LAZY_JTALK=true",
			"VV_CORE_PURGE_JTALK_ON_EMPTY=true",
			"VV_CORE_DECODE_CHUNK_FRAMES=250",
			"VV_CORE_PURGE_ALLOCATOR=false",
			"GOMEMLIMIT=128MiB",
		)
		if baseURL := strings.TrimRight(strings.TrimSpace(s.cfg.VVMBaseURL), "/"); baseURL != "" {
			env = append(env, "VV_VVM_BASE_URL="+baseURL)
		}
	}
	if len(s.cfg.testEnv) > 0 {
		env = append(env, s.cfg.testEnv...)
	}
	return env
}

// buildCommand prepares an *exec.Cmd with strict allowlist environment and privilege dropping.
func (s *VoicevoxSupervisor) buildCommand(ctx context.Context, args []string, forDumpSpeakers bool) *exec.Cmd {
	var cmd *exec.Cmd
	if ctx != nil {
		cmd = exec.CommandContext(ctx, s.cfg.BinaryPath, args...)
	} else {
		cmd = exec.Command(s.cfg.BinaryPath, args...)
	}
	cmd.Env = s.BuildChildEnv(forDumpSpeakers)
	configureChildProcAttr(cmd, s.shouldDropPrivileges())
	return cmd
}

// HTTPClient returns the shared UNIX-socket HTTP client.
func (s *VoicevoxSupervisor) HTTPClient() *http.Client {
	return s.httpClient
}

// CloseIdleConnections discards any cached HTTP keep-alive connections to the UNIX socket.
func (s *VoicevoxSupervisor) CloseIdleConnections() {
	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
}

// State returns the current lifecycle state.
func (s *VoicevoxSupervisor) State() SupervisorState {
	s.mu.Lock()
	st := s.state
	s.mu.Unlock()
	return st
}

// IsRunning reports whether a voicevox-go worker subprocess is currently healthy and running.
func (s *VoicevoxSupervisor) IsRunning() bool {
	s.mu.Lock()
	ok := s.state == StateRunning && s.proc != nil
	s.mu.Unlock()
	return ok
}

// PID returns the OS process ID of the running voicevox-go subprocess, or 0 when stopped.
func (s *VoicevoxSupervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateRunning || s.proc == nil || s.proc.cmd == nil || s.proc.cmd.Process == nil {
		return 0
	}
	return s.proc.cmd.Process.Pid
}

// BinaryFingerprint returns "<size>:<mtime_unix>" for the configured voicevox-go binary.
func (s *VoicevoxSupervisor) BinaryFingerprint() (string, error) {
	fi, err := os.Stat(s.cfg.BinaryPath)
	if err != nil {
		return "", fmt.Errorf("stat voicevox binary %s: %w", s.cfg.BinaryPath, err)
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().Unix()), nil
}

// DumpSpeakers runs `voicevox-go --dump-speakers` without loading ONNX Runtime and returns talk styles.
func (s *VoicevoxSupervisor) DumpSpeakers(ctx context.Context) ([]Style, error) {
	sockPath := s.ResolvedSocketPath()
	cacheDir := s.ResolvedCacheDir()
	if err := prepareRuntimeDirs(sockPath, cacheDir, s.shouldDropPrivileges()); err != nil {
		return nil, fmt.Errorf("prepare voicevox runtime dirs: %w", err)
	}

	args := append([]string(nil), s.cfg.testArgs...)
	args = append(args, "--dump-speakers")

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := s.buildCommand(runCtx, args, true)
	stdout := &limitedBuffer{limit: defaultDumpSpeakersMaxBytes}
	stderr := newStderrRingBuffer(stderrRingCapacity)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(stderr.String())
		if tail != "" {
			return nil, fmt.Errorf("voicevox --dump-speakers failed: %w (stderr: %s)", err, tail)
		}
		return nil, fmt.Errorf("voicevox --dump-speakers failed: %w", err)
	}
	if stdout.overflow {
		return nil, errors.New("voicevox --dump-speakers output exceeded 4 MiB limit")
	}
	return parseAPISpeakers(bytes.NewReader(stdout.Bytes()))
}

// EnsureRunning guarantees a healthy voicevox-go subprocess is listening on the UNIX socket.
func (s *VoicevoxSupervisor) EnsureRunning(ctx context.Context) error {
	_, err := s.ensureRunningGen(ctx)
	return err
}

func (s *VoicevoxSupervisor) ensureRunningGen(ctx context.Context) (uint64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return 0, ErrSupervisorClosed
		}

		switch s.state {
		case StateRunning:
			if s.proc != nil {
				gen := s.proc.gen
				s.mu.Unlock()
				return gen, nil
			}
			s.state = StateStopped
			s.mu.Unlock()
			continue

		case StateStarting:
			attempt := s.starting
			if attempt == nil {
				s.mu.Unlock()
				continue
			}
			if attempt.canceled {
				s.mu.Unlock()
				select {
				case <-attempt.done:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
				continue
			}
			attempt.waiters++
			s.mu.Unlock()
			select {
			case <-attempt.done:
				s.releaseStartWaiter(attempt)
				if attempt.err != nil {
					if errors.Is(attempt.err, context.Canceled) && ctx.Err() == nil && !s.isClosed() {
						continue
					}
					return 0, attempt.err
				}
				return attempt.gen, nil
			case <-ctx.Done():
				s.releaseStartWaiter(attempt)
				return 0, ctx.Err()
			}

		case StateStopping:
			waitDone := s.stoppingDone
			s.mu.Unlock()
			if waitDone != nil {
				select {
				case <-waitDone:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}
			s.CloseIdleConnections()
			continue

		case StateStopped:
			if !s.nextStartAllowed.IsZero() {
				if wait := s.nextStartAllowed.Sub(s.nowFn()); wait > 0 {
					s.mu.Unlock()
					t := time.NewTimer(wait)
					select {
					case <-t.C:
					case <-ctx.Done():
						t.Stop()
						return 0, ctx.Err()
					}
					continue
				}
			}

			s.genSeq++
			gen := s.genSeq
			attemptCtx, attemptCancel := context.WithCancel(context.Background())
			attempt := &startAttempt{
				done:    make(chan struct{}),
				cancel:  attemptCancel,
				waiters: 1,
				gen:     gen,
			}
			s.state = StateStarting
			s.starting = attempt
			s.mu.Unlock()

			go s.runStartup(attempt, attemptCtx, gen)

			select {
			case <-attempt.done:
				s.releaseStartWaiter(attempt)
				if attempt.err != nil {
					return 0, attempt.err
				}
				return attempt.gen, nil
			case <-ctx.Done():
				s.releaseStartWaiter(attempt)
				return 0, ctx.Err()
			}
		}
	}
}

func (s *VoicevoxSupervisor) releaseStartWaiter(attempt *startAttempt) {
	var cancel context.CancelFunc
	s.mu.Lock()
	if attempt.waiters > 0 {
		attempt.waiters--
	}
	if attempt.waiters == 0 && s.starting == attempt {
		attempt.canceled = true
		cancel = attempt.cancel
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *VoicevoxSupervisor) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

// RecoverFromError handles a retryable socket error or 503 worker_draining returned by failedGen,
// waiting for the draining/dying child to fully exit before spawning a fresh generation.
func (s *VoicevoxSupervisor) RecoverFromError(ctx context.Context, failedGen uint64) error {
	s.CloseIdleConnections()

	var mp *managedProcess
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSupervisorClosed
	}
	if s.state == StateRunning && s.proc != nil && s.proc.gen == failedGen {
		mp = s.proc
		mp.expectedStop.Store(true)
		s.state = StateStopping
		s.stoppingDone = mp.waitDone
	}
	s.mu.Unlock()

	if mp != nil {
		if mp.stopStarted.CompareAndSwap(false, true) {
			s.stopProcess(mp, false)
		} else {
			select {
			case <-mp.waitDone:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		s.CloseIdleConnections()
	}
	return s.EnsureRunning(ctx)
}

// ScheduleStop arms the 0-VC debounce timer to gracefully unload and terminate voicevox-go.
func (s *VoicevoxSupervisor) ScheduleStop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.stopTimerGen++
	gen := s.stopTimerGen
	if s.stopTimer != nil {
		s.stopTimer.Stop()
	}
	s.stopTimer = time.AfterFunc(s.cfg.StopGrace, func() {
		s.executeScheduledStop(gen)
	})
}

// CancelScheduledStop cancels a pending 0-VC debounce stop timer (e.g. when a VC joins).
func (s *VoicevoxSupervisor) CancelScheduledStop() {
	s.mu.Lock()
	s.cancelStopTimerLocked()
	s.mu.Unlock()
}

// TryStopIfRunning gracefully unloads and stops the running voicevox-go worker immediately.
// Returns true if a running worker was stopped (or waited on while stopping).
func (s *VoicevoxSupervisor) TryStopIfRunning(ctx context.Context) bool {
	s.mu.Lock()
	if s.closed || s.state != StateRunning || s.proc == nil {
		s.mu.Unlock()
		return false
	}
	s.cancelStopTimerLocked()
	mp := s.proc
	mp.expectedStop.Store(true)
	s.state = StateStopping
	s.stoppingDone = mp.waitDone
	s.mu.Unlock()

	if mp.stopStarted.CompareAndSwap(false, true) {
		s.stopProcessWithCtx(ctx, mp, true)
	} else {
		select {
		case <-mp.waitDone:
		case <-ctx.Done():
		}
	}
	s.CloseIdleConnections()
	return true
}

func (s *VoicevoxSupervisor) cancelStopTimerLocked() {
	s.stopTimerGen++
	if s.stopTimer != nil {
		s.stopTimer.Stop()
		s.stopTimer = nil
	}
}

func (s *VoicevoxSupervisor) executeScheduledStop(timerGen uint64) {
	s.mu.Lock()
	if s.closed || s.stopTimerGen != timerGen {
		s.mu.Unlock()
		return
	}
	if s.state == StateStarting || s.state == StateStopping {
		// Wait until startup or stop transition finishes before evaluating stop again.
		s.stopTimer = time.AfterFunc(s.cfg.StopGrace, func() {
			s.executeScheduledStop(timerGen)
		})
		s.mu.Unlock()
		return
	}
	if s.state != StateRunning || s.proc == nil {
		s.stopTimer = nil
		s.mu.Unlock()
		return
	}
	mp := s.proc
	mp.expectedStop.Store(true)
	s.state = StateStopping
	s.stoppingDone = mp.waitDone
	s.stopTimer = nil
	s.mu.Unlock()

	if mp.stopStarted.CompareAndSwap(false, true) {
		s.stopProcess(mp, true)
	} else {
		<-mp.waitDone
	}
	s.CloseIdleConnections()
}

// Shutdown permanently closes the supervisor and stops any active voicevox-go subprocess.
func (s *VoicevoxSupervisor) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.cancelStopTimerLocked()
	starting := s.starting
	if starting != nil && starting.cancel != nil {
		starting.cancel()
	}
	mp := s.proc
	waitDone := s.stoppingDone
	if mp != nil {
		mp.expectedStop.Store(true)
		if s.state != StateStopping {
			s.state = StateStopping
			s.stoppingDone = mp.waitDone
			waitDone = mp.waitDone
		}
	}
	s.mu.Unlock()

	if starting != nil {
		select {
		case <-starting.done:
		case <-ctx.Done():
			s.killActiveProcessBestEffort()
			s.CloseIdleConnections()
			return ctx.Err()
		}
		// Refresh mp/waitDone in case runStartup finished spawning right before cancel took effect.
		s.mu.Lock()
		mp = s.proc
		waitDone = s.stoppingDone
		if mp != nil {
			mp.expectedStop.Store(true)
			if s.state != StateStopping {
				s.state = StateStopping
				s.stoppingDone = mp.waitDone
				waitDone = mp.waitDone
			}
		}
		s.mu.Unlock()
	}

	if mp != nil {
		if mp.stopStarted.CompareAndSwap(false, true) {
			s.stopProcessWithCtx(ctx, mp, true)
		} else if waitDone != nil {
			select {
			case <-waitDone:
			case <-ctx.Done():
				killProcessBestEffort(mp)
				s.CloseIdleConnections()
				return ctx.Err()
			}
		}
	} else if waitDone != nil {
		select {
		case <-waitDone:
		case <-ctx.Done():
			s.killActiveProcessBestEffort()
			s.CloseIdleConnections()
			return ctx.Err()
		}
	}

	s.CloseIdleConnections()
	return nil
}

func (s *VoicevoxSupervisor) killActiveProcessBestEffort() {
	s.mu.Lock()
	mp := s.proc
	s.mu.Unlock()
	killProcessBestEffort(mp)
}

func killProcessBestEffort(mp *managedProcess) {
	if mp == nil {
		return
	}
	mp.closePipe()
	if mp.cmd != nil && mp.cmd.Process != nil {
		_ = mp.cmd.Process.Kill()
	}
}

func (s *VoicevoxSupervisor) runStartup(attempt *startAttempt, attemptCtx context.Context, gen uint64) {
	defer attempt.cancel()
	defer close(attempt.done)

	if err := attemptCtx.Err(); err != nil {
		s.mu.Lock()
		if s.starting == attempt {
			s.starting = nil
		}
		if s.state == StateStarting {
			s.state = StateStopped
		}
		closed := s.closed
		s.mu.Unlock()
		if closed {
			attempt.err = ErrSupervisorClosed
		} else {
			attempt.err = err
		}
		return
	}

	mp, err := s.spawnProcess(gen)
	if err != nil {
		s.mu.Lock()
		if s.starting == attempt {
			s.starting = nil
		}
		if s.state == StateStarting {
			s.state = StateStopped
		}
		if !s.closed && attemptCtx.Err() == nil {
			s.recordFailureLocked()
		}
		s.mu.Unlock()
		attempt.err = err
		return
	}

	s.mu.Lock()
	if s.closed || attemptCtx.Err() != nil {
		closed := s.closed
		mp.expectedStop.Store(true)
		s.proc = mp
		s.state = StateStopping
		s.stoppingDone = mp.waitDone
		if s.starting == attempt {
			s.starting = nil
		}
		s.mu.Unlock()
		// Start waitLoop strictly after s.proc = mp so fast child exit always resets s.state.
		go s.waitLoop(mp)

		if mp.stopStarted.CompareAndSwap(false, true) {
			s.stopProcess(mp, false)
		} else {
			<-mp.waitDone
		}
		s.CloseIdleConnections()
		if closed {
			attempt.err = ErrSupervisorClosed
		} else {
			attempt.err = attemptCtx.Err()
		}
		return
	}
	s.proc = mp
	s.mu.Unlock()
	// Start waitLoop strictly after s.proc = mp so fast child exit always resets s.state.
	go s.waitLoop(mp)

	if err := s.waitForHealthy(attemptCtx, mp); err != nil {
		mp.expectedStop.Store(true)
		s.mu.Lock()
		if s.proc == mp {
			s.state = StateStopping
			s.stoppingDone = mp.waitDone
		}
		if s.starting == attempt {
			s.starting = nil
		}
		// Only record crash backoff for genuine startup failures, not waiter-driven cancellation.
		if !s.closed && attemptCtx.Err() == nil {
			s.recordFailureLocked()
		}
		s.mu.Unlock()

		if mp.stopStarted.CompareAndSwap(false, true) {
			s.stopProcess(mp, false)
		} else {
			<-mp.waitDone
		}
		s.CloseIdleConnections()

		if tail := strings.TrimSpace(mp.stderr.String()); tail != "" {
			err = fmt.Errorf("%w (stderr: %s)", err, tail)
		}
		attempt.err = err
		return
	}

	s.mu.Lock()
	if s.closed || s.proc != mp || s.state != StateStarting {
		if s.starting == attempt {
			s.starting = nil
		}
		shouldStop := s.proc == mp
		if shouldStop {
			mp.expectedStop.Store(true)
			s.state = StateStopping
			s.stoppingDone = mp.waitDone
		}
		s.mu.Unlock()
		if shouldStop {
			if mp.stopStarted.CompareAndSwap(false, true) {
				s.stopProcess(mp, false)
			} else {
				<-mp.waitDone
			}
			s.CloseIdleConnections()
		}
		attempt.err = ErrSupervisorClosed
		return
	}
	s.state = StateRunning
	s.starting = nil
	s.crashCount = 0
	s.nextStartAllowed = time.Time{}
	attempt.gen = mp.gen
	s.mu.Unlock()

	s.logger.Info("voicevox-go worker ready",
		slog.Uint64("gen", mp.gen),
		slog.Int("pid", mp.cmd.Process.Pid),
		slog.String("socket", s.ResolvedSocketPath()),
	)
	if s.cfg.OnReady != nil {
		onReady := s.cfg.OnReady
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), policyApplyTimeout)
			defer cancel()
			onReady(ctx)
		}()
	}
}

func (s *VoicevoxSupervisor) spawnProcess(gen uint64) (*managedProcess, error) {
	sockPath := s.ResolvedSocketPath()
	cacheDir := s.ResolvedCacheDir()
	if err := prepareRuntimeDirs(sockPath, cacheDir, s.shouldDropPrivileges()); err != nil {
		return nil, fmt.Errorf("prepare voicevox runtime dirs: %w", err)
	}

	childR, parentW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create voicevox lifetime pipe: %w", err)
	}

	cmd := s.buildCommand(nil, s.cfg.testArgs, false)
	cmd.Stdin = childR
	stderrBuf := newStderrRingBuffer(stderrRingCapacity)
	cmd.Stderr = stderrBuf
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		_ = childR.Close()
		_ = parentW.Close()
		return nil, fmt.Errorf("start voicevox-go (%s): %w", s.cfg.BinaryPath, err)
	}
	// Close the read end in the parent immediately so EOF fires when parentW closes or parent dies.
	_ = childR.Close()

	mp := &managedProcess{
		gen:      gen,
		cmd:      cmd,
		parentW:  parentW,
		stderr:   stderrBuf,
		waitDone: make(chan struct{}),
	}
	return mp, nil
}

func (s *VoicevoxSupervisor) waitLoop(mp *managedProcess) {
	err := mp.cmd.Wait()
	mp.closePipe()
	mp.waitErr = err

	var fireExit bool
	s.mu.Lock()
	wasCurrent := s.proc == mp
	wasUnexpectedCrash := wasCurrent && s.state == StateRunning && !mp.expectedStop.Load() && err != nil
	if wasCurrent {
		s.proc = nil
		s.state = StateStopped
		s.stoppingDone = nil
		if wasUnexpectedCrash && !s.closed {
			s.recordFailureLocked()
		}
		fireExit = true
	}
	s.mu.Unlock()

	s.CloseIdleConnections()
	close(mp.waitDone)

	if wasUnexpectedCrash {
		s.logger.Warn("voicevox-go worker exited unexpectedly",
			slog.Uint64("gen", mp.gen),
			slog.Any("err", err),
			slog.String("stderr_tail", strings.TrimSpace(mp.stderr.String())),
		)
	} else if fireExit {
		s.logger.Info("voicevox-go worker exited",
			slog.Uint64("gen", mp.gen),
			slog.Any("err", err),
		)
	}
	if fireExit && s.cfg.OnExit != nil {
		s.cfg.OnExit()
	}
}

func (s *VoicevoxSupervisor) waitForHealthy(ctx context.Context, mp *managedProcess) error {
	deadline := s.nowFn().Add(s.cfg.StartupTimeout)
	poll := s.cfg.HealthPollInterval
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-mp.waitDone:
			return fmt.Errorf("voicevox-go exited during startup: %v", mp.waitErr)
		default:
		}

		if s.probeHealth(ctx) {
			return nil
		}

		if !s.nowFn().Before(deadline) {
			return fmt.Errorf("voicevox-go health check timed out after %s", s.cfg.StartupTimeout)
		}

		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-mp.waitDone:
			timer.Stop()
			return fmt.Errorf("voicevox-go exited during startup: %v", mp.waitErr)
		case <-timer.C:
		}
	}
}

func (s *VoicevoxSupervisor) probeHealth(ctx context.Context) bool {
	reqCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://unix/health", nil)
	if err != nil {
		return false
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false
	}
	drainAndCloseBody(resp.Body)
	return resp.StatusCode == http.StatusOK
}

func (s *VoicevoxSupervisor) stopProcess(mp *managedProcess, sendUnload bool) {
	s.stopProcessWithCtx(context.Background(), mp, sendUnload)
}

func (s *VoicevoxSupervisor) stopProcessWithCtx(ctx context.Context, mp *managedProcess, sendUnload bool) {
	if sendUnload {
		unloadTimeout := defaultUnloadTimeout
		if deadline, ok := ctx.Deadline(); ok {
			if rem := time.Until(deadline) / 2; rem > 0 && rem < unloadTimeout {
				unloadTimeout = rem
			}
		}
		uCtx, uCancel := context.WithTimeout(ctx, unloadTimeout)
		bodyBytes := []byte(`{"all":true,"exit_when_idle":true}`)
		req, err := http.NewRequestWithContext(uCtx, http.MethodPost, "http://unix/v1/unload", bytes.NewReader(bodyBytes))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			resp, doErr := s.httpClient.Do(req)
			if doErr == nil {
				drainAndCloseBody(resp.Body)
			}
		}
		uCancel()
	}

	// Closing the stdin lifetime pipe triggers VV_WATCH_STDIN graceful drain inside voicevox-go.
	mp.closePipe()

	grace := s.cfg.KillGrace
	if waitForDoneCtx(ctx, mp.waitDone, min(grace, 500*time.Millisecond)) {
		return
	}

	if ctx.Err() == nil && mp.cmd != nil && mp.cmd.Process != nil {
		_ = terminateProcess(mp.cmd.Process)
		if waitForDoneCtx(ctx, mp.waitDone, grace) {
			return
		}
	}

	killProcessBestEffort(mp)
	select {
	case <-mp.waitDone:
	case <-ctx.Done():
	}
}

func waitForDoneCtx(ctx context.Context, ch <-chan struct{}, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	case <-t.C:
		return false
	}
}

func (s *VoicevoxSupervisor) recordFailureLocked() {
	s.crashCount++
	delay := s.cfg.InitialCrashBackoff
	for i := 1; i < s.crashCount; i++ {
		delay *= 2
		if delay >= s.cfg.MaxCrashBackoff {
			delay = s.cfg.MaxCrashBackoff
			break
		}
	}
	if delay > s.cfg.MaxCrashBackoff {
		delay = s.cfg.MaxCrashBackoff
	}
	s.nextStartAllowed = s.nowFn().Add(delay)
}

func slogLevelName(lvl slog.Level) string {
	switch {
	case lvl <= slog.LevelDebug:
		return "debug"
	case lvl >= slog.LevelError:
		return "error"
	case lvl >= slog.LevelWarn:
		return "warn"
	default:
		return "info"
	}
}

type stderrRingBuffer struct {
	mu   sync.Mutex
	buf  []byte
	cap  int
	pos  int
	full bool
}

func newStderrRingBuffer(capacity int) *stderrRingBuffer {
	if capacity <= 0 {
		capacity = stderrRingCapacity
	}
	return &stderrRingBuffer{
		buf: make([]byte, capacity),
		cap: capacity,
	}
}

func (r *stderrRingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) >= r.cap {
		copy(r.buf, p[len(p)-r.cap:])
		r.pos = 0
		r.full = true
		return len(p), nil
	}
	n := copy(r.buf[r.pos:], p)
	if n < len(p) {
		copy(r.buf, p[n:])
		r.pos = len(p) - n
		r.full = true
	} else {
		r.pos += n
		if r.pos == r.cap {
			r.pos = 0
			r.full = true
		}
	}
	return len(p), nil
}

func (r *stderrRingBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		return string(r.buf[:r.pos])
	}
	out := make([]byte, r.cap)
	n := copy(out, r.buf[r.pos:])
	copy(out[n:], r.buf[:r.pos])
	return string(out)
}
