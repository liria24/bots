package platform

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type fakeModule struct {
	name         string
	startFn      func(context.Context) error
	shutdownCall atomic.Bool
	healthy      atomic.Bool
}

func (m *fakeModule) Name() string { return m.name }
func (m *fakeModule) Start(ctx context.Context) error {
	m.healthy.Store(true)
	defer m.healthy.Store(false)
	return m.startFn(ctx)
}
func (m *fakeModule) Shutdown(_ context.Context) error {
	m.shutdownCall.Store(true)
	return nil
}
func (m *fakeModule) Healthy() bool { return m.healthy.Load() }

func TestSupervisorPanicIsolationAndShutdown(t *testing.T) {
	var panicCount atomic.Int32
	healthyStarted := make(chan struct{}, 1)

	panicker := &fakeModule{
		name: "panicker",
		startFn: func(ctx context.Context) error {
			if panicCount.Add(1) == 1 {
				panic("boom")
			}
			<-ctx.Done()
			return nil
		},
	}

	steady := &fakeModule{
		name: "steady",
		startFn: func(ctx context.Context) error {
			select {
			case healthyStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil
		},
	}

	sup := NewSupervisor(nil, []Module{panicker, steady},
		WithRestartBackoff(10*time.Millisecond, 50*time.Millisecond),
		WithShutdownTimeout(time.Second),
	)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- sup.Run(ctx)
	}()

	<-healthyStarted
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := sup.HealthSnapshot()
		if snap["steady"] && snap["panicker"] && panicCount.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	snap := sup.HealthSnapshot()
	if !snap["steady"] {
		t.Fatalf("expected steady module to remain healthy, got %+v", snap)
	}
	if !snap["panicker"] || panicCount.Load() < 2 {
		t.Fatalf("expected panicker to recover and restart, count=%d snap=%+v", panicCount.Load(), snap)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("supervisor Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not shut down in time")
	}

	if !panicker.shutdownCall.Load() || !steady.shutdownCall.Load() {
		t.Fatal("expected Shutdown called on all modules")
	}
}
