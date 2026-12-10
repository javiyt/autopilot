// Adaptive tier routing (issue #126): select the cheapest suitable
// authorized model tier BEFORE implementation starts — not only after a
// failure. The routing signal is the validated complexity/risk assessment:
// triage's preliminary ratings (#124) inform investigation/planning, and
// the planner's authoritative assessment (#125) informs implementation and
// review. Model IDs, pricing and provider choice live in Go configuration
// only — the LLM never selects a provider or a model.
//
// Deterministic rules:
//   - low complexity AND low risk -> the weakest configured tier;
//   - high complexity OR high risk -> the strongest tier (risk floors are
//     never traded down);
//   - any medium dimension -> a middle tier when one exists, otherwise the
//     strongest (a downgrade is never silent);
//   - review sessions are bumped one tier above their assessed strength
//     when more than one tier exists: the independent review policy and
//     the high-risk floor stay mandatory;
//   - unknown/invalid classification NEVER becomes a cheap default: the
//     configured unknown policy waits resumably (default) or runs the
//     strongest allowed tier.
//
// Integration: the tier's profile replaces the role profile; candidate
// routing (#106/#112), budget admission (#110), consent (#112), breakers
// (#111) and bounded escalation (#113) then run exactly as before on the
// tier's own candidate list. There is no competing escalation loop: #113
// remains the only failure-driven promotion path, and infrastructure
// failures never count as task-complexity evidence.
//
// Precedence: an explicit per-session /use override wins over adaptive
// tiers, which win over the legacy role profile. Legacy configurations
// (no tiers block) route exactly as before.
package autopilot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Unknown classification policies.
const (
	// TierUnknownWait pauses the stage in the recoverable waiting state
	// until a valid assessment exists (the default: never guess).
	TierUnknownWait = "wait"
	// TierUnknownStrongest runs the strongest configured tier for this
	// attempt instead of waiting.
	TierUnknownStrongest = "strongest"
)

// ModelTiersConfig is the opt-in adaptive tier block for one role profile.
type ModelTiersConfig struct {
	Enabled bool `yaml:"enabled"`
	// UnknownPolicy decides the unknown/invalid classification path:
	// "wait" (default, resumable pause) or "strongest".
	UnknownPolicy string `yaml:"unknown_policy"`
	// Tiers is the ordered list from weakest to strongest tier.
	Tiers []ModelTier `yaml:"tiers"`
}

// ModelTier is one named tier with its own full profile (primary model,
// candidate list, escalation chain, caps). Everything the session needs to
// run stays in Go configuration.
type ModelTier struct {
	Name    string       `yaml:"name"`
	Profile ModelProfile `yaml:"profile"`
}

// TierDecision is the deterministic tier selection for one attempt.
type TierDecision struct {
	// Tier is the selected tier (nil only when the unknown policy waits).
	Tier *ModelTier
	// Strength is the selected tier's index (0 = weakest).
	Strength int
	// Complexity/Risk are the assessed ratings that drove the choice.
	Complexity ComplexityRating
	Risk       RiskRating
	// Source names the assessment stream used ("triage" or "plan").
	Source string
	// Reason is the human-readable deterministic rationale.
	Reason string
	// Unknown reports an unknown/invalid classification.
	Unknown bool
	// Wait reports the resumable-wait path (unknown + wait policy).
	Wait bool
}

// adaptiveRoleSource maps a stage role to the assessment stream that feeds
// adaptive routing. Roles outside this map never route adaptively.
func adaptiveRoleSource(role string) string {
	switch role {
	case "investigate", "plan", "triage":
		return ComplexitySourceTriage
	case "implement", "review":
		return ComplexitySourcePlan
	default:
		return ""
	}
}

// AdaptiveTiers reports whether the role uses adaptive tier routing for this
// run (an explicit /use session override always wins).
func (a *App) AdaptiveTiers(s State, role string) bool {
	profile, ok := a.cfg.Models[role]
	if !ok || profile.Tiers == nil || !profile.Tiers.Enabled || len(profile.Tiers.Tiers) == 0 {
		return false
	}
	if adaptiveRoleSource(role) == "" {
		return false
	}
	return s.RoleModels[role] == ""
}

// TierFor resolves the deterministic tier for one role/attempt. ok=false
// means adaptive routing does not apply (legacy configuration, non-routable
// role or an operator override); the caller keeps the legacy profile.
func (a *App) TierFor(ctx context.Context, s State, role string) (TierDecision, bool) {
	profile, ok := a.cfg.Models[role]
	if !ok || !a.AdaptiveTiers(s, role) {
		return TierDecision{}, false
	}
	cfg := profile.Tiers
	policy := cfg.UnknownPolicy
	if policy == "" {
		policy = TierUnknownWait
	}
	strongest := len(cfg.Tiers) - 1
	td := TierDecision{Source: adaptiveRoleSource(role)}

	// Assessment lookup per source stream.
	var assessment ComplexityAssessment
	switch td.Source {
	case ComplexitySourceTriage:
		assessment, _ = a.LatestComplexityAssessment(s.Issue.Number, ComplexitySourceTriage)
	case ComplexitySourcePlan:
		// Only a FRESH, bound plan assessment is authoritative: a stale or
		// missing record is unknown, never an implicit low rating.
		pa, ok := a.LatestPlanAssessment(s.Issue.Number)
		if !ok {
			assessment = unknownAssessment()
		} else if fresh, _ := a.PlanAssessmentFreshness(ctx, s.Issue.Number); !fresh {
			assessment = unknownAssessment()
			td.Reason = "plan assessment stale or unbound: " + "classification treated as unknown"
		} else {
			assessment = pa.ComplexityAssessment
		}
	}
	td.Complexity, td.Risk = assessment.Complexity, assessment.Risk

	if assessment.Complexity == ComplexityUnknown || assessment.Risk == RiskUnknown {
		td.Unknown = true
		if policy == TierUnknownStrongest {
			td.Tier = &cfg.Tiers[strongest]
			td.Strength = strongest
			if td.Reason == "" {
				td.Reason = fmt.Sprintf("unknown classification (%s/%s): unknown_policy=strongest routes the strongest tier %q", assessment.Complexity, assessment.Risk, cfg.Tiers[strongest].Name)
			} else {
				td.Reason += "; unknown_policy=strongest routes the strongest tier " + strconv.Quote(cfg.Tiers[strongest].Name)
			}
			return td, true
		}
		td.Wait = true
		if td.Reason == "" {
			td.Reason = fmt.Sprintf("unknown classification (%s/%s): waiting for a valid assessment (unknown_policy=wait)", assessment.Complexity, assessment.Risk)
		}
		return td, true
	}

	// Deterministic strength from the ratings.
	cRank, rRank := complexityRank(assessment.Complexity), riskRank(assessment.Risk)
	strength := 0
	switch {
	case cRank == complexityRank(ComplexityHigh) || rRank == riskRank(RiskHigh):
		strength = strongest
	case cRank >= complexityRank(ComplexityMedium) || rRank >= riskRank(RiskMedium):
		if strongest >= 1 {
			strength = 1
		}
	}
	// Independent review floor: review never runs on the assessed tier
	// itself when a stronger tier exists.
	reviewBump := role == "review" && strongest >= 1 && strength < strongest
	if reviewBump {
		strength++
	}
	td.Tier = &cfg.Tiers[strength]
	td.Strength = strength
	td.Reason = fmt.Sprintf("assessment %s/%s (%s): tier %q (strength %d of %d)",
		assessment.Complexity, assessment.Risk, td.Source, cfg.Tiers[strength].Name, strength, len(cfg.Tiers))
	if reviewBump {
		td.Reason += "; review floor bumped the tier"
	}
	return td, true
}

// validateModelTiers enforces the #126 load-time contract: an enabled block
// needs tiers, a known unknown policy, unique bounded names, and every tier
// profile must carry its own model or candidate list (validated against the
// catalog with the same cloud gates as role candidates).
func validateModelTiers(cfg Config, catalog map[string]InferenceProvider, where string, tiers *ModelTiersConfig) error {
	if tiers == nil || !tiers.Enabled {
		return nil
	}
	if len(tiers.Tiers) == 0 {
		return fmt.Errorf("%s tiers: enabled requires at least one tier", where)
	}
	switch tiers.UnknownPolicy {
	case "", TierUnknownWait, TierUnknownStrongest:
	default:
		return fmt.Errorf("%s unknown_policy must be %q or %q (got %q)", where, TierUnknownWait, TierUnknownStrongest, tiers.UnknownPolicy)
	}
	names := map[string]bool{}
	for i, t := range tiers.Tiers {
		tWhere := fmt.Sprintf("%s tiers[%d]", where, i)
		name := strings.TrimSpace(t.Name)
		if name == "" {
			return fmt.Errorf("%s: name is required", tWhere)
		}
		if len(name) > 64 {
			return fmt.Errorf("%s: name too long (max 64)", tWhere)
		}
		if names[name] {
			return fmt.Errorf("%s: duplicate tier name %q", tWhere, name)
		}
		names[name] = true
		if strings.TrimSpace(t.Profile.ID) == "" && len(t.Profile.Candidates) == 0 {
			return fmt.Errorf("%s: profile requires an id or a candidates list", tWhere)
		}
		if err := validateRoleCandidates(cfg, catalog, tWhere+".profile", t.Profile.ID, t.Profile.Candidates, nil, false); err != nil {
			return err
		}
	}
	return nil
}
