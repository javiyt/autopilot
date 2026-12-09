package autopilot

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Research-required gates and operator alerts (issue #64 — phase 3:
// supervisor integration).
//
// Some tasks depend on EXTERNAL CONTRACTS (third-party API behavior, vendor
// documentation, upstream versions) that cannot be verified from the
// repository alone. The investigation stage reports STATUS: RESEARCH_REQUIRED
// for those issues; the supervisor then:
//
//   - stamps every handoff manifest with an explicit research status
//     (Handoff.Research): "required-verified" when verified web research
//     evidence exists, "required-missing" when it does not, or "degraded"
//     when optional research hit a provider failure. A research-required
//     handoff WITHOUT evidence is never green;
//   - blocks the publish phase while a research-required issue has no
//     loadable research evidence anywhere in the run's attempt tree
//     (all-provider failure produces no evidence — #63 — so publication of
//     an unverified external contract is impossible by construction);
//   - reports provider failures to the operator over Telegram exactly once
//     per failure episode (deduplicated) with actionable redacted
//     diagnostics, and announces the recovery once (the gate then resumes
//     automatically once evidence exists).
//
// Security and merge invariants (#49): the gate never bypasses review, CI
// or merge — it only ADDS a blocking condition before publication. Alert
// messages carry provider names and failure classes only, with known
// operator secret values redacted (redactSecrets) — never credentials,
// query text or fetched content. Everything is additive and default-off:
// with web_research disabled, or without the RESEARCH_REQUIRED marker,
// behavior is byte-identical to pre-#64.

const (
	// researchHandoffVerified is the handoff research status of a
	// research-required phase whose evidence exists (green).
	researchHandoffVerified = "required-verified"
	// researchHandoffMissing is the handoff research status of a
	// research-required phase WITHOUT loadable evidence — never green;
	// the publish gate blocks on it.
	researchHandoffMissing = "required-missing"
	// researchHandoffDegraded is the handoff research status of an optional
	// research run that hit a provider failure: the pipeline proceeds, but
	// the degradation is recorded explicitly.
	researchHandoffDegraded = "degraded"
)

// decideResearchHandoff is the pure gate decision for one handoff:
// required+no evidence never proceeds (and is never green); required+
// evidence proceeds as verified; optional research with a provider failure
// proceeds but is explicitly degraded; everything else carries no research
// status. Returns the handoff research status ("" = field omitted) and
// whether the handoff may proceed green.
func decideResearchHandoff(required, hasEvidence, degraded bool) (status string, proceed bool) {
	switch {
	case required && !hasEvidence:
		return researchHandoffMissing, false
	case required:
		return researchHandoffVerified, true
	case degraded:
		return researchHandoffDegraded, true
	default:
		return "", true
	}
}

// runHasResearchEvidence reports whether the run produced at least one
// loadable research evidence file anywhere in the issue's attempt tree
// (any delivery stage). Evidence is written only by SUCCESSFUL research
// requests (#63), so an all-provider failure leaves the tree empty and the
// research-required gate stays closed.
func (a *App) runHasResearchEvidence(issueNumber int) bool {
	if issueNumber <= 0 {
		return false
	}
	for _, stage := range deliveryStages {
		if !safeEvidencePhaseName(stage) {
			continue
		}
		if _, _, ok := latestResearchEvidence(a.artifact(issueNumber, strings.Join([]string{"attempts", stage}, "/"))); ok {
			return true
		}
	}
	return false
}

// researchGateError is the publish-phase gate (issue #64): a research-
// required issue with NO loadable research evidence blocks publication —
// the external contract stays unverified, and publishing it would violate
// the #49 invariant that essential unverified contracts block publication.
// Returns nil (never blocks) when web research is disabled, the issue was
// not marked research-required, or evidence exists (recovery: once a
// research-capable session records evidence, the gate opens and the
// blocked publish resumes). The gate never touches review/CI/merge
// semantics; it only adds a blocking condition BEFORE publication.
func (a *App) researchGateError(s State) error {
	if !s.ResearchRequired || !a.cfg.WebResearch.Enabled {
		return nil
	}
	if a.runHasResearchEvidence(s.Issue.Number) {
		return nil
	}
	return fmt.Errorf("research-required gate: the investigation marked issue #%d as depending on external contracts, but this run produced NO verified web research evidence (all providers may have failed); publication is blocked until a research-capable session records evidence", s.Issue.Number)
}

// researchRequestFailed reports whether a sidecar research request failed
// outright: a router error, or a report with zero results AND at least one
// failure entry. An empty-but-successful search (zero hits, no failures) is
// NOT a provider failure.
func researchRequestFailed(report *ResearchReport, err error) bool {
	if err != nil {
		return true
	}
	if report == nil {
		return true
	}
	if len(report.Results) > 0 || len(report.Docs) > 0 {
		return false
	}
	return len(report.Failures) > 0
}

// researchAlertState is the persisted dedup state of the provider-failure
// alert episode (State fields, additive omitempty).
type researchAlertState struct {
	Notified bool      // an offline-transition message was already sent
	Since    time.Time // episode start (zero outside an episode)
	Degraded bool      // an optional-research degradation is in effect
}

// researchAlertDecision is the pure dedup outcome for one request result.
type researchAlertDecision struct {
	Notify  bool
	Message string
	State   researchAlertState
}

// decideResearchAlert is the pure notification/dedup logic (mirrors
// decideOutage, issue #6): the failure transition notifies exactly once per
// episode; subsequent failures stay silent (dedup); the first success
// after an episode notifies the recovery once and resets the episode so a
// future failure notifies again. now is injected for deterministic tests.
func decideResearchAlert(prev researchAlertState, failed bool, diag string, now time.Time) researchAlertDecision {
	if failed {
		if prev.Notified {
			// Dedup: one message per episode, never a per-request flood.
			return researchAlertDecision{State: prev}
		}
		msg := "⚠️ Web research provider failure"
		if diag != "" {
			msg += ": " + diag
		}
		msg += " — further failures stay silent until providers recover. Run the web doctor (autopilot doctor) for per-provider status and remediation."
		return researchAlertDecision{
			Notify:  true,
			Message: msg,
			State:   researchAlertState{Notified: true, Since: now, Degraded: true},
		}
	}
	if prev.Notified {
		since := "an earlier window"
		if !prev.Since.IsZero() {
			since = outageElapsed(prev.Since, now) + " ago"
		}
		return researchAlertDecision{
			Notify:  true,
			Message: "✅ Web research providers recovered (" + since + "); research-required gates resume on the next recorded evidence.",
			State:   researchAlertState{},
		}
	}
	return researchAlertDecision{State: prev}
}

// researchFailureAlerts is the per-session notifier wired into the research
// sidecar. It dedups provider-failure notifications over Telegram
// (issue #64): one failure message per episode, one recovery message, and
// redacted actionable diagnostics (provider=class pairs, never credentials,
// query text or fetched content). The dedup state is in-memory for the
// session and mirrored to the persisted State fields when an App is
// attached, so a supervisor restart keeps the episode (no duplicate alert).
// A nil *researchFailureAlerts is the disabled state (no App, no alerts) —
// every method is nil-safe.
type researchFailureAlerts struct {
	mu      sync.Mutex
	app     *App
	phase   string
	clock   Clock
	secrets []string
	send    func(string) // nil = a.notify (or drop when app == nil)
	state   researchAlertState
}

// newResearchFailureAlerts builds the notifier for one stage session. When
// app is non-nil it seeds the dedup state from the persisted State fields
// and mirrors updates back (restart-safe dedup). clock nil = realClock.
// secrets carries the operator secret values redacted into the message.
func newResearchFailureAlerts(app *App, phase string, secrets []string, clock Clock) *researchFailureAlerts {
	if clock == nil {
		clock = realClock{}
	}
	n := &researchFailureAlerts{app: app, phase: phase, clock: clock, secrets: secrets}
	if app != nil {
		s := app.snapshot()
		n.state = researchAlertState{Notified: s.ResearchAlertNotified, Since: s.ResearchAlertSince, Degraded: s.ResearchDegraded}
	}
	return n
}

// ReportFailure records one failed research request (all-provider failure
// or a report whose every attempt failed) and sends the deduplicated,
// redacted operator alert on the episode transition.
func (n *researchFailureAlerts) ReportFailure(action string, report *ResearchReport, rerr error) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	diag := researchFailureDiagnostics(action, report, rerr, n.secrets)
	d := decideResearchAlert(n.state, true, diag, n.clock.Now().UTC())
	n.state = d.State
	if d.Notify {
		n.dispatch(d.Message)
	}
	n.persist()
}

// ReportSuccess records one successful research request. During a failure
// episode this is the recovery transition: it notifies once and resets the
// episode so future failures alert again (resume after recovery).
func (n *researchFailureAlerts) ReportSuccess() {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	d := decideResearchAlert(n.state, false, "", n.clock.Now().UTC())
	n.state = d.State
	if d.Notify {
		n.dispatch(d.Message)
	}
	n.persist()
}

// dispatch sends the message through the test seam or Telegram.
func (n *researchFailureAlerts) dispatch(message string) {
	if n.send != nil {
		n.send(message)
		return
	}
	if n.app != nil {
		n.app.notify(message)
	}
}

// persist mirrors the dedup state into the persisted State (restart-safe
// dedup). No App = in-memory only (tests, legacy standalone).
func (n *researchFailureAlerts) persist() {
	if n.app == nil {
		return
	}
	st := n.state
	_ = n.app.update(func(s *State) {
		s.ResearchAlertNotified = st.Notified
		s.ResearchAlertSince = st.Since
		s.ResearchDegraded = st.Degraded
	})
}

// researchFailureDiagnostics builds the bounded, redacted diagnostic line
// for an alert message: the failing action plus provider=class pairs from
// the report and the bounded router error — never query text, URLs'
// content or fetched pages. Known operator secret values are redacted and
// the result is capped.
func researchFailureDiagnostics(action string, report *ResearchReport, rerr error, secrets []string) string {
	var parts []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		parts = append(parts, p)
	}
	if report != nil {
		for _, f := range report.Failures {
			provider := f.Provider
			if provider == "" {
				provider = "provider"
			}
			class := f.Class
			if class == "" {
				class = string(FailureProviderError)
			}
			add(provider + "=" + class)
		}
	}
	if rerr != nil {
		add(boundedError(rerr))
	}
	diag := strings.Join(parts, "; ")
	diag = redactSecrets(diag, secrets)
	return truncate(action+": "+diag, 400)
}
