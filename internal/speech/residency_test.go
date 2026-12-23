package speech

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResidencyControllerTiersHysteresisAndRecentModels(t *testing.T) {
	now := time.Unix(1750000000, 0).UTC()
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var appliedMu sync.Mutex
	var applied []VoicevoxPoolPolicy
	appliedCh := make(chan VoicevoxPoolPolicy, 16)

	rc := NewResidencyController(ResidencyControllerConfig{
		BaseMaxRSSMB:     DefaultVoicevoxMaxRSSMB,
		CgroupLimitBytes: 4 << 30, // 4 GiB -> plenty of room
		ParentReserveMB:  512,
		RecentWindow:     2 * time.Minute,
		DemoteDelay:      60 * time.Millisecond,
		Now:              clock,
		ApplyPolicy: func(_ context.Context, p VoicevoxPoolPolicy) error {
			appliedMu.Lock()
			applied = append(applied, p)
			appliedMu.Unlock()
			select {
			case appliedCh <- p:
			default:
			}
			return nil
		},
	})
	defer rc.Close()

	waitPolicy := func(t *testing.T, label string) VoicevoxPoolPolicy {
		t.Helper()
		select {
		case p := <-appliedCh:
			return p
		case <-time.After(time.Second):
			t.Fatalf("%s: timed out waiting for policy apply", label)
			return VoicevoxPoolPolicy{}
		}
	}

	// Starts in TierSleep with single-engine enabled.
	if s := rc.Snapshot(); s.Tier != "sleep" || !s.SingleEngineActive {
		t.Fatalf("initial snapshot unexpected: %+v", s)
	}

	// 1 VC -> immediate promotion to TierEco (Base=1, Max=2, BaseIdle=60s, BurstIdle=40s, MinDwell=15s, MaxRSS=340).
	rc.OnSessionsChanged(1)
	p := waitPolicy(t, "eco")
	if p.BaseSlots != 1 || p.MaxSlots != 2 || p.BaseIdleTTLSeconds != 60 || p.BurstIdleTTLSeconds != 40 ||
		p.MinDwellTTLSeconds != 15 || !p.PurgeOnEvict || !p.FreeOSMemOnIdle || p.MaxRSSMB != 340 {
		t.Fatalf("unexpected eco policy: %+v", p)
	}
	if !rc.ShouldEnforceSingleEngine() {
		t.Fatal("expected single-engine enforced at 1 VC")
	}

	// 3 recent VVMs in Eco immediately expand MaxSlots to 3.
	rc.RecordVoicevoxModel("m1")
	rc.RecordVoicevoxModel("m2")
	rc.RecordVoicevoxModel("m3")
	p = waitPolicy(t, "eco-3-vvms")
	if p.MaxSlots != 3 {
		t.Fatalf("expected MaxSlots=3 after 3 models, got %+v", p)
	}

	// 2 VCs -> stays Eco but disables single-engine mutual exclusion.
	rc.OnSessionsChanged(2)
	if rc.ShouldEnforceSingleEngine() {
		t.Fatal("expected single-engine disabled at 2 VCs")
	}

	// 3 VCs -> immediate promotion to TierWarm (Base=2, Max=3 with 3 recent VVMs, MaxRSS=480, PurgeOnEvict=true).
	rc.OnSessionsChanged(3)
	p = waitPolicy(t, "warm")
	if p.BaseSlots != 2 || p.MaxSlots != 3 || p.BaseIdleTTLSeconds != 75 || p.BurstIdleTTLSeconds != 45 ||
		p.MinDwellTTLSeconds != 20 || !p.PurgeOnEvict || !p.FreeOSMemOnIdle || p.MaxRSSMB != 480 {
		t.Fatalf("unexpected warm policy: %+v", p)
	}

	// 8 VCs -> immediate promotion to TierScale (Base=2, Max=3..6, MaxRSS=640, PurgeOnEvict=true, FreeOSMemOnIdle=false).
	rc.OnSessionsChanged(8)
	p = waitPolicy(t, "scale")
	if p.BaseSlots != 2 || p.MaxSlots != 3 || p.BaseIdleTTLSeconds != 90 || p.BurstIdleTTLSeconds != 50 ||
		p.MinDwellTTLSeconds != 20 || !p.PurgeOnEvict || p.FreeOSMemOnIdle || p.MaxRSSMB != 640 {
		t.Fatalf("unexpected scale policy: %+v", p)
	}
	// Expanding recent VVMs to 6 expands TierScale MaxSlots to 6.
	rc.RecordVoicevoxModel("m4")
	rc.RecordVoicevoxModel("m5")
	rc.RecordVoicevoxModel("m6")
	for {
		p = waitPolicy(t, "scale-6-vvms")
		if p.MaxSlots == 6 {
			break
		}
	}

	// Demote 8 -> 2 is debounced; re-promoting to 8 cancels the pending demotion.
	rc.OnSessionsChanged(2)
	if rc.Snapshot().Tier != "scale" {
		t.Fatalf("expected immediate tier to stay scale during demote debounce, got %+v", rc.Snapshot())
	}
	rc.OnSessionsChanged(8)
	time.Sleep(90 * time.Millisecond)
	if rc.Snapshot().Tier != "scale" {
		t.Fatalf("expected re-promotion to cancel pending demote, got %+v", rc.Snapshot())
	}

	// Advance past 2-minute window so old models expire, then demote 8 -> 1 and wait for debounce.
	advance(3 * time.Minute)
	rc.OnSessionsChanged(1)
	p = waitPolicy(t, "debounced-eco")
	if p.BaseSlots != 1 || p.MaxSlots != 2 || !p.PurgeOnEvict || p.MaxRSSMB != 340 {
		t.Fatalf("unexpected demoted eco policy: %+v", p)
	}
	if s := rc.Snapshot(); s.Tier != "eco" || s.RecentVVMs != 0 || !s.SingleEngineActive {
		t.Fatalf("unexpected snapshot after demote: %+v", s)
	}

	// Drop to 0 VCs -> TierSleep without calling applyPolicy.
	appliedMu.Lock()
	beforeSleep := len(applied)
	appliedMu.Unlock()
	rc.OnSessionsChanged(0)
	time.Sleep(20 * time.Millisecond)
	appliedMu.Lock()
	afterSleep := len(applied)
	appliedMu.Unlock()
	if afterSleep != beforeSleep {
		t.Fatalf("expected zero applyPolicy calls on transition to sleep, got %d -> %d", beforeSleep, afterSleep)
	}
	if rc.Snapshot().Tier != "sleep" {
		t.Fatalf("expected TierSleep, got %+v", rc.Snapshot())
	}
}

func TestParseCgroupMemoryMaxAndBudgetClamp(t *testing.T) {
	if _, ok := parseCgroupMemoryMax("max\n"); ok {
		t.Fatal("expected 'max' treated as unlimited")
	}
	if _, ok := parseCgroupMemoryMax("9223372036854771712\n"); ok {
		t.Fatal("expected huge cgroup v1 sentinel treated as unlimited")
	}
	got, ok := parseCgroupMemoryMax("1073741824\n")
	if !ok || got != 1<<30 {
		t.Fatalf("parseCgroupMemoryMax(1GiB) = (%d, %v), want (%d, true)", got, ok, int64(1<<30))
	}

	rc := NewResidencyController(ResidencyControllerConfig{
		BaseMaxRSSMB:     384,
		CgroupLimitBytes: 1024 << 20, // 1024 MiB
		ParentReserveMB:  512,        // avail=512 MiB -> 80% budget = 409 MiB
	})
	defer rc.Close()

	rc.OnSessionsChanged(10) // requests TierScale (1600 MiB, 8..12 slots)
	s := rc.Snapshot()
	if s.ChildBudgetMB != 409 {
		t.Fatalf("ChildBudgetMB = %d, want 409", s.ChildBudgetMB)
	}
	if s.Policy.MaxRSSMB > 409 {
		t.Fatalf("MaxRSSMB = %d exceeds budget 409", s.Policy.MaxRSSMB)
	}
	// (409 - 100) / 90 = 3 slots max.
	if s.Policy.MaxSlots > 3 || s.Policy.BaseSlots > s.Policy.MaxSlots {
		t.Fatalf("slots not clamped to cgroup budget: %+v", s.Policy)
	}
}

func TestUpdatePoolPolicyNoWakeAndHandles404(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/v1/pool/policy" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/version" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.17.1"`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	wakeup := NewWakeupGate(srv.URL, nil)
	vv := NewVoicevoxClient(srv.URL, wakeup, nil, nil)

	// Sleeping remote server -> ZERO HTTP requests.
	if err := vv.UpdatePoolPolicy(context.Background(), VoicevoxPoolPolicy{BaseSlots: 1, MaxSlots: 2}); err != nil {
		t.Fatalf("expected nil when sleeping, got %v", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP requests while sleeping, got %d", got)
	}

	// Awake server returning 404 -> ErrPolicyUnsupported.
	wakeup.MarkAwake()
	err := vv.UpdatePoolPolicy(context.Background(), VoicevoxPoolPolicy{BaseSlots: 1, MaxSlots: 2})
	if !errors.Is(err, ErrPolicyUnsupported) {
		t.Fatalf("expected ErrPolicyUnsupported on 404, got %v", err)
	}

	// Embedded stopped supervisor -> ZERO HTTP requests.
	sup := NewVoicevoxSupervisor(VoicevoxSupervisorConfig{BinaryPath: "/nonexistent/voicevox-go"}, nil)
	vvEmb := NewVoicevoxClient("", nil, nil, nil, WithVoicevoxSupervisor(sup))
	if err := vvEmb.UpdatePoolPolicy(context.Background(), VoicevoxPoolPolicy{BaseSlots: 1, MaxSlots: 2}); err != nil {
		t.Fatalf("expected nil when embedded supervisor stopped, got %v", err)
	}
}

func TestResidencyControllerCoalescesPolicyUpdatesSerially(t *testing.T) {
	var (
		inFlight atomic.Int32
		maxInFlt atomic.Int32
		mu       sync.Mutex
		applied  []VoicevoxPoolPolicy
	)
	startedFirst := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once

	rc := NewResidencyController(ResidencyControllerConfig{
		BaseMaxRSSMB: 256,
		ApplyPolicy: func(_ context.Context, p VoicevoxPoolPolicy) error {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlt.Load()
				if cur <= prev || maxInFlt.CompareAndSwap(prev, cur) {
					break
				}
			}
			firstOnce.Do(func() {
				startedFirst <- struct{}{}
				<-releaseFirst
			})
			mu.Lock()
			applied = append(applied, p)
			mu.Unlock()
			return nil
		},
	})
	defer rc.Close()

	rc.OnSessionsChanged(1)
	<-startedFirst
	// Rapidly escalate while the first policy PUT is still in flight.
	rc.OnSessionsChanged(2)
	rc.OnSessionsChanged(4)
	close(releaseFirst)

	want := rc.CurrentPolicy()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(applied) > 0 && applied[len(applied)-1] == want
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	rc.Close()
	if maxInFlt.Load() != 1 {
		t.Fatalf("expected strictly serialized policy applies (maxInFlight=1), got %d", maxInFlt.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(applied) == 0 {
		t.Fatal("expected at least one policy applied")
	}
	if got := applied[len(applied)-1]; got != want {
		t.Fatalf("expected final applied policy %+v to match CurrentPolicy %+v (all=%+v)", got, want, applied)
	}
}

func TestResidencyControllerPrunesRecentModelsWithoutVCChurn(t *testing.T) {
	appliedCh := make(chan VoicevoxPoolPolicy, 16)
	rc := NewResidencyController(ResidencyControllerConfig{
		BaseMaxRSSMB:     DefaultVoicevoxMaxRSSMB,
		CgroupLimitBytes: 4 << 30,
		ParentReserveMB:  512,
		RecentWindow:     50 * time.Millisecond,
		DemoteDelay:      35 * time.Millisecond,
		ApplyPolicy: func(_ context.Context, p VoicevoxPoolPolicy) error {
			select {
			case appliedCh <- p:
			default:
			}
			return nil
		},
	})
	defer rc.Close()

	// 1 VC + 3 models -> TierEco MaxSlots=3.
	rc.OnSessionsChanged(1)
	rc.RecordVoicevoxModel("0.vvm")
	rc.RecordVoicevoxModel("1.vvm")
	rc.RecordVoicevoxModel("2.vvm")

	waitUntil(t, time.Second, "MaxSlots expanded to 3", func() bool {
		return rc.CurrentPolicy().MaxSlots == 3
	})

	// Changing VC count within the same tier (1 -> 2) must NOT cancel pruneTimer.
	rc.OnSessionsChanged(2)

	// Without any further VC churn or RecordVoicevoxModel calls, pruneTimer -> demoteTimer shrinks MaxSlots back to 2.
	waitUntil(t, 2*time.Second, "MaxSlots shrunk back to 2 after recentWindow + demoteDelay", func() bool {
		snap := rc.Snapshot()
		return snap.Policy.MaxSlots == 2 && snap.RecentVVMs == 0
	})

	// Verify the shrunk policy was pushed to ApplyPolicy.
	var sawShrunk bool
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !sawShrunk {
		select {
		case p := <-appliedCh:
			if p.MaxSlots == 2 && rc.Snapshot().RecentVVMs == 0 {
				sawShrunk = true
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !sawShrunk {
		t.Fatal("expected shrunk MaxSlots=2 policy applied after recent model expiration")
	}
}
