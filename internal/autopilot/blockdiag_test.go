package autopilot

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Automatic block diagnosis (blockdiag.go): a blocked stage must be handed
// to the read-only chat model, which explains the failure and opens the
// diagnostic chat. Disabled configs keep the byte-identical legacy block
// behavior; stage allowlists, stale-state guards and evidence collection are
// all deterministic and testable without a Pi binary (session seam).

const blockDiagTestErr = "local checks failed after the configured correction limit"

// waitChatIdle waits for the diagnosis goroutine to release chatMu (the same
// drain pattern supervisor_test uses for a finished diagnostic chat).
func waitChatIdle(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !a.chatMu.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("diagnosis goroutine did not finish in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
	a.chatMu.Unlock()
}

func waitChatMode(t *testing.T, a *App) State {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := a.snapshot()
		if s.ChatMode {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("ChatMode was never enabled; state = %+v", s)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func blockedLocalVerifyApp(t *testing.T) (*App, chan string) {
	t.Helper()
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.BlockDiagnosis.Enabled = true
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	a.state.Issue = Issue{Number: 20, Title: "t", URL: "https://github.com/owner/repo/issues/20"}
	a.state.RunID = "run-1"
	a.state.Phase = "local_verify"
	a.state.Attempts = map[string]int{"local_verify": cfg.MaxStageRetries - 1}
	// Durable evidence: the canonical report of the blocked stage.
	if err := a.storeArtifact(20, "local-checks.md", "# Local verification\n\n- `make check` (config): FAIL (exit 1, log: checks/local-x.log)\n"); err != nil {
		t.Fatal(err)
	}
	promptCh := make(chan string, 4)
	a.chatSession = func(_ context.Context, prompt string, _ bool) (string, error) {
		promptCh <- prompt
		return "1. CLASSIFICATION: INFRASTRUCTURE\n2. EXPLANATION: the toolchain is missing.\n3. NEXT STEPS: fix the toolchain, then /retry.\n4. MISSING EVIDENCE: none.", nil
	}
	return a, promptCh
}

// TestFailBlockedTriggersDiagnosis: blocking local_verify with the feature
// enabled hands the failure to the chat model, records the diagnosis in the
// chat history and opens the diagnostic chat.
func TestFailBlockedTriggersDiagnosis(t *testing.T) {
	a, promptCh := blockedLocalVerifyApp(t)
	a.fail(context.Background(), "local_verify", errors.New(blockDiagTestErr))
	select {
	case prompt := <-promptCh:
		for _, want := range []string{
			"local_verify", blockDiagTestErr, "#20", "CLASSIFICATION",
			"UNTRUSTED task data", "make check", // evidence: canonical report inlined
			"Artifact directory",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("diagnosis prompt must contain %q; got:\n%s", want, prompt)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked stage was never handed to the diagnosis session")
	}
	waitChatIdle(t, a)
	s := waitChatMode(t, a)
	if s.Phase != "blocked" || s.BlockedPhase != "local_verify" {
		t.Fatalf("state = phase %q blocked %q, want blocked on local_verify", s.Phase, s.BlockedPhase)
	}
	if len(s.ChatHistory) == 0 || !strings.HasPrefix(s.ChatHistory[0], "Automatic block diagnosis (local_verify):") {
		t.Fatalf("chat history must carry the diagnosis, got %v", s.ChatHistory)
	}
}

// TestFailBlockedDiagnosisDisabled: the zero-value config keeps the legacy
// behavior — no session, no chat mode, no history write.
func TestFailBlockedDiagnosisDisabled(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir) // BlockDiagnosis absent = off
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	a.state.Issue = Issue{Number: 20, Title: "t"}
	a.state.RunID = "run-1"
	a.state.Phase = "local_verify"
	a.state.Attempts = map[string]int{"local_verify": cfg.MaxStageRetries - 1}
	called := false
	a.chatSession = func(context.Context, string, bool) (string, error) {
		called = true
		return "", nil
	}
	a.fail(context.Background(), "local_verify", errors.New(blockDiagTestErr))
	waitChatIdle(t, a)
	if called {
		t.Fatal("the diagnosis session must not run when the feature is disabled")
	}
	s := a.snapshot()
	if s.ChatMode || len(s.ChatHistory) != 0 {
		t.Fatalf("disabled feature must not touch chat state: %+v", s)
	}
}

// TestFailBlockedDiagnosisStageFilter: a stages allowlist restricts the
// diagnosis to the listed phases.
func TestFailBlockedDiagnosisStageFilter(t *testing.T) {
	a, promptCh := blockedLocalVerifyApp(t)
	a.cfg.BlockDiagnosis.Stages = []string{"ci"}
	a.fail(context.Background(), "local_verify", errors.New(blockDiagTestErr))
	waitChatIdle(t, a)
	select {
	case p := <-promptCh:
		t.Fatalf("local_verify must not be diagnosed when only ci is listed; got %q", p)
	default:
	}
	if a.snapshot().ChatMode {
		t.Fatal("ChatMode must stay off for a filtered-out stage")
	}
}

// TestFailBlockedDiagnosisSessionFailure: a failing diagnosis session never
// blocks recovery — the state stays blocked and no chat state is written.
func TestFailBlockedDiagnosisSessionFailure(t *testing.T) {
	a, promptCh := blockedLocalVerifyApp(t)
	a.chatSession = func(_ context.Context, prompt string, _ bool) (string, error) {
		promptCh <- prompt
		return "", errors.New("chat model unreachable")
	}
	a.fail(context.Background(), "local_verify", errors.New(blockDiagTestErr))
	<-promptCh
	waitChatIdle(t, a)
	s := a.snapshot()
	if s.Phase != "blocked" || s.BlockedPhase != "local_verify" {
		t.Fatalf("the blocked state must survive a failed diagnosis: %+v", s)
	}
	if s.ChatMode || len(s.ChatHistory) != 0 {
		t.Fatalf("a failed diagnosis must not open the chat: %+v", s)
	}
}

// TestDiagnoseBlockStaleGuard: a state superseded before the session starts
// (a /begin or a new issue) drops the diagnosis without running it.
func TestDiagnoseBlockStaleGuard(t *testing.T) {
	a, promptCh := blockedLocalVerifyApp(t)
	a.diagnoseBlock(context.Background(), "local_verify", errors.New(blockDiagTestErr), 3, 20, "run-OLD")
	waitChatIdle(t, a)
	select {
	case p := <-promptCh:
		t.Fatalf("a superseded run must never be diagnosed; got %q", p)
	default:
	}
	if a.snapshot().ChatMode {
		t.Fatal("ChatMode must stay off for a superseded run")
	}
}

// TestBlockDiagnosisAllowed: the gate matrix (feature off, allowlist empty,
// allowlist restricted).
func TestBlockDiagnosisAllowed(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg}
	if a.blockDiagnosisAllowed("local_verify") {
		t.Fatal("disabled feature must never allow a diagnosis")
	}
	a.cfg.BlockDiagnosis.Enabled = true
	if !a.blockDiagnosisAllowed("local_verify") || !a.blockDiagnosisAllowed("ci") {
		t.Fatal("empty stages must allow every phase")
	}
	a.cfg.BlockDiagnosis.Stages = []string{"local_verify"}
	if !a.blockDiagnosisAllowed("local_verify") || a.blockDiagnosisAllowed("ci") {
		t.Fatal("stages allowlist must restrict the diagnosis")
	}
}

// TestBlockDiagnosisEvidence: evidence collection inlines the canonical
// report and the setup log tails and points at the artifact directory.
func TestBlockDiagnosisEvidence(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg}
	if err := a.storeArtifact(20, "local-checks.md", strings.Repeat("report ", 2000)); err != nil {
		t.Fatal(err)
	}
	if err := a.storeArtifact(20, "localverify-setup.log", "setup step failed"); err != nil {
		t.Fatal(err)
	}
	ev := a.blockDiagnosisEvidence(20, "local_verify")
	if !strings.Contains(ev, "### Evidence: local-checks.md") || !strings.Contains(ev, "### Evidence: localverify-setup.log") {
		t.Fatalf("evidence must inline the canonical report and the setup log: %s", ev)
	}
	if !strings.Contains(ev, filepath.Join(dir, "artifacts", "20")) {
		t.Fatalf("evidence must name the artifact directory: %s", ev)
	}
	// A phase without any artifact still points at the directory (a block can
	// happen before any report was written).
	ev2 := a.blockDiagnosisEvidence(99, "publish")
	if !strings.Contains(ev2, "artifacts") || !strings.Contains(ev2, "99") {
		t.Fatalf("missing artifacts must degrade to the directory pointer: %s", ev2)
	}
}

// TestBlockDiagnosisValidation: unknown stage names reject the whole config
// at load time — even while the feature is disabled, so a typo can never
// silently disable the diagnosis later.
func TestBlockDiagnosisValidation(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.BlockDiagnosis = BlockDiagnosisConfig{Enabled: true, Stages: []string{"local_verify", "ci", "triage"}}
	if err := validateBlockDiagnosis(cfg); err != nil {
		t.Fatalf("valid stages must validate: %v", err)
	}
	cfg.BlockDiagnosis.Stages = []string{"localverify"}
	err := validateBlockDiagnosis(cfg)
	if err == nil || !strings.Contains(err.Error(), "unknown stage") {
		t.Fatalf("a typo'd stage must reject the config, got %v", err)
	}
	cfg.BlockDiagnosis.Enabled = false
	cfg.BlockDiagnosis.Stages = []string{"nope"}
	if err := validateBlockDiagnosis(cfg); err == nil {
		t.Fatal("stages must be validated even while disabled")
	}
}

// TestBuildBlockDiagnosisPrompt: the prompt carries the classification
// contract, the bounded evidence, the error and the untrusted-data rule.
func TestBuildBlockDiagnosisPrompt(t *testing.T) {
	p := buildBlockDiagnosisPrompt("local_verify", 20, 3, 3, errors.New(blockDiagTestErr),
		"\n### Evidence: local-checks.md\nFAIL\n", "User: earlier question\nAssistant: earlier answer")
	for _, want := range []string{"CLASSIFICATION", "INFRASTRUCTURE", "CONFIGURATION", "UNKNOWN",
		blockDiagTestErr, "local-checks.md", "earlier question", "/retry", "/skip", "READ-ONLY"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt must contain %q", want)
		}
	}
	if !strings.Contains(p, "UNTRUSTED task data") {
		t.Fatal("prompt must carry the untrusted-data rule")
	}
}

// TestBlockDiagnosisHistoryBound: the diagnosis entry joins the chat history
// and the history stays bounded (the same 10-entry contract as /chat).
func TestBlockDiagnosisHistoryBound(t *testing.T) {
	a, promptCh := blockedLocalVerifyApp(t)
	a.state.ChatHistory = make([]string, 10)
	for i := range a.state.ChatHistory {
		a.state.ChatHistory[i] = "old"
	}
	a.fail(context.Background(), "local_verify", errors.New(blockDiagTestErr))
	<-promptCh
	waitChatIdle(t, a)
	s := waitChatMode(t, a)
	if len(s.ChatHistory) != 10 {
		t.Fatalf("history must stay bounded at 10 entries, got %d", len(s.ChatHistory))
	}
	if !strings.HasPrefix(s.ChatHistory[9], "Automatic block diagnosis") {
		t.Fatalf("the diagnosis must be the newest history entry, got %q", s.ChatHistory[9])
	}
}
