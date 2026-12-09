package autopilot

// Post-merge CI watchdog regression tests (issue #75). Everything runs
// offline: GitHub is faked with PATH-stub gh binaries (recording argv into
// $GH_LOG), Pi with PATH-stub pi binaries emitting settled JSONL sessions,
// and time with the App's fake-clock seam. No live credentials.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// mhConfigBase builds the enabled watchdog config on the shared test config.
func mhConfigBase(t *testing.T) Config {
	t.Helper()
	cfg := testConfig(t.TempDir())
	cfg.MainHealth = MainHealth{
		Enabled: true, PollSeconds: 1, DiscoveryGraceSeconds: 180,
		TimeoutSeconds: 3600, MaxRepairAttempts: 3,
	}
	cfg.Models["recover"] = ModelProfile{Provider: "omlx", ID: "reviewer", Thinking: "medium"}
	return cfg
}

// mhFixture builds an App with the watchdog enabled over a durable state file.
func mhFixture(t *testing.T, mutate func(*Config)) *App {
	t.Helper()
	cfg := mhConfigBase(t)
	if mutate != nil {
		mutate(&cfg)
	}
	a := &App{cfg: cfg, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	return a
}

// mhGH installs a stub gh executing the given script body (after the argv
// recorder); every invocation is recorded in $GH_LOG.
func mhGH(t *testing.T, body string) string {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ -n \"${GH_LOG:-}\" ]; then printf '%s\\n' \"$*\" >> \"$GH_LOG\"; fi\n" +
		body + "\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "gh.log")
	t.Setenv("GH_LOG", logPath)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

// mhStubPi installs a stub pi that answers every session with one settled
// assistant message carrying exactly text.
func mhStubPi(t *testing.T, text string) {
	t.Helper()
	bin := t.TempDir()
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(text)
	script := "#!/bin/sh\ncat <<'EOF'\n" +
		`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"` + escaped + `"}]}}` + "\n" +
		`{"type":"agent_settled","aborted":false}` + "\nEOF\n"
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

const mhDiagnosisJSON = `{"classification":"code","root_cause":"release workflow references a removed make target","proposed_scope":"fix the release workflow target","acceptance_criteria":["release workflow is green on main"],"verification_commands":["make release-dry"]}`

func mhRunJSON(databaseID int, sha, workflow, event, status, conclusion string) string {
	return fmt.Sprintf(`{"databaseId":%d,"name":"build","workflowName":%q,"headSha":%q,"event":%q,"status":%q,"conclusion":%q,"url":"https://github.com/owner/repo/actions/runs/%d","createdAt":"2026-01-01T00:00:00Z"}`,
		databaseID, workflow, sha, event, status, conclusion, databaseID)
}

// mhGHFull installs the single stub gh for a test: `run list` answers per
// commit SHA from bySHA (unregistered SHAs answer an empty list) and
// extraCases provides the additional `"$1 $2"` case arms (each ending in
// `;;`). Every invocation is recorded in $GH_LOG; unhandled arms fail loudly.
func mhGHFull(t *testing.T, bySHA map[string]string, extraCases string) string {
	t.Helper()
	cases := &strings.Builder{}
	for _, sha := range sortedKeys(bySHA) {
		fmt.Fprintf(cases, "      %s)\n", sha)
		cases.WriteString("        cat <<'EOF'\n" + bySHA[sha] + "\nEOF\n        ;;\n")
	}
	body := `    case "$1 $2" in
      "run list")
        sha=""
        prev=""
        for arg in "$@"; do
          if [ "$prev" = "--commit" ]; then sha="$arg"; fi
          prev="$arg"
        done
        case "$sha" in
` + cases.String() + `      *)
          echo "[]"
          ;;
        esac
        ;;
` + extraCases + `      *)
        echo "stub gh: unhandled: $*" >&2
        exit 1
        ;;
    esac
    exit 0`
	return mhGH(t, body)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func mhLoad(t *testing.T, a *App) mainHealthFile {
	t.Helper()
	a.mhMu.Lock()
	defer a.mhMu.Unlock()
	f, err := a.loadMainHealthLocked()
	if err != nil {
		t.Fatalf("watchdog state unreadable: %v", err)
	}
	return f
}

// mhSetClock installs a fake clock seam at start.
func mhSetClock(t *testing.T, a *App, start time.Time) *time.Time {
	t.Helper()
	now := start
	a.mhNow = func() time.Time { return now }
	return &now
}

// --- Config validation ---------------------------------------------------------

func TestMainHealthConfigDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	base := `repo: owner/repo
state_dir: ./work
check_commands: ["go test ./..."]
models:
  investigate: {provider: ollama, id: reviewer, thinking: low}
  plan: {provider: ollama, id: planner, thinking: medium}
  implement: {provider: ollama, id: coder, thinking: "off"}
  review: {provider: ollama, id: reviewer, thinking: low}
  chat: {provider: ollama, id: reviewer, thinking: low}
allowed_models: [planner, coder, reviewer]
telegram_chat_id: 123
`
	// Default off: an absent block is always valid (byte-identical legacy).
	if err := os.WriteFile(path, []byte(base), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MainHealth.Enabled {
		t.Fatal("main_health must default to disabled")
	}
	if cfg.Models["recover"].ID != cfg.Models["plan"].ID {
		t.Fatalf("recover must inherit the plan profile when absent: %+v", cfg.Models["recover"])
	}
	// Enabled: documented defaults are applied.
	enabled := base + "main_health:\n  enabled: true\n"
	if err := os.WriteFile(path, []byte(enabled), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	mh := cfg.MainHealth
	if !mh.Enabled || mh.PollSeconds != defaultMainHealthPollSeconds ||
		mh.DiscoveryGraceSeconds != defaultMainHealthGraceSeconds ||
		mh.TimeoutSeconds != defaultMainHealthTimeoutSeconds ||
		mh.MaxRepairAttempts != defaultMainHealthMaxRepairAttempt {
		t.Fatalf("unexpected enabled defaults: %+v", mh)
	}
	// An explicit recover model must be in allowed_models.
	badRecover := strings.Replace(base,
		"  chat: {provider: ollama, id: reviewer, thinking: low}\n",
		"  chat: {provider: ollama, id: reviewer, thinking: low}\n  recover: {provider: ollama, id: not-allowed, thinking: high}\n", 1) +
		"main_health:\n  enabled: true\n"
	if err := os.WriteFile(path, []byte(badRecover), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(path); err == nil || !strings.Contains(err.Error(), "allowed_models") {
		t.Fatalf("explicit recover model outside allowed_models must be rejected: %v", err)
	}
	// Invalid selectors and inverted windows reject the whole config.
	for _, bad := range []string{
		base + "main_health:\n  enabled: true\n  workflows: [\"../evil\"]\n",
		base + "main_health:\n  enabled: true\n  timeout_seconds: 60\n  discovery_grace_seconds: 180\n",
		base + "main_health:\n  enabled: true\n  poll_seconds: -5\n",
	} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadConfig(path); err == nil {
			t.Fatalf("invalid main_health config must be rejected: %q", bad)
		}
	}
}

// --- Pure classification --------------------------------------------------------

func TestClassifyMainHealthRuns(t *testing.T) {
	merged := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	w := mainHealthWatch{Repo: "owner/repo", SHA: "abc", Branch: "main", MergedAt: merged, Status: "monitoring"}
	grace := 180 * time.Second
	timeout := time.Hour
	run := func(status, conclusion string) mainHealthRun {
		return mainHealthRun{DatabaseID: 1, Name: "build", WorkflowName: "CI", HeadSHA: "abc", Event: "push", Status: status, Conclusion: conclusion, CreatedAt: merged.Add(time.Minute)}
	}
	cases := []struct {
		name   string
		runs   []mainHealthRun
		sels   []string
		now    time.Time
		status string
		cause  string
	}{
		{"success is healthy", []mainHealthRun{run("completed", "success")}, nil, merged.Add(5 * time.Minute), "healthy", ""},
		{"pending never healthy", []mainHealthRun{run("in_progress", "")}, nil, merged.Add(5 * time.Minute), "monitoring", ""},
		{"failure wins", []mainHealthRun{run("completed", "failure")}, nil, merged.Add(5 * time.Minute), "failed", "failed"},
		{"skipped is not success", []mainHealthRun{run("completed", "skipped")}, nil, merged.Add(5 * time.Minute), "monitoring", ""},
		{"cancelled is not success", []mainHealthRun{run("completed", "cancelled")}, nil, merged.Add(5 * time.Minute), "monitoring", ""},
		{"empty list within grace is delayed, not missing", nil, nil, merged.Add(60 * time.Second), "monitoring", ""},
		{"empty list beyond grace is missing", nil, nil, merged.Add(10 * time.Minute), "failed", "missing"},
		{"no success within timeout times out", []mainHealthRun{run("completed", "skipped")}, nil, merged.Add(2 * time.Hour), "failed", "timeout"},
		{"pull_request events never count", []mainHealthRun{{DatabaseID: 2, Name: "build", WorkflowName: "CI", HeadSHA: "abc", Event: "pull_request", Status: "completed", Conclusion: "success", CreatedAt: merged.Add(time.Minute)}}, nil, merged.Add(10 * time.Minute), "failed", "missing"},
		{"unrelated SHA is excluded", []mainHealthRun{{DatabaseID: 3, Name: "build", WorkflowName: "CI", HeadSHA: "other", Event: "push", Status: "completed", Conclusion: "success", CreatedAt: merged.Add(time.Minute)}}, nil, merged.Add(10 * time.Minute), "failed", "missing"},
		{"selector requires every workflow", []mainHealthRun{run("completed", "success")}, []string{"CI", "Release"}, merged.Add(5 * time.Minute), "monitoring", ""},
		{"selector timeout", []mainHealthRun{run("completed", "success")}, []string{"CI", "Release"}, merged.Add(2 * time.Hour), "failed", "timeout"},
		{"selector never matched is missing past grace", []mainHealthRun{run("completed", "success")}, []string{"Release"}, merged.Add(10 * time.Minute), "failed", "missing"},
		{"selector never matched stays monitoring within grace", []mainHealthRun{run("completed", "success")}, []string{"Release"}, merged.Add(time.Minute), "monitoring", ""},
		{"selectors cannot be inferred green: only unselected runs are missing", []mainHealthRun{{DatabaseID: 4, Name: "deploy", WorkflowName: "Deploy", HeadSHA: "abc", Event: "push", Status: "completed", Conclusion: "failure", CreatedAt: merged.Add(time.Minute)}}, []string{"CI"}, merged.Add(10 * time.Minute), "failed", "missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, cause, _, _, _ := classifyMainHealthRuns(w, tc.runs, tc.sels, grace, timeout, tc.now)
			if status != tc.status || cause != tc.cause {
				t.Fatalf("got status=%s cause=%s, want status=%s cause=%s", status, cause, tc.status, tc.cause)
			}
		})
	}
}

// --- Registration, persistence, dedupe ------------------------------------------

func TestRegisterMainHealthMergePersistsAndDedupes(t *testing.T) {
	a := mhFixture(t, nil)
	ctx := context.Background()
	s := State{PRNumber: 12, BaseBranch: "main"}
	if err := a.registerMainHealthMerge(ctx, s, "sha-1"); err != nil {
		t.Fatal(err)
	}
	// Idempotent by repository/SHA (merge + reconciliation paths both call it).
	if err := a.registerMainHealthMerge(ctx, s, "sha-1"); err != nil {
		t.Fatal(err)
	}
	f := mhLoad(t, a)
	if len(f.Watches) != 1 || f.Watches[0].SHA != "sha-1" || f.Watches[0].Status != "monitoring" || f.Watches[0].PR != 12 || f.Watches[0].Branch != "main" {
		t.Fatalf("unexpected watch record: %+v", f.Watches)
	}
	// A restart re-reads the same durable state: no loss, no duplicate.
	b := mhFixture(t, nil)
	b.cfg.StateDir = a.cfg.StateDir
	if err := b.registerMainHealthMerge(ctx, s, "sha-1"); err != nil {
		t.Fatal(err)
	}
	if f := mhLoad(t, b); len(f.Watches) != 1 {
		t.Fatalf("restart re-registration must dedupe, got %+v", f.Watches)
	}
	// Feature disabled: registration is a no-op (byte-identical legacy).
	off := mhFixture(t, func(c *Config) { c.MainHealth.Enabled = false })
	if err := off.registerMainHealthMerge(ctx, s, "sha-9"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(off.mainHealthPath()); !os.IsNotExist(err) {
		t.Fatal("disabled watchdog must not create state")
	}
}

// --- Green PR then red main: the full incident lifecycle -----------------------

func TestMainHealthGreenPRThenRedMainIncidentLifecycle(t *testing.T) {
	ctx := context.Background()
	a := mhFixture(t, nil)
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := mhSetClock(t, a, start)
	mhStubPi(t, mhDiagnosisJSON)
	// The single fake GitHub: green/red/repair run lists, bounded evidence
	// capture, repair issue creation/lookup and the PR gate used by the
	// external-merge reconciliation.
	mhGHFull(t, map[string]string{
		"sha-green":  "[" + mhRunJSON(11, "sha-green", "CI", "push", "completed", "success") + "]",
		"sha-red":    "[" + mhRunJSON(91, "sha-red", "CI", "push", "completed", "failure") + "]",
		"sha-repair": "[" + mhRunJSON(92, "sha-repair", "CI", "push", "completed", "success") + "]",
	}, `      "run view")
        echo "make: *** No rule to make target 'release-dry'.  Stop."
        ;;
      "pr diff")
        echo "diff --git a/Makefile b/Makefile"
        ;;
      "issue list")
        echo "[]"
        ;;
      "issue create")
        echo "https://github.com/owner/repo/issues/777"
        ;;
      "issue view")
        echo '{"number":777,"title":"Main health repair","body":"repair","url":"https://github.com/owner/repo/issues/777","state":"OPEN"}'
        ;;
      "pr view")
        echo '{"state":"OPEN","isDraft":false,"headRefOid":"head","baseRefName":"main","body":"","reviewDecision":"","mergeStateStatus":"CLEAN","mergedAt":null,"mergeCommit":null}'
        ;;
      "api")
        exit 1
        ;;
`)

	// The ordinary issue in flight when red main lands: it must be suspended
	// safely with its full delivery state preserved.
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 100, Title: "ordinary work", URL: "https://github.com/owner/repo/issues/100"}
		s.Phase = "ci"
		s.Repo = "owner/repo"
		s.BaseBranch = "main"
		s.PRNumber = 101
		s.ReviewedFingerprint = "stale-review"
		s.PublishedFingerprint = "published"
	}); err != nil {
		t.Fatal(err)
	}

	// A successful managed merge (green PR) registers its merge SHA and stays
	// healthy: ordinary work continues, no incident.
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 1, BaseBranch: "main"}, "sha-green"); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx)
	if f := mhLoad(t, a); len(f.Watches) != 1 || f.Watches[0].Status != "healthy" || f.Incident != nil {
		t.Fatalf("green merge must be healthy without incident: %+v", f)
	}

	// The next managed merge is red on main: the watch fails, the incident
	// opens and the ordinary issue is durably suspended.
	*clock = start.Add(10 * time.Minute)
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 2, BaseBranch: "main"}, "sha-red"); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx)
	f := mhLoad(t, a)
	if f.Incident == nil {
		t.Fatal("red main must open a main-health incident")
	}
	inc := f.Incident
	if inc.Phase != "diagnosing" || inc.Cause != "failed" || inc.Workflow != "CI" || inc.RunID != 91 {
		t.Fatalf("unexpected incident: %+v", inc)
	}
	if !inc.Suspended || inc.SuspendedIssue != 100 || inc.SuspendedPhase != "ci" {
		t.Fatalf("ordinary issue must be suspended with resume metadata: %+v", inc)
	}
	if _, err := os.Stat(a.mainHealthSuspendedPath()); err != nil {
		t.Fatalf("suspended delivery state must be persisted: %v", err)
	}

	// The next tick diagnoses with the recovery model and creates exactly one
	// repair issue (the supervisor creates it, never the LLM directly).
	a.mainHealthTick(ctx)
	f = mhLoad(t, a)
	if f.Incident == nil || f.Incident.Phase != "awaiting_repair" || f.Incident.RepairIssue != 777 {
		t.Fatalf("diagnosis must produce one repair issue: %+v", f.Incident)
	}
	if !strings.Contains(f.Incident.Diagnosis, "make target") {
		t.Fatalf("diagnosis root cause not recorded: %q", f.Incident.Diagnosis)
	}
	logData, _ := os.ReadFile(os.Getenv("GH_LOG"))
	if n := strings.Count(string(logData), "issue create"); n != 1 {
		t.Fatalf("exactly one repair issue may be created, got %d:\n%s", n, logData)
	}

	// The work gate activates the repair issue through the normal pipeline and
	// keeps ordinary work suspended.
	handled, err := a.mainHealthWorkGate(ctx, a.snapshot())
	if err != nil || !handled {
		t.Fatalf("work gate must handle the open incident: handled=%t err=%v", handled, err)
	}
	s := a.snapshot()
	if s.Issue.Number != 777 || s.Phase != "repository_setup" {
		t.Fatalf("repair issue must be activated through the pipeline: %+v", s.Issue)
	}

	// The repair merge lands: its merge SHA is monitored with the same health
	// criteria. A green repair merge alone does not resume: the repair issue's
	// pipeline must finish first (never strand the issue open on GitHub).
	*clock = start.Add(20 * time.Minute)
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 777, BaseBranch: "main"}, "sha-repair"); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx)
	if f := mhLoad(t, a); f.Incident == nil {
		t.Fatal("incident must stay open until the repair pipeline finishes")
	}
	// The repair issue finishes (its record lands in completed.json).
	if err := a.recordIssue("completed.json", 777); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx)
	f = mhLoad(t, a)
	if f.Incident != nil {
		t.Fatalf("a healthy repair merge must resolve the incident: %+v", f.Incident)
	}
	if len(f.History) != 1 || f.History[0].Outcome != "repaired" || f.History[0].RepairIssue != 777 {
		t.Fatalf("incident history must record the resolution: %+v", f.History)
	}
	// Resumption: the suspended ordinary issue is back with its state, and
	// stale review evidence is invalidated because main moved.
	s = a.snapshot()
	if s.Issue.Number != 100 || s.Phase != "ci" || s.PRNumber != 101 {
		t.Fatalf("suspended issue must resume exactly: %+v", s.Issue)
	}
	if s.ReviewedFingerprint != "" {
		t.Fatal("stale review evidence must be invalidated on resumption")
	}
	if _, err := os.Stat(a.mainHealthSuspendedPath()); !os.IsNotExist(err) {
		t.Fatal("suspended state file must be consumed on resumption")
	}
}

// --- Deduplication of the repair issue ------------------------------------------

func TestMainHealthRepairIssueDedupesAcrossRestart(t *testing.T) {
	ctx := context.Background()
	a := mhFixture(t, nil)
	mhSetClock(t, a, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	mhStubPi(t, mhDiagnosisJSON)
	key := "owner/repo@sha-red:CI"
	marker := fmt.Sprintf("%s key=%s attempt=1", mainHealthRepairMarker, key)
	mhGHFull(t, map[string]string{
		"sha-red": "[" + mhRunJSON(91, "sha-red", "CI", "push", "completed", "failure") + "]",
	}, `      "run view")
        echo "test assertions failed"
        ;;
      "issue list")
        cat <<'EOF'
[{"number":778,"body":"manual repair `+marker+`"}]
EOF
        ;;
`)
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 2, BaseBranch: "main"}, "sha-red"); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx) // opens the incident
	a.mainHealthTick(ctx) // diagnosis finds the existing marker issue
	f := mhLoad(t, a)
	if f.Incident == nil || f.Incident.Phase != "awaiting_repair" || f.Incident.RepairIssue != 778 {
		t.Fatalf("existing repair issue must be reused, not duplicated: %+v", f.Incident)
	}
	logData, _ := os.ReadFile(os.Getenv("GH_LOG"))
	if strings.Contains(string(logData), "issue create") {
		t.Fatalf("deduplicated repair must not create a second issue:\n%s", logData)
	}
}

// --- Transient infrastructure failures: bounded deterministic reruns ------------

func TestMainHealthTransientFailureUsesBoundedRerun(t *testing.T) {
	ctx := context.Background()
	a := mhFixture(t, func(c *Config) { c.CIRerunPatterns = []string{"ECONNRESET"} })
	mhSetClock(t, a, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	mhGHFull(t, map[string]string{
		"sha-red": "[" + mhRunJSON(91, "sha-red", "CI", "push", "completed", "failure") + "]",
	}, `      "run view")
        echo "error: Get \"https://api.github.com\": read: connection reset by ECONNRESET"
        ;;
      "run rerun")
        exit 0
        ;;
`)
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 2, BaseBranch: "main"}, "sha-red"); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx) // fails + opens the incident
	a.mainHealthTick(ctx) // diagnosis: transient pattern -> bounded rerun
	f := mhLoad(t, a)
	if f.Incident == nil || f.Incident.RerunsUsed != 1 {
		t.Fatalf("transient failure must consume one bounded rerun: %+v", f.Incident)
	}
	if f.Incident.Phase != "diagnosing" || f.Incident.RepairIssue != 0 {
		t.Fatalf("transient rerun must not create a repair issue: %+v", f.Incident)
	}
	for _, w := range f.Watches {
		if w.Status != "monitoring" {
			t.Fatalf("rerun must put the watch back to monitoring: %+v", w)
		}
	}
	logData, _ := os.ReadFile(os.Getenv("GH_LOG"))
	if !strings.Contains(string(logData), "run rerun 91 --failed") {
		t.Fatalf("expected a bounded rerun of the failed run:\n%s", logData)
	}
	if strings.Contains(string(logData), "issue create") {
		t.Fatal("transient outages must not create code-fix issues")
	}
}

// --- Restart during monitoring ---------------------------------------------------

func TestMainHealthRestartResumesMonitoringAndKeepsOneIncident(t *testing.T) {
	ctx := context.Background()
	a := mhFixture(t, nil)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	mhSetClock(t, a, now)
	mhStubPi(t, "not a diagnosis") // hermetic: the real pi binary must never run
	mhGHFull(t, nil, "")           // every SHA: no runs at all
	// A crash happened while a merge watch was monitoring: the durable file
	// survived; the restart re-reads it (registered 2h ago, past grace).
	stale := mainHealthFile{Watches: []mainHealthWatch{{
		Repo: "owner/repo", SHA: "sha-old", PR: 5, Branch: "main",
		MergedAt: now.Add(-2 * time.Hour), Status: "monitoring",
	}}}
	data, _ := json.MarshalIndent(stale, "", "  ")
	if err := os.MkdirAll(a.cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.mainHealthPath(), data, 0600); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx)
	f := mhLoad(t, a)
	if len(f.Watches) != 1 || f.Watches[0].Status != "failed" || f.Watches[0].Cause != "missing" {
		t.Fatalf("restart must resume monitoring and classify missing runs: %+v", f.Watches)
	}
	if f.Incident == nil || f.Incident.Cause != "missing" {
		t.Fatalf("missing runs must open an incident: %+v", f.Incident)
	}
	// One active incident per project: a second failure never opens another.
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 6, BaseBranch: "main"}, "sha-two"); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx)
	if f := mhLoad(t, a); f.Incident == nil || len(f.History) != 0 {
		t.Fatalf("a second failed watch must not replace the open incident: %+v", f)
	}
}

// --- Diagnosis failure blocks and alerts (never fabricates a ticket) -------------

func TestMainHealthInvalidDiagnosisBlocks(t *testing.T) {
	ctx := context.Background()
	a := mhFixture(t, nil)
	mhSetClock(t, a, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	mhStubPi(t, "I cannot help with that.") // not a diagnosis
	mhGHFull(t, map[string]string{
		"sha-red": "[" + mhRunJSON(91, "sha-red", "CI", "push", "completed", "failure") + "]",
	}, `      "run view")
        echo "test assertions failed"
        ;;
      "issue list")
        echo "[]"
        ;;
`)
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 2, BaseBranch: "main"}, "sha-red"); err != nil {
		t.Fatal(err)
	}
	a.mainHealthTick(ctx)
	a.mainHealthTick(ctx)
	f := mhLoad(t, a)
	if f.Incident == nil || f.Incident.Phase != "blocked" || f.Incident.BlockedReason == "" {
		t.Fatalf("invalid diagnosis must block with a recorded reason: %+v", f.Incident)
	}
	logData, _ := os.ReadFile(os.Getenv("GH_LOG"))
	if strings.Contains(string(logData), "issue create") {
		t.Fatal("a failed diagnosis must never fabricate a repair issue")
	}
	// The work gate keeps ordinary work paused while blocked.
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 100, Title: "ordinary"}
		s.Phase = "implement"
	}); err != nil {
		t.Fatal(err)
	}
	handled, err := a.mainHealthWorkGate(ctx, a.snapshot())
	if err != nil || !handled {
		t.Fatalf("blocked incident must keep ordinary work paused: handled=%t err=%v", handled, err)
	}
}

// --- Operator override -----------------------------------------------------------

func TestMainHealthOperatorResumeOverrides(t *testing.T) {
	ctx := context.Background()
	a := mhFixture(t, nil)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := mhSetClock(t, a, now)
	mhStubPi(t, "not a diagnosis")
	mhGHFull(t, nil, "")
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 100, Title: "ordinary"}
		s.Phase = "implement"
		s.Repo = "owner/repo"
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.registerMainHealthMerge(ctx, State{PRNumber: 2, BaseBranch: "main"}, "sha-old"); err != nil {
		t.Fatal(err)
	}
	*clock = now.Add(10 * time.Minute) // past the discovery grace
	a.mainHealthTick(ctx)              // missing runs -> incident + suspension
	if mhLoad(t, a).Incident == nil {
		t.Fatal("expected an open incident")
	}
	if err := a.mainHealthOperatorResume(); err != nil {
		t.Fatal(err)
	}
	f := mhLoad(t, a)
	if f.Incident != nil {
		t.Fatal("operator resume must clear the incident")
	}
	if len(f.History) != 1 || f.History[0].Outcome != "operator_override" {
		t.Fatalf("operator intervention must be recorded: %+v", f.History)
	}
	s := a.snapshot()
	if s.Issue.Number != 100 || s.Phase != "implement" {
		t.Fatalf("operator resume must restore the suspended issue: %+v", s.Issue)
	}
	// Resume without an incident is a loud no-op error.
	if err := a.mainHealthOperatorResume(); err == nil {
		t.Fatal("resume without an open incident must fail")
	}
}

// --- Queue prioritization ---------------------------------------------------------

func TestPrioritizeMainHealthRepairs(t *testing.T) {
	issues := []QueueIssue{
		{Number: 1, Body: "ordinary work"},
		{Number: 2, Body: "repair: " + mainHealthRepairMarker + " key=x attempt=1"},
		{Number: 3, Body: "ordinary work"},
	}
	queue := prioritizeMainHealthRepairs(issues, []int{1, 3, 2})
	if len(queue) != 3 || queue[0] != 2 || queue[1] != 1 || queue[2] != 3 {
		t.Fatalf("repair issues must float to the front, others keep order: %v", queue)
	}
	// No repair issues: the planned order is untouched.
	queue = prioritizeMainHealthRepairs(issues[:2], []int{1, 3})
	if queue[0] != 1 || queue[1] != 3 {
		t.Fatalf("non-repair queues must be untouched: %v", queue)
	}
}

// --- Concurrency: registration vs monitoring (run with -race) ---------------------

func TestMainHealthConcurrentRegistrationAndTick(t *testing.T) {
	ctx := context.Background()
	a := mhFixture(t, nil)
	mhGHFull(t, nil, "") // empty run lists
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sha := fmt.Sprintf("sha-%d", i)
			if err := a.registerMainHealthMerge(ctx, State{PRNumber: i, BaseBranch: "main"}, sha); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.mainHealthTick(ctx)
	}()
	wg.Wait()
	f := mhLoad(t, a)
	if len(f.Watches) != 8 {
		t.Fatalf("concurrent registrations must all persist: %d", len(f.Watches))
	}
}
