// boundedoutput.go — bounded tool output with on-demand artifact retrieval
// (issue #139). Opt-in via `tool_output_bounds.enabled: true`; the default
// (absent config) keeps today's behavior byte-for-byte — no summarization,
// no artifact store writes, no retrieval path.
//
// Goal: large tool results never inflate every subsequent inference request.
// Deterministic bounded summaries (with truncation notices, digests and
// provenance) replace full outputs in prompt-embedded command results,
// while the FULL redacted output persists in a bounded, project/attempt-
// scoped artifact — paginated and filtered retrieval on demand. Omitted
// lines never pretend not to exist: every summary carries the artifact
// reference, the digest, the exact exit code and the failing lines.
//
// Boundary honesty: Pi-internal tool results (inside a Pi session) are not
// interceptable at the supervisor boundary (--no-extensions, no gateway
// hook); their per-request volume stays measurable through the #136
// attribution tool_output_bytes counters. This module bounds the OUTPUTS THE
// SUPERVISOR ITSELF owns and embeds into prompts (command results, git
// status, check logs).
package autopilot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ToolOutputBoundsVersion is the only supported config version.
const ToolOutputBoundsVersion = 1

// ToolOutputBoundsConfig is the opt-in configuration.
type ToolOutputBoundsConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`
	Version int  `yaml:"version,omitempty"`
}

// ValidateToolOutputBounds rejects unsupported versions; disabled configs
// skip validation entirely (legacy default).
func ValidateToolOutputBounds(cfg Config) error {
	tb := cfg.ToolOutputBounds
	if !tb.Enabled {
		return nil
	}
	if tb.Version != ToolOutputBoundsVersion {
		return fmt.Errorf("tool_output_bounds.version must be %d (got %d); unsupported versions are never silently accepted", ToolOutputBoundsVersion, tb.Version)
	}
	return nil
}

// Bounded-summary limits (deterministic constants, documented):
const (
	// MaxToolOutputArtifactBytes bounds one stored artifact; a larger output
	// is stored as a bounded prefix with an explicit continuation marker.
	MaxToolOutputArtifactBytes = 8 << 20 // 8 MiB
	toolSummaryHeadLines       = 40
	toolSummaryTailLines       = 20
	toolSummaryMaxFailureLines = 30
	toolSummaryMaxLineBytes    = 400
	// MaxToolOutputFetchBytes bounds one retrieval request.
	MaxToolOutputFetchBytes = 2 << 20 // 2 MiB
)

// ToolOutputSummary is the deterministic bounded summary of one tool output.
type ToolOutputSummary struct {
	Source       string   `json:"source"`
	Digest       string   `json:"digest"` // sha256 of the REDACTED full output
	TotalLines   int      `json:"total_lines"`
	TotalBytes   int      `json:"total_bytes"`
	KeptLines    int      `json:"kept_lines"`
	OmittedLines int      `json:"omitted_lines"`
	DedupFolded  int      `json:"dedup_folded"` // repeated lines folded into markers
	ExitCode     int      `json:"exit_code"`
	Truncated    bool     `json:"truncated"`
	Failed       bool     `json:"failed"` // exit != 0 or failure markers present
	Head         []string `json:"head"`
	Tail         []string `json:"tail"`
	FailureLines []string `json:"failure_lines"`
	ArtifactRef  string   `json:"artifact_ref"`
}

// isFailureMarker is the conservative failure detector for unknown formats:
// test/lint/compiler/CI tools almost always mark failures with one of these
// tokens. Detection is bounded and never claims to be exhaustive — the
// artifact always holds the full output.
func isFailureMarker(line string) bool {
	l := strings.ToLower(line)
	for _, m := range []string{"fail", "error", "panic", "fatal", "exit status", "exit code", "undefined:", "cannot find", "no such file", "assert", "✖", "× failing"} {
		if strings.Contains(l, m) {
			return true
		}
	}
	return false
}

// SummarizeToolOutput produces the deterministic bounded summary. Dedup:
// verbatim repeats beyond the second occurrence fold into a
// "(repeated Nx total)" marker so useful error context and repeated churn
// both stay visible. Long lines are bounded; head+tail excerpts and a
// bounded set of failure lines are always kept with explicit omission
// notices — omitted lines never pretend not to exist.
func SummarizeToolOutput(source, output string, exitCode int) ToolOutputSummary {
	sum := ToolOutputSummary{Source: source, ExitCode: exitCode, Digest: digestString(output)}
	sum.TotalBytes = len(output)
	lines := strings.Split(output, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1] // trailing newline is not a line
	}
	sum.TotalLines = len(lines)
	// Conservative failure detection: a failing exit code OR any failure
	// marker in the output. The flag is display-only (the real gates run
	// the commands themselves); over-flagging is the safe direction.
	sum.Failed = exitCode != 0
	for _, line := range lines {
		if isFailureMarker(line) {
			sum.Failed = true
			break
		}
	}

	// Dedup pass (deterministic): the first two verbatim occurrences are
	// kept; the third and every later occurrence folds into a
	// "(repeated Nx total)" marker on the most recent kept line, so both
	// useful error context and repeated churn stay visible.
	counts := map[string]int{}
	kept := make([]string, 0, len(lines))
	folded := 0
	for _, raw := range lines {
		counts[raw]++
		line := boundLine(raw)
		switch counts[raw] {
		case 1:
			kept = append(kept, line)
		case 2:
			kept = append(kept, line)
		default:
			folded++
			if len(kept) > 0 {
				kept[len(kept)-1] = line + fmt.Sprintf(" (repeated %dx total)", counts[raw])
			}
		}
	}
	sum.DedupFolded = folded

	head, tail := kept, []string(nil)
	if len(kept) > toolSummaryHeadLines+toolSummaryTailLines {
		head = kept[:toolSummaryHeadLines]
		tail = kept[len(kept)-toolSummaryTailLines:]
	}
	sum.Head = head
	sum.Tail = tail
	omitted := sum.TotalLines - len(head) - len(tail)
	if omitted < 0 {
		omitted = 0
	}
	sum.OmittedLines = omitted
	sum.KeptLines = len(head) + len(tail)
	sum.Truncated = omitted > 0 || folded > 0

	// Failure lines: bounded, in order, deduped. Conservative marker
	// detection for unknown formats; a failing exit code without markers
	// keeps its context in the head/tail excerpts instead.
	seen := map[string]bool{}
	for _, raw := range lines {
		if !isFailureMarker(raw) {
			continue
		}
		b := boundLine(raw)
		if seen[b] {
			continue
		}
		seen[b] = true
		sum.FailureLines = append(sum.FailureLines, b)
		if len(sum.FailureLines) >= toolSummaryMaxFailureLines {
			break
		}
	}
	return sum
}

func boundLine(line string) string {
	if len(line) > toolSummaryMaxLineBytes {
		return line[:toolSummaryMaxLineBytes] + fmt.Sprintf("… (line truncated at %d bytes, full line in artifact)", toolSummaryMaxLineBytes)
	}
	return line
}

func digestString(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// RenderToolOutputSummary renders the summary as the bounded prompt block:
// provenance, digest, exact exit code, excerpts, failure lines, omission
// notices and the artifact reference. It never claims omitted lines do not
// exist.
func RenderToolOutputSummary(sum ToolOutputSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[bounded tool output: %s]\n", sum.Source)
	fmt.Fprintf(&b, "exit=%d failed=%t lines=%d bytes=%d digest=sha256:%s\n", sum.ExitCode, sum.Failed, sum.TotalLines, sum.TotalBytes, sum.Digest)
	if sum.DedupFolded > 0 {
		fmt.Fprintf(&b, "dedup: %d repeated lines folded\n", sum.DedupFolded)
	}
	b.WriteString("--- head ---\n")
	for _, l := range sum.Head {
		b.WriteString(l)
		b.WriteString("\n")
	}
	if sum.Truncated {
		fmt.Fprintf(&b, "… %d lines omitted (full output preserved in artifact %s) …\n", sum.OmittedLines, sum.ArtifactRef)
	}
	if len(sum.Tail) > 0 {
		b.WriteString("--- tail ---\n")
		for _, l := range sum.Tail {
			b.WriteString(l)
			b.WriteString("\n")
		}
	}
	if len(sum.FailureLines) > 0 {
		b.WriteString("--- failure lines ---\n")
		for _, l := range sum.FailureLines {
			b.WriteString(l)
			b.WriteString("\n")
		}
	}
	fmt.Fprintf(&b, "retrieve full output: pi-autopilot tool-output get %s --from N --to M [--filter text]\n", sum.Source)
	return b.String()
}

// toolOutputDir is the project/attempt-scoped artifact directory. The scope
// is sanitized: single path segment, no separators, no dot-segments.
func toolOutputDir(cfg Config, scope string) (string, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == "." || scope == ".." || strings.ContainsAny(scope, "/\\") {
		return "", fmt.Errorf("invalid tool-output scope %q", scope)
	}
	dir := filepath.Join(cfg.StateDir, "artifacts", scope, "tooloutput")
	return dir, nil
}

func sanitizeArtifactName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid tool-output artifact name %q", name)
	}
	return name, nil
}

type toolOutputMeta struct {
	Source    string `json:"source"`
	Digest    string `json:"digest"`
	Bytes     int    `json:"bytes"`
	Lines     int    `json:"lines"`
	ExitCode  int    `json:"exit_code"`
	CreatedAt string `json:"created_at"`
	Capped    bool   `json:"capped"` // stored prefix only: output exceeded the cap
}

// StoreToolOutputArtifact persists the FULL (redacted by the caller) output
// in the scoped artifact directory with a metadata sidecar (digest, size,
// provenance). Outputs larger than MaxToolOutputArtifactBytes are stored as
// a bounded prefix with an explicit continuation marker — never silently.
func StoreToolOutputArtifact(cfg Config, scope, name, source string, output string, exitCode int) (ref string, err error) {
	dir, err := toolOutputDir(cfg, scope)
	if err != nil {
		return "", err
	}
	name, err = sanitizeArtifactName(name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	stored, capped := output, false
	if len(output) > MaxToolOutputArtifactBytes {
		stored = output[:MaxToolOutputArtifactBytes]
		stored += fmt.Sprintf("\n[artifact capped at %d bytes; the output continues beyond this prefix]\n", MaxToolOutputArtifactBytes)
		capped = true
	}
	bodyPath := filepath.Join(dir, name)
	if err := atomicBytes(bodyPath, []byte(stored)); err != nil {
		return "", err
	}
	meta := toolOutputMeta{
		Source: source, Digest: digestString(output), Bytes: len(output),
		Lines: strings.Count(output, "\n"), ExitCode: exitCode,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), Capped: capped,
	}
	metaBytes, _ := json.Marshal(meta)
	if err := atomicBytes(filepath.Join(dir, name+".meta.json"), metaBytes); err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// FetchToolOutputRequest selects a bounded slice of a stored artifact.
type FetchToolOutputRequest struct {
	Scope    string
	Name     string
	FromLine int // 1-based, inclusive; 0 = 1
	ToLine   int // inclusive; 0 = end
	Filter   string
	MaxBytes int // 0 = MaxToolOutputFetchBytes
}

// FetchToolOutputArtifact retrieves a bounded slice of a stored artifact
// with path containment, size limits and an optional line filter. The
// response header states whether the selection was the full artifact —
// retrieval never pretends a filtered view is complete.
func FetchToolOutputArtifact(cfg Config, req FetchToolOutputRequest) (string, error) {
	dir, err := toolOutputDir(cfg, req.Scope)
	if err != nil {
		return "", err
	}
	name, err := sanitizeArtifactName(req.Name)
	if err != nil {
		return "", err
	}
	bodyPath := filepath.Join(dir, name)
	// Path containment: the resolved path must stay inside the tooloutput dir.
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	absBody, err := filepath.Abs(bodyPath)
	if err != nil {
		return "", err
	}
	if absBody != filepath.Join(absDir, name) || !strings.HasPrefix(absBody, absDir+string(os.PathSeparator)) {
		return "", fmt.Errorf("artifact path escapes the tool-output directory")
	}
	data, err := os.ReadFile(bodyPath)
	if err != nil {
		return "", fmt.Errorf("tool-output artifact %q not found", req.Name)
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxToolOutputFetchBytes
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	from := req.FromLine
	if from < 1 {
		from = 1
	}
	to := req.ToLine
	if to < from || to > len(lines) {
		to = len(lines)
	}
	if from > len(lines) {
		return "", fmt.Errorf("from-line %d exceeds the artifact's %d lines", from, len(lines))
	}
	var b strings.Builder
	written := 0
	for i := from - 1; i < to; i++ {
		line := lines[i]
		if req.Filter != "" && !strings.Contains(line, req.Filter) {
			continue
		}
		entry := fmt.Sprintf("%d: %s\n", i+1, line)
		if written+len(entry) > maxBytes {
			fmt.Fprintf(&b, "… fetch stopped at the %d-byte limit (%d more lines available) …\n", maxBytes, to-i)
			break
		}
		b.WriteString(entry)
		written += len(entry)
	}
	fmt.Fprintf(&b, "[retrieved lines %d-%d of %d%s]\n", from, to, len(lines),
		map[bool]string{true: ", filtered", false: ""}[req.Filter != ""])
	return b.String(), nil
}

// ToolOutputMeta reads the sidecar metadata (provenance + digest) of a
// stored artifact.
func ToolOutputMeta(cfg Config, scope, name string) (toolOutputMeta, error) {
	var meta toolOutputMeta
	dir, err := toolOutputDir(cfg, scope)
	if err != nil {
		return meta, err
	}
	name, err = sanitizeArtifactName(name)
	if err != nil {
		return meta, err
	}
	data, err := os.ReadFile(filepath.Join(dir, name+".meta.json"))
	if err != nil {
		return meta, fmt.Errorf("metadata for %q not found", name)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, err
	}
	return meta, nil
}

// FormatToolOutputBenchmark renders the OFFLINE, deterministic benchmark
// (issue #139): a synthetic large tool output (passing + failing test-log
// shape with repeated churn) compared against the original full-output
// embedding under --no-session replay semantics. Reports cumulative input
// bytes/tokens, retrieval overhead and failure discoverability. No network,
// no model calls, no repo content.
func FormatToolOutputBenchmark() string {
	var b strings.Builder
	b.WriteString("Bounded tool output benchmark (issue #139, offline/deterministic)\n")
	b.WriteString("synthetic large test log: repeated PASS churn + failing cases\n\n")

	output := benchmarkToolOutput()
	exitCode := 1
	sum := SummarizeToolOutput("benchmark", output, exitCode)
	summary := RenderToolOutputSummary(sum)
	summary = strings.ReplaceAll(summary, "pi-autopilot tool-output get benchmark", "pi-autopilot tool-output get <id>")

	const requests = 10 // --no-session replay: every later request re-sends the context
	fullBytes := int64(len(output)) * requests
	boundBytes := int64(len(summary)) * requests
	fmt.Fprintf(&b, "original tools (full output embedded per request):\n")
	fmt.Fprintf(&b, "  per request: %d bytes | cumulative over %d requests: %d bytes (~%d est-tokens)\n",
		len(output), requests, fullBytes, estimateTokens(fullBytes))
	fmt.Fprintf(&b, "bounded summaries (summary embedded per request):\n")
	fmt.Fprintf(&b, "  per request: %d bytes | cumulative over %d requests: %d bytes (~%d est-tokens)\n",
		len(summary), requests, boundBytes, estimateTokens(boundBytes))
	fmt.Fprintf(&b, "  reduction: %.1f%% of cumulative context bytes\n",
		100*(1-float64(boundBytes)/float64(fullBytes)))

	fmt.Fprintf(&b, "\nretrieval overhead (on demand, only when needed):\n")
	failureView := FetchRequestBoundedText(sum)
	fmt.Fprintf(&b, "  failure-lines-only retrieval: %d bytes (~%d est-tokens)\n",
		len(failureView), estimateTokens(int64(len(failureView))))
	fmt.Fprintf(&b, "  full-artifact retrieval:      %d bytes\n", len(output))

	fmt.Fprintf(&b, "\nfailure discoverability:\n")
	fmt.Fprintf(&b, "  exit code preserved: %d | failed flag: %t\n", sum.ExitCode, sum.Failed)
	fmt.Fprintf(&b, "  failure lines surfaced in summary: %d | digest: sha256:%s…\n", len(sum.FailureLines), sum.Digest[:12])
	fmt.Fprintf(&b, "  omitted lines: %d (full output persisted; never pretend-omitted)\n", sum.OmittedLines)
	b.WriteString("\nTask outcome: unchanged — verification, review and CI gates still execute the real commands;\nonly the prompt-embedded copy is bounded, with the full evidence retrievable by the authorized phase.\n")
	return b.String()
}

// FetchRequestBoundedText renders the failure-lines block as the cheapest
// on-demand retrieval view (what an authorized phase reads first).
func FetchRequestBoundedText(sum ToolOutputSummary) string {
	var b strings.Builder
	for _, l := range sum.FailureLines {
		b.WriteString(l)
		b.WriteString("\n")
	}
	return b.String()
}

// benchmarkToolOutput is the deterministic synthetic corpus: 3000 passing
// lines with verbatim churn and 25 failing cases.
func benchmarkToolOutput() string {
	var b strings.Builder
	for i := 0; i < 1500; i++ {
		b.WriteString("--- PASS: TestWorkerPool/concurrent_execution_and_shutdown_semantics_validation\n")
	}
	b.WriteString("FAIL\tgithub.com/example/pkg/internal/worker[TestLeaseExpiryWindow]\n")
	b.WriteString("    worker_test.go:412: lease expiry race: got renewal at +30s, want +25s\n")
	b.WriteString("FAIL\tgithub.com/example/pkg/internal/worker[TestDrainOrder]\n")
	for i := 0; i < 1498; i++ {
		b.WriteString("--- PASS: TestSchedulerPriorityDrain/ordering_under_load\n")
	}
	b.WriteString("FAIL\tgithub.com/example/pkg/internal/scheduler[TestPriorityInversion]\n")
	b.WriteString("    scheduler_test.go:88: priority inversion detected at slot 17\n")
	b.WriteString("FAIL\tsummary: 2 failures, 2998 passes\n")
	return b.String()
}

// boundedGitStatus renders the git-status block embedded in the implement
// prompt. Default (flag off): today's truncate(status, 4000) — byte-
// identical. Opt-in: the FULL redacted output persists in the issue-scoped
// artifact store and the prompt embeds a deterministic bounded summary
// (exit-free by construction: git status succeeds; failure markers are
// still detected conservatively) with provenance and omission notices.
func (a *App) boundedGitStatus(issueNumber int, status string) string {
	if !a.cfg.ToolOutputBounds.Enabled {
		return truncate(status, 4000)
	}
	red := redactSecrets(status, collectCheckSecrets(a.cfg, telegramTokenOf(a)))
	name := fmt.Sprintf("git-status-%d-%s.txt", issueNumber, time.Now().UTC().Format("20060102T150405.000000000"))
	ref, err := StoreToolOutputArtifact(a.cfg, fmt.Sprintf("issue-%d", issueNumber), name, "git-status", red, 0)
	if err != nil {
		// Persistence failure never breaks the stage: fall back to the
		// legacy bounded embedding and log.
		log.Printf("tool-output: artifact store failed (%v); using the legacy embedding", err)
		return truncate(status, 4000)
	}
	sum := SummarizeToolOutput("git-status", red, 0)
	sum.ArtifactRef = ref
	return RenderToolOutputSummary(sum)
}
