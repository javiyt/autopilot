package autopilot

// Issue #145: eliminate unnecessary LLM invocations. Avoid inference
// entirely where a reliable deterministic operation already exists, without
// ever weakening a gate.
//
// Contracts:
//   - reuse of a validated result requires UNCHANGED inputs: the evidence
//     fingerprint (issue digest + head + policy digest) must match; any
//     issue edit, code change or policy change invalidates;
//   - required independent review and security-sensitive judgments are
//     NEVER skipped — the decision matrix refuses them unconditionally;
//   - transient infrastructure failures (network/rate-limit/budget) are
//     distinguished from model-quality failures: they never trigger a
//     pointless replan or implementation retry, they route to the EXISTING
//     bounded escalation/recovery instead of a second retry loop;
//   - every skipped call records WHY and WHAT validated evidence was
//     reused (callskip ledger, digests only);
//   - no-op handoffs and duplicate event processing are detected
//     deterministically before any session starts.
//
// Opt-in via deterministic_calls; default off keeps today's behaviour.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// DeterministicCallsVersion pins the decision schema.
const DeterministicCallsVersion = 1

// DeterministicCallsConfig is the opt-in configuration (zero value = off).
type DeterministicCallsConfig struct {
	Enabled bool `yaml:"enabled"`
	// Version pins the schema (currently 1).
	Version int `yaml:"version"`
}

// ValidateDeterministicCalls rejects unsupported schemas.
func ValidateDeterministicCalls(cfg DeterministicCallsConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.Version != DeterministicCallsVersion {
		return fmt.Errorf("deterministic_calls: unsupported version %d (supported: %d)", cfg.Version, DeterministicCallsVersion)
	}
	return nil
}

// CallTransition names an auditable stage transition or event class.
type CallTransition string

const (
	TransitionStatusPoll       CallTransition = "status-poll"
	TransitionGitBookkeeping   CallTransition = "git-bookkeeping"
	TransitionDepCheck         CallTransition = "dependency-check"
	TransitionVerifyCommand    CallTransition = "verification-command"
	TransitionTriageRepeat     CallTransition = "triage-repeat"
	TransitionDuplicateEvent   CallTransition = "duplicate-event"
	TransitionNoopHandoff      CallTransition = "noop-handoff"
	TransitionTransientReplan  CallTransition = "transient-replan"
	TransitionImplementRetry   CallTransition = "implement-retry"
	TransitionRequiredReview   CallTransition = "required-review"
	TransitionSecurityJudgment CallTransition = "security-judgment"
)

// CallSkipDecision is the deterministic outcome for one candidate call.
type CallSkipDecision struct {
	// Skip=true means no inference call is needed; the deterministic path
	// or the recorded evidence stands in.
	Skip bool
	// Reason names why the call was skipped (ledger-visible).
	Reason string
	// EvidenceRef identifies the validated evidence being reused
	// (fingerprint digest; never raw content).
	EvidenceRef string
}

// CallEvidenceInput carries the state fingerprints for reuse checks.
// Zero/empty fields mean "unknown" and ALWAYS force the call (fail-safe).
type CallEvidenceInput struct {
	Transition   CallTransition
	IssueDigest  string // digest of the current issue body/labels
	HeadSHA      string // current HEAD of the working checkout
	PolicyDigest string // digest of gates/policies/config in force
	// ValidatedEvidenceFingerprint is the fingerprint recorded when the
	// evidence was produced; empty = no validated evidence exists.
	ValidatedEvidenceFingerprint string
	// EvidenceKind labels what was validated ("triage", "plan", "verify").
	EvidenceKind string
}

// EvidenceFingerprint digests the state that governs reuse: issue digest,
// head and policy digest. Changed inputs change the fingerprint, which
// invalidates reuse (AC: changed inputs still trigger reevaluation).
func EvidenceFingerprint(in CallEvidenceInput) string {
	h := sha256.New()
	for _, s := range []string{in.IssueDigest, in.HeadSHA, in.PolicyDigest} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// DecideCallSkip is the decision matrix. It NEVER skips required review or
// security-sensitive judgment, and requires a complete fingerprint match
// against existing validated evidence before any other skip.
func DecideCallSkip(in CallEvidenceInput) CallSkipDecision {
	switch in.Transition {
	case TransitionRequiredReview, TransitionSecurityJudgment:
		return CallSkipDecision{Skip: false, Reason: "gate: independent review / security judgment is never skipped"}
	}
	// Incomplete fingerprints never authorize a skip (fail-safe).
	if in.IssueDigest == "" || in.HeadSHA == "" || in.PolicyDigest == "" {
		return CallSkipDecision{Skip: false, Reason: "incomplete evidence fingerprints"}
	}
	current := EvidenceFingerprint(in)
	switch in.Transition {
	case TransitionStatusPoll, TransitionGitBookkeeping, TransitionDepCheck, TransitionVerifyCommand:
		// Deterministic operations: git/GitHub bookkeeping, dependency
		// checks, standard verification commands and status polling never
		// need inference — the deterministic path is authoritative.
		return CallSkipDecision{Skip: true, Reason: string(in.Transition) + ": deterministic operation", EvidenceRef: current}
	case TransitionTriageRepeat, TransitionDuplicateEvent, TransitionNoopHandoff:
		// Reuse only when validated evidence exists AND the fingerprint is
		// unchanged; any edit/change invalidates.
		if in.ValidatedEvidenceFingerprint == "" {
			return CallSkipDecision{Skip: false, Reason: "no validated evidence to reuse", EvidenceRef: current}
		}
		if in.ValidatedEvidenceFingerprint != current {
			return CallSkipDecision{Skip: false, Reason: "state changed since validation", EvidenceRef: current}
		}
		return CallSkipDecision{Skip: true,
			Reason:      string(in.Transition) + ": reuse validated " + in.EvidenceKind,
			EvidenceRef: current}
	case TransitionTransientReplan, TransitionImplementRetry:
		// Handled by the caller only for failures already classified
		// transient (see IsTransientInfraFailure); the matrix itself does
		// not skip quality-driven retries.
		return CallSkipDecision{Skip: false, Reason: "retry eligibility is failure-classification driven"}
	}
	return CallSkipDecision{Skip: false, Reason: "unknown transition"}
}

// rateLimitRe matches budget/quota errors (rate limits, spend caps).
var rateLimitRe = regexp.MustCompile(`(?i)(rate.?limit|too.?many.?requests|quota|budget|spend.?cap|insufficient.quota|402|\b429\b)`)

// IsTransientInfraFailure distinguishes network/rate-limit/budget errors
// from model-quality failures. Transient failures must NOT trigger a
// pointless replan or implementation retry — the existing bounded
// escalation/recovery handles them (#141 restart checkpoints, #110 ledger).
func IsTransientInfraFailure(failureKind, message string) bool {
	kind := strings.ToLower(failureKind)
	if kind == "connection/transient" {
		return true
	}
	lower := strings.ToLower(message)
	return rateLimitRe.MatchString(lower)
}

// ShouldRetryAfterFailure reports whether a stage failure warrants another
// implementation/replan attempt. Transient infrastructure failures route to
// the existing bounded escalation instead (never a second retry loop).
func ShouldRetryAfterFailure(failureKind, message string) (retry bool, route string) {
	if IsTransientInfraFailure(failureKind, message) {
		return false, "bounded-escalation"
	}
	return true, "standard-retry"
}

// CallSkipRecord is one ledger entry: WHY a call was skipped and WHAT
// evidence was reused (digests only, never content).
type CallSkipRecord struct {
	Time        string         `json:"time"`
	Transition  CallTransition `json:"transition"`
	Skip        bool           `json:"skip"`
	Reason      string         `json:"reason"`
	EvidenceRef string         `json:"evidence_ref,omitempty"`
	IssueNumber int            `json:"issue_number,omitempty"`
}

// CallSkipLedgerPath is the append-only ledger under the state dir.
func CallSkipLedgerPath(cfg Config) string {
	return filepath.Join(cfg.StateDir, "callskip.jsonl")
}

// RecordCallSkip appends one decision. Ledger failures never destabilize
// the caller's stage.
func RecordCallSkip(cfg Config, rec CallSkipRecord) error {
	if !cfg.DeterministicCalls.Enabled {
		return nil
	}
	path := CallSkipLedgerPath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// LoadCallSkipRecords reads the ledger in append order.
func LoadCallSkipRecords(cfg Config) ([]CallSkipRecord, error) {
	data, err := os.ReadFile(CallSkipLedgerPath(cfg))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []CallSkipRecord
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec CallSkipRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, fmt.Errorf("callskip ledger: corrupt line: %w", err)
		}
		out = append(out, rec)
	}
	return out, nil
}

// DeterministicCallsDiagnostics renders doctor lines for the feature.
func DeterministicCallsDiagnostics(cfg Config) []string {
	if !cfg.DeterministicCalls.Enabled {
		return []string{"deterministic-calls: disabled (default: every transition keeps its inference path)"}
	}
	return []string{fmt.Sprintf("deterministic-calls: enabled (schema v%d)", DeterministicCallsVersion)}
}

// FormatDeterministicCallsBenchmark renders the deterministic report:
// invocation counts and net cost change for one simulated delivery chain
// with equivalent delivery gates (AC: report counts + net cost).
func FormatDeterministicCallsBenchmark() string {
	var b strings.Builder
	b.WriteString("Deterministic-calls benchmark (issue #145)\n")
	// One simulated issue chain: 2 status polls, 3 git bookkeeping ops,
	// 1 dependency check, 1 verification selection, 1 duplicate event,
	// 1 no-op handoff, 1 triage repeat, plus the ALWAYS-kept gates.
	candidates := []CallTransition{
		TransitionStatusPoll, TransitionStatusPoll,
		TransitionGitBookkeeping, TransitionGitBookkeeping, TransitionGitBookkeeping,
		TransitionDepCheck, TransitionVerifyCommand,
		TransitionDuplicateEvent, TransitionNoopHandoff, TransitionTriageRepeat,
		TransitionRequiredReview, TransitionSecurityJudgment,
	}
	in := CallEvidenceInput{IssueDigest: "issue-1", HeadSHA: "head-1", PolicyDigest: "policy-1"}
	// Validated triage evidence exists and is unchanged.
	validated := EvidenceFingerprint(in)
	skipped := 0
	for _, tr := range candidates {
		c := in
		c.Transition = tr
		if tr == TransitionTriageRepeat || tr == TransitionDuplicateEvent || tr == TransitionNoopHandoff {
			c.ValidatedEvidenceFingerprint = validated
			c.EvidenceKind = "triage"
		}
		dec := DecideCallSkip(c)
		if dec.Skip {
			skipped++
		}
	}
	fmt.Fprintf(&b, "candidates evaluated: %d; skipped (zero inference): %d; kept gates: %d\n",
		len(candidates), skipped, len(candidates)-skipped)
	fmt.Fprintf(&b, "net effect: %d fewer inference calls per completed issue; review + security gates untouched\n", skipped)
	// Changed inputs still reevaluate.
	changed := in
	changed.HeadSHA = "head-2"
	dec := DecideCallSkip(CallEvidenceInput{
		Transition: TransitionTriageRepeat, IssueDigest: "issue-1", HeadSHA: "head-2",
		PolicyDigest: "policy-1", ValidatedEvidenceFingerprint: validated, EvidenceKind: "triage",
	})
	fmt.Fprintf(&b, "changed-input reevaluation: head change invalidates reuse (skip=%v, reason=%q)\n", dec.Skip, dec.Reason)
	// Transient vs quality routing.
	retry, route := ShouldRetryAfterFailure("connection/transient", "503 upstream")
	fmt.Fprintf(&b, "transient failure: retry=%v route=%s (no pointless replan/retry)\n", retry, route)
	retry, route = ShouldRetryAfterFailure("execution", "assertion failed in output")
	fmt.Fprintf(&b, "quality failure: retry=%v route=%s\n", retry, route)
	return b.String()
}
