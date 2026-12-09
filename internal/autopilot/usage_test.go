package autopilot

// Focused tests for per-request usage and cost accounting (issue #108):
// cached/uncached pricing, output/reasoning overlap normalization,
// streaming final usage, partial failures, dedupe, explicit unknown usage,
// context-length tiers, fixed-point rounding and the paid-request tariff
// gate. All offline — no network, no tokens.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func i64(v int64) *int64     { return &v }
func f64(v float64) *float64 { return &v }

func testTariff() []Tariff {
	return []Tariff{{
		Provider: "qwencloud", Currency: "USD", Version: "2026-12-01",
		Models: []TariffModel{{
			ID:                        "qwen3.8-flash",
			InputMicroPerMTok:         2_000_000, // $2.00 / 1M
			CachedReadMicroPerMTok:    200_000,
			CacheWriteMicroPerMTok:    2_500_000,
			OutputMicroPerMTok:        12_000_000, // $12.00 / 1M
			ReasoningMicroPerMTok:     1_000_000,
			ReasoningIncludedInOutput: true,
		}},
	}}
}

// --- pricing arithmetic (fixed point, ceil, no double counting) ---

func TestEstimateCostCachedUncachedAndReasoningOverlap(t *testing.T) {
	_, tm, ok := FindTariff(testTariff(), "qwencloud", "qwen3.8-flash")
	if !ok {
		t.Fatal("tariff lookup failed")
	}
	// Input is the TOTAL (1000): 700 cache reads + 100 cache writes are
	// subsets; 200 uncached. Output 500 INCLUDES 200 reasoning tokens.
	u := UsageTokens{Input: 1000, CachedInputRead: 700, CachedInputWrite: 100, Output: 500, Reasoning: 200}
	// micro = 200*2e6 + 700*2e5 + 100*2.5e6 + 500*1.2e7 = 6.79e9
	// nano  = 6.79e9 * 1000 / 1e6 = 6_790_000
	got := EstimateCostNanos(tm, u)
	if got != 6_790_000 {
		t.Errorf("reasoning-inside-output cost: got %d nanos, want 6790000", got)
	}
	// Same tokens, reasoning billed INDEPENDENTLY (tariff flag false):
	tm2 := tm
	tm2.ReasoningIncludedInOutput = false
	// + 200 * 1e6 micro = +2e8 micro = +200_000 nano
	if got2 := EstimateCostNanos(tm2, u); got2 != 6_990_000 {
		t.Errorf("reasoning-independent cost: got %d nanos, want 6990000", got2)
	}
}

func TestEstimateCostRoundsUpNeverFree(t *testing.T) {
	tm := TariffModel{ID: "m", InputMicroPerMTok: 1, OutputMicroPerMTok: 1}
	// 3 tokens * 1 micro/MTok -> true cost 3e-9 currency; must round UP to
	// at least 1 nano unit — never zero ("missing/small data is not free").
	if got := EstimateCostNanos(tm, UsageTokens{Input: 3}); got != 1 {
		t.Errorf("got %d nanos, want ceil to 1", got)
	}
	// Cached subsets exceeding the reported total: uncached floors at zero,
	// no negative billing, cached reads still billed.
	tm2 := TariffModel{ID: "m", InputMicroPerMTok: 2_000_000, CachedReadMicroPerMTok: 200_000}
	got := EstimateCostNanos(tm2, UsageTokens{Input: 10, CachedInputRead: 999})
	want := int64(999 * 200_000 * 1000 / 1_000_000) // only the cached read is billable
	if got != want {
		t.Errorf("malformed cached report: got %d, want %d", got, want)
	}
}

func TestTariffContextTiers(t *testing.T) {
	tm := TariffModel{
		ID: "m", InputMicroPerMTok: 200_000, OutputMicroPerMTok: 1_500_000,
		Tiers: []TariffTier{
			{MaxContextTokens: 100_000, InputMicroPerMTok: 200_000, OutputMicroPerMTok: 1_500_000},
			{MaxContextTokens: 0, InputMicroPerMTok: 400_000, OutputMicroPerMTok: 3_000_000}, // long context
		},
	}
	short := UsageTokens{Input: 50_000, Output: 100}
	if got, want := EstimateCostNanos(tm, short), int64(50_000*200_000*1000/1_000_000+100*1_500_000*1000/1_000_000); got != want {
		t.Errorf("short context: got %d, want %d", got, want)
	}
	long := UsageTokens{Input: 150_000, Output: 100}
	if got, want := EstimateCostNanos(tm, long), int64(150_000*400_000*1000/1_000_000+100*3_000_000*1000/1_000_000); got != want {
		t.Errorf("long context tier: got %d, want %d", got, want)
	}
}

func TestFindTariff(t *testing.T) {
	if _, _, ok := FindTariff(testTariff(), "other", "qwen3.8-flash"); ok {
		t.Error("tariff must not match a different provider")
	}
	if _, tm, ok := FindTariff(testTariff(), "qwencloud", "qwen4-max"); ok || tm.ID != "" {
		t.Error("unknown model must not match")
	}
}

// --- capture: normalization, streaming final usage, dedupe, unknowns ---

func collectorFor(t *testing.T) *usageCollector {
	t.Helper()
	return newUsageCollector(Config{Repo: "owner/repo", StateDir: t.TempDir(), Inference: Inference{Tariffs: testTariff()}}, "plan", "qwencloud", "qwen3.8-flash", "sess-1")
}

func TestCollectorStreamingFinalUsageAndDedupe(t *testing.T) {
	c := collectorFor(t)
	// Intermediate stream chunks carry NO usage block (ignored); the final
	// message carries the authoritative totals.
	c.add("msg-1", nil)
	c.add("msg-2", &piUsage{InputTokens: i64(120), CachedInputTokens: i64(64), OutputTokens: i64(35), ReasoningTokens: i64(10)})
	// The same request reported twice (replay): counted once.
	c.add("msg-2", &piUsage{InputTokens: i64(120), CachedInputTokens: i64(64), OutputTokens: i64(35), ReasoningTokens: i64(10)})
	recs := c.finalize(false, false)
	if len(recs) != 1 {
		t.Fatalf("duplicate usage report must count once, got %d records", len(recs))
	}
	r := recs[0]
	if !r.UsageKnown || r.CostSource != "tariff" || r.TariffVersion != "2026-12-01" || r.Currency != "USD" {
		t.Errorf("record missing pricing basis: %+v", r)
	}
	// input 120 total, 64 cached -> 56 uncached; output 35 includes 10 reasoning.
	// micro = 56*2e6 + 64*2e5 + 35*1.2e7 = 1.12e8+1.28e7+4.2e8 = 5.448e8
	// nano = 5.448e8*1000/1e6 = 544800
	if r.EstimatedCostNanos != 544_800 {
		t.Errorf("cost: got %d, want 544800", r.EstimatedCostNanos)
	}
	if r.Project != "owner/repo" || r.Role != "plan" || r.Provider != "qwencloud" || r.Session != "sess-1" {
		t.Errorf("record context lost: %+v", r)
	}
}

func TestCollectorUnknownUsageNeverFree(t *testing.T) {
	c := collectorFor(t)
	// Provider reported no usage at all (failure without usage): explicit
	// unknown record, failed flag set — never a zero-cost "free" record.
	recs := c.finalize(true, false)
	if len(recs) != 1 {
		t.Fatalf("expected one unknown-usage record, got %d", len(recs))
	}
	r := recs[0]
	if r.UsageKnown || r.CostSource != "unknown" || !r.Failed || r.EstimatedCostNanos != 0 && r.CostSource == "tariff" {
		t.Errorf("unknown usage must be explicit and failed: %+v", r)
	}
	if r.EventKey == "" {
		t.Error("unknown-usage record must still carry a dedupe key")
	}
	// OpenAI-style aliases normalize too.
	c2 := collectorFor(t)
	c2.add("m", &piUsage{PromptTokens: i64(50), CompletionTokens: i64(20)})
	recs = c2.finalize(false, false)
	if recs[0].Tokens.Input != 50 || recs[0].Tokens.Output != 20 {
		t.Errorf("OpenAI alias normalization failed: %+v", recs[0].Tokens)
	}
	// Provider-reported charge stays SEPARATE from the local estimate.
	c3 := collectorFor(t)
	c3.add("m", &piUsage{InputTokens: i64(10), OutputTokens: i64(5), CostTotal: f64(0.001)})
	recs = c3.finalize(false, false)
	if recs[0].ReportedCostMicro != 1000 {
		t.Errorf("reported charge micro: got %d, want 1000", recs[0].ReportedCostMicro)
	}
	if recs[0].EstimatedCostNanos == recs[0].ReportedCostMicro {
		t.Error("reported and estimated costs must be tracked separately")
	}
}

func TestCollectorPartialFailure(t *testing.T) {
	c := collectorFor(t)
	c.add("m1", &piUsage{InputTokens: i64(10), OutputTokens: i64(3)})
	// The session then failed after producing partial output: the last
	// attempt is marked failed AND partial; spent tokens still count.
	recs := c.finalize(true, true)
	if len(recs) != 1 || !recs[0].Failed || !recs[0].Partial || !recs[0].UsageKnown {
		t.Fatalf("partial failure marking broken: %+v", recs)
	}
}

func TestCollectorNoTariffRecordsTariffUnknown(t *testing.T) {
	c := newUsageCollector(Config{Repo: "o/r", StateDir: t.TempDir()}, "chat", "qwencloud", "unpriced", "s")
	c.add("m", &piUsage{InputTokens: i64(5), OutputTokens: i64(2)})
	recs := c.finalize(false, false)
	if !recs[0].TariffUnknown || recs[0].CostSource != "unknown" || !recs[0].UsageKnown {
		t.Errorf("known usage without tariff must be flagged tariff-unknown: %+v", recs[0])
	}
}

// --- store: append, dedupe across restarts, aggregation ---

func TestUsageRecorderDedupeAndLoad(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Repo: "o/r", StateDir: dir}
	r1 := NewUsageRecorder(cfg)
	rec := UsageRecord{Provider: "qwencloud", Model: "m", Role: "plan", Timestamp: time.Now().UTC(), UsageKnown: true, CostSource: "unknown"}
	if !r1.Record(rec) {
		t.Fatal("first record must be stored")
	}
	// Same request again (e.g. replayed event after restart): counted once.
	r2 := NewUsageRecorder(cfg) // reloads the seen set from disk
	if r2.Record(rec) {
		t.Error("duplicate request must not be counted twice across recorder instances")
	}
	// No event key: fingerprint dedupe.
	rec2 := UsageRecord{Provider: "p", Model: "m", Role: "review", Timestamp: time.Now().UTC()}
	if !r2.Record(rec2) || r2.Record(rec2) {
		t.Error("fingerprint dedupe broken")
	}
	recs, err := LoadUsage(filepath.Join(dir, "usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("expected 2 stored records, got %d", len(recs))
	}
	if recs[0].EventKey == "" || recs[1].EventKey == "" {
		t.Error("stored records must carry the dedupe key")
	}
	// Nil recorder is a no-op (local-only deployments without state dir).
	var nilR *UsageRecorder
	if nilR.Record(rec) {
		t.Error("nil recorder must be a no-op")
	}
	if NewUsageRecorder(Config{}).Record(rec) {
		t.Error("recorder without state dir must be a no-op")
	}
}

func TestSummarizeUsageSurfacesUnknowns(t *testing.T) {
	now := time.Now().UTC()
	recs := []UsageRecord{
		{Provider: "qwencloud", Model: "a", Role: "plan", Timestamp: now, UsageKnown: true, Currency: "USD", EstimatedCostNanos: 1000, Tokens: UsageTokens{Input: 100, Output: 10}},
		{Provider: "qwencloud", Model: "a", Role: "implement", Timestamp: now, UsageKnown: false, Failed: true, Tokens: UsageTokens{Output: 5}},
		{Provider: "qwencloud", Model: "b", Role: "chat", Timestamp: now, UsageKnown: true, TariffUnknown: true, Tokens: UsageTokens{Input: 50}},
	}
	s := SummarizeUsage(recs)
	if s.Requests != 3 || s.FailedRequests != 1 || s.UnknownUsageRequests != 1 || s.TariffUnknownRequests != 1 {
		t.Errorf("summary broken: %+v", s)
	}
	if s.Tokens.Input != 150 || s.Tokens.Output != 15 {
		t.Errorf("token totals broken: %+v", s.Tokens)
	}
	if s.CostNanos["USD"] != 1000 {
		t.Errorf("cost totals broken: %+v", s.CostNanos)
	}
	groups := GroupUsage(recs, func(r UsageRecord) string { return r.Role })
	if len(groups) != 3 || groups["plan"].Requests != 1 || groups["chat"].TariffUnknownRequests != 1 {
		t.Errorf("grouping broken: %+v", groups)
	}
}

// --- paid-request tariff gate + config validation ---

func TestCloudTariffGate(t *testing.T) {
	cfg := Config{Inference: Inference{
		Providers: []InferenceProvider{
			{Name: "qwencloud", Kind: "cloud", Protocol: "openai-compatible"},
			{Name: "local-ollama", Kind: "local", Protocol: "ollama"},
		},
	}}
	// Unknown pricing blocks the PAID cloud request...
	err := cloudTariffGate(cfg, "qwencloud", "qwen3.8-flash")
	if err == nil || !strings.Contains(err.Error(), "tariff") {
		t.Fatalf("expected tariff-blocking error, got %v", err)
	}
	// ...and an explicit safe tariff unblocks it.
	cfg.Inference.Tariffs = testTariff()
	if err := cloudTariffGate(cfg, "qwencloud", "qwen3.8-flash"); err != nil {
		t.Errorf("explicit tariff must unblock: %v", err)
	}
	// Local providers are free/self-hosted: never gated.
	if err := cloudTariffGate(cfg, "local-ollama", "qwen2.5:7b"); err != nil {
		t.Errorf("local providers must not be gated: %v", err)
	}
	// Providers outside the catalog keep legacy behavior (no gate here).
	if err := cloudTariffGate(cfg, "omlx", "reviewer"); err != nil {
		t.Errorf("legacy profile providers must not be gated: %v", err)
	}
}

func TestValidateTariffs(t *testing.T) {
	providers := map[string]InferenceProvider{"qwencloud": {Name: "qwencloud", Kind: "cloud"}}
	base := Tariff{Provider: "qwencloud", Currency: "USD", Version: "v1", Models: []TariffModel{{ID: "m", InputMicroPerMTok: 1}}}
	if err := validateTariffs(Config{Inference: Inference{Tariffs: []Tariff{base}}}, providers); err != nil {
		t.Errorf("valid tariff rejected: %v", err)
	}
	bad := []Tariff{
		{Currency: "USD", Version: "v1"},                       // no provider
		{Provider: "ghost", Currency: "USD", Version: "v1"},    // unknown provider
		{Provider: "qwencloud", Currency: "US", Version: "v1"}, // bad currency
		{Provider: "qwencloud", Currency: "USD"},               // no version
		{Provider: "qwencloud", Currency: "USD", Version: "v1", Models: []TariffModel{{ID: "", InputMicroPerMTok: -1}}},
		{Provider: "qwencloud", Currency: "USD", Version: "v1", Models: []TariffModel{
			{ID: "m"}, {ID: "m"}, // duplicate model
		}},
		{Provider: "qwencloud", Currency: "USD", Version: "v1", Models: []TariffModel{
			{ID: "m", Tiers: []TariffTier{{MaxContextTokens: 100}, {MaxContextTokens: 50}}}, // unsorted tiers
		}},
	}
	for i, bt := range bad {
		if err := validateTariffs(Config{Inference: Inference{Tariffs: []Tariff{bt}}}, providers); err == nil {
			t.Errorf("bad tariff %d must be rejected", i)
		}
	}
	// Duplicate provider+version rejected.
	dup := Config{Inference: Inference{Tariffs: []Tariff{base, base}}}
	if err := validateTariffs(dup, providers); err == nil {
		t.Error("duplicate provider+version must be rejected")
	}
}

func TestUsageLogPath(t *testing.T) {
	dir := t.TempDir()
	p := UsageLogPath(Config{StateDir: dir})
	if filepath.Base(p) != "usage.jsonl" {
		t.Errorf("unexpected usage log path %q", p)
	}
	if UsageLogPath(Config{}) != "" {
		t.Error("no state dir -> no usage log")
	}
	if _, err := LoadUsage(filepath.Join(dir, "missing.jsonl")); err != nil {
		t.Errorf("missing usage log must load as empty: %v", err)
	}
	// Malformed lines never hide the accounted history around them.
	bad := filepath.Join(dir, "bad.jsonl")
	os.WriteFile(bad, []byte("{not json}\n{\"provider\":\"p\"}\n"), 0600)
	recs, err := LoadUsage(bad)
	if err != nil || len(recs) != 1 || recs[0].Provider != "p" {
		t.Errorf("malformed-line tolerance broken: %v %v", recs, err)
	}
}
