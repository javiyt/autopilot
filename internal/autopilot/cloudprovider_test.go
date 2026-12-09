package autopilot

// Focused tests for the QwenCloud / cloud provider integration (issue
// #107): catalog providers registered into the managed Pi registry under
// their catalog name, env-reference credential hygiene (no literal key on
// disk), the TLS/capability/auth/model typed-error classification and the
// doctor-facing aggregation.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cloudCatalogYAML is a local-first catalog with one local ollama provider
// and one QwenCloud-shaped cloud provider (env-backed key). The cloud gate
// is opened by withCloudGate; the loopback https-less URL is a test stand-in
// for a real regional endpoint.
const cloudCatalogYAML = `inference:
  providers:
    - name: local-ollama
      kind: local
      protocol: ollama
      capabilities: [chat]
      models:
        - id: qwen2.5:7b
    - name: qwencloud
      kind: cloud
      protocol: openai-compatible
      base_url: %s
      region: ap-southeast-1
      api_key: ${QWEN_CLOUD_TEST_KEY}
      credential_type: paid_api
      capabilities: [chat, tools]
      models:
        - id: qwen3.8-flash
          max_output_tokens: 8192
        - id: qwen4-max
`

const cloudCandidatesYAML = `    candidates:
      - provider: local-ollama
        model: qwen2.5:7b
        thinking: medium
      - provider: qwencloud
        model: qwen3.8-flash
`

// writeCloudConfig writes a full config: catalog + (optionally) open cloud
// gate + plan candidates referencing the cloud provider.
func writeCloudConfig(t *testing.T, baseURL string, cloudGate bool) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	catalog := strings.Replace(cloudCatalogYAML, "%s", baseURL, 1)
	if cloudGate {
		catalog = strings.Replace(catalog, "inference:\n  providers:", "inference:\n  cloud:\n    enabled: true\n    budget:\n      monthly_usd: 5\n"+
			"  tariffs:\n"+
			"    - provider: qwencloud\n"+
			"      currency: USD\n"+
			"      version: test-1\n"+
			"      models:\n"+
			"        - id: qwen3.8-flash\n"+
			"          input_per_mtok: 2000000\n"+
			"          output_per_mtok: 12000000\n"+
			"        - id: qwen4-max\n"+
			"          input_per_mtok: 3000000\n"+
			"          output_per_mtok: 15000000\n"+
			"  providers:", 1)
	}
	models := strings.Replace(helperConfigBase("./state"),
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium",
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium\n"+cloudCandidatesYAML, 1)
	models = strings.Replace(models, "  - qwen2.5:1.5b", "  - qwen2.5:1.5b\n  - qwen3.8-flash", 1)
	content := "repo: owner/repo\n" + catalog + "\n" + models
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestManagedRegistryRegistersCloudCatalogProvider(t *testing.T) {
	t.Setenv("QWEN_CLOUD_TEST_KEY", "sk-test-not-real")
	path := writeCloudConfig(t, "https://ap-southeast-1.maas.qwencloudapi.com/compatible-mode/v1", true)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("valid cloud config must load: %v", err)
	}
	data, err := BuildManagedModelsJSON(cfg)
	if err != nil {
		t.Fatalf("registry build must succeed: %v", err)
	}
	// Secret hygiene: the literal key value never lands in the registry.
	if strings.Contains(string(data), "sk-test-not-real") {
		t.Error("models.json must never contain the literal credential value")
	}
	var doc piModelsFile
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	prov, ok := doc.Providers["qwencloud"]
	if !ok {
		t.Fatalf("catalog provider qwencloud must be registered under its catalog name; got keys %v", keysOf(doc.Providers))
	}
	if prov.BaseURL != "https://ap-southeast-1.maas.qwencloudapi.com/compatible-mode/v1" || prov.API != "openai-completions" {
		t.Errorf("qwencloud endpoint mismatch: %+v", prov)
	}
	if prov.APIKey != "${QWEN_CLOUD_TEST_KEY}" {
		t.Errorf("cloud credential must stay an env reference, got %q", prov.APIKey)
	}
	ids := map[string]int{}
	for _, m := range prov.Models {
		ids[m.ID] = m.MaxTokens
	}
	if ids["qwen3.8-flash"] != 8192 || ids["qwen4-max"] != 0 {
		t.Errorf("catalog models/caps lost: %v", ids)
	}
	// The local catalog provider is registered too.
	if _, ok := doc.Providers["local-ollama"]; !ok {
		t.Error("local catalog provider must be registered under its catalog name")
	}
	// Legacy profile entries are untouched (oMLX/ollama sessions keep working).
	if _, ok := doc.Providers["ollama"]; !ok {
		t.Error("legacy ollama profile entry must remain registered")
	}
}

func TestManagedRegistrySkipsUnauthorizedCloudProvider(t *testing.T) {
	t.Setenv("QWEN_CLOUD_TEST_KEY", "sk-test-not-real")
	// Cloud gate closed: the loaded config rejects cloud candidates, so build
	// the Config in memory (post-validation shape) to prove fail-closed
	// registration: an unauthorized cloud route is never registered.
	path := writeCloudConfig(t, "https://example.invalid/v1", false)
	// The gate-closed config with cloud candidates must REJECT at load:
	if _, err := ReadConfig(path); err == nil {
		t.Fatal("cloud candidate with closed gate must reject the config at load")
	}
	// In-memory: same catalog, candidates present, cloud gate off.
	cfg := Config{
		CloudEnabled: false,
		Models: map[string]ModelProfile{
			"plan": {Provider: "ollama", ID: "qwen2.5:7b", Candidates: []ModelCandidate{
				{Provider: "local-ollama", Model: "qwen2.5:7b"},
				{Provider: "qwencloud", Model: "qwen3.8-flash"},
			}},
		},
		Inference: Inference{},
	}
	prov, _ := providerByName(mustCatalog(t), "qwencloud")
	local, _ := providerByName(mustCatalog(t), "local-ollama")
	cfg.Inference.Providers = []InferenceProvider{local, prov}
	data, err := BuildManagedModelsJSON(cfg)
	if err != nil {
		t.Fatalf("registry build must succeed: %v", err)
	}
	var doc piModelsFile
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Providers["qwencloud"]; ok {
		t.Error("unauthorized cloud provider must NOT be registered (fail closed)")
	}
	if _, ok := doc.Providers["local-ollama"]; !ok {
		t.Error("authorized local catalog provider must be registered")
	}
}

func TestManagedRegistryCatalogKeyCollision(t *testing.T) {
	t.Setenv("QWEN_CLOUD_TEST_KEY", "sk-test-not-real")
	// A catalog provider named "ollama" with a different base_url collides
	// with the legacy ollama profile key: reject instead of aliasing.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "repo: owner/repo\n" + strings.Replace(cloudCatalogYAML, "%s", "https://example.invalid/v1", 1) + `
  cloud:
    enabled: true
    budget:
      monthly_usd: 5
  tariffs:
    - provider: ollama
      currency: USD
      version: test-1
      models:
        - id: qwen3.8-flash
          input_per_mtok: 2000000
          output_per_mtok: 12000000
` + strings.Replace(strings.Replace(helperConfigBase("./state"),
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium",
		"  plan:\n    provider: ollama\n    id: qwen2.5:7b\n    thinking: medium\n"+cloudCandidatesYAML, 1),
		"  - qwen2.5:1.5b", "  - qwen2.5:1.5b\n  - qwen3.8-flash", 1)
	content = strings.Replace(content, "- name: qwencloud", "- name: ollama", 1)
	content = strings.Replace(content, "      - provider: qwencloud", "      - provider: ollama", 1)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("config must load: %v", err)
	}
	if _, err := BuildManagedModelsJSON(cfg); err == nil {
		t.Error("catalog key colliding with a different profile endpoint must fail the registry build")
	}
}

func TestEnsureCloudTransport(t *testing.T) {
	cases := []struct {
		baseURL string
		want    CloudErrorKind
	}{
		{"https://ap-southeast-1.maas.qwencloudapi.com/compatible-mode/v1", ""},
		{"http://127.0.0.1:8080/v1", ""},       // loopback: mocked endpoints only
		{"http://localhost:8080/v1", ""},       // loopback
		{"http://example.com/v1", CloudErrTLS}, // plaintext cloud endpoint
	}
	for _, c := range cases {
		err := ensureCloudTransport(InferenceProvider{Name: "qwencloud", Kind: "cloud", BaseURL: c.baseURL})
		if c.want == "" && err != nil {
			t.Errorf("%s: expected nil error, got %v", c.baseURL, err)
		}
		if c.want != "" && (err == nil || err.Kind != c.want) {
			t.Errorf("%s: expected kind %s, got %v", c.baseURL, c.want, err)
		}
	}
}

func TestProbeCloudProviderClassification(t *testing.T) {
	catalog := `{"data":[{"id":"qwen3.8-flash"},{"id":"qwen4-max"}]}`
	tests := []struct {
		name    string
		handler http.HandlerFunc
		ids     []string
		want    CloudErrorKind
		noKey   bool
		caps    []string
		baseURL string
	}{
		{
			name:    "ok",
			handler: func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(catalog)) },
			ids:     []string{"qwen3.8-flash"},
		},
		{
			name: "auth-failed-region-mismatch",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			},
			ids:  []string{"qwen3.8-flash"},
			want: CloudErrAuth,
		},
		{
			name:    "model-not-in-region",
			handler: func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(catalog)) },
			ids:     []string{"qwen-nonexistent"},
			want:    CloudErrModel,
		},
		{
			name: "capability-missing",
			caps: []string{"chat"},
			want: CloudErrCapability,
		},
		{
			name:    "tls-plaintext-remote",
			baseURL: "http://example.com/v1",
			want:    CloudErrTLS,
			ids:     nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QWEN_PROBE_TEST_KEY", "sk-probe-test")
			base := tc.baseURL
			if base == "" {
				base = "https://qwen.example/v1" // capability case fails before any network I/O
			}
			var srv *httptest.Server
			if tc.handler != nil {
				srv = httptest.NewServer(tc.handler)
				defer srv.Close()
				base = srv.URL + "/v1"
			}
			caps := tc.caps
			if caps == nil {
				caps = []string{"chat", "tools"}
			}
			prov := InferenceProvider{
				Name: "qwencloud", Kind: "cloud", Protocol: "openai-compatible",
				BaseURL: base, Region: "ap-southeast-1",
				APIKey: "${QWEN_PROBE_TEST_KEY}", Capabilities: caps,
			}
			err := ProbeCloudProvider(context.Background(), nil, prov, tc.ids)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("expected usable provider, got %v", err)
				}
				return
			}
			if err == nil || err.Kind != tc.want {
				t.Fatalf("expected kind %s, got %v", tc.want, err)
			}
			if strings.Contains(err.Error(), "sk-probe-test") {
				t.Error("error message must never contain the key value")
			}
		})
	}
}

func TestProbeCloudProviderMissingCredential(t *testing.T) {
	prov := InferenceProvider{
		Name: "qwencloud", Kind: "cloud", Protocol: "openai-compatible",
		BaseURL: "https://qwen.example/v1", Capabilities: []string{"chat", "tools"},
		APIKey: "${QWEN_PROBE_UNSET_VAR_XYZ}",
	}
	err := ProbeCloudProvider(context.Background(), nil, prov, nil)
	if err == nil || err.Kind != CloudErrMissingCredential {
		t.Fatalf("expected missing-credential, got %v", err)
	}
	if !strings.Contains(err.Message, "QWEN_PROBE_UNSET_VAR_XYZ") {
		t.Errorf("message must name the env var to fix: %s", err.Message)
	}
}

func TestProbeCloudProviderRegionUnreachable(t *testing.T) {
	// A closed loopback port simulates an unreachable regional endpoint.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := srv.URL
	srv.Close()
	t.Setenv("QWEN_PROBE_TEST_KEY", "sk-probe-test")
	prov := InferenceProvider{
		Name: "qwencloud", Kind: "cloud", Protocol: "openai-compatible",
		BaseURL: addr + "/v1", Region: "ap-southeast-1",
		APIKey: "${QWEN_PROBE_TEST_KEY}", Capabilities: []string{"chat", "tools"},
	}
	err := ProbeCloudProvider(context.Background(), nil, prov, nil)
	if err == nil || err.Kind != CloudErrRegion {
		t.Fatalf("expected region/unreachable classification, got %v", err)
	}
}

func TestCheckCloudProvidersAggregatesRoutes(t *testing.T) {
	t.Setenv("QWEN_CLOUD_TEST_KEY", "sk-test-not-real")
	var gotIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIDs = append(gotIDs, r.URL.Path)
		w.Write([]byte(`{"data":[{"id":"qwen3.8-flash"},{"id":"qwen4-max"}]}`))
	}))
	defer srv.Close()
	path := writeCloudConfig(t, srv.URL+"/compatible-mode/v1", true)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	// A second role references the same cloud provider: one probe, roles merged.
	impl := cfg.Models["implement"]
	impl.Candidates = []ModelCandidate{{Provider: "qwencloud", Model: "qwen4-max"}}
	cfg.Models["implement"] = impl

	results := CheckCloudProviders(context.Background(), nil, cfg)
	if len(results) != 1 {
		t.Fatalf("expected exactly one cloud probe result, got %d", len(results))
	}
	res := results[0]
	if res.Provider != "qwencloud" || res.Err != nil {
		t.Fatalf("expected usable qwencloud, got %+v", res)
	}
	// triage/recover inherit the plan candidate list, so all four roles that
	// reference the cloud provider must be aggregated into one probe.
	if len(res.Roles) != 4 {
		t.Errorf("expected plan+implement+triage+recover roles aggregated, got %v", res.Roles)
	}
	if len(gotIDs) != 1 {
		t.Errorf("expected one GET /models probe, got %v", gotIDs)
	}
}

func TestPiProcessEnvInjectsLiteralLocalCatalogKeyOnly(t *testing.T) {
	t.Setenv("QWEN_CLOUD_TEST_KEY", "sk-test-not-real")
	path := writeCloudConfig(t, "https://example.invalid/v1", true)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	env := PiProcessEnv(cfg)
	for _, kv := range env {
		if strings.Contains(kv, "sk-test-not-real") {
			t.Error("env-backed cloud key must not be injected into the child env (Pi interpolates the reference)")
		}
	}
}

// mustCatalog parses the test catalog's providers (in-memory config helper).
func mustCatalog(t *testing.T) []InferenceProvider {
	t.Helper()
	path := writeCloudConfig(t, "https://example.invalid/v1", true)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Inference.Providers
}

func keysOf(m map[string]piProvider) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
