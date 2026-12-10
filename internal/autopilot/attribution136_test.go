// attribution136_test.go — offline tests for the issue #136 token
// attribution instrumentation. Synthetic requests with KNOWN content sizes
// and provider-reported usage: no model calls, no network, no spend.
package autopilot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func attrTestConfig(t *testing.T) Config {
	t.Helper()
	cfg := testConfig(t.TempDir())
	cfg.TokenAttribution = true
	cfg.SelectedProjectID = "alpha"
	cfg.IssueNumber = 136
	return cfg
}

func piUsageBlock(input, cached, output int64) *piUsage {
	return &piUsage{InputTokens: &input, CachedInputTokens: &cached, OutputTokens: &output}
}

// TestAttributionSyntheticRequestSources pins the AC-1/AC-2 contract with
// KNOWN repeated content: prompt 4000 bytes, three tool outputs (two of
// them byte-identical re-reads of 800 bytes), reported usage per request.
// Source totals must be consistent, unique vs retransmitted content must be
// distinguished, cached reads must survive untouched and the estimation
// error must be explicit.
func TestAttributionSyntheticRequestSources(t *testing.T) {
	cfg := attrTestConfig(t)
	c := newAttributionCollector(cfg, "code", "omlx", "m1", "code-1", 4000)
	c.addNote("tool", 800) // read #1: 800 bytes
	c.add("m1", piUsageBlock(3000, 2000, 100))
	c.addNote("tool", 800) // read #2: SAME 800 bytes again (retransmitted)
	c.add("m2", piUsageBlock(4200, 3000, 120))
	c.addNote("tool", 800) // read #3: identical again
	c.add("m3", piUsageBlock(5400, 4000, 140))

	recs := c.finalize(false, false)
	if len(recs) != 3 {
		t.Fatalf("records = %d, want 3", len(recs))
	}
	first, second, third := recs[0], recs[1], recs[2]

	// Source totals: prompt counted once; tool bytes accumulate per
	// transmission (800, 1600, 2400) — repeated input is counted per send.
	if first.PromptBytes != 4000 || first.ToolOutputBytes != 800 || first.ToolReads != 1 {
		t.Fatalf("first snapshot wrong: %+v", first)
	}
	if second.ToolOutputBytes != 1600 || second.ToolReads != 2 || third.ToolOutputBytes != 2400 || third.ToolReads != 3 {
		t.Fatalf("repeated tool bytes wrong: %+v %+v", second, third)
	}
	// Estimate: (prompt+tools+conversation)/4, explicit tokenizer + ratio.
	wantEst := int64((4000 + 2400) / 4)
	if third.EstimatedInputTokens != wantEst {
		t.Fatalf("estimate = %d, want %d", third.EstimatedInputTokens, wantEst)
	}
	if third.Tokenizer != "char-estimate/v1" || third.BytesPerToken != 4.0 {
		t.Fatalf("estimation basis not recorded: %+v", third)
	}
	// Explicit estimation error vs provider-reported totals (never hidden).
	if third.UsageKnown != true || third.ReportedInput != 5400 {
		t.Fatalf("reported usage not reconciled: %+v", third)
	}
	wantErr := abs64(5400 - third.EstimatedInputTokens)
	if third.EstimateErrorTokens != wantErr || third.UnclassifiedInputTokens != 5400-third.EstimatedInputTokens {
		t.Fatalf("error/unclassified split wrong: %+v", third)
	}
	// Unique vs retransmitted: request 1 has no retransmission; request 3
	// replays the earlier context, so retransmitted > 0 and unique+retx=est.
	if first.RetransmittedTokens != 0 || first.UniqueContentTokens != first.EstimatedInputTokens {
		t.Fatalf("first request must be pure unique content: %+v", first)
	}
	if third.RetransmittedTokens <= 0 || third.UniqueContentTokens+third.RetransmittedTokens != third.EstimatedInputTokens {
		t.Fatalf("unique/retransmitted split wrong: %+v", third)
	}
	// Cached reads pass through untouched (never folded into estimates).
	if third.ReportedCached != 4000 {
		t.Fatalf("cached reads altered: %+v", third)
	}
	// Dedupe: a replayed message ID is dropped, exactly like the usage log.
	c.add("m3", piUsageBlock(5400, 4000, 140))
	if n := len(c.finalize(false, false)); n != 3 {
		t.Fatalf("duplicate replay created a record: %d", n)
	}
}

// TestAttributionUnknownUsageNeverZero: a session that spent tokens without
// the provider reporting usage records ONE explicit unknown record — with
// the measured sources still recorded, never as zero tokens.
func TestAttributionUnknownUsageNeverZero(t *testing.T) {
	cfg := attrTestConfig(t)
	c := newAttributionCollector(cfg, "investigate", "omlx", "m1", "inv-1", 2000)
	c.addNote("tool", 500)
	recs := c.finalize(true, false)
	if len(recs) != 1 {
		t.Fatalf("records = %d, want 1", len(recs))
	}
	r := recs[0]
	if r.UsageKnown {
		t.Fatal("usage must be explicitly unknown")
	}
	if r.EstimatedInputTokens != 0 || r.ReportedInput != 0 {
		t.Fatalf("unknown usage must not fabricate reported/estimated totals: %+v", r)
	}
	if r.PromptBytes != 2000 || r.ToolOutputBytes != 500 || !r.Failed {
		t.Fatalf("measured sources/failed flag lost: %+v", r)
	}
}

// TestAttributionCompactionRetryFacts: compaction and retry events are
// counted as bounded facts on every record of the session.
func TestAttributionCompactionRetryFacts(t *testing.T) {
	cfg := attrTestConfig(t)
	c := newAttributionCollector(cfg, "code", "omlx", "m1", "code-2", 1000)
	c.addNote("compaction", 0)
	c.addNote("retry", 0)
	c.add("m1", piUsageBlock(1000, 0, 50))
	recs := c.finalize(false, false)
	if recs[0].Compactions != 1 || recs[0].Retries != 1 {
		t.Fatalf("compaction/retry facts lost: %+v", recs[0])
	}
}

// TestAttributionReportRanking pins AC-3: per-stage and per-project hotspot
// ranking by estimated input; missing usage counted, never zero.
func TestAttributionReportRanking(t *testing.T) {
	recs := []AttributionRecord{
		{EventKey: "a1", Role: "code", Project: "alpha", EstimatedInputTokens: 5000, ReportedInput: 5000, UsageKnown: true, ReportedCached: 3000, RetransmittedTokens: 1000},
		{EventKey: "a2", Role: "code", Project: "beta", EstimatedInputTokens: 4000, ReportedInput: 4000, UsageKnown: true},
		{EventKey: "a3", Role: "review", Project: "alpha", EstimatedInputTokens: 2000, UsageKnown: false}, // unknown
		{EventKey: "a4", Role: "review", Project: "", EstimatedInputTokens: 1000, UsageKnown: false},
	}
	rep := BuildAttributionReport(recs)
	if len(rep.ByRole) != 2 || rep.ByRole[0].Key != "code" {
		t.Fatalf("role ranking wrong: %+v", rep.ByRole)
	}
	if rep.ByRole[0].EstimatedInputTokens != 9000 || rep.ByRole[1].UnknownUsageRecords != 2 {
		t.Fatalf("role aggregation wrong: %+v", rep.ByRole)
	}
	if len(rep.ByProject) != 3 || rep.ByProject[0].Key != "alpha" || rep.ByProject[2].Key != "(unattributed)" {
		t.Fatalf("project ranking wrong: %+v", rep.ByProject)
	}
	// Unknown usage records contribute zero reported tokens but are counted.
	alpha := rep.ByProject[0]
	if alpha.ReportedInputTokens != 5000 || alpha.Records != 2 || alpha.UnknownUsageRecords != 1 {
		t.Fatalf("alpha aggregation wrong: %+v", alpha)
	}
	out := FormatAttributionReport(rep)
	for _, want := range []string{"by role", "by project", "unknown-usage=1", "never reported as zero", "retransmitted"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	// Determinism.
	if FormatAttributionReport(BuildAttributionReport(recs)) != out {
		t.Fatal("attribution report not deterministic")
	}
}

// TestAttributionLedgerRoundTrip: records persist to attribution.jsonl,
// dedupe by EventKey on re-append, and malformed lines are skipped.
func TestAttributionLedgerRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.TokenAttribution = true
	now := time.Now().UTC().Truncate(time.Millisecond)
	recs := []AttributionRecord{
		{EventKey: "x1", Role: "code", Project: "alpha", Timestamp: now, UsageKnown: true, EstimatedInputTokens: 100},
		{EventKey: "x2", Role: "review", Project: "alpha", Timestamp: now, UsageKnown: false},
	}
	if n := RecordAttribution(cfg, recs); n != 2 {
		t.Fatalf("recorded = %d, want 2", n)
	}
	// Re-append: both keys already present → nothing new.
	if n := RecordAttribution(cfg, recs); n != 0 {
		t.Fatalf("re-recorded = %d, want 0", n)
	}
	path := AttributionLogPath(cfg)
	line, merr := json.Marshal(recs[0])
	if merr != nil {
		t.Fatal(merr)
	}
	if err := os.WriteFile(path, append([]byte("not json\n"), line...), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAttribution(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].EventKey != "x1" {
		t.Fatalf("round trip wrong: %+v", loaded)
	}
	// Opt-out: nothing is written when the flag is off.
	off := testConfig(t.TempDir())
	if n := RecordAttribution(off, recs); n != 0 {
		t.Fatalf("opt-out recorded %d records", n)
	}
	if _, err := os.Stat(filepath.Join(off.StateDir, "attribution.jsonl")); !os.IsNotExist(err) {
		t.Fatal("opt-out must not create attribution.jsonl")
	}
	// Missing file loads empty, never fails.
	got, err := LoadAttribution(filepath.Join(dir, "nope.jsonl"))
	if err != nil || len(got) != 0 {
		t.Fatalf("missing ledger: %v %+v", err, got)
	}
}
