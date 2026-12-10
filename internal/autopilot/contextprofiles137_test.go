// contextprofiles137_test.go — offline tests for the issue #137 provider-
// aware context optimization profiles: precedence, invalid budgets, model
// windows, missing capabilities and local-to-cloud transitions. No model
// calls, no network, no spend.
package autopilot

import (
	"strings"
	"testing"
)

func profilesTestConfig() Config {
	cfg := testConfig("/tmp/profiles-state")
	cfg.ContextProfiles = ContextProfilesConfig{
		Enabled: true,
		Version: 1,
		Default: ContextBudget{
			TargetInputTokens:      32768,
			HardContextLimit:       65536,
			OutputReserveTokens:    4096,
			ReasoningReserveTokens: 2048,
		},
		Cloud: &ContextBudget{
			TargetInputTokens:         65536,
			HardContextLimit:          131072,
			OutputReserveTokens:       8192,
			CompactionThresholdTokens: 98304,
		},
		Profiles: map[string]ContextBudget{
			"small": {TargetInputTokens: 16384},
			"large": {TargetInputTokens: 65536, HardContextLimit: 131072},
		},
		Overrides: []ContextProfileOverride{
			{Name: "small", Phase: "triage"},
			{Name: "large", Tier: "high"},
			{Name: "large", Phase: "plan", Tier: "high"},
			{Name: "small", Phase: "triage", Tier: "low", Provider: "local"},
		},
	}
	return cfg
}

// TestContextProfilePrecedence pins the resolution order: class base ←
// most specific matching override (field-level merge; config order breaks
// specificity ties).
func TestContextProfilePrecedence(t *testing.T) {
	cfg := profilesTestConfig()
	// No override match: local default unchanged.
	b, trail, err := ResolveContextProfile(cfg, "local", "implement", "medium")
	if err != nil {
		t.Fatal(err)
	}
	if b.TargetInputTokens != 32768 || b.HardContextLimit != 65536 || len(trail) != 1 || trail[0] != "default" {
		t.Fatalf("local default wrong: %+v %v", b, trail)
	}
	// Cloud class switches the base to the independent cloud budget.
	b, trail, err = ResolveContextProfile(cfg, "cloud", "implement", "medium")
	if err != nil {
		t.Fatal(err)
	}
	if b.HardContextLimit != 131072 || b.TargetInputTokens != 65536 || b.CompactionThresholdTokens != 98304 ||
		b.ReasoningReserveTokens != 2048 /* inherited from default */ || trail[1] != "cloud" {
		t.Fatalf("cloud base wrong: %+v %v", b, trail)
	}
	// Tier match (score 1) applies the named profile over the base.
	b, trail, err = ResolveContextProfile(cfg, "local", "implement", "high")
	if err != nil {
		t.Fatal(err)
	}
	if b.TargetInputTokens != 65536 || b.HardContextLimit != 131072 || b.OutputReserveTokens != 4096 /* inherited */ {
		t.Fatalf("tier overlay wrong: %+v %v", b, trail)
	}
	// Most specific match wins: phase+tier (score 2) beats tier alone,
	// and phase+tier+provider (score 3) beats both.
	b, _, err = ResolveContextProfile(cfg, "local", "plan", "high")
	if err != nil {
		t.Fatal(err)
	}
	if b.TargetInputTokens != 65536 {
		t.Fatalf("phase+tier overlay wrong: %+v", b)
	}
	b, _, err = ResolveContextProfile(cfg, "local", "triage", "low")
	if err != nil {
		t.Fatal(err)
	}
	if b.TargetInputTokens != 16384 || b.HardContextLimit != 65536 {
		t.Fatalf("phase+tier+provider overlay wrong: %+v", b)
	}
	// Non-matching overrides never apply; unknown class is an error.
	if _, _, err := ResolveContextProfile(cfg, "satellite", "plan", "low"); err == nil {
		t.Fatal("unknown provider class must be rejected")
	}
	// Disabled config: resolution refuses instead of guessing.
	off := profilesTestConfig()
	off.ContextProfiles.Enabled = false
	if _, _, err := ResolveContextProfile(off, "local", "plan", "low"); err == nil {
		t.Fatal("disabled profiles must not resolve")
	}
}

// TestContextProfileValidation pins "no unsupported settings silently
// accepted": bad versions, impossible budgets, unknown profile references
// and invalid matchers are rejected at load.
func TestContextProfileValidation(t *testing.T) {
	base := profilesTestConfig()
	if err := ValidateContextProfiles(base); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"bad version", func(c *Config) { c.ContextProfiles.Version = 2 }, "version"},
		{"negative budget", func(c *Config) { c.ContextProfiles.Default.TargetInputTokens = -1 }, "negative"},
		{"reserves exceed hard", func(c *Config) {
			c.ContextProfiles.Default.OutputReserveTokens = 70000
		}, "could never fit"},
		{"target leaves no room", func(c *Config) {
			c.ContextProfiles.Default.TargetInputTokens = 62000 // hard 65536 - reserves 6144
		}, "no room for the reserves"},
		{"unknown profile reference", func(c *Config) {
			c.ContextProfiles.Overrides[0].Name = "ghost"
		}, "unknown profile"},
		{"invalid tier", func(c *Config) { c.ContextProfiles.Overrides[2].Tier = "extreme" }, "tier"},
		{"invalid provider class", func(c *Config) {
			c.ContextProfiles.Overrides[2].Provider = "satellite"
		}, "provider"},
		{"cloud budget invalid", func(c *Config) { c.ContextProfiles.Cloud.HardContextLimit = -5 }, "negative"},
	}
	copyOverrides := func(c *Config) {
		c.ContextProfiles.Overrides = append([]ContextProfileOverride(nil), base.ContextProfiles.Overrides...)
	}
	for _, tc := range cases {
		cfg := base
		copyOverrides(&cfg) // slice copy: mutations must not leak across cases
		tc.mut(&cfg)
		err := ValidateContextProfiles(cfg)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got err=%v, want containing %q", tc.name, err, tc.want)
		}
	}
	// Disabled configs skip validation entirely: legacy behavior.
	off := base
	off.ContextProfiles = ContextProfilesConfig{}
	if err := ValidateContextProfiles(off); err != nil {
		t.Fatalf("legacy config must load untouched: %v", err)
	}
}

// TestContextProfileModelWindow covers the model-window cross-check and
// the missing-capability case (undeclared window: flagged by diagnostics,
// never guessed or enforced).
func TestContextProfileModelWindow(t *testing.T) {
	cfg := profilesTestConfig()
	cfg.Models["implement"] = ModelProfile{Provider: "omlx", ID: "coder", ContextWindow: 131072}
	if err := ValidateContextProfiles(cfg); err != nil {
		t.Fatalf("declared window fitting the limit must load: %v", err)
	}
	// Cloud profile hard limit (131072) fits; a smaller declared window
	// must be rejected for the cloud-class role... (implement is local here):
	cfg.Models["implement"] = ModelProfile{Provider: "omlx", ID: "coder", ContextWindow: 32768} // below local hard 65536
	err := ValidateContextProfiles(cfg)
	if err == nil || !strings.Contains(err.Error(), "context_window") {
		t.Fatalf("window below effective hard limit must be rejected: %v", err)
	}
	// Missing capability: undeclared windows are not an error; diagnostics
	// flag them explicitly.
	cfg.Models["implement"] = ModelProfile{Provider: "omlx", ID: "coder"}
	if err := ValidateContextProfiles(cfg); err != nil {
		t.Fatalf("undeclared window must not fail validation: %v", err)
	}
	docs := strings.Join(ContextProfilesDiagnostics(cfg), "\n")
	if !strings.Contains(docs, "window=undeclared") || !strings.Contains(docs, "class=local") {
		t.Fatalf("diagnostics missing window/class info:\n%s", docs)
	}
	// Disabled: a single notice line.
	off := profilesTestConfig()
	off.ContextProfiles.Enabled = false
	if got := ContextProfilesDiagnostics(off); len(got) != 1 || !strings.Contains(got[0], "disabled") {
		t.Fatalf("disabled diagnostics wrong: %+v", got)
	}
}

// TestContextAdmissionAndLocalToCloudTransition covers the fail-safe
// admission boundary: a request that cannot fit is refused (oversized input
// is never sent), while the SAME request fits under the independent cloud
// budget — the local-to-cloud transition widens the profile, never silently
// downgrades quality.
func TestContextAdmissionAndLocalToCloudTransition(t *testing.T) {
	cfg := profilesTestConfig()
	local, _, err := ResolveContextProfile(cfg, "local", "", "")
	if err != nil {
		t.Fatal(err)
	}
	cloud, _, err := ResolveContextProfile(cfg, "cloud", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// ~28K token request: fits local (28k + 6144 reserves ≤ 65536).
	if err := AdmitContextBudget(local, 28000); err != nil {
		t.Fatalf("fits locally: %v", err)
	}
	// 60K request: local hard limit + reserves refuse it BEFORE transmission.
	err = AdmitContextBudget(local, 60000)
	if err == nil || !strings.Contains(err.Error(), "never transmitted") {
		t.Fatalf("oversized local request must be refused: %v", err)
	}
	// The SAME request fits the cloud profile (131072 hard, 8192 reserves):
	// the transition is a profile change, not a quality downgrade.
	if err := AdmitContextBudget(cloud, 60000); err != nil {
		t.Fatalf("fits cloud profile: %v", err)
	}
	// Exactly at the boundary is admitted; one token over is refused.
	reserves := local.OutputReserveTokens + local.ReasoningReserveTokens
	if err := AdmitContextBudget(local, local.HardContextLimit-reserves); err != nil {
		t.Fatalf("boundary must be admitted: %v", err)
	}
	if err := AdmitContextBudget(local, local.HardContextLimit-reserves+1); err == nil {
		t.Fatal("one token over the boundary must be refused")
	}
	// Zero hard limit = no declared boundary (legacy behavior): admit.
	if err := AdmitContextBudget(ContextBudget{}, 999999); err != nil {
		t.Fatalf("undeclared hard limit must admit: %v", err)
	}
}

// TestContextClassForProvider: catalog Kind drives the class; unknown
// providers are local (never silently treated as paid cloud).
func TestContextClassForProvider(t *testing.T) {
	cfg := profilesTestConfig()
	cfg.Inference.Providers = []InferenceProvider{{Name: "omlx", Kind: "local"}, {Name: "far", Kind: "cloud"}}
	if got := ContextClassForProvider(cfg, "omlx"); got != "local" {
		t.Fatalf("omlx class = %q", got)
	}
	if got := ContextClassForProvider(cfg, "far"); got != "cloud" {
		t.Fatalf("far class = %q", got)
	}
	if got := ContextClassForProvider(cfg, "mystery"); got != "local" {
		t.Fatalf("unknown provider must be local, got %q", got)
	}
}
