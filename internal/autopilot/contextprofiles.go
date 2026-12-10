// contextprofiles.go — provider-aware context optimization profiles
// (issue #137). Opt-in via `context_profiles.enabled: true`; the default
// (absent config) keeps today's behavior byte-for-byte — no budget is
// enforced and nothing is validated, so legacy configs keep loading.
//
// A profile configures OPTIMIZATION TARGETS and SAFETY LIMITS, never model
// capabilities: `target_input_tokens` is an optimization goal (exceeding it
// is logged, never refused), while `hard_context_limit` plus the output and
// reasoning reserves is the admission boundary — a request that cannot fit
// is REFUSED before transmission, never sent oversized and never silently
// downgraded. The initial illustrative profiles (16K/32K/64K) are operator
// policy, explicitly NOT hardwired model limits; a declared
// `models.<role>.context_window` cross-checks the hard limit against the
// model's real window when the operator declares one.
package autopilot

import (
	"fmt"
	"sort"
	"strings"
)

// ContextProfilesVersion is the only supported config version. Any other
// version is rejected at load: unsupported settings are never silently
// accepted.
const ContextProfilesVersion = 1

// ContextBudget is one optimization/limit budget (issue #137). Zero fields
// mean "unset": a zero Target is no optimization goal, a zero Hard is no
// admission limit (legacy behavior for that dimension).
type ContextBudget struct {
	// TargetInputTokens is the optimization goal for one request's input.
	TargetInputTokens int64 `yaml:"target_input_tokens,omitempty"`
	// HardContextLimit is the admission boundary: estimated input plus the
	// reserves must fit, or the request is refused before transmission.
	HardContextLimit int64 `yaml:"hard_context_limit,omitempty"`
	// OutputReserveTokens/ReasoningReserveTokens are held back from the
	// input budget so output and thinking can never be starved.
	OutputReserveTokens    int64 `yaml:"output_reserve_tokens,omitempty"`
	ReasoningReserveTokens int64 `yaml:"reasoning_reserve_tokens,omitempty"`
	// ToolOutputBudgetBytes bounds one tool result's exported/kept size at
	// the trusted boundary (informational for now; enforced downstream).
	ToolOutputBudgetBytes int64 `yaml:"tool_output_budget_bytes,omitempty"`
	// HandoffBudgetBytes bounds the handoff artifact a stage may carry.
	HandoffBudgetBytes int64 `yaml:"handoff_budget_bytes,omitempty"`
	// CompactionThresholdTokens triggers the compaction policy earlier than
	// the hard limit when positive (adaptive policies consume it downstream).
	CompactionThresholdTokens int64 `yaml:"compaction_threshold_tokens,omitempty"`
}

// Validate rejects budgets that can never fit: negative fields, a hard limit
// below the reserves, or a target that leaves no room for the reserves.
func (b ContextBudget) Validate(where string) error {
	neg := func(name string, v int64) error {
		if v < 0 {
			return fmt.Errorf("context_profiles %s.%s must not be negative (got %d)", where, name, v)
		}
		return nil
	}
	for _, c := range []struct {
		name string
		v    int64
	}{
		{"target_input_tokens", b.TargetInputTokens},
		{"hard_context_limit", b.HardContextLimit},
		{"output_reserve_tokens", b.OutputReserveTokens},
		{"reasoning_reserve_tokens", b.ReasoningReserveTokens},
		{"tool_output_budget_bytes", b.ToolOutputBudgetBytes},
		{"handoff_budget_bytes", b.HandoffBudgetBytes},
		{"compaction_threshold_tokens", b.CompactionThresholdTokens},
	} {
		if err := neg(c.name, c.v); err != nil {
			return err
		}
	}
	reserves := b.OutputReserveTokens + b.ReasoningReserveTokens
	if b.HardContextLimit > 0 && reserves > b.HardContextLimit {
		return fmt.Errorf("context_profiles %s: output+reasoning reserves (%d) exceed the hard context limit (%d) — the request could never fit", where, reserves, b.HardContextLimit)
	}
	if b.HardContextLimit > 0 && b.TargetInputTokens > b.HardContextLimit-reserves {
		return fmt.Errorf("context_profiles %s: target_input_tokens (%d) leaves no room for the reserves inside the hard limit (%d-%d) — lower the target or raise the limit",
			where, b.TargetInputTokens, b.HardContextLimit, reserves)
	}
	return nil
}

// mergeOverlays layers non-zero fields of over on top of base (field-level:
// zero means "inherit"), so named profiles compose with the class budget
// instead of duplicating every dimension.
func (b ContextBudget) mergeOverlays(over ContextBudget) ContextBudget {
	out := b
	set := func(dst *int64, v int64) {
		if v != 0 {
			*dst = v
		}
	}
	set(&out.TargetInputTokens, over.TargetInputTokens)
	set(&out.HardContextLimit, over.HardContextLimit)
	set(&out.OutputReserveTokens, over.OutputReserveTokens)
	set(&out.ReasoningReserveTokens, over.ReasoningReserveTokens)
	set(&out.ToolOutputBudgetBytes, over.ToolOutputBudgetBytes)
	set(&out.HandoffBudgetBytes, over.HandoffBudgetBytes)
	set(&out.CompactionThresholdTokens, over.CompactionThresholdTokens)
	return out
}

// ContextProfileOverride selects a named profile for a match: every non-empty
// field must match the request context. Specificity = number of matched
// fields; the most specific matching override wins (config order breaks
// ties). Provider classes are "local" and "cloud" (inference provider Kind).
type ContextProfileOverride struct {
	Name     string `yaml:"name"`
	Phase    string `yaml:"phase,omitempty"`
	Tier     string `yaml:"tier,omitempty"`
	Provider string `yaml:"provider,omitempty"`
}

// ContextProfilesConfig is the opt-in profile configuration.
type ContextProfilesConfig struct {
	Enabled bool          `yaml:"enabled,omitempty"`
	Version int           `yaml:"version,omitempty"`
	Default ContextBudget `yaml:"default"`
	// Cloud is the INDEPENDENTLY configurable cloud budget: when set, cloud
	// requests resolve from it instead of Default (auditable separation —
	// cloud constraints are never inferred from local defaults).
	Cloud     *ContextBudget           `yaml:"cloud,omitempty"`
	Profiles  map[string]ContextBudget `yaml:"profiles,omitempty"`
	Overrides []ContextProfileOverride `yaml:"overrides,omitempty"`
}

// ValidateContextProfiles validates the whole config when enabled. Legacy
// (disabled) configs skip validation entirely — backward compatible.
func ValidateContextProfiles(cfg Config) error {
	cp := cfg.ContextProfiles
	if !cp.Enabled {
		return nil
	}
	if cp.Version != ContextProfilesVersion {
		return fmt.Errorf("context_profiles.version must be %d (got %d); unsupported versions are never silently accepted", ContextProfilesVersion, cp.Version)
	}
	if err := cp.Default.Validate("default"); err != nil {
		return err
	}
	if cp.Cloud != nil {
		if err := cp.Cloud.Validate("cloud"); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(cp.Profiles))
	for name := range cp.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := cp.Profiles[name].Validate(fmt.Sprintf("profiles.%s", name)); err != nil {
			return err
		}
	}
	for i, o := range cp.Overrides {
		where := fmt.Sprintf("overrides[%d]", i)
		if strings.TrimSpace(o.Name) == "" {
			return fmt.Errorf("context_profiles.%s.name is required", where)
		}
		if _, ok := cp.Profiles[o.Name]; !ok {
			return fmt.Errorf("context_profiles.%s references unknown profile %q", where, o.Name)
		}
		if o.Tier != "" && o.Tier != "low" && o.Tier != "medium" && o.Tier != "high" {
			return fmt.Errorf("context_profiles.%s.tier must be low/medium/high (got %q)", where, o.Tier)
		}
		if o.Provider != "" && o.Provider != "local" && o.Provider != "cloud" {
			return fmt.Errorf("context_profiles.%s.provider must be local/cloud (got %q)", where, o.Provider)
		}
	}
	// Model-window cross-check: when a role declares context_window, the
	// effective hard limit for that role's provider class must fit inside
	// it. Missing declarations are fine (diagnostics flag them, never guess).
	for role, profile := range cfg.Models {
		if profile.ContextWindow <= 0 {
			continue
		}
		class := "local"
		if prov, ok := providerByName(cfg.Inference.Providers, profile.Provider); ok && prov.Kind == "cloud" {
			class = "cloud"
		}
		budget, _, err := ResolveContextProfile(cfg, class, "", "")
		if err != nil {
			return fmt.Errorf("models.%s: %w", role, err)
		}
		if budget.HardContextLimit > int64(profile.ContextWindow) {
			return fmt.Errorf("models.%s.context_window (%d) is smaller than the effective hard context limit (%d) for class %q — the profile would exceed the model window",
				role, profile.ContextWindow, budget.HardContextLimit, class)
		}
	}
	return nil
}

// ResolveContextProfile returns the effective budget for a request context
// plus the deterministic trail of applied layers (diagnostics). Precedence:
// class base (Cloud budget when set, else Default) ← named profile of the
// most specific matching override (field-level merge; config order breaks
// specificity ties).
func ResolveContextProfile(cfg Config, class, phase, tier string) (ContextBudget, []string, error) {
	cp := cfg.ContextProfiles
	if !cp.Enabled {
		return ContextBudget{}, nil, fmt.Errorf("context profiles are disabled")
	}
	if class != "local" && class != "cloud" {
		return ContextBudget{}, nil, fmt.Errorf("unknown provider class %q (want local/cloud)", class)
	}
	budget := cp.Default
	trail := []string{"default"}
	if class == "cloud" && cp.Cloud != nil {
		budget = budget.mergeOverlays(*cp.Cloud)
		trail = append(trail, "cloud")
	}
	bestScore, bestName := -1, ""
	for _, o := range cp.Overrides {
		score := 0
		matched := true
		if o.Phase != "" {
			if o.Phase == phase {
				score++
			} else {
				matched = false
			}
		}
		if o.Tier != "" {
			if o.Tier == tier {
				score++
			} else {
				matched = false
			}
		}
		if o.Provider != "" {
			if o.Provider == class {
				score++
			} else {
				matched = false
			}
		}
		if matched && score > bestScore {
			bestScore, bestName = score, o.Name
		}
	}
	if bestName != "" {
		profile, ok := cp.Profiles[bestName]
		if !ok {
			return ContextBudget{}, nil, fmt.Errorf("override references unknown profile %q", bestName)
		}
		budget = budget.mergeOverlays(profile)
		trail = append(trail, bestName)
	}
	if err := budget.Validate("resolved"); err != nil {
		return ContextBudget{}, trail, err
	}
	return budget, trail, nil
}

// ContextClassForProvider maps a provider name to its class from the
// inference catalog: unknown providers are local (never silently treated as
// paid cloud).
func ContextClassForProvider(cfg Config, provider string) string {
	if prov, ok := providerByName(cfg.Inference.Providers, provider); ok && prov.Kind == "cloud" {
		return "cloud"
	}
	return "local"
}

// AdmitContextBudget is the fail-safe admission check in front of one
// request (issue #137): the char-estimated input plus the reserves must fit
// the hard limit, or the request is refused BEFORE transmission — oversized
// input is never sent and required quality is never silently lowered. The
// target is an optimization goal: exceeding it is reported, not refused.
func AdmitContextBudget(budget ContextBudget, estimatedInputTokens int64) error {
	if budget.HardContextLimit <= 0 {
		return nil // no declared limit: legacy behavior
	}
	reserves := budget.OutputReserveTokens + budget.ReasoningReserveTokens
	if estimatedInputTokens+reserves > budget.HardContextLimit {
		return fmt.Errorf("estimated input %d + reserves %d exceed the hard context limit %d — raise the profile or shorten the stage input; oversized input is never transmitted",
			estimatedInputTokens, reserves, budget.HardContextLimit)
	}
	return nil
}

// ContextProfilesDiagnostics renders the effective profiles for doctor/CLI:
// one line per model role with its resolved class, budget and the trail of
// applied layers. Missing capability declarations are flagged, never guessed.
func ContextProfilesDiagnostics(cfg Config) []string {
	if !cfg.ContextProfiles.Enabled {
		return []string{"context profiles: disabled (legacy behavior — no budget enforced)"}
	}
	out := []string{fmt.Sprintf("context profiles: enabled (version %d)", ContextProfilesVersion)}
	roles := make([]string, 0, len(cfg.Models))
	for role := range cfg.Models {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		profile := cfg.Models[role]
		class := ContextClassForProvider(cfg, profile.Provider)
		budget, trail, err := ResolveContextProfile(cfg, class, "", "")
		if err != nil {
			out = append(out, fmt.Sprintf("  %-12s ERROR: %v", role, err))
			continue
		}
		window := "undeclared"
		if profile.ContextWindow > 0 {
			window = fmt.Sprintf("%d", profile.ContextWindow)
		}
		out = append(out, fmt.Sprintf("  %-12s class=%s provider=%s hard=%d target=%d reserves=%d/%d window=%s layers=[%s]",
			role, class, profile.Provider, budget.HardContextLimit, budget.TargetInputTokens,
			budget.OutputReserveTokens, budget.ReasoningReserveTokens, window, strings.Join(trail, "→")))
	}
	return out
}
