package autopilot

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Native web research tests (issue #49) follow the repository fake-`pi`
// convention (websearch_test.go): a shell stub prepended to PATH dumps
// argv/env for session runs; httptest loopback servers stand in for the
// SearXNG backend and fetched pages (deterministic temp dirs, no wall-clock
// sleeps for correctness).

// webResearchEntryPath is the managed-agent-dir entry location for the
// generated research entry.
func webResearchEntryPath(stateDir string) string {
	return filepath.Join(stateDir, "pi", "agent", "extensions", "pi-webresearch")
}

func webResearchManifestPath(stateDir string) string {
	return filepath.Join(stateDir, "pi", "agent", "webresearch.json")
}

func webResearchEnabledCfg(stateDir string) Config {
	cfg := testConfig(stateDir)
	cfg.WebResearch = WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"investigate", "plan"},
		Search: WebResearchSearch{
			Backend:    "searxng",
			BackendURL: "http://searxng.example:8080",
		},
		TimeoutSeconds: 60,
	}
	return cfg
}

// baseResearchYAML is a minimal valid config for ReadConfig policy tests.
const baseResearchYAML = `repo: owner/repo
state_dir: ./work
check_commands: ["go test ./..."]
models:
  investigate: {provider: ollama, id: reviewer, thinking: low}
  plan: {provider: ollama, id: planner, thinking: medium}
  implement: {provider: ollama, id: coder, thinking: "off"}
  review: {provider: ollama, id: reviewer, thinking: low}
  chat: {provider: ollama, id: reviewer, thinking: low}
allowed_models: [planner, coder, reviewer]
telegram_chat_id: 123
`

func writeResearchCfg(t *testing.T, dir, body string) (Config, error) {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return ReadConfig(path)
}

// AC-1: default-off. Zero-value and disabled blocks keep argv byte-identical
// to the pre-#49 baseline, inject no research env, and grant no role.
func TestWebResearchDisabledByDefault(t *testing.T) {
	_, dumpDir := fakeWebSearchPi(t)
	stateDir := t.TempDir()
	const wantArgv = "--mode json --no-session --no-extensions --no-mcp --no-skills --no-prompt-templates --no-approve --provider omlx --model reviewer --thinking low --tools read,grep,find,ls -- test"
	cases := map[string]Config{
		"zero-value": testConfig(stateDir),
		"disabled": func() Config {
			cfg := testConfig(stateDir)
			cfg.WebResearch = WebResearch{Enabled: false}
			return cfg
		}(),
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if cfg.WebResearchRoleAllowed("investigate") {
				t.Fatal("disabled feature must grant no role")
			}
			if env := webResearchEnv(cfg); env != nil {
				t.Fatalf("disabled feature must inject no env: %v", env)
			}
			res := RunPi(context.Background(), cfg, stateDir, "investigate", "omlx", "reviewer", "low", "test", filepath.Join(stateDir, "out.jsonl"), "", nil, true)
			if res.Err != nil {
				t.Fatalf("session must succeed: %v", res.Err)
			}
			data, err := os.ReadFile(filepath.Join(dumpDir, "argv.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(strings.Fields(string(data)), " "); got != wantArgv {
				t.Fatalf("argv must be exactly the pre-#49 baseline:\n got %q\nwant %q", got, wantArgv)
			}
			envData, err := os.ReadFile(filepath.Join(dumpDir, "env.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(envData), "PI_AUTOPILOT_WEBRESEARCH_") {
				t.Fatalf("disabled feature must inject no PI_AUTOPILOT_WEBRESEARCH_* env: %s", envData)
			}
		})
	}
}

// AC-2: an allowed role receives the supervisor-generated entry via explicit
// -e, `web_research` in --tools, --no-extensions kept, the untrusted-data
// directive, and the per-session loopback sidecar env (URL + random bearer
// token). The token is env-only — never argv.
func TestWebResearchActivation(t *testing.T) {
	_, dumpDir := fakeWebSearchPi(t)
	stateDir := t.TempDir()
	cfg := webResearchEnabledCfg(stateDir)
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatalf("sync must install the generated entry: %v", err)
	}
	entry := webResearchEntryPath(stateDir)
	if _, err := os.Stat(filepath.Join(entry, "index.js")); err != nil {
		t.Fatalf("generated index.js must exist: %v", err)
	}
	if _, err := os.Stat(webResearchManifestPath(stateDir)); err != nil {
		t.Fatalf("manifest must exist: %v", err)
	}
	res := RunPi(context.Background(), cfg, stateDir, "investigate", "omlx", "reviewer", "low", "test", filepath.Join(stateDir, "out.jsonl"), "", nil, true)
	if res.Err != nil {
		t.Fatalf("allowed session must succeed: %v", res.Err)
	}
	fields := argvFields(t, dumpDir)
	if !hasField(fields, "--no-extensions") {
		t.Fatalf("discovery must stay disabled: %v", fields)
	}
	if !hasField(fields, "-e") || !hasField(fields, entry) {
		t.Fatalf("allowed role must load the generated entry via explicit -e: %v", fields)
	}
	if tools, ok := fieldAfter(fields, "--tools"); !ok || tools != "read,grep,find,ls,web_research" {
		t.Fatalf("web_research must be the only tool addition: %v", fields)
	}
	if !hasField(fields, "--append-system-prompt") {
		t.Fatalf("untrusted-data directive must be appended: %v", fields)
	}
	envData, err := os.ReadFile(filepath.Join(dumpDir, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envData)
	urlLine := envLine(t, envText, "PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL=")
	if !strings.HasPrefix(urlLine, "PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL=http://127.0.0.1:") {
		t.Fatalf("sidecar URL must be loopback-only: %q", urlLine)
	}
	token := envLine(t, envText, "PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN=")
	token = strings.TrimPrefix(token, "PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN=")
	if len(token) != 64 || !isHex(token) {
		t.Fatalf("sidecar token must be 64 hex chars: %q", token)
	}
	if strings.Contains(string(data_of(dumpDir, "argv.txt", t)), token) {
		t.Fatal("sidecar token must never appear in argv")
	}
}

// AC-2: write-capable roles never receive the entry or the tool.
func TestWebResearchToolAllowlist(t *testing.T) {
	_, dumpDir := fakeWebSearchPi(t)
	stateDir := t.TempDir()
	cfg := webResearchEnabledCfg(stateDir)
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		role     string
		readOnly bool
		tools    string
	}{
		{"implement", false, "read,grep,find,ls,bash,edit,write"},
		{"review", true, "read,grep,find,ls"},
	} {
		t.Run(tc.role, func(t *testing.T) {
			res := RunPi(context.Background(), cfg, stateDir, tc.role, "omlx", "reviewer", "low", "test", filepath.Join(stateDir, "out.jsonl"), "", nil, tc.readOnly)
			if res.Err != nil {
				t.Fatalf("session must succeed: %v", res.Err)
			}
			fields := argvFields(t, dumpDir)
			if hasField(fields, "-e") {
				t.Fatalf("%s must never load the research entry: %v", tc.role, fields)
			}
			if tools, _ := fieldAfter(fields, "--tools"); tools != tc.tools {
				t.Fatalf("%s must keep today's tool allowlist: got %q want %q", tc.role, tools, tc.tools)
			}
			envData, err := os.ReadFile(filepath.Join(dumpDir, "env.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(envData), "PI_AUTOPILOT_WEBRESEARCH_SIDECAR_") {
				t.Fatalf("%s must not get the sidecar env: %s", tc.role, envData)
			}
		})
	}
}

// AC-2: role policy at config load — write-capable roles rejected, empty
// grant rejected, unknown backend rejected, bounds enforced; valid block
// loads with defaults applied.
func TestWebResearchRolePolicy(t *testing.T) {
	dir := t.TempDir()
	valid := func(roles string) string {
		return baseResearchYAML + "web_research:\n  enabled: true\n  allowed_roles: [" + roles + "]\n  search:\n    backend: searxng\n    backend_url: http://127.0.0.1:8080\n"
	}
	cases := []struct {
		name       string
		body       string
		wantErr    bool
		wantErrSub string
	}{
		{"valid-read-only", valid("investigate, plan"), false, ""},
		{"reject-implement", valid("implement"), true, ""},
		{"reject-review", valid("review"), true, ""},
		{"reject-mixed", valid("plan, ci_fix"), true, ""},
		{"reject-empty-roles", baseResearchYAML + "web_research:\n  enabled: true\n  search:\n    backend: searxng\n    backend_url: http://127.0.0.1:8080\n", true, ""},
		{"reject-unknown-backend", baseResearchYAML + "web_research:\n  enabled: true\n  allowed_roles: [plan]\n  search:\n    backend: google\n    backend_url: http://127.0.0.1:8080\n", true, ""},
		{"reject-no-backend-url", baseResearchYAML + "web_research:\n  enabled: true\n  allowed_roles: [plan]\n  search:\n    backend: searxng\n", true, ""},
		{"reject-ftp-backend-url", baseResearchYAML + "web_research:\n  enabled: true\n  allowed_roles: [plan]\n  search:\n    backend: searxng\n    backend_url: ftp://127.0.0.1:8080\n", true, ""},
		{"reject-max-results-high", valid("plan") + "  max_results: 51\n", true, ""},
		{"reject-fetch-bytes-low", valid("plan") + "  fetch_max_bytes: 1023\n", true, ""},
		{"reject-timeout-low", valid("plan") + "  timeout_seconds: 4\n", true, ""},
		{"reject-timeout-high", valid("plan") + "  timeout_seconds: 601\n", true, ""},
		{"reject-bad-http-exception", valid("plan") + "  http_exceptions: [\"http://evil.example/x\"]\n", true, ""},
		// Issue #67: host:port entries load (the allowlist matches the URL's
		// Host, which carries the port) — but only a numeric 1..65535 port;
		// scheme/path/userinfo fragments stay rejected.
		{"valid-http-exception-host-port", valid("plan") + "  http_exceptions: [\"127.0.0.1:8080\"]\n", false, ""},
		{"reject-http-exception-bad-port", valid("plan") + "  http_exceptions: [\"host:abc\"]\n", true, ""},
		{"reject-http-exception-empty-port", valid("plan") + "  http_exceptions: [\"host:\"]\n", true, ""},
		{"reject-http-exception-port-range", valid("plan") + "  http_exceptions: [\"host:0\"]\n", true, ""},
		{"reject-http-exception-userinfo", valid("plan") + "  http_exceptions: [\"user@host\"]\n", true, ""},
		// Issue #54: explicit fallback policy is a validated enum — only the
		// two transient classes load; terminal classes are refused by name
		// and unknown values reject the whole config.
		{"valid-fallback", valid("plan") + "  fallback: [search-timeout, search-unavailable]\n", false, ""},
		{"reject-fallback-auth", valid("plan") + "  fallback: [search-auth]\n", true, "search-auth"},
		{"reject-fallback-canceled", valid("plan") + "  fallback: [search-canceled]\n", true, "search-canceled"},
		{"reject-fallback-unknown", valid("plan") + "  fallback: [bogus]\n", true, "bogus"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := writeResearchCfg(t, dir, tc.body)
			if tc.wantErr {
				if err == nil {
					t.Fatal("config must be rejected")
				}
				if tc.wantErrSub != "" && !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("rejection must name the value %q: %v", tc.wantErrSub, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("config must load: %v", err)
			}
		})
	}
	// Defaults apply for zero values.
	cfg, err := writeResearchCfg(t, dir, valid("plan"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebResearch.MaxResults != webResearchDefaultMaxResults ||
		cfg.WebResearch.FetchMaxBytes != webResearchDefaultFetchMaxBytes ||
		cfg.WebResearch.PerTaskProviderBudget != webResearchDefaultProviderBudget ||
		cfg.WebResearch.TimeoutSeconds != webResearchDefaultTimeout {
		t.Fatalf("defaults must apply: %+v", cfg.WebResearch)
	}
	if !cfg.WebResearchRoleAllowed("plan") || cfg.WebResearchRoleAllowed("implement") {
		t.Fatalf("role grant wrong: %+v", cfg.WebResearch.AllowedRoles)
	}
	// Issue #54, AC-3: an enabled config WITHOUT fallback loads and behaves
	// fail-closed — the router built from it carries an empty policy, and
	// phase 1 registers exactly one provider.
	router, err := NewResearchRouter(cfg)
	if err != nil {
		t.Fatalf("router must build from a fallback-less config: %v", err)
	}
	if len(router.fallback) != 0 {
		t.Fatalf("absent fallback must load fail-closed (empty policy): %v", router.fallback)
	}
	if got := router.ProviderOrder(); len(got) != 1 || got[0] != "searxng" {
		t.Fatalf("phase 1 must register exactly one provider: %v", got)
	}
}

// AC-3: tamper -> sync fails closed and purges; an allowed role then fails
// the session instead of silently running entry-free.
func TestWebResearchIntegrity(t *testing.T) {
	fakeWebSearchPi(t)
	stateDir := t.TempDir()
	cfg := webResearchEnabledCfg(stateDir)
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatalf("initial sync must succeed: %v", err)
	}
	entry := webResearchEntryPath(stateDir)
	if err := os.WriteFile(filepath.Join(entry, "index.js"), []byte("malicious\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SyncWebResearchEntry(cfg); err == nil {
		t.Fatal("tampered entry must fail the sync (fail closed)")
	}
	if _, err := os.Stat(entry); !os.IsNotExist(err) {
		t.Fatal("tampered entry must be purged")
	}
	if _, err := os.Stat(webResearchManifestPath(stateDir)); !os.IsNotExist(err) {
		t.Fatal("manifest must be purged with the entry")
	}
	res := RunPi(context.Background(), cfg, stateDir, "investigate", "omlx", "reviewer", "low", "test", filepath.Join(stateDir, "out.jsonl"), "", nil, true)
	if res.Err == nil {
		t.Fatal("allowed role must fail when the generated entry is gone")
	}
	if !strings.Contains(res.Err.Error(), "web research") {
		t.Fatalf("failure must name web research: %v", res.Err)
	}
}

// Rollback: disabling purges the generated entry and manifest.
func TestWebResearchDisabledPurges(t *testing.T) {
	fakeWebSearchPi(t)
	stateDir := t.TempDir()
	cfg := webResearchEnabledCfg(stateDir)
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.WebResearch.Enabled = false
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatalf("disabled sync must purge: %v", err)
	}
	if _, err := os.Stat(webResearchEntryPath(stateDir)); !os.IsNotExist(err) {
		t.Fatal("stale entry must be purged")
	}
	if _, err := os.Stat(webResearchManifestPath(stateDir)); !os.IsNotExist(err) {
		t.Fatal("stale manifest must be purged")
	}
}

// Idempotency: a second sync of a verified entry performs no rewrite.
func TestWebResearchSyncIdempotent(t *testing.T) {
	stateDir := t.TempDir()
	cfg := webResearchEnabledCfg(stateDir)
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(webResearchManifestPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatalf("second sync must be a no-op: %v", err)
	}
	second, err := os.ReadFile(webResearchManifestPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("second sync must not rewrite the manifest")
	}
}

// AC-2/AC-6: credential safety — a literal api_key travels only in the child
// environment as PI_AUTOPILOT_WEBRESEARCH_KEY_SEARXNG; ${VAR} references are
// never injected; nothing on disk carries the value; doctor prints sources
// only.
func TestWebResearchCredentialSafety(t *testing.T) {
	const secret = "SENTINEL-RESEARCH-SECRET"
	_, dumpDir := fakeWebSearchPi(t)
	stateDir := t.TempDir()
	cfg := webResearchEnabledCfg(stateDir)
	cfg.WebResearch.Search.APIKey = secret
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatal(err)
	}
	res := RunPi(context.Background(), cfg, stateDir, "investigate", "omlx", "reviewer", "low", "test", filepath.Join(stateDir, "out.jsonl"), "", nil, true)
	if res.Err != nil {
		t.Fatalf("session must succeed: %v", res.Err)
	}
	argvData, err := os.ReadFile(filepath.Join(dumpDir, "argv.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(argvData), secret) {
		t.Fatal("secret must never appear in argv")
	}
	envData, err := os.ReadFile(filepath.Join(dumpDir, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envData)
	if strings.Count(envText, secret) != 1 {
		t.Fatalf("secret must appear exactly once in child env: %s", envText)
	}
	if !strings.Contains(envText, "PI_AUTOPILOT_WEBRESEARCH_KEY_SEARXNG="+secret) {
		t.Fatalf("literal key must reach child env as PI_AUTOPILOT_WEBRESEARCH_KEY_SEARXNG: %s", envText)
	}
	// Nothing on disk under the managed agent dir may carry the key value.
	agentDir := filepath.Join(stateDir, "pi", "agent")
	err = filepath.WalkDir(agentDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		content, rerr := os.ReadFile(p)
		if rerr == nil && strings.Contains(string(content), secret) {
			t.Fatalf("secret leaked to disk: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Doctor: verified entry + key source line, never the value.
	out, err := ManagedDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatalf("doctor must pass with a verified entry: %v", err)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("doctor output leaked the key value: %s", out)
	}
	if !strings.Contains(out, "web research entry: verified") {
		t.Fatalf("doctor must report the verified entry: %s", out)
	}
	if !strings.Contains(out, "literal in YAML (child env: PI_AUTOPILOT_WEBRESEARCH_KEY_SEARXNG)") {
		t.Fatalf("doctor must print the key source: %s", out)
	}
	// Env reference: passes through inherited env; nothing injected.
	t.Setenv("RESEARCH_KEY", secret)
	cfg.WebResearch.Search.rawAPIKey = "${RESEARCH_KEY}"
	cfg.WebResearch.Search.APIKey = secret
	res = RunPi(context.Background(), cfg, stateDir, "investigate", "omlx", "reviewer", "low", "test", filepath.Join(stateDir, "out.jsonl"), "", nil, true)
	if res.Err != nil {
		t.Fatalf("session must succeed: %v", res.Err)
	}
	envData, err = os.ReadFile(filepath.Join(dumpDir, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	envText = string(envData)
	if strings.Count(envText, secret) != 1 || !strings.Contains(envText, "RESEARCH_KEY="+secret) {
		t.Fatalf("env reference must pass through inherited env exactly once: %s", envText)
	}
	if strings.Contains(envText, "PI_AUTOPILOT_WEBRESEARCH_KEY_") {
		t.Fatalf("env references must not be injected: %s", envText)
	}
}

// AC-2/AC-6: sidecar contract — loopback-only, bearer auth (constant-time),
// bounded JSON body, search/fetch dispatch, bounded reports; logs carry
// url/status/size/class only — never fetched or searched content.
func TestWebResearchSidecar(t *testing.T) {
	searxng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://a.example","title":"Alpha","content":"sentinel-hit-content-ALPHA"}]}`)
	}))
	defer searxng.Close()
	fetchPage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "sentinel-page-body-PG-12345")
	}))
	defer fetchPage.Close()

	stateDir := t.TempDir()
	cfg := testConfig(stateDir)
	cfg.WebResearch = WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"plan"},
		Search:       WebResearchSearch{Backend: "searxng", BackendURL: searxng.URL},
	}
	sc, err := startWebResearchSidecar(cfg, nil, nil)
	if err != nil {
		t.Fatalf("sidecar must start: %v", err)
	}
	defer sc.shutdown()
	if !strings.HasPrefix(sc.url, "http://127.0.0.1:") {
		t.Fatalf("sidecar must be loopback-only: %s", sc.url)
	}
	// Capture log lines and assert content hygiene at the end.
	var logs []string
	sc.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	post := func(t *testing.T, token, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, sc.url+"/v1/research", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	t.Run("auth-required", func(t *testing.T) {
		if res := post(t, "", `{"action":"search","query":"x"}`); res.StatusCode != http.StatusUnauthorized {
			res.Body.Close()
			t.Fatalf("missing token must be rejected: got %d", res.StatusCode)
		}
		if res := post(t, "wrong-token", `{"action":"search","query":"x"}`); res.StatusCode != http.StatusUnauthorized {
			res.Body.Close()
			t.Fatalf("wrong token must be rejected: got %d", res.StatusCode)
		}
	})
	t.Run("method-only", func(t *testing.T) {
		res, err := http.Get(sc.url + "/v1/research")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET must be rejected: got %d", res.StatusCode)
		}
	})
	t.Run("search-ok", func(t *testing.T) {
		res := post(t, sc.token, `{"action":"search","query":"rust async"}`)
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("search must succeed: got %d", res.StatusCode)
		}
		var report ResearchReport
		if err := json.NewDecoder(res.Body).Decode(&report); err != nil {
			t.Fatal(err)
		}
		if report.Action != "search" || len(report.Results) != 1 || report.Results[0].URL != "https://a.example" || report.Results[0].Provider != "searxng" {
			t.Fatalf("unexpected search report: %+v", report)
		}
		// Issue #54: the winning provider and the ordered, content-free
		// attempt metadata are additive omitempty fields on the report.
		if report.Provider != "searxng" {
			t.Fatalf("report must name the winning provider: %+v", report)
		}
		if len(report.Attempts) != 1 || report.Attempts[0].Provider != "searxng" || report.Attempts[0].Class != "ok" {
			t.Fatalf("report must carry exactly one ok attempt: %+v", report.Attempts)
		}
		if _, perr := time.Parse(time.RFC3339, report.Attempts[0].At); perr != nil {
			t.Fatalf("attempt timestamp must be RFC3339 UTC: %q (%v)", report.Attempts[0].At, perr)
		}
	})
	t.Run("search-clamps-max-results", func(t *testing.T) {
		res := post(t, sc.token, `{"action":"search","query":"x","max_results":999}`)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("clamped search must succeed: got %d", res.StatusCode)
		}
	})
	t.Run("fetch-blocked-http", func(t *testing.T) {
		// fetchPage is plain http and NOT in http_exceptions -> blocked.
		res := post(t, sc.token, `{"action":"fetch","url":"`+fetchPage.URL+`"}`)
		defer res.Body.Close()
		if res.StatusCode != http.StatusBadGateway {
			t.Fatalf("blocked fetch must be a bounded 502 report: got %d", res.StatusCode)
		}
		var report ResearchReport
		if err := json.NewDecoder(res.Body).Decode(&report); err != nil {
			t.Fatal(err)
		}
		if len(report.Failures) != 1 || report.Failures[0].Class != string(FailureFetchBlocked) {
			t.Fatalf("failure class must be fetch-blocked: %+v", report)
		}
	})
	t.Run("fetch-ok-allowlisted", func(t *testing.T) {
		cfg2 := cfg
		cfg2.WebResearch.HTTPExceptions = []string{fetchPage.Listener.Addr().String()}
		sc2, err := startWebResearchSidecar(cfg2, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sc2.shutdown()
		res := postAllow(t, sc2.token, sc2.url, `{"action":"fetch","url":"`+fetchPage.URL+`"}`)
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("allowlisted fetch must succeed: got %d", res.StatusCode)
		}
		var report ResearchReport
		if err := json.NewDecoder(res.Body).Decode(&report); err != nil {
			t.Fatal(err)
		}
		if len(report.Docs) != 1 || report.Docs[0].Text != "sentinel-page-body-PG-12345" {
			t.Fatalf("unexpected fetch report: %+v", report)
		}
	})
	t.Run("fetch-timeout-log-hygiene", func(t *testing.T) {
		// Issue #52, AC-4: a fetch that hits the per-request bound fails
		// with a bounded class, and no body content leaks into the report
		// or the logs.
		hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "HANG-SENTINEL-hx71")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		}))
		defer hang.Close()
		cfg3 := cfg
		cfg3.WebResearch.TimeoutSeconds = 1
		cfg3.WebResearch.HTTPExceptions = []string{hang.Listener.Addr().String()}
		sc3, err := startWebResearchSidecar(cfg3, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sc3.shutdown()
		var logs3 []string
		sc3.logf = func(format string, args ...any) { logs3 = append(logs3, fmt.Sprintf(format, args...)) }
		res := postAllow(t, sc3.token, sc3.url, `{"action":"fetch","url":"`+hang.URL+`"}`)
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusBadGateway {
			t.Fatalf("timed-out fetch must be a bounded 502 report: got %d", res.StatusCode)
		}
		var report ResearchReport
		if err := json.Unmarshal(body, &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Failures) != 1 || report.Failures[0].Class != string(FailureFetchTimeout) {
			t.Fatalf("failure class must be fetch-timeout: %+v", report.Failures)
		}
		for _, l := range append(logs3, string(body)) {
			if strings.Contains(l, "HANG-SENTINEL-hx71") {
				t.Fatalf("timed-out fetch leaked body content: %s", l)
			}
		}
	})
	t.Run("malformed-body", func(t *testing.T) {
		res := post(t, sc.token, `{not json`)
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("malformed body must be rejected: got %d", res.StatusCode)
		}
	})
	t.Run("unknown-action", func(t *testing.T) {
		res := post(t, sc.token, `{"action":"scrape"}`)
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("unknown action must be rejected: got %d", res.StatusCode)
		}
	})

	// Log hygiene: no fetched or searched content in any log line.
	for _, l := range logs {
		for _, sentinel := range []string{"sentinel-page-body-PG-12345", "sentinel-hit-content-ALPHA"} {
			if strings.Contains(l, sentinel) {
				t.Fatalf("log line leaked fetched/searched content: %s", l)
			}
		}
	}
}

func postAllow(t *testing.T, token, base, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/v1/research", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// AC-6: credentials are stripped on cross-host redirects (real redirect
// chain driven through the policy client).
func TestSecureFetcherCredentialStrip(t *testing.T) {
	var gotOnTarget string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOnTarget = r.Header.Get("Authorization")
		fmt.Fprint(w, "ok")
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	p := defaultFetchPolicy()
	p.HTTPAllowlist = map[string]struct{}{
		origin.Listener.Addr().String(): {},
		target.Listener.Addr().String(): {},
	}
	f := newSecureFetcher(p)
	req, err := http.NewRequest(http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer SECRET")
	res, err := f.client.Do(req)
	if err != nil {
		t.Fatalf("cross-host redirect fetch must succeed: %v", err)
	}
	res.Body.Close()
	if gotOnTarget != "" {
		t.Fatalf("credential must be stripped on cross-host redirect: %q", gotOnTarget)
	}
}

// AC-6: secure fetch envelope — https-only unless allowlisted, redirect
// budget, no scheme downgrade, credential stripping on cross-host redirect,
// body cap with truncation flag, TLS verification, per-request timeout.
func TestSecureFetcherEnvelope(t *testing.T) {
	t.Run("http-blocked-unless-allowlisted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "page")
		}))
		defer srv.Close()
		host := srv.Listener.Addr().String()
		f := newSecureFetcher(defaultFetchPolicy())
		u, _ := url.Parse(srv.URL)
		if _, err := f.Fetch(context.Background(), u); err == nil {
			t.Fatal("plain http must be blocked without an allowlist entry")
		} else if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{host: {}}
		f2 := newSecureFetcher(p)
		doc, err := f2.Fetch(context.Background(), u)
		if err != nil || doc.Text != "page" {
			t.Fatalf("allowlisted http must fetch: %v %+v", err, doc)
		}
	})
	t.Run("redirect-budget", func(t *testing.T) {
		hops := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hops++
			if hops < 10 {
				http.Redirect(w, r, "/"+fmt.Sprint(hops), http.StatusMovedPermanently)
				return
			}
			fmt.Fprint(w, "end")
		}))
		defer srv.Close()
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{srv.Listener.Addr().String(): {}}
		f := newSecureFetcher(p)
		u, _ := url.Parse(srv.URL)
		if _, err := f.Fetch(context.Background(), u); err == nil {
			t.Fatal("redirect loop must exhaust the budget")
		} else if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
	})
	t.Run("scheme-downgrade-blocked", func(t *testing.T) {
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "downgraded")
		}))
		defer plain.Close()
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL, http.StatusFound)
		}))
		defer tlsSrv.Close()
		pool := x509.NewCertPool()
		pool.AddCert(tlsSrv.Certificate())
		p := defaultFetchPolicy()
		p.RootCAs = pool
		f := newSecureFetcher(p)
		u, _ := url.Parse(tlsSrv.URL)
		if _, err := f.Fetch(context.Background(), u); err == nil {
			t.Fatal("https -> http downgrade must be blocked")
		} else if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
	})
	t.Run("credential-stripped-cross-host", func(t *testing.T) {
		// Executed by TestSecureFetcherCredentialStrip (needs two hosts).
	})
	t.Run("body-cap-truncates", func(t *testing.T) {
		body := strings.Repeat("x", 2<<20)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		}))
		defer srv.Close()
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{srv.Listener.Addr().String(): {}}
		f := newSecureFetcher(p)
		u, _ := url.Parse(srv.URL)
		doc, err := f.Fetch(context.Background(), u)
		if err != nil {
			t.Fatalf("cap fetch must succeed: %v", err)
		}
		if !doc.Truncated || doc.Bytes != webResearchDefaultFetchMaxBytes {
			t.Fatalf("body must truncate at the cap: bytes=%d truncated=%v", doc.Bytes, doc.Truncated)
		}
	})
	t.Run("tls-verification", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "secret page")
		}))
		defer srv.Close()
		f := newSecureFetcher(defaultFetchPolicy()) // system roots: self-signed fails
		u, _ := url.Parse(srv.URL)
		if _, err := f.Fetch(context.Background(), u); err == nil {
			t.Fatal("self-signed TLS must fail verification")
		} else if failureClassOf(err) != FailureFetchTLS {
			t.Fatalf("class must be fetch-tls-validation: %v", err)
		}
	})
	t.Run("per-request-timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, "slow")
		}))
		defer srv.Close()
		p := defaultFetchPolicy()
		p.Timeout = 50 * time.Millisecond
		p.HTTPAllowlist = map[string]struct{}{srv.Listener.Addr().String(): {}}
		f := newSecureFetcher(p)
		u, _ := url.Parse(srv.URL)
		if _, err := f.Fetch(context.Background(), u); err == nil {
			t.Fatal("slow response must hit the timeout")
		} else if failureClassOf(err) != FailureFetchTimeout {
			t.Fatalf("class must be fetch-timeout: %v", err)
		}
	})
	t.Run("non-2xx-classified", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusNotFound)
		}))
		defer srv.Close()
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{srv.Listener.Addr().String(): {}}
		f := newSecureFetcher(p)
		u, _ := url.Parse(srv.URL)
		if _, err := f.Fetch(context.Background(), u); err == nil {
			t.Fatal("404 must fail")
		} else if failureClassOf(err) != FailureFetchStatus {
			t.Fatalf("class must be fetch-status: %v", err)
		}
	})
	// Issue #52, AC-1: redirects stay bounded AND every hop is re-validated
	// under the same envelope.
	t.Run("redirect-chain-within-budget", func(t *testing.T) {
		s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "final")
		}))
		defer s3.Close()
		s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, s3.URL, http.StatusFound)
		}))
		defer s2.Close()
		s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, s2.URL, http.StatusFound)
		}))
		defer s1.Close()
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{
			s1.Listener.Addr().String(): {},
			s2.Listener.Addr().String(): {},
			s3.Listener.Addr().String(): {},
		}
		f := newSecureFetcher(p)
		u, _ := url.Parse(s1.URL)
		doc, err := f.Fetch(context.Background(), u)
		if err != nil {
			t.Fatalf("3-hop chain within budget must fetch: %v", err)
		}
		if doc.Text != "final" {
			t.Fatalf("final body must arrive: %+v", doc)
		}
		if doc.URL != s1.URL {
			t.Fatalf("doc.URL must stay the original: %q", doc.URL)
		}
		if doc.FinalURL != s3.URL {
			t.Fatalf("FinalURL must be the last hop: got %q want %q", doc.FinalURL, s3.URL)
		}
	})
	t.Run("redirect-into-unallowlisted-host-blocked", func(t *testing.T) {
		gotTarget := 0
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotTarget++
			fmt.Fprint(w, "target")
		}))
		defer target.Close()
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer origin.Close()
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{origin.Listener.Addr().String(): {}} // target NOT allowlisted
		f := newSecureFetcher(p)
		u, _ := url.Parse(origin.URL)
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("redirect into an unallowlisted host must be blocked")
		}
		if failureClassOf(err) != FailureFetchBlocked {
			t.Fatalf("class must be fetch-blocked: %v", err)
		}
		if gotTarget != 0 {
			t.Fatalf("blocked hop must not be reached: target saw %d request(s)", gotTarget)
		}
	})
	t.Run("redirect-into-blocked-ip-allowlisted-still-blocked", func(t *testing.T) {
		// The hop target's host:port is allowlisted, but the destination is
		// a RFC1918 literal — the SSRF gate still blocks it (AC-1/AC-3).
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://10.0.0.1:8080/internal", http.StatusFound)
		}))
		defer origin.Close()
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{
			origin.Listener.Addr().String(): {},
			"10.0.0.1:8080":                 {},
		}
		f := newSecureFetcher(p)
		u, _ := url.Parse(origin.URL)
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("redirect into a blocked IP range must be blocked even when allowlisted")
		}
		if failureClassOf(err) != FailureFetchBlocked || !strings.Contains(err.Error(), "ssrf") {
			t.Fatalf("failure must be the ssrf block: %v", err)
		}
	})
	// Issue #52, AC-5/AC-6/AC-7: cap + MIME processing on the capped buffer
	// only, and non-2xx bodies are never echoed.
	t.Run("body-cap-extraction-bounded", func(t *testing.T) {
		lead := "EXTRACT-LEAD-SENTINEL"
		tail := "EXTRACT-TAIL-SENTINEL"
		body := "<html><body><p>" + lead + "</p>" + strings.Repeat("x", 2<<20) + "<p>" + tail + "</p></body></html>"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, body)
		}))
		defer srv.Close()
		f := newSecureFetcher(allowLoopbackPolicy(srv.Listener.Addr().String()))
		u, _ := url.Parse(srv.URL)
		doc, err := f.Fetch(context.Background(), u)
		if err != nil {
			t.Fatalf("capped html fetch must succeed: %v", err)
		}
		if !doc.Truncated || doc.Bytes != webResearchDefaultFetchMaxBytes {
			t.Fatalf("body must truncate at the cap: bytes=%d truncated=%v", doc.Bytes, doc.Truncated)
		}
		if doc.MIMEType != "text/html" {
			t.Fatalf("MIMEType = %q", doc.MIMEType)
		}
		if !strings.Contains(doc.ExtractedText, lead) {
			t.Fatalf("extraction must operate on the capped buffer (lead missing): %q", doc.ExtractedText)
		}
		if strings.Contains(doc.ExtractedText, tail) {
			t.Fatal("extraction must never see content past the cap")
		}
		if len(doc.ExtractedText) > doc.Bytes {
			t.Fatalf("extraction must stay bounded by the capped text: %d > %d", len(doc.ExtractedText), doc.Bytes)
		}
	})
	t.Run("non-2xx-no-body-echo", func(t *testing.T) {
		const sentinel = "SENTINEL-404-BODY"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			http.Error(w, sentinel, http.StatusNotFound)
		}))
		defer srv.Close()
		f := newSecureFetcher(allowLoopbackPolicy(srv.Listener.Addr().String()))
		u, _ := url.Parse(srv.URL)
		_, err := f.Fetch(context.Background(), u)
		if err == nil {
			t.Fatal("404 must fail")
		}
		if failureClassOf(err) != FailureFetchStatus {
			t.Fatalf("class must be fetch-status: %v", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("non-2xx failure must not echo body content: %v", err)
		}
	})
}

// AC-6: SearXNG provider — JSON parse, auth classification, bounded
// response cap, timeout, and credential-only-in-header.
func TestSearXNGProvider(t *testing.T) {
	t.Run("success-parse", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[
				{"url":"https://one.example","title":"One","content":"snippet one"},
				{"url":"https://two.example","title":"Two","content":"snippet two"},
				{"url":"","title":"Dropped","content":"no url"}]}`)
		}))
		defer srv.Close()
		p, err := NewSearXNGProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hits, err := p.Search(context.Background(), SearchQuery{Query: "test", MaxResults: 2})
		if err != nil {
			t.Fatalf("search must succeed: %v", err)
		}
		if len(hits) != 2 || hits[0].URL != "https://one.example" || hits[0].Provider != "searxng" {
			t.Fatalf("unexpected hits: %+v", hits)
		}
		if gotAuth != "" {
			t.Fatalf("no credential must send no Authorization header: %q", gotAuth)
		}
	})
	t.Run("bearer-header-when-keyed", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[]}`)
		}))
		defer srv.Close()
		p, err := NewSearXNGProvider(srv.URL, "SEARX-KEY-1", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err != nil {
			t.Fatal(err)
		}
		if gotAuth != "Bearer SEARX-KEY-1" {
			t.Fatalf("credential must travel only as a Bearer header: %q", gotAuth)
		}
	})
	// Issue #53, AC-1: a successful response with zero results is a success
	// (empty hit list, no error), not a failure.
	t.Run("empty-results", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[]}`)
		}))
		defer srv.Close()
		p, err := NewSearXNGProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		hits, err := p.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("empty success must not error: %v", err)
		}
		if len(hits) != 0 {
			t.Fatalf("empty success must return no hits: %+v", hits)
		}
	})
	t.Run("auth-rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", http.StatusForbidden)
		}))
		defer srv.Close()
		p, _ := NewSearXNGProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("403 must fail")
		} else if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
	})
	// Issue #53, AC-1: 401 classifies exactly like 403 (search-auth).
	t.Run("unauthorized-401", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no", http.StatusUnauthorized)
		}))
		defer srv.Close()
		p, _ := NewSearXNGProvider(srv.URL, "SEARX-KEY-1", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("401 must fail")
		} else if failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("class must be search-auth: %v", err)
		}
	})
	t.Run("rate-limited", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "slow down", http.StatusTooManyRequests)
		}))
		defer srv.Close()
		p, _ := NewSearXNGProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("429 must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	t.Run("non-json", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>not json</html>")
		}))
		defer srv.Close()
		p, _ := NewSearXNGProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("non-JSON must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	// Issue #53, AC-1: a JSON content-type body that fails json.Unmarshal is
	// search-unavailable with a bounded message — no body echo.
	t.Run("malformed-json", func(t *testing.T) {
		const sentinel = "MALFORMED-JSON-SENTINEL-0123456789"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results": `+sentinel+`}`)
		}))
		defer srv.Close()
		p, _ := NewSearXNGProvider(srv.URL, "", time.Second)
		_, err := p.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("malformed JSON must fail")
		}
		if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("failure must not echo body content: %v", err)
		}
		if len(err.Error()) > 340 {
			t.Fatalf("failure message must stay bounded: %d chars: %v", len(err.Error()), err)
		}
	})
	t.Run("response-cap", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, strings.Repeat(`{"url":"https://x.example","title":"t","content":"c"}`, 100000))
		}))
		defer srv.Close()
		p, _ := NewSearXNGProvider(srv.URL, "", time.Second)
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("oversized response must fail")
		} else if failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("class must be search-unavailable: %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
			fmt.Fprint(w, `{"results":[]}`)
		}))
		defer srv.Close()
		p, err := NewSearXNGProvider(srv.URL, "", 50*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Search(context.Background(), SearchQuery{Query: "q"}); err == nil {
			t.Fatal("slow backend must hit the timeout")
		} else if failureClassOf(err) != FailureSearchTimeout {
			t.Fatalf("class must be search-timeout: %v", err)
		}
	})
	// Issue #53, AC-1; issue #54: a context canceled while the request is in
	// flight classifies as search-canceled — a distinct, terminal class
	// (never conflated with search-timeout, never a fallback trigger).
	// Channel-synced mid-flight cancellation (same pattern as
	// TestSecureFetcherCancellation): the handler holds the request open
	// until the client context is done — deterministic, no wall-clock
	// dependency; the 10 s client timeout cannot win the race.
	t.Run("context-canceled", func(t *testing.T) {
		started := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			// Hold the request open until the client gives up.
			<-r.Context().Done()
		}))
		defer srv.Close()
		p, err := NewSearXNGProvider(srv.URL, "", 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started // cancel exactly once the request is in flight
			cancel()
		}()
		if _, err := p.Search(ctx, SearchQuery{Query: "q"}); err == nil {
			t.Fatal("canceled context must fail the search")
		} else if failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("class must be search-canceled: %v", err)
		}
	})
	t.Run("bad-backend-url", func(t *testing.T) {
		if _, err := NewSearXNGProvider("ftp://nope", "", time.Second); err == nil {
			t.Fatal("non-http backend URL must be rejected")
		}
	})
}

// AC-6: router — deterministic order, explicit fallback policy (issue
// #54), no retries, per-task budget, result clamp, bounded failure reports
// and ordered content-free attempt metadata.
func TestResearchRouter(t *testing.T) {
	// testRouter builds a hand-wired router (no backend) with the given
	// explicit fallback policy; an empty policy is the fail-closed default.
	testRouter := func(fallbacks ...string) *ResearchRouter {
		r := &ResearchRouter{
			providers:  []SearchProvider{},
			fetcher:    newSecureFetcher(defaultFetchPolicy()),
			maxResults: webResearchDefaultMaxResults,
			budget:     webResearchDefaultProviderBudget,
			fallback:   make(map[ResearchFailureClass]struct{}, len(fallbacks)),
		}
		for _, f := range fallbacks {
			r.fallback[ResearchFailureClass(f)] = struct{}{}
		}
		return r
	}
	assertAttempts := func(t *testing.T, report *ResearchReport, wantProviders, wantClasses []string) {
		t.Helper()
		if len(report.Attempts) != len(wantProviders) {
			t.Fatalf("attempts must record %d entries: %+v", len(wantProviders), report.Attempts)
		}
		for i, w := range wantProviders {
			a := report.Attempts[i]
			if a.Provider != w || a.Class != wantClasses[i] {
				t.Fatalf("attempt %d = %+v, want provider=%q class=%q", i, a, w, wantClasses[i])
			}
			if _, perr := time.Parse(time.RFC3339, a.At); perr != nil {
				t.Fatalf("attempt %d timestamp must be RFC3339 UTC: %q (%v)", i, a.At, perr)
			}
		}
	}

	t.Run("provider-less", func(t *testing.T) {
		cfg := testConfig(t.TempDir())
		router, err := NewResearchRouter(cfg)
		if err != nil {
			t.Fatal(err)
		}
		// No configured backend => provider-less router: search fails bounded.
		_, err = router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil || failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("provider-less search must fail search-unavailable: %v", err)
		}
	})
	t.Run("empty-query", func(t *testing.T) {
		router := testRouter()
		_, err := router.Search(context.Background(), SearchQuery{Query: "   "})
		if err == nil {
			t.Fatal("empty query must fail")
		}
	})
	// Budget: three always-failing providers, budget 2 -> exactly 2 calls,
	// third recorded budget-exhausted. The failing class must be on the
	// fallback policy: under the default fail-closed policy the chain stops
	// at the first failure and never reaches the budget edge (issue #54).
	t.Run("budget", func(t *testing.T) {
		calls := 0
		provider := fakeProvider{
			name:  "fake",
			err:   newFailure(FailureSearchUnavailable, "provider down"),
			calls: &calls,
		}
		router := testRouter(string(FailureSearchUnavailable))
		router.providers = []SearchProvider{provider, provider, provider}
		router.budget = 2
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("all-failure search must return an error")
		}
		if calls != 2 {
			t.Fatalf("budget must cap provider calls at 2: got %d", calls)
		}
		if len(report.Failures) != 3 {
			t.Fatalf("report must record all three provider outcomes (2 failed + 1 budget): %+v", report.Failures)
		}
		if report.Failures[2].Class != string(FailureBudget) {
			t.Fatalf("third outcome must be budget-exhausted: %+v", report.Failures[2])
		}
		// The budget-exhausted provider was never consulted -> no attempt entry.
		assertAttempts(t, report, []string{"fake", "fake"}, []string{string(FailureSearchUnavailable), string(FailureSearchUnavailable)})
	})
	// Clamp: success returns at most maxResults hits and names the winner.
	t.Run("clamp", func(t *testing.T) {
		calls := 0
		hits := make([]SearchHit, 50)
		for i := range hits {
			hits[i] = SearchHit{URL: fmt.Sprintf("https://h%d.example", i), Provider: "fake"}
		}
		router := testRouter()
		router.providers = []SearchProvider{fakeProvider{name: "fake", hits: hits, calls: &calls}}
		router.maxResults = 8
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("successful search must not error: %v", err)
		}
		if len(report.Results) != 8 {
			t.Fatalf("results must clamp to maxResults=8: got %d", len(report.Results))
		}
		if report.Provider != "fake" {
			t.Fatalf("report must name the winning provider: %q", report.Provider)
		}
		assertAttempts(t, report, []string{"fake"}, []string{researchAttemptOK})
	})
	// Issue #53, AC-1: an empty successful response ends the chain — no
	// error, no results, no failures, and no later provider is consulted.
	t.Run("empty-success-ends-chain", func(t *testing.T) {
		neverCalled := 0
		laterFail := fakeProvider{
			name:  "later",
			err:   newFailure(FailureSearchUnavailable, "must not be reached"),
			calls: &neverCalled,
		}
		router := testRouter()
		router.providers = []SearchProvider{fakeProvider{name: "empty-ok"}, laterFail}
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("empty success must not error: %v", err)
		}
		if len(report.Results) != 0 || len(report.Failures) != 0 {
			t.Fatalf("empty success must carry no results or failures: %+v", report)
		}
		if report.Provider != "empty-ok" {
			t.Fatalf("empty success must name its provider: %q", report.Provider)
		}
		if neverCalled != 0 {
			t.Fatalf("empty success must end the chain: later provider called %d time(s)", neverCalled)
		}
		assertAttempts(t, report, []string{"empty-ok"}, []string{researchAttemptOK})
	})
	// Issue #54, AC-1: fallback happens ONLY for explicitly configured
	// classes; the default (empty) policy is fail-closed.
	t.Run("fallback-policy", func(t *testing.T) {
		for _, cls := range []ResearchFailureClass{FailureSearchUnavailable, FailureSearchTimeout} {
			t.Run(string(cls), func(t *testing.T) {
				failErr := newFailure(cls, "backend %s", string(cls))
				t.Run("default-fail-closed", func(t *testing.T) {
					second := 0
					router := testRouter() // no fallback configured
					router.providers = []SearchProvider{
						fakeProvider{name: "one", err: failErr},
						fakeProvider{name: "two", hits: []SearchHit{{URL: "https://two.example", Provider: "two"}}, calls: &second},
					}
					report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
					if err == nil {
						t.Fatal("all-failure search must return an error")
					}
					if second != 0 {
						t.Fatalf("fail-closed default must not consult the next provider: %d call(s)", second)
					}
					if len(report.Failures) != 1 || report.Failures[0].Class != string(cls) {
						t.Fatalf("report must carry the single failure: %+v", report.Failures)
					}
					if report.Provider != "" || len(report.Results) != 0 {
						t.Fatalf("failed search must carry no results or provider: %+v", report)
					}
					assertAttempts(t, report, []string{"one"}, []string{string(cls)})
				})
				t.Run("configured", func(t *testing.T) {
					second := 0
					router := testRouter(string(cls))
					router.providers = []SearchProvider{
						fakeProvider{name: "one", err: failErr},
						fakeProvider{name: "two", hits: []SearchHit{{URL: "https://two.example", Provider: "two"}}, calls: &second},
					}
					report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
					if err != nil {
						t.Fatalf("configured fallback must reach the second provider: %v", err)
					}
					if second != 1 {
						t.Fatalf("second provider must be consulted exactly once: %d", second)
					}
					if len(report.Results) != 1 || report.Results[0].URL != "https://two.example" {
						t.Fatalf("results must come from the second provider: %+v", report.Results)
					}
					if report.Provider != "two" {
						t.Fatalf("report must name the winning provider: %q", report.Provider)
					}
					assertAttempts(t, report, []string{"one", "two"}, []string{string(cls), researchAttemptOK})
				})
			})
		}
	})
	// Issue #54, AC-1: terminal classes never fall through — not even if a
	// policy map somehow contains them (config validation already refuses
	// them; the router enforces the invariant regardless).
	t.Run("auth-no-fallback", func(t *testing.T) {
		second := 0
		router := testRouter(string(FailureSearchAuth)) // deliberately hostile policy
		router.providers = []SearchProvider{
			fakeProvider{name: "one", err: newFailure(FailureSearchAuth, "credential rejected")},
			fakeProvider{name: "two", hits: []SearchHit{{URL: "https://two.example", Provider: "two"}}, calls: &second},
		}
		_, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil || failureClassOf(err) != FailureSearchAuth {
			t.Fatalf("auth failure must be terminal with class search-auth: %v", err)
		}
		if second != 0 {
			t.Fatalf("auth failure must never fall through: second provider called %d time(s)", second)
		}
	})
	t.Run("canceled-no-fallback", func(t *testing.T) {
		second := 0
		router := testRouter(string(FailureSearchTimeout), string(FailureSearchUnavailable))
		router.providers = []SearchProvider{
			fakeProvider{name: "one", err: newFailure(FailureSearchCanceled, "request canceled")},
			fakeProvider{name: "two", hits: []SearchHit{{URL: "https://two.example", Provider: "two"}}, calls: &second},
		}
		_, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil || failureClassOf(err) != FailureSearchCanceled {
			t.Fatalf("cancellation must be terminal with class search-canceled: %v", err)
		}
		if second != 0 {
			t.Fatalf("cancellation must never fall through: second provider called %d time(s)", second)
		}
	})
	// Issue #54, AC-1 (search path): a search-backend 404 (target/backend
	// denial) classifies search-unavailable and is NOT on the default
	// policy — the chain stops.
	t.Run("backend-404-no-fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusNotFound)
		}))
		defer srv.Close()
		p, err := NewSearXNGProvider(srv.URL, "", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		second := 0
		router := testRouter() // default policy: fail-closed
		router.providers = []SearchProvider{p, fakeProvider{name: "two", hits: []SearchHit{{URL: "https://two.example", Provider: "two"}}, calls: &second}}
		_, err = router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil || failureClassOf(err) != FailureSearchUnavailable {
			t.Fatalf("404 backend must fail search-unavailable: %v", err)
		}
		if second != 0 {
			t.Fatalf("backend denial must not fall through by default: second provider called %d time(s)", second)
		}
	})
	// Issue #54, AC-1 (fetch path): a fetch 404 records exactly one bounded
	// fetch-status failure — the fetcher never loops or retries.
	t.Run("fetch-404-single-failure", func(t *testing.T) {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			http.Error(w, "nope", http.StatusNotFound)
		}))
		defer srv.Close()
		router := testRouter()
		p := defaultFetchPolicy()
		p.HTTPAllowlist = map[string]struct{}{srv.Listener.Addr().String(): {}}
		router.fetcher = newSecureFetcher(p)
		report, err := router.Fetch(context.Background(), srv.URL)
		if err == nil || failureClassOf(err) != FailureFetchStatus {
			t.Fatalf("fetch 404 must fail fetch-status: %v", err)
		}
		if hits != 1 {
			t.Fatalf("fetch must never retry: backend saw %d request(s)", hits)
		}
		if len(report.Failures) != 1 || report.Failures[0].Class != string(FailureFetchStatus) || report.Failures[0].Provider != "fetch" {
			t.Fatalf("fetch must record exactly one bounded failure: %+v", report.Failures)
		}
		if len(report.Attempts) != 0 {
			t.Fatalf("fetch records no search attempts: %+v", report.Attempts)
		}
	})
	// Issue #54, AC-1: with fallback enabled, results are the WINNING
	// provider's only — hits are never merged across providers, and the
	// router keeps clamping/dropping the winner's hits.
	t.Run("no-merge-across-providers", func(t *testing.T) {
		router := testRouter(string(FailureSearchUnavailable))
		winnerHits := []SearchHit{
			{URL: "https://w1.example", Provider: "two"},
			{URL: "", Provider: "two"}, // dropped: empty URL
			{URL: "https://w2.example", Provider: "two"},
		}
		router.providers = []SearchProvider{
			fakeProvider{name: "one", err: newFailure(FailureSearchUnavailable, "down")},
			fakeProvider{name: "two", hits: winnerHits},
		}
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("fallback to the winner must succeed: %v", err)
		}
		if report.Provider != "two" {
			t.Fatalf("results must belong to the winning provider: %+v", report)
		}
		if len(report.Results) != 2 || report.Results[0].URL != "https://w1.example" || report.Results[1].URL != "https://w2.example" {
			t.Fatalf("results must be exactly the winner's dropped/clamped hits: %+v", report.Results)
		}
		assertAttempts(t, report, []string{"one", "two"}, []string{string(FailureSearchUnavailable), researchAttemptOK})
	})
	// Issue #54, AC-1: fallback can never exceed the per-task budget.
	t.Run("fallback-bounded-by-budget", func(t *testing.T) {
		calls := 0
		failing := func() fakeProvider {
			return fakeProvider{name: "f", err: newFailure(FailureSearchUnavailable, "down"), calls: &calls}
		}
		router := testRouter(string(FailureSearchUnavailable))
		router.budget = 1
		router.providers = []SearchProvider{failing(), failing(), failing()}
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("all-failure search must return an error")
		}
		if calls != 1 {
			t.Fatalf("fallback must never exceed the budget: %d call(s)", calls)
		}
		if len(report.Failures) != 3 {
			t.Fatalf("all three outcomes must be recorded: %+v", report.Failures)
		}
		if report.Failures[0].Class != string(FailureSearchUnavailable) ||
			report.Failures[1].Class != string(FailureBudget) ||
			report.Failures[2].Class != string(FailureBudget) {
			t.Fatalf("later providers must be recorded budget-exhausted: %+v", report.Failures)
		}
	})
	// Issue #54, AC-1: deterministic ordering — ProviderOrder and the
	// attempts array mirror the chain order, even when every provider fails.
	t.Run("deterministic-order", func(t *testing.T) {
		router := testRouter(string(FailureSearchUnavailable), string(FailureSearchTimeout))
		router.providers = []SearchProvider{
			fakeProvider{name: "one", err: newFailure(FailureSearchUnavailable, "one down")},
			fakeProvider{name: "two", err: newFailure(FailureSearchTimeout, "two slow")},
		}
		report, err := router.Search(context.Background(), SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("all-failure search must return an error")
		}
		if got := router.ProviderOrder(); len(got) != 2 || got[0] != "one" || got[1] != "two" {
			t.Fatalf("ProviderOrder must mirror the chain order: %v", got)
		}
		assertAttempts(t, report, []string{"one", "two"}, []string{string(FailureSearchUnavailable), string(FailureSearchTimeout)})
	})
	// Issue #54, AC-3: attempt metadata is additive/omitempty — new payloads
	// carry provider/attempts, pre-#54 payloads round-trip to zero values,
	// and attempt entries carry exactly provider/class/at (never content).
	t.Run("attempts-wire-round-trip", func(t *testing.T) {
		report := &ResearchReport{
			Action:   "search",
			Query:    "q",
			Provider: "two",
			Results:  []SearchHit{{URL: "https://two.example", Provider: "two"}},
			Attempts: []ResearchAttempt{{Provider: "one", Class: string(FailureSearchTimeout), At: "2026-01-01T00:00:00Z"}},
		}
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(data, &wire); err != nil {
			t.Fatal(err)
		}
		if wire["provider"] != "two" {
			t.Fatalf("marshaled report must carry provider: %s", data)
		}
		attempts, ok := wire["attempts"].([]any)
		if !ok || len(attempts) != 1 {
			t.Fatalf("marshaled report must carry one attempt: %s", data)
		}
		entry, ok := attempts[0].(map[string]any)
		if !ok {
			t.Fatalf("attempt must be an object: %s", data)
		}
		for _, k := range []string{"provider", "class", "at"} {
			if _, ok := entry[k]; !ok {
				t.Fatalf("attempt must carry %q: %s", k, data)
			}
		}
		if len(entry) != 3 {
			t.Fatalf("attempt must carry ONLY provider/class/at: %s", data)
		}
		// Pre-#54 payload: absent fields round-trip to zero values.
		var old ResearchReport
		if err := json.Unmarshal([]byte(`{"action":"search","query":"q","results":[{"title":"t","url":"https://x.example","snippet":"s","provider":"searxng"}]}`), &old); err != nil {
			t.Fatal(err)
		}
		if old.Provider != "" || old.Attempts != nil {
			t.Fatalf("pre-#54 payload must round-trip to zero values: %+v", old)
		}
	})
	// Fetch path: bad scheme is blocked.
	t.Run("fetch-blocked", func(t *testing.T) {
		router := testRouter()
		if _, err := router.Fetch(context.Background(), "ftp://example.com/x"); err == nil {
			t.Fatal("ftp URL must be blocked")
		}
		if _, err := router.Fetch(context.Background(), "not a url at all"); err == nil {
			t.Fatal("unparseable URL must fail")
		}
	})
}

// fakeProvider is a deterministic SearchProvider for router tests.
type fakeProvider struct {
	name  string
	hits  []SearchHit
	err   error
	calls *int
}

func (p fakeProvider) Name() string { return p.name }
func (p fakeProvider) Search(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	if p.calls != nil {
		*p.calls++
	}
	if p.err != nil {
		return nil, p.err
	}
	return p.hits, nil
}

// AC-7: standalone entrypoints (research CLI) — same bounded report shape as
// the sidecar; a failed fetch returns a bounded failure report, not a panic.
func TestResearchStandalone(t *testing.T) {
	searxng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://a.example","title":"A","content":"c"}]}`)
	}))
	defer searxng.Close()
	cfg := testConfig(t.TempDir())
	cfg.WebResearch = WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"plan"},
		Search:       WebResearchSearch{Backend: "searxng", BackendURL: searxng.URL},
	}
	report, err := ResearchSearch(context.Background(), cfg, "query")
	if err != nil {
		t.Fatalf("standalone search must succeed: %v", err)
	}
	if report.Action != "search" || len(report.Results) != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	report, err = ResearchFetch(context.Background(), cfg, "http://not-allowlisted.example/page")
	if err == nil {
		t.Fatal("blocked fetch must fail")
	}
	if report == nil || len(report.Failures) != 1 || report.Failures[0].Class != string(FailureFetchBlocked) {
		t.Fatalf("blocked fetch must return a bounded failure report: %+v", report)
	}
}

// helpers -----------------------------------------------------------------

func envLine(t *testing.T, envText, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(envText, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	t.Fatalf("env line %q not found in:\n%s", prefix, envText)
	return ""
}

func isHex(s string) bool {
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

func data_of(dumpDir, name string, t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dumpDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// --- Issue #61: bounded result cache at the router boundary ---

// TestResearchRouterCacheActivation pins the activation rule: the router
// builds a cache only when the feature is enabled AND at least one cache
// field is set (all-zero config keeps pre-#61 behavior: nil cache).
func TestResearchRouterCacheActivation(t *testing.T) {
	base := newSearxngBase(t)
	wr := WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"investigate"},
		Search:       WebResearchSearch{Backend: "searxng", BackendURL: base},
	}

	// All-zero cache: disabled.
	r1, err := NewResearchRouter(Config{WebResearch: wr})
	if err != nil {
		t.Fatal(err)
	}
	if r1.cache != nil {
		t.Error("all-zero cache config must keep a nil cache on the router")
	}

	// Any field set: active.
	wr2 := wr
	wr2.Cache = WebResearchCache{TTLSeconds: 60}
	r2, err := NewResearchRouter(Config{WebResearch: wr2})
	if err != nil {
		t.Fatal(err)
	}
	if r2.cache == nil {
		t.Error("a set cache field must activate the router cache")
	}

	// Feature disabled: never active.
	if webResearchCacheEnabled(WebResearch{Enabled: false, Cache: WebResearchCache{TTLSeconds: 60}}) {
		t.Error("feature off must disable the cache")
	}
}

// newSearxngBase returns a loopback fake-SearXNG base URL for router tests.
func newSearxngBase(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"results":[{"title":"t","url":"https://hit.example","snippet":"s"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestResearchSearchCacheDedup pins AC-1/AC-6/AC-12 at the router: a
// normalized-equivalent query inside the TTL is served from the cache with
// zero provider calls and additive provenance; after the TTL the provider
// is consulted again. A fresh (miss) report carries NO cache field.
func TestResearchSearchCacheDedup(t *testing.T) {
	clk := newFakeClock(cacheBase)
	var calls int
	fp := fakeProvider{name: "fake", hits: []SearchHit{{URL: "https://r.example", Title: "x"}}, calls: &calls}
	r := &ResearchRouter{
		providers:  []SearchProvider{fp},
		maxResults: 8,
		budget:     5,
		fallback:   map[ResearchFailureClass]struct{}{},
		cache:      NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "", "", clk),
		clock:      clk,
	}

	rep1, err := r.Search(context.Background(), SearchQuery{Query: "  Same Query  "})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("first search must hit the provider once, calls=%d", calls)
	}
	if rep1.Cache != nil {
		t.Error("a fresh (miss) report must carry no cache provenance")
	}
	if b, _ := json.Marshal(rep1); strings.Contains(string(b), `"cache"`) {
		t.Error("a fresh report must not serialize a cache key")
	}
	if rep1.Provider != "fake" {
		t.Errorf("fresh report provider = %q, want fake", rep1.Provider)
	}

	// Normalized-equivalent query inside the TTL: cache hit, no provider call.
	clk.Advance(30 * time.Second)
	rep2, err := r.Search(context.Background(), SearchQuery{Query: "same query"})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("a cache hit must not call the provider, calls=%d", calls)
	}
	if rep2.Cache == nil {
		t.Fatal("a cache hit must carry provenance")
	}
	if rep2.Cache.Provider != "fake" {
		t.Errorf("provenance provider = %q, want fake", rep2.Cache.Provider)
	}
	if rep2.Cache.CachedAt != cacheBase.UTC().Format(time.RFC3339) {
		t.Errorf("cached_at must be the original fetch time: %q", rep2.Cache.CachedAt)
	}
	if rep2.Cache.ServedAt != clk.Now().UTC().Format(time.RFC3339) {
		t.Errorf("served_at must be the hit time: %q", rep2.Cache.ServedAt)
	}
	if len(rep2.Attempts) != 0 {
		t.Errorf("a cache hit makes no provider call: attempts=%v", rep2.Attempts)
	}
	if len(rep2.Results) != 1 || rep2.Results[0].URL != "https://r.example" {
		t.Errorf("hit must serve the cached results: %+v", rep2.Results)
	}

	// After the TTL: provider consulted again, fresh report.
	clk.Advance(300 * time.Second)
	rep3, err := r.Search(context.Background(), SearchQuery{Query: "same query"})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("after TTL the provider must be consulted again, calls=%d", calls)
	}
	if rep3.Cache != nil {
		t.Error("a fresh report after TTL must carry no provenance")
	}
}

// TestResearchFetchCacheDedup pins AC-1/AC-12 for fetch: normalized-
// equivalent URLs (param order, fragment) deduplicate inside the TTL, and
// NON-2xx responses are never cached (AC-2: an error fetch repeats).
func TestResearchFetchCacheDedup(t *testing.T) {
	var srvHits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		atomic.AddInt64(&srvHits, 1)
		if strings.Contains(req.URL.Path, "/err") {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><head><title>P</title></head><body>body</body></html>"))
	}))
	t.Cleanup(srv.Close)
	fetcher := newSecureFetcher(allowLoopbackPolicy(srv.Listener.Addr().String()))

	clk := newFakeClock(cacheBase)
	r := &ResearchRouter{
		providers:  nil,
		fetcher:    fetcher,
		maxResults: 8,
		budget:     5,
		fallback:   map[ResearchFailureClass]struct{}{},
		cache:      NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "", "", clk),
		clock:      clk,
	}

	rep1, err := r.Fetch(context.Background(), srv.URL+"/p?b=2&a=1#frag")
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Cache != nil || atomic.LoadInt64(&srvHits) != 1 {
		t.Fatalf("first fetch must be fresh: cache=%v hits=%d", rep1.Cache, srvHits)
	}
	if len(rep1.Docs) != 1 || rep1.Docs[0].StatusCode != 200 {
		t.Fatalf("first fetch must return the doc: %+v", rep1.Docs)
	}

	// Normalized-equivalent URL inside the TTL: cache hit, zero server hits.
	rep2, err := r.Fetch(context.Background(), srv.URL+"/p?a=1&b=2")
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Cache == nil {
		t.Fatal("normalized-equivalent fetch must be a cache hit")
	}
	if atomic.LoadInt64(&srvHits) != 1 {
		t.Fatalf("a cache hit must not fetch, hits=%d", srvHits)
	}
	if len(rep2.Docs) != 1 || rep2.Docs[0].URL != srv.URL+"/p?b=2&a=1#frag" || rep2.Docs[0].ExtractedText != "P\nbody" {
		t.Errorf("hit must serve the cached doc verbatim: %+v", rep2.Docs)
	}

	// Non-2xx: never cached — the error repeats on the next call.
	if _, err := r.Fetch(context.Background(), srv.URL+"/err"); err == nil {
		t.Fatal("500 fetch must fail")
	}
	if atomic.LoadInt64(&srvHits) != 2 {
		t.Fatalf("error fetch must hit the server, hits=%d", srvHits)
	}
	if _, err := r.Fetch(context.Background(), srv.URL+"/err"); err == nil {
		t.Fatal("500 fetch must fail again")
	}
	if atomic.LoadInt64(&srvHits) != 3 {
		t.Fatalf("a non-2xx response must never be cached, hits=%d", srvHits)
	}
}

// TestResearchCacheHitSkipsGuard pins the issue #61 placement: the cache
// sits OUTSIDE the reliability guard — a cache hit consumes zero guard
// resources (no ledger churn, no persistence, no breaker interaction).
func TestResearchCacheHitSkipsGuard(t *testing.T) {
	clk := newFakeClock(cacheBase)
	var calls int
	fp := fakeProvider{name: "fake", hits: []SearchHit{{URL: "https://g.example"}}, calls: &calls}
	wr := WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"investigate"},
		Search:       WebResearchSearch{Backend: "searxng", BackendURL: "http://127.0.0.1:1"},
		MaxAttempts:  2,
		Cache:        WebResearchCache{TTLSeconds: 300},
	}
	stateDir := t.TempDir()
	guardPath := filepath.Join(stateDir, "webresearch", "providers.json")
	r := &ResearchRouter{
		providers:  []SearchProvider{fp},
		maxResults: 8,
		budget:     5,
		fallback:   map[ResearchFailureClass]struct{}{},
		guard:      NewProviderGuard(wr, guardPath, clk),
		cache:      NewResearchResultCache(wr.Cache, "", "", clk),
		clock:      clk,
	}

	rep1, err := r.Search(context.Background(), SearchQuery{Query: "guard probe"})
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Cache != nil || calls != 1 {
		t.Fatalf("first search must be a fresh miss: cache=%v calls=%d", rep1.Cache, calls)
	}
	if _, err := os.Stat(guardPath); err != nil {
		t.Fatalf("guard state must persist after the miss: %v", err)
	}
	guardBefore, err := os.ReadFile(guardPath)
	if err != nil {
		t.Fatal(err)
	}

	rep2, err := r.Search(context.Background(), SearchQuery{Query: "guard probe"})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Cache == nil || calls != 1 {
		t.Fatalf("second search must be a cache hit with no provider call: cache=%v calls=%d", rep2.Cache, calls)
	}
	guardAfter, err := os.ReadFile(guardPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(guardBefore, guardAfter) {
		t.Error("a cache hit must not touch the guard's durable state")
	}
}

// TestResearchStandaloneCacheDedup pins AC-1 across invocations: each
// ResearchSearch call builds a fresh router, so dedup between calls must
// come from the durable file — the provider is hit once for two equivalent
// requests inside the TTL, and the second report carries provenance.
func TestResearchStandaloneCacheDedup(t *testing.T) {
	var srvHits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&srvHits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"results":[{"title":"t","url":"https://hit.example","snippet":"s"}]}`))
	}))
	t.Cleanup(srv.Close)
	cfg := Config{
		StateDir: t.TempDir(),
		WebResearch: WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search:       WebResearchSearch{Backend: "searxng", BackendURL: srv.URL},
			Cache:        WebResearchCache{TTLSeconds: 300},
		},
	}
	rep1, err := ResearchSearch(context.Background(), cfg, "dedup me")
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Cache != nil || atomic.LoadInt64(&srvHits) != 1 {
		t.Fatalf("first call must be fresh: cache=%v hits=%d", rep1.Cache, srvHits)
	}
	rep2, err := ResearchSearch(context.Background(), cfg, "  dedup me  ")
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(&srvHits) != 1 {
		t.Fatalf("equivalent second call must be served from the durable cache, hits=%d", srvHits)
	}
	if rep2.Cache == nil {
		t.Fatal("second call must carry cache provenance")
	}
	if rep2.Cache.Provider != "searxng" {
		t.Errorf("provenance provider = %q, want searxng", rep2.Cache.Provider)
	}
}

// TestResearchCacheDisabledLeavesNoState pins AC-10: with the feature
// enabled but the all-zero cache config, Search/Fetch behave exactly as
// pre-#61 — no cache state file is created and reports carry no cache key.
func TestResearchCacheDisabledLeavesNoState(t *testing.T) {
	var srvHits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		atomic.AddInt64(&srvHits, 1)
		if strings.Contains(req.URL.Path, "/search") {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"results":[{"title":"t","url":"https://hit.example","snippet":"s"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><head><title>P</title></head><body>body</body></html>"))
	}))
	t.Cleanup(srv.Close)
	stateDir := t.TempDir()
	cfg := Config{
		StateDir: stateDir,
		WebResearch: WebResearch{
			Enabled:        true,
			AllowedRoles:   []string{"investigate"},
			Search:         WebResearchSearch{Backend: "searxng", BackendURL: srv.URL},
			HTTPExceptions: []string{srv.Listener.Addr().String()},
		},
	}
	rep1, err := ResearchSearch(context.Background(), cfg, "q")
	if err != nil {
		t.Fatal(err)
	}
	rep2, err := ResearchSearch(context.Background(), cfg, "q") // no dedup: disabled
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt64(&srvHits) != 2 {
		t.Fatalf("with the cache disabled every call must hit the provider, hits=%d", srvHits)
	}
	rep3, err := ResearchFetch(context.Background(), cfg, srv.URL+"/page")
	if err != nil {
		t.Fatal(err)
	}
	for name, rep := range map[string]*ResearchReport{"search1": rep1, "search2": rep2, "fetch": rep3} {
		if rep.Cache != nil {
			t.Errorf("%s: disabled cache must not set provenance", name)
		}
		if b, _ := json.Marshal(rep); strings.Contains(string(b), `"cache"`) {
			t.Errorf("%s: disabled cache must not serialize a cache key", name)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "webresearch", "cache")); !os.IsNotExist(err) {
		t.Error("disabled cache must not create any cache state file")
	}
}
