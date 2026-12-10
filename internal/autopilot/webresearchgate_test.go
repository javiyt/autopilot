package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Research-required gates and operator alerts (issue #64).
//
// The acceptance criteria under test:
//   - all-provider failure CANNOT produce a green research-required
//     handoff (the evidence tree stays empty, the handoff is stamped
//     "required-missing" and the publish gate blocks);
//   - optional research degrades explicitly ("degraded" status);
//   - provider-failure notifications deduplicate (one per episode) and
//     carry redacted actionable diagnostics;
//   - resume works after recovery (evidence recorded again -> gate opens,
//     alert episode resets).

// The pure gate decision: required without evidence never proceeds and is
// never green; required with evidence is verified; optional degradation is
// explicit; anything else carries no research status.
func TestDecideResearchHandoff(t *testing.T) {
	cases := []struct {
		name       string
		required   bool
		evidence   bool
		degraded   bool
		wantStatus string
		wantGo     bool
	}{
		{"all-provider failure: required, no evidence", true, false, false, researchHandoffMissing, false},
		{"required with evidence is green", true, true, false, researchHandoffVerified, true},
		{"optional research degraded explicitly", false, false, true, researchHandoffDegraded, true},
		{"healthy optional research carries no status", false, false, false, "", true},
		{"degradation never overrides a missing required gate", true, false, true, researchHandoffMissing, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, proceed := decideResearchHandoff(tc.required, tc.evidence, tc.degraded)
			if status != tc.wantStatus || proceed != tc.wantGo {
				t.Fatalf("decideResearchHandoff(%v,%v,%v) = (%q,%v), want (%q,%v)", tc.required, tc.evidence, tc.degraded, status, proceed, tc.wantStatus, tc.wantGo)
			}
		})
	}
}

// The investigation marker is additive: RESEARCH_REQUIRED parses (with
// heading/bold decoration) alongside the pre-#64 markers.
func TestInvestigateStatusResearchRequired(t *testing.T) {
	for _, report := range []string{
		"STATUS: RESEARCH_REQUIRED\n\nThe vendor API contract must be verified.",
		"# Report\n**STATUS: RESEARCH_REQUIRED**",
		"preamble line\n  STATUS: RESEARCH_REQUIRED  \nrest",
	} {
		status, ok := investigateStatus(report)
		if !ok || status != "RESEARCH_REQUIRED" {
			t.Fatalf("marker must parse in %q: got (%q,%v)", report, status, ok)
		}
	}
	// Pre-#64 markers are unchanged, and a RESEARCH_REQUIRED report never
	// downgrades to READY.
	if status, ok := investigateStatus("STATUS: READY"); !ok || status != "READY" {
		t.Fatalf("READY marker regressed: %q", status)
	}
	if status, ok := investigateStatus("STATUS: BLOCKED"); !ok || status != "BLOCKED" {
		t.Fatalf("BLOCKED marker regressed: %q", status)
	}
}

func TestResearchRequestFailed(t *testing.T) {
	ok := &ResearchReport{Results: []SearchHit{{URL: "https://a.example"}}}
	empty := &ResearchReport{}
	partial := &ResearchReport{Failures: []ResearchFailure{{Provider: "searxng", Class: "search-timeout"}}}
	allFailed := &ResearchReport{Failures: []ResearchFailure{{Provider: "a", Class: "search-unavailable"}, {Provider: "b", Class: "search-unavailable"}}}
	if researchRequestFailed(ok, nil) {
		t.Fatal("successful search must not count as a failure")
	}
	if researchRequestFailed(empty, nil) {
		t.Fatal("an empty-but-successful search is not a provider failure")
	}
	if !researchRequestFailed(partial, fmt.Errorf("x")) {
		t.Fatal("a router error must count as a failure")
	}
	if !researchRequestFailed(allFailed, nil) {
		t.Fatal("a report with zero results and failures is an all-provider failure")
	}
	if researchRequestFailed(nil, nil) != true {
		t.Fatal("a nil report must count as a failure")
	}
}

// The pure alert dedup state machine: one failure message per episode,
// silence while the episode persists, one recovery message, and a fresh
// episode alerts again.
func TestDecideResearchAlertDedup(t *testing.T) {
	start := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	state := researchAlertState{}

	d := decideResearchAlert(state, true, "search: searxng=search-unavailable", start)
	if !d.Notify || !strings.Contains(d.Message, "searxng=search-unavailable") || !strings.Contains(d.Message, "doctor") {
		t.Fatalf("first failure must notify with actionable diagnostics: %+v", d)
	}
	if !d.State.Notified || !d.State.Since.Equal(start) || !d.State.Degraded {
		t.Fatalf("episode state must persist: %+v", d.State)
	}
	state = d.State
	for i := 0; i < 5; i++ {
		d = decideResearchAlert(state, true, "search: searxng=search-unavailable", start.Add(time.Duration(i+1)*time.Minute))
		if d.Notify {
			t.Fatalf("failure #%d within the episode must stay silent (dedup)", i+2)
		}
	}
	d = decideResearchAlert(state, false, "", start.Add(10*time.Minute))
	if !d.Notify || !strings.Contains(d.Message, "recovered") {
		t.Fatalf("recovery must notify exactly once: %+v", d)
	}
	if d.State.Notified || !d.State.Since.IsZero() || d.State.Degraded {
		t.Fatalf("recovery must reset the episode: %+v", d.State)
	}
	state = d.State
	if d = decideResearchAlert(state, false, "", start.Add(11*time.Minute)); d.Notify {
		t.Fatal("successes outside an episode must not notify")
	}
	if d = decideResearchAlert(state, true, "diag", start.Add(12*time.Minute)); !d.Notify {
		t.Fatal("a new episode after recovery must notify again")
	}
}

// The notifier wires the dedup state machine to a send seam with a fake
// clock (no App, no Telegram, no state file) and redacts known secrets.
func TestResearchFailureAlertsNotifier(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))
	var mu sync.Mutex
	var messages []string
	n := newResearchFailureAlerts(nil, "implement", []string{"super-secret-value-123"}, clock)
	n.send = func(msg string) {
		mu.Lock()
		messages = append(messages, msg)
		mu.Unlock()
	}
	report := &ResearchReport{Failures: []ResearchFailure{
		{Provider: "searxng", Class: "search-unavailable", Message: "upstream echoed super-secret-value-123"},
		{Provider: "4get", Class: "search-timeout"},
	}}
	n.ReportFailure("search", report, nil)
	n.ReportFailure("search", report, nil)
	n.ReportFailure("fetch", report, fmt.Errorf("still failing"))
	mu.Lock()
	got := len(messages)
	mu.Unlock()
	if got != 1 {
		t.Fatalf("three failures in one episode must produce exactly one alert, got %d", got)
	}
	if !strings.Contains(messages[0], "searxng=search-unavailable") || !strings.Contains(messages[0], "4get=search-timeout") {
		t.Fatalf("alert must carry provider=class diagnostics: %s", messages[0])
	}
	if strings.Contains(messages[0], "super-secret-value-123") {
		t.Fatalf("alert must redact known secret values: %s", messages[0])
	}
	n.ReportSuccess()
	n.ReportSuccess()
	mu.Lock()
	got = len(messages)
	mu.Unlock()
	if got != 2 || !strings.Contains(messages[1], "recovered") {
		t.Fatalf("recovery must notify exactly once: %v", messages)
	}
	// A fresh episode after recovery alerts again (dedup is per episode).
	n.ReportFailure("search", report, nil)
	mu.Lock()
	got = len(messages)
	mu.Unlock()
	if got != 3 {
		t.Fatalf("a new episode must notify again: %v", messages)
	}
	// A nil notifier is the disabled state: every method is a safe no-op.
	var disabled *researchFailureAlerts
	disabled.ReportFailure("search", report, nil)
	disabled.ReportSuccess()
}

func TestResearchFailureDiagnostics(t *testing.T) {
	report := &ResearchReport{Failures: []ResearchFailure{
		{Provider: "searxng", Class: "search-unavailable", Message: "echo super-secret-value-123 and https://user:***@private.example/x"},
		{Provider: "", Class: ""},
	}}
	diag := researchFailureDiagnostics("search", report, fmt.Errorf("chain failed"), []string{"super-secret-value-123"})
	if strings.Contains(diag, "super-secret-value-123") {
		t.Fatalf("diagnostics must redact secrets: %s", diag)
	}
	if !strings.Contains(diag, "searxng=search-unavailable") || !strings.Contains(diag, "provider=provider-error") || !strings.Contains(diag, "chain failed") {
		t.Fatalf("diagnostics must list provider=class pairs and the bounded error: %s", diag)
	}
	if len(diag) > 420 {
		t.Fatalf("diagnostics must stay bounded: %d", len(diag))
	}
}

// gateApp builds a minimal App over a temp state dir for gate tests.
func gateApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.WebResearch = WebResearch{Enabled: true, AllowedRoles: []string{"implement"}, Search: WebResearchSearch{Backend: "searxng", BackendURL: "http://127.0.0.1:1"}}
	app := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	if err := app.update(func(s *State) {
		s.Issue = Issue{Number: 42, Title: "External contract"}
		s.Phase = "publish"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	return app
}

// The publish gate: research-required WITHOUT evidence blocks publication;
// once a research session records evidence (recovery), the gate opens.
// With web research disabled the gate never fires (default-off invariant).
func TestResearchGateBlocksUnverifiedPublication(t *testing.T) {
	app := gateApp(t)
	if err := app.update(func(s *State) { s.ResearchRequired = true }); err != nil {
		t.Fatal(err)
	}
	s := app.snapshot()
	err := app.researchGateError(s)
	if err == nil || !strings.Contains(err.Error(), "research-required gate") {
		t.Fatalf("research-required without evidence must block publication: %v", err)
	}
	// Recovery: a successful research request records evidence; the gate
	// opens and publication resumes (no other gate changed).
	evPath := app.artifact(42, filepath.Join("attempts", "implement", "20260101T000000.000000000.research.json"))
	rec := newResearchEvidenceRecorder("implement", evPath, nil, nil)
	rec.AddReport("search", &ResearchReport{Provider: "searxng", Query: "vendor api contract", Results: []SearchHit{{Title: "Vendor docs", URL: "https://vendor.example/docs", Provider: "searxng"}}})
	if err := rec.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := app.researchGateError(app.snapshot()); err != nil {
		t.Fatalf("gate must open after evidence exists: %v", err)
	}
	// Default-off: web research disabled disables the gate entirely.
	app.cfg.WebResearch.Enabled = false
	if err := app.researchGateError(app.snapshot()); err != nil {
		t.Fatalf("disabled web research must never gate: %v", err)
	}
	// Non-research issues are never gated.
	app.cfg.WebResearch.Enabled = true
	if err := app.researchGateError(State{Issue: Issue{Number: 42}}); err != nil {
		t.Fatalf("issues without RESEARCH_REQUIRED must never gate: %v", err)
	}
}

func TestRunHasResearchEvidence(t *testing.T) {
	app := gateApp(t)
	if app.runHasResearchEvidence(0) {
		t.Fatal("no issue means no evidence")
	}
	if app.runHasResearchEvidence(42) {
		t.Fatal("empty attempt tree means no evidence")
	}
	path := app.artifact(42, filepath.Join("attempts", "ci", "x.research.json"))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	rec := newResearchEvidenceRecorder("ci", path, nil, nil)
	rec.AddReport("search", &ResearchReport{Provider: "searxng", Query: "q", Results: []SearchHit{{URL: "https://a.example"}}})
	if err := rec.Flush(); err != nil {
		t.Fatal(err)
	}
	if !app.runHasResearchEvidence(42) {
		t.Fatal("a loadable evidence file anywhere in the tree must count")
	}
	// A corrupt evidence file does not count (fail-safe).
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if app.runHasResearchEvidence(42) {
		t.Fatal("corrupt evidence must load as absent")
	}
	_ = data
}

// researchGitApp builds an App with a git checkout so recordHandoff can run.
func researchGitApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := command(context.Background(), checkout, "git", "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(dir)
	return &App{cfg: cfg, checkout: checkout, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
}

// Handoff research status (issue #64): the manifest stamps the explicit
// verdict; all-provider failure (no evidence) can NEVER produce a green
// research-required handoff; optional degradation is explicit; research
// disabled keeps receipts byte-identical (field omitted).
func TestRecordHandoffResearchStatus(t *testing.T) {
	ctx := context.Background()

	t.Run("required without evidence is never green", func(t *testing.T) {
		app := researchGitApp(t)
		app.cfg.WebResearch = WebResearch{Enabled: true, AllowedRoles: []string{"implement"}}
		if err := app.update(func(s *State) {
			s.Issue = Issue{Number: 9, Title: "Vendor contract"}
			s.MergePolicy = "manual"
			s.ResearchRequired = true
		}); err != nil {
			t.Fatal(err)
		}
		if err := app.recordHandoff(ctx, app.snapshot(), "investigate", "plan", "report"); err != nil {
			t.Fatal(err)
		}
		h, err := app.latestHandoff(9)
		if err != nil {
			t.Fatal(err)
		}
		if h.Research != researchHandoffMissing {
			t.Fatalf("required handoff without evidence must be %q, got %q", researchHandoffMissing, h.Research)
		}
		// The next session is warned explicitly about the unverified contract.
		if err := app.update(func(s *State) { s.Phase = "plan" }); err != nil {
			t.Fatal(err)
		}
		if ctxText := app.handoffContext(app.snapshot()); !strings.Contains(ctxText, "research: "+researchHandoffMissing) || !strings.Contains(ctxText, "RESEARCH-REQUIRED but carries no verified web research evidence") {
			t.Fatalf("handoff context must surface the research verdict: %s", ctxText)
		}
	})

	t.Run("required with evidence is verified", func(t *testing.T) {
		app := researchGitApp(t)
		app.cfg.WebResearch = WebResearch{Enabled: true, AllowedRoles: []string{"implement"}}
		if err := app.update(func(s *State) {
			s.Issue = Issue{Number: 9, Title: "Vendor contract"}
			s.MergePolicy = "manual"
			s.ResearchRequired = true
		}); err != nil {
			t.Fatal(err)
		}
		path := app.artifact(9, filepath.Join("attempts", "investigate", "s.research.json"))
		rec := newResearchEvidenceRecorder("investigate", path, nil, nil)
		rec.AddReport("search", &ResearchReport{Provider: "searxng", Query: "q", Results: []SearchHit{{URL: "https://a.example"}}})
		if err := rec.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := app.recordHandoff(ctx, app.snapshot(), "investigate", "plan", "report"); err != nil {
			t.Fatal(err)
		}
		h, _ := app.latestHandoff(9)
		if h.Research != researchHandoffVerified {
			t.Fatalf("required handoff with evidence must be %q, got %q", researchHandoffVerified, h.Research)
		}
	})

	t.Run("optional degradation is explicit", func(t *testing.T) {
		app := researchGitApp(t)
		app.cfg.WebResearch = WebResearch{Enabled: true, AllowedRoles: []string{"implement"}}
		if err := app.update(func(s *State) {
			s.Issue = Issue{Number: 9, Title: "Vendor contract"}
			s.MergePolicy = "manual"
			s.ResearchDegraded = true
		}); err != nil {
			t.Fatal(err)
		}
		if err := app.recordHandoff(ctx, app.snapshot(), "plan", "implement", "report"); err != nil {
			t.Fatal(err)
		}
		h, _ := app.latestHandoff(9)
		if h.Research != researchHandoffDegraded {
			t.Fatalf("degraded optional research must be recorded explicitly, got %q", h.Research)
		}
	})

	t.Run("disabled research keeps receipts byte-identical", func(t *testing.T) {
		app := researchGitApp(t)
		if err := app.update(func(s *State) {
			s.Issue = Issue{Number: 9, Title: "Vendor contract"}
			s.MergePolicy = "manual"
			s.ResearchRequired = true
			s.ResearchDegraded = true
		}); err != nil {
			t.Fatal(err)
		}
		if err := app.recordHandoff(ctx, app.snapshot(), "plan", "implement", "report"); err != nil {
			t.Fatal(err)
		}
		h, _ := app.latestHandoff(9)
		if h.Research != "" {
			t.Fatalf("disabled web research must omit the research field, got %q", h.Research)
		}
	})
}

// End-to-end sidecar behavior (issue #64, AC-1): an ALL-PROVIDER FAILURE
// produces NO research evidence and exactly one deduplicated operator alert
// — a research-required handoff can never turn green. After the providers
// recover, a successful request records evidence again (resume) and the
// recovery transition notifies once.
func TestSidecarProviderFailureGateAndRecovery(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer down.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://a.example","title":"Alpha","content":"body"}]}`)
	}))
	defer up.Close()

	dir := t.TempDir()
	newCfg := func(url string) Config {
		cfg := testConfig(dir)
		cfg.WebResearch = WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"implement"},
			Search:       WebResearchSearch{Backend: "searxng", BackendURL: url},
		}
		return cfg
	}

	clock := newFakeClock(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))
	var mu sync.Mutex
	var messages []string
	alerts := newResearchFailureAlerts(nil, "implement", nil, clock)
	alerts.send = func(msg string) {
		mu.Lock()
		messages = append(messages, msg)
		mu.Unlock()
	}

	app := gateApp(t)
	app.cfg.StateDir = dir
	if err := app.update(func(s *State) { s.ResearchRequired = true }); err != nil {
		t.Fatal(err)
	}

	evPath := app.artifact(42, filepath.Join("attempts", "implement", "s.research.json"))
	evidence := newResearchEvidenceRecorder("implement", evPath, nil, nil)

	// Phase 1: every provider fails.
	bad, err := startWebResearchSidecar(newCfg(down.URL), evidence, alerts)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, bad.url+"/v1/research", strings.NewReader(`{"action":"search","query":"vendor api"}`))
	req.Header.Set("Authorization", "Bearer "+bad.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var failedReport ResearchReport
	_ = json.NewDecoder(res.Body).Decode(&failedReport)
	res.Body.Close()
	bad.shutdown()
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("all-provider failure must answer 502, got %d", res.StatusCode)
	}
	// No evidence is recorded by a failed request (#63 contract): the
	// evidence file must NOT exist, so the research-required gate stays shut.
	if _, err := os.Stat(evPath); !os.IsNotExist(err) {
		t.Fatalf("a failed request must record no evidence: %v", err)
	}
	if err := app.researchGateError(app.snapshot()); err == nil {
		t.Fatal("all-provider failure must leave the research-required gate closed")
	}
	mu.Lock()
	alertCount := len(messages)
	mu.Unlock()
	if alertCount != 1 || !strings.Contains(messages[0], "searxng=") {
		t.Fatalf("the failure episode must notify exactly once with provider diagnostics: %v", messages)
	}

	// Phase 2: providers recover. A successful request records evidence
	// (the gate opens) and the recovery transition notifies once.
	good, err := startWebResearchSidecar(newCfg(up.URL), evidence, alerts)
	if err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodPost, good.url+"/v1/research", strings.NewReader(`{"action":"search","query":"vendor api"}`))
	req.Header.Set("Authorization", "Bearer "+good.token)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	good.shutdown()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("recovered provider must answer 200, got %d", res.StatusCode)
	}
	if _, err := os.Stat(evPath); err != nil {
		t.Fatalf("recovery must record evidence again: %v", err)
	}
	if err := app.researchGateError(app.snapshot()); err != nil {
		t.Fatalf("resume after recovery: gate must open once evidence exists: %v", err)
	}
	mu.Lock()
	alertCount = len(messages)
	mu.Unlock()
	if alertCount != 2 || !strings.Contains(messages[1], "recovered") {
		t.Fatalf("recovery must notify exactly once: %v", messages)
	}
	// A failure within the (now reset) episode alerts again — dedup never
	// swallows a NEW episode.
	bad2, err := startWebResearchSidecar(newCfg(down.URL), nil, alerts)
	if err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodPost, bad2.url+"/v1/research", strings.NewReader(`{"action":"search","query":"x"}`))
	req.Header.Set("Authorization", "Bearer "+bad2.token)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	bad2.shutdown()
	mu.Lock()
	alertCount = len(messages)
	mu.Unlock()
	if alertCount != 3 {
		t.Fatalf("a new failure episode after recovery must notify again: %v", messages)
	}
}

// The persisted dedup state survives a supervisor restart: a notifier built
// over an App seeds from the persisted State fields and mirrors updates
// back, so a restart mid-episode does not duplicate the operator alert.
func TestResearchAlertsPersistDedup(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	app := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	clock := newFakeClock(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))
	n := newResearchFailureAlerts(app, "implement", nil, clock)
	var messages []string
	n.send = func(msg string) { messages = append(messages, msg) }
	report := &ResearchReport{Failures: []ResearchFailure{{Provider: "searxng", Class: "search-unavailable"}}}
	n.ReportFailure("search", report, nil)
	s := app.snapshot()
	if !s.ResearchAlertNotified || s.ResearchAlertSince.IsZero() || !s.ResearchDegraded {
		t.Fatalf("alert episode must persist: %+v", s)
	}
	// Simulate a restart: a fresh notifier seeds from the persisted state.
	n2 := newResearchFailureAlerts(app, "implement", nil, clock)
	n2.send = func(msg string) { messages = append(messages, msg) }
	n2.ReportFailure("search", report, nil)
	if len(messages) != 1 {
		t.Fatalf("a restart mid-episode must not duplicate the alert: %v", messages)
	}
	n2.ReportSuccess()
	s = app.snapshot()
	if s.ResearchAlertNotified || !s.ResearchAlertSince.IsZero() || s.ResearchDegraded {
		t.Fatalf("recovery must reset the persisted episode: %+v", s)
	}
}

// beginIssue resets the research gate and alert episode: a new task starts
// clean (no stale gate from a previous issue).
func TestBeginIssueResetsResearchGate(t *testing.T) {
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(dir)
	app := &App{cfg: cfg, checkout: checkout, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	if err := app.update(func(s *State) {
		s.ResearchRequired = true
		s.ResearchDegraded = true
		s.ResearchAlertNotified = true
		s.ResearchAlertSince = time.Now().UTC()
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.beginIssue(context.Background(), Issue{Number: 77, Title: "New task"}, nil); err != nil {
		t.Fatal(err)
	}
	s := app.snapshot()
	if s.ResearchRequired || s.ResearchDegraded || s.ResearchAlertNotified || !s.ResearchAlertSince.IsZero() {
		t.Fatalf("beginIssue must reset the research gate and alert state: %+v", s)
	}
}
