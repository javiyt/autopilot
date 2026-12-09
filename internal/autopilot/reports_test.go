package autopilot

// Reports tests (issue #114): fixture-matching aggregates (concurrent
// repositories + uncertain requests), secret-free payloads, deduplicated
// alerts and restart-safe daily summaries — all fully offline.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reportUsageRecord(key, project, provider, model string, u UsageTokens, reportedMicro, estNanos int64, known, failed bool) UsageRecord {
	return UsageRecord{
		EventKey: key, Project: project, Provider: provider, Model: model,
		Timestamp: time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC),
		Tokens:    u, UsageKnown: known, Failed: failed,
		ReportedCostMicro: reportedMicro, Currency: "USD", TariffVersion: "test-1",
		CostSource: "tariff", EstimatedCostNanos: estNanos,
	}
}

// AC-1: aggregates match the ledger fixtures — concurrent repositories and
// uncertain (unknown-usage) requests are counted explicitly, reported and
// estimated costs stay separate.
func TestUsageRowsMatchFixtures(t *testing.T) {
	records := []UsageRecord{
		reportUsageRecord("k1", "owner/alpha", "mac-studio", "qwen2.5:7b", UsageTokens{Input: 1000, CachedInputRead: 200, Output: 300, Reasoning: 50}, 0, 5_000, true, false),
		reportUsageRecord("k2", "owner/alpha", "qwencloud", "qwen3-coder", UsageTokens{Input: 2000, Output: 500}, 12_000, 40_000, true, false),
		// Failed attempt: tokens spent before the failure are real.
		reportUsageRecord("k3", "owner/alpha", "qwencloud", "qwen3-coder", UsageTokens{Input: 800, Output: 0}, 3_000, 16_000, true, true),
		// Uncertain request: usage never reported — explicit, never free.
		reportUsageRecord("k4", "owner/beta", "qwencloud", "qwen3-coder", UsageTokens{}, 0, 0, false, false),
		reportUsageRecord("k5", "owner/beta", "mac-studio", "qwen2.5:7b", UsageTokens{Input: 10, Output: 5}, 0, 1_000, true, false),
	}

	global := BuildUsageRows(records, "")
	if len(global) != 2 {
		t.Fatalf("global rows must merge per provider/model across projects, got %d", len(global))
	}
	cloud := global[1]
	if cloud.Provider != "qwencloud" {
		t.Fatalf("rows must sort by provider: got %q then %q", global[0].Provider, global[1].Provider)
	}
	if cloud.Requests != 3 || cloud.FailedReqs != 1 || cloud.UnknownUsage != 1 {
		t.Errorf("cloud aggregate wrong: %+v", cloud)
	}
	if cloud.InTokens != 2800 || cloud.OutputTokens != 500 {
		t.Errorf("token aggregate wrong: %+v", cloud)
	}
	if cloud.ReportedNanos != 15_000_000 || cloud.EstimatedNanos != 56_000 {
		t.Errorf("reported/estimated must stay separate: %+v", cloud)
	}

	alpha := BuildUsageRows(records, "owner/alpha")
	for _, r := range alpha {
		if r.Requests == 0 {
			t.Fatalf("empty row leaked into project scope: %+v", r)
		}
	}
	var alphaTotal int
	for _, r := range alpha {
		alphaTotal += r.Requests
	}
	if alphaTotal != 3 {
		t.Errorf("owner/alpha scope must count only its 3 requests, got %d", alphaTotal)
	}
	beta := BuildUsageRows(records, "owner/beta")
	var betaUnknown int
	for _, r := range beta {
		betaUnknown += r.UnknownUsage
	}
	if betaUnknown != 1 {
		t.Errorf("uncertain request must be counted explicitly in the project scope, got %d", betaUnknown)
	}
}

// Cost-per-merge never divides by zero and never hides failed-attempt spend.
func TestCostPerSuccessfulMergeGuards(t *testing.T) {
	none := CostPerSuccessfulMerge(12_500_000_000, 0)
	if !strings.Contains(none, "n/a") || !strings.Contains(none, "12.50 USD") {
		t.Fatalf("zero merges must report n/a with the total disclosed: %q", none)
	}
	one := CostPerSuccessfulMerge(12_500_000_000, 2)
	if !strings.Contains(one, "6.25 USD") || !strings.Contains(one, "2 confirmed") {
		t.Fatalf("per-merge math wrong: %q", one)
	}
}

// Budget rows come from the ledger fixture: committed (settled +
// outstanding), remaining, exhaustion; unavailable ledger fails visible.
func TestBudgetReportFromLedger(t *testing.T) {
	cfg, dir := loadRouterConfig(t)
	cfg.SelectedProjectID = "owner/repo"

	l, err := OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := cfg.Inference.Ledger.ledgerLocation()
	if err != nil {
		t.Fatal(err)
	}
	// Admit a worst-case-sized estimate against qwencloud.
	_, err = l.Admit(AdmitRequest{Project: "owner/repo", Provider: "qwencloud", Model: "qwen3-coder", Role: "implement",
		EstimateMicro: 5_000_000, Currency: "USD"}, CloudBudget{}, 0, loc) // $5.00
	if err != nil {
		t.Fatal(err)
	}
	rows := BuildBudgetReport(cfg)
	if len(rows) != 1 || rows[0].Provider != "qwencloud" {
		t.Fatalf("expected one capped cloud provider row, got %+v", rows)
	}
	r := rows[0]
	if r.LimitUSD != 25 {
		t.Errorf("cap must come from the catalog provider budget, got %.2f", r.LimitUSD)
	}
	if r.CommittedUSD < 5 || r.CommittedUSD > 25 {
		t.Errorf("committed must include the admission estimate: %+v", r)
	}
	if r.RemainingUSD > r.LimitUSD-r.CommittedUSD+1e-9 {
		t.Errorf("remaining wrong: %+v", r)
	}
	if r.Exhausted {
		t.Error("$5 of $25 must not be exhausted")
	}

	// Ledger unusable (state dir occupied by a file): rows fail visible —
	// admission stays closed for paid requests.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = blocker
	rows = BuildBudgetReport(cfg)
	if len(rows) != 1 || !rows[0].LedgerErr {
		t.Fatalf("unreadable ledger must surface as LedgerErr: %+v", rows)
	}
}

// Health rows expose breaker state without URLs or credentials.
func TestHealthReportRows(t *testing.T) {
	b := downMac(time.Now)
	rows := BuildHealthReport(b)
	if len(rows) == 0 {
		t.Fatal("expected at least one tracked endpoint")
	}
	text := FormatHealthReport(rows)
	if !strings.Contains(text, "mac-studio") {
		t.Errorf("missing endpoint identity: %q", text)
	}
	if strings.Contains(text, "http://") || strings.Contains(text, "sk-") {
		t.Fatalf("health payload must not contain URLs or secrets: %q", text)
	}
}

// Daily summary: opt-in, timezone-aware, schedule-aware and restart-safe
// (the delivered date key is durable state).
func TestDailySummaryDueAndRestartSafety(t *testing.T) {
	cfg := helperReportsConfig(Config{})
	if _, due := DailySummaryDue(State{}, cfg, time.Date(2026, 12, 9, 6, 30, 0, 0, time.UTC)); due {
		t.Fatal("summary before 08:00 Madrid (07:30 CET) must not be due")
	}
	now := time.Date(2026, 12, 9, 7, 30, 0, 0, time.UTC) // 08:30 Madrid (CET)
	key, due := DailySummaryDue(State{}, cfg, now)
	if !due || key != "2026-12-09" {
		t.Fatalf("summary due at 08:30 Madrid: due=%v key=%q", due, key)
	}
	// Delivered today -> not due again (survives restarts).
	after := State{LastDailySummary: key}
	if _, due := DailySummaryDue(after, cfg, now.Add(30*time.Minute)); due {
		t.Fatal("delivered summary must not re-fire on the same day")
	}
	// Next day (well past the schedule) is due again.
	if _, due := DailySummaryDue(after, cfg, now.Add(24*time.Hour)); !due {
		t.Fatal("next day summary must be due")
	}
	// Disabled (default) never fires: local-only stays silent.
	if _, due := DailySummaryDue(State{}, Config{}, time.Date(2026, 12, 9, 23, 0, 0, 0, time.UTC)); due {
		t.Fatal("disabled daily summary must never fire")
	}
}

// helperReportsConfig enables the daily summary in CET/Madrid at 08:00.
func helperReportsConfig(cfg Config) Config {
	cfg.Reports.DailySummary = DailySummaryConfig{Enabled: true, Time: "08:00", Timezone: "Europe/Madrid"}
	return cfg
}

// Budget alerts: 80% threshold and 100% exhaustion fire EXACTLY ONCE per
// level per period (deduplicated), nothing fires below threshold.
func TestBudgetAlertDedup(t *testing.T) {
	alerts := map[string]bool{}
	if _, _, fire := BudgetAlertDecision("qwencloud", "2026-12", 79*1_000_000, 100*1_000_000, alerts); fire {
		t.Fatal("79%% must not fire")
	}
	key, msg, fire := BudgetAlertDecision("qwencloud", "2026-12", 80*1_000_000, 100*1_000_000, alerts)
	if !fire || key != "qwencloud:2026-12:threshold-80" {
		t.Fatalf("80%% must fire the threshold alert once: fire=%v key=%q", fire, key)
	}
	if !strings.Contains(msg, "80%") || !strings.Contains(msg, "qwencloud") {
		t.Errorf("alert must be credential-free and specific: %q", msg)
	}
	alerts[key] = true
	if _, _, fire := BudgetAlertDecision("qwencloud", "2026-12", 90*1_000_000, 100*1_000_000, alerts); fire {
		t.Fatal("threshold must not re-fire within the period")
	}
	key, _, fire = BudgetAlertDecision("qwencloud", "2026-12", 100*1_000_000, 100*1_000_000, alerts)
	if !fire || key != "qwencloud:2026-12:exhausted" {
		t.Fatalf("exhaustion must fire once per period: fire=%v key=%q", fire, key)
	}
	alerts[key] = true
	if _, _, fire := BudgetAlertDecision("qwencloud", "2026-12", 150*1_000_000, 100*1_000_000, alerts); fire {
		t.Fatal("exhausted must not re-fire")
	}
	// A new period resets the episode.
	if _, _, fire := BudgetAlertDecision("qwencloud", "2027-01", 85*1_000_000, 100*1_000_000, alerts); !fire {
		t.Fatal("new period must allow the episode to fire again")
	}
}

// AC-2: unauthorized commands fail closed; report payloads never contain
// secrets or source code.
func TestReportsUnauthorizedAndSecretFree(t *testing.T) {
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	a.cfg.AuthorizedUserID = 42
	a.telegram = NewTelegram("token", 123)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	for _, cmd := range []string{"/usage", "/budget", "/providers", "/cloud off"} {
		a.HandleTelegram(context.Background(), 43, cmd)
	}
	msgs := sink.capture()
	if len(msgs) != 4 {
		t.Fatalf("every unauthorized report command must be denied, got %d: %v", len(msgs), msgs)
	}
	for _, m := range msgs {
		if !strings.Contains(m, "Access denied") {
			t.Fatalf("unauthorized reply must be access denied, got %q", m)
		}
	}
	if a.snapshot().CloudDisabled {
		t.Fatal("unauthorized /cloud off must not change state")
	}

	// Authorized payloads: secret-free even with the credential in env.
	for _, rcmd := range []string{"/usage", "/budget", "/providers"} {
		a.HandleTelegram(context.Background(), 42, rcmd)
	}
	msgs = sink.waitForExact(4, notifyWaitTimeout)
	for _, m := range msgs[4:] {
		for _, bad := range []string{"sk-test-not-real", "HYBRID_TEST_CLOUD_KEY", "api_key"} {
			if strings.Contains(m, bad) {
				t.Fatalf("report payload leaked %q: %q", bad, m)
			}
		}
	}
}

// The /cloud override narrows access only: paid admission is refused at the
// request boundary while local inference and routing continue.
func TestCloudOverrideRefusesPaidRequests(t *testing.T) {
	cfg, _ := loadRouterConfig(t)
	cfg.CloudEnabled = true
	if !cfg.CloudProviderAllowed("qwencloud") {
		t.Fatal("baseline: cloud allowed")
	}
	off := cfg
	off.CloudDisabled = true
	if off.CloudProviderAllowed("qwencloud") {
		t.Fatal("/cloud off must revoke cloud at routing")
	}
	l, err := OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := cfg.Inference.Ledger.ledgerLocation()
	if _, err := l.Admit(AdmitRequest{Project: "p", Provider: "qwencloud", Model: "qwen3-coder", Role: "implement", EstimateMicro: 1_000, Currency: "USD"}, CloudBudget{}, 0, loc); err != nil {
		t.Fatalf("baseline admission must succeed: %v", err)
	}
	if _, err := cloudAdmitWithCfg(off); err == nil {
		t.Fatal("/cloud off must refuse cloud admission")
	} else if !strings.Contains(err.Error(), "cloud_disabled") && !strings.Contains(err.Error(), "/cloud off") {
		t.Fatalf("refusal must be explicit: %v", err)
	}
	// Local inference keeps running under the override.
	res, err := cloudAdmitWithCfgScoped(off, "mac-studio", "qwen2.5:7b")
	if err != nil || res.Provider != "" {
		t.Fatalf("local admission must stay unaffected: %v %+v", err, res)
	}
	_ = loc
}

func cloudAdmitWithCfg(cfg Config) (Reservation, error) {
	return cloudAdmit(cfg, "qwencloud", "qwen3-coder", "implement", 0)
}

func cloudAdmitWithCfgScoped(cfg Config, provider, model string) (Reservation, error) {
	return cloudAdmit(cfg, provider, model, "implement", 0)
}

// Validation: the daily summary must carry a parseable time + IANA zone.
func TestReportsConfigValidation(t *testing.T) {
	cfg := Config{}
	cfg.Reports.DailySummary = DailySummaryConfig{Enabled: true, Time: "08:00", Timezone: "Europe/Madrid"}
	if err := validateReports(cfg); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cfg.Reports.DailySummary.Time = "25:99"
	if err := validateReports(cfg); err == nil {
		t.Fatal("bad time must fail")
	}
	cfg.Reports.DailySummary.Time = "08:00"
	cfg.Reports.DailySummary.Timezone = "Mars/Olympus"
	if err := validateReports(cfg); err == nil {
		t.Fatal("bad timezone must fail")
	}
	cfg.Reports.DailySummary = DailySummaryConfig{}
	if err := validateReports(cfg); err != nil {
		t.Fatalf("disabled summary must validate trivially: %v", err)
	}
}
