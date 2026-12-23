package speech

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runOpenJTalkHelperProcess() {
	sockPath := os.Getenv("OJT_UNIX_SOCKET")
	if sockPath == "" {
		_, _ = os.Stderr.WriteString("missing OJT_UNIX_SOCKET\n")
		os.Exit(1)
	}
	_ = os.MkdirAll(filepath.Dir(sockPath), 0o700)
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_, _ = os.Stderr.WriteString("listen unix: " + err.Error() + "\n")
		os.Exit(1)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()

	if pidLog := os.Getenv("TEST_OJT_PID_LOG"); pidLog != "" {
		if f, fErr := os.OpenFile(pidLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); fErr == nil {
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
			_ = f.Close()
		}
	}

	stopCh := make(chan struct{})
	var stopOnce sync.Once
	triggerStop := func() {
		stopOnce.Do(func() { close(stopCh) })
	}

	var draining atomic.Bool
	var sawSynth atomic.Bool
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	if idleStr := strings.TrimSpace(os.Getenv("TEST_OJT_IDLE_EXIT_MS")); idleStr != "" {
		if idleMs, err := strconv.Atoi(idleStr); err == nil && idleMs > 0 {
			ttl := time.Duration(idleMs) * time.Millisecond
			go func() {
				ticker := time.NewTicker(15 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-stopCh:
						return
					case <-ticker.C:
						if sawSynth.Load() && time.Since(time.Unix(0, lastActivity.Load())) >= ttl {
							draining.Store(true)
							triggerStop()
							return
						}
					}
				}
			}()
		}
	}
	if strings.EqualFold(os.Getenv("OJT_WATCH_STDIN"), "true") {
		go func() {
			_, _ = io.ReadAll(os.Stdin)
			draining.Store(true)
			triggerStop()
		}()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if draining.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"worker_draining"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("POST /v1/tts", func(w http.ResponseWriter, _ *http.Request) {
		lastActivity.Store(time.Now().UnixNano())
		sawSynth.Store(true)
		if behFile := os.Getenv("TEST_OJT_TTS_BEHAVIOR"); behFile != "" {
			raw, _ := os.ReadFile(behFile)
			if strings.TrimSpace(string(raw)) == "503_once" {
				_ = os.Remove(behFile)
				w.Header().Set("Connection", "close")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"worker_draining"}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/x-length-prefixed-opus")
		_, _ = w.Write(makeDummyOpusLE32(2))
	})
	mux.HandleFunc("POST /v1/unload", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ExitWhenIdle bool `json:"exit_when_idle"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ExitWhenIdle {
			draining.Store(true)
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"exiting":true}`))
			go func() {
				time.Sleep(10 * time.Millisecond)
				triggerStop()
			}()
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"exiting":false}`))
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()

	<-stopCh
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	os.Exit(0)
}

func newTestOJTSupervisor(t *testing.T, extraEnv []string, stopGrace time.Duration) *OpenJTalkSupervisor {
	t.Helper()
	dir, err := os.MkdirTemp("", "ojttest-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	env := append([]string{"TEST_OJT_HELPER=1"}, platformBaseTestEnv()...)
	env = append(env, extraEnv...)

	return NewOpenJTalkSupervisor(OpenJTalkSupervisorConfig{
		BinaryPath:          os.Args[0],
		SocketPath:          filepath.Join(dir, "ojt.sock"),
		StopGrace:           stopGrace,
		StartupTimeout:      3 * time.Second,
		HealthPollInterval:  15 * time.Millisecond,
		InitialCrashBackoff: 80 * time.Millisecond,
		MaxCrashBackoff:     320 * time.Millisecond,
		KillGrace:           1 * time.Second,
		euidFn:              func() int { return 1000 },
		skipJemallocPreload: true,
		testEnv:             env,
	}, nil)
}

func TestOpenJTalkSupervisorEnvAllowlistAndPrivilegeConfig(t *testing.T) {
	secrets := map[string]string{
		"LIRIA_DISCORD_TOKEN":    "secret-liria",
		"TTS_DISCORD_TOKEN":      "secret-tts",
		"VRCITEMS_CLIENT_SECRET": "secret-client",
		"OAUTH_STATE_SECRET":     "secret-oauth",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}

	rootSup := NewOpenJTalkSupervisor(OpenJTalkSupervisorConfig{
		BinaryPath: DefaultOpenJTalkWorkerBin,
		euidFn:     func() int { return 0 },
	}, nil)
	if got := rootSup.ResolvedSocketPath(); got != "/run/openjtalk/openjtalk.sock" {
		t.Fatalf("unexpected root socket path: %q", got)
	}
	if got := rootSup.ResolvedSocketMode(); got != "0660" {
		t.Fatalf("unexpected root socket mode: %q", got)
	}
	envJoined := strings.Join(rootSup.BuildChildEnv(), "\n")
	for k, v := range secrets {
		if strings.Contains(envJoined, k+"=") || strings.Contains(envJoined, v) {
			t.Fatalf("secret %s leaked into ojt-worker env", k)
		}
	}
	for _, want := range []string{
		"LD_PRELOAD=libjemalloc.so.2",
		"MALLOC_CONF=background_thread:true,dirty_decay_ms:500,muzzy_decay_ms:0,narenas:1",
		"OJT_UNIX_SOCKET=/run/openjtalk/openjtalk.sock",
		"OJT_UNIX_SOCKET_MODE=0660",
		"OJT_WATCH_STDIN=true",
		"OJT_IDLE_EXIT_TTL=20s",
		"OJT_LRU_VOICES=2",
		"GOMEMLIMIT=32MiB",
	} {
		if !strings.Contains(envJoined, want) {
			t.Fatalf("ojt-worker env missing %q\nenv:\n%s", want, envJoined)
		}
	}
	assertCommandCredential(t, rootSup.buildCommand(nil, nil), true)

	nonRootSup := NewOpenJTalkSupervisor(OpenJTalkSupervisorConfig{
		BinaryPath: DefaultOpenJTalkWorkerBin,
		euidFn:     func() int { return 1000 },
	}, nil)
	if !strings.Contains(nonRootSup.ResolvedSocketPath(), "bots-openjtalk-1000") || nonRootSup.ResolvedSocketMode() != "0600" {
		t.Fatalf("unexpected non-root fallback: path=%q mode=%q", nonRootSup.ResolvedSocketPath(), nonRootSup.ResolvedSocketMode())
	}
	assertCommandCredential(t, nonRootSup.buildCommand(nil, nil), false)
}

func TestOpenJTalkProviderWorkerLifecycleRetryAndIdleExit(t *testing.T) {
	pidDir, err := os.MkdirTemp("", "ojtlog-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pidDir) })
	pidLog := filepath.Join(pidDir, "pids.log")
	behFile := filepath.Join(pidDir, "tts-beh.txt")

	sup := newTestOJTSupervisor(t, []string{
		"TEST_OJT_PID_LOG=" + pidLog,
		"TEST_OJT_TTS_BEHAVIOR=" + behFile,
		"TEST_OJT_IDLE_EXIT_MS=150",
	}, 200*time.Millisecond)
	p := NewOpenJTalkProvider(OpenJTalkConfig{
		supervisor: sup,
	}, nil)
	defer func() { _ = p.Shutdown(context.Background()) }()

	if !p.UsingWorker() || p.Supervisor() != sup {
		t.Fatal("expected OpenJTalkProvider using injected worker supervisor")
	}

	// 1. Concurrent SynthesizeRaw coalesces onto 1 spawned PID.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() {
			blob, sErr := p.SynthesizeRaw(context.Background(), SynthesisRequest{
				Provider: ProviderOpenJTalk,
				VoiceID:  "mei_normal",
				Text:     "テストです",
			})
			if sErr == nil && len(blob) == 0 {
				errs <- os.ErrInvalid
				return
			}
			errs <- sErr
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent worker SynthesizeRaw failed: %v", e)
		}
	}
	pids := readLines(pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected 1 spawned ojt-worker PID, got %v", pids)
	}

	// 2. 503 worker_draining retries ONCE and spawns a fresh worker.
	if err := os.WriteFile(behFile, []byte("503_once"), 0o600); err != nil {
		t.Fatal(err)
	}
	blob, err := p.SynthesizeRaw(context.Background(), SynthesisRequest{
		Provider: ProviderOpenJTalk,
		VoiceID:  "mei_happy",
		Text:     "リカバリテスト",
	})
	if err != nil || len(blob) == 0 {
		t.Fatalf("expected 503 retry recovery, got len=%d err=%v", len(blob), err)
	}
	if got := readLines(pidLog); len(got) != 2 {
		t.Fatalf("expected 2 PIDs after 503 restart, got %v", got)
	}

	// 3. CancelScheduledStop keeps worker alive; idle auto-exit returns to StateStopped.
	p.ScheduleStop()
	time.Sleep(40 * time.Millisecond)
	p.CancelScheduledStop()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sup.State() == StateStopped && !sup.IsRunning() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if sup.State() != StateStopped {
		t.Fatalf("expected idle auto-exit to stop worker, state=%s", sup.State())
	}
	if runtime.GOOS != "windows" {
		if lastPID, err := strconv.Atoi(readLines(pidLog)[1]); err == nil && isProcessAlive(lastPID) {
			t.Fatalf("expected idle-exited PID %d reaped", lastPID)
		}
	}
}

func TestOpenJTalkProviderTryEvictIfIdleFor(t *testing.T) {
	sup := newTestOJTSupervisor(t, nil, 2*time.Second)
	p := NewOpenJTalkProvider(OpenJTalkConfig{
		supervisor: sup,
	}, nil)
	defer func() { _ = p.Shutdown(context.Background()) }()

	// Stopped worker must not wake or report eviction.
	if p.TryEvictIfIdleFor(context.Background(), 10*time.Millisecond) {
		t.Fatal("expected TryEvictIfIdleFor=false when ojt-worker is not running")
	}

	if _, err := p.SynthesizeRaw(context.Background(), SynthesisRequest{
		VoiceID: "mei_normal",
		Text:    "退避テスト",
	}); err != nil {
		t.Fatalf("SynthesizeRaw: %v", err)
	}
	if !sup.IsRunning() {
		t.Fatal("expected ojt-worker running after synthesis")
	}

	// Within cooldown -> must NOT evict.
	if p.TryEvictIfIdleFor(context.Background(), 5*time.Second) {
		t.Fatal("expected TryEvictIfIdleFor=false while within minIdle")
	}
	if !sup.IsRunning() {
		t.Fatal("expected ojt-worker still running during cooldown")
	}

	// Past minIdle -> evicts cleanly and returns true.
	time.Sleep(30 * time.Millisecond)
	if !p.TryEvictIfIdleFor(context.Background(), 15*time.Millisecond) {
		t.Fatal("expected TryEvictIfIdleFor=true after minIdle elapsed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sup.IsRunning() {
		time.Sleep(15 * time.Millisecond)
	}
	if sup.IsRunning() {
		t.Fatal("expected ojt-worker stopped after TryEvictIfIdleFor")
	}
}
