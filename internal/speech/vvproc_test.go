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

func runVoicevoxHelperProcess() {
	for _, arg := range os.Args[1:] {
		if arg == "--dump-speakers" {
			_, _ = os.Stdout.WriteString(`[
				{"name":"ずんだもん","speaker_uuid":"uuid-z","styles":[{"id":3,"name":"ノーマル","type":"streaming_talk"}]},
				{"name":"冥鳴ひまり","speaker_uuid":"uuid-h","styles":[{"id":14,"name":"ノーマル","type":"talk"},{"id":999,"name":"歌","type":"frame_decode"}]}
			]`)
			os.Exit(0)
		}
	}

	if os.Getenv("TEST_VV_MODE") == "crash" {
		_, _ = os.Stderr.WriteString("helper-crash-sentinel: failed to boot\n")
		os.Exit(2)
	}

	sockPath := os.Getenv("VV_UNIX_SOCKET")
	if sockPath == "" {
		_, _ = os.Stderr.WriteString("missing VV_UNIX_SOCKET\n")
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

	if pidLog := os.Getenv("TEST_VV_PID_LOG"); pidLog != "" {
		f, fErr := os.OpenFile(pidLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if fErr == nil {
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
	if idleStr := strings.TrimSpace(os.Getenv("TEST_VV_IDLE_EXIT_MS")); idleStr != "" {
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
	if strings.EqualFold(os.Getenv("VV_WATCH_STDIN"), "true") {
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
		if behFile := os.Getenv("TEST_VV_TTS_BEHAVIOR"); behFile != "" {
			raw, _ := os.ReadFile(behFile)
			mode := strings.TrimSpace(string(raw))
			switch mode {
			case "503_once":
				_ = os.Remove(behFile)
				w.Header().Set("Connection", "close")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"worker_draining","detail":"draining"}`))
				return
			case "429":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"pool_exhausted","detail":"busy"}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/x-length-prefixed-opus")
		_, _ = w.Write(makeDummyOpusLE32(2))
	})
	mux.HandleFunc("POST /v1/prewarm", func(w http.ResponseWriter, r *http.Request) {
		lastActivity.Store(time.Now().UnixNano())
		logPath := os.Getenv("TEST_VV_PREWARM_LOG")
		appendLog := func(line string) {
			if logPath == "" {
				return
			}
			if f, fErr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); fErr == nil {
				_, _ = f.WriteString(line + "\n")
				_ = f.Close()
			}
		}
		if delayStr := strings.TrimSpace(os.Getenv("TEST_VV_PREWARM_DELAY_MS")); delayStr != "" {
			if ms, cErr := strconv.Atoi(delayStr); cErr == nil && ms > 0 {
				appendLog("started")
				t := time.NewTimer(time.Duration(ms) * time.Millisecond)
				select {
				case <-r.Context().Done():
					t.Stop()
					appendLog("canceled")
					return
				case <-t.C:
				}
			}
		}
		appendLog("completed")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /v1/unload", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			All          bool `json:"all"`
			ExitWhenIdle bool `json:"exit_when_idle"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if unloadLog := os.Getenv("TEST_VV_UNLOAD_LOG"); unloadLog != "" {
			f, fErr := os.OpenFile(unloadLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if fErr == nil {
				_, _ = f.WriteString(strconv.FormatBool(req.All) + ":" + strconv.FormatBool(req.ExitWhenIdle) + "\n")
				_ = f.Close()
			}
		}
		if req.ExitWhenIdle {
			draining.Store(true)
			if delayFile := os.Getenv("TEST_VV_STOP_DELAY_MS"); delayFile != "" {
				if raw, rErr := os.ReadFile(delayFile); rErr == nil {
					if ms, cErr := strconv.Atoi(strings.TrimSpace(string(raw))); cErr == nil && ms > 0 {
						time.Sleep(time.Duration(ms) * time.Millisecond)
					}
				}
			}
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
	go func() {
		_ = srv.Serve(ln)
	}()

	<-stopCh
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	os.Exit(0)
}

func readLines(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func newTestHelperSupervisor(t *testing.T, extraEnv []string, stopGrace time.Duration) (*VoicevoxSupervisor, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vvtest-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	env := append([]string{"TEST_VV_HELPER=1"}, platformBaseTestEnv()...)
	env = append(env, extraEnv...)

	sup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath:          os.Args[0],
		SocketPath:          filepath.Join(dir, "vv.sock"),
		LazyCacheDir:        filepath.Join(dir, "cache"),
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
	return sup, dir
}

func TestVoicevoxSupervisorEnvAllowlistAndPrivilegeConfig(t *testing.T) {
	secrets := map[string]string{
		"LIRIA_DISCORD_TOKEN":    "secret-liria",
		"TTS_DISCORD_TOKEN":      "secret-tts",
		"VRCITEMS_DISCORD_TOKEN": "secret-vrc",
		"VRCITEMS_CLIENT_SECRET": "secret-client",
		"OAUTH_STATE_SECRET":     "secret-oauth",
		"OIDC_SERVICES_JSON":     `{"svc":"secret"}`,
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}

	rootSup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath: "/usr/local/bin/voicevox-go",
		euidFn:     func() int { return 0 },
	}, nil)
	if got := rootSup.ResolvedSocketPath(); got != "/run/voicevox/voicevox.sock" {
		t.Fatalf("unexpected root socket path: %q", got)
	}
	if got := rootSup.ResolvedCacheDir(); got != "/var/cache/voicevox/models" {
		t.Fatalf("unexpected root cache dir: %q", got)
	}
	if got := rootSup.ResolvedSocketMode(); got != "0660" {
		t.Fatalf("unexpected root socket mode: %q", got)
	}
	if got := rootSup.HTTPClient().Timeout; got != DefaultEmbeddedHTTPTimeout {
		t.Fatalf("unexpected embedded HTTP timeout: got %s, want %s", got, DefaultEmbeddedHTTPTimeout)
	}

	workerEnv := rootSup.BuildChildEnv(false)
	workerJoined := strings.Join(workerEnv, "\n")
	for k, v := range secrets {
		if strings.Contains(workerJoined, k+"=") || strings.Contains(workerJoined, v) {
			t.Fatalf("secret %s leaked into worker cmd.Env", k)
		}
	}
	for _, want := range []string{
		"LD_PRELOAD=libjemalloc.so.2",
		"MALLOC_CONF=background_thread:true,dirty_decay_ms:500,muzzy_decay_ms:0,narenas:2",
		"VV_UNIX_SOCKET=/run/voicevox/voicevox.sock",
		"VV_UNIX_SOCKET_MODE=0660",
		"VV_WATCH_STDIN=true",
		"VV_IDLE_EXIT_TTL=20s",
		"VV_LAZY_VVM_TIER=commercial",
		"VV_ACQUIRE_WAIT_TIMEOUT=6s",
		"VV_CPU_NUM_THREADS=1",
		"VV_BASE_SLOTS=1",
		"VV_MAX_SLOTS=2",
		"VV_BASE_IDLE_TTL=1m0s",
		"VV_BURST_IDLE_TTL=40s",
		"VV_MIN_DWELL_TTL=15s",
		"VV_UNCLAIMED_PREWARM_TTL=20s",
		"VV_MAX_RSS_MB=340",
		"VV_CORE_ORT_ARENA=disabled",
		"VV_CORE_GLOBAL_THREADS=0",
		"VV_CORE_TALK_ONLY=true",
		"VV_CORE_LAZY_JTALK=true",
		"VV_CORE_PURGE_JTALK_ON_EMPTY=true",
		"VV_CORE_DECODE_CHUNK_FRAMES=250",
		"VV_CORE_PURGE_ALLOCATOR=true",
		"VV_CORE_MMAP_VVM=true",
		"VV_CORE_ORT_MEM_PATTERN=true",
		"VV_CORE_ORT_FLUSH_TO_ZERO=true",
		"GOMEMLIMIT=96MiB",
	} {
		if !strings.Contains(workerJoined, want) {
			t.Fatalf("worker env missing %q\nenv:\n%s", want, workerJoined)
		}
	}
	if strings.Contains(workerJoined, "VV_CORE_ARENA_SHRINK=") {
		t.Fatalf("dead env VV_CORE_ARENA_SHRINK must not be emitted:\n%s", workerJoined)
	}
	assertCommandCredential(t, rootSup.buildCommand(nil, nil, false), true)

	// Threads=2 enables shared global thread pool matching VV_CPU_NUM_THREADS.
	sup2 := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath: "/usr/local/bin/voicevox-go",
		Threads:    2,
		euidFn:     func() int { return 0 },
	}, nil)
	env2 := strings.Join(sup2.BuildChildEnv(false), "\n")
	if !strings.Contains(env2, "VV_CPU_NUM_THREADS=2") || !strings.Contains(env2, "VV_CORE_GLOBAL_THREADS=2") {
		t.Fatalf("expected Threads=2 to emit VV_CPU_NUM_THREADS=2 and VV_CORE_GLOBAL_THREADS=2:\n%s", env2)
	}

	dumpEnv := rootSup.BuildChildEnv(true)
	dumpJoined := strings.Join(dumpEnv, "\n")
	if strings.Contains(dumpJoined, "LD_PRELOAD=") || strings.Contains(dumpJoined, "MALLOC_CONF=") {
		t.Fatalf("--dump-speakers env must omit jemalloc preload: %s", dumpJoined)
	}
	for k := range secrets {
		if strings.Contains(dumpJoined, k+"=") {
			t.Fatalf("secret %s leaked into --dump-speakers cmd.Env", k)
		}
	}

	nonRootSup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath: "/usr/local/bin/voicevox-go",
		euidFn:     func() int { return 1000 },
	}, nil)
	if !strings.Contains(nonRootSup.ResolvedSocketPath(), "bots-voicevox-1000") || nonRootSup.ResolvedSocketMode() != "0600" {
		t.Fatalf("unexpected non-root fallback: path=%q mode=%q", nonRootSup.ResolvedSocketPath(), nonRootSup.ResolvedSocketMode())
	}
	assertCommandCredential(t, nonRootSup.buildCommand(nil, nil, false), false)
}

func TestVoicevoxSupervisorLifecycleCoalescingStoppingAndRetries(t *testing.T) {
	pidDir, err := os.MkdirTemp("", "vvlog-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pidDir) })

	pidLog := filepath.Join(pidDir, "pids.log")
	unloadLog := filepath.Join(pidDir, "unload.log")
	delayFile := filepath.Join(pidDir, "delay.txt")
	behFile := filepath.Join(pidDir, "tts-beh.txt")

	sup, _ := newTestHelperSupervisor(t, []string{
		"TEST_VV_PID_LOG=" + pidLog,
		"TEST_VV_UNLOAD_LOG=" + unloadLog,
		"TEST_VV_STOP_DELAY_MS=" + delayFile,
		"TEST_VV_TTS_BEHAVIOR=" + behFile,
	}, 150*time.Millisecond)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	// 1. DumpSpeakers works without starting the server.
	styles, err := sup.DumpSpeakers(context.Background())
	if err != nil || len(styles) != 2 || styles[0].ID != 3 || styles[1].ID != 14 {
		t.Fatalf("DumpSpeakers unexpected: styles=%+v err=%v", styles, err)
	}
	if sup.IsRunning() {
		t.Fatal("DumpSpeakers must not leave supervisor running")
	}

	// 2. Concurrent EnsureRunning calls coalesce onto a single spawned PID.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			errs <- sup.EnsureRunning(context.Background())
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent EnsureRunning failed: %v", e)
		}
	}
	pids := readLines(pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected exactly 1 spawned child PID, got %v", pids)
	}
	firstPID, _ := strconv.Atoi(pids[0])

	// 3. CancelScheduledStop aborts a pending debounce stop.
	sup.ScheduleStop()
	time.Sleep(40 * time.Millisecond)
	sup.CancelScheduledStop()
	time.Sleep(220 * time.Millisecond)
	if !sup.IsRunning() {
		t.Fatal("expected CancelScheduledStop to keep child running")
	}

	// 4. Stopping -> EnsureRunning serializes strictly after old child exits.
	_ = os.WriteFile(delayFile, []byte("250"), 0o600)
	sup.ScheduleStop()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && sup.State() != StateStopping {
		time.Sleep(10 * time.Millisecond)
	}
	if sup.State() != StateStopping {
		t.Fatalf("expected supervisor in StateStopping, got %s", sup.State())
	}
	// While StateStopping is active, EnsureRunning must wait for exit and spawn a fresh PID.
	if err := sup.EnsureRunning(context.Background()); err != nil {
		t.Fatalf("EnsureRunning during Stopping failed: %v", err)
	}
	pids = readLines(pidLog)
	if len(pids) != 2 || pids[1] == pids[0] {
		t.Fatalf("expected new PID spawned after Stopping completed, got %v", pids)
	}
	if runtime.GOOS != "windows" && isProcessAlive(firstPID) {
		t.Fatalf("expected first child PID %d fully reaped", firstPID)
	}
	if unloads := readLines(unloadLog); len(unloads) == 0 || unloads[0] != "true:true" {
		t.Fatalf("expected /v1/unload {all:true,exit_when_idle:true}, got %v", unloads)
	}

	// 5. VoicevoxClient embedded mode: 503 worker_draining retries ONCE and recovers; 429 does NOT restart.
	vv := NewVoicevoxClient("", nil, nil, nil, WithVoicevoxSupervisor(sup))
	_ = os.WriteFile(behFile, []byte("503_once"), 0o600)
	if blob, err := vv.SynthesizeRaw(context.Background(), SynthesisRequest{Text: "リカバリ", StyleID: 3}); err != nil || len(blob) == 0 {
		t.Fatalf("expected 503 worker_draining recovery, got len=%d err=%v", len(blob), err)
	}
	pidsAfter503 := readLines(pidLog)
	if len(pidsAfter503) != 3 {
		t.Fatalf("expected child restart on 503 worker_draining (3 PIDs), got %v", pidsAfter503)
	}

	_ = os.WriteFile(behFile, []byte("429"), 0o600)
	if _, err := vv.SynthesizeRaw(context.Background(), SynthesisRequest{Text: "混雑", StyleID: 3}); err == nil {
		t.Fatal("expected 429 pool_exhausted error returned")
	}
	if got := readLines(pidLog); len(got) != 3 {
		t.Fatalf("429 pool_exhausted must NOT restart child, got PIDs %v", got)
	}
	_ = os.Remove(behFile)
	_ = os.Remove(delayFile)

	// 6. Shutdown stops child cleanly and leaves no zombie process.
	lastPID, _ := strconv.Atoi(pidsAfter503[len(pidsAfter503)-1])
	sCtx, sCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer sCancel()
	if err := sup.Shutdown(sCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if sup.IsRunning() || sup.State() != StateStopped {
		t.Fatalf("expected stopped after Shutdown, got state=%s", sup.State())
	}
	if runtime.GOOS != "windows" && isProcessAlive(lastPID) {
		t.Fatalf("expected child PID %d reaped after Shutdown", lastPID)
	}
}

func TestVoicevoxSupervisorCrashBackoffAndStderrTail(t *testing.T) {
	sup, _ := newTestHelperSupervisor(t, []string{"TEST_VV_MODE=crash"}, time.Second)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	err1 := sup.EnsureRunning(context.Background())
	if err1 == nil || !strings.Contains(err1.Error(), "helper-crash-sentinel") {
		t.Fatalf("expected startup error with stderr tail, got %v", err1)
	}

	start := time.Now()
	err2 := sup.EnsureRunning(context.Background())
	elapsed := time.Since(start)
	if err2 == nil {
		t.Fatal("expected second crash failure")
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("expected crash backoff delay >= 50ms, got %s", elapsed)
	}
}

func waitForSupervisorStopped(t *testing.T, sup *VoicevoxSupervisor, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if sup.State() == StateStopped && !sup.IsRunning() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for supervisor to stop; state=%s running=%v", sup.State(), sup.IsRunning())
}

func TestVoicevoxSupervisorScheduledStopSurvivesEnsureRunningWhileRunning(t *testing.T) {
	pidDir, err := os.MkdirTemp("", "vvlog-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pidDir) })
	pidLog := filepath.Join(pidDir, "pids.log")

	sup, _ := newTestHelperSupervisor(t, []string{"TEST_VV_PID_LOG=" + pidLog}, 180*time.Millisecond)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	if err := sup.EnsureRunning(context.Background()); err != nil {
		t.Fatalf("initial EnsureRunning: %v", err)
	}
	pids := readLines(pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected 1 PID, got %v", pids)
	}
	pid, _ := strconv.Atoi(pids[0])

	// Schedule stop while running, then call EnsureRunning before StopGrace expires (no CancelScheduledStop).
	sup.ScheduleStop()
	time.Sleep(20 * time.Millisecond)
	if err := sup.EnsureRunning(context.Background()); err != nil {
		t.Fatalf("EnsureRunning during armed stop timer: %v", err)
	}

	waitForSupervisorStopped(t, sup, 2*time.Second)
	if got := readLines(pidLog); len(got) != 1 {
		t.Fatalf("expected still 1 PID spawned, got %v", got)
	}
	if runtime.GOOS != "windows" && isProcessAlive(pid) {
		t.Fatalf("expected child PID %d reaped after StopGrace", pid)
	}
}

func TestVoicevoxSupervisorScheduledStopFromStoppedStopsDelayedStart(t *testing.T) {
	pidDir, err := os.MkdirTemp("", "vvlog-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pidDir) })
	pidLog := filepath.Join(pidDir, "pids.log")

	sup, _ := newTestHelperSupervisor(t, []string{"TEST_VV_PID_LOG=" + pidLog}, 180*time.Millisecond)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	if sup.State() != StateStopped {
		t.Fatalf("expected initial StateStopped, got %s", sup.State())
	}

	// Simulate /join followed immediately by /leave while still StateStopped, then delayed Prewarm.
	sup.ScheduleStop()
	if err := sup.EnsureRunning(context.Background()); err != nil {
		t.Fatalf("delayed EnsureRunning: %v", err)
	}
	pids := readLines(pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected 1 PID spawned, got %v", pids)
	}
	pid, _ := strconv.Atoi(pids[0])

	// Without CancelScheduledStop, StopGrace must still stop the delayed child.
	waitForSupervisorStopped(t, sup, 3*time.Second)
	if runtime.GOOS != "windows" && isProcessAlive(pid) {
		t.Fatalf("expected delayed child PID %d reaped after StopGrace", pid)
	}
}

func TestVoicevoxSupervisorScheduledStopDuringStoppingReevaluatesRespawn(t *testing.T) {
	pidDir, err := os.MkdirTemp("", "vvlog-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pidDir) })
	pidLog := filepath.Join(pidDir, "pids.log")
	delayFile := filepath.Join(pidDir, "delay.txt")

	sup, _ := newTestHelperSupervisor(t, []string{
		"TEST_VV_PID_LOG=" + pidLog,
		"TEST_VV_STOP_DELAY_MS=" + delayFile,
	}, 150*time.Millisecond)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	if err := sup.EnsureRunning(context.Background()); err != nil {
		t.Fatalf("initial EnsureRunning: %v", err)
	}
	if err := os.WriteFile(delayFile, []byte("200"), 0o600); err != nil {
		t.Fatalf("write delayFile: %v", err)
	}
	sup.ScheduleStop()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && sup.State() != StateStopping {
		time.Sleep(10 * time.Millisecond)
	}
	if sup.State() != StateStopping {
		t.Fatalf("expected StateStopping, got %s", sup.State())
	}

	// Re-arm stop while StateStopping, then let EnsureRunning respawn Child #2.
	sup.ScheduleStop()
	if err := sup.EnsureRunning(context.Background()); err != nil {
		t.Fatalf("EnsureRunning during StateStopping: %v", err)
	}
	pids := readLines(pidLog)
	if len(pids) != 2 || pids[0] == pids[1] {
		t.Fatalf("expected 2 distinct PIDs, got %v", pids)
	}
	secondPID, _ := strconv.Atoi(pids[1])
	_ = os.Remove(delayFile)

	// Without CancelScheduledStop, Child #2 must be stopped when the re-evaluated timer fires.
	waitForSupervisorStopped(t, sup, 3*time.Second)
	if runtime.GOOS != "windows" && isProcessAlive(secondPID) {
		t.Fatalf("expected second child PID %d reaped after StopGrace", secondPID)
	}
}

func TestVoicevoxSupervisorIdleAutoExitAndColdStartRecovery(t *testing.T) {
	pidDir, err := os.MkdirTemp("", "vvlog-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pidDir) })
	pidLog := filepath.Join(pidDir, "pids.log")

	var exitCalls atomic.Int32
	sup, _ := newTestHelperSupervisor(t, []string{
		"TEST_VV_PID_LOG=" + pidLog,
		"TEST_VV_IDLE_EXIT_MS=120",
	}, 2*time.Second)
	sup.cfg.OnExit = func() {
		exitCalls.Add(1)
	}
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	vv := NewVoicevoxClient("", nil, nil, nil, WithVoicevoxSupervisor(sup))

	// 1. Initial synthesis spawns PID #1.
	blob1, err := vv.SynthesizeRaw(context.Background(), SynthesisRequest{Text: "初回テスト", StyleID: 3})
	if err != nil || len(blob1) == 0 {
		t.Fatalf("initial SynthesizeRaw failed: len=%d err=%v", len(blob1), err)
	}
	pids := readLines(pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected 1 PID after initial synth, got %v", pids)
	}
	firstPID, _ := strconv.Atoi(pids[0])

	// 2. Wait for helper idle auto-exit (exit 0) and confirm supervisor returns to StateStopped without crash backoff.
	waitForSupervisorStopped(t, sup, 2*time.Second)
	if exitCalls.Load() != 1 {
		t.Fatalf("expected OnExit called once after idle auto-exit, got %d", exitCalls.Load())
	}
	if runtime.GOOS != "windows" && isProcessAlive(firstPID) {
		t.Fatalf("expected idle-exited PID %d reaped", firstPID)
	}
	sup.mu.Lock()
	crashCount := sup.crashCount
	backoff := sup.nextStartAllowed
	sup.mu.Unlock()
	if crashCount != 0 || !backoff.IsZero() {
		t.Fatalf("clean idle auto-exit must not trigger crash backoff: crashCount=%d backoff=%v", crashCount, backoff)
	}

	// 3. Subsequent synthesis cold-starts PID #2 seamlessly without backoff delay.
	start := time.Now()
	blob2, err := vv.SynthesizeRaw(context.Background(), SynthesisRequest{Text: "復帰テスト", StyleID: 3})
	if err != nil || len(blob2) == 0 {
		t.Fatalf("cold-start recovery SynthesizeRaw failed: len=%d err=%v", len(blob2), err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cold-start recovery took unexpectedly long: %s", elapsed)
	}
	pids = readLines(pidLog)
	if len(pids) != 2 || pids[0] == pids[1] {
		t.Fatalf("expected distinct PID #2 after cold-start recovery, got %v", pids)
	}
}

func TestVoicevoxSupervisorDelayedPrewarmCanceledOnZeroVCStopsAfterGrace(t *testing.T) {
	pidDir, err := os.MkdirTemp("", "vvlog-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pidDir) })
	pidLog := filepath.Join(pidDir, "pids.log")
	prewarmLog := filepath.Join(pidDir, "prewarm.log")

	sup, _ := newTestHelperSupervisor(t, []string{
		"TEST_VV_PID_LOG=" + pidLog,
		"TEST_VV_PREWARM_DELAY_MS=2000",
		"TEST_VV_PREWARM_LOG=" + prewarmLog,
	}, 150*time.Millisecond)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	vv := NewVoicevoxClient("", nil, nil, nil, WithVoicevoxSupervisor(sup))
	if err := sup.EnsureRunning(context.Background()); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	pids := readLines(pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected 1 PID, got %v", pids)
	}
	pid, _ := strconv.Atoi(pids[0])

	pCtx, pCancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- vv.Prewarm(pCtx, []int{3}, true)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if lines := readLines(prewarmLog); len(lines) > 0 && lines[0] == "started" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lines := readLines(prewarmLog); len(lines) == 0 || lines[0] != "started" {
		t.Fatalf("expected prewarm request started, got log %v", lines)
	}

	// Simulate 0-VC transition: cancel in-flight prewarm and arm ScheduleStop.
	pCancel()
	sup.ScheduleStop()

	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Fatalf("expected prewarm canceled error, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("expected canceled prewarm to return promptly")
	}

	waitForSupervisorStopped(t, sup, 2*time.Second)
	if runtime.GOOS != "windows" && isProcessAlive(pid) {
		t.Fatalf("expected child PID %d reaped after StopGrace", pid)
	}
}

func TestSupervisorWaiterRefcountCancelsStartupWithoutBackoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("helper UNIX socket startup test runs on Linux/Unix")
	}
	sup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath:          os.Args[0],
		SocketPath:          filepath.Join(t.TempDir(), "vv.sock"),
		LazyCacheDir:        filepath.Join(t.TempDir(), "cache"),
		StartupTimeout:      5 * time.Second,
		HealthPollInterval:  10 * time.Millisecond,
		InitialCrashBackoff: 10 * time.Second,
		MaxCrashBackoff:     30 * time.Second,
		KillGrace:           500 * time.Millisecond,
		euidFn:              func() int { return 1000 },
		skipJemallocPreload: true,
		testEnv:             append(platformBaseTestEnv(), "TEST_VV_HELPER=1"),
	}, nil)
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sup.Shutdown(sCtx)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- sup.EnsureRunning(ctx)
	}()
	cancel()

	if err := <-errCh; err == nil {
		t.Fatal("expected EnsureRunning canceled")
	}
	waitForSupervisorStopped(t, sup, 3*time.Second)

	sup.mu.Lock()
	crashCount := sup.crashCount
	backoff := sup.nextStartAllowed
	sup.mu.Unlock()
	if crashCount != 0 || !backoff.IsZero() {
		t.Fatalf("waiter-only cancel must not record crash backoff: crashCount=%d nextStartAllowed=%v", crashCount, backoff)
	}
}

func TestSupervisorShutdownExpiredContextKillsProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("helper UNIX socket shutdown test runs on Linux/Unix")
	}
	pidLog := filepath.Join(t.TempDir(), "pids.log")
	sup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath:          os.Args[0],
		SocketPath:          filepath.Join(t.TempDir(), "vv.sock"),
		LazyCacheDir:        filepath.Join(t.TempDir(), "cache"),
		StartupTimeout:      5 * time.Second,
		HealthPollInterval:  10 * time.Millisecond,
		KillGrace:           5 * time.Second,
		euidFn:              func() int { return 1000 },
		skipJemallocPreload: true,
		testEnv:             append(platformBaseTestEnv(), "TEST_VV_HELPER=1", "TEST_VV_PID_LOG="+pidLog),
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sup.EnsureRunning(ctx); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	pids := readLines(pidLog)
	if len(pids) != 1 {
		t.Fatalf("expected 1 pid, got %v", pids)
	}
	pid, _ := strconv.Atoi(pids[0])

	// Already-expired Shutdown ctx must still best-effort kill the child process.
	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	_ = sup.Shutdown(expiredCtx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && isProcessAlive(pid) {
		time.Sleep(15 * time.Millisecond)
	}
	if isProcessAlive(pid) {
		t.Fatalf("expected child PID %d killed even when Shutdown ctx is expired", pid)
	}
}

func TestVoicevoxSupervisorFastExitReturnsToStoppedWithoutLivelock(t *testing.T) {
	sup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath:          os.Args[0],
		SocketPath:          filepath.Join(t.TempDir(), "vv-crash.sock"),
		LazyCacheDir:        filepath.Join(t.TempDir(), "cache"),
		StartupTimeout:      2 * time.Second,
		HealthPollInterval:  10 * time.Millisecond,
		InitialCrashBackoff: 5 * time.Millisecond,
		MaxCrashBackoff:     10 * time.Millisecond,
		euidFn:              func() int { return 1000 },
		skipJemallocPreload: true,
		testEnv:             append(platformBaseTestEnv(), "TEST_VV_HELPER=1", "TEST_VV_MODE=crash"),
	}, nil)
	defer func() { _ = sup.Shutdown(context.Background()) }()

	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := sup.EnsureRunning(ctx)
		cancel()
		if err == nil {
			t.Fatalf("attempt %d: expected startup failure for crashing child", i+1)
		}
		if st := sup.State(); st != StateStopped {
			t.Fatalf("attempt %d: expected StateStopped after fast child exit, got %s", i+1, st)
		}
	}
}

func TestVoicevoxSupervisorWaiterOnCanceledAttemptRetriesCleanly(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "vvtest-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{
		BinaryPath:          os.Args[0],
		SocketPath:          filepath.Join(sockDir, "vv.sock"),
		LazyCacheDir:        filepath.Join(t.TempDir(), "cache"),
		StartupTimeout:      3 * time.Second,
		HealthPollInterval:  10 * time.Millisecond,
		InitialCrashBackoff: 5 * time.Millisecond,
		MaxCrashBackoff:     10 * time.Millisecond,
		euidFn:              func() int { return 1000 },
		skipJemallocPreload: true,
		testEnv:             append(platformBaseTestEnv(), "TEST_VV_HELPER=1"),
	}, nil)
	defer func() { _ = sup.Shutdown(context.Background()) }()

	// Simulate an in-flight attempt whose last waiter already canceled it.
	attemptCtx, attemptCancel := context.WithCancel(context.Background())
	attempt := &startAttempt{
		done:     make(chan struct{}),
		cancel:   attemptCancel,
		canceled: true,
		err:      context.Canceled,
	}
	sup.mu.Lock()
	sup.state = StateStarting
	sup.starting = attempt
	sup.mu.Unlock()

	// Complete the canceled attempt shortly after EnsureRunning starts waiting on it.
	go func() {
		time.Sleep(30 * time.Millisecond)
		sup.mu.Lock()
		sup.starting = nil
		sup.state = StateStopped
		sup.mu.Unlock()
		close(attempt.done)
	}()
	_ = attemptCtx

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sup.EnsureRunning(ctx); err != nil {
		t.Fatalf("expected waiter to retry after canceled attempt, got %v", err)
	}
	if sup.State() != StateRunning {
		t.Fatalf("expected StateRunning after retry, got %s", sup.State())
	}
}
