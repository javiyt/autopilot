package autopilot

import (
	"os"
	"strings"
	"testing"
)

func enabledCallSkipConfig(dir string) Config {
	cfg := testConfig(dir)
	cfg.DeterministicCalls = DeterministicCallsConfig{Enabled: true, Version: DeterministicCallsVersion}
	return cfg
}

func TestCallSkipGatesNeverSkipped(t *testing.T) {
	for _, tr := range []CallTransition{TransitionRequiredReview, TransitionSecurityJudgment} {
		dec := DecideCallSkip(CallEvidenceInput{
			Transition: tr, IssueDigest: "i", HeadSHA: "h", PolicyDigest: "p",
			ValidatedEvidenceFingerprint: EvidenceFingerprint(CallEvidenceInput{IssueDigest: "i", HeadSHA: "h", PolicyDigest: "p"}),
			EvidenceKind:                 "verified",
		})
		if dec.Skip {
			t.Fatalf("%s must NEVER be skipped", tr)
		}
	}
}

func TestCallSkipDeterministicTransitions(t *testing.T) {
	for _, tr := range []CallTransition{TransitionStatusPoll, TransitionGitBookkeeping, TransitionDepCheck, TransitionVerifyCommand} {
		dec := DecideCallSkip(CallEvidenceInput{Transition: tr, IssueDigest: "i", HeadSHA: "h", PolicyDigest: "p"})
		if !dec.Skip {
			t.Fatalf("%s must be deterministic (zero inference): %+v", tr, dec)
		}
		if dec.Reason == "" {
			t.Fatalf("%s must carry a ledger-visible reason", tr)
		}
	}
}

func TestCallSkipEvidenceReuseAndInvalidation(t *testing.T) {
	base := CallEvidenceInput{IssueDigest: "issue-1", HeadSHA: "head-1", PolicyDigest: "policy-1"}
	validated := EvidenceFingerprint(base)
	// No validated evidence => call happens.
	dec := DecideCallSkip(CallEvidenceInput{Transition: TransitionTriageRepeat, IssueDigest: base.IssueDigest, HeadSHA: base.HeadSHA, PolicyDigest: base.PolicyDigest})
	if dec.Skip || dec.Reason != "no validated evidence to reuse" {
		t.Fatalf("missing evidence must force the call: %+v", dec)
	}
	// Validated + unchanged => skip with evidence ref.
	in := base
	in.Transition = TransitionTriageRepeat
	in.ValidatedEvidenceFingerprint = validated
	in.EvidenceKind = "triage"
	dec = DecideCallSkip(in)
	if !dec.Skip || dec.EvidenceRef != validated || !strings.Contains(dec.Reason, "triage") {
		t.Fatalf("validated reuse must skip: %+v", dec)
	}
	// Issue edit / code change / policy change all invalidate.
	for name, mutate := range map[string]func(*CallEvidenceInput){
		"issue-edit":    func(i *CallEvidenceInput) { i.IssueDigest = "issue-2" },
		"code-change":   func(i *CallEvidenceInput) { i.HeadSHA = "head-2" },
		"policy-change": func(i *CallEvidenceInput) { i.PolicyDigest = "policy-2" },
	} {
		mutated := in
		mutate(&mutated)
		if dec := DecideCallSkip(mutated); dec.Skip {
			t.Fatalf("%s must invalidate reuse", name)
		}
	}
	// Incomplete fingerprints never authorize a skip (fail-safe).
	if dec := DecideCallSkip(CallEvidenceInput{Transition: TransitionStatusPoll, IssueDigest: "i"}); dec.Skip {
		t.Fatal("incomplete fingerprints must not skip")
	}
}

func TestCallSkipTransientVsQualityRouting(t *testing.T) {
	if !IsTransientInfraFailure("connection/transient", "connection reset by peer") {
		t.Fatal("connection failures are transient")
	}
	if !IsTransientInfraFailure("execution", "HTTP 429 too many requests") {
		t.Fatal("rate limits are transient")
	}
	if !IsTransientInfraFailure("execution", "cloud budget exhausted for today") {
		t.Fatal("budget errors are transient")
	}
	if IsTransientInfraFailure("execution", "the model produced failing assertions") {
		t.Fatal("quality failures are not transient")
	}
	// Transient => bounded escalation, NO second retry loop.
	if retry, route := ShouldRetryAfterFailure("connection/transient", "502"); retry || route != "bounded-escalation" {
		t.Fatalf("transient routing wrong: retry=%v route=%s", retry, route)
	}
	if retry, route := ShouldRetryAfterFailure("execution", "compile error in generated code"); !retry || route != "standard-retry" {
		t.Fatalf("quality routing wrong: retry=%v route=%s", retry, route)
	}
}

func TestCallSkipLedgerRoundTrip(t *testing.T) {
	cfg := enabledCallSkipConfig(t.TempDir())
	for _, rec := range []CallSkipRecord{
		{Time: "t1", Transition: TransitionStatusPoll, Skip: true, Reason: "status-poll: deterministic operation", EvidenceRef: "abc", IssueNumber: 145},
		{Time: "t2", Transition: TransitionRequiredReview, Skip: false, Reason: "gate"},
	} {
		if err := RecordCallSkip(cfg, rec); err != nil {
			t.Fatal(err)
		}
	}
	recs, err := LoadCallSkipRecords(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].IssueNumber != 145 || recs[1].Skip {
		t.Fatalf("round trip wrong: %+v", recs)
	}
	// Disabled: no writes.
	dir := t.TempDir()
	off := testConfig(dir)
	if err := RecordCallSkip(off, CallSkipRecord{Time: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(CallSkipLedgerPath(off)); !os.IsNotExist(err) {
		t.Fatal("disabled config must not write the ledger")
	}
}

func TestCallSkipValidationAndDiagnostics(t *testing.T) {
	if err := ValidateDeterministicCalls(DeterministicCallsConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDeterministicCalls(DeterministicCallsConfig{Enabled: true, Version: 99}); err == nil {
		t.Fatal("unsupported version must fail")
	}
	cfg := enabledCallSkipConfig(t.TempDir())
	if !strings.Contains(DeterministicCallsDiagnostics(cfg)[0], "enabled") {
		t.Fatal("enabled diagnostics wrong")
	}
	if !strings.Contains(DeterministicCallsDiagnostics(testConfig(t.TempDir()))[0], "disabled") {
		t.Fatal("disabled diagnostics wrong")
	}
}

func TestCallSkipBenchmarkDeterministic(t *testing.T) {
	a := FormatDeterministicCallsBenchmark()
	b := FormatDeterministicCallsBenchmark()
	if a != b {
		t.Fatal("benchmark must be deterministic")
	}
	for _, want := range []string{"skipped (zero inference)", "review + security gates untouched", "invalidates reuse", "bounded-escalation"} {
		if !strings.Contains(a, want) {
			t.Fatalf("benchmark missing %q:\n%s", want, a)
		}
	}
}
