package autopilot

// Adaptive tier routing tests (issue #126): deterministic tier selection
// from the validated assessments, unknown policies, the independent review
// floor, privacy gates, per-attempt persistence and the load-time contract
// — all offline (temp git worktrees only where freshness is exercised).

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// tierFixture builds the standard 3-tier block: economy/standard/strong.
func tierFixture() *ModelTiersConfig {
	return &ModelTiersConfig{
		Enabled: true,
		Tiers: []ModelTier{
			{Name: "economy", Profile: ModelProfile{Provider: "omlx", ID: "small", Thinking: "off"}},
			{Name: "standard", Profile: ModelProfile{Provider: "omlx", ID: "mid", Thinking: "low"}},
			{Name: "strong", Profile: ModelProfile{Provider: "omlx", ID: "large", Thinking: "medium",
				Escalation: &ModelEscalation{Chain: []string{"xl"}}}},
		},
	}
}

// tierApp returns an app with tier routing enabled on the given roles.
func tierApp(t *testing.T, roles ...string) *App {
	t.Helper()
	a := newAssessApp(t)
	for _, r := range roles {
		p := a.cfg.Models[r]
		p.Tiers = tierFixture()
		a.cfg.Models[r] = p
	}
	return a
}

// recordTriageRating materializes a triage assessment with all complexity
// dimensions at c and all risk dimensions at r.
func recordTriageRating(t *testing.T, a *App, issue int, source string, c ComplexityRating, r RiskRating) {
	t.Helper()
	cd := ComplexityDimensions{ScopeCoupling: c, ArchitecturalNovelty: c, ExternalUnknowns: c, Testability: c, MigrationCompat: c}
	rd := RiskDimensions{AuthSecurity: r, DataLoss: r, PublicContracts: r, Concurrency: r, ProductionDeployment: r, FinancialControls: r}
	a0 := ComplexityAssessment{SchemaVersion: ComplexitySchemaVersion, ComplexityDimensions: cd, RiskDimensions: rd,
		Evidence: []string{"fixture rating"}}
	a0.Complexity, a0.Risk = assessmentFloor(a0)
	s := a.snapshot()
	s.Issue.Number = issue
	s.RunID = "run-tier"
	if err := a.RecordComplexityAssessment(context.Background(), s, source, "tier fixture", a0); err != nil {
		t.Fatal(err)
	}
}

func tierState(issue int) State {
	s := State{}
	s.Issue.Number = issue
	s.RunID = "run-tier"
	return s
}

// tierGitRepo builds a tiny git worktree so plan assessments bind to a base
// SHA (freshness) in tier tests.
func tierGitRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")
	return repo
}

// recordPlanRating materializes a FRESH plan assessment with all complexity
// dimensions at c and all risk dimensions at r (worktree-bound).
func recordPlanRating(t *testing.T, a *App, s State, c ComplexityRating, r RiskRating) {
	t.Helper()
	pa := planAssessFixture()
	cd := ComplexityDimensions{ScopeCoupling: c, ArchitecturalNovelty: c, ExternalUnknowns: c, Testability: c, MigrationCompat: c}
	rd := RiskDimensions{AuthSecurity: r, DataLoss: r, PublicContracts: r, Concurrency: r, ProductionDeployment: r, FinancialControls: r}
	pa.ComplexityDimensions, pa.RiskDimensions = cd, rd
	pa.Complexity, pa.Risk = assessmentFloor(pa.ComplexityAssessment)
	if err := a.RecordPlanAssessment(context.Background(), s, pa); err != nil {
		t.Fatal(err)
	}
}

// Legacy configs keep fixed models: no tiers block = adaptive routing off.
func TestAdaptiveTiersLegacyUnchanged(t *testing.T) {
	a := tierApp(t, "implement")
	// Remove the block from a role: legacy behavior must be identical.
	delete(a.cfg.Models, "review")
	a.cfg.Models["review"] = ModelProfile{Provider: "omlx", ID: "reviewer"}
	s := tierState(1)
	if a.AdaptiveTiers(s, "review") {
		t.Fatal("legacy role must not route adaptively")
	}
	if _, ok := a.TierFor(context.Background(), s, "review"); ok {
		t.Fatal("legacy role TierFor must not apply")
	}
	// A role the assessment streams do not cover (verify) never adapts.
	if a.AdaptiveTiers(s, "verify") {
		t.Fatal("verify must stay legacy")
	}
}

// Precedence: the explicit per-session /use override wins over tiers.
func TestAdaptiveTiersOverrideWins(t *testing.T) {
	a := tierApp(t, "implement")
	s := tierState(1)
	s.RoleModels = map[string]string{"implement": "manual-pick"}
	if a.AdaptiveTiers(s, "implement") {
		t.Fatal("a /use override must suppress adaptive routing")
	}
}

// AC: easy tasks route economy models before the first attempt.
func TestTierForStrengthMapping(t *testing.T) {
	a := tierApp(t, "investigate", "plan", "implement")
	ctx := context.Background()

	// Low/low triage -> economy for investigate.
	recordTriageRating(t, a, 1, ComplexitySourceTriage, ComplexityLow, RiskLow)
	td, ok := a.TierFor(ctx, tierState(1), "investigate")
	if !ok || !td.Wait && td.Tier == nil {
		t.Fatalf("decision not produced: %+v", td)
	}
	if td.Tier.Name != "economy" || td.Strength != 0 {
		t.Fatalf("low/low must route economy: %+v", td)
	}
	if !strings.Contains(td.Reason, "low/low") {
		t.Errorf("reason must cite the ratings: %q", td.Reason)
	}

	// Medium complexity -> standard (middle tier).
	recordTriageRating(t, a, 2, ComplexitySourceTriage, ComplexityMedium, RiskLow)
	td, _ = a.TierFor(ctx, tierState(2), "plan")
	if td.Tier.Name != "standard" {
		t.Fatalf("medium complexity must route standard: %+v", td)
	}

	// High complexity -> strong.
	recordTriageRating(t, a, 3, ComplexitySourceTriage, ComplexityHigh, RiskLow)
	td, _ = a.TierFor(ctx, tierState(3), "investigate")
	if td.Tier.Name != "strong" {
		t.Fatalf("high complexity must route strong: %+v", td)
	}

	// High risk floor: LOW complexity + HIGH risk still routes strong —
	// risk is never traded down for cheapness.
	recordTriageRating(t, a, 4, ComplexitySourceTriage, ComplexityLow, RiskHigh)
	td, _ = a.TierFor(ctx, tierState(4), "plan")
	if td.Tier.Name != "strong" {
		t.Fatalf("high risk floor must route strong: %+v", td)
	}

	// Unknown complexity dimension -> unknown policy path, never economy.
	recordTriageRating(t, a, 5, ComplexitySourceTriage, ComplexityUnknown, RiskLow)
	td, _ = a.TierFor(ctx, tierState(5), "investigate")
	if !td.Unknown || !td.Wait {
		t.Fatalf("unknown classification must wait by default: %+v", td)
	}
}

// Unknown classification: default waits resumably; "strongest" routes the
// strongest tier. Neither ever downgrades silently.
func TestTierForUnknownPolicy(t *testing.T) {
	a := tierApp(t, "implement")
	ctx := context.Background()
	s := tierState(6)

	// No assessment at all -> wait.
	td, ok := a.TierFor(ctx, s, "implement")
	if !ok || !td.Unknown || !td.Wait || td.Tier != nil {
		t.Fatalf("missing assessment must wait: %+v (ok=%t)", td, ok)
	}

	// unknown_policy=strongest -> strong tier, no wait.
	a.cfg.Models["implement"].Tiers.UnknownPolicy = TierUnknownStrongest
	td, _ = a.TierFor(ctx, s, "implement")
	if td.Wait || td.Tier == nil || td.Tier.Name != "strong" {
		t.Fatalf("strongest policy must route strong: %+v", td)
	}
	if !strings.Contains(td.Reason, "strongest") {
		t.Errorf("reason must cite the policy: %q", td.Reason)
	}
}

// Two-tier configs never route medium into the economy tier: with only
// economy+strong, medium complexity runs strong (a downgrade is never
// silent).
func TestTierTwoTierMapping(t *testing.T) {
	a := tierApp(t, "implement")
	a.checkout = tierGitRepo(t)
	tf := a.cfg.Models["implement"].Tiers
	tf.Tiers = []ModelTier{tf.Tiers[0], tf.Tiers[2]} // economy, strong
	s := a.snapshot()
	s.Issue.Number = 7
	// Medium complexity on the PLAN stream (implement's source).
	recordPlanRating(t, a, s, ComplexityMedium, RiskLow)
	td, _ := a.TierFor(context.Background(), s, "implement")
	if td.Tier == nil || td.Tier.Name != "strong" {
		t.Fatalf("medium with two tiers must route strong: %+v", td)
	}
}

// Independent review floor: review is bumped one tier above the assessed
// strength whenever a stronger tier exists.
func TestTierReviewFloor(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")

	a := tierApp(t, "implement", "review")
	a.checkout = repo
	ctx := context.Background()

	// A LOW plan assessment, freshly recorded against the worktree.
	s := a.snapshot()
	s.Issue.Number = 8
	s.RunID = "run-tier"
	pa := planAssessFixture()
	cd := ComplexityDimensions{ScopeCoupling: ComplexityLow, ArchitecturalNovelty: ComplexityLow,
		ExternalUnknowns: ComplexityLow, Testability: ComplexityLow, MigrationCompat: ComplexityLow}
	rd := RiskDimensions{AuthSecurity: RiskLow, DataLoss: RiskLow, PublicContracts: RiskLow,
		Concurrency: RiskLow, ProductionDeployment: RiskLow, FinancialControls: RiskLow}
	pa.ComplexityDimensions, pa.RiskDimensions = cd, rd
	pa.Complexity, pa.Risk = assessmentFloor(pa.ComplexityAssessment)
	if err := a.RecordPlanAssessment(context.Background(), s, pa); err != nil {
		t.Fatal(err)
	}

	// implement runs economy on low/low ...
	td, _ := a.TierFor(ctx, tierState(8), "implement")
	if td.Tier.Name != "economy" {
		t.Fatalf("implement low/low must be economy: %+v", td)
	}
	// ... but review is bumped one tier: economy -> standard.
	td2, _ := a.TierFor(ctx, tierState(8), "review")
	if td2.Tier.Name != "standard" {
		t.Fatalf("review floor must bump one tier: %+v", td2)
	}
	if !strings.Contains(td2.Reason, "review floor") {
		t.Errorf("bump must be explained: %q", td2.Reason)
	}
	// A high-risk assessment: the strong tier is the ceiling — the floor
	// never routes beyond it.
	recordTriageRating(t, a, 9, ComplexitySourceTriage, ComplexityLow, RiskHigh)
	pa2 := pa
	pa2.RiskDimensions.AuthSecurity = RiskHigh
	pa2.Complexity, pa2.Risk = assessmentFloor(pa2.ComplexityAssessment)
	if err := a.RecordPlanAssessment(context.Background(), s, pa2); err != nil {
		t.Fatal(err)
	}
	td3, _ := a.TierFor(ctx, tierState(8), "review")
	if td3.Tier == nil || td3.Tier.Name != "strong" {
		t.Fatalf("high risk review must stay within the ceiling: %+v", td3)
	}
}

// #113 stays the only escalation path: a selected tier keeps its own
// escalation chain for the existing engine, and no tier block can disable it.
func TestTierEscalationPreserved(t *testing.T) {
	a := tierApp(t, "implement")
	a.checkout = tierGitRepo(t)
	tiers := a.cfg.Models["implement"].Tiers.Tiers
	strong := tiers[len(tiers)-1].Profile
	if strong.Escalation == nil || len(strong.Escalation.Chain) == 0 {
		t.Fatal("tier profile lost its escalation chain")
	}
	// Selecting the strong tier hands the profile (with chain) to the
	// unchanged #113 engine — verify via a high plan assessment.
	s := a.snapshot()
	s.Issue.Number = 10
	recordPlanRating(t, a, s, ComplexityHigh, RiskLow)
	td, _ := a.TierFor(context.Background(), s, "implement")
	if td.Tier == nil || td.Tier.Profile.Escalation != strong.Escalation {
		t.Fatalf("escalation chain must survive tier selection: %+v", td)
	}
}

// Staleness is never silent: an implement/review attempt whose plan
// assessment went stale (base moved) is unknown, never a cheap default.
func TestTierPlanStalenessIsUnknown(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "one")

	a := tierApp(t, "implement")
	a.checkout = repo
	s := a.snapshot()
	s.Issue.Number = 9
	s.RunID = "run-tier-stale"
	if err := a.RecordPlanAssessment(context.Background(), s, planAssessFixture()); err != nil {
		t.Fatal(err)
	}
	// Fresh plan (high/medium fixture) -> implement routes strong.
	td, _ := a.TierFor(context.Background(), s, "implement")
	if td.Tier == nil || td.Tier.Name != "strong" {
		t.Fatalf("fresh high plan must route strong: %+v", td)
	}
	// Base moves: the assessment is stale -> unknown, never reused.
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "two")
	td, _ = a.TierFor(context.Background(), s, "implement")
	if !td.Unknown || !td.Wait {
		t.Fatalf("stale plan assessment must wait: %+v", td)
	}
}

// The tier decision feeds the candidate router verbatim: the effective
// tier, ratings and source are persisted per attempt alongside the actual
// model and rejection reasons.
func TestTierDecisionPersistedPerAttempt(t *testing.T) {
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-tier-test-not-real")
	t.Cleanup(func() { os.Unsetenv("HYBRID_TEST_CLOUD_KEY") })
	dir := t.TempDir()
	cfg := Config{
		Repo: "owner/repo", StateDir: dir,
		Inference: Inference{Providers: []InferenceProvider{
			{Name: "mac", Kind: "local", Protocol: "omlx", BaseURL: "http://mac:8000/v1"},
		}},
		Models: map[string]ModelProfile{
			"implement": {Provider: "mac", ID: "qwen2.5:7b", Candidates: []ModelCandidate{
				{Provider: "mac", Model: "qwen2.5:7b"},
			}},
		},
	}
	decision := RouteStage(cfg, "implement", RouteOptions{
		Tier: "economy", Complexity: "low", Risk: "low", AssessmentSource: "triage",
	})
	if !decision.HasSelection() {
		t.Fatalf("local candidate must route: %+v", decision)
	}
	if decision.Tier != "economy" || decision.Complexity != "low" || decision.Risk != "low" ||
		decision.AssessmentSource != "triage" || decision.Model != "qwen2.5:7b" {
		t.Fatalf("tier context lost: %+v", decision)
	}
	// Durable per-attempt record carries the tier fields.
	recordRoutingDecision(dir, decision)
	data, err := os.ReadFile(filepath.Join(dir, "routing-decisions.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var line RoutingDecision
	if err := json.Unmarshal([]byte(strings.SplitN(strings.TrimSpace(string(data)), "\n", 2)[0]), &line); err != nil {
		t.Fatal(err)
	}
	if line.Tier != "economy" || line.Model != "qwen2.5:7b" {
		t.Fatalf("persisted decision lost tier context: %+v", line)
	}
}

// Privacy: the tier machinery adds no new egress — a cloud candidate in a
// tier is rejected while the cloud gate is closed.
func TestTierCloudGatePrivacy(t *testing.T) {
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-tier-test-not-real")
	t.Cleanup(func() { os.Unsetenv("HYBRID_TEST_CLOUD_KEY") })
	dir := t.TempDir()
	cfg := Config{
		Repo: "owner/repo", StateDir: dir,
		Inference: Inference{Providers: []InferenceProvider{
			{Name: "mac", Kind: "local", Protocol: "omlx", BaseURL: "http://mac:8000/v1"},
			{Name: "cloudy", Kind: "cloud", Protocol: "openai-compatible", BaseURL: "https://cloud.example/v1",
				APIKey: "sk-tier-test-not-real"},
		}},
		Models: map[string]ModelProfile{
			"implement": {Provider: "cloudy", ID: "big", Candidates: []ModelCandidate{
				{Provider: "cloudy", Model: "big"},
			}},
		},
	}
	// Cloud gate closed (CloudDisabled default): the tier candidate is
	// unauthorized — same gate as legacy routing, nothing bypassed.
	cfg.CloudDisabled = true
	decision := RouteStage(cfg, "implement", RouteOptions{Tier: "strong"})
	if decision.HasSelection() {
		t.Fatalf("closed cloud gate must not route: %+v", decision)
	}
	if len(decision.Rejections) != 1 || decision.Rejections[0].Reason != RejectUnauthorized {
		t.Fatalf("expected unauthorized rejection: %+v", decision.Rejections)
	}
}

// #113 integration note: verified above via TestTierEscalationPreserved.

// YAML contract: the tiers block parses into the typed config.
func TestModelTiersYAMLContract(t *testing.T) {
	var cfg ModelTiersConfig
	src := `
enabled: true
unknown_policy: strongest
tiers:
  - name: economy
    profile: {provider: omlx, id: small}
  - name: strong
    profile: {provider: omlx, id: large, candidates: [{provider: omlx, model: large}]}
`
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.UnknownPolicy != "strongest" || len(cfg.Tiers) != 2 {
		t.Fatalf("tiers block lost in YAML: %+v", cfg)
	}
	if cfg.Tiers[1].Profile.ID != "large" || len(cfg.Tiers[1].Profile.Candidates) != 1 {
		t.Fatalf("tier profile lost: %+v", cfg.Tiers[1])
	}
}

// Load-time contract for the tiers block.
func TestValidateModelTiers(t *testing.T) {
	catalog := map[string]InferenceProvider{
		"mac": {Name: "mac", Kind: "local", Protocol: "omlx", BaseURL: "http://mac:8000/v1"},
	}
	base := ModelTiersConfig{Enabled: true, Tiers: []ModelTier{
		{Name: "economy", Profile: ModelProfile{Provider: "mac", ID: "small"}},
		{Name: "strong", Profile: ModelProfile{Provider: "mac", ID: "large"}},
	}}
	if err := validateModelTiers(Config{}, catalog, "models.implement", &base); err != nil {
		t.Fatalf("valid tiers must pass: %v", err)
	}
	if err := validateModelTiers(Config{}, catalog, "models.implement", nil); err != nil {
		t.Fatalf("absent block is legacy: %v", err)
	}
	disabled := base
	disabled.Enabled = false
	if err := validateModelTiers(Config{}, catalog, "models.implement", &disabled); err != nil {
		t.Fatalf("disabled block must pass untouched: %v", err)
	}
	cases := map[string]ModelTiersConfig{
		"empty list":     {Enabled: true},
		"bad policy":     {Enabled: true, UnknownPolicy: "cheapest", Tiers: base.Tiers},
		"duplicate name": {Enabled: true, Tiers: []ModelTier{{Name: "x", Profile: ModelProfile{ID: "a"}}, {Name: "x", Profile: ModelProfile{ID: "b"}}}},
		"no model":       {Enabled: true, Tiers: []ModelTier{{Name: "x", Profile: ModelProfile{Provider: "mac"}}}},
		"unknown catalog provider": {Enabled: true, Tiers: []ModelTier{{Name: "x",
			Profile: ModelProfile{Provider: "ghost", ID: "m", Candidates: []ModelCandidate{{Provider: "ghost", Model: "m"}}}}}},
	}
	for name, c := range cases {
		if err := validateModelTiers(Config{}, catalog, "models.implement", &c); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}
