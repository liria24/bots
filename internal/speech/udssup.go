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
	"sync/atomic"
	"time"
)

const (
	defaultHealthPollInterval  = 25 * time.Millisecond
	defaultStartupTimeout      = 5 * time.Second
	defaultUnloadTimeout       = 2 * time.Second
	defaultKillGrace           = 3 * time.Second
	defaultInitialCrashBackoff = 1 * time.Second
	defaultMaxCrashBackoff     = 30 * time.Second
	stderrRingCapacity         = 16 * 1024
)

// ErrSupervisorClosed is returned when EnsureRunning is called after Supervisor.Shutdown.
var ErrSupervisorClosed = errors.New("speech: voicevox supervisor closed")

// SupervisorState enumerates the 4-state lifecycle of a managed UDS subprocess.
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

// ProcessRuntimeMetrics captures live sleep-safe metrics from an already-running subprocess.
type ProcessRuntimeMetrics struct {
	Running      bool
	PID          int
	RSSMB        float64
	LoadedSlots  int
	Evictions    uint64
	HasEvictions bool
}

// ProcessMetricsSource exposes sleep-safe metrics without waking stopped worker processes.
type ProcessMetricsSource interface {
	IsRunning() bool
	RuntimeMetrics(ctx context.Context, readRSS func(pid int) (float64, error)) ProcessRuntimeMetrics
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

type udsProcessSpec struct {
	componentName       string
	binaryName          string
	binaryPath          string
	socketPath          string
	defaultSockDir      string
	defaultSockFile     string
	cacheDirFn          func() string
	stopGrace           time.Duration
	startupTimeout      time.Duration
	healthPollInterval  time.Duration
	initialCrashBackoff time.Duration
	maxCrashBackoff     time.Duration
	killGrace           time.Duration
	maxIdleConns        int
	maxIdleConnsPerHost int
	httpTimeout         time.Duration
	euidFn              func() int
	testArgs            []string
	buildEnv            func() []string
	onReadyFn           func() func(ctx context.Context)
	onExitFn            func() func()
}

type udsProcessSupervisor struct {
	spec       udsProcessSpec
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

func (s *udsProcessSupervisor) init(spec udsProcessSpec, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	if spec.startupTimeout <= 0 {
		spec.startupTimeout = defaultStartupTimeout
	}
	if spec.healthPollInterval <= 0 {
		spec.healthPollInterval = defaultHealthPollInterval
	}
	if spec.initialCrashBackoff <= 0 {
		spec.initialCrashBackoff = defaultInitialCrashBackoff
	}
	if spec.maxCrashBackoff <= 0 {
		spec.maxCrashBackoff = defaultMaxCrashBackoff
	}
	if spec.killGrace <= 0 {
		spec.killGrace = defaultKillGrace
	}
	if spec.euidFn == nil {
		spec.euidFn = currentEUID
	}
	if spec.maxIdleConns <= 0 {
		spec.maxIdleConns = 4
	}
	if spec.maxIdleConnsPerHost <= 0 {
		spec.maxIdleConnsPerHost = 2
	}

	s.spec = spec
	s.logger = logger.With(slog.String("component", spec.componentName))
	s.nowFn = time.Now
	s.state = StateStopped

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
		MaxIdleConns:        spec.maxIdleConns,
		MaxIdleConnsPerHost: spec.maxIdleConnsPerHost,
		IdleConnTimeout:     30 * time.Second,
	}
	s.transport = tr
	s.httpClient = &http.Client{
		Timeout:   spec.httpTimeout,
		Transport: tr,
	}
}

func (s *udsProcessSupervisor) shouldDropPrivileges() bool {
	return s.spec.euidFn() == 0
}

// ResolvedSocketPath returns the UNIX domain socket path for the current effective UID.
func (s *udsProcessSupervisor) ResolvedSocketPath() string {
	if p := strings.TrimSpace(s.spec.socketPath); p != "" {
		return p
	}
	euid := s.spec.euidFn()
	if euid == 0 {
		return "/run/" + s.spec.defaultSockDir + "/" + s.spec.defaultSockFile
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("bots-%s-%d", s.spec.defaultSockDir, euid), "run", s.spec.defaultSockFile)
}

// ResolvedSocketMode returns "0660" when dropping from root to UID 10001/GID 0, else "0600".
func (s *udsProcessSupervisor) ResolvedSocketMode() string {
	if s.shouldDropPrivileges() {
		return "0660"
	}
	return "0600"
}

func (s *udsProcessSupervisor) buildCommandWithEnv(ctx context.Context, args, env []string) *exec.Cmd {
	var cmd *exec.Cmd
	if ctx != nil {
		cmd = exec.CommandContext(ctx, s.spec.binaryPath, args...)
	} else {
		cmd = exec.Command(s.spec.binaryPath, args...)
	}
	cmd.Env = env
	configureChildProcAttr(cmd, s.shouldDropPrivileges())
	return cmd
}

// HTTPClient returns the shared UNIX-socket HTTP client.
func (s *udsProcessSupervisor) HTTPClient() *http.Client {
	return s.httpClient
}

// CloseIdleConnections discards any cached HTTP keep-alive connections to the UNIX socket.
func (s *udsProcessSupervisor) CloseIdleConnections() {
	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
}

// State returns the current lifecycle state.
func (s *udsProcessSupervisor) State() SupervisorState {
	s.mu.Lock()
	st := s.state
	s.mu.Unlock()
	return st
}

// IsRunning reports whether a worker subprocess is currently healthy and running.
func (s *udsProcessSupervisor) IsRunning() bool {
	s.mu.Lock()
	ok := s.state == StateRunning && s.proc != nil
	s.mu.Unlock()
	return ok
}

// PID returns the OS process ID of the running subprocess, or 0 when stopped.
func (s *udsProcessSupervisor) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateRunning || s.proc == nil || s.proc.cmd == nil || s.proc.cmd.Process == nil {
		return 0
	}
	return s.proc.cmd.Process.Pid
}

// RuntimeMetrics reads live RSS only when the worker is already running (never wakes it).
func (s *udsProcessSupervisor) RuntimeMetrics(_ context.Context, readRSS func(pid int) (float64, error)) ProcessRuntimeMetrics {
	if s == nil || !s.IsRunning() {
		return ProcessRuntimeMetrics{}
	}
	pid := s.PID()
	var rss float64
	if pid > 0 && readRSS != nil {
		if r, err := readRSS(pid); err == nil && r > 0 {
			rss = r
		}
	}
	return ProcessRuntimeMetrics{
		Running: true,
		PID:     pid,
		RSSMB:   rss,
	}
}

// EnsureRunning guarantees a healthy subprocess is listening on the UNIX socket.
func (s *udsProcessSupervisor) EnsureRunning(ctx context.Context) error {
	_, err := s.ensureRunningGen(ctx)
	return err
}

func (s *udsProcessSupervisor) ensureRunningGen(ctx context.Context) (uint64, error) {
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

func (s *udsProcessSupervisor) releaseStartWaiter(attempt *startAttempt) {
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

func (s *udsProcessSupervisor) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

// RecoverFromError handles a retryable socket error or 503 worker_draining returned by failedGen,
// waiting for the draining/dying child to fully exit before spawning a fresh generation.
func (s *udsProcessSupervisor) RecoverFromError(ctx context.Context, failedGen uint64) error {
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

// ScheduleStop arms the 0-VC debounce timer to gracefully unload and terminate the worker.
func (s *udsProcessSupervisor) ScheduleStop() {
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
	s.stopTimer = time.AfterFunc(s.spec.stopGrace, func() {
		s.executeScheduledStop(gen)
	})
}

// CancelScheduledStop cancels a pending 0-VC debounce stop timer.
func (s *udsProcessSupervisor) CancelScheduledStop() {
	s.mu.Lock()
	s.cancelStopTimerLocked()
	s.mu.Unlock()
}

// TryStopIfRunning gracefully unloads and stops the running worker immediately.
// Returns true if a running worker was stopped (or waited on while stopping).
func (s *udsProcessSupervisor) TryStopIfRunning(ctx context.Context) bool {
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

func (s *udsProcessSupervisor) cancelStopTimerLocked() {
	s.stopTimerGen++
	if s.stopTimer != nil {
		s.stopTimer.Stop()
		s.stopTimer = nil
	}
}

func (s *udsProcessSupervisor) executeScheduledStop(timerGen uint64) {
	s.mu.Lock()
	if s.closed || s.stopTimerGen != timerGen {
		s.mu.Unlock()
		return
	}
	if s.state == StateStarting || s.state == StateStopping {
		s.stopTimer = time.AfterFunc(s.spec.stopGrace, func() {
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

// Shutdown permanently closes the supervisor and stops any active worker subprocess.
func (s *udsProcessSupervisor) Shutdown(ctx context.Context) error {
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
			killProcessBestEffort(s.activeProc())
			s.CloseIdleConnections()
			return ctx.Err()
		}
	}

	s.CloseIdleConnections()
	return nil
}

func (s *udsProcessSupervisor) activeProc() *managedProcess {
	s.mu.Lock()
	mp := s.proc
	s.mu.Unlock()
	return mp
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

func (s *udsProcessSupervisor) runStartup(attempt *startAttempt, attemptCtx context.Context, gen uint64) {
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

	s.logger.Info(s.spec.binaryName+" worker ready",
		slog.Uint64("gen", mp.gen),
		slog.Int("pid", mp.cmd.Process.Pid),
		slog.String("socket", s.ResolvedSocketPath()),
	)
	if s.spec.onReadyFn != nil {
		if onReady := s.spec.onReadyFn(); onReady != nil {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), policyApplyTimeout)
				defer cancel()
				onReady(ctx)
			}()
		}
	}
}

func (s *udsProcessSupervisor) spawnProcess(gen uint64) (*managedProcess, error) {
	sockPath := s.ResolvedSocketPath()
	cacheDir := ""
	if s.spec.cacheDirFn != nil {
		cacheDir = s.spec.cacheDirFn()
	}
	if err := prepareRuntimeDirs(sockPath, cacheDir, s.shouldDropPrivileges()); err != nil {
		return nil, fmt.Errorf("prepare %s runtime dirs: %w", s.spec.defaultSockDir, err)
	}

	childR, parentW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create %s lifetime pipe: %w", s.spec.defaultSockDir, err)
	}

	var env []string
	if s.spec.buildEnv != nil {
		env = s.spec.buildEnv()
	}
	cmd := s.buildCommandWithEnv(nil, s.spec.testArgs, env)
	cmd.Stdin = childR
	stderrBuf := newStderrRingBuffer(stderrRingCapacity)
	cmd.Stderr = stderrBuf
	cmd.Stdout = io.Discard

	if err := cmd.Start(); err != nil {
		_ = childR.Close()
		_ = parentW.Close()
		return nil, fmt.Errorf("start %s (%s): %w", s.spec.binaryName, s.spec.binaryPath, err)
	}
	// Close the read end in the parent immediately so EOF fires when parentW closes or parent dies.
	_ = childR.Close()

	return &managedProcess{
		gen:      gen,
		cmd:      cmd,
		parentW:  parentW,
		stderr:   stderrBuf,
		waitDone: make(chan struct{}),
	}, nil
}

func (s *udsProcessSupervisor) waitLoop(mp *managedProcess) {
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
		s.logger.Warn(s.spec.binaryName+" worker exited unexpectedly",
			slog.Uint64("gen", mp.gen),
			slog.Any("err", err),
			slog.String("stderr_tail", strings.TrimSpace(mp.stderr.String())),
		)
	} else if fireExit {
		s.logger.Info(s.spec.binaryName+" worker exited",
			slog.Uint64("gen", mp.gen),
			slog.Any("err", err),
		)
	}
	if fireExit && s.spec.onExitFn != nil {
		if onExit := s.spec.onExitFn(); onExit != nil {
			onExit()
		}
	}
}

func (s *udsProcessSupervisor) waitForHealthy(ctx context.Context, mp *managedProcess) error {
	deadline := s.nowFn().Add(s.spec.startupTimeout)
	poll := s.spec.healthPollInterval
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-mp.waitDone:
			return fmt.Errorf("%s exited during startup: %v", s.spec.binaryName, mp.waitErr)
		default:
		}

		if s.probeHealth(ctx) {
			return nil
		}

		if !s.nowFn().Before(deadline) {
			return fmt.Errorf("%s health check timed out after %s", s.spec.binaryName, s.spec.startupTimeout)
		}

		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-mp.waitDone:
			timer.Stop()
			return fmt.Errorf("%s exited during startup: %v", s.spec.binaryName, mp.waitErr)
		case <-timer.C:
		}
	}
}

func (s *udsProcessSupervisor) probeHealth(ctx context.Context) bool {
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

func (s *udsProcessSupervisor) stopProcess(mp *managedProcess, sendUnload bool) {
	s.stopProcessWithCtx(context.Background(), mp, sendUnload)
}

func (s *udsProcessSupervisor) stopProcessWithCtx(ctx context.Context, mp *managedProcess, sendUnload bool) {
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

	grace := s.spec.killGrace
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

func (s *udsProcessSupervisor) recordFailureLocked() {
	s.crashCount++
	delay := s.spec.initialCrashBackoff
	for i := 1; i < s.crashCount; i++ {
		delay *= 2
		if delay >= s.spec.maxCrashBackoff {
			delay = s.spec.maxCrashBackoff
			break
		}
	}
	if delay > s.spec.maxCrashBackoff {
		delay = s.spec.maxCrashBackoff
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
