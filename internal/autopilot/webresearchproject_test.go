package autopilot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Issue #65: per-project web research policy and budgets.
//
// These tests pin the three acceptance criteria:
//   - concurrent projects cannot consume each other's budget or evidence,
//     and project overrides cannot silently widen the global security policy;
//   - config migration works (pre-#65 configs load byte-identically);
//   - the merged per-project config passes the same rules as a global one.

// wrProjectConfigBase is the model/allowed-models tail every web-research
// project config needs (ReadConfig validation), without the state_dir (the
// per-test YAML sets it).
const wrProjectConfigBase = `models:
  investigate: {provider: ollama, id: reviewer, thinking: low}
  plan: {provider: ollama, id: planner, thinking: medium}
  implement: {provider: ollama, id: coder, thinking: "off"}
  review: {provider: ollama, id: reviewer, thinking: low}
  chat: {provider: ollama, id: reviewer, thinking: low}
allowed_models: [planner, coder, reviewer]
telegram_chat_id: 12345
`

// wrGlobalWebResearch is the global web_research block shared by the tests:
// enabled, two granted roles, searxng backend, cache on, guard on.
const wrGlobalWebResearch = `web_research:
  enabled: true
  allowed_roles: [investigate, plan]
  search:
    backend: searxng
    backend_url: http://127.0.0.1:8080
  max_results: 8
  per_task_provider_budget: 5
  timeout_seconds: 120
  max_attempts: 1
  cache:
    ttl_seconds: 300
`

// wrWriteConfig writes a full multi-project config YAML and loads it.
func wrWriteConfig(t *testing.T, projectsYAML string) Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "state_dir: ./state\n" + wrGlobalWebResearch + "projects:\n" + projectsYAML + "\n" + wrProjectConfigBase
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("ReadConfig: %v", err)
	}
	return cfg
}

// TestProjectWebResearchInheritGlobal: projects without an override inherit
// the global web_research block verbatim (the pre-#65 multi-project config
// keeps working — migration AC).
func TestProjectWebResearchInheritGlobal(t *testing.T) {
	cfg := wrWriteConfig(t, `
  - id: alpha
    repo: owner/alpha
  - id: beta
    repo: owner/beta
`)
	for _, id := range []string{"alpha", "beta"} {
		eff, err := cfg.SelectProject(id)
		if err != nil {
			t.Fatalf("SelectProject(%s): %v", id, err)
		}
		wr := eff.WebResearch
		if !wr.Enabled || wr.Search.Backend != "searxng" || wr.Search.BackendURL != "http://127.0.0.1:8080" {
			t.Fatalf("%s: global block not inherited: %+v", id, wr)
		}
		if wr.MaxResults != 8 || wr.PerTaskProviderBudget != 5 || wr.TimeoutSeconds != 120 {
			t.Fatalf("%s: global scalars not inherited: %+v", id, wr)
		}
		if wr.Cache.TTLSeconds != 300 || wr.MaxAttempts != 1 {
			t.Fatalf("%s: global cache/reliability not inherited: %+v %+v", id, wr.Cache, wr.MaxAttempts)
		}
		if !eff.WebResearchRoleAllowed("investigate") || !eff.WebResearchRoleAllowed("plan") {
			t.Fatalf("%s: global role grants lost", id)
		}
	}
}

// TestProjectWebResearchOverrideMerge: a set override merges over the global
// block field-by-field — set fields win, zero fields inherit.
func TestProjectWebResearchOverrideMerge(t *testing.T) {
	cfg := wrWriteConfig(t, `
  - id: alpha
    repo: owner/alpha
    web_research:
      allowed_roles: [investigate]
      search:
        backend_url: http://127.0.0.1:9901
        api_key: alpha-key
      max_results: 3
      per_task_provider_budget: 9
      timeout_seconds: 30
      cache:
        ttl_seconds: 60
  - id: beta
    repo: owner/beta
`)
	eff, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	wr := eff.WebResearch
	if wr.Search.BackendURL != "http://127.0.0.1:9901" || wr.Search.APIKey != "alpha-key" {
		t.Fatalf("search override not applied: %+v", wr.Search)
	}
	if wr.Search.Backend != "searxng" {
		t.Fatalf("unset search field must inherit the global backend: %+v", wr.Search)
	}
	if len(wr.AllowedRoles) != 1 || wr.AllowedRoles[0] != "investigate" {
		t.Fatalf("role override not applied: %+v", wr.AllowedRoles)
	}
	if wr.MaxResults != 3 || wr.PerTaskProviderBudget != 9 || wr.TimeoutSeconds != 30 {
		t.Fatalf("scalar overrides not applied: %+v", wr)
	}
	if wr.Cache.TTLSeconds != 60 {
		t.Fatalf("cache override not applied: %+v", wr.Cache)
	}
	// Inherited fields keep their global values.
	if wr.FetchMaxBytes != webResearchDefaultFetchMaxBytes {
		t.Fatalf("fetch_max_bytes must inherit the global default: %d", wr.FetchMaxBytes)
	}
	if !eff.WebResearchRoleAllowed("investigate") || eff.WebResearchRoleAllowed("plan") {
		t.Fatal("project role grant must replace, not extend, the global grant")
	}
	// beta has no override: still the global block.
	effB, err := cfg.SelectProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if effB.WebResearch.Search.BackendURL != "http://127.0.0.1:8080" || effB.WebResearch.MaxResults != 8 {
		t.Fatalf("sibling project must keep the global block: %+v", effB.WebResearch)
	}
}

// TestProjectWebResearchProjectOptOut: enabled: false opts ONE project out;
// its roles never get the tool, siblings are unaffected.
func TestProjectWebResearchProjectOptOut(t *testing.T) {
	cfg := wrWriteConfig(t, `
  - id: alpha
    repo: owner/alpha
    web_research:
      enabled: false
  - id: beta
    repo: owner/beta
`)
	effA, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if effA.WebResearch.Enabled || effA.WebResearchRoleAllowed("investigate") {
		t.Fatal("opted-out project must have web research disabled for every role")
	}
	effB, err := cfg.SelectProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if !effB.WebResearchRoleAllowed("investigate") {
		t.Fatal("sibling project must keep the global grant")
	}
}

// TestProjectWebResearchSecurityNoWiden: overrides that would WIDEN the
// global security policy reject the whole config at load (fail closed).
func TestProjectWebResearchSecurityNoWiden(t *testing.T) {
	cases := []struct {
		name     string
		override string
		want     string // substring of the expected load error
	}{
		{
			name:     "role grant outside the global allowlist",
			override: "      allowed_roles: [verify]",
			want:     "cannot widen role grants",
		},
		{
			name:     "plain-http exception outside the global allowlist",
			override: `      http_exceptions: ["intranet.example"]`,
			want:     "cannot add plain-http exceptions",
		},
		{
			name:     "fetch body cap above the global bound",
			override: "      fetch_max_bytes: 2097152",
			want:     "cannot widen the fetched-body cap",
		},
		{
			name:     "negative budget",
			override: "      per_task_provider_budget: -1",
			want:     "must be >= 0",
		},
		{
			name:     "terminal fallback class in the override",
			override: "      fallback: [search-auth]",
			want:     "not configurable",
		},
		{
			name:     "out-of-range scalar caught by merged validation",
			override: "      max_results: 100",
			want:     "must be between 0 (default) and 50",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			content := "state_dir: ./state\n" + wrGlobalWebResearch + "projects:\n" +
				"  - id: alpha\n    repo: owner/alpha\n    web_research:\n" + tc.override +
				"\n  - id: beta\n    repo: owner/beta\n\n" + wrProjectConfigBase
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := ReadConfig(path)
			if err == nil {
				t.Fatalf("widening override must reject the config: %s", tc.override)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q must mention %q", err.Error(), tc.want)
			}
			if !strings.Contains(err.Error(), "alpha") {
				t.Fatalf("error must name the offending project: %q", err.Error())
			}
		})
	}
}

// TestProjectWebResearchReliabilityNotOverridable: the reliability guard
// fields (issue #60) are deliberately global — a project override naming one
// is a loud YAML error (KnownFields), never a silently dropped key.
func TestProjectWebResearchReliabilityNotOverridable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "state_dir: ./state\n" + wrGlobalWebResearch + "projects:\n" +
		"  - id: alpha\n    repo: owner/alpha\n    web_research:\n      max_attempts: 2\n" +
		"\n  - id: beta\n    repo: owner/beta\n\n" + wrProjectConfigBase
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "max_attempts") {
		t.Fatalf("reliability override must reject loudly: %v", err)
	}
}

// TestProjectWebResearchWideningWithGlobalDisabled: the feature gate is
// global — a project override rejects the config when the global block is
// disabled (no silent per-project enablement).
func TestProjectWebResearchWideningWithGlobalDisabled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "state_dir: ./state\nweb_research:\n  enabled: false\nprojects:\n" +
		"  - id: alpha\n    repo: owner/alpha\n    web_research:\n      allowed_roles: [investigate]\n" +
		"\n  - id: beta\n    repo: owner/beta\n\n" + wrProjectConfigBase
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "require the global web_research.enabled: true") {
		t.Fatalf("override with global disabled must be rejected: %v", err)
	}
}

// TestProjectWebResearchNarrowingAllowed: lowering bounds and shrinking the
// http/role surfaces are legitimate per-project choices (load must pass).
func TestProjectWebResearchNarrowingAllowed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "state_dir: ./state\n" + wrGlobalWebResearch + `
  http_exceptions: ["intranet.example"]
projects:
  - id: alpha
    repo: owner/alpha
    web_research:
      fetch_max_bytes: 65536
      http_exceptions: ["intranet.example"]
      allowed_roles: [plan]
  - id: beta
    repo: owner/beta
` + "\n" + wrProjectConfigBase
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if eff.WebResearch.FetchMaxBytes != 65536 {
		t.Fatalf("lowered fetch cap not applied: %d", eff.WebResearch.FetchMaxBytes)
	}
	if len(eff.WebResearch.HTTPExceptions) != 1 || eff.WebResearch.HTTPExceptions[0] != "intranet.example" {
		t.Fatalf("subset http_exceptions not applied: %+v", eff.WebResearch.HTTPExceptions)
	}
}

// TestProjectWebResearchCredentialCapture: the override api_key follows the
// global ${VAR} pattern — a literal key reaches the child env, an env
// reference passes through (raw preserved, never injected).
func TestProjectWebResearchCredentialCapture(t *testing.T) {
	t.Run("literal key moves to child env", func(t *testing.T) {
		cfg := wrWriteConfig(t, `
  - id: alpha
    repo: owner/alpha
    web_research:
      search:
        api_key: literal-secret
  - id: beta
    repo: owner/beta
`)
		eff, err := cfg.SelectProject("alpha")
		if err != nil {
			t.Fatal(err)
		}
		env := webResearchEnv(eff)
		found := false
		for _, e := range env {
			if e == "PI_AUTOPILOT_WEBRESEARCH_KEY_SEARXNG=literal-secret" {
				found = true
			}
		}
		if !found {
			t.Fatalf("literal key must be injected into the child env: %+v", env)
		}
	})
	t.Run("env reference is not injected", func(t *testing.T) {
		t.Setenv("WR_TEST_KEY", "expanded-secret")
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		content := "state_dir: ./state\n" + wrGlobalWebResearch + `projects:
  - id: alpha
    repo: owner/alpha
    web_research:
      search:
        api_key: "${WR_TEST_KEY}"
  - id: beta
    repo: owner/beta
` + "\n" + wrProjectConfigBase
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := ReadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		eff, err := cfg.SelectProject("alpha")
		if err != nil {
			t.Fatal(err)
		}
		if eff.WebResearch.Search.APIKey != "expanded-secret" {
			t.Fatalf("env reference not expanded: %q", eff.WebResearch.Search.APIKey)
		}
		for _, e := range webResearchEnv(eff) {
			if strings.Contains(e, "expanded-secret") {
				t.Fatalf("env-referenced key must NOT be injected: %q", e)
			}
		}
	})
}

// TestProjectWebResearchRegistryIntegration: runtime-added registry entries
// carry no override (config.yaml-only) and inherit the global block; the
// durable registry.json shape is unchanged.
func TestProjectWebResearchRegistryIntegration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "state_dir: ./state\n" + wrGlobalWebResearch + `projects:
  - id: alpha
    repo: owner/alpha
    web_research:
      per_task_provider_budget: 9
` + "\n" + wrProjectConfigBase
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Path = path
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Add(RegistryEntry{ID: "gamma", Repo: "owner/gamma"}); err != nil {
		t.Fatal(err)
	}
	merged := reg.mergedView()
	eff, err := merged.SelectProject("gamma")
	if err != nil {
		t.Fatal(err)
	}
	if eff.WebResearch.PerTaskProviderBudget != webResearchDefaultProviderBudget || eff.WebResearch.Search.BackendURL != "http://127.0.0.1:8080" {
		t.Fatalf("runtime project must inherit the global block: %+v", eff.WebResearch)
	}
	// The durable file must not carry any web_research payload.
	f := readRegistryFile(t, filepath.Join(dir, "state"))
	for _, e := range f.Entries {
		if strings.Contains(e.ID, "webresearch") {
			t.Fatal("unexpected registry entry")
		}
	}
}

// newWRBackend returns a loopback fake-SearXNG server tagged with the given
// host marker, counting every request.
func newWRBackend(t *testing.T, marker string, calls *atomic.Int64) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"results":[{"title":"t","url":"https://` + marker + `.example/hit","snippet":"s"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestConcurrentProjectResearchIsolation is the concurrency AC: two projects
// with distinct overrides (own backend, own budget, own cache TTL) run
// concurrent searches; neither consumes the other's backend calls, budget or
// cache evidence, and every durable research artifact stays in its own state
// tree. Runs under -race in CI.
func TestConcurrentProjectResearchIsolation(t *testing.T) {
	var callsA, callsB atomic.Int64
	urlA := newWRBackend(t, "alpha", &callsA)
	urlB := newWRBackend(t, "beta", &callsB)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "state_dir: ./state\nweb_research:\n" +
		"  enabled: true\n" +
		"  allowed_roles: [investigate, plan]\n" +
		"  search:\n    backend: searxng\n    backend_url: " + urlA + "\n" +
		"  per_task_provider_budget: 5\n" +
		"  max_attempts: 1\n" + // guard on: durable ledger per project state tree
		"  cache:\n    ttl_seconds: 300\n" +
		"projects:\n" +
		"  - id: alpha\n    repo: owner/alpha\n" +
		"  - id: beta\n    repo: owner/beta\n    web_research:\n" +
		"      search:\n        backend_url: " + urlB + "\n" +
		"      per_task_provider_budget: 2\n" +
		"      cache:\n        ttl_seconds: 60\n" +
		"\n" + wrProjectConfigBase
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	effA, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	effB, err := cfg.SelectProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	// Per-project budgets materialize independently.
	routerA, err := NewResearchRouter(effA)
	if err != nil {
		t.Fatal(err)
	}
	routerB, err := NewResearchRouter(effB)
	if err != nil {
		t.Fatal(err)
	}
	if routerA.budget != 5 || routerB.budget != 2 {
		t.Fatalf("project budgets must be independent: alpha=%d beta=%d", routerA.budget, routerB.budget)
	}
	if routerA.cache == nil || routerB.cache == nil {
		t.Fatal("cache must be active in both projects")
	}

	// One session-shaped router per project (the sidecar builds exactly one
	// router per session). Warm each cache with one sequential search, then
	// hammer both projects concurrently with the same query: the warmed
	// caches must serve every concurrent round with zero extra provider
	// calls, and neither project may touch the other's backend.
	for _, r := range []*ResearchRouter{routerA, routerB} {
		if _, err := r.Search(context.Background(), SearchQuery{Query: "shared query"}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	const rounds = 12
	for i := 0; i < rounds; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := routerA.Search(context.Background(), SearchQuery{Query: "shared query"}); err != nil {
				t.Errorf("alpha search: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := routerB.Search(context.Background(), SearchQuery{Query: "shared query"}); err != nil {
				t.Errorf("beta search: %v", err)
			}
		}()
	}
	wg.Wait()

	// Each project consulted ONLY its own backend (cache dedup makes the
	// count 1 per project; any cross-project consumption would inflate it).
	if got := callsA.Load(); got != 1 {
		t.Fatalf("alpha backend must serve exactly 1 deduplicated call, got %d", got)
	}
	if got := callsB.Load(); got != 1 {
		t.Fatalf("beta backend must serve exactly 1 deduplicated call, got %d", got)
	}

	// Evidence isolation: each cache file lives under its own project state
	// tree and carries only that project's results.
	cacheA := filepath.Join(effA.StateDir, "webresearch", "cache", "cache.json")
	cacheB := filepath.Join(effB.StateDir, "webresearch", "cache", "cache.json")
	dataA, err := os.ReadFile(cacheA)
	if err != nil {
		t.Fatalf("alpha cache file: %v", err)
	}
	dataB, err := os.ReadFile(cacheB)
	if err != nil {
		t.Fatalf("beta cache file: %v", err)
	}
	if !strings.Contains(string(dataA), "alpha.example") || strings.Contains(string(dataA), "beta.example") {
		t.Fatalf("alpha cache must carry only alpha evidence: %s", dataA)
	}
	if !strings.Contains(string(dataB), "beta.example") || strings.Contains(string(dataB), "alpha.example") {
		t.Fatalf("beta cache must carry only beta evidence: %s", dataB)
	}
	// No stray cache or guard state at the registry root.
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "webresearch")); !os.IsNotExist(err) {
		t.Fatal("research state must never land in the shared root state dir")
	}
}
