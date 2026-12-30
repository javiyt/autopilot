package autopilot

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Project is one entry in the multi-project configuration registry (issue #18).
// The supervisor runs ONE project at a time: one process, one project.
type Project struct {
	ID        string `yaml:"id"`
	Repo      string `yaml:"repo"`
	Milestone string `yaml:"milestone"`
	Label     string `yaml:"label"`
	Priority  int    `yaml:"priority"`
	// Enabled: nil => true (enabled). A paused project is skipped by selection.
	Enabled *bool `yaml:"enabled"`
	// StateDir: relative to the config dir; empty => <global state_dir>/<id>.
	StateDir string `yaml:"state_dir"`
	// CheckCommands: per-project check commands; empty => inherit global.
	CheckCommands []string `yaml:"check_commands"`
	// AutoMerge: nil => inherit global auto_merge.
	AutoMerge *bool `yaml:"auto_merge"`
	// Models: per-role overrides, merged over global models.
	Models map[string]ModelProfile `yaml:"models"`
	// MaxInferenceSessions is the project's own ceiling on concurrent Pi
	// sessions (issue #20). It composes with workers.max_inference and the
	// backend's max_concurrent_sessions: a runner is blocked only when ITS OWN
	// sessions fill this cap. 0 (absent) = unlimited (legacy no-op).
	MaxInferenceSessions int `yaml:"max_inference_sessions"`
	// Cloud is the per-project cloud authorization (issue #106).
	// nil => cloud disabled for this project (the default, including for
	// newly added projects). A project may only use cloud providers when the
	// global inference.cloud gate is open AND this block opts in.
	Cloud *ProjectCloud `yaml:"cloud"`
	// WebResearch is the per-project web_research override (issue #65).
	// nil => inherit the global web_research block verbatim. A set override
	// merges over the global block field-by-field and can NARROW the global
	// security policy (role grants, http_exceptions, fetch cap) but never
	// widen it: security-widening overrides reject the whole config at load
	// (fail closed). Overrides are config.yaml-only — runtime-added registry
	// entries (registry.json) carry no overrides and always inherit the
	// global block, so no credential can reach the durable registry file.
	WebResearch *WebResearchOverride `yaml:"web_research"`
	// LocalVerify is the per-project local_verify block (issue #153).
	// nil => inherit the global local_verify block verbatim.
	LocalVerify *LocalVerifyBlock `yaml:"local_verify,omitempty"`
}

// InferenceBackend is a named inference endpoint that project model profiles
// can reference via their Backend field.
type InferenceBackend struct {
	Name      string `yaml:"name"`
	Provider  string `yaml:"provider"`
	BaseURL   string `yaml:"base_url"`
	APIKey    string `yaml:"api_key"`
	rawAPIKey string
	// MaxConcurrentSessions is the backend's ceiling on concurrent Pi sessions
	// (issue #20 AC-1). 0 (absent) = unlimited (legacy no-op). The capacity is
	// keyed by the backend's PiProviderKey (provider+base_url), so two names
	// behind the same protocol share one endpoint cap.
	MaxConcurrentSessions int `yaml:"max_concurrent_sessions"`
}

// Inference holds the named backend registry, the provider catalog and the
// global cloud gate (issues #18 and #106).
type Inference struct {
	Backends []InferenceBackend `yaml:"backends"`
	// Providers is the inference provider catalog (issue #106): named
	// endpoints with protocol, env-backed credentials, model catalog, health
	// policy and budget scope. Model candidates reference providers by name.
	// Empty = the catalog feature is unused (legacy configs unaffected).
	Providers []InferenceProvider `yaml:"providers"`
	// Cloud is the GLOBAL cloud authorization gate (issue #106). Default off:
	// no cloud routing is valid while it is false, for any project.
	Cloud CloudGate `yaml:"cloud"`
	// Tariffs holds the versioned per-provider pricing tables (issue #108).
	// Paid cloud requests are blocked while their model has no explicit
	// tariff entry — unknown pricing is never treated as free.
	Tariffs []Tariff `yaml:"tariffs"`
	// Ledger configures the durable shared cost ledger (issue #109): billing
	// timezone and detail retention. Budget enforcement reads it.
	Ledger LedgerConfig `yaml:"ledger"`
}

// Workers holds worker/resource policies. Enforced by the Supervisor
// (issue #19): MaxParallel bounds concurrent project runners (default 1).
// (issue #20) MaxInference and MaxLocalJobs bound the shared BackendPool:
// the global Pi-session cap across all backends and the registry-wide local
// check-process cap, respectively. Both default to 0 = unlimited (legacy
// no-op), so an existing config is byte-identical at runtime.
type Workers struct {
	MaxParallel int `yaml:"max_parallel"`
	// MaxInference is the GLOBAL ceiling on concurrent Pi sessions across ALL
	// inference backends (issue #20). It composes with each backend's
	// max_concurrent_sessions: a lease is granted only when BOTH the specific
	// backend and this global cap have room. 0 (default) = unlimited.
	MaxInference int `yaml:"max_inference"`
	// MaxLocalJobs bounds the registry-wide concurrent deterministic (local)
	// check processes (issue #20 AC-3). 0 (default) = unlimited, so local
	// checks run exactly as today when the key is absent.
	MaxLocalJobs int `yaml:"max_local_jobs"`
}

// validateProjects runs all load-time validation rules for the multi-project
// configuration. It is called by ReadConfig after the existing checks.
func validateProjects(cfg Config) error {
	// Schema version
	if cfg.SchemaVersion != 0 && cfg.SchemaVersion != 1 {
		return fmt.Errorf("unsupported schema version %d: only 1 is supported", cfg.SchemaVersion)
	}

	// Global local_verify block (issue #153): validated in BOTH modes so a
	// legacy config with an invalid block still fails loudly.
	if err := ValidateLocalVerify("", cfg.LocalVerify, cfg.StateDir); err != nil {
		return err
	}

	// No projects: legacy mode, nothing to validate here.
	if len(cfg.Projects) == 0 {
		// Still validate inference backends and workers if present.
		return validateInferenceAndWorkers(cfg)
	}

	// Multi mode: top-level repo must be empty.
	if cfg.Repo != "" {
		return fmt.Errorf("cannot set both repo and projects")
	}

	// Manual mode is not supported in multi-project configs.
	if cfg.ManualRepo != "" || cfg.ManualMilestone != "" {
		return fmt.Errorf("manual mode is not supported in multi-project configs")
	}

	// Validate project IDs and repos.
	seenIDs := map[string]int{}       // id (case-sensitive) -> index
	seenRepos := map[string]int{}     // lower(repo) -> index (GitHub URL semantics)
	seenStateDirs := map[string]int{} // abs state dir -> index

	for i, p := range cfg.Projects {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			return fmt.Errorf("projects[%d]: id is required", i)
		}
		// Pattern check: [A-Za-z0-9_-]+
		for _, c := range id {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
				return fmt.Errorf("project %q: id must match [A-Za-z0-9_-]+", id)
			}
		}
		// Reserved command-scope keywords (issue #22): "all" is the
		// registry-wide scope token (/pause all, /status all) and
		// "projects" is reserved defensively for the /projects command.
		// A project named like a scope keyword would make Telegram
		// command routing ambiguous, so the config fails loudly.
		if id == "all" || id == "projects" {
			return fmt.Errorf("project id %q is reserved (it collides with a Telegram command-scope keyword)", id)
		}
		// Duplicate ID check (case-sensitive, trimmed)
		if prev, ok := seenIDs[id]; ok {
			return fmt.Errorf("duplicate project id %q (projects[%d] and projects[%d])", id, prev, i)
		}
		seenIDs[id] = i

		// Repo validation
		if p.Repo == "" {
			return fmt.Errorf("project %q: repo is required", id)
		}
		if !repoPattern.MatchString(p.Repo) {
			return fmt.Errorf("project %q: repo must be owner/repo", id)
		}
		// Duplicate repo check (case-insensitive)
		lowerRepo := strings.ToLower(p.Repo)
		if prev, ok := seenRepos[lowerRepo]; ok {
			return fmt.Errorf("duplicate repository target %s (projects %q and %q)", p.Repo, cfg.Projects[prev].ID, id)
		}
		seenRepos[lowerRepo] = i

		// Priority must be >= 0
		if p.Priority < 0 {
			return fmt.Errorf("project %q: priority must be >= 0", id)
		}

		// local_verify block (issue #153): resolved against the project's own
		// state dir so EnvironmentDir safety is checked where it lands.
		lvStateDir := filepath.Join(cfg.StateDir, id)
		if p.StateDir != "" {
			if filepath.IsAbs(p.StateDir) {
				lvStateDir = filepath.Clean(p.StateDir)
			} else {
				lvStateDir = filepath.Join(filepath.Dir(cfg.Path), p.StateDir)
			}
		}
		if err := ValidateLocalVerify(id, p.LocalVerify, lvStateDir); err != nil {
			return fmt.Errorf("projects[%d]: %w", i, err)
		}

		// StateDir validation
		if p.StateDir != "" {
			// Reject .. segments before cleaning
			parts := strings.Split(filepath.ToSlash(p.StateDir), "/")
			for _, part := range parts {
				if part == ".." {
					return fmt.Errorf("unsafe state_dir %q for project %q", p.StateDir, id)
				}
			}
			// Resolve to absolute path (relative to config dir)
			var absDir string
			if filepath.IsAbs(p.StateDir) {
				absDir = filepath.Clean(p.StateDir)
			} else {
				absDir = filepath.Join(filepath.Dir(cfg.Path), p.StateDir)
			}
			absDir = filepath.Clean(absDir)
			// Empty after clean is unsafe
			if absDir == "" {
				return fmt.Errorf("unsafe state_dir %q for project %q", p.StateDir, id)
			}
			// Duplicate state dir check
			if prev, ok := seenStateDirs[absDir]; ok {
				return fmt.Errorf("duplicate work directory %s (projects %q and %q)", absDir, cfg.Projects[prev].ID, id)
			}
			seenStateDirs[absDir] = i
		}
	}

	// Check for nested state dirs (state corruption guard)
	stateDirList := make([]string, 0, len(cfg.Projects))
	for _, p := range cfg.Projects {
		if p.StateDir == "" {
			continue
		}
		var absDir string
		if filepath.IsAbs(p.StateDir) {
			absDir = filepath.Clean(p.StateDir)
		} else {
			absDir = filepath.Join(filepath.Dir(cfg.Path), p.StateDir)
		}
		stateDirList = append(stateDirList, absDir)
	}
	for i, a := range stateDirList {
		for j, b := range stateDirList {
			if i == j {
				continue
			}
			// Check if a is a prefix of b or vice versa
			if strings.HasPrefix(b, a+string(filepath.Separator)) || strings.HasPrefix(a, b+string(filepath.Separator)) {
				return fmt.Errorf("work directories must not nest: %s and %s", a, b)
			}
		}
	}

	// Per-project web_research overrides (issue #65): resolve every override
	// against the global block at load. An invalid or security-widening
	// override rejects the whole config (fail closed, never a silent
	// widening); the same resolution runs again in SelectProject.
	for i, p := range cfg.Projects {
		if p.WebResearch == nil {
			continue
		}
		if _, err := resolveProjectWebResearch(cfg.WebResearch, p.WebResearch); err != nil {
			return fmt.Errorf("projects[%d] (%s): %w", i, p.ID, err)
		}
	}

	// Validate backend references in project models
	backendNames := map[string]bool{}
	for _, b := range cfg.Inference.Backends {
		backendNames[b.Name] = true
	}
	for _, p := range cfg.Projects {
		for role, profile := range p.Models {
			if profile.Backend != "" && !backendNames[profile.Backend] {
				return fmt.Errorf("project %q model %q references missing backend %q", p.ID, role, profile.Backend)
			}
			// A profile cannot mix backend with explicit provider or base_url
			if profile.Backend != "" && (profile.Provider != "" || profile.BaseURL != "") {
				return fmt.Errorf("project %q model %q: cannot mix backend with explicit provider or base_url", p.ID, role)
			}
			// Fallback profile: same validation (issue #21, AC-2).
			if profile.Fallback != nil {
				fb := *profile.Fallback
				if fb.Backend != "" && !backendNames[fb.Backend] {
					return fmt.Errorf("project %q model %q fallback references missing backend %q", p.ID, role, fb.Backend)
				}
				if fb.Backend != "" && (fb.Provider != "" || fb.BaseURL != "") {
					return fmt.Errorf("project %q model %q fallback: cannot mix backend with explicit provider or base_url", p.ID, role)
				}
			}
			if err := validateEscalation(profile, fmt.Sprintf("project %q model %q", p.ID, role)); err != nil {
				return err
			}
		}
	}

	// Validate backend references in global models (legacy single-project mode)
	if len(cfg.Projects) == 0 {
		for role, profile := range cfg.Models {
			if profile.Backend != "" && !backendNames[profile.Backend] {
				return fmt.Errorf("models.%s references missing backend %q", role, profile.Backend)
			}
			if profile.Backend != "" && (profile.Provider != "" || profile.BaseURL != "") {
				return fmt.Errorf("models.%s: cannot mix backend with explicit provider or base_url", role)
			}
			if profile.Fallback != nil {
				fb := *profile.Fallback
				if fb.Backend != "" && !backendNames[fb.Backend] {
					return fmt.Errorf("models.%s fallback references missing backend %q", role, fb.Backend)
				}
				if fb.Backend != "" && (fb.Provider != "" || fb.BaseURL != "") {
					return fmt.Errorf("models.%s fallback: cannot mix backend with explicit provider or base_url", role)
				}
			}
			if err := validateEscalation(profile, "models."+role); err != nil {
				return err
			}
		}
	}

	if err := validateReports(cfg); err != nil {
		return err
	}
	return validateInferenceAndWorkers(cfg)
}

// validateInferenceAndWorkers validates the inference backends and workers
// sections regardless of whether projects are present.
func validateInferenceAndWorkers(cfg Config) error {
	// Scheduler policy (issue #117): validated in BOTH modes so a legacy
	// config with an invalid scheduler section still fails loudly.
	if err := validateScheduler(cfg); err != nil {
		return err
	}
	// Validate inference backends
	seenBackends := map[string]int{}
	for i, b := range cfg.Inference.Backends {
		if b.Name == "" {
			return fmt.Errorf("inference.backends[%d]: name is required", i)
		}
		if prev, ok := seenBackends[b.Name]; ok {
			return fmt.Errorf("duplicate backend %q (inference.backends[%d] and inference.backends[%d])", b.Name, prev, i)
		}
		seenBackends[b.Name] = i
	}

	// Validate workers: negative values are rejected; 0 means "not set".
	if cfg.Workers.MaxParallel < 0 {
		return fmt.Errorf("workers.max_parallel must be >= 0")
	}

	// Hybrid inference / cloud provider configuration (issue #106): provider
	// catalog, cloud gates and candidate routes. Runs in both legacy and
	// multi-project mode.
	if err := validateHybridInference(cfg); err != nil {
		return err
	}

	// Automatic block diagnosis opt-in: stage names are validated in both
	// modes so a typo can never silently disable the diagnosis.
	if err := validateBlockDiagnosis(cfg); err != nil {
		return err
	}

	return nil
}

// implicitDefault returns a copy of cfg with the implicit single-project
// semantics for legacy configs. This is the migration adapter: it synthesizes
// one implicit project from the top-level scalars (in memory only).
// For legacy configs, this is essentially identity — the top-level scalars
// already define the project.
func (c Config) implicitDefault() (Config, error) {
	// Legacy mode: the top-level scalars ARE the project.
	// Just return a copy with StateDir absolutized (already done by ReadConfig).
	return c, nil
}

// SelectProject materializes one fully-resolved single-project Config.
// If id is empty:
//   - exactly one enabled project => that project
//   - >1 enabled projects => error listing valid ids
//
// If id is non-empty:
//   - unknown id => error
//
// In legacy mode (no projects), returns the config as-is.
func (c Config) SelectProject(id string) (Config, error) {
	if len(c.Projects) == 0 {
		// Legacy mode: identity
		return c, nil
	}

	// Find enabled projects
	var enabled []Project
	for _, p := range c.Projects {
		if p.Enabled == nil || *p.Enabled {
			enabled = append(enabled, p)
		}
	}

	var selected *Project
	if id == "" {
		if len(enabled) == 1 {
			selected = &enabled[0]
		} else if len(enabled) == 0 {
			return c, fmt.Errorf("no enabled projects in config")
		} else {
			ids := make([]string, 0, len(enabled))
			for _, p := range enabled {
				ids = append(ids, p.ID)
			}
			return c, fmt.Errorf("multiple enabled projects (%s); use -project to select one", strings.Join(ids, ", "))
		}
	} else {
		for i, p := range c.Projects {
			if p.ID == id {
				selected = &c.Projects[i]
				break
			}
		}
		if selected == nil {
			ids := make([]string, 0, len(c.Projects))
			for _, p := range c.Projects {
				ids = append(ids, p.ID)
			}
			return c, fmt.Errorf("unknown project %q (valid: %s)", id, strings.Join(ids, ", "))
		}
		if selected.Enabled != nil && !*selected.Enabled {
			return c, fmt.Errorf("project %q is paused", id)
		}
	}

	// Materialize the effective config
	eff := c
	eff.Projects = nil // Clear the registry in the effective config
	eff.SelectedProjectID = selected.ID

	// Apply project overrides
	if selected.Repo != "" {
		eff.Repo = selected.Repo
	}
	if selected.Milestone != "" {
		eff.Milestone = selected.Milestone
	}
	if selected.Label != "" {
		eff.Label = selected.Label
	}
	if selected.CheckCommands != nil && len(selected.CheckCommands) > 0 {
		eff.CheckCommands = selected.CheckCommands
	}
	if selected.AutoMerge != nil {
		eff.AutoMerge = *selected.AutoMerge
	}

	// local_verify (issue #153): the project block overrides the global
	// default wholesale; its checks list, when set, becomes the effective
	// check commands for this project.
	if selected.LocalVerify != nil {
		eff.LocalVerify = selected.LocalVerify
		if len(selected.LocalVerify.Checks) > 0 {
			eff.CheckCommands = selected.LocalVerify.Checks
		}
	}

	// StateDir: per-project or default <global state_dir>/<id>
	if selected.StateDir != "" {
		if filepath.IsAbs(selected.StateDir) {
			eff.StateDir = filepath.Clean(selected.StateDir)
		} else {
			eff.StateDir = filepath.Join(filepath.Dir(c.Path), selected.StateDir)
		}
		eff.StateDir = filepath.Clean(eff.StateDir)
	} else {
		eff.StateDir = filepath.Join(c.StateDir, selected.ID)
	}

	// Web research (issue #65): resolve the project override over the global
	// block (nil override => the global block verbatim). The merged config is
	// re-validated here too (defense in depth for registry-provided projects);
	// errors carry the project id like the model finalization below.
	if selected.WebResearch != nil {
		mergedWR, err := resolveProjectWebResearch(c.WebResearch, selected.WebResearch)
		if err != nil {
			return c, fmt.Errorf("project %q: %v", selected.ID, err)
		}
		eff.WebResearch = mergedWR
	}

	// Cloud authorization state (issue #106): the selected project inherits
	// the global gate only when it also opted in; its allowlist (when set)
	// narrows which cloud providers this effective config may use.
	eff.CloudEnabled = c.Inference.Cloud.Enabled && selected.Cloud != nil && selected.Cloud.Enabled
	if selected.Cloud != nil && len(selected.Cloud.Providers) > 0 {
		eff.CloudProviders = append([]string(nil), selected.Cloud.Providers...)
	}

	// Model merge: per-role — project role entry wins wholesale per role;
	// roles absent in the project inherit the global profile.
	mergedModels := make(map[string]ModelProfile, len(c.Models))
	for role, profile := range c.Models {
		mergedModels[role] = resolveBackendRef(profile, c.Inference.Backends)
	}
	for role, profile := range selected.Models {
		// Resolve backend reference before provider/base_url defaults
		profile = resolveBackendRef(profile, c.Inference.Backends)
		mergedModels[role] = profile
	}
	eff.Models = mergedModels

	// Finalize merged models: triage inheritance, provider auto-detect,
	// thinking validation, platform guard, allowed models check.
	// Errors are prefixed with the project id so the offending project is
	// named (plan §5: "existing message, prefixed with project id").
	if err := finalizeModels(&eff); err != nil {
		return c, fmt.Errorf("project %q: %v", selected.ID, err)
	}

	return eff, nil
}

// finalizeModels applies the same model finalization that ReadConfig does:
// provider auto-detection, thinking default, triage inheritance,
// platform guard, and allowed models check. Called on the effective
// config after project model merge (issue #18).
func finalizeModels(cfg *Config) error {
	if cfg.Models == nil {
		cfg.Models = map[string]ModelProfile{}
	}
	for _, role := range []string{"investigate", "plan", "implement", "review", "chat"} {
		profile := cfg.Models[role]
		if strings.TrimSpace(profile.ID) == "" {
			return fmt.Errorf("models.%s.id is required", role)
		}
		if profile.Provider == "" {
			profile.Provider, _, _ = cfg.DetectProvider(role)
		}
		if profile.Thinking == "" {
			profile.Thinking = "off"
		}
		switch profile.Thinking {
		case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return fmt.Errorf("models.%s.thinking is invalid: %q", role, profile.Thinking)
		}
		// Fallback validation (issue #21, AC-2).
		if profile.Fallback != nil {
			if err := finalizeFallbackProfile(&profile, role, cfg); err != nil {
				return err
			}
		}
		cfg.Models[role] = profile
	}
	// triage is optional: an absent entry inherits the plan profile
	if profile, ok := cfg.Models["triage"]; !ok || strings.TrimSpace(profile.ID) == "" {
		cfg.Models["triage"] = cfg.Models["plan"]
	} else {
		if profile.Provider == "" {
			profile.Provider, _, _ = cfg.DetectProvider("triage")
		}
		if profile.Thinking == "" {
			profile.Thinking = "off"
		}
		switch profile.Thinking {
		case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return fmt.Errorf("models.triage.thinking is invalid: %q", profile.Thinking)
		}
		if profile.Fallback != nil {
			if err := finalizeFallbackProfile(&profile, "triage", cfg); err != nil {
				return err
			}
		}
		cfg.Models["triage"] = profile
	}
	// Platform guard
	if err := validateModelsForPlatform(cfg.Models, detectPlatform()); err != nil {
		return err
	}
	// Allowed models check
	for _, role := range []string{"investigate", "plan", "implement", "review", "chat", "triage"} {
		if !cfg.ModelAllowed(cfg.Models[role].ID) {
			return fmt.Errorf("model %q is not in allowed_models", cfg.Models[role].ID)
		}
		// Fallback model must also be in allowed_models (issue #21, AC-2).
		if cfg.Models[role].Fallback != nil {
			fb := *cfg.Models[role].Fallback
			if !cfg.ModelAllowed(fb.ID) {
				return fmt.Errorf("models.%s fallback model %q is not in allowed_models", role, fb.ID)
			}
		}
	}
	return nil
}

// finalizeFallbackProfile validates and finalizes a fallback profile in place
// (issue #21, AC-2). It checks: id required, thinking enum, provider detected,
// not identical to the primary (no silent no-op fallback).
func finalizeFallbackProfile(parent *ModelProfile, role string, cfg *Config) error {
	fb := *parent.Fallback
	if strings.TrimSpace(fb.ID) == "" {
		return fmt.Errorf("models.%s.fallback.id is required", role)
	}
	if fb.Provider == "" {
		fb.Provider, _, _ = cfg.DetectProvider(role + ".fallback")
	}
	if fb.Thinking == "" {
		fb.Thinking = "off"
	}
	switch fb.Thinking {
	case "off", "minimal", "low", "medium", "high", "xhigh", "max":
	default:
		return fmt.Errorf("models.%s.fallback.thinking is invalid: %q", role, fb.Thinking)
	}
	if fb.MaxTokens < 0 {
		return fmt.Errorf("models.%s.fallback.max_tokens must not be negative", role)
	}
	// Reject a fallback that resolves to the same PiProviderKey+model as the
	// primary (no silent no-op fallback, AC-2).
	primaryKey := PiProviderKey(*parent)
	fbKey := PiProviderKey(fb)
	if fbKey == primaryKey && fb.ID == parent.ID {
		return fmt.Errorf("models.%s.fallback resolves to the same endpoint and model as the primary (%s/%s); a fallback must target a different backend or model", role, primaryKey, parent.ID)
	}
	parent.Fallback = &fb
	return nil
}

// resolveBackendRef fills provider/base_url/api_key from the named backend
// if profile.Backend is set. Returns the profile unchanged if Backend is empty.
// Fallback profiles get the same resolution (issue #21, AC-1).
func resolveBackendRef(profile ModelProfile, backends []InferenceBackend) ModelProfile {
	if profile.Backend == "" && profile.Fallback == nil {
		return profile
	}
	if profile.Backend != "" {
		for _, b := range backends {
			if b.Name == profile.Backend {
				if profile.Provider == "" {
					profile.Provider = b.Provider
				}
				if profile.BaseURL == "" {
					profile.BaseURL = b.BaseURL
				}
				if profile.APIKey == "" {
					profile.APIKey = b.APIKey
				}
				profile.rawAPIKey = b.rawAPIKey
				// Clear the backend reference so downstream code doesn't see it
				profile.Backend = ""
				break
			}
		}
	}
	// Resolve the fallback backend reference (issue #21).
	if profile.Fallback != nil {
		fb := *profile.Fallback
		if fb.Backend != "" {
			for _, b := range backends {
				if b.Name == fb.Backend {
					if fb.Provider == "" {
						fb.Provider = b.Provider
					}
					if fb.BaseURL == "" {
						fb.BaseURL = b.BaseURL
					}
					if fb.APIKey == "" {
						fb.APIKey = b.APIKey
					}
					fb.rawAPIKey = b.rawAPIKey
					fb.Backend = ""
					break
				}
			}
		}
		profile.Fallback = &fb
	}
	return profile
}
