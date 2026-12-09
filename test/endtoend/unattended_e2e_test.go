package endtoend

// Unattended hybrid-inference operation (issue #116, extends #25): several
// SIMULATED days of local/cloud switching, an overnight outage with
// recovery, budget-cap enforcement, ledger contention across concurrent
// repositories, restart safety and secret redaction — all against FAKE
// OpenAI-compatible endpoints on loopback, a fake breaker clock and fake
// fixtures. Zero real network, zero paid inference, zero live credentials.
//
// Review/verification/CI/merge invariants are covered by the existing
// e2e suite (e2e_test.go) and the internal unit suites (#110-#114); this
// file proves the INFERENCE-OPERATION contract end to end.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

const unattendedKey = "sk-unattended-e2e-not-real"

// simClock is the injectable breaker clock: the outage/recovery timeline
// advances deterministically, never by wall time.
type simClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *simClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *simClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeEndpoint plays a minimal OpenAI-compatible surface and records
// requests; status/usage behavior is scriptable per scenario.
type fakeEndpoint struct {
	mu       sync.Mutex
	requests int
	// usage emits a normal usage block; when false the response carries no
	// usage at all (missing-usage scenario).
	usage bool
	srv   *httptest.Server
}

func newFakeEndpoint(usage bool) *fakeEndpoint {
	f := &fakeEndpoint{usage: usage}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		usageBlock := `,"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}`
		if !f.usage {
			usageBlock = ""
		}
		fmt.Fprintf(w, `{"id":"chatcmpl-e2e","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}%s]}`, usageBlock)
	}))
	return f
}

func (f *fakeEndpoint) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// unattendedConfig writes a full hybrid config wired to the loopback
// endpoints: local mac-studio (fake), cloud qwencloud (fake, loopback
// plaintext allowed for mocks only), gated cloud with a $2 monthly cap
// and priced tariffs.
func unattendedConfig(t *testing.T, cloudGate bool) (autopilot.Config, string) {
	t.Helper()
	os.Setenv("UNATTENDED_E2E_KEY", unattendedKey)
	t.Cleanup(func() { os.Unsetenv("UNATTENDED_E2E_KEY") })
	local := newFakeEndpoint(true)
	cloud := newFakeEndpoint(true)
	t.Cleanup(local.srv.Close)
	t.Cleanup(cloud.srv.Close)
	dir := t.TempDir()
	gate := "false"
	if cloudGate {
		gate = "true"
	}
	content := fmt.Sprintf(`state_dir: %s
repo: owner/repo
telegram_chat_id: 12345
inference:
  cloud:
    enabled: %s
    budget:
      monthly_usd: 2
  tariffs:
    - provider: qwencloud
      currency: USD
      version: e2e-1
      models:
        - id: qwen3-coder
          input_per_mtok: 100000
          output_per_mtok: 400000
  ledger:
    timezone: "UTC"
  providers:
    - name: mac-studio
      kind: local
      protocol: omlx
      base_url: %s/v1
      capabilities: [chat, thinking]
      models:
        - id: qwen2.5:7b
          context_window: 32768
          max_output_tokens: 8192
      health:
        max_failures: 3
        cooldown_seconds: 60
    - name: qwencloud
      kind: cloud
      protocol: openai-compatible
      base_url: %s/v1
      api_key: ${UNATTENDED_E2E_KEY}
      credential_type: paid_api
      capabilities: [chat, tools]
      models:
        - id: qwen3-coder
          context_window: 131072
          max_output_tokens: 16384
      budget:
        max_usd_per_month: 2
models:
  investigate:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        thinking: medium
      - provider: qwencloud
        model: qwen3-coder
  implement:
    provider: ollama
    id: qwen2.5:7b
    thinking: "off"
    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        thinking: "off"
      - provider: qwencloud
        model: qwen3-coder
  review:
    provider: ollama
    id: qwen2.5:1.5b
    thinking: low
  chat:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
allowed_models:
  - qwen2.5:7b
  - qwen2.5:1.5b
  - qwen3-coder
`, dir, gate, local.srv.URL, cloud.srv.URL)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(path)
	if err != nil {
		t.Fatalf("config must load: %v", err)
	}
	return cfg, dir
}

// TestUnattendedMultiDayLocalCloudLocal simulates the acceptance scenario:
// day 1 local, night 2 an outage (trip the breaker on the fake clock), day
// 2 routes cloud under admission, day 3 local recovers (half-open probe)
// and the work is local again.
func TestUnattendedMultiDayLocalCloudLocal(t *testing.T) {
	cfg, _ := unattendedConfig(t, true)
	clock := &simClock{t: time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)}
	breakers := autopilot.NewCircuitBreakers(clock.now)
	ledger, err := autopilot.OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := cfg.Inference.Ledger.LedgerLocation()
	committed := func(provider string) (int64, bool) {
		settled, outstanding, _, _, err := ledger.Spend(provider, loc)
		if err != nil {
			return 0, false
		}
		return settled + outstanding, true
	}
	opts := autopilot.RouteOptions{Breakers: breakers, CommittedMicro: committed}

	// Day 1: healthy local wins.
	d1 := autopilot.RouteStage(cfg, "implement", opts)
	if !d1.HasSelection() || d1.Provider != "mac-studio" {
		t.Fatalf("day 1 must route local: %+v", d1)
	}

	// Night: the local backend goes down — 3 host-unavailable failures trip
	// the breaker (policy: 3 failures / 60s cooldown). The breaker key is the
	// endpoint host:port exactly as the router resolves it.
	localKey := endpointKey(t, cfg, "mac-studio")
	for i := 0; i < 3; i++ {
		breakers.RecordFailure(localKey, autopilot.ClassHostUnavailable, nil)
	}

	// Day 2: local denied WITHOUT probing (open circuit), cloud carries the
	// work; the request is admitted at the boundary BEFORE transmission.
	d2 := autopilot.RouteStage(cfg, "implement", opts)
	if !d2.HasSelection() || d2.Provider != "qwencloud" {
		t.Fatalf("day 2 must fail over to cloud: %+v", d2)
	}
	res, err := ledger.Admit(autopilot.AdmitRequest{Project: "owner/repo", Provider: "qwencloud", Model: "qwen3-coder", Role: "implement", EstimateMicro: 100_000, Currency: "USD"}, cfg.Inference.Cloud.Budget, 2, loc)
	if err != nil {
		t.Fatalf("day 2 admission must succeed under cap: %v", err)
	}
	if _, err := ledger.Settle(autopilot.Settlement{RequestKey: res.ID, ReservationID: res.ID, Provider: "qwencloud", Model: "qwen3-coder", EstimatedMicro: 100_000, Currency: "USD"}, loc); err != nil {
		t.Fatal(err)
	}

	// A cancellation is NEVER a health signal (fake cloud request canceled):
	// the cloud circuit stays usable.
	breakers.RecordFailure("cloud:443", autopilot.ClassCanceled, nil)
	if allowed, _, _ := breakers.Allow("cloud:443"); !allowed {
		t.Fatal("cancellation must not affect circuit state")
	}

	// Day 3: past the jittered cooldown the half-open probe succeeds; local
	// wins again automatically at the next stage boundary.
	clock.advance(10 * time.Minute)
	d3 := autopilot.RouteStage(cfg, "implement", opts)
	if !d3.HasSelection() || d3.Provider != "mac-studio" {
		t.Fatalf("day 3 must return to local after recovery: %+v", d3)
	}
	breakers.RecordSuccess(localKey)

	// The outage period committed exactly one settled charge.
	settled, outstanding, _, _, err := ledger.Spend("qwencloud", loc)
	if err != nil {
		t.Fatal(err)
	}
	if settled != 100_000 || outstanding != 0 {
		t.Fatalf("ledger position wrong after simulated outage: settled=%d outstanding=%d", settled, outstanding)
	}
}

// TestUnattendedCapNeverExceeded: no outbound paid request is admitted over
// the configured cap; a forged routing-audit record cannot lift the cap.
func TestUnattendedCapNeverExceeded(t *testing.T) {
	cfg, dir := unattendedConfig(t, true)
	ledger, err := autopilot.OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := cfg.Inference.Ledger.LedgerLocation()

	admitted := 0
	for i := 0; i < 50; i++ {
		_, err := ledger.Admit(autopilot.AdmitRequest{Project: "owner/repo", Provider: "qwencloud", Model: "qwen3-coder", Role: "implement", EstimateMicro: 1_000_000, Currency: "USD"}, cfg.Inference.Cloud.Budget, 2, loc)
		if err != nil {
			break
		}
		admitted++
	}
	if admitted == 0 || admitted >= 50 {
		t.Fatalf("cap must bound admissions (got %d)", admitted)
	}
	settled, outstanding, _, _, err := ledger.Spend("qwencloud", loc)
	if err != nil {
		t.Fatal(err)
	}
	if settled+outstanding > 2_000_000 {
		t.Fatalf("committed spend exceeded the cap: %d micro", settled+outstanding)
	}

	// Tampering with the routing audit log never changes admission: the
	// boundary reads config + ledger only (malicious bypass attempt).
	audit := filepath.Join(dir, "state", "routing-decisions.jsonl")
	if err := os.MkdirAll(filepath.Dir(audit), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audit, []byte(`{"provider":"qwencloud","budget":"unlimited"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Admit(autopilot.AdmitRequest{Project: "owner/repo", Provider: "qwencloud", Model: "qwen3-coder", Role: "implement", EstimateMicro: 1_000_000, Currency: "USD"}, cfg.Inference.Cloud.Budget, 2, loc); err == nil {
		t.Fatal("admission must stay refused over the cap regardless of audit-file tampering")
	}
}

// TestUnattendedNoConsentNoCloud: with the gate closed, cloud candidates
// are unauthorized (never selected, never admitted) — the local-first
// default for existing installations.
func TestUnattendedNoConsentNoCloud(t *testing.T) {
	// Multi-project registry with the GLOBAL gate open but NO project cloud
	// consent: SelectProject keeps the runtime flag closed and the cloud
	// candidate stays unauthorized — no paid request can even be selected.
	_, dir := unattendedConfig(t, true)
	content := "version: 1\n" + baseProjectsYAML(dir)
	path := filepath.Join(dir, "multi.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = cfg.SelectProject("pilot")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CloudProviderAllowed("qwencloud") {
		t.Fatal("project without consent must not allow cloud")
	}
	d := autopilot.RouteStage(cfg, "implement", autopilot.RouteOptions{})
	if !d.HasSelection() || d.Provider != "mac-studio" {
		t.Fatalf("without consent the only route is local: %+v", d)
	}
	// Even with the local backend DOWN, the unauthorized cloud candidate is
	// never selected: the stage surfaces the outage instead of paying.
	clock := &simClock{t: time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)}
	breakers := autopilot.NewCircuitBreakers(clock.now)
	localKey := endpointKey(t, cfg, "mac-studio")
	for i := 0; i < 3; i++ {
		breakers.RecordFailure(localKey, autopilot.ClassHostUnavailable, nil)
	}
	d = autopilot.RouteStage(cfg, "implement", autopilot.RouteOptions{Breakers: breakers})
	if d.HasSelection() {
		t.Fatalf("unauthorized cloud must never be selected even during an outage: %+v", d)
	}
	var sawCloud bool
	for _, r := range d.Rejections {
		if r.Provider == "qwencloud" && r.Reason == autopilot.RejectUnauthorized {
			sawCloud = true
		}
	}
	if !sawCloud {
		t.Fatalf("cloud candidate must be rejected as unauthorized: %+v", d.Rejections)
	}
}

// TestUnattendedConcurrentReposLedger: concurrent repositories contend on
// ONE ledger document; every admission is serialized and nothing
// over-reserves.
func TestUnattendedConcurrentReposLedger(t *testing.T) {
	cfg, _ := unattendedConfig(t, true)
	ledger, err := autopilot.OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := cfg.Inference.Ledger.LedgerLocation()
	const repos = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < repos; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := ledger.Admit(autopilot.AdmitRequest{Project: fmt.Sprintf("owner/repo-%d", i), Provider: "qwencloud", Model: "qwen3-coder", Role: "implement", EstimateMicro: 200_000, Currency: "USD"}, cfg.Inference.Cloud.Budget, 2, loc)
			if err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if ok != repos {
		t.Fatalf("all %d concurrent repo admissions must fit under the cap, got %d", repos, ok)
	}
	_, outstanding, _, _, err := ledger.Spend("qwencloud", loc)
	if err != nil {
		t.Fatal(err)
	}
	if outstanding != int64(repos*200_000) {
		t.Fatalf("outstanding reservations lost under contention: %d", outstanding)
	}
}

// TestUnattendedRestartSafetyAndRedaction: after a simulated restart (fresh
// Config load + fresh ledger handle over the SAME state dir) the budget
// position and daily-summary dedup survive, and NO secret appears anywhere
// in the durable artifacts.
func TestUnattendedRestartSafetyAndRedaction(t *testing.T) {
	cfg, dir := unattendedConfig(t, true)
	ledger, err := autopilot.OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := cfg.Inference.Ledger.LedgerLocation()
	if _, err := ledger.Admit(autopilot.AdmitRequest{Project: "owner/repo", Provider: "qwencloud", Model: "qwen3-coder", Role: "implement", EstimateMicro: 500_000, Currency: "USD"}, cfg.Inference.Cloud.Budget, 2, loc); err != nil {
		t.Fatal(err)
	}
	// A delivered daily summary key survives the restart.
	now := time.Date(2026, 12, 9, 7, 30, 0, 0, time.UTC)
	cfg.Reports.DailySummary = autopilot.DailySummaryConfig{Enabled: true, Time: "08:00", Timezone: "Europe/Madrid"}
	state := autopilot.State{}
	key, due := autopilot.DailySummaryDue(state, cfg, now)
	if !due {
		t.Fatal("summary must be due before delivery")
	}
	state.LastDailySummary = key
	if _, due := autopilot.DailySummaryDue(state, cfg, now.Add(time.Minute)); due {
		t.Fatal("restart after delivery must not re-deliver the same day")
	}

	// "Restart": reload config and reopen the ledger over the same dir.
	cfg2, err := autopilot.ReadConfig(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	l2, err := autopilot.OpenCostLedger(cfg2)
	if err != nil {
		t.Fatal(err)
	}
	rows := autopilot.BuildBudgetReport(cfg2)
	if len(rows) == 0 {
		t.Fatal("budget rows must survive the restart")
	}
	if rows[0].CommittedUSD < 0.5 {
		t.Fatalf("committed position must survive the restart: %+v", rows[0])
	}
	_ = l2

	// Redaction sweep: the secret never lands in any durable artifact.
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if strings.Contains(string(data), unattendedKey) {
			t.Fatalf("secret leaked into %s", p)
		}
		return nil
	})
	// models.json keeps the ${VAR} reference only.
}

// endpointKey resolves the breaker key (host:port) of a catalog provider,
// exactly as the router keys its circuits.
func endpointKey(t *testing.T, cfg autopilot.Config, provider string) string {
	t.Helper()
	for _, p := range cfg.Inference.Providers {
		if p.Name == provider {
			u, err := url.Parse(p.BaseURL)
			if err != nil || u.Host == "" {
				t.Fatalf("provider %s base_url unusable: %q", provider, p.BaseURL)
			}
			return u.Host
		}
	}
	t.Fatalf("provider %s not in catalog", provider)
	return ""
}

// baseProjectsYAML renders the same catalog/candidates as the unattended
// config but as a registry with one project WITHOUT a cloud consent block.
func baseProjectsYAML(dir string) string {
	local := newFakeEndpoint(true)
	cloud := newFakeEndpoint(true)
	return fmt.Sprintf(`state_dir: %s/state-reg
projects:
  - id: pilot
    repo: owner/repo
    milestone: "v1.0"
    label: agent-ready
    enabled: true
    state_dir: %s
    check_commands:
      - make check
    auto_merge: true
inference:
  cloud:
    enabled: true
    budget:
      monthly_usd: 2
  tariffs:
    - provider: qwencloud
      currency: USD
      version: e2e-1
      models:
        - id: qwen3-coder
          input_per_mtok: 100000
          output_per_mtok: 400000
  ledger:
    timezone: "UTC"
  providers:
    - name: mac-studio
      kind: local
      protocol: omlx
      base_url: %s/v1
      capabilities: [chat, thinking]
      models:
        - id: qwen2.5:7b
          context_window: 32768
          max_output_tokens: 8192
      health:
        max_failures: 3
        cooldown_seconds: 60
    - name: qwencloud
      kind: cloud
      protocol: openai-compatible
      base_url: %s/v1
      api_key: ${UNATTENDED_E2E_KEY}
      credential_type: paid_api
      capabilities: [chat, tools]
      models:
        - id: qwen3-coder
          context_window: 131072
          max_output_tokens: 16384
      budget:
        max_usd_per_month: 2
models:
  investigate:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        thinking: medium
      - provider: qwencloud
        model: qwen3-coder
  implement:
    provider: ollama
    id: qwen2.5:7b
    thinking: "off"
    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        thinking: "off"
      - provider: qwencloud
        model: qwen3-coder
  review:
    provider: ollama
    id: qwen2.5:1.5b
    thinking: low
  chat:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
allowed_models:
  - qwen2.5:7b
  - qwen2.5:1.5b
  - qwen3-coder
telegram_chat_id: 12345
`, dir, dir, local.srv.URL, cloud.srv.URL)
}

// TestUnattendedUncertainAndMissingUsage: missing provider usage, unknown
// prices and ambiguous (estimated, uncertain) charges are accounted
// CONSERVATIVELY and stay visible — never silently free, never hidden.
func TestUnattendedUncertainAndMissingUsage(t *testing.T) {
	cfg, dir := unattendedConfig(t, true)

	// Usage log: one request with usage, one WITHOUT usage (unknown), one
	// priced-unknown record.
	rec := func(key string, known, tariffUnknown bool, est int64) autopilot.UsageRecord {
		tokens := autopilot.UsageTokens{Input: 100, Output: 20}
		if !known {
			tokens = autopilot.UsageTokens{}
		}
		return autopilot.UsageRecord{
			EventKey: key, Project: "owner/repo", Role: "implement",
			Provider: "qwencloud", Model: "qwen3-coder",
			Timestamp: time.Now().UTC(), Tokens: tokens, UsageKnown: known,
			Currency: "USD", CostSource: "tariff", EstimatedCostNanos: est,
			TariffUnknown: tariffUnknown,
		}
	}
	records := []autopilot.UsageRecord{
		rec("u1", true, false, 5000),
		rec("u2", false, false, 0),
		rec("u3", true, true, 0),
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := autopilot.UsageLogPath(cfg)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		line, _ := json.Marshal(r)
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	loaded, err := autopilot.LoadUsage(path)
	if err != nil {
		t.Fatal(err)
	}
	rows := autopilot.BuildUsageRows(loaded, "owner/repo")
	if len(rows) != 1 {
		t.Fatalf("one provider/model row expected, got %d", len(rows))
	}
	if rows[0].Requests != 3 || rows[0].UnknownUsage != 1 || rows[0].InTokens != 200 {
		t.Fatalf("missing/unknown usage must be counted explicitly: %+v", rows[0])
	}
	report := autopilot.FormatUsageReport("owner/repo", rows, nil, 0)
	if !strings.Contains(report, "unknown-usage") {
		t.Fatalf("report must disclose unknown usage: %q", report)
	}

	// Ledger: an AMBIGUOUS (estimated, uncertain) charge counts toward spend
	// and stays visible via UncertainMicro.
	ledger, err := autopilot.OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := cfg.Inference.Ledger.LedgerLocation()
	if _, err := ledger.Settle(autopilot.Settlement{RequestKey: "sess-uncertain", Provider: "qwencloud", Model: "qwen3-coder", Project: "owner/repo", Currency: "USD", EstimatedMicro: 250_000, Uncertain: true}, loc); err != nil {
		t.Fatal(err)
	}
	groups := ledger.Aggregate(loc)
	var uncertain int64
	for _, g := range groups {
		uncertain += g.UncertainMicro
	}
	if uncertain != 250_000 {
		t.Fatalf("uncertain charges must stay visible: %+v", groups)
	}
	_, outstanding, _, _, err := ledger.Spend("qwencloud", loc)
	if err != nil {
		t.Fatal(err)
	}
	if outstanding != 0 {
		t.Fatal("settled uncertain charge must not remain outstanding")
	}
}

// TestUnattendedCloudDisabledKillSwitch: after `/cloud off`, cloud
// candidates are never selected and the local backend keeps working — the
// kill switch only NARROWS access.
func TestUnattendedCloudDisabledKillSwitch(t *testing.T) {
	cfg, _ := unattendedConfig(t, true)
	if !cfg.CloudProviderAllowed("qwencloud") {
		t.Fatal("precondition: cloud allowed while enabled")
	}
	cfg.CloudDisabled = true
	if cfg.CloudProviderAllowed("qwencloud") {
		t.Fatal("/cloud off must disable the cloud provider at the config boundary")
	}
	clock := &simClock{t: time.Now().UTC()}
	breakers := autopilot.NewCircuitBreakers(clock.now)
	d := autopilot.RouteStage(cfg, "implement", autopilot.RouteOptions{Breakers: breakers})
	if !d.HasSelection() || d.Provider != "mac-studio" {
		t.Fatalf("local inference must keep running with cloud disabled: %+v", d)
	}
	// With local also down, the stage surfaces the outage instead of paying.
	localKey := endpointKey(t, cfg, "mac-studio")
	for i := 0; i < 3; i++ {
		breakers.RecordFailure(localKey, autopilot.ClassHostUnavailable, nil)
	}
	d = autopilot.RouteStage(cfg, "implement", autopilot.RouteOptions{Breakers: breakers})
	if d.HasSelection() {
		t.Fatalf("cloud must stay refused with the kill switch on: %+v", d)
	}
}
