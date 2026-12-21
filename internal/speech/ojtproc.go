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
	"strings"
	"sync"
	"time"
)

const (
	DefaultOpenJTalkWorkerBin = "/usr/local/bin/ojt-worker"
	DefaultOpenJTalkIdleTTL   = 45 * time.Second
	DefaultOpenJTalkStopGrace = 15 * time.Second
	defaultOJTHTTPTimeout     = 30 * time.Second
)

// OpenJTalkSupervisorConfig configures the on-demand resident ojt-worker UNIX-socket subprocess.
type OpenJTalkSupervisorConfig struct {
	BinaryPath          string
	SocketPath          string
	DicDir              string
	VoiceDir            string
	IdleTTL             time.Duration
	StopGrace           time.Duration
	LogLevel            slog.Level
	StartupTimeout      time.Duration
	HealthPollInterval  time.Duration
	InitialCrashBackoff time.Duration
	MaxCrashBackoff     time.Duration
	KillGrace           time.Duration

	// Unexported test hooks (never set in production).
	euidFn              func() int
	testArgs            []string
	testEnv             []string
	skipJemallocPreload bool
}

// OpenJTalkSupervisor manages an on-demand resident ojt-worker child process over a UNIX domain socket.
// Memory drops strictly to 0 MB whenever stopped.
type OpenJTalkSupervisor struct {
	cfg        OpenJTalkSupervisorConfig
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

// NewOpenJTalkSupervisor creates a supervisor wired to an HTTP client dialing over the configured UNIX socket.
func NewOpenJTalkSupervisor(cfg OpenJTalkSupervisorConfig, logger *slog.Logger) *OpenJTalkSupervisor {
	if logger == nil {
		logger = slog.Default()
	}
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		cfg.BinaryPath = DefaultOpenJTalkWorkerBin
	}
	if strings.TrimSpace(cfg.DicDir) == "" {
		cfg.DicDir = DefaultOpenJTalkDicDir
	}
	if strings.TrimSpace(cfg.VoiceDir) == "" {
		cfg.VoiceDir = DefaultOpenJTalkVoiceDir
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = DefaultOpenJTalkIdleTTL
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = DefaultOpenJTalkStopGrace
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

	s := &OpenJTalkSupervisor{
		cfg:    cfg,
		logger: logger.With(slog.String("component", "openjtalk-supervisor")),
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
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
	}
	s.transport = tr
	s.httpClient = &http.Client{
		Timeout:   defaultOJTHTTPTimeout,
		Transport: tr,
	}
	return s
}

func (s *OpenJTalkSupervisor) shouldDropPrivileges() bool {
	return s.cfg.euidFn() == 0
}

// ResolvedSocketPath returns the UNIX domain socket path for the current effective UID.
func (s *OpenJTalkSupervisor) ResolvedSocketPath() string {
	if p := strings.TrimSpace(s.cfg.SocketPath); p != "" {
		return p
	}
	euid := s.cfg.euidFn()
	if euid == 0 {
		return "/run/openjtalk/openjtalk.sock"
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("bots-openjtalk-%d", euid), "run", "openjtalk.sock")
}

// ResolvedSocketMode returns "0660" when dropping from root to UID 10001/GID 0, else "0600".
func (s *OpenJTalkSupervisor) ResolvedSocketMode() string {
	if s.shouldDropPrivileges() {
		return "0660"
	}
	return "0600"
}

// BuildChildEnv constructs a strict allowlist environment slice from scratch (never inheriting os.Environ()).
func (s *OpenJTalkSupervisor) BuildChildEnv() []string {
	env := make([]string, 0, 18)
	env = append(env,
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/nonexistent",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	)
	if !s.cfg.skipJemallocPreload {
		env = append(env,
			"LD_PRELOAD=libjemalloc.so.2",
			"MALLOC_CONF=dirty_decay_ms:1000,muzzy_decay_ms:0,narenas:2",
		)
	}
	env = append(env,
		"OJT_UNIX_SOCKET="+s.ResolvedSocketPath(),
		"OJT_UNIX_SOCKET_MODE="+s.ResolvedSocketMode(),
		"OJT_WATCH_STDIN=true",
		"OJT_IDLE_EXIT_TTL="+s.cfg.IdleTTL.String(),
		"OJT_DIC_DIR="+s.cfg.DicDir,
		"OJT_VOICE_DIR="+s.cfg.VoiceDir,
		"OJT_LRU_VOICES=3",
		"OJT_LOG_LEVEL="+slogLevelName(s.cfg.LogLevel),
		"GOMEMLIMIT=32MiB",
	)
	if len(s.cfg.testEnv) > 0 {
		env = append(env, s.cfg.testEnv...)
	}
	return env
}

func (s *OpenJTalkSupervisor) buildCommand(ctx context.Context, args []string) *exec.Cmd {
	var cmd *exec.Cmd
	if ctx != nil {
		cmd = exec.CommandContext(ctx, s.cfg.BinaryPath, args...)
	} else {
		cmd = exec.Command(s.cfg.BinaryPath, args...)
	}
	cmd.Env = s.BuildChildEnv()
	configureChildProcAttr(cmd, s.shouldDropPrivileges())
	return cmd
}

// HTTPClient returns the shared UNIX-socket HTTP client.
func (s *OpenJTalkSupervisor) HTTPClient() *http.Client {
	return s.httpClient
}

// CloseIdleConnections discards any cached HTTP keep-alive connections to the UNIX socket.
func (s *OpenJTalkSupervisor) CloseIdleConnections() {
	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
}

// State returns the current lifecycle state.
func (s *OpenJTalkSupervisor) State() SupervisorState {
	s.mu.Lock()
	st := s.state
	s.mu.Unlock()
	return st
}

// IsRunning reports whether an ojt-worker subprocess is currently healthy and running.
func (s *OpenJTalkSupervisor) IsRunning() bool {
	s.mu.Lock()
	ok := s.state == StateRunning && s.proc != nil
	s.mu.Unlock()
	return ok
}

// PID returns the OS process ID of the running ojt-worker subprocess, or 0 when stopped.
func (s *OpenJTalkSupervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateRunning || s.proc == nil || s.proc.cmd == nil || s.proc.cmd.Process == nil {
		return 0
	}
	return s.proc.cmd.Process.Pid
}

// EnsureRunning guarantees a healthy ojt-worker subprocess is listening on the UNIX socket.
func (s *OpenJTalkSupervisor) EnsureRunning(ctx context.Context) error {
	_, err := s.ensureRunningGen(ctx)
	return err
}

func (s *OpenJTalkSupervisor) ensureRunningGen(ctx context.Context) (uint64, error) {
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

func (s *OpenJTalkSupervisor) releaseStartWaiter(attempt *startAttempt) {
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

func (s *OpenJTalkSupervisor) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

// RecoverFromError handles a retryable socket error or 503 worker_draining returned by failedGen,
// waiting for the draining/dying child to fully exit before spawning a fresh generation.
func (s *OpenJTalkSupervisor) RecoverFromError(ctx context.Context, failedGen uint64) error {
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

// ScheduleStop arms the 0-VC debounce timer to gracefully unload and terminate ojt-worker.
func (s *OpenJTalkSupervisor) ScheduleStop() {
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

// CancelScheduledStop cancels a pending 0-VC debounce stop timer.
func (s *OpenJTalkSupervisor) CancelScheduledStop() {
	s.mu.Lock()
	s.cancelStopTimerLocked()
	s.mu.Unlock()
}

func (s *OpenJTalkSupervisor) cancelStopTimerLocked() {
	s.stopTimerGen++
	if s.stopTimer != nil {
		s.stopTimer.Stop()
		s.stopTimer = nil
	}
}

func (s *OpenJTalkSupervisor) executeScheduledStop(timerGen uint64) {
	s.mu.Lock()
	if s.closed || s.stopTimerGen != timerGen {
		s.mu.Unlock()
		return
	}
	if s.state == StateStarting || s.state == StateStopping {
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

// Shutdown permanently closes the supervisor and stops any active ojt-worker subprocess.
func (s *OpenJTalkSupervisor) Shutdown(ctx context.Context) error {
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
			killProcessBestEffort(s.activeProc())
			s.CloseIdleConnections()
			return ctx.Err()
		}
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
			killProcessBestEffort(s.activeProc())
			s.CloseIdleConnections()
			return ctx.Err()
		}
	}

	s.CloseIdleConnections()
	return nil
}

func (s *OpenJTalkSupervisor) activeProc() *managedProcess {
	s.mu.Lock()
	mp := s.proc
	s.mu.Unlock()
	return mp
}

func (s *OpenJTalkSupervisor) runStartup(attempt *startAttempt, attemptCtx context.Context, gen uint64) {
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

	s.logger.Info("ojt-worker ready",
		slog.Uint64("gen", mp.gen),
		slog.Int("pid", mp.cmd.Process.Pid),
		slog.String("socket", s.ResolvedSocketPath()),
	)
}

func (s *OpenJTalkSupervisor) spawnProcess(gen uint64) (*managedProcess, error) {
	sockPath := s.ResolvedSocketPath()
	if err := prepareRuntimeDirs(sockPath, "", s.shouldDropPrivileges()); err != nil {
		return nil, fmt.Errorf("prepare openjtalk runtime dir: %w", err)
	}

	childR, parentW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create openjtalk lifetime pipe: %w", err)
	}

	cmd := s.buildCommand(nil, s.cfg.testArgs)
	cmd.Stdin = childR
	stderrBuf := newStderrRingBuffer(stderrRingCapacity)
	cmd.Stderr = stderrBuf
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		_ = childR.Close()
		_ = parentW.Close()
		return nil, fmt.Errorf("start ojt-worker (%s): %w", s.cfg.BinaryPath, err)
	}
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

func (s *OpenJTalkSupervisor) waitLoop(mp *managedProcess) {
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
		s.logger.Warn("ojt-worker exited unexpectedly",
			slog.Uint64("gen", mp.gen),
			slog.Any("err", err),
			slog.String("stderr_tail", strings.TrimSpace(mp.stderr.String())),
		)
	} else if fireExit {
		s.logger.Info("ojt-worker exited",
			slog.Uint64("gen", mp.gen),
			slog.Any("err", err),
		)
	}
}

func (s *OpenJTalkSupervisor) waitForHealthy(ctx context.Context, mp *managedProcess) error {
	deadline := s.nowFn().Add(s.cfg.StartupTimeout)
	poll := s.cfg.HealthPollInterval
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-mp.waitDone:
			return fmt.Errorf("ojt-worker exited during startup: %v", mp.waitErr)
		default:
		}

		if s.probeHealth(ctx) {
			return nil
		}

		if !s.nowFn().Before(deadline) {
			return fmt.Errorf("ojt-worker health check timed out after %s", s.cfg.StartupTimeout)
		}

		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-mp.waitDone:
			timer.Stop()
			return fmt.Errorf("ojt-worker exited during startup: %v", mp.waitErr)
		case <-timer.C:
		}
	}
}

func (s *OpenJTalkSupervisor) probeHealth(ctx context.Context) bool {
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

func (s *OpenJTalkSupervisor) stopProcess(mp *managedProcess, sendUnload bool) {
	s.stopProcessWithCtx(context.Background(), mp, sendUnload)
}

func (s *OpenJTalkSupervisor) stopProcessWithCtx(ctx context.Context, mp *managedProcess, sendUnload bool) {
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

func (s *OpenJTalkSupervisor) recordFailureLocked() {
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
