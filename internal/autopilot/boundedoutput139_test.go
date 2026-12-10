// boundedoutput139_test.go — offline tests for the issue #139 bounded tool
// output with on-demand artifact retrieval: bounded summaries preserve
// failures, artifacts persist and retrieve with containment, benchmarks are
// deterministic. No model calls, no network, no spend.
package autopilot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bigTestLog(failures int) string {
	var b strings.Builder
	for i := 0; i < 2000; i++ {
		b.WriteString("--- PASS: TestWorkerPool/concurrent_execution_and_shutdown_semantics_validation\n")
	}
	for i := 0; i < failures; i++ {
		fmt.Fprintf(&b, "FAIL\tgithub.com/example/pkg[Test%d]\n", i)
		fmt.Fprintf(&b, "    pkg_test.go:%d: assertion failed: got %d, want %d\n", 100+i, i, i+1)
	}
	b.WriteString("FAIL\tsummary: some failures\n")
	return b.String()
}

// TestBoundedSummaryPreservesFailures: large failing test logs yield bounded
// summaries while required failures stay discoverable — exact exit code,
// failure lines, digest, omission notices. Truncation never turns failure
// into success.
func TestBoundedSummaryPreservesFailures(t *testing.T) {
	out := bigTestLog(25)
	sum := SummarizeToolOutput("local-check", out, 1)
	if !sum.Failed || sum.ExitCode != 1 {
		t.Fatalf("failure signal lost: %+v", sum)
	}
	if sum.TotalLines < 2000 || sum.TotalBytes != len(out) {
		t.Fatalf("totals wrong: %+v", sum)
	}
	if len(sum.Head)+len(sum.Tail) > toolSummaryHeadLines+toolSummaryTailLines {
		t.Fatalf("exceeds bounded excerpt: %d+%d", len(sum.Head), len(sum.Tail))
	}
	if !sum.Truncated || sum.OmittedLines <= 0 {
		t.Fatalf("omission not noticed: %+v", sum)
	}
	if len(sum.FailureLines) == 0 || len(sum.FailureLines) > toolSummaryMaxFailureLines {
		t.Fatalf("failure lines not surfaced: %d", len(sum.FailureLines))
	}
	// Every failing case remains discoverable in the artifact; the summary
	// points at it.
	sum.ArtifactRef = "artifacts/issue-1/tooloutput/x.log"
	rendered := RenderToolOutputSummary(sum)
	for _, want := range []string{"exit=1", "failed=true", "omitted", sum.ArtifactRef, "sha256:"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered summary missing %q", want)
		}
	}
	// Determinism.
	again := SummarizeToolOutput("local-check", out, 1)
	if again.Digest != sum.Digest || again.OmittedLines != sum.OmittedLines ||
		strings.Join(again.FailureLines, "\n") != strings.Join(sum.FailureLines, "\n") {
		t.Fatal("summaries not deterministic")
	}
	// Dedup: 2000 identical PASS lines fold to a repeat marker.
	if sum.DedupFolded == 0 {
		t.Fatalf("verbatim churn not folded: %+v", sum)
	}
	if !strings.Contains(strings.Join(sum.Head, "\n"), "repeated") &&
		!strings.Contains(strings.Join(sum.Tail, "\n"), "repeated") {
		t.Fatal("repeat marker missing from excerpts")
	}
	// Passing logs with failure markers are still flagged.
	ok := SummarizeToolOutput("lint", "--- PASS ok\n", 0)
	if ok.Failed || ok.Truncated {
		t.Fatalf("clean small output must stay clean: %+v", ok)
	}
	mark := SummarizeToolOutput("lint", "some error: undefined symbol\n", 0)
	if !mark.Failed {
		t.Fatal("failure marker without failing exit must still flag")
	}
}

// TestToolOutputArtifactRoundTrip: full outputs persist in scoped artifacts
// with digest/provenance metadata; retrieval is paginated, filtered,
// size-bounded and path-contained.
func TestToolOutputArtifactRoundTrip(t *testing.T) {
	cfg := testConfig(t.TempDir())
	out := bigTestLog(3)
	ref, err := StoreToolOutputArtifact(cfg, "issue-139", "check-1.log", "local-check[1]", out, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ref); err != nil {
		t.Fatalf("artifact not written: %v", err)
	}
	meta, err := ToolOutputMeta(cfg, "issue-139", "check-1.log")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Digest != digestString(out) || meta.Bytes != len(out) || meta.ExitCode != 1 || meta.Source != "local-check[1]" {
		t.Fatalf("metadata wrong: %+v", meta)
	}
	// Paginated retrieval: exact line range, 1-based.
	page, err := FetchToolOutputArtifact(cfg, FetchToolOutputRequest{Scope: "issue-139", Name: "check-1.log", FromLine: 2001, ToLine: 2002})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(page, "2001: ") || !strings.Contains(page, "2002: ") {
		t.Fatalf("paging wrong:\n%s", page)
	}
	// Filter retrieval keeps failures discoverable and states it filtered.
	fails, err := FetchToolOutputArtifact(cfg, FetchToolOutputRequest{Scope: "issue-139", Name: "check-1.log", Filter: "FAIL"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fails, "FAIL") || !strings.Contains(fails, "filtered") {
		t.Fatalf("filtered view wrong:\n%s", fails)
	}
	// Size limit is honored with an explicit notice.
	bounded, err := FetchToolOutputArtifact(cfg, FetchToolOutputRequest{Scope: "issue-139", Name: "check-1.log", MaxBytes: 300})
	if err != nil {
		t.Fatal(err)
	}
	if len(bounded) > 900 || !strings.Contains(bounded, "limit") {
		t.Fatalf("fetch not bounded:\n%s", bounded)
	}
	// Path containment: traversal scopes/names are rejected.
	for _, bad := range []struct{ scope, name string }{
		{"../etc", "x"}, {"issue-139", "../escape"}, {"issue-139", "a/b"}, {"", "x"},
	} {
		if _, err := FetchToolOutputArtifact(cfg, FetchToolOutputRequest{Scope: bad.scope, Name: bad.name}); err == nil {
			t.Fatalf("containment hole: %+v", bad)
		}
		if _, err := StoreToolOutputArtifact(cfg, bad.scope, bad.name, "s", "x", 0); err == nil {
			t.Fatalf("store containment hole: %+v", bad)
		}
	}
	// Missing artifact fails explicitly, never silently.
	if _, err := FetchToolOutputArtifact(cfg, FetchToolOutputRequest{Scope: "issue-139", Name: "ghost.log"}); err == nil {
		t.Fatal("missing artifact must fail")
	}
	// Capped storage: oversized outputs are stored as an explicit prefix.
	huge := strings.Repeat("x", MaxToolOutputArtifactBytes+1024)
	if _, err := StoreToolOutputArtifact(cfg, "issue-139", "huge.log", "big", huge, 0); err != nil {
		t.Fatal(err)
	}
	meta, err = ToolOutputMeta(cfg, "issue-139", "huge.log")
	if err != nil || !meta.Capped || meta.Bytes != len(huge) {
		t.Fatalf("cap metadata wrong: %+v %v", meta, err)
	}
}

// TestBoundedGitStatusWiring: with the flag OFF the legacy embedding is
// byte-identical; with it ON the prompt embeds a bounded summary and the
// full redacted output lands in the issue-scoped artifact.
func TestBoundedGitStatusWiring(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg}
	status := strings.Repeat(" M src/file.go\n", 3000)

	// Legacy: exact truncate behavior.
	legacy := a.boundedGitStatus(139, status)
	if legacy != truncate(status, 4000) {
		t.Fatal("flag off must keep the legacy embedding byte-identical")
	}

	cfg.ToolOutputBounds = ToolOutputBoundsConfig{Enabled: true, Version: 1}
	a.cfg.ToolOutputBounds = cfg.ToolOutputBounds // App.cfg is a value copy
	got := a.boundedGitStatus(139, status)
	if !strings.Contains(got, "[bounded tool output: git-status]") || !strings.Contains(got, "exit=0") {
		t.Fatalf("flag on must embed the summary:\n%.200s", got)
	}
	if len(got) >= len(truncate(status, 4000)) {
		t.Fatalf("summary must be smaller than the legacy embed")
	}
	// The full output persisted under the issue scope, redacted.
	dirEntries, _ := filepath.Glob(filepath.Join(dir, "artifacts", "issue-139", "tooloutput", "git-status-*.txt"))
	if len(dirEntries) != 1 {
		t.Fatalf("artifact not stored: %v", dirEntries)
	}
	data, err := os.ReadFile(dirEntries[0])
	if err != nil || len(data) != len(status) {
		t.Fatalf("artifact content wrong: %v %d", err, len(data))
	}
	// Version validation: unsupported versions rejected, disabled configs skip.
	on := cfg
	on.ToolOutputBounds.Version = 7
	if err := ValidateToolOutputBounds(on); err == nil {
		t.Fatal("unsupported version must be rejected")
	}
	off := cfg
	off.ToolOutputBounds = ToolOutputBoundsConfig{}
	if err := ValidateToolOutputBounds(off); err != nil {
		t.Fatalf("legacy config must load: %v", err)
	}
}

// TestToolOutputBenchmarkDeterministic: the offline benchmark is stable and
// reports the cumulative-context comparison, retrieval overhead and
// failure discoverability.
func TestToolOutputBenchmarkDeterministic(t *testing.T) {
	a := FormatToolOutputBenchmark()
	b := FormatToolOutputBenchmark()
	if a != b {
		t.Fatal("benchmark not deterministic")
	}
	for _, want := range []string{"cumulative over 10 requests", "reduction:", "retrieval overhead", "failure discoverability", "exit code preserved"} {
		if !strings.Contains(a, want) {
			t.Fatalf("benchmark missing %q", want)
		}
	}
}
