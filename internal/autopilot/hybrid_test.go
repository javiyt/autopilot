package autopilot

// Focused tests for the hybrid inference and cloud provider configuration
// (issue #106): provider catalog validation, the double cloud gate,
// per-project opt-in/opt-out, per-phase ordered candidates, and the
// resolution helper. Legacy configs (no new fields) must load unchanged —
// that is covered by TestReadConfigLegacyUnchanged and the rest of the
// untouched suite.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hybridCatalogYAML is a valid local-first provider catalog: one local
// omlx backend and one paid cloud provider with an env-backed key.
const hybridCatalogYAML = `inference:
  providers:
    - name: mac-studio
      kind: local
      protocol: omlx
      base_url: http://mac-studio:8000/v1
      capabilities: [chat, thinking]
      models:
        - id: qwen2.5:7b
          context_window: 32768
          max_output_tokens: 8192
          request_timeout_seconds: 300
          tariff_reference: "local: no tariff"
        - id: qwen2.5:1.5b
      health:
        probe_timeout_seconds: 10
        max_failures: 3
        cooldown_seconds: 60
      budget:
        max_usd_per_month: 0
    - name: qwencloud
      kind: cloud
      protocol: openai-compatible
      base_url: https://dashscope.aliyuncs.com/compatible-mode/v1
      region: ap-southeast-1
      api_key: ${HYBRID_TEST_CLOUD_KEY}
      credential_type: paid_api
      tariff_reference: "https://example.com/pricing"
      capabilities: [chat, tools]
      models:
        - id: qwen3-coder
          context_window: 131072
          max_output_tokens: 16384
          tariff_reference: "pay-as-you-go"
      budget:
        max_usd_per_month: 25
    - name: backup-cloud
      kind: cloud
      protocol: openai-compatible
      base_url: https://backup.example.com/v1
      api_key: ${HYBRID_TEST_CLOUD_KEY}
      models:
        - id: backup-model
`

// allowCloudModel extends a base config's allowed_models with the cloud
// catalog model so cloud candidates pass the allowed_models gate.
func allowCloudModel(base string) string {
	return strings.Replace(base, "  - qwen2.5:1.5b", "  - qwen2.5:1.5b\n  - qwen3-coder", 1)
}

// hybridCatalogWithCloud opens the global cloud gate inside the catalog's
// inference block (a single inference: mapping keeps the YAML unambiguous).
func hybridCatalogWithCloud() string {
	// Issue #110: enabling cloud requires an explicit finite monthly budget
	// and configured tariffs — the helpers inject both.
	return strings.Replace(hybridCatalogYAML,
		"inference:\n  providers:",
		"inference:\n  cloud:\n    enabled: true\n    budget:\n      monthly_usd: 5\n"+
			"  tariffs:\n"+
			"    - provider: qwencloud\n"+
			"      currency: USD\n"+
			"      version: test-1\n"+
			"      models:\n"+
			"        - id: qwen3-coder\n"+
			"          input_per_mtok: 100000\n"+
			"          output_per_mtok: 400000\n"+
			"        - id: qwen3-max\n"+
			"          input_per_mtok: 200000\n"+
			"          output_per_mtok: 800000\n"+
			"  providers:", 1)
}

// writeHybridConfig writes a config with the catalog, a base model set and
// candidate entries spliced under the plan role, and returns its path.
// candidatesYAML holds the candidate entries indented at 4 spaces (may be
// empty); cloudGate opens the global gate when true.
func writeHybridConfig(t *testing.T, candidatesYAML string, cloudGate bool) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	catalog := hybridCatalogYAML
	if cloudGate {
		catalog = hybridCatalogWithCloud()
	}
	models := strings.Replace(helperConfigBase("./state"),
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium",
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium\n"+candidatesYAML, 1)
	models = allowCloudModel(models)
	content := "repo: owner/repo\n" + catalog + "\n" + models
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHybridConfigLoadsValidLocalFirst(t *testing.T) {
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-test-not-real")
	defer os.Unsetenv("HYBRID_TEST_CLOUD_KEY")
	path := writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        thinking: medium
      - provider: qwencloud
        model: qwen3-coder
`, true)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("valid hybrid config must load: %v", err)
	}
	if len(cfg.Inference.Providers) != 3 {
		t.Fatalf("expected 3 catalog providers, got %d", len(cfg.Inference.Providers))
	}
	// The credential expands at runtime but the route stays env-backed.
	prov, _ := providerByName(cfg.Inference.Providers, "qwencloud")
	if prov.APIKey != "sk-test-not-real" {
		t.Errorf("expected expanded key, got %q", prov.APIKey)
	}
	// Legacy mode: the global gate alone decides cloud authorization.
	if !cfg.CloudEnabled {
		t.Error("legacy config with cloud enabled must set CloudEnabled")
	}
	routes := ResolveRoleCandidates(cfg, "plan")
	if len(routes) != 2 {
		t.Fatalf("expected 2 resolved candidates, got %d", len(routes))
	}
	// Local-first order is preserved.
	if routes[0].Provider != "mac-studio" || routes[0].Cloud || !routes[0].Authorized {
		t.Errorf("first candidate must be the authorized local route: %+v", routes[0])
	}
	if !routes[1].Cloud || !routes[1].Authorized {
		t.Errorf("cloud candidate must be authorized when the gate is open: %+v", routes[1])
	}
	if routes[1].Protocol != "openai-compatible" || routes[1].Region != "ap-southeast-1" {
		t.Errorf("cloud route metadata lost: %+v", routes[1])
	}
	// Roles without candidates keep legacy routing (nil).
	if ResolveRoleCandidates(cfg, "implement") != nil {
		t.Error("roles without candidates must resolve to nil")
	}
}

func TestHybridCloudDisabledByDefault(t *testing.T) {
	path := writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
`, false)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("local-only hybrid config must load: %v", err)
	}
	if cfg.Inference.Cloud.Enabled || cfg.CloudEnabled {
		t.Error("cloud must be disabled by default")
	}
	routes := ResolveRoleCandidates(cfg, "plan")
	if len(routes) != 1 || routes[0].Cloud || !routes[0].Authorized {
		t.Errorf("local route must resolve authorized: %+v", routes)
	}
}

func TestHybridCloudCandidateRejectedWhenGateClosed(t *testing.T) {
	// Cloud is disabled (no inference.cloud block): a cloud candidate is an
	// unsafe cloud policy and must reject the whole config.
	path := writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
      - provider: qwencloud
        model: qwen3-coder
`, false)
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "inference.cloud.enabled is false") {
		t.Fatalf("cloud candidate with closed gate must be rejected, got: %v", err)
	}
}

func TestHybridUnknownProviderRouteRejected(t *testing.T) {
	path := writeHybridConfig(t, `    candidates:
      - provider: nowhere
        model: qwen2.5:7b
`, false)
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), `unknown provider "nowhere"`) {
		t.Fatalf("unknown provider must be rejected, got: %v", err)
	}
}

func TestHybridUnknownModelRejected(t *testing.T) {
	path := writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: gpt-9-not-in-catalog
`, false)
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("unknown catalog model must be rejected, got: %v", err)
	}
}

func TestHybridCandidateNotAllowedModelRejected(t *testing.T) {
	// The model exists in the catalog but not in allowed_models.
	base := strings.Replace(helperConfigBase("./state"),
		"allowed_models:\n  - qwen2.5:7b\n  - qwen2.5:1.5b",
		"allowed_models:\n  - qwen2.5:7b", 1)
	base = strings.Replace(base,
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium",
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium\n    candidates:\n      - provider: mac-studio\n        model: qwen2.5:1.5b", 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "repo: owner/repo\n" + hybridCatalogYAML + "\n" + base
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "not in allowed_models") {
		t.Fatalf("candidate model outside allowed_models must be rejected, got: %v", err)
	}
}

func TestHybridFirstCandidateMustBePrimary(t *testing.T) {
	path := writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: qwen2.5:1.5b
`, false)
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "must match the role's declared model") {
		t.Fatalf("first candidate mismatch must be rejected, got: %v", err)
	}
}

func TestHybridLiteralCloudCredentialRejected(t *testing.T) {
	body := strings.Replace(hybridCatalogYAML,
		"api_key: ${HYBRID_TEST_CLOUD_KEY}", "api_key: sk-literal-forbidden", 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "repo: owner/repo\n" + body + helperConfigBase("./state")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "literal credentials are forbidden") {
		t.Fatalf("literal cloud credential must be rejected, got: %v", err)
	}
}

func TestHybridSubscriptionRequiresUnattended(t *testing.T) {
	dir := t.TempDir()
	// Subscription without the attestation: rejected (fail closed — this
	// controller runs unattended 24/7).
	body := strings.Replace(hybridCatalogYAML,
		"credential_type: paid_api",
		"credential_type: subscription", 1)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("repo: owner/repo\n"+body+helperConfigBase("./state")), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "subscription credentials are rejected") {
		t.Fatalf("unattested subscription must be rejected, got: %v", err)
	}
	// With the attestation the same config loads.
	bodyAttested := strings.Replace(hybridCatalogYAML,
		"credential_type: paid_api",
		"credential_type: subscription\n      unattended: true", 1)
	path2 := filepath.Join(dir, "attested.yaml")
	if err := os.WriteFile(path2, []byte("repo: owner/repo\n"+bodyAttested+helperConfigBase("./state")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(path2); err != nil {
		t.Fatalf("attested subscription provider must load: %v", err)
	}
}

func TestHybridProviderValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		catalog string
		want    string
	}{
		{"missing name", `inference:
  providers:
    - kind: local
      protocol: ollama
`, "name is required"},
		{"bad kind", `inference:
  providers:
    - name: p
      kind: satellite
      protocol: ollama
`, "kind must be"},
		{"bad protocol", `inference:
  providers:
    - name: p
      kind: local
      protocol: grpc
`, "protocol"},
		{"cloud without base_url", `inference:
  providers:
    - name: p
      kind: cloud
      protocol: openai
`, "cloud providers require base_url"},
		{"bad url", `inference:
  providers:
    - name: p
      kind: cloud
      protocol: openai
      base_url: ftp://example.com
`, "http or https"},
		{"duplicate provider", `inference:
  providers:
    - name: p
      kind: local
      protocol: ollama
    - name: p
      kind: local
      protocol: ollama
`, "duplicate provider"},
		{"duplicate model", `inference:
  providers:
    - name: p
      kind: local
      protocol: ollama
      models:
        - id: m
        - id: m
`, "duplicate model"},
		{"negative limit", `inference:
  providers:
    - name: p
      kind: local
      protocol: ollama
      models:
        - id: m
          context_window: -1
`, "must not be negative"},
		{"negative budget", `inference:
  providers:
    - name: p
      kind: local
      protocol: ollama
      budget:
        max_usd_per_month: -5
`, "budget"},
		{"unknown capability", `inference:
  providers:
    - name: p
      kind: local
      protocol: ollama
      capabilities: [telepathy]
`, "unknown capability"},
		{"bad credential type", `inference:
  providers:
    - name: p
      kind: cloud
      protocol: openai
      base_url: https://example.com/v1
      credential_type: goodwill
`, "credential_type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			content := "repo: owner/repo\n" + tc.catalog + helperConfigBase("./state")
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := ReadConfig(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got: %v", tc.want, err)
			}
		})
	}
}

// hybridMultiProjectYAML is a two-project registry over the catalog: alpha
// opts in to qwencloud (allowlisted) with a cloud fallback candidate, beta
// never does and stays local-only.
func hybridMultiProjectYAML() string {
	return `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    cloud:
      enabled: true
      providers: [qwencloud]
      max_usd_per_month: 10
    models:
      plan:
        provider: ollama
        id: qwen2.5:7b
        candidates:
          - provider: mac-studio
            model: qwen2.5:7b
          - provider: qwencloud
            model: qwen3-coder
  - id: beta
    repo: owner/beta
    models:
      plan:
        provider: ollama
        id: qwen2.5:7b
`
}

func TestHybridProjectOptInIsolation(t *testing.T) {
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-test-not-real")
	defer os.Unsetenv("HYBRID_TEST_CLOUD_KEY")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := hybridCatalogWithCloud() + "\n" + hybridMultiProjectYAML() + allowCloudModel(helperConfigBase("./state-global"))
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("valid multi-project hybrid config must load: %v", err)
	}

	// alpha opts in: cloud routes are authorized for its effective config.
	effA, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if !effA.CloudEnabled {
		t.Error("alpha must have cloud enabled")
	}
	routesA := ResolveRoleCandidates(effA, "plan")
	if len(routesA) != 2 || !routesA[1].Cloud || !routesA[1].Authorized {
		t.Fatalf("alpha cloud candidate must resolve authorized: %+v", routesA)
	}

	// beta never opts in: its override carries no cloud candidate and cloud
	// stays disabled for its effective config.
	effB, err := cfg.SelectProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if effB.CloudEnabled {
		t.Error("beta must NOT have cloud enabled (opt-in per project)")
	}
	if routes := ResolveRoleCandidates(effB, "plan"); routes != nil {
		t.Errorf("beta inherits no candidates: %+v", routes)
	}
	// And selecting alpha again is unaffected by beta (isolation).
	effA2, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if !effA2.CloudEnabled {
		t.Error("re-selecting alpha must keep its opt-in")
	}
}

func TestHybridProjectCloudRequiresGlobalGate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// No inference.cloud block => global gate closed; alpha opts in anyway.
	content := hybridCatalogYAML + "\n" + hybridMultiProjectYAML() + helperConfigBase("./state-global")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "requires inference.cloud.enabled") {
		t.Fatalf("project opt-in without the global gate must be rejected, got: %v", err)
	}
}

func TestHybridProjectCloudCandidateNeedsProjectGate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// Global gate open, but beta's own override routes to cloud without the
	// project opt-in: rejected at load (fail closed, per project).
	content := hybridCatalogWithCloud() + `
version: 1
projects:
  - id: beta
    repo: owner/beta
    models:
      plan:
        provider: ollama
        id: qwen2.5:7b
        candidates:
          - provider: mac-studio
            model: qwen2.5:7b
          - provider: qwencloud
            model: qwen3-coder
` + allowCloudModel(helperConfigBase("./state-global"))
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "no cloud.enabled opt-in") {
		t.Fatalf("project candidate without project gate must be rejected, got: %v", err)
	}
}

func TestHybridProjectAllowlistEnforced(t *testing.T) {
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-test-not-real")
	defer os.Unsetenv("HYBRID_TEST_CLOUD_KEY")
	dir := t.TempDir()

	// A local provider in the cloud allowlist is rejected.
	content := hybridCatalogWithCloud() + `
version: 1
projects:
  - id: alpha
    repo: owner/alpha
    cloud:
      enabled: true
      providers: [mac-studio]
` + helperConfigBase("./state-global")
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "may only list cloud providers") {
		t.Fatalf("local provider in cloud allowlist must be rejected, got: %v", err)
	}

	// An unknown provider in the allowlist is rejected.
	content = strings.Replace(content, "providers: [mac-studio]", "providers: [nosuchprovider]", 1)
	path2 := filepath.Join(dir, "allowlist2.yaml")
	if err := os.WriteFile(path2, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = ReadConfig(path2)
	if err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("unknown allowlist provider must be rejected, got: %v", err)
	}

	// A global cloud candidate whose project allowlist excludes it stays
	// configured but resolves unauthorized for that project (the allowlist
	// narrows; it never rewrites another project's config).
	base := allowCloudModel(helperConfigBase("./state-global"))
	base = strings.Replace(base,
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium",
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium\n    candidates:\n      - provider: mac-studio\n        model: qwen2.5:7b\n      - provider: qwencloud\n        model: qwen3-coder", 1)
	content = hybridCatalogWithCloud() + `
version: 1
projects:
  - id: alpha
    repo: owner/alpha
    cloud:
      enabled: true
      providers: [backup-cloud]
` + base
	path3 := filepath.Join(dir, "allowlist3.yaml")
	if err := os.WriteFile(path3, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path3)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	routes := ResolveRoleCandidates(eff, "plan")
	if len(routes) != 2 || routes[1].Authorized {
		t.Fatalf("cloud candidate outside the allowlist must resolve unauthorized: %+v", routes)
	}
}

func TestHybridOmlxCandidatePlatformGuard(t *testing.T) {
	// A base_url-less local omlx provider is the macOS built-in: a candidate
	// referencing it must be rejected off-macOS and allowed on macOS. The
	// platform is injected so the guard is exercised on every CI host.
	catalog := map[string]InferenceProvider{
		"builtin-omlx": {Name: "builtin-omlx", Kind: "local", Protocol: "omlx", Models: []ProviderModel{{ID: "qwen2.5:7b"}}},
	}
	cands := []ModelCandidate{{Provider: "builtin-omlx", Model: "qwen2.5:7b"}}
	cfg := Config{AllowedModels: []string{"qwen2.5:7b"}}

	err := validateRoleCandidatesForPlatform(cfg, catalog, "models.plan", "qwen2.5:7b", cands, nil, false, "linux-arm64")
	if err == nil || !strings.Contains(err.Error(), "macOS-only") {
		t.Fatalf("omlx candidate off-macOS must be platform-guarded, got: %v", err)
	}
	if err := validateRoleCandidatesForPlatform(cfg, catalog, "models.plan", "qwen2.5:7b", cands, nil, false, "macos-arm64"); err != nil {
		t.Fatalf("omlx built-in candidate on macOS must load: %v", err)
	}

	// End-to-end: the same rule fires through ReadConfig on a non-mac host.
	if !isMacPlatform(detectPlatform()) {
		catalogYAML := `inference:
  providers:
    - name: builtin-omlx
      kind: local
      protocol: omlx
      models:
        - id: qwen2.5:7b
`
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		models := strings.Replace(helperConfigBase("./state"),
			"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium",
			"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium\n    candidates:\n      - provider: builtin-omlx\n        model: qwen2.5:7b", 1)
		content := "repo: owner/repo\n" + catalogYAML + "\n" + models
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := ReadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "macOS-only") {
			t.Fatalf("omlx candidate must be platform-guarded through ReadConfig, got: %v", err)
		}
	}
}

func TestHybridCandidateThinkingAndMaxTokens(t *testing.T) {
	path := writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        thinking: bogus
`, false)
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "thinking is invalid") {
		t.Fatalf("bad candidate thinking must be rejected, got: %v", err)
	}

	path = writeHybridConfig(t, `    candidates:
      - provider: mac-studio
        model: qwen2.5:7b
        max_tokens: -1
`, false)
	_, err = ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "max_tokens must not be negative") {
		t.Fatalf("negative candidate max_tokens must be rejected, got: %v", err)
	}
}
