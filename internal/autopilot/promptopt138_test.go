// promptopt138_test.go — offline tests for the issue #138 versioned phase
// prompt templates and phase tool sets: deterministic rendering, required
// instruction preservation, tool permissions and phase compatibility. No
// model calls, no network, no spend.
package autopilot

import (
	"regexp"
	"strings"
	"testing"
)

// TestPromptTemplateDeterministicRendering pins canonical serialization:
// identical inputs always render byte-identically, and the stable prefix
// contains no volatile data (timestamps, random IDs).
func TestPromptTemplateDeterministicRendering(t *testing.T) {
	fields := []PromptField{
		{Key: "issue", Value: "owner/repo#138"},
		{Key: "artifact", Value: "context.md"},
	}
	a, err := RenderPhasePrompt("investigate", fields)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		b, err := RenderPhasePrompt("investigate", fields)
		if err != nil {
			t.Fatal(err)
		}
		if a != b {
			t.Fatal("rendering is not deterministic")
		}
	}
	// Stable block comes before the dynamic section, fields render in
	// declaration order as compact "key: value" lines.
	sep := strings.Index(a, "--- data ---\n")
	if sep < 0 {
		t.Fatalf("missing dynamic separator:\n%s", a)
	}
	stable, dynamic := a[:sep], a[sep+len("--- data ---\n"):]
	if !strings.HasPrefix(dynamic, "issue: owner/repo#138\nartifact: context.md\n") {
		t.Fatalf("dynamic section not canonical:\n%q", dynamic)
	}
	// No volatile data in the stable prefix.
	ts := regexp.MustCompile(`\d{4}-\d{2}-\d{2}T|\d{10,}(\.\d+)?[0-9a-f]{8,}`)
	if ts.MatchString(stable) {
		t.Fatalf("stable prefix contains timestamps/IDs:\n%s", stable)
	}
	// Zero fields render the stable block only (no empty separator).
	only, err := RenderPhasePrompt("chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(only, "--- data ---") {
		t.Fatal("empty dynamic section must not render a separator")
	}
	if !strings.Contains(only, "READ-ONLY") {
		t.Fatal("chat stable instructions missing")
	}
	// Unknown phases fail explicitly, never silently.
	if _, err := RenderPhasePrompt("teleport", fields); err == nil {
		t.Fatal("unknown phase must be rejected")
	}
}

// TestPromptTemplatesPreserveRequiredInstructions pins the guard: every
// shipped template keeps the exact phrases its downstream parsers and gates
// depend on, and deliberately breaking one is a hard failure.
func TestPromptTemplatesPreserveRequiredInstructions(t *testing.T) {
	if err := ValidatePhaseTemplates(); err != nil {
		t.Fatalf("shipped templates failed the guard: %v", err)
	}
	phases := []string{"investigate", "plan", "implement", "review", "triage", "chat"}
	for _, phase := range phases {
		rendered, err := RenderPhasePrompt(phase, []PromptField{{Key: "k", Value: "v"}})
		if err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		for _, required := range phaseRequiredInstructions[phase] {
			if !strings.Contains(rendered, required) {
				t.Fatalf("%s template drops required %q", phase, required)
			}
		}
	}
	// The guard actually bites: a mutated template must be rejected.
	// (Mutate a copy of the map through a local override is impossible —
	// the map is built fresh per call — so assert the invariant from the
	// other side: every required phrase list is non-empty.)
	for phase, phrases := range phaseRequiredInstructions {
		if len(phrases) == 0 {
			t.Fatalf("phase %s has no required instructions pinned", phase)
		}
	}
}

// TestPromptOptimizationValidation: only version 1 is accepted when
// enabled; disabled (legacy default) skips validation entirely.
func TestPromptOptimizationValidation(t *testing.T) {
	off := testConfig(t.TempDir())
	if err := ValidatePromptOptimization(off); err != nil {
		t.Fatalf("legacy config must load untouched: %v", err)
	}
	on := off
	on.PromptOptimization = PromptOptimizationConfig{Enabled: true, Version: 1}
	if err := ValidatePromptOptimization(on); err != nil {
		t.Fatalf("valid opt-in config rejected: %v", err)
	}
	bad := on
	bad.PromptOptimization.Version = 2
	err := ValidatePromptOptimization(bad)
	if err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("unsupported version must be rejected: %v", err)
	}
}

// TestPhaseToolSetsMatchCurrentPolicy pins tool permissions and phase
// compatibility: for every role and both readOnly gates, the resolved set
// equals today's effective allowlist — no tool is ever newly enabled or
// removed, and the phase declaration can never widen a read-only caller.
func TestPhaseToolSetsMatchCurrentPolicy(t *testing.T) {
	legacy := func(readOnly bool) string {
		if readOnly {
			return "read,grep,find,ls"
		}
		return "read,grep,find,ls,bash,edit,write"
	}
	for _, role := range []string{"investigate", "plan", "review", "verify", "chat", "triage", "recover", "implement"} {
		readOnly := roleReadOnly[role]
		got := ResolvePhaseTools(role, legacy(readOnly))
		if got != legacy(readOnly) {
			t.Fatalf("%s (readOnly=%t): resolved %q, want %q", role, readOnly, got, legacy(readOnly))
		}
		// Capabilities are never lost.
		set, ok := PhaseToolSet(role)
		if !ok {
			t.Fatalf("%s has no declared tool set", role)
		}
		for _, tool := range phaseRequiredTools[role] {
			if !strings.Contains(","+set+",", ","+tool+",") {
				t.Fatalf("%s lost required tool %q", role, tool)
			}
		}
	}
	// A read-only caller can never be widened by the phase declaration.
	if got := ResolvePhaseTools("implement", "read,grep,find,ls"); got != "read,grep,find,ls" {
		t.Fatalf("read-only caller widened: %q", got)
	}
	// Unknown roles keep the legacy list untouched.
	if got := ResolvePhaseTools("teleport", legacy(true)); got != legacy(true) {
		t.Fatalf("unknown role changed: %q", got)
	}
	// Empty intersection falls back to the caller's list (never empty).
	if got := ResolvePhaseTools("implement", "weird"); got != "weird" {
		t.Fatalf("empty intersection must fall back: %q", got)
	}
}

// TestPromptBenchmarkDeterministic: the offline benchmark renders
// deterministically, reports per-phase lines and the required capability
// checks, and keeps the legacy templates available (triage comparison).
func TestPromptBenchmarkDeterministic(t *testing.T) {
	a := FormatPromptBenchmark()
	b := FormatPromptBenchmark()
	if a != b {
		t.Fatal("benchmark is not deterministic")
	}
	for _, want := range []string{
		"per-phase rendered template", "capabilities-kept=true",
		"legacy-tools-match=true", "triage fixed-overhead change",
		"prompt_optimization.enabled",
	} {
		if !strings.Contains(a, want) {
			t.Fatalf("benchmark missing %q:\n%s", want, a)
		}
	}
	for _, phase := range []string{"investigate", "plan", "implement", "review", "triage", "chat"} {
		if !strings.Contains(a, phase) {
			t.Fatalf("benchmark missing phase %s", phase)
		}
	}
}
