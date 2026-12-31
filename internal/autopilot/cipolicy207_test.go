package autopilot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Issue #207: zero reported CI checks must be distinguishable from pending
// checks, ci_policy=skip_if_none may proceed when the repo defines no
// PR-triggered workflow, and an already-merged PR must reconcile in the ci
// stage instead of failing with "PR must be open and non-draft".

// stubGH207 installs a gh binary at the front of PATH that answers the calls the
// ci stage makes: pr view/workflows/contents come from env-driven fixtures;
// pr checks always reports zero checks; anything else fails.
//
// The stub mirrors one real-gh behavior precisely: `gh api` has no --repo flag
// and exits 1 on it ("unknown flag: --repo"). A permissive substring match on
// the whole argv let a ghArgs regression re-append --repo to api calls and still
// pass the suite, while production failed conservatively (skip_if_none never
// proceeded). The guard below keeps that class of bug red.
func stubGH207(t *testing.T, prView, workflows, content string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"api\" ]; then\n" +
		"  for arg in \"$@\"; do\n" +
		"    if [ \"$arg\" = \"--repo\" ]; then\n" +
		"      echo \"gh: unknown flag: --repo\" >&2\n" +
		"      exit 1\n" +
		"    fi\n" +
		"  done\n" +
		"fi\n" +
		"case \"$*\" in\n" +
		"  *\"pr view\"*) printf '%s' \"$GH_PR_VIEW\" ;;\n" +
		"  *\"pr checks\"*) echo \"no checks reported\" >&2; exit 8 ;;\n" +
		"  *\"actions/workflows\"*) printf '%s' \"$GH_WORKFLOWS\" ;;\n" +
		"  *\"/contents/\"*) printf '%s' \"$GH_CONTENT\" ;;\n" +
		"  *) echo \"stub gh: unexpected call: $*\" >&2; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_PR_VIEW", prView)
	t.Setenv("GH_WORKFLOWS", workflows)
	t.Setenv("GH_CONTENT", content)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

const openPRGate = `{"state":"OPEN","isDraft":false,"headRefOid":"headsha","baseRefName":"main","body":"work\n\nCloses #7\n","reviewDecision":"","mergeStateStatus":"CLEAN","mergedAt":null,"mergeCommit":null}`

func mergedPRGate(mergeSHA string) string {
	doc := map[string]any{
		"state": "MERGED", "isDraft": false, "headRefOid": "headsha", "baseRefName": "main",
		"body": "work\n\nCloses #7\n", "reviewDecision": "", "mergeStateStatus": "CLEAN",
		"mergedAt": "2026-12-29T18:00:00Z", "mergeCommit": map[string]any{"oid": mergeSHA},
	}
	out, _ := json.Marshal(doc)
	return string(out)
}

func contentJSON(t *testing.T, yaml string) string {
	t.Helper()
	out, _ := json.Marshal(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(yaml)), "encoding": "base64"})
	return string(out)
}

const pushOnlyWorkflow = `{"workflows":[{"path":".github/workflows/ci.yml","state":"active"}]}`

func ciApp(t *testing.T, policy string) *App {
	t.Helper()
	cfg := testConfig(t.TempDir())
	cfg.CIPolicy = policy
	a := &App{cfg: cfg, statePath: filepath.Join(cfg.StateDir, "state.json"), state: DefaultState(cfg)}
	a.state.BaseBranch = "main"
	a.state.Issue = Issue{Number: 7, Title: "work"}
	a.state.MergePolicy = "auto"
	a.state.Phase = "ci"
	a.state.PRNumber = 7
	a.state.PublishedSHA = "headsha"
	return a
}

// TestCiStatusZeroChecksIsNoneNotPending: "no checks reported" maps to the
// None signal, never to Pending.
func TestCiStatusZeroChecksIsNoneNotPending(t *testing.T) {
	ctx := context.Background()
	stubGH207(t, openPRGate, pushOnlyWorkflow, contentJSON(t, "on:\n  push:\n    branches: [main]\n"))
	a := ciApp(t, "require")
	checks, err := a.ciStatus(ctx, 7)
	if err != nil {
		t.Fatalf("ciStatus: %v", err)
	}
	if !checks.None || checks.Pending || checks.Success || checks.Failed {
		t.Fatalf("zero checks must map to None only: %+v", checks)
	}
}

// TestHasPRTriggeredCI: block/list/flow pull_request triggers are detected;
// push-only active workflows are not; API failures are conservative.
func TestHasPRTriggeredCI(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		yaml      string
		workflows string
		want      bool
	}{
		{"block style", "on:\n  pull_request:\n    branches: [main]\n", pushOnlyWorkflow, true},
		{"list style", "on:\n  - pull_request\n", pushOnlyWorkflow, true},
		{"flow style", "on: [pull_request, pushed]\n", pushOnlyWorkflow, true},
		{"pull_request_target", "on:\n  pull_request_target:\n", pushOnlyWorkflow, true},
		{"push only", "on:\n  push:\n    branches: [main]\n", pushOnlyWorkflow, false},
		{"no active workflows", `{"workflows":[{"path":"x.yml","state":"disabled"}]}`, pushOnlyWorkflow, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubGH207(t, openPRGate, tc.workflows, contentJSON(t, tc.yaml))
			a := ciApp(t, "require")
			got, err := a.hasPRTriggeredCI(ctx)
			if err != nil {
				t.Fatalf("hasPRTriggeredCI: %v", err)
			}
			if got != tc.want {
				t.Fatalf("hasPRTriggeredCI = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestZeroChecksAllowedPolicyMatrix: require never allows; skip_if_none
// allows only when the repo defines no PR-triggered workflow.
func TestZeroChecksAllowedPolicyMatrix(t *testing.T) {
	ctx := context.Background()
	stubGH207(t, openPRGate, pushOnlyWorkflow, contentJSON(t, "on:\n  push:\n    branches: [main]\n"))
	a := ciApp(t, "require")
	if ok, err := a.zeroChecksAllowed(ctx); err != nil || ok {
		t.Fatalf("require must not allow zero checks: %t %v", ok, err)
	}
	a = ciApp(t, "skip_if_none")
	if ok, err := a.zeroChecksAllowed(ctx); err != nil || !ok {
		t.Fatalf("skip_if_none without PR-triggered workflow must allow: %t %v", ok, err)
	}
	stubGH207(t, openPRGate, pushOnlyWorkflow, contentJSON(t, "on:\n  pull_request:\n"))
	if ok, err := a.zeroChecksAllowed(ctx); err != nil || ok {
		t.Fatalf("skip_if_none with a PR-triggered workflow must stay strict: %t %v", ok, err)
	}
}

// TestCiZeroChecksSkipIfNoneProceeds: zero checks + skip_if_none + no
// PR-triggered workflow reaches merge with the zero-checks condition recorded
// in the handoff and notified.
func TestCiZeroChecksSkipIfNoneProceeds(t *testing.T) {
	ctx := context.Background()
	stubGH207(t, openPRGate, pushOnlyWorkflow, contentJSON(t, "on:\n  push:\n    branches: [main]\n"))
	a := ciApp(t, "skip_if_none")
	if err := a.step(ctx, a.state); err != nil {
		t.Fatalf("ci step with zero checks and skip_if_none: %v", err)
	}
	s := a.snapshot()
	if s.Phase != "merge" {
		t.Fatalf("expected the queue to reach merge, phase is %q", s.Phase)
	}
	body, err := os.ReadFile(a.artifact(7, "ci-current.md"))
	if err != nil || !strings.Contains(string(body), "Zero-checks policy") || !strings.Contains(string(body), "0 reported") {
		t.Fatalf("handoff must record the zero-checks condition: %v %s", err, body)
	}
}

// TestCiZeroChecksRequireIsActionable: zero checks + require keeps the strict
// wait but fails with a message that distinguishes 0 reported checks and
// points at the config knob.
func TestCiZeroChecksRequireIsActionable(t *testing.T) {
	ctx := context.Background()
	stubGH207(t, openPRGate, pushOnlyWorkflow, contentJSON(t, "on:\n  push:\n    branches: [main]\n"))
	a := ciApp(t, "require")
	if err := a.update(func(s *State) { s.CIStartedAt = time.Now().Add(-2 * time.Hour) }); err != nil {
		t.Fatal(err)
	}
	err := a.step(ctx, a.snapshot())
	if err == nil || !strings.Contains(err.Error(), "no checks at all (0 reported)") || !strings.Contains(err.Error(), "ci_policy: skip_if_none") {
		t.Fatalf("expected an actionable zero-checks failure, got %v", err)
	}
}

// TestCiZeroChecksSkipIfNoneWithPRWorkflowStaysStrict: a repo WITH a
// PR-triggered workflow and zero checks is a trigger/hang bug: strict even
// under skip_if_none.
func TestCiZeroChecksSkipIfNoneWithPRWorkflowStaysStrict(t *testing.T) {
	ctx := context.Background()
	stubGH207(t, openPRGate, pushOnlyWorkflow, contentJSON(t, "on:\n  pull_request:\n"))
	a := ciApp(t, "skip_if_none")
	if err := a.update(func(s *State) { s.CIStartedAt = time.Now().Add(-2 * time.Hour) }); err != nil {
		t.Fatal(err)
	}
	err := a.step(ctx, a.snapshot())
	if err == nil || !strings.Contains(err.Error(), "no checks at all (0 reported)") {
		t.Fatalf("expected the strict actionable failure, got %v", err)
	}
}

// TestCiReconcilesAlreadyMergedPR: a PR merged manually while the ci stage
// was blocked reconciles to report instead of erroring.
func TestCiReconcilesAlreadyMergedPR(t *testing.T) {
	ctx := context.Background()
	stubGH207(t, mergedPRGate("mergesha"), pushOnlyWorkflow, contentJSON(t, "on:\n  push:\n"))
	a := ciApp(t, "require")
	if err := a.step(ctx, a.state); err != nil {
		t.Fatalf("ci step on an already-merged PR: %v", err)
	}
	if s := a.snapshot(); s.Phase != "report" {
		t.Fatalf("expected reconciliation to report, phase is %q", s.Phase)
	}
}

// TestCiReconcilesMergedPRWithDifferentEvidence: a merged PR whose evidence
// differs from the published head must not reconcile silently.
func TestCiReconcilesMergedPRWithDifferentEvidence(t *testing.T) {
	ctx := context.Background()
	stubGH207(t, mergedPRGate("mergesha"), pushOnlyWorkflow, contentJSON(t, "on:\n  push:\n"))
	a := ciApp(t, "require")
	if err := a.update(func(s *State) { s.PublishedSHA = "otherhead" }); err != nil {
		t.Fatal(err)
	}
	err := a.step(ctx, a.snapshot())
	if err == nil || !strings.Contains(err.Error(), "identity/commit evidence differs") {
		t.Fatalf("expected an evidence mismatch error, got %v", err)
	}
}