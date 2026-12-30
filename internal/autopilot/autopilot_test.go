package autopilot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testConfig(dir string) Config {
	return Config{
		Repo: "owner/repo", StateDir: dir, PollSeconds: 1,
		IdleTimeoutMinutes: 1, StageTimeoutMinutes: 1, MaxStageRetries: 3,
		MaxReviewRounds: 3, MaxCIFixes: 2,
		MaxLocalFixes: 3, MaxBaseSyncRounds: 3, CIWaitMinutes: 30, CheckCommands: []string{"make check"},
		Models: map[string]ModelProfile{
			"investigate": {Provider: "omlx", ID: "reviewer", Thinking: "low"},
			"plan":        {Provider: "omlx", ID: "planner", Thinking: "medium"},
			"implement":   {Provider: "omlx", ID: "coder", Thinking: "off"},
			"review":      {Provider: "omlx", ID: "reviewer", Thinking: "low"},
			"chat":        {Provider: "omlx", ID: "reviewer", Thinking: "low"},
		},
		AllowedModels:  []string{"planner", "coder", "reviewer"},
		TelegramChatID: 123,
	}
}

func TestFailureClassification(t *testing.T) {
	cases := map[string]string{
		"Compaction failed: context length exceeded": "memory/context",
		"Metal allocation returned out of memory":    "memory/context",
		"fetch failed EHOSTUNREACH":                  "connection/transient",
		"signal: killed":                             "process-killed (possible OOM)",
		"test assertions failed":                     "execution",
	}
	for input, want := range cases {
		if got := ClassifyFailure(input); got != want {
			t.Errorf("%q: got %q, want %q", input, got, want)
		}
	}
}

func TestReadConfigYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	source := `repo: owner/repo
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
authorized_user_id: 987654321
`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Models["plan"].ID != "planner" || cfg.Models["plan"].Thinking != "medium" {
		t.Fatalf("unexpected YAML models: %+v", cfg.Models)
	}
	if cfg.StateDir != filepath.Join(dir, "work") {
		t.Fatalf("wrong state dir: %s", cfg.StateDir)
	}
	sourceWithUnknown := source + "unknown_setting: true\n"
	if err := os.WriteFile(path, []byte(sourceWithUnknown), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(path); err == nil {
		t.Fatal("unknown YAML setting should be rejected")
	}
}

func TestCheckSummary(t *testing.T) {
	cases := []struct {
		input               string
		pass, pending, fail bool
	}{
		{`[{"name":"unit","bucket":"pass"}]`, true, false, false},
		{`[{"name":"unit","bucket":"pending"}]`, false, true, false},
		{`[{"name":"unit","bucket":"fail","state":"FAILURE"}]`, false, false, true},
		{`[{"name":"skip","bucket":"skipping"}]`, false, false, false},
		{`[{"name":"Build","bucket":"pass","state":"SUCCESS"},{"name":"Build site","bucket":"pass","state":"SUCCESS"},{"name":"Validate RSS sources","bucket":"pass","state":"SUCCESS"},{"name":"Scheduler worker","bucket":"pass","state":"SUCCESS"},{"name":"automerge","bucket":"skipping","state":"SKIPPED"}]`, true, false, false},
		{`[{"name":"unit","bucket":"pass"},{"name":"automerge","bucket":"skipping"},{"name":"lint","bucket":"pending"}]`, false, true, false},
		{`[]`, false, false, false},
	}
	for _, c := range cases {
		got, err := ParseChecks([]byte(c.input))
		if err != nil {
			t.Fatal(err)
		}
		if got.Success != c.pass || got.Pending != c.pending || got.Failed != c.fail {
			t.Errorf("%s: got %+v", c.input, got)
		}
	}
}

func TestExactDeliveryStageOrder(t *testing.T) {
	expected := []string{"repository_setup", "investigate", "plan", "implement", "local_verify", "review", "publish", "ci", "merge", "report"}
	if len(deliveryStages) != len(expected) {
		t.Fatalf("workflow stage count = %d", len(deliveryStages))
	}
	for i := range expected {
		if deliveryStages[i] != expected[i] {
			t.Errorf("stage %d: got %q, want %q", i, deliveryStages[i], expected[i])
		}
	}
	if canonicalReport("repository_setup") != "repository-setup.md" || canonicalReport("local_verify") != "local-checks.md" {
		t.Fatal("canonical artifacts should match pi-github-delivery naming")
	}
}

func TestCheckLinksForCIRecovery(t *testing.T) {
	checks, err := ParseChecks([]byte(`[{"name":"lint","bucket":"fail","state":"FAILURE","link":"https://github.com/owner/repo/actions/runs/1234/job/99"}]`))
	if err != nil || !checks.Failed || len(checks.FailedLinks) != 1 {
		t.Fatalf("missing failure evidence: %+v %v", checks, err)
	}
}

func TestPendingLinksForStuckReplay(t *testing.T) {
	checks, err := ParseChecks([]byte(`[
		{"name":"Build","bucket":"pass","state":"SUCCESS","link":"https://github.com/owner/repo/actions/runs/1/job/2"},
		{"name":"Quadlet host smoke (issue","bucket":"pending","state":"IN_PROGRESS","link":"https://github.com/owner/repo/actions/runs/47152378983/job/144417042706"}
	]`))
	if err != nil || !checks.Pending || checks.Success {
		t.Fatalf("bad summary: %+v %v", checks, err)
	}
	if len(checks.PendingLinks) != 1 || !strings.Contains(checks.PendingLinks[0], "47152378983") {
		t.Fatalf("missing pending run link: %+v", checks)
	}
	if len(checks.FailedLinks) != 0 {
		t.Fatalf("failed links leaked from other buckets: %+v", checks)
	}
}

func TestRemediateStuckPendingCI(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	logPath := filepath.Join(dir, "gh-calls.log")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho \"$@\" >> \""+logPath+"\"\nprintf 'ok\n'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json")}
	a.state = State{
		Phase:        "ci",
		PublishedSHA: "abc123",
		Attempts:     map[string]int{},
		StageRuns:    map[string]int{},
		CIReruns:     map[string]int{},
		CIStartedAt:  time.Now().UTC().Add(-31 * time.Minute),
	}
	checks := CheckSummary{Pending: true, PendingLinks: []string{
		"https://github.com/owner/repo/actions/runs/47152378983/job/144417042706",
	}}
	ok, note, err := a.remediateStuckPendingCI(context.Background(), a.snapshot(), checks)
	if err != nil || !ok {
		t.Fatalf("remediation failed: ok=%v note=%q err=%v", ok, note, err)
	}
	s := a.snapshot()
	if s.CIRunResetSHA != "abc123" || s.CIReruns["47152378983"] != 1 ||
		s.CIStartedAt.IsZero() || s.CIRerunAt.IsZero() {
		t.Fatalf("bad state after remediation: %+v", s)
	}
	// A second replay for the same head is refused: one per published head.
	ok, note, err = a.remediateStuckPendingCI(context.Background(), a.snapshot(), checks)
	if err != nil || ok || !strings.Contains(note, "already used") {
		t.Fatalf("second replay must be refused: ok=%v note=%q err=%v", ok, note, err)
	}
	// Pending without any run link: nothing deterministic to replay.
	ok, note, err = a.remediateStuckPendingCI(context.Background(), a.snapshot(), CheckSummary{Pending: true})
	if err != nil || ok || !strings.Contains(note, "no actions run link") {
		t.Fatalf("no-link case wrong: ok=%v note=%q err=%v", ok, note, err)
	}
	calls, _ := os.ReadFile(logPath)
	if !strings.Contains(string(calls), "run cancel 47152378983") || !strings.Contains(string(calls), "run rerun 47152378983") {
		t.Fatalf("gh cancel/rerun calls missing: %s", calls)
	}
}

func TestSavedStateSurvivesRestartAndTelegramFix(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	if err := a.update(func(s *State) {
		s.Phase, s.BlockedPhase = "blocked", "implement"
		s.Issue = Issue{Number: 42, Title: "Test"}
		s.MergePolicy = "manual"
		s.Attempts["implement"] = 3
	}); err != nil {
		t.Fatal(err)
	}
	a.HandleTelegram(context.Background(), 123456789, "/use implement 3")
	a.HandleTelegram(context.Background(), 123456789, "/fix Try a simpler implementation")
	state, err := LoadState(a.statePath, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if state.Phase != "implement" || state.RoleModels["implement"] != "reviewer" ||
		state.RecoveryPrompt != "Try a simpler implementation" || state.Attempts["implement"] != 0 {
		t.Fatalf("unexpected recovered state: %+v", state)
	}
}

func TestPiCompletionAfterIntermediateCompactionFailure(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "pi")
	script := `#!/bin/sh
printf '%s\n' '{"type":"compaction_end","errorMessage":"context length exceeded"}' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"VERDICT: PASS"}]} }' '{"type":"agent_settled","aborted":false}'`
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := testConfig(dir)
	res := RunPi(context.Background(), cfg, dir, "review", "omlx", "reviewer", "low", "test", filepath.Join(dir, "output.jsonl"), "", nil, true)
	if res.Err != nil {
		t.Fatalf("Pi recovered internally but supervisor failed: %v", res.Err)
	}
	if strings.TrimSpace(res.Text) != "VERDICT: PASS" {
		t.Fatalf("unexpected output: %q", res.Text)
	}
}

func TestPiReportsFailureWithoutSettlement(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "pi")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\necho 'out of memory' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := testConfig(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := RunPi(ctx, cfg, dir, "implement", "omlx", "coder", "off", "test", filepath.Join(dir, "output.jsonl"), "", nil, false)
	if res.Err == nil || res.FailureKind != "memory/context" {
		t.Fatalf("expected OOM classification, got %+v", res)
	}
}

func TestPiLengthStopReasonFailsStage(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "pi")
	// A final message cut off at the output token limit settles cleanly but
	// is incomplete: the stage must fail instead of passing truncated output.
	script := `#!/bin/sh
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"length","content":[{"type":"text","text":"partial analysis..."}]}}' '{"type":"agent_settled","aborted":false}'`
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := testConfig(dir)
	res := RunPi(context.Background(), cfg, dir, "review", "omlx", "reviewer", "low", "test", filepath.Join(dir, "output.jsonl"), "", nil, true)
	if res.Err == nil {
		t.Fatal("truncated final message must fail the stage")
	}
	if !strings.Contains(res.Err.Error(), "output token limit") {
		t.Fatalf("error must name the truncation: %v", res.Err)
	}
	// Truncation is an execution failure, never an OOM signal (issue #22):
	// the kind is assigned deterministically instead of being re-matched by
	// ClassifyFailure, whose memory/context regex matches "token limit".
	if res.FailureKind != "execution" {
		t.Fatalf("FailureKind = %q, want execution (truncation must not hit the OOM counter)", res.FailureKind)
	}
	if !strings.Contains(res.Err.Error(), "(execution)") {
		t.Fatalf("error must embed the execution kind marker: %v", res.Err)
	}
}

func TestPiAccumulatesFullTextAcrossTurns(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "pi")
	script := `#!/bin/sh
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"first turn analysis"}]}}' '{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"tool output"}]}}' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"final turn answer"}]}}' '{"type":"agent_settled","aborted":false}'`
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := testConfig(dir)
	res := RunPi(context.Background(), cfg, dir, "review", "omlx", "reviewer", "low", "test", filepath.Join(dir, "output.jsonl"), "", nil, true)
	if res.Err != nil {
		t.Fatalf("session must succeed: %v", res.Err)
	}
	if res.Text != "final turn answer" {
		t.Fatalf("Text = %q, want the final assistant message", res.Text)
	}
	want := "first turn analysis\nfinal turn answer\n"
	if res.FullText != want {
		t.Fatalf("FullText = %q, want %q", res.FullText, want)
	}
}

func TestTailTruncate(t *testing.T) {
	if got := tailTruncate("short", 10); got != "short" {
		t.Fatalf("short text must pass through: %q", got)
	}
	long := strings.Repeat("a", 100)
	got := tailTruncate(long, 10)
	if !strings.HasPrefix(got, "[earlier analysis elided]\n") {
		t.Fatalf("elided head must be marked: %q", got)
	}
	if !strings.HasSuffix(got, strings.Repeat("a", 10)) {
		t.Fatalf("tail must be kept: %q", got)
	}
}

func TestHandoffRecoversTransitionAndStartsNextSessionWithArtifacts(t *testing.T) {
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := command(context.Background(), checkout, "git", "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(dir)
	app := &App{cfg: cfg, checkout: checkout, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	if err := app.update(func(s *State) {
		s.Issue = Issue{Number: 7, Title: "Feature"}
		s.Phase = "plan"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	state := app.snapshot()
	if err := app.recordHandoff(context.Background(), state, "plan", "implement", "Create feature in two steps"); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash between saving handoff.json and transitioning state.json.
	advanced, err := app.reconcileHandoff(app.snapshot())
	if err != nil || !advanced {
		t.Fatalf("handoff was not reconciled: %v", err)
	}
	next := app.snapshot()
	if next.Phase != "implement" {
		t.Fatalf("expected implement, got %q", next.Phase)
	}
	if prompt := app.handoffContext(next); !strings.Contains(prompt, "Create feature in two steps") {
		t.Fatalf("next session did not receive prior artifact: %s", prompt)
	}
	handoff, err := app.latestHandoff(7)
	if err != nil || handoff.MergePolicy != "manual" || !strings.HasPrefix(handoff.ReportFile, "attempts/plan/") {
		t.Fatalf("missing immutable stage evidence or merge policy: %+v %v", handoff, err)
	}
	if _, err := os.Stat(app.artifact(7, handoff.ReportFile)); err != nil {
		t.Fatal(err)
	}
}

func TestFingerprintCoversTrackedAndUntrackedChanges(t *testing.T) {
	dir := t.TempDir()
	if _, err := command(context.Background(), dir, "git", "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	tracked := filepath.Join(dir, "tracked.txt")
	if err := os.WriteFile(tracked, []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "tracked.txt"}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "initial"}, {"update-ref", "refs/remotes/origin/main", "HEAD"}} {
		if out, err := command(context.Background(), dir, "git", args...); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	cfg := testConfig(t.TempDir())
	a := &App{cfg: cfg, checkout: dir, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	a.state.BaseBranch = "main"
	initial, err := a.diffFingerprint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("untracked"), 0600); err != nil {
		t.Fatal(err)
	}
	added, err := a.diffFingerprint(context.Background())
	if err != nil || added == initial {
		t.Fatalf("untracked file not detected: %v", err)
	}
	if err := os.WriteFile(tracked, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	modified, err := a.diffFingerprint(context.Background())
	if err != nil || added == modified {
		t.Fatalf("tracked change not detected: %v", err)
	}
}

func TestMergeAuthorityMustBeExplicitAndImmutable(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.AutoMerge = true // YAML changed after an issue started as manual.
	a := &App{cfg: cfg, state: DefaultState(cfg)}
	a.state.MergePolicy = "manual"
	if err := a.merge(context.Background(), 123); err == nil {
		t.Fatal("manual issue must not merge even with current YAML auto_merge=true")
	}
}

// gitIn runs a git command in dir, failing the test on error.
func gitIn(t *testing.T, ctx context.Context, dir string, args ...string) {
	t.Helper()
	if out, err := command(ctx, dir, "git", args...); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// commitIn writes file with content and commits it under a fixed identity.
func commitIn(t *testing.T, ctx context.Context, dir, message, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ctx, dir, "add", "--all")
	gitIn(t, ctx, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", message)
}

// baseSyncFixture builds a bare origin plus a work clone where main moves
// ahead of the published feature head (branchFor(44)). conflictMain makes
// main rewrite the same content the feature branch changed, so the rebase
// onto origin/main conflicts; otherwise it appends a different region.
func baseSyncFixture(t *testing.T, ctx context.Context, root string, conflictMain bool) (work, featureBefore string) {
	t.Helper()
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ctx, root, "init", "--quiet", "--bare", filepath.Join(root, "origin.git"))
	work = filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, ctx, work, "init", "--quiet", "-b", "main")
	gitIn(t, ctx, work, "remote", "add", "origin", filepath.Join(root, "origin.git"))
	commitIn(t, ctx, work, "initial", "file.txt", "one\ntwo\nthree\nfour\nfive\nsix\n")
	gitIn(t, ctx, work, "push", "origin", "main")
	gitIn(t, ctx, work, "switch", "-c", branchFor(44))
	commitIn(t, ctx, work, "feature change", "file.txt", "one\nfeature two\nthree\nfour\nfive\nsix\n")
	gitIn(t, ctx, work, "push", "origin", branchFor(44))
	out, err := command(ctx, work, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	featureBefore = strings.TrimSpace(out)
	gitIn(t, ctx, work, "switch", "main")
	if conflictMain {
		commitIn(t, ctx, work, "main move", "file.txt", "one\nmain two\nthree\nfour\nfive\nsix\n")
	} else {
		commitIn(t, ctx, work, "main move", "file.txt", "one\ntwo\nthree\nfour\nfive\nsix\nmain seven\n")
	}
	gitIn(t, ctx, work, "push", "origin", "main")
	return work, featureBefore
}

// stubPi installs a shell-script pi binary at the front of PATH. Its body
// runs in the session's working directory (the checkout), then the stub
// emits the JSONL events RunPi requires for a successful, settled session.
func stubPi(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" + body + "\n" +
		`printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"stub done"}]}}' '{"type":"agent_settled","aborted":false}'`
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// stubGH installs a shell-script gh binary at the front of PATH answering
// `pr view --json` with a fixed OPEN, non-draft PR at headOID on baseBranch
// whose body closes issueNumber; every other subcommand fails loudly.
func stubGH(t *testing.T, headOID, baseBranch string, issueNumber int) {
	t.Helper()
	dir := t.TempDir()
	jsonLine := fmt.Sprintf(`{"state":"OPEN","isDraft":false,"headRefOid":"%s","baseRefName":"%s","body":"Title\n\nCloses #%d\n","reviewDecision":"","mergeStateStatus":"DIRTY","mergedAt":null,"mergeCommit":null}`, headOID, baseBranch, issueNumber)
	script := "#!/bin/sh\n" + fmt.Sprintf(`case "$1 $2" in
  "pr view")
    cat <<'EOF'
%s
EOF
    ;;
  *)
    echo "stub gh: unhandled: $*" >&2
    exit 1
    ;;
esac
`, jsonLine)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// rebaseConflictResolveScript is the stub-pi body that simulates the
// implementation LLM resolving the fixture conflict: it writes the merged
// file (both sides preserved), stages it, and continues the rebase.
const rebaseConflictResolveScript = `printf 'one\nfeature two\nmain two\nthree\nfour\nfive\nsix\n' > file.txt
git add file.txt
GIT_EDITOR=true git -c user.name=pi-autopilot -c user.email=pi-autopilot@localhost rebase --continue`

// conflictedRebaseFixture returns an App over the conflict fixture with the
// rebase already stopped at the content conflict (rebaseIssueBranch was run
// and returned *RebaseConflictError).
func conflictedRebaseFixture(t *testing.T, ctx context.Context) (a *App, work, featureBefore string, conflict *RebaseConflictError) {
	t.Helper()
	dir := t.TempDir()
	work, featureBefore = baseSyncFixture(t, ctx, filepath.Join(dir, "root"), true)
	cfg := testConfig(t.TempDir())
	a = &App{cfg: cfg, checkout: work, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	a.state.BaseBranch = "main"
	a.state.Issue = Issue{Number: 44, Title: "base sync conflict"}
	gitIn(t, ctx, work, "switch", branchFor(44))
	_, err := a.rebaseIssueBranch(ctx)
	if err == nil || !errors.As(err, &conflict) {
		t.Fatalf("expected *RebaseConflictError from rebaseIssueBranch, got %T: %v", err, err)
	}
	return a, work, featureBefore, conflict
}

func TestBaseSyncDetectsBehindHeadRebasesAndLeavesConflictsForLLM(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Conflict path: main rewrote the line the feature branch changed. The
	// deterministic rebase must return a typed conflict error and leave the
	// conflicted rebase state in place for the implementation LLM (issue #44)
	// instead of aborting it.
	work, featureBefore := baseSyncFixture(t, ctx, filepath.Join(dir, "conflict"), true)
	cfg := testConfig(t.TempDir())
	a := &App{cfg: cfg, checkout: work, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	a.state.BaseBranch = "main"

	if behind, err := a.baseAheadCount(ctx, featureBefore); err != nil || behind != 1 {
		t.Fatalf("expected PR head 1 commit behind moved base, got %d err=%v", behind, err)
	}
	if behind, err := a.baseAheadCount(ctx, "HEAD"); err != nil || behind != 0 {
		t.Fatalf("main HEAD must not be behind main, got %d err=%v", behind, err)
	}
	gitIn(t, ctx, work, "switch", branchFor(44))
	_, err := a.rebaseIssueBranch(ctx)
	var conflict *RebaseConflictError
	if err == nil {
		t.Fatal("rebase with a content conflict must fail")
	}
	if !errors.As(err, &conflict) {
		t.Fatalf("content conflict must return *RebaseConflictError, got %T: %v", err, err)
	}
	if conflict.BaseBranch != "main" || len(conflict.Conflicted) != 1 || conflict.Conflicted[0] != "file.txt" || conflict.BeforeSHA != featureBefore {
		t.Fatalf("conflict evidence wrong: %+v (featureBefore=%s)", conflict, featureBefore)
	}
	if inProgress, err := a.rebaseInProgress(ctx); err != nil || !inProgress {
		t.Fatalf("conflicted rebase must be left in place for the implementation LLM (not aborted): inProgress=%t err=%v", inProgress, err)
	}
	a.recoverInterruptedRebase(ctx)
	status, _ := command(ctx, work, "git", "status", "--porcelain")
	headAfterConflict, _ := command(ctx, work, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(status) != "" || strings.TrimSpace(headAfterConflict) != featureBefore {
		t.Fatalf("aborted rebase must restore the pre-rebase branch: status=%q head=%s", status, headAfterConflict)
	}

	// Clean path: main moved a different region. The rebase succeeds, the
	// lease-protected force push updates the rewritten remote branch, and
	// prepareIssueBranch rebases a clean behind branch automatically.
	cleanWork, _ := baseSyncFixture(t, ctx, filepath.Join(dir, "clean"), false)
	a.checkout = cleanWork
	a.state.BaseBranch = "main"
	gitIn(t, ctx, cleanWork, "switch", branchFor(44))
	note, err := a.rebaseIssueBranch(ctx)
	if err != nil {
		t.Fatalf("clean rebase failed: %v", err)
	}
	if !strings.Contains(note, "rebased") {
		t.Fatalf("rebase note missing: %q", note)
	}
	if behind, err := a.baseAheadCount(ctx, "HEAD"); err != nil || behind != 0 {
		t.Fatalf("rebased HEAD must contain the moved base, got %d err=%v", behind, err)
	}
	if err := a.pushIssueBranch(ctx, branchFor(44)); err != nil {
		t.Fatalf("force-with-lease push of the rebased branch failed: %v", err)
	}
	remoteHead, err := command(ctx, cleanWork, "git", "rev-parse", "origin/"+branchFor(44))
	if err != nil {
		t.Fatal(err)
	}
	localHead, err := command(ctx, cleanWork, "git", "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(remoteHead) != strings.TrimSpace(localHead) {
		t.Fatalf("remote feature not updated by force push: %s vs %s", remoteHead, localHead)
	}
	gitIn(t, ctx, cleanWork, "switch", "main")
	commitIn(t, ctx, cleanWork, "main moves again", "other.txt", "other\n")
	gitIn(t, ctx, cleanWork, "push", "origin", "main")
	gitIn(t, ctx, cleanWork, "switch", branchFor(44))
	if err := a.prepareIssueBranch(ctx, Issue{Number: 44}); err != nil {
		t.Fatalf("prepareIssueBranch must rebase a clean behind branch: %v", err)
	}
	if behind, err := a.baseAheadCount(ctx, "HEAD"); err != nil || behind != 0 {
		t.Fatalf("prepareIssueBranch left the branch behind: %d err=%v", behind, err)
	}
}

func TestRebaseConflictPromptNamesFilesAndForbidsDestructiveCommands(t *testing.T) {
	prompt := rebaseConflictPrompt("main", []string{"src/a.go", "docs/b.md"})
	for _, want := range []string{
		"origin/main",
		"src/a.go",
		"docs/b.md",
		"git reset --hard",
		"git clean -fd",
		"git checkout -f",
		"git add",
		"git rebase --continue",
		"git rebase --abort",
		"Do NOT run git commit, git push",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestResolveRebaseConflictSuccess(t *testing.T) {
	ctx := context.Background()
	a, work, featureBefore, conflict := conflictedRebaseFixture(t, ctx)
	stubPi(t, rebaseConflictResolveScript)

	note, err := a.resolveRebaseConflict(ctx, a.snapshot(), conflict)
	if err != nil {
		t.Fatalf("resolveRebaseConflict failed: %v", err)
	}
	if !strings.Contains(note, "conflict resolved by implementation LLM") || !strings.Contains(note, "onto origin/main") {
		t.Fatalf("unexpected note: %q", note)
	}
	if inProgress, err := a.rebaseInProgress(ctx); err != nil || inProgress {
		t.Fatalf("rebase must be finished after successful resolution: inProgress=%t err=%v", inProgress, err)
	}
	if behind, err := a.baseAheadCount(ctx, "HEAD"); err != nil || behind != 0 {
		t.Fatalf("resolved branch must contain the moved base: behind=%d err=%v", behind, err)
	}
	if status, _ := command(ctx, work, "git", "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("dirty tree after resolution: %q", status)
	}
	head, _ := command(ctx, work, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(head) == featureBefore {
		t.Fatal("HEAD must have moved after the completed rebase")
	}
	content, _ := command(ctx, work, "git", "show", "HEAD:file.txt")
	if !strings.Contains(content, "feature two") || !strings.Contains(content, "main two") {
		t.Fatalf("resolved file must keep both sides: %q", content)
	}
}

func TestResolveRebaseConflictAbortIsFailedRound(t *testing.T) {
	ctx := context.Background()
	a, work, featureBefore, conflict := conflictedRebaseFixture(t, ctx)
	stubPi(t, "git rebase --abort")

	if _, err := a.resolveRebaseConflict(ctx, a.snapshot(), conflict); err == nil {
		t.Fatal("an LLM that aborts the rebase must fail the round")
	} else if !strings.Contains(err.Error(), "did not complete the rebase") {
		t.Fatalf("unexpected error: %v", err)
	}
	if inProgress, _ := a.rebaseInProgress(ctx); inProgress {
		t.Fatal("the rebase must be finished after a failed round")
	}
	head, _ := command(ctx, work, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(head) != featureBefore {
		t.Fatalf("branch must be back at the pre-rebase SHA: %s vs %s", head, featureBefore)
	}
}

func TestResolveRebaseConflictLeftInProgressIsFailedRound(t *testing.T) {
	ctx := context.Background()
	a, work, featureBefore, conflict := conflictedRebaseFixture(t, ctx)
	stubPi(t, ":") // the model exits without touching the conflict

	if _, err := a.resolveRebaseConflict(ctx, a.snapshot(), conflict); err == nil {
		t.Fatal("a session that leaves the rebase in progress must fail the round")
	} else if !strings.Contains(err.Error(), "left the rebase in progress") {
		t.Fatalf("unexpected error: %v", err)
	}
	// Go owns the cleanup: the aborted rebase restores the pre-rebase branch.
	if inProgress, _ := a.rebaseInProgress(ctx); inProgress {
		t.Fatal("Go must abort a rebase the LLM left in progress")
	}
	head, _ := command(ctx, work, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(head) != featureBefore {
		t.Fatalf("branch must be back at the pre-rebase SHA: %s vs %s", head, featureBefore)
	}
	if status, _ := command(ctx, work, "git", "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("dirty tree after Go cleanup: %q", status)
	}
}

func TestResolveRebaseConflictUsesImplementProfileAndWritableTools(t *testing.T) {
	ctx := context.Background()
	a, _, _, conflict := conflictedRebaseFixture(t, ctx)
	argsPath := filepath.Join(t.TempDir(), "pi-args.txt")
	t.Setenv("STUB_PI_ARGS", argsPath)
	stubPi(t, `printf '%s\n' "$@" > "$STUB_PI_ARGS"`)

	// The session fails (it does nothing), but the invocation evidence is the
	// assertion target: implement profile, writable tool set, conflict prompt.
	_, _ = a.resolveRebaseConflict(ctx, a.snapshot(), conflict)
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatalf("stub pi was not invoked: %v", err)
	}
	for _, want := range []string{
		"--provider", "omlx",
		"--model", "coder",
		"--tools", "read,grep,find,ls,bash,edit,write",
		"resolve the rebase conflict",
	} {
		if !strings.Contains(string(args), want) {
			t.Errorf("pi invocation missing %q:\n%s", want, string(args))
		}
	}
}

func TestPrepareIssueBranchResolvesConflictBeforeImplement(t *testing.T) {
	ctx := context.Background()
	a, work, _, _ := conflictedRebaseFixture(t, ctx)
	stubPi(t, rebaseConflictResolveScript)

	if err := a.prepareIssueBranch(ctx, Issue{Number: 44}); err != nil {
		t.Fatalf("prepareIssueBranch must resolve the conflict via the implementation LLM: %v", err)
	}
	if inProgress, _ := a.rebaseInProgress(ctx); inProgress {
		t.Fatal("rebase must be finished after prepareIssueBranch")
	}
	if behind, err := a.baseAheadCount(ctx, "HEAD"); err != nil || behind != 0 {
		t.Fatalf("prepareIssueBranch left the branch behind: %d err=%v", behind, err)
	}
	if status, _ := command(ctx, work, "git", "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("dirty tree after conflict resolution: %q", status)
	}
}

// mergePhaseApp wires an App for one step of the merge phase over the
// conflict fixture: the PR is OPEN at featureBefore on main, published at
// featureBefore, policy auto, and baseSyncRounds pre-set.
func mergePhaseApp(t *testing.T, work, featureBefore string, baseSyncRounds int) *App {
	t.Helper()
	stateDir := t.TempDir()
	cfg := testConfig(stateDir)
	a := &App{cfg: cfg, checkout: work, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	a.state.BaseBranch = "main"
	a.state.Issue = Issue{Number: 44, Title: "base sync conflict"}
	a.state.MergePolicy = "auto"
	a.state.Phase = "merge"
	a.state.PRNumber = 1
	a.state.PublishedSHA = featureBefore
	a.state.BaseSyncRounds = baseSyncRounds
	return a
}

func TestMergePhaseConflictResolutionTransitionsToLocalVerify(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	work, featureBefore := baseSyncFixture(t, ctx, filepath.Join(dir, "root"), true)
	a := mergePhaseApp(t, work, featureBefore, 0)
	gitIn(t, ctx, work, "switch", branchFor(44))
	stubGH(t, featureBefore, "main", 44)
	stubPi(t, rebaseConflictResolveScript)

	if err := a.step(ctx, a.snapshot()); err != nil {
		t.Fatalf("merge step must succeed after LLM conflict resolution: %v", err)
	}
	s := a.snapshot()
	if s.Phase != "local_verify" {
		t.Fatalf("a resolved conflict must transition to local_verify (full re-verification), got %q", s.Phase)
	}
	if s.BaseSyncRounds != 1 {
		t.Fatalf("resolution must consume one base-sync round: %d", s.BaseSyncRounds)
	}
	if s.ReviewedFingerprint != "" {
		t.Fatal("ReviewedFingerprint must be cleared so the resolved head is independently re-reviewed")
	}
	if behind, err := a.baseAheadCount(ctx, "HEAD"); err != nil || behind != 0 {
		t.Fatalf("resolved branch must contain the moved base: behind=%d err=%v", behind, err)
	}
	handoff, err := a.latestHandoff(44)
	if err != nil {
		t.Fatal(err)
	}
	if handoff.FromPhase != "merge" || handoff.ToPhase != "local_verify" {
		t.Fatalf("handoff must record merge->local_verify: %+v", handoff)
	}
	report := a.readArtifact(44, handoff.ReportFile)
	if !strings.Contains(report, "LLM conflict resolution") || !strings.Contains(report, "Round 1/3") {
		t.Fatalf("handoff report missing evidence: %q", report)
	}
}

func TestMergePhaseConflictBudgetExhaustedBlocks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	work, featureBefore := baseSyncFixture(t, ctx, filepath.Join(dir, "root"), true)
	a := mergePhaseApp(t, work, featureBefore, 0)
	a.state.BaseSyncRounds = a.cfg.MaxBaseSyncRounds
	gitIn(t, ctx, work, "switch", branchFor(44))
	stubGH(t, featureBefore, "main", 44)
	// If the budget guard regresses, pi would launch: a marker proves it did not.
	piMarker := filepath.Join(t.TempDir(), "invoked")
	t.Setenv("STUB_PI_MARKER", piMarker)
	stubPi(t, `touch "$STUB_PI_MARKER"`)

	err := a.step(ctx, a.snapshot())
	if err == nil {
		t.Fatal("an exhausted base-sync budget must block the merge phase")
	}
	if !strings.Contains(err.Error(), "resolve the base move manually or with /fix") {
		t.Fatalf("block message must keep the manual-resolution guidance: %v", err)
	}
	if _, err := os.Stat(piMarker); !os.IsNotExist(err) {
		t.Fatal("the implementation LLM must not be dispatched when the base-sync budget is exhausted")
	}
	if inProgress, _ := a.rebaseInProgress(ctx); inProgress {
		t.Fatal("a budget-exhausted block must not leave a rebase in progress")
	}
	head, _ := command(ctx, work, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(head) != featureBefore {
		t.Fatalf("the branch must be untouched: %s", head)
	}
}

func TestMergePhaseFailedConflictResolutionBurnsBudget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	work, featureBefore := baseSyncFixture(t, ctx, filepath.Join(dir, "root"), true)
	a := mergePhaseApp(t, work, featureBefore, 0)
	gitIn(t, ctx, work, "switch", branchFor(44))
	stubGH(t, featureBefore, "main", 44)
	stubPi(t, "git rebase --abort") // the LLM gives up

	err := a.step(ctx, a.snapshot())
	if err == nil {
		t.Fatal("a failed LLM resolution must fail the merge round")
	}
	if !strings.Contains(err.Error(), "base sync conflict resolution failed") {
		t.Fatalf("unexpected error: %v", err)
	}
	s := a.snapshot()
	if s.BaseSyncRounds != 1 {
		t.Fatalf("a failed resolution attempt must still consume the round budget: %d", s.BaseSyncRounds)
	}
	if s.Phase != "merge" {
		t.Fatalf("a failed round must stay in the merge phase (existing retry/block semantics), got %q", s.Phase)
	}
	if inProgress, _ := a.rebaseInProgress(ctx); inProgress {
		t.Fatal("a failed round must not leave a rebase in progress")
	}
	head, _ := command(ctx, work, "git", "rev-parse", "HEAD")
	if strings.TrimSpace(head) != featureBefore {
		t.Fatalf("the branch must be back at the pre-rebase SHA: %s", head)
	}
}

func TestInvalidHandoffCannotOverrideMergePolicy(t *testing.T) {
	cfg := testConfig(t.TempDir())
	a := &App{cfg: cfg, state: DefaultState(cfg), statePath: filepath.Join(cfg.StateDir, "state.json")}
	if err := a.update(func(s *State) { s.Issue = Issue{Number: 99}; s.Phase = "review"; s.MergePolicy = "manual" }); err != nil {
		t.Fatal(err)
	}
	h := Handoff{IssueNumber: 99, MergePolicy: "auto", FromPhase: "review", ToPhase: "publish", ReportFile: "review.md", StatusFile: "status.txt"}
	if err := a.storeArtifact(99, "review.md", "approved"); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(a.artifact(99, "handoff.json"), h); err != nil {
		t.Fatal(err)
	}
	if advanced, err := a.reconcileHandoff(a.snapshot()); err == nil || advanced {
		t.Fatalf("policy escalation not rejected: advanced=%t err=%v", advanced, err)
	}
}

// TestRunStageInRemotePreflightNoFallback verifies issue #5: when the role's
// remote endpoint is down, runStageIn fails with an actionable error and
// never launches Pi (no silent fallback to a local provider).
func TestRunStageInRemotePreflightNoFallback(t *testing.T) {
	dir := t.TempDir()
	// A fake pi that records it was invoked. If the pre-flight works, this
	// file must never be created.
	dumpDir := filepath.Join(dir, "dump")
	if err := os.MkdirAll(dumpDir, 0700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(dir, "pi")
	script := `#!/bin/sh
touch "$AUTOPILOT_TEST_PI_INVOKED"
printf '%s\n' '{"type":"agent_settled","aborted":false}' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}]}}'
`
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AUTOPILOT_TEST_PI_INVOKED", filepath.Join(dumpDir, "invoked"))

	// Bind then close a server to get a real dead port on localhost.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	stateDir := filepath.Join(dir, "state")
	cfg := testConfig(stateDir)
	// The implement role targets a remote omlx endpoint that is down.
	cfg.Models["implement"] = ModelProfile{Provider: "omlx", BaseURL: deadURL + "/v1", ID: "coder", Thinking: "off"}
	a := &App{cfg: cfg, checkout: dir, statePath: filepath.Join(stateDir, "state.json"), state: DefaultState(cfg)}

	_, err := a.runStageIn(context.Background(), a.snapshot(), "implement", "test prompt", false, dir)
	if err == nil {
		t.Fatal("runStageIn must fail when the remote endpoint is unreachable")
	}
	if !strings.Contains(err.Error(), "not falling back to a local provider") {
		t.Fatalf("error must be actionable and explicit about no fallback, got: %v", err)
	}
	// The fake pi must never have been invoked.
	if _, err := os.Stat(filepath.Join(dumpDir, "invoked")); !os.IsNotExist(err) {
		t.Fatal("Pi must not be launched when the remote endpoint is down")
	}
}

func TestStaleStepFailureDoesNotTouchReplacementState(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	a.state.Issue = Issue{Number: 7, Title: "old run"}
	a.state.RunID = "run-1"
	a.state.Phase = "investigate"
	old := a.snapshot()
	// /begin resets the state while the old step is still in flight:
	a.state = DefaultState(cfg)
	a.state.Phase = "triage"
	if err := a.handleStepFailure(context.Background(), old, "investigate", errors.New("boom")); err != nil {
		t.Fatalf("handleStepFailure = %v, want nil for a stale step", err)
	}
	s := a.snapshot()
	if s.Issue.Number != 0 || s.Phase != "triage" || len(s.Attempts) != 0 || s.LastError != "" {
		t.Fatalf("replacement state was touched by a stale step failure: %+v", s)
	}
}

func TestFailUsesPreUpdateSnapshot(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	a.state.Issue = Issue{Number: 7, Title: "t"}
	a.state.RunID = "run-1"
	a.state.Phase = "investigate"
	a.state.Attempts = map[string]int{"investigate": 2}
	a.fail(context.Background(), "investigate", errors.New("boom"))
	s := a.snapshot()
	if s.Phase != "blocked" || s.BlockedPhase != "investigate" {
		t.Fatalf("state = phase %q blocked %q, want blocked on investigate", s.Phase, s.BlockedPhase)
	}
	if s.Attempts["investigate"] != 3 || s.LastError != "boom" {
		t.Fatalf("attempts=%d lastError=%q, want 3 / boom", s.Attempts["investigate"], s.LastError)
	}
}

// TestBeginRefusedWhileStageRunning: /begin must not reset the target state
// while a stage (Pi session) is still running — the orphaned session would
// keep writing into the worktree for the rest of its run, its late
// handoff/transition would land in the replacement state, and the fresh run's
// repository_setup would find a dirty checkout to refuse. The reset defers
// until the session ends, when the guard passes.
func TestBeginRefusedWhileStageRunning(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	if err := a.update(func(s *State) {
		s.Issue = Issue{Number: 7, Title: "in flight", URL: "https://github.com/owner/repo/issues/7"}
		s.Phase = "implement"
		s.RunID = "run-test"
		s.MergePolicy = "manual"
	}); err != nil {
		t.Fatal(err)
	}
	// Stage in flight: /begin must not touch state or write a backup.
	a.stageRunning.Store(true)
	a.HandleTelegram(context.Background(), 123456789, "/begin owner/repo")
	s := a.snapshot()
	if s.Issue.Number != 7 || s.Phase != "implement" || s.RunID != "run-test" {
		t.Fatalf("/begin must not reset state while a stage is running: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "backup-issue-7.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("no backup may be written for a refused /begin")
	}
	// Session ends: /begin proceeds and resets with the state backup.
	a.stageRunning.Store(false)
	a.HandleTelegram(context.Background(), 123456789, "/begin owner/repo")
	s = a.snapshot()
	if s.Issue.Number != 0 || s.Phase != "triage" {
		t.Fatalf("/begin must proceed after the stage ends: %+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "backup-issue-7.json")); err != nil {
		t.Fatalf("backup of the replaced issue state is missing: %v", err)
	}
}
