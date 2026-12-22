package platform

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// ShutdownPriorityIngress stops HTTP ingress before workers and async dispatchers drain.
	ShutdownPriorityIngress = 10
	// ShutdownPriorityWorkers stops background pollers and voice pipelines after ingress closes.
	ShutdownPriorityWorkers = 20
	// ShutdownPriorityDispatcher drains outbound notifications and closes the primary gateway last.
	ShutdownPriorityDispatcher = 30
)

// ShutdownPriorityProvider allows a Module to declare its shutdown phase (lower numbers shut down first).
type ShutdownPriorityProvider interface {
	ShutdownPriority() int
}

// Module represents a long-running subsystem managed by the Supervisor.
type Module interface {
	Name() string
	Start(ctx context.Context) error
	Shutdown(ctx context.Context) error
	Healthy() bool
}

// Supervisor runs independent bot/server modules in isolated goroutines with
// panic recovery, exponential backoff restarts, and coordinated graceful shutdown.
type Supervisor struct {
	logger          *slog.Logger
	modules         []Module
	shutdownTimeout time.Duration
	initialBackoff  time.Duration
	maxBackoff      time.Duration

	mu       sync.RWMutex
	statuses map[string]bool
	stopped  atomic.Bool
}

// SupervisorOption configures Supervisor behavior.
type SupervisorOption func(*Supervisor)

// WithShutdownTimeout sets the maximum duration allowed for module shutdown.
func WithShutdownTimeout(d time.Duration) SupervisorOption {
	return func(s *Supervisor) {
		if d > 0 {
			s.shutdownTimeout = d
		}
	}
}

// WithRestartBackoff sets the initial and maximum backoff for module restarts.
func WithRestartBackoff(initial, max time.Duration) SupervisorOption {
	return func(s *Supervisor) {
		if initial > 0 {
			s.initialBackoff = initial
		}
		if max > 0 {
			s.maxBackoff = max
		}
	}
}

// NewSupervisor creates a Supervisor for the given modules.
func NewSupervisor(logger *slog.Logger, modules []Module, opts ...SupervisorOption) *Supervisor {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Supervisor{
		logger:          logger,
		modules:         append([]Module(nil), modules...),
		shutdownTimeout: 25 * time.Second,
		initialBackoff:  time.Second,
		maxBackoff:      30 * time.Second,
		statuses:        make(map[string]bool, len(modules)),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	for _, m := range modules {
		s.statuses[m.Name()] = false
	}
	return s
}

// Run starts all modules in isolated goroutines and blocks until ctx is cancelled,
// then gracefully shuts down modules in ascending ShutdownPriority phases within the drain timeout.
func (s *Supervisor) Run(ctx context.Context) error {
	tiers := make(map[int][]Module)
	var priorities []int
	for _, m := range s.modules {
		prio := moduleShutdownPriority(m)
		if _, exists := tiers[prio]; !exists {
			priorities = append(priorities, prio)
		}
		tiers[prio] = append(tiers[prio], m)
	}
	slices.Sort(priorities)

	type tierHandle struct {
		modules []Module
		cancel  context.CancelFunc
		wg      *sync.WaitGroup
	}
	handles := make(map[int]*tierHandle, len(priorities))
	for _, prio := range priorities {
		tierCtx, tierCancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		mods := tiers[prio]
		handles[prio] = &tierHandle{
			modules: mods,
			cancel:  tierCancel,
			wg:      &wg,
		}
		for _, m := range mods {
			mod := m
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.superviseModule(ctx, tierCtx, mod)
			}()
		}
	}

	<-ctx.Done()
	s.stopped.Store(true)

	finalDeadline := time.Now().Add(s.shutdownTimeout)
	reserve := min(5*time.Second, s.shutdownTimeout/3)
	drainCtx, cancel := context.WithDeadline(context.Background(), finalDeadline)
	defer cancel()

	var shutdownErrs []error
	var errMu sync.Mutex

	for ti, prio := range priorities {
		h := handles[prio]
		tierCtx := drainCtx
		var tierCancel context.CancelFunc
		if len(priorities) > 1 && ti < len(priorities)-1 && reserve > 0 {
			earlierDeadline := finalDeadline.Add(-reserve)
			if earlierDeadline.After(time.Now()) {
				tierCtx, tierCancel = context.WithDeadline(drainCtx, earlierDeadline)
			}
		}
		var shutdownWG sync.WaitGroup
		for _, m := range h.modules {
			mod := m
			shutdownWG.Add(1)
			go func() {
				defer shutdownWG.Done()
				defer func() {
					if r := recover(); r != nil {
						s.logger.Error("module panicked during shutdown",
							slog.String("module", mod.Name()),
							slog.Any("panic", r),
							slog.String("stack", string(debug.Stack())),
						)
					}
				}()
				if err := mod.Shutdown(tierCtx); err != nil {
					errMu.Lock()
					shutdownErrs = append(shutdownErrs, fmt.Errorf("%s shutdown: %w", mod.Name(), err))
					errMu.Unlock()
				}
			}()
		}
		shutdownWG.Wait()
		if tierCancel != nil {
			tierCancel()
		}
		h.cancel()
		h.wg.Wait()
	}

	return errors.Join(shutdownErrs...)
}

func moduleShutdownPriority(m Module) int {
	if p, ok := m.(ShutdownPriorityProvider); ok {
		return p.ShutdownPriority()
	}
	return ShutdownPriorityWorkers
}

func (s *Supervisor) superviseModule(rootCtx, tierCtx context.Context, mod Module) {
	backoff := s.initialBackoff
	for {
		if rootCtx.Err() != nil || tierCtx.Err() != nil || s.stopped.Load() {
			s.setRunning(mod.Name(), false)
			return
		}

		startTime := time.Now()
		err := s.runOnce(tierCtx, mod)
		s.setRunning(mod.Name(), false)

		if rootCtx.Err() != nil || tierCtx.Err() != nil || s.stopped.Load() {
			return
		}

		if err == nil {
			s.logger.Info("module exited cleanly; restarting", slog.String("module", mod.Name()))
		} else {
			s.logger.Error("module exited with error; restarting",
				slog.String("module", mod.Name()),
				slog.Any("err", err),
				slog.Duration("backoff", backoff),
			)
		}

		if time.Since(startTime) > time.Minute {
			backoff = s.initialBackoff
		}

		timer := time.NewTimer(backoff)
		select {
		case <-rootCtx.Done():
			timer.Stop()
			return
		case <-tierCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		backoff *= 2
		if backoff > s.maxBackoff {
			backoff = s.maxBackoff
		}
	}
}

func (s *Supervisor) runOnce(ctx context.Context, mod Module) (err error) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("recovered panic in module",
				slog.String("module", mod.Name()),
				slog.Any("panic", r),
				slog.String("stack", string(debug.Stack())),
			)
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	s.setRunning(mod.Name(), true)
	return mod.Start(ctx)
}

func (s *Supervisor) setRunning(name string, running bool) {
	s.mu.Lock()
	s.statuses[name] = running
	s.mu.Unlock()
}

// HealthSnapshot returns a map of module name -> current health status.
func (s *Supervisor) HealthSnapshot() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]bool, len(s.modules))
	for _, m := range s.modules {
		out[m.Name()] = s.statuses[m.Name()] && m.Healthy()
	}
	return out
}
