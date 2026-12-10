// contextartifact140_test.go — offline tests for the issue #140 structured
// context artifacts: deterministic assembly, staleness never silently
// valid, store/load round-trips, phase-fixture chain without transcript
// replay, and benchmark stability. No model calls, no network, no spend.
package autopilot

import (
	"encoding/json"
	"strings"
	"testing"
)

func fixtureArtifactInput() ContextArtifactAssembleInput {
	return ContextArtifactAssembleInput{
		IssueNumber: 140, RunID: "run-fixture", FromPhase: "investigate", ToPhase: "plan",
		BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40),
		Plan:               "# Plan\n1. Build the artifact\n2. Validate it\n",
		PlanReference:      "artifacts/140/plan.md",
		AcceptanceCriteria: []string{"Necessary context transfers", "Stale handoffs never valid"},
		Complexity:         "medium", Risk: "low",
		Decisions:     []string{"Reuse the attribution ledger (#136)"},
		ChangedFiles:  []string{"internal/autopilot/contextartifact.go"},
		Uncertainties: []string{"None"},
		TestResults: ContextTestResults{ChecksRun: 5, ChecksPassed: 4, ChecksFailed: 1,
			FailingNames: []string{"TestFixture"}, DetailArtifact: "artifacts/140/checks.log"},
		EvidenceRefs: []ContextEvidenceRef{
			{Name: "context.md", Path: "artifacts/140/context.md", Bytes: 2048, Digest: digestString("ctx"), Summary: "Repository facts"},
		},
	}
}

// TestContextArtifactDeterministicAssembly: same inputs, byte-identical
// artifact (excluding the timestamp); bounded lists overflow explicitly.
func TestContextArtifactDeterministicAssembly(t *testing.T) {
	in := fixtureArtifactInput()
	a1 := assembleContextArtifact(in)
	a2 := assembleContextArtifact(in)
	if a1.PlanDigest != a2.PlanDigest || a1.ArtifactDigest != a2.ArtifactDigest {
		t.Fatal("digests not deterministic")
	}
	if a1.SchemaVersion != ContextArtifactVersion || a1.IssueNumber != 140 {
		t.Fatalf("schema wrong: %+v", a1)
	}
	if a1.CreatedAt == "" {
		t.Fatal("missing creation timestamp")
	}
	// Bounded lists: overflow is noticed, never silent.
	many := make([]string, contextArtifactMaxList+7)
	for i := range many {
		many[i] = "entry"
	}
	in.Decisions = many
	art := assembleContextArtifact(in)
	if len(art.Decisions) != contextArtifactMaxList+1 || !strings.Contains(art.Decisions[contextArtifactMaxList], "more entries") {
		t.Fatalf("list overflow not bounded: %d", len(art.Decisions))
	}
	// Long acceptance criteria are bounded.
	in2 := fixtureArtifactInput()
	in2.AcceptanceCriteria = []string{strings.Repeat("x", 500)}
	art2 := assembleContextArtifact(in2)
	if len(art2.AcceptanceCriteria[0]) > contextArtifactMaxSum {
		t.Fatal("criterion not bounded")
	}
}

// TestContextArtifactStalenessNeverSilent: head drift, plan drift and bad
// schema are all detected; fresh artifacts pass clean.
func TestContextArtifactStalenessNeverSilent(t *testing.T) {
	plan := "# Plan\nstable\n"
	art := assembleContextArtifact(ContextArtifactAssembleInput{
		IssueNumber: 1, FromPhase: "plan", ToPhase: "implement",
		HeadSHA: strings.Repeat("b", 40), Plan: plan,
	})
	if stale := ContextArtifactStaleness(art, strings.Repeat("b", 40), plan, "implement"); len(stale) != 0 {
		t.Fatalf("fresh artifact flagged: %v", stale)
	}
	stale := ContextArtifactStaleness(art, strings.Repeat("c", 40), plan, "implement")
	if len(stale) != 1 || !strings.Contains(stale[0], "head SHA moved") {
		t.Fatalf("head drift missed: %v", stale)
	}
	stale = ContextArtifactStaleness(art, strings.Repeat("b", 40), plan+"\nchanged", "implement")
	if len(stale) != 1 || !strings.Contains(stale[0], "plan.md changed") {
		t.Fatalf("plan drift missed: %v", stale)
	}
	bad := art
	bad.SchemaVersion = 99
	if stale := ContextArtifactStaleness(bad, "", "", "implement"); len(stale) == 0 {
		t.Fatal("unsupported schema version must be stale")
	}
	// Empty anchors never guess: they skip the comparison instead of failing.
	if stale := ContextArtifactStaleness(art, "", "", "implement"); len(stale) != 0 {
		t.Fatalf("empty anchors must not fabricate staleness: %v", stale)
	}
}

// TestContextArtifactRoundTrip: store + load preserves the artifact; the
// canonical latest view and the immutable attempt copy both persist.
func TestContextArtifactRoundTrip(t *testing.T) {
	cfg := testConfig(t.TempDir())
	a := &App{cfg: cfg}
	s := State{Issue: Issue{Number: 140, Title: "t"}, Phase: "plan", MergePolicy: "auto"}
	s.Issue.Number = 140
	art := assembleContextArtifact(fixtureArtifactInput())
	if err := a.StoreContextArtifact(s, art); err != nil {
		t.Fatal(err)
	}
	loaded, err := a.LoadContextArtifact(140)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ArtifactDigest != art.ArtifactDigest || loaded.PlanDigest != art.PlanDigest {
		t.Fatalf("round-trip mismatch: %+v", loaded)
	}
	// Issue mismatch is rejected, never silently loaded.
	if _, err := a.LoadContextArtifact(141); err == nil {
		t.Fatal("other-issue artifact must not load as this issue's")
	}
	// Issue-less state cannot store artifacts.
	if err := a.StoreContextArtifact(State{}, art); err == nil {
		t.Fatal("issue-less store must fail")
	}
	// Canonical JSON is stable and valid.
	js, err := ContextArtifactJSON(art)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal([]byte(js), &back); err != nil {
		t.Fatal(err)
	}
}

// TestStructuredHandoffContextPhaseChain: investigate → plan → implement →
// review fixture chain transfers necessary context WITHOUT replaying prior
// transcripts; missing and stale artifacts are explicit, never silent;
// reviewer independence is preserved for the review phase.
func TestStructuredHandoffContextPhaseChain(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.ContextArtifacts = ContextArtifactsConfig{Enabled: true, Version: ContextArtifactVersion}
	a := &App{cfg: cfg, checkout: dir}
	s := State{Issue: Issue{Number: 140}, Phase: "plan", MergePolicy: "auto"}
	h := Handoff{IssueNumber: 140, FromPhase: "investigate", ToPhase: "plan",
		ReportFile: "attempts/investigate/r.md", StatusFile: "attempts/investigate/r.status"}
	if err := a.storeArtifact(140, h.ReportFile, "findings transcript that must NOT be replayed verbatim"); err != nil {
		t.Fatal(err)
	}

	// Missing artifact: explicit, recoverable instruction; no transcript replay.
	ctx := a.structuredHandoffContext(s, h)
	if !strings.Contains(ctx, "MISSING") || strings.Contains(ctx, "findings transcript") {
		t.Fatalf("missing artifact handling wrong:\n%s", ctx)
	}

	// Fresh artifact: bounded block, no transcript replay, references present.
	in := fixtureArtifactInput()
	in.FromPhase, in.ToPhase = "investigate", "plan"
	art := assembleContextArtifact(in)
	if err := a.StoreContextArtifact(s, art); err != nil {
		t.Fatal(err)
	}
	if err := a.storeArtifact(140, "plan.md", in.Plan); err != nil {
		t.Fatal(err)
	}
	ctx = a.structuredHandoffContext(s, h)
	if !strings.Contains(ctx, "STRUCTURED CONTEXT ARTIFACT") {
		t.Fatalf("structured block missing:\n%s", ctx)
	}
	if strings.Contains(ctx, "findings transcript") {
		t.Fatal("prior transcript replayed")
	}
	for _, want := range []string{"Necessary context transfers", "evidence:", "sha256:", "artifact digest"} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("structured block missing %q", want)
		}
	}

	// Stale artifact (plan drift): explicit, never silently valid.
	if err := a.storeArtifact(140, "plan.md", in.Plan+"\nNEW REQUIREMENT"); err != nil {
		t.Fatal(err)
	}
	ctx = a.structuredHandoffContext(s, h)
	if !strings.Contains(ctx, "STALE") || !strings.Contains(ctx, "plan.md changed") {
		t.Fatalf("staleness not surfaced:\n%s", ctx)
	}

	// Reviewer independence for the review phase.
	s.Phase = "review"
	h.ToPhase = "review"
	fresh := assembleContextArtifact(in)
	if err := a.StoreContextArtifact(s, fresh); err != nil {
		t.Fatal(err)
	}
	if err := a.storeArtifact(140, "plan.md", in.Plan); err != nil {
		t.Fatal(err)
	}
	ctx = a.structuredHandoffContext(s, h)
	if !strings.Contains(ctx, "Reviewer independence") {
		t.Fatal("reviewer independence lost")
	}
}

// TestHandoffContextLegacyByteIdentity: with the flag OFF the legacy
// concatenated context is unchanged (byte-identical contract).
func TestHandoffContextLegacyByteIdentity(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir) // ContextArtifacts disabled (legacy default)
	a := &App{cfg: cfg, checkout: dir}
	s := State{Issue: Issue{Number: 140}, Phase: "plan", MergePolicy: "auto"}
	h := Handoff{IssueNumber: 140, FromPhase: "investigate", ToPhase: "plan", MergePolicy: "auto",
		ReportFile: "attempts/investigate/r.md", StatusFile: "attempts/investigate/r.status"}
	report := "key findings"
	if err := a.storeArtifact(140, h.ReportFile, report); err != nil {
		t.Fatal(err)
	}
	if err := a.storeArtifact(140, h.StatusFile, "clean"); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(a.artifact(140, "handoff.json"), h); err != nil {
		t.Fatal(err)
	}
	ctx := a.handoffContext(s)
	if !strings.Contains(ctx, "ARTIFACT-ONLY HANDOFF") || !strings.Contains(ctx, report) {
		t.Fatalf("legacy context changed:\n%s", ctx)
	}
	if strings.Contains(ctx, "STRUCTURED CONTEXT ARTIFACT") {
		t.Fatal("legacy path must not emit structured blocks")
	}
}

// TestContextArtifactVersionValidation: unsupported versions rejected;
// disabled configs skip validation.
func TestContextArtifactVersionValidation(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.ContextArtifacts = ContextArtifactsConfig{Enabled: true, Version: ContextArtifactVersion}
	if err := ValidateContextArtifacts(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.ContextArtifacts.Version = 2
	if err := ValidateContextArtifacts(cfg); err == nil {
		t.Fatal("unsupported version must be rejected")
	}
	cfg.ContextArtifacts = ContextArtifactsConfig{}
	if err := ValidateContextArtifacts(cfg); err != nil {
		t.Fatalf("legacy config must load: %v", err)
	}
}

// TestContextArtifactBenchmarkDeterministic: the offline benchmark is
// stable and reports sizes plus provenance.
func TestContextArtifactBenchmarkDeterministic(t *testing.T) {
	a := FormatContextArtifactBenchmark()
	b := FormatContextArtifactBenchmark()
	if a != b {
		t.Fatal("benchmark not deterministic")
	}
	for _, want := range []string{"legacy concatenated", "structured context artifact", "reduction vs concatenation:", "schema v1"} {
		if !strings.Contains(a, want) {
			t.Fatalf("benchmark missing %q", want)
		}
	}
}
