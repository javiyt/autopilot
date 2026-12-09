package autopilot

// Bounded model escalation (issue #113, integrating #75 and the existing
// review/CI logic): routine work stays on inexpensive models; an
// EXPLICITLY configured escalation chain may promote to a stronger model
// when validated failure evidence warrants it.
//
// Deterministic triggers only — infrastructure/provider failures NEVER
// escalate (they belong to the outage wait path):
//   - repeated validated failures in the phase (code-fix Attempts >=
//     min_failures);
//   - structured review rejection (review rounds >= min_failures);
//   - exhausted context (OOM episode, s.OOMCount >= 1).
//
// Bounds: chain length caps the model progression, max_attempts caps the
// number of escalated sessions per issue per role, and max_incremental_usd
// caps the recorded incremental spend. Escalation to paid cloud models is
// opt-in (an empty chain disables everything) and passes the SAME budget
// admission (#110) and project consent (#112) rules — the router and the
// request-boundary gate are never bypassed. Escalation never bypasses
// checks or weakens tests: it only changes WHICH model executes the same
// work with the same gates.

import (
	"fmt"
	"log"
	"time"
)

// escalationDefaults are the production bounds (table-shrinkable in tests
// via explicit config values).
const (
	defaultEscalationMaxAttempts = 2
	defaultEscalationMinFailures = 2
)

// EscalationRecord is the durable per-role escalation state (issue #113):
// why it happened, how many escalated sessions ran and what they cost.
type EscalationRecord struct {
	Attempts       int     `json:"attempts"`
	Model          string  `json:"model,omitempty"`
	LastReason     string  `json:"last_reason,omitempty"`
	IncrementalUSD float64 `json:"incremental_usd,omitempty"`
	// ExhaustedNotified dedupes the operator notification on exhaustion.
	ExhaustedNotified bool `json:"exhausted_notified,omitempty"`
}

// PlanEscalation decides (deterministically) whether the role's next
// session escalates. class is the failure class of the most recent evidence
// (issue #6 classification): only Execution and OOM are quality signals —
// infrastructure failures (remote-outage) never escalate.
//
// Returns the escalated model id, the updated record, a human-readable
// reason and ok. ok=false with a reason means escalation is disabled,
// untriggered, exhausted, unaffordable, unauthorized or incompatible with
// the role's candidate routing.
func PlanEscalation(cfg Config, s State, role string, class FailureClass) (string, EscalationRecord, string, bool) {
	profile, ok := cfg.Models[role]
	if !ok || profile.Escalation == nil || len(profile.Escalation.Chain) == 0 {
		return "", EscalationRecord{}, "escalation not configured for role", false
	}
	esc := profile.Escalation
	maxAttempts := esc.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultEscalationMaxAttempts
	}
	minFailures := esc.MinFailures
	if minFailures <= 0 {
		minFailures = defaultEscalationMinFailures
	}
	// Distinguish infrastructure/provider failures from quality failures.
	switch class {
	case FailureExecution, FailureOOM:
	default:
		return "", EscalationRecord{}, fmt.Sprintf("failure class %q is infrastructure, not quality: no escalation", class), false
	}
	// Deterministic trigger evaluation.
	triggered, triggerReason := escalationTriggered(s, role, minFailures)
	if !triggered {
		return "", EscalationRecord{}, "no escalation trigger: " + triggerReason, false
	}
	rec := EscalationRecord{}
	if old, ok := s.Escalations[role]; ok && old != nil {
		rec = *old
	}
	if rec.Attempts >= maxAttempts {
		return "", rec, fmt.Sprintf("escalation attempts exhausted (%d of %d)", rec.Attempts, maxAttempts), false
	}
	if esc.MaxIncrementalUSD > 0 && rec.IncrementalUSD >= esc.MaxIncrementalUSD {
		return "", rec, fmt.Sprintf("escalation blocked: incremental spend %.2f USD reached the cap %.2f USD", rec.IncrementalUSD, esc.MaxIncrementalUSD), false
	}
	model := esc.Chain[min(rec.Attempts, len(esc.Chain)-1)]
	// Candidate routing (issue #112): when the role routes through the
	// catalog candidate list, the escalated model must be one of the
	// candidates — and cloud candidates must stay authorized (#112 consent,
	// #110 budget admission applies at the request boundary as always).
	if len(profile.Candidates) > 0 {
		found := false
		for _, c := range profile.Candidates {
			if c.Model != model {
				continue
			}
			found = true
			if prov, known := providerByName(cfg.Inference.Providers, c.Provider); known && prov.Kind == "cloud" && !cfg.CloudProviderAllowed(c.Provider) {
				return "", rec, fmt.Sprintf("escalation blocked: cloud candidate %q is not authorized for this project", c.Provider), false
			}
		}
		if !found {
			return "", rec, fmt.Sprintf("escalation blocked: model %q is not in the role's candidate list", model), false
		}
	} else if !containsString(cfg.AllowedModels, model) {
		// Legacy routing: the allowlist gate applies (same gate /use uses).
		return "", rec, fmt.Sprintf("escalation blocked: model %q is not in allowed_models", model), false
	}
	rec.Attempts++
	rec.Model = model
	rec.LastReason = triggerReason
	return model, rec, triggerReason, true
}

// escalationTriggered evaluates the deterministic trigger counters.
func escalationTriggered(s State, role string, minFailures int) (bool, string) {
	if s.OOMCount >= 1 {
		return true, fmt.Sprintf("exhausted context (OOM count %d)", s.OOMCount)
	}
	if role == "review" && s.ReviewRounds >= minFailures {
		return true, fmt.Sprintf("structured review rejection (%d rounds)", s.ReviewRounds)
	}
	if n := s.Attempts[s.Phase]; n >= minFailures {
		return true, fmt.Sprintf("repeated validated failures in %q (%d attempts)", s.Phase, n)
	}
	return false, "counters below thresholds"
}

// usageCostSinceUSD sums the recorded USD cost of usage events for the role
// at or after since (the escalated session start). Unreadable usage is
// reported as 0 with the caller treating unknown spend conservatively via
// the attempt bound (the chain and max_attempts still cap exposure).
func usageCostSinceUSD(cfg Config, role string, since time.Time) float64 {
	if cfg.StateDir == "" {
		return 0
	}
	records, err := LoadUsage(UsageLogPath(cfg))
	if err != nil {
		log.Printf("escalation: usage log unavailable for cost bound: %v", err)
		return 0
	}
	var in []UsageRecord
	for _, r := range records {
		if r.Role == role && !r.Timestamp.Before(since) {
			in = append(in, r)
		}
	}
	summary := SummarizeUsage(in)
	return float64(summary.CostNanos["USD"]) / 1e9
}

// EscalationExhausted reports whether the record hit the attempt bound and
// the operator has not been notified yet (notification dedup).
func EscalationExhausted(rec EscalationRecord, cfgMax int) bool {
	return rec.Attempts >= cfgMax && !rec.ExhaustedNotified
}

// validateReports checks the reporting configuration (issue #114): the
// daily summary must have a parseable time and a valid IANA zone when
// enabled (DST handled by the zone database).
func validateReports(cfg Config) error {
	ds := cfg.Reports.DailySummary
	if !ds.Enabled {
		return nil
	}
	if _, err := time.Parse("15:04", ds.Time); err != nil {
		return fmt.Errorf("reports.daily_summary.time %q is not HH:MM", ds.Time)
	}
	if _, err := time.LoadLocation(ds.Timezone); err != nil {
		return fmt.Errorf("reports.daily_summary.timezone %q is not a valid IANA zone", ds.Timezone)
	}
	return nil
}

// validateEscalation checks the escalation configuration of one profile:
// bounds and (for legacy roles) the allowed_models gate — escalation never
// promotes to a model the operator did not allow.
func validateEscalation(profile ModelProfile, where string) error {
	esc := profile.Escalation
	if esc == nil {
		return nil
	}
	if len(esc.Chain) == 0 {
		return fmt.Errorf("%s escalation: chain must not be empty when escalation is configured", where)
	}
	for _, m := range esc.Chain {
		if m == "" {
			return fmt.Errorf("%s escalation: chain entries must be non-empty model ids", where)
		}
	}
	if esc.MaxAttempts < 0 {
		return fmt.Errorf("%s escalation: max_attempts must not be negative", where)
	}
	if esc.MinFailures < 0 {
		return fmt.Errorf("%s escalation: min_failures must not be negative", where)
	}
	if esc.MaxIncrementalUSD < 0 {
		return fmt.Errorf("%s escalation: max_incremental_usd must not be negative", where)
	}
	for i := 0; i < len(esc.Chain); i++ {
		for j := i + 1; j < len(esc.Chain); j++ {
			if esc.Chain[i] == esc.Chain[j] {
				return fmt.Errorf("%s escalation: chain contains duplicate model %q", where, esc.Chain[i])
			}
		}
	}
	return nil
}

// recOf copies the state record for a role (zero value when absent).
func recOf(s State, role string) EscalationRecord {
	if r, ok := s.Escalations[role]; ok && r != nil {
		return *r
	}
	return EscalationRecord{}
}
