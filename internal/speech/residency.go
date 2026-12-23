package speech

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultRecentVVMWindow bounds the sliding window of distinct VOICEVOX models counted for MaxSlots.
	DefaultRecentVVMWindow = 2 * time.Minute
	// DefaultDemoteDelay delays tier/slot demotions to avoid thrashing across brief VC reconnects.
	DefaultDemoteDelay = 45 * time.Second
	// DefaultParentReserveMB is reserved for the parent Go process when GOMEMLIMIT is unset.
	DefaultParentReserveMB = 512

	nativeParentHeadroomMB = 128
	maxTrackedRecentModels = 64
	minChildBudgetMB       = 128
	cgroupUnlimitedFloor   = int64(1) << 60
	policyApplyTimeout     = 2 * time.Second
)

// ResidencyTier describes the dynamic memory residency tier derived from active VC count.
type ResidencyTier int

const (
	TierSleep ResidencyTier = iota
	TierEco
	TierWarm
	TierScale
)

func (t ResidencyTier) String() string {
	switch t {
	case TierSleep:
		return "sleep"
	case TierEco:
		return "eco"
	case TierWarm:
		return "warm"
	case TierScale:
		return "scale"
	default:
		return "unknown"
	}
}

// VoicevoxPoolPolicy matches voicevox-go's PUT /v1/pool/policy JSON request schema.
type VoicevoxPoolPolicy struct {
	BaseSlots           int     `json:"base_slots"`
	MaxSlots            int     `json:"max_slots"`
	BaseIdleTTLSeconds  float64 `json:"base_idle_ttl_seconds"`
	BurstIdleTTLSeconds float64 `json:"burst_idle_ttl_seconds"`
	MinDwellTTLSeconds  float64 `json:"min_dwell_ttl_seconds,omitempty"`
	MaxRSSMB            int     `json:"max_rss_mb"`
	PurgeOnEvict        bool    `json:"purge_on_evict"`
	FreeOSMemOnIdle     bool    `json:"free_os_mem_on_idle"`
}

// ResidencySnapshot captures the current ResidencyController state for observability/telemetry.
type ResidencySnapshot struct {
	ActiveVCs          int                `json:"active_vcs"`
	Tier               string             `json:"tier"`
	RecentVVMs         int                `json:"recent_vvms"`
	SingleEngineActive bool               `json:"single_engine_active"`
	ChildBudgetMB      int                `json:"child_budget_mb,omitempty"`
	Policy             VoicevoxPoolPolicy `json:"policy"`
}

// ResidencyControllerConfig configures ResidencyController.
type ResidencyControllerConfig struct {
	BaseMaxRSSMB     int
	CgroupLimitBytes int64
	ParentReserveMB  int
	RecentWindow     time.Duration
	DemoteDelay      time.Duration
	ApplyPolicy      func(ctx context.Context, policy VoicevoxPoolPolicy) error
	Now              func() time.Time
	Logger           *slog.Logger
}

// ResidencyController dynamically scales voicevox-go slot limits, TTLs, purge flags, and
// single-engine mutual exclusion based on active VC count and recent unique VVM models.
type ResidencyController struct {
	baseMaxRSSMB  int
	childBudgetMB int
	recentWindow  time.Duration
	demoteDelay   time.Duration
	applyPolicy   func(ctx context.Context, policy VoicevoxPoolPolicy) error
	nowFn         func() time.Time
	logger        *slog.Logger

	mu                sync.Mutex
	closed            bool
	activeVCs         int
	tier              ResidencyTier
	currentPolicy     VoicevoxPoolPolicy
	lastAppliedPolicy VoicevoxPoolPolicy
	hasAppliedPolicy  bool
	recentModels      map[string]time.Time
	demoteTimer       *time.Timer
	demoteGen         uint64
	pruneTimer        *time.Timer
	pruneGen          uint64
	applyStarted      bool
	applyWakeCh       chan struct{}
	closeCh           chan struct{}
	wg                sync.WaitGroup
}

// NewResidencyController constructs a ResidencyController initialized in TierSleep.
func NewResidencyController(cfg ResidencyControllerConfig) *ResidencyController {
	baseRSS := cfg.BaseMaxRSSMB
	if baseRSS <= 0 {
		baseRSS = DefaultVoicevoxMaxRSSMB
	}
	recentWindow := cfg.RecentWindow
	if recentWindow <= 0 {
		recentWindow = DefaultRecentVVMWindow
	}
	demoteDelay := cfg.DemoteDelay
	if demoteDelay <= 0 {
		demoteDelay = DefaultDemoteDelay
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	parentReserve := cfg.ParentReserveMB
	if parentReserve <= 0 {
		if lim := debug.SetMemoryLimit(-1); lim > 0 && lim < (1<<40) {
			parentReserve = int(lim/(1024*1024)) + nativeParentHeadroomMB
		}
		if parentReserve <= 0 {
			parentReserve = DefaultParentReserveMB
		}
	}

	cgroupBytes := cfg.CgroupLimitBytes
	if cgroupBytes <= 0 {
		if detected, ok := detectCgroupMemoryLimitBytes(); ok {
			cgroupBytes = detected
		}
	}
	childBudget := computeChildBudgetMB(cgroupBytes, parentReserve)

	c := &ResidencyController{
		baseMaxRSSMB:  baseRSS,
		childBudgetMB: childBudget,
		recentWindow:  recentWindow,
		demoteDelay:   demoteDelay,
		applyPolicy:   cfg.ApplyPolicy,
		nowFn:         nowFn,
		logger:        logger.With(slog.String("component", "residency-controller")),
		tier:          TierSleep,
		recentModels:  make(map[string]time.Time),
		applyWakeCh:   make(chan struct{}, 1),
		closeCh:       make(chan struct{}),
	}
	_, c.currentPolicy = c.computePolicyLocked(0, 0)
	return c
}

func parseCgroupMemoryMax(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v >= cgroupUnlimitedFloor {
		return 0, false
	}
	return v, true
}

func computeChildBudgetMB(cgroupLimitBytes int64, parentReserveMB int) int {
	if cgroupLimitBytes <= 0 {
		return 0
	}
	limitMB := int(cgroupLimitBytes / (1024 * 1024))
	availMB := limitMB - parentReserveMB
	if availMB < minChildBudgetMB {
		return minChildBudgetMB
	}
	budget := int(float64(availMB) * 0.80)
	if budget < minChildBudgetMB {
		return minChildBudgetMB
	}
	return budget
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (c *ResidencyController) computePolicyLocked(activeVCs int, recentVVMs int) (ResidencyTier, VoicevoxPoolPolicy) {
	var (
		tier   ResidencyTier
		policy VoicevoxPoolPolicy
	)
	switch {
	case activeVCs <= 0:
		tier = TierSleep
		policy = VoicevoxPoolPolicy{
			BaseSlots:           1,
			MaxSlots:            1,
			BaseIdleTTLSeconds:  30,
			BurstIdleTTLSeconds: 20,
			MinDwellTTLSeconds:  DefaultVoicevoxMinDwellTTL.Seconds(),
			MaxRSSMB:            min(c.baseMaxRSSMB, 256),
			PurgeOnEvict:        true,
			FreeOSMemOnIdle:     true,
		}
	case activeVCs <= 2:
		tier = TierEco
		policy = VoicevoxPoolPolicy{
			BaseSlots:           1,
			MaxSlots:            clampInt(recentVVMs, 2, 3),
			BaseIdleTTLSeconds:  DefaultVoicevoxBaseIdleTTL.Seconds(),
			BurstIdleTTLSeconds: DefaultVoicevoxBurstIdleTTL.Seconds(),
			MinDwellTTLSeconds:  DefaultVoicevoxMinDwellTTL.Seconds(),
			MaxRSSMB:            max(c.baseMaxRSSMB, 340),
			PurgeOnEvict:        true,
			FreeOSMemOnIdle:     true,
		}
	case activeVCs <= 7:
		tier = TierWarm
		policy = VoicevoxPoolPolicy{
			BaseSlots:           2,
			MaxSlots:            clampInt(recentVVMs, 2, 4),
			BaseIdleTTLSeconds:  75,
			BurstIdleTTLSeconds: 45,
			MinDwellTTLSeconds:  20,
			MaxRSSMB:            480,
			PurgeOnEvict:        true,
			FreeOSMemOnIdle:     true,
		}
	default:
		tier = TierScale
		policy = VoicevoxPoolPolicy{
			BaseSlots:           2,
			MaxSlots:            clampInt(recentVVMs, 3, 6),
			BaseIdleTTLSeconds:  90,
			BurstIdleTTLSeconds: 50,
			MinDwellTTLSeconds:  20,
			MaxRSSMB:            640,
			PurgeOnEvict:        true,
			FreeOSMemOnIdle:     false,
		}
	}

	if c.childBudgetMB > 0 {
		if policy.MaxRSSMB > c.childBudgetMB {
			policy.MaxRSSMB = c.childBudgetMB
		}
		maxSlotsByMem := max(1, (c.childBudgetMB-100)/90)
		if policy.MaxSlots > maxSlotsByMem {
			policy.MaxSlots = maxSlotsByMem
		}
		if policy.BaseSlots > policy.MaxSlots {
			policy.BaseSlots = policy.MaxSlots
		}
	}
	return tier, policy
}

func (c *ResidencyController) pruneRecentLocked(now time.Time) {
	cutoff := now.Add(-c.recentWindow)
	for k, ts := range c.recentModels {
		if !ts.After(cutoff) {
			delete(c.recentModels, k)
		}
	}
}

func (c *ResidencyController) cancelDemoteTimerLocked() {
	c.demoteGen++
	if c.demoteTimer != nil {
		c.demoteTimer.Stop()
		c.demoteTimer = nil
	}
}

func (c *ResidencyController) cancelPruneTimerLocked() {
	c.pruneGen++
	if c.pruneTimer != nil {
		c.pruneTimer.Stop()
		c.pruneTimer = nil
	}
}

func (c *ResidencyController) schedulePruneLocked(now time.Time) {
	if c.closed || c.activeVCs <= 0 || len(c.recentModels) == 0 {
		c.cancelPruneTimerLocked()
		return
	}
	var earliest time.Time
	for _, ts := range c.recentModels {
		if earliest.IsZero() || ts.Before(earliest) {
			earliest = ts
		}
	}
	if earliest.IsZero() {
		return
	}
	delay := earliest.Add(c.recentWindow).Sub(now) + time.Millisecond
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	c.cancelPruneTimerLocked()
	gen := c.pruneGen
	c.pruneTimer = time.AfterFunc(delay, func() {
		c.runDeferredPrune(gen)
	})
}

func (c *ResidencyController) runDeferredPrune(gen uint64) {
	c.mu.Lock()
	if c.closed || c.pruneGen != gen {
		c.mu.Unlock()
		return
	}
	c.pruneTimer = nil
	now := c.nowFn()
	c.pruneRecentLocked(now)
	if c.activeVCs > 0 {
		targetTier, targetPolicy := c.computePolicyLocked(c.activeVCs, len(c.recentModels))
		if targetTier < c.tier || (targetTier == c.tier && targetPolicy.MaxSlots < c.currentPolicy.MaxSlots) {
			c.scheduleDemoteLocked()
		}
		if len(c.recentModels) > 0 {
			c.schedulePruneLocked(now)
		}
	}
	c.mu.Unlock()
}

func (c *ResidencyController) scheduleDemoteLocked() {
	if c.closed || c.demoteTimer != nil {
		return
	}
	c.demoteGen++
	gen := c.demoteGen
	c.demoteTimer = time.AfterFunc(c.demoteDelay, func() {
		c.runDeferredDemote(gen)
	})
}

func (c *ResidencyController) runDeferredDemote(gen uint64) {
	c.mu.Lock()
	if c.closed || c.demoteGen != gen {
		c.mu.Unlock()
		return
	}
	c.demoteTimer = nil
	c.pruneRecentLocked(c.nowFn())
	targetTier, targetPolicy := c.computePolicyLocked(c.activeVCs, len(c.recentModels))
	changed := targetTier != c.tier || targetPolicy != c.currentPolicy
	c.tier = targetTier
	c.currentPolicy = targetPolicy
	shouldApply := changed && targetTier != TierSleep
	if shouldApply {
		c.dispatchPolicyAsyncLocked(targetPolicy)
	}
	c.mu.Unlock()
}

func (c *ResidencyController) dispatchPolicyAsyncLocked(_ VoicevoxPoolPolicy) {
	if c.closed || c.applyPolicy == nil {
		return
	}
	if !c.applyStarted {
		c.applyStarted = true
		c.wg.Go(c.runPolicyApplier)
	}
	select {
	case c.applyWakeCh <- struct{}{}:
	default:
	}
}

func (c *ResidencyController) runPolicyApplier() {
	for {
		select {
		case <-c.closeCh:
			return
		case <-c.applyWakeCh:
			for {
				c.mu.Lock()
				if c.closed {
					c.mu.Unlock()
					return
				}
				if c.tier == TierSleep {
					c.hasAppliedPolicy = false
					c.mu.Unlock()
					break
				}
				policy := c.currentPolicy
				if c.hasAppliedPolicy && c.lastAppliedPolicy == policy {
					c.mu.Unlock()
					break
				}
				c.lastAppliedPolicy = policy
				c.hasAppliedPolicy = true
				c.mu.Unlock()

				ctx, cancel := context.WithTimeout(context.Background(), policyApplyTimeout)
				err := c.applyPolicy(ctx, policy)
				cancel()
				if err != nil && !errors.Is(err, ErrPolicyUnsupported) {
					c.logger.Debug("failed to apply dynamic voicevox pool policy", slog.Any("err", err))
				}
			}
		}
	}
}

// OnSessionsChanged updates the active VC count, promoting immediately and debouncing demotions.
func (c *ResidencyController) OnSessionsChanged(activeVCs int) {
	if activeVCs < 0 {
		activeVCs = 0
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	now := c.nowFn()
	c.activeVCs = activeVCs
	c.pruneRecentLocked(now)
	targetTier, targetPolicy := c.computePolicyLocked(c.activeVCs, len(c.recentModels))

	if activeVCs == 0 {
		c.cancelDemoteTimerLocked()
		c.cancelPruneTimerLocked()
		c.tier = TierSleep
		c.hasAppliedPolicy = false
		c.currentPolicy = targetPolicy
		c.mu.Unlock()
		return
	}

	if len(c.recentModels) > 0 && c.pruneTimer == nil {
		c.schedulePruneLocked(now)
	}

	if c.tier == TierSleep || targetTier > c.tier || (targetTier == c.tier && targetPolicy.MaxSlots > c.currentPolicy.MaxSlots) {
		c.cancelDemoteTimerLocked()
		changed := targetTier != c.tier || targetPolicy != c.currentPolicy
		c.tier = targetTier
		c.currentPolicy = targetPolicy
		if changed {
			c.dispatchPolicyAsyncLocked(targetPolicy)
		}
		c.mu.Unlock()
		return
	}

	if targetTier < c.tier || (targetTier == c.tier && targetPolicy.MaxSlots < c.currentPolicy.MaxSlots) {
		c.scheduleDemoteLocked()
		c.mu.Unlock()
		return
	}

	c.cancelDemoteTimerLocked()
	c.mu.Unlock()
}

// RecordVoicevoxModel tracks a recently synthesized/prewarmed VOICEVOX model identifier
// and immediately expands MaxSlots if the sliding recent-model count crosses the current cap.
func (c *ResidencyController) RecordVoicevoxModel(modelKey string) {
	key := strings.TrimSpace(modelKey)
	if key == "" {
		return
	}
	now := c.nowFn()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.pruneRecentLocked(now)
	if _, exists := c.recentModels[key]; !exists && len(c.recentModels) >= maxTrackedRecentModels {
		var oldestKey string
		var oldestAt time.Time
		for k, ts := range c.recentModels {
			if oldestKey == "" || ts.Before(oldestAt) {
				oldestKey = k
				oldestAt = ts
			}
		}
		if oldestKey != "" {
			delete(c.recentModels, oldestKey)
		}
	}
	c.recentModels[key] = now

	if c.activeVCs > 0 {
		targetTier, targetPolicy := c.computePolicyLocked(c.activeVCs, len(c.recentModels))
		if targetTier >= c.tier && targetPolicy.MaxSlots > c.currentPolicy.MaxSlots {
			c.cancelDemoteTimerLocked()
			c.tier = targetTier
			c.currentPolicy = targetPolicy
			c.dispatchPolicyAsyncLocked(targetPolicy)
		} else if targetTier < c.tier || (targetTier == c.tier && targetPolicy.MaxSlots < c.currentPolicy.MaxSlots) {
			c.scheduleDemoteLocked()
		}
		c.schedulePruneLocked(now)
	}
	c.mu.Unlock()
}

// ShouldEnforceSingleEngine returns true only when at most 1 VC session is active.
func (c *ResidencyController) ShouldEnforceSingleEngine() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	active := c.activeVCs
	c.mu.Unlock()
	return active <= 1
}

// CurrentPolicy returns the active VoicevoxPoolPolicy.
func (c *ResidencyController) CurrentPolicy() VoicevoxPoolPolicy {
	c.mu.Lock()
	p := c.currentPolicy
	c.mu.Unlock()
	return p
}

// ApplyCurrentPolicy pushes the active policy synchronously (used on voicevox-go worker startup).
func (c *ResidencyController) ApplyCurrentPolicy(ctx context.Context) error {
	if c == nil || c.applyPolicy == nil {
		return nil
	}
	policy := c.CurrentPolicy()
	err := c.applyPolicy(ctx, policy)
	if errors.Is(err, ErrPolicyUnsupported) {
		return nil
	}
	return err
}

// Snapshot returns a point-in-time snapshot of tier, active VCs, recent models, and policy.
func (c *ResidencyController) Snapshot() ResidencySnapshot {
	if c == nil {
		return ResidencySnapshot{Tier: TierSleep.String()}
	}
	c.mu.Lock()
	c.pruneRecentLocked(c.nowFn())
	snap := ResidencySnapshot{
		ActiveVCs:          c.activeVCs,
		Tier:               c.tier.String(),
		RecentVVMs:         len(c.recentModels),
		SingleEngineActive: c.activeVCs <= 1,
		ChildBudgetMB:      c.childBudgetMB,
		Policy:             c.currentPolicy,
	}
	c.mu.Unlock()
	return snap
}

// Close cancels any pending demotion timer and waits for in-flight policy apply calls.
func (c *ResidencyController) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closeCh)
	}
	c.cancelDemoteTimerLocked()
	c.cancelPruneTimerLocked()
	c.mu.Unlock()
	c.wg.Wait()
}

// IdleManagedProvider participates in zero-VC idle teardown and wake cancellation.
type IdleManagedProvider interface {
	ScheduleIdleStop(ctx context.Context)
	CancelIdleStop()
}

// EvictableEngine releases resident memory only when already active and idle (never waking a sleeping engine).
type EvictableEngine interface {
	Name() string
	TryEvictIfIdleFor(ctx context.Context, minIdle time.Duration) bool
}

// EngineArbiter coordinates single-engine mutual exclusion across registered EvictableEngines.
type EngineArbiter struct {
	residency *ResidencyController
	cooldown  time.Duration

	mu      sync.RWMutex
	engines []EvictableEngine
}

// NewEngineArbiter constructs an EngineArbiter guarded by residency and cooldown.
func NewEngineArbiter(residency *ResidencyController, cooldown time.Duration, engines ...EvictableEngine) *EngineArbiter {
	if cooldown <= 0 {
		cooldown = DefaultSingleEngineCooldown
	}
	return &EngineArbiter{
		residency: residency,
		cooldown:  cooldown,
		engines:   append([]EvictableEngine(nil), engines...),
	}
}

// Register appends engines to be considered for idle eviction.
func (a *EngineArbiter) Register(engines ...EvictableEngine) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.engines = append(a.engines, engines...)
	a.mu.Unlock()
}

// BeforeLoad evicts every other registered idle engine when single-engine mode is active.
func (a *EngineArbiter) BeforeLoad(ctx context.Context, requester string) {
	if a == nil || (a.residency != nil && !a.residency.ShouldEnforceSingleEngine()) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.RLock()
	engines := append([]EvictableEngine(nil), a.engines...)
	a.mu.RUnlock()
	for _, eng := range engines {
		if eng == nil || eng.Name() == requester {
			continue
		}
		uCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		eng.TryEvictIfIdleFor(uCtx, a.cooldown)
		cancel()
	}
}
