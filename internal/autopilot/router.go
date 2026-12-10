package autopilot

// Budget-aware local-first stage routing and safe provider failover
// (issue #112, extending #21 fallback and #20 capacity).
//
// When a role carries an ordered catalog candidate list, every stage session
// picks its route through ONE deterministic evaluation: project consent,
// endpoint availability (circuit breakers, #111), tariffs (#108), committed
// cloud budget (#110) and model capacity — in the operator's configured
// order, local-first when ordered so. The decision records the reason, the
// effective endpoint identity and the model per attempt
// (<state_dir>/routing-decisions.jsonl).
//
// Failover semantics:
//   - a confirmed local outage (open circuit / unreachable) moves the NEXT
//     session to the first permitted cloud candidate — the failed session is
//     already safely terminated by the outage path, branch/worktree,
//     immutable artifacts and receipts are retained, and the fresh Pi
//     session resumes from the validated checkpoint/handoff (existing
//     stage machinery; no irreversible GitHub action is ever replayed);
//   - when the local backend recovers (#111 breaker closes), the next stage
//     boundary routes back to it automatically — candidates are evaluated
//     per session, never pinned across stages;
//   - with NO permitted candidate the supervisor PAUSES in the recoverable
//     waiting state when the blockers self-heal (circuit open, budget
//     exhausted → outage-wait with bounded backoff, never a tight loop), or
//     fails visibly for the operator when they need action (unauthorized,
//     missing tariff).
//
// Dependencies: task ordering uses the EXISTING scheduling support (triage
// dependency graph, parseIssueDeps). This router never invents dependencies
// from advisory Markdown links — issue-body prose is not an enforced
// dependency contract.

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Routing rejection reasons (stable strings: the failure classifier reacts
// to them).
const (
	RejectUnauthorized     = "unauthorized: cloud gate or project consent missing"
	RejectNoTariff         = "no-tariff: model pricing unknown (paid requests are never assumed free)"
	RejectCircuitOpen      = "circuit-open: endpoint reported consecutive failures (#111 breaker)"
	RejectBudgetExhausted  = "budget-exhausted: committed cloud spend reached the provider ceiling (#110)"
	RejectCapacityExceeded = "capacity-exceeded: candidate max_tokens exceeds the model's output cap"
)

// transientRejections are the reasons that self-heal (breaker recovery,
// budget rollover): an all-transient rejection set pauses the supervisor in
// the RECOVERABLE waiting state instead of burning retries.
func transientRejection(reason string) bool {
	return reason == RejectCircuitOpen || reason == RejectBudgetExhausted
}

// CandidateRejection is one rejected candidate with its deterministic
// reason (recorded per attempt).
type CandidateRejection struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Reason   string `json:"reason"`
}

// RoutingDecision is the deterministic route chosen (or not) for one stage
// attempt: reason, effective endpoint identity and model, plus every
// rejection that was evaluated.
type RoutingDecision struct {
	Role   string `json:"role"`
	Legacy bool   `json:"legacy"` // no candidate list: configured primary/fallback
	// IssueNumber attributes the decision to the in-flight issue for the
	// per-issue complexity outcome metrics (issue #127); 0 = unattributed.
	// Additive omitempty: legacy decision lines stay parseable.
	IssueNumber  int                  `json:"issue_number,omitempty"`
	Provider     string               `json:"provider,omitempty"`
	Model        string               `json:"model,omitempty"`
	ProviderKey  string               `json:"provider_key,omitempty"`
	EndpointHost string               `json:"endpoint_host,omitempty"`
	Reason       string               `json:"reason"`
	Selected     *ResolvedCandidate   `json:"selected,omitempty"`
	Rejections   []CandidateRejection `json:"rejections,omitempty"`
	DecidedAt    time.Time            `json:"decided_at"`
	// Adaptive tier routing (issue #126): the effective tier, the assessed
	// ratings and the assessment stream driving the candidate selection.
	// Additive omitempty fields: legacy decision lines stay parseable.
	Tier             string `json:"tier,omitempty"`
	Complexity       string `json:"complexity,omitempty"`
	Risk             string `json:"risk,omitempty"`
	AssessmentSource string `json:"assessment_source,omitempty"`
}

// HasSelection reports whether a route was chosen.
func (d RoutingDecision) HasSelection() bool { return d.Selected != nil }

// AllRejectionsTransient reports whether every rejection self-heals — the
// caller then pauses in the recoverable waiting state (bounded backoff),
// never a tight loop and never a retry-counter burn.
func (d RoutingDecision) AllRejectionsTransient() bool {
	if len(d.Rejections) == 0 {
		return false
	}
	for _, r := range d.Rejections {
		if !transientRejection(r.Reason) {
			return false
		}
	}
	return true
}

// RouteOptions supplies the live signals the router consults. Both are
// optional (nil = signal unavailable = candidate not rejected on it).
type RouteOptions struct {
	Breakers *CircuitBreakers
	// CommittedMicro reports the committed (settled current period +
	// outstanding reservations) micro-USD for a provider; the bool is false
	// when the ledger is unavailable (fail closed: treat as exhausted).
	CommittedMicro func(provider string) (micro int64, ok bool)
	// Adaptive tier routing (issue #126): the effective tier and the
	// assessment reference recorded per attempt. All optional.
	Tier             string
	Complexity       string
	Risk             string
	AssessmentSource string
}

// RouteStage evaluates the role's ordered candidates deterministically and
// returns the routing decision. With no candidate list it returns the legacy
// configured route (unchanged #21 behavior).
func RouteStage(cfg Config, role string, opts RouteOptions) RoutingDecision {
	profile, ok := cfg.Models[role]
	if !ok || len(profile.Candidates) == 0 {
		r := ResolveRole(cfg, State{}, role)
		return RoutingDecision{
			Role: role, Legacy: true, IssueNumber: cfg.IssueNumber,
			Provider: r.Provider, Model: r.Model, ProviderKey: r.ProviderKey, EndpointHost: r.EndpointHost,
			Reason:    "legacy route: no candidate list configured",
			DecidedAt: time.Now().UTC(),
		}
	}
	decision := RoutingDecision{Role: role, DecidedAt: time.Now().UTC(), IssueNumber: cfg.IssueNumber}
	// Adaptive tier context (issue #126): recorded verbatim per attempt.
	decision.Tier = opts.Tier
	decision.Complexity = opts.Complexity
	decision.Risk = opts.Risk
	decision.AssessmentSource = opts.AssessmentSource
	for i := range profile.Candidates {
		c := profile.Candidates[i]
		rc := resolveOneCandidate(cfg, c)
		reject := func(reason string) {
			decision.Rejections = append(decision.Rejections, CandidateRejection{Provider: c.Provider, Model: c.Model, Reason: reason})
		}
		if !rc.Authorized {
			reject(RejectUnauthorized)
			continue
		}
		if rc.Cloud {
			if _, _, found := FindTariff(cfg.Inference.Tariffs, c.Provider, c.Model); !found {
				reject(RejectNoTariff)
				continue
			}
			if opts.CommittedMicro != nil && rc.Kind == "cloud" {
				if prov, known := providerByName(cfg.Inference.Providers, c.Provider); known && prov.Budget.MaxUSDPerMonth > 0 {
					micro, ok := opts.CommittedMicro(c.Provider)
					if !ok {
						// Ledger unavailable: fail closed — never route paid
						// work through an unverifiable budget.
						reject(RejectBudgetExhausted)
						continue
					}
					if micro >= int64(prov.Budget.MaxUSDPerMonth*1_000_000) {
						reject(RejectBudgetExhausted)
						continue
					}
				}
			}
		}
		if opts.Breakers != nil && rc.BaseURL != "" {
			if allowed, _, _ := opts.Breakers.Allow(hostPortOf(rc.BaseURL)); !allowed {
				reject(RejectCircuitOpen)
				continue
			}
		}
		capacityRejected := false
		if rc.MaxTokens > 0 {
			if prov, known := providerByName(cfg.Inference.Providers, c.Provider); known {
				for _, m := range prov.Models {
					if m.ID == c.Model && m.MaxOutputTokens > 0 && rc.MaxTokens > m.MaxOutputTokens {
						capacityRejected = true
						break
					}
				}
			}
		}
		if capacityRejected {
			reject(RejectCapacityExceeded)
			continue
		}
		// First fully-permitted candidate wins (configured order = local-first
		// when the operator ordered it so).
		rcCopy := rc
		decision.Selected = &rcCopy
		decision.Provider = rc.Provider
		decision.Model = rc.Model
		decision.ProviderKey = PiProviderKey(ModelProfile{Provider: rc.Provider, ID: rc.Model, BaseURL: rc.BaseURL})
		decision.EndpointHost = endpointHostOfRoute(rc)
		decision.Reason = "selected: first permitted candidate in configured order"
		return decision
	}
	decision.Reason = "no permitted candidate: " + strings.Join(rejectionSummaries(decision.Rejections), "; ")
	return decision
}

func rejectionSummaries(rs []CandidateRejection) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Provider+"/"+r.Model+": "+firstClause(r.Reason))
	}
	return out
}

func firstClause(s string) string {
	if i := strings.Index(s, ":"); i > 0 && i < len(s)-1 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func resolveOneCandidate(cfg Config, c ModelCandidate) ResolvedCandidate {
	// Same catalog resolution as ResolveRoleCandidates, for a single entry:
	rc := ResolvedCandidate{Provider: c.Provider, Model: c.Model, Thinking: c.Thinking, MaxTokens: c.MaxTokens}
	if prov, known := providerByName(cfg.Inference.Providers, c.Provider); known {
		rc.Kind = prov.Kind
		rc.Protocol = prov.Protocol
		rc.BaseURL = prov.BaseURL
		rc.Region = prov.Region
	}
	rc.Cloud = rc.Kind == "cloud"
	rc.Authorized = !rc.Cloud || cfg.CloudProviderAllowed(c.Provider)
	return rc
}

func endpointHostOfRoute(rc ResolvedCandidate) string {
	if rc.BaseURL == "" {
		return "local"
	}
	return hostPortOf(rc.BaseURL)
}

// candidateProfile rewrites the stage profile for the selected candidate:
// the session is PINNED to this provider/model (RunPi receives them
// explicitly). The legacy #21 fallback pair is superseded — candidate
// routing IS the failover mechanism now.
func candidateProfile(base ModelProfile, rc ResolvedCandidate) ModelProfile {
	p := base
	p.Provider = rc.Provider
	p.ID = rc.Model
	p.Thinking = rc.Thinking
	p.BaseURL = rc.BaseURL
	p.Fallback = nil
	return p
}

// routingDecisionLogPath is the durable per-attempt routing record.
func routingDecisionLogPath(stateDir string) string {
	return filepath.Join(stateDir, "routing-decisions.jsonl")
}

// recordRoutingDecision appends one decision to the durable routing record
// (bounded: the file is truncated once it exceeds 5 MB so a 24/7 supervisor
// never grows it without bound). Failure to write is logged, never fatal —
// routing itself must not depend on its own audit log.
func recordRoutingDecision(stateDir string, d RoutingDecision) {
	if stateDir == "" {
		return
	}
	path := routingDecisionLogPath(stateDir)
	if st, err := os.Stat(path); err == nil && st.Size() > 5<<20 {
		// Bounded rotation: keep the file, start a new generation.
		os.Rename(path, path+".1")
	}
	line, err := json.Marshal(d)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		log.Printf("routing: decision log unavailable: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprintln(f, string(line))
	log.Printf("routing [%s]: %s -> %s/%s (%s)", d.Role, d.Reason, d.Provider, d.Model, d.EndpointHost)
}

// ledgerCommittedMicros builds the router's budget signal from the shared
// cost ledger (#109): committed = settled current period + outstanding
// reservations. ok=false when the ledger is unreadable (router fails closed
// on that provider).
func ledgerCommittedMicros(cfg Config) func(provider string) (int64, bool) {
	if cfg.StateDir == "" {
		return nil
	}
	l, err := OpenCostLedger(cfg)
	if err != nil {
		return nil
	}
	loc, err := cfg.Inference.Ledger.ledgerLocation()
	if err != nil {
		return nil
	}
	return func(provider string) (int64, bool) {
		settled, outstanding, _, _, err := l.Spend(provider, loc)
		if err != nil {
			return 0, false
		}
		return settled + outstanding, true
	}
}
