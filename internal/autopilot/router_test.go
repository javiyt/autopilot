package autopilot

// Stage routing tests (issue #112): deterministic local->cloud->local
// failover with candidate evaluation (consent, availability, tariffs,
// budget, capacity), recoverable vs operator-actionable pauses, decision
// records and concurrency — all offline.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeRouterConfig writes a catalog config with the plan role carrying
// [local mac-studio, cloud qwencloud] candidates and the cloud gate open.
func writeRouterConfig(t *testing.T) string {
	t.Helper()
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-test-not-real")
	t.Cleanup(func() { os.Unsetenv("HYBRID_TEST_CLOUD_KEY") })
	return writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        thinking: medium
      - provider: qwencloud
        model: qwen3-coder
`, true)
}

// downMac trips the mac-studio circuit (default policy: 3 failures).
func downMac(clock func() time.Time) *CircuitBreakers {
	b := NewCircuitBreakers(clock)
	for i := 0; i < 3; i++ {
		b.RecordFailure("mac-studio:8000", ClassHostUnavailable, nil)
	}
	return b
}

func loadRouterConfig(t *testing.T) (Config, string) {
	t.Helper()
	path := writeRouterConfig(t)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("config must load: %v", err)
	}
	return cfg, filepath.Dir(path)
}

// AC-1: local -> cloud -> local, fully offline with fake breakers.
func TestRouteLocalCloudLocalFailover(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	clock := &breakerClock{t: time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)}
	b := NewCircuitBreakers(clock.now)
	b.SetPolicy("mac-studio:8000", BreakerPolicy{MaxFailures: 2, Cooldown: 5 * time.Minute})
	opts := RouteOptions{Breakers: b}

	// Phase 1: healthy local — local-first wins.
	d := RouteStage(cfg, "plan", opts)
	if !d.HasSelection() || d.Provider != "mac-studio" || d.Model != "qwen2.5:7b" {
		t.Fatalf("healthy local must win: %+v", d)
	}
	if strings.Contains(d.Reason, "no permitted") {
		t.Fatal(d.Reason)
	}

	// Phase 2: confirmed local outage (Mac shut down) — the NEXT session
	// fails over to the cloud candidate.
	b.RecordFailure("mac-studio:8000", ClassHostUnavailable, nil)
	b.RecordFailure("mac-studio:8000", ClassHostUnavailable, nil)
	d = RouteStage(cfg, "plan", opts)
	if !d.HasSelection() || d.Provider != "qwencloud" || d.Model != "qwen3-coder" {
		t.Fatalf("local outage must fail over to cloud: %+v", d)
	}
	if len(d.Rejections) != 1 || d.Rejections[0].Reason != RejectCircuitOpen {
		t.Fatalf("rejection must record the circuit-open reason: %+v", d.Rejections)
	}
	if d.ProviderKey != "qwencloud" || d.EndpointHost == "" {
		t.Errorf("decision must record endpoint identity: %+v", d)
	}

	// Phase 3: local recovers (breaker closes) — the next session routes
	// BACK to local automatically.
	b.RecordSuccess("mac-studio:8000")
	d = RouteStage(cfg, "plan", opts)
	if !d.HasSelection() || d.Provider != "mac-studio" {
		t.Fatalf("recovered local must be preferred again: %+v", d)
	}
}

// AC-2: exhausted budget rejects the cloud candidate as a TRANSIENT
// (self-healing) blocker — recoverable pause, never a retry burn.
func TestRouteBudgetExhaustedTransientPause(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	b := downMac(nil)
	opts := RouteOptions{Breakers: b, CommittedMicro: func(string) (int64, bool) {
		return 25 * 1_000_000, true // settled spend at the provider ceiling
	}}
	d := RouteStage(cfg, "plan", opts)
	if d.HasSelection() {
		t.Fatalf("budget-exhausted cloud must not be selected: %+v", d)
	}
	if !d.AllRejectionsTransient() {
		t.Fatalf("budget exhaustion must be transient (recoverable pause): %+v", d.Rejections)
	}
	// Unreadable ledger fails CLOSED for paid work.
	opts2 := RouteOptions{Breakers: b, CommittedMicro: func(string) (int64, bool) { return 0, false }}
	d = RouteStage(cfg, "plan", opts2)
	if d.HasSelection() || !d.AllRejectionsTransient() {
		t.Fatalf("unreadable ledger must reject the cloud candidate transiently: %+v %+v", d, d.Rejections)
	}
}

// AC-2: an operator-actionable blocker (missing tariff) is NOT transient.
func TestRouteMissingTariffNotTransient(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	// Strip the tariffs section: qwencloud has no pricing.
	cfg.Inference.Tariffs = nil
	opts := RouteOptions{Breakers: downMac(nil)}
	d := RouteStage(cfg, "plan", opts)
	if d.HasSelection() {
		t.Fatalf("no-tariff cloud must not be selected: %+v", d)
	}
	if d.AllRejectionsTransient() {
		t.Fatal("missing tariff needs operator action: must not be transient")
	}
	found := false
	for _, r := range d.Rejections {
		if r.Reason == RejectNoTariff {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected RejectNoTariff: %+v", d.Rejections)
	}
}

// AC-3: a project that disallows cloud NEVER routes to QwenCloud: private
// code cannot reach the provider through the router.
func TestRouteUnauthorizedCloudNeverSelected(t *testing.T) {
	cfg, dir := loadRouterConfig(t)
	// Simulate a project that did not opt in: the project allowlist does not
	// name qwencloud.
	cfg.CloudProviders = []string{"some-other-provider"}
	d := RouteStage(cfg, "plan", RouteOptions{Breakers: downMac(nil)})
	if d.HasSelection() {
		t.Fatalf("unauthorized cloud must never be selected: %+v", d)
	}
	for _, r := range d.Rejections {
		if r.Reason == RejectUnauthorized && r.Provider == "qwencloud" {
			return
		}
	}
	t.Fatalf("expected unauthorized rejection for qwencloud: %+v", d.Rejections)
	// The decision audit trail must be durable and secret-free.
	recordRoutingDecision(dir, d)
	line, err := os.ReadFile(routingDecisionLogPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(line), "sk-") || strings.Contains(string(line), "sk-test-not-real") {
		t.Fatal("routing decisions must never contain credential material")
	}
	var got RoutingDecision
	if err := json.Unmarshal(line[:strings.IndexByte(string(line), '\n')], &got); err != nil {
		t.Fatalf("decision record must be valid JSON: %v", err)
	}
	if got.Role != "plan" || len(got.Rejections) == 0 {
		t.Fatalf("decision record must carry role+rejections: %+v", got)
	}
}

// Capacity gate: a candidate asking for more than the model's output cap is
// rejected deterministically.
func TestRouteCapacityExceeded(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	// Over-cap candidate: only reachable when the LOCAL route is down, so
	// verify the cloud candidate is rejected on capacity, not selected.
	plan := cfg.Models["plan"]
	plan.Candidates = []ModelCandidate{{Provider: "qwencloud", Model: "qwen3-coder", MaxTokens: 999999}}
	cfg.Models["plan"] = plan
	d := RouteStage(cfg, "plan", RouteOptions{})
	if d.HasSelection() {
		t.Fatalf("over-cap cloud candidate must never be selected: %+v", d)
	}
	if len(d.Rejections) == 0 || d.Rejections[0].Reason != RejectCapacityExceeded {
		t.Fatalf("expected capacity rejection: %+v", d.Rejections)
	}
}

// Legacy configs (no candidates) keep the #21 behavior untouched.
func TestRouteLegacyUnchanged(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	plan := cfg.Models["plan"]
	plan.Candidates = nil // legacy single-model routing
	cfg.Models["plan"] = plan
	d := RouteStage(cfg, "plan", RouteOptions{})
	if !d.Legacy || d.Provider != "ollama" || d.Model != "qwen2.5:7b" {
		t.Fatalf("legacy route must resolve through the configured profile: %+v", d)
	}
	if d.HasSelection() {
		t.Fatal("legacy decisions must not fabricate a candidate selection")
	}
}

// Two concurrent projects share nothing in routing: the router is stateless
// per call and safe under concurrency (AC-2, two concurrent projects).
func TestRouteConcurrentProjects(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	b := NewCircuitBreakers(nil)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			d := RouteStage(cfg, "plan", RouteOptions{Breakers: b})
			if !d.HasSelection() || d.Provider != "mac-studio" {
				t.Errorf("concurrent route %d: %+v", i, d)
			}
		}(i)
	}
	wg.Wait()
}

// Restart safety: routing decisions are a durable JSONL record; breakers
// re-derive from session outcomes after a restart (no sticky process state).
func TestRoutingDecisionDurability(t *testing.T) {
	cfg, dir := loadRouterConfig(t)
	d := RouteStage(cfg, "plan", RouteOptions{})
	recordRoutingDecision(dir, d)
	recordRoutingDecision(dir, d)
	f, err := os.Open(routingDecisionLogPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	n := 0
	for {
		var got RoutingDecision
		if err := dec.Decode(&got); err != nil {
			break
		}
		n++
		if got.Role != "plan" {
			t.Fatalf("bad record: %+v", got)
		}
	}
	if n != 2 {
		t.Fatalf("expected 2 durable decisions, got %d", n)
	}
}

// candidateProfile pins the session to the selected candidate and supersedes
// the legacy fallback pair (failover now goes through the candidate list).
func TestCandidateProfilePins(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	base := cfg.Models["plan"]
	base.Fallback = &ModelProfile{ID: "old", Backend: "x"}
	rc := ResolvedCandidate{Provider: "qwencloud", Model: "qwen3-coder", Thinking: "high", BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1"}
	p := candidateProfile(base, rc)
	if p.Provider != "qwencloud" || p.ID != "qwen3-coder" || p.Thinking != "high" || p.BaseURL != rc.BaseURL {
		t.Fatalf("pinned profile wrong: %+v", p)
	}
	if p.Fallback != nil {
		t.Fatal("candidate routing must supersede the legacy fallback pair")
	}
}
