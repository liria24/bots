package speech

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	VoicevoxModeEmbedded = "embedded"
	VoicevoxModeRemote   = "remote"

	DefaultVoicevoxBin            = "/usr/local/bin/voicevox-go"
	DefaultVoicevoxModelsDir      = "/var/lib/voicevox/models"
	DefaultVoicevoxVVMTier        = "commercial"
	DefaultVoicevoxIdleTTL        = 20 * time.Second
	DefaultVoicevoxBaseIdleTTL    = 60 * time.Second
	DefaultVoicevoxBurstIdleTTL   = 40 * time.Second
	DefaultVoicevoxMinDwellTTL    = 15 * time.Second
	DefaultVoicevoxStopGrace      = 15 * time.Second
	DefaultVoicevoxLazyCacheMaxMB = 512
	DefaultVoicevoxMaxRSSMB       = 340
	DefaultVoicevoxThreads        = 1
	DefaultVoicevoxMaxConcurrency = 2
	DefaultEmbeddedHTTPTimeout    = 70 * time.Second

	defaultDumpSpeakersMaxBytes = 4 * 1024 * 1024
)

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
	Threads             int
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

// VoicevoxSupervisor manages an on-demand local voicevox-go child process over a UNIX domain socket.
// Process memory drops strictly to 0 MB whenever stopped.
type VoicevoxSupervisor struct {
	udsProcessSupervisor
	cfg VoicevoxSupervisorConfig
}

// NewVoicevoxSupervisor creates a supervisor wired to an HTTP client dialing over the configured UNIX socket.
func NewVoicevoxSupervisor(cfg VoicevoxSupervisorConfig, logger *slog.Logger) *VoicevoxSupervisor {
	cfg.BinaryPath = cmp.Or(strings.TrimSpace(cfg.BinaryPath), DefaultVoicevoxBin)
	cfg.ModelsDir = cmp.Or(strings.TrimSpace(cfg.ModelsDir), DefaultVoicevoxModelsDir)
	cfg.OpenJTalkDicDir = cmp.Or(strings.TrimSpace(cfg.OpenJTalkDicDir), DefaultOpenJTalkDicDir)
	if cfg.LazyCacheMaxMB <= 0 {
		cfg.LazyCacheMaxMB = DefaultVoicevoxLazyCacheMaxMB
	}
	if cfg.MaxRSSMB <= 0 {
		cfg.MaxRSSMB = DefaultVoicevoxMaxRSSMB
	}
	if cfg.Threads < 1 || cfg.Threads > 4 {
		cfg.Threads = DefaultVoicevoxThreads
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = DefaultVoicevoxIdleTTL
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = DefaultVoicevoxStopGrace
	}
	if cfg.euidFn == nil {
		cfg.euidFn = currentEUID
	}

	s := &VoicevoxSupervisor{cfg: cfg}
	s.init(udsProcessSpec{
		componentName:       "voicevox-supervisor",
		binaryName:          "voicevox-go",
		binaryPath:          cfg.BinaryPath,
		socketPath:          cfg.SocketPath,
		defaultSockDir:      "voicevox",
		defaultSockFile:     "voicevox.sock",
		cacheDirFn:          s.ResolvedCacheDir,
		stopGrace:           cfg.StopGrace,
		startupTimeout:      cfg.StartupTimeout,
		healthPollInterval:  cfg.HealthPollInterval,
		initialCrashBackoff: cfg.InitialCrashBackoff,
		maxCrashBackoff:     cfg.MaxCrashBackoff,
		killGrace:           cfg.KillGrace,
		maxIdleConns:        16,
		maxIdleConnsPerHost: 8,
		httpTimeout:         DefaultEmbeddedHTTPTimeout,
		euidFn:              cfg.euidFn,
		testArgs:            cfg.testArgs,
		buildEnv:            func() []string { return s.BuildChildEnv(false) },
		onReadyFn:           func() func(context.Context) { return s.cfg.OnReady },
		onExitFn:            func() func() { return s.cfg.OnExit },
	}, logger)
	return s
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
				"MALLOC_CONF=background_thread:true,dirty_decay_ms:500,muzzy_decay_ms:0,narenas:2",
			)
		}
		threads := s.cfg.Threads
		if threads < 1 || threads > 4 {
			threads = DefaultVoicevoxThreads
		}
		globalThreads := threads
		if threads == 1 {
			// Setting global_threads=0 with cpu_num_threads=1 runs ORT intra-op directly on the
			// calling thread per session, enabling parallel execution across distinct VVMs with
			// zero background thread-pool overhead.
			globalThreads = 0
		}
		env = append(env,
			"VV_UNIX_SOCKET="+s.ResolvedSocketPath(),
			"VV_UNIX_SOCKET_MODE="+s.ResolvedSocketMode(),
			"VV_WATCH_STDIN=true",
			"VV_IDLE_EXIT_TTL="+s.cfg.IdleTTL.String(),
			"VV_OPEN_JTALK_DIC_DIR="+s.cfg.OpenJTalkDicDir,
			"VV_LAZY_CACHE_DIR="+cacheDir,
			"VV_LAZY_CACHE_MAX_MB="+strconv.Itoa(s.cfg.LazyCacheMaxMB),
			"VV_ACQUIRE_WAIT_TIMEOUT=6s",
			"VV_CPU_NUM_THREADS="+strconv.Itoa(threads),
			"VV_BASE_SLOTS=1",
			"VV_MAX_SLOTS=2",
			"VV_BASE_IDLE_TTL="+DefaultVoicevoxBaseIdleTTL.String(),
			"VV_BURST_IDLE_TTL="+DefaultVoicevoxBurstIdleTTL.String(),
			"VV_MIN_DWELL_TTL="+DefaultVoicevoxMinDwellTTL.String(),
			"VV_UNCLAIMED_PREWARM_TTL=20s",
			"VV_MAX_RSS_MB="+strconv.Itoa(s.cfg.MaxRSSMB),
			"VV_CORE_ORT_ARENA=disabled",
			"VV_CORE_GLOBAL_THREADS="+strconv.Itoa(globalThreads),
			"VV_CORE_TALK_ONLY=true",
			"VV_CORE_LAZY_JTALK=true",
			"VV_CORE_PURGE_JTALK_ON_EMPTY=true",
			"VV_CORE_DECODE_CHUNK_FRAMES=250",
			"VV_CORE_PURGE_ALLOCATOR=true",
			"VV_CORE_MMAP_VVM=true",
			"VV_CORE_ORT_MEM_PATTERN=true",
			"VV_CORE_ORT_FLUSH_TO_ZERO=true",
			"GOMEMLIMIT=96MiB",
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
	return s.buildCommandWithEnv(ctx, args, s.BuildChildEnv(forDumpSpeakers))
}

// RuntimeMetrics reads live RSS and /v1/status metrics only when voicevox-go is already running.
func (s *VoicevoxSupervisor) RuntimeMetrics(ctx context.Context, readRSS func(pid int) (float64, error)) ProcessRuntimeMetrics {
	if s == nil {
		return ProcessRuntimeMetrics{}
	}
	m := s.udsProcessSupervisor.RuntimeMetrics(ctx, readRSS)
	if !m.Running {
		return m
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://unix/v1/status", nil)
	if err != nil {
		return m
	}
	resp, doErr := s.httpClient.Do(req)
	if doErr != nil {
		return m
	}
	defer drainAndCloseBody(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return m
	}
	var st vvStatusTelemetry
	if decErr := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&st); decErr != nil {
		return m
	}
	if m.RSSMB <= 0 && st.RSSMB > 0 {
		m.RSSMB = st.RSSMB
	}
	m.LoadedSlots = st.LoadedSlots
	m.Evictions = st.Evictions
	m.HasEvictions = true
	return m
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

var _ ProcessMetricsSource = (*VoicevoxSupervisor)(nil)
