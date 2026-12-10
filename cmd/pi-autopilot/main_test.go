package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

// TestVersionReport asserts the exact three-line format of the `version`
// subcommand output with default (un-injected) build values: version `dev`,
// commit `unknown`, and the host GOOS/GOARCH. issue #13, AC-2.
func TestVersionReport(t *testing.T) {
	want := fmt.Sprintf("pi-autopilot %s\ncommit=%s\nGOOS=%s GOARCH=%s\n",
		"dev", "unknown", runtime.GOOS, runtime.GOARCH)
	got := versionReport()
	if got != want {
		t.Fatalf("versionReport() = %q, want %q", got, want)
	}
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("versionReport() produced %d lines, want 3: %q", len(lines), got)
	}
	if !strings.HasPrefix(lines[0], "pi-autopilot dev") {
		t.Fatalf("line 1 = %q, want prefix %q", lines[0], "pi-autopilot dev")
	}
	if lines[1] != "commit=unknown" {
		t.Fatalf("line 2 = %q, want %q", lines[1], "commit=unknown")
	}
	if !strings.HasPrefix(lines[2], "GOOS="+runtime.GOOS+" GOARCH="+runtime.GOARCH) {
		t.Fatalf("line 3 = %q, want GOOS=%s GOARCH=%s", lines[2], runtime.GOOS, runtime.GOARCH)
	}
}

// TestRunModeRouting (AC-9 / issue #19): legacy configs (no projects:) always
// run a single App; multi-project configs run the whole registry under one
// Supervisor only when -project is absent, and narrow to a single App when a
// project is selected.
func TestRunModeRouting(t *testing.T) {
	legacy := autopilot.Config{}
	if got := runMode(legacy, ""); got != "single" {
		t.Fatalf("legacy config must run a single App, got %q", got)
	}
	multi := autopilot.Config{Projects: []autopilot.Project{{ID: "alpha", Repo: "owner/a"}, {ID: "beta", Repo: "owner/b"}}}
	if got := runMode(multi, ""); got != "supervisor" {
		t.Fatalf("multi config without -project must run the Supervisor, got %q", got)
	}
	if got := runMode(multi, "alpha"); got != "single" {
		t.Fatalf("multi config with -project must narrow to a single App, got %q", got)
	}
	// A legacy config with a stray -project is still single (SelectProject is identity).
	if got := runMode(legacy, "anything"); got != "single" {
		t.Fatalf("legacy config must stay single regardless of -project, got %q", got)
	}
}

// cliRegistryFile parses the durable registry file written by the CLI ops so
// the test proves the on-disk shape (the same file the Supervisor reads).
func cliRegistryFile(t *testing.T, path string) autopilot.RegistryFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var f autopilot.RegistryFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("registry.json is not valid JSON: %v", err)
	}
	return f
}

func cliEntry(t *testing.T, f autopilot.RegistryFile, id string) (autopilot.RegistryEntry, bool) {
	t.Helper()
	for _, e := range f.Entries {
		if e.ID == id {
			return e, true
		}
	}
	return autopilot.RegistryEntry{}, false
}

// TestProjectRegistryOpsCLI (issue #23, AC-5): the CLI subcommand drives the
// SAME durable registry the Supervisor does — identical persisted shape,
// idempotent ops, validation parity (config ids refuse runtime add, unknown
// ids fail), and config.yaml is never rewritten. Read-only ops leave no file.
func TestProjectRegistryOpsCLI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlText := `state_dir: ./state
allowed_models:
  - qwen2.5:7b
  - qwen2.5:1.5b
telegram_chat_id: 12345
models:
  investigate: {provider: ollama, id: qwen2.5:7b, thinking: low}
  plan: {provider: ollama, id: qwen2.5:7b, thinking: medium}
  implement: {provider: ollama, id: qwen2.5:7b, thinking: off}
  review: {provider: ollama, id: qwen2.5:1.5b, thinking: low}
  chat: {provider: ollama, id: qwen2.5:7b, thinking: low}
projects:
  - id: alpha
    repo: owner/alpha
  - id: beta
    repo: owner/beta
`
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgBefore, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(cfg.StateDir, "registry.json")

	// Read-only op on a fresh registry: no file is created.
	if err := runProjectRegistry(cfg, []string{"list"}, false); err != nil {
		t.Fatalf("list on a fresh registry: %v", err)
	}
	if _, err := os.Stat(regPath); !os.IsNotExist(err) {
		t.Fatalf("list must not create registry.json (err=%v)", err)
	}

	// add: runtime entry persisted, active.
	if err := runProjectRegistry(cfg, []string{"add", "gamma", "owner/gamma"}, false); err != nil {
		t.Fatalf("add gamma: %v", err)
	}
	f := cliRegistryFile(t, regPath)
	if e, ok := cliEntry(t, f, "gamma"); !ok || e.Origin != "runtime" || e.Repo != "owner/gamma" || e.State != "" {
		t.Fatalf("add must persist an active runtime entry: %+v", e)
	}
	// Idempotent re-add.
	if err := runProjectRegistry(cfg, []string{"add", "gamma", "owner/gamma"}, false); err != nil {
		t.Fatalf("re-add must be idempotent: %v", err)
	}
	f = cliRegistryFile(t, regPath)
	gammaCount := 0
	for _, e := range f.Entries {
		if e.ID == "gamma" {
			gammaCount++
		}
	}
	if gammaCount != 1 {
		t.Fatalf("re-add must not duplicate the record: %d", gammaCount)
	}

	// stop/start: lifecycle on the same file, under the right ids.
	if err := runProjectRegistry(cfg, []string{"stop", "gamma"}, false); err != nil {
		t.Fatalf("stop gamma: %v", err)
	}
	f = cliRegistryFile(t, regPath)
	if e, _ := cliEntry(t, f, "gamma"); e.State != "stopped" {
		t.Fatalf("stop must persist state=stopped: %+v", e)
	}
	if err := runProjectRegistry(cfg, []string{"start", "gamma"}, false); err != nil {
		t.Fatalf("start gamma: %v", err)
	}
	f = cliRegistryFile(t, regPath)
	if e, _ := cliEntry(t, f, "gamma"); e.State != "" {
		t.Fatalf("start must clear the durable state: %+v", e)
	}

	// A config project stops under its own id (the Telegram /stop parity path).
	if err := runProjectRegistry(cfg, []string{"stop", "alpha"}, false); err != nil {
		t.Fatalf("stop alpha: %v", err)
	}
	f = cliRegistryFile(t, regPath)
	if e, ok := cliEntry(t, f, "alpha"); !ok || e.State != "stopped" || e.Origin != "config" {
		t.Fatalf("stop alpha must persist under its own id: %+v", e)
	}

	// remove: archive without purge, purge with tombstone, option validation.
	if err := runProjectRegistry(cfg, []string{"remove", "gamma"}, false); err != nil {
		t.Fatalf("remove gamma: %v", err)
	}
	f = cliRegistryFile(t, regPath)
	if e, _ := cliEntry(t, f, "gamma"); e.State != "stopped" {
		t.Fatalf("remove without purge must archive: %+v", e)
	}
	if err := runProjectRegistry(cfg, []string{"remove", "gamma", "bogus"}, false); err == nil {
		t.Fatal("remove with an unknown option must fail")
	}
	if err := runProjectRegistry(cfg, []string{"remove", "gamma", "purge"}, false); err != nil {
		t.Fatalf("remove gamma purge: %v", err)
	}
	f = cliRegistryFile(t, regPath)
	if e, _ := cliEntry(t, f, "gamma"); e.State != "purged" {
		t.Fatalf("purge must persist the tombstone: %+v", e)
	}

	// inspect + validation parity.
	if err := runProjectRegistry(cfg, []string{"inspect", "alpha"}, false); err != nil {
		t.Fatalf("inspect alpha: %v", err)
	}
	if err := runProjectRegistry(cfg, []string{"inspect", "delta"}, false); err == nil {
		t.Fatal("inspect of an unknown id must fail")
	}
	if err := runProjectRegistry(cfg, []string{"stop", "delta"}, false); err == nil {
		t.Fatal("stop of an unknown id must fail")
	}
	if err := runProjectRegistry(cfg, []string{"add", "alpha", "owner/x"}, false); err == nil {
		t.Fatal("add of a config-defined id must fail")
	}
	if err := runProjectRegistry(cfg, []string{"start", "gamma"}, false); err == nil {
		t.Fatal("start of a purged id must fail")
	}
	if err := runProjectRegistry(cfg, []string{"bogus"}, false); err == nil {
		t.Fatal("unknown action must fail")
	}

	// config.yaml is never rewritten by registry ops.
	cfgAfter, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(cfgBefore) != string(cfgAfter) {
		t.Fatalf("config.yaml must never be rewritten by registry ops:\nbefore:%safter:%s", cfgBefore, cfgAfter)
	}
}

// TestProjectRegistryPrioritySchedulerCLI (issue #121): the CLI drives the
// SAME durable priority overrides and scheduler-mode override the Supervisor
// reads — persisted atomically in registry.json, validation parity (unknown
// ids / malformed values / invalid modes fail without writing), reset clears,
// config.yaml never rewritten.
func TestProjectRegistryPrioritySchedulerCLI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yamlText := `state_dir: ./state
allowed_models:
  - qwen2.5:7b
telegram_chat_id: 12345
models:
  investigate: {provider: ollama, id: qwen2.5:7b, thinking: low}
  plan: {provider: ollama, id: qwen2.5:7b, thinking: medium}
  implement: {provider: ollama, id: qwen2.5:7b, thinking: off}
  review: {provider: ollama, id: qwen2.5:7b, thinking: low}
  chat: {provider: ollama, id: qwen2.5:7b, thinking: low}
projects:
  - id: alpha
    repo: owner/alpha
  - id: beta
    repo: owner/beta
    priority: 7
`
	if err := os.WriteFile(cfgPath, []byte(yamlText), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgBefore, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(cfg.StateDir, "registry.json")

	// Report on a fresh registry: no file is created, config priorities show.
	if err := runProjectRegistry(cfg, []string{"priority"}, false); err != nil {
		t.Fatalf("priority report: %v", err)
	}
	if _, err := os.Stat(regPath); !os.IsNotExist(err) {
		t.Fatal("the priority report must not create registry.json")
	}
	if err := runProjectRegistry(cfg, []string{"scheduler"}, false); err != nil {
		t.Fatalf("scheduler report: %v", err)
	}

	// Set a runtime override: persisted in registry.json AND readable through
	// a reload (the Supervisor's view).
	if err := runProjectRegistry(cfg, []string{"priority", "beta", "-5"}, false); err != nil {
		t.Fatalf("priority set: %v", err)
	}
	f := cliRegistryFile(t, regPath)
	if f.Scheduler != "" {
		t.Fatalf("priority op must not touch the scheduler override: %q", f.Scheduler)
	}
	reg, err := autopilot.LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := reg.Priority("beta"); !ok || p != -5 {
		t.Fatalf("reloaded override = %d,%v; want -5,true", p, ok)
	}

	// Validation parity: unknown id, malformed and out-of-range values fail
	// without changing anything.
	if err := runProjectRegistry(cfg, []string{"priority", "delta", "1"}, false); err == nil {
		t.Fatal("unknown id must fail")
	}
	if err := runProjectRegistry(cfg, []string{"priority", "alpha", "12abc"}, false); err == nil {
		t.Fatal("malformed priority must fail")
	}
	if err := runProjectRegistry(cfg, []string{"priority", "alpha", "1001"}, false); err == nil {
		t.Fatal("out-of-range priority must fail")
	}
	if p, _ := reg.Priority("beta"); p != -5 {
		t.Fatalf("failed writes must not change anything (got %d)", p)
	}

	// Explicit reset clears the override.
	if err := runProjectRegistry(cfg, []string{"priority", "beta", "reset"}, false); err != nil {
		t.Fatalf("priority reset: %v", err)
	}
	reg2, err := autopilot.LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg2.Priority("beta"); ok {
		t.Fatal("reset must clear the override")
	}

	// Scheduler mode: invalid never writes; valid persists and survives a
	// reload; "default" resets.
	if err := runProjectRegistry(cfg, []string{"scheduler", "bogus"}, false); err == nil {
		t.Fatal("invalid mode must fail")
	}
	f = cliRegistryFile(t, regPath)
	if f.Scheduler != "" {
		t.Fatalf("invalid mode must not write: %q", f.Scheduler)
	}
	if err := runProjectRegistry(cfg, []string{"scheduler", "priority_drain"}, false); err != nil {
		t.Fatalf("scheduler set: %v", err)
	}
	reg3, err := autopilot.LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reg3.SchedulerMode() != "priority_drain" {
		t.Fatalf("reloaded mode = %q; want priority_drain", reg3.SchedulerMode())
	}
	if err := runProjectRegistry(cfg, []string{"scheduler", "default"}, false); err != nil {
		t.Fatalf("scheduler reset: %v", err)
	}
	reg4, err := autopilot.LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reg4.SchedulerMode() != "" {
		t.Fatalf("default must reset the override: %q", reg4.SchedulerMode())
	}

	// config.yaml is never rewritten by the new ops either.
	cfgAfter, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(cfgBefore) != string(cfgAfter) {
		t.Fatal("config.yaml must never be rewritten by priority/scheduler ops")
	}
}

// researchCLIBaseYAML is a minimal valid supervisor config (the same shape
// as webresearch_test.go's baseResearchYAML) without the web_research block;
// the research CLI tests append the block under test.
const researchCLIBaseYAML = `repo: owner/repo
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

// writeResearchCLICfg writes the base config plus the given web_research YAML
// block into dir and returns the loaded config (issue #55, AC-1: the CLI
// tests drive the same ReadConfig path main() does).
func writeResearchCLICfg(t *testing.T, dir, wrBlock string) autopilot.Config {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(researchCLIBaseYAML+wrBlock), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// researchEnabledBlock renders a web_research block: searxng backend at
// backendURL (never contacted unless a search runs), optional extra lines
// (e.g. http_exceptions, max_results, fetch_max_bytes).
func researchEnabledBlock(backendURL string, extraLines ...string) string {
	lines := []string{
		"web_research:",
		"  enabled: true",
		"  allowed_roles: [investigate]",
		"  search:",
		"    backend: searxng",
		"    backend_url: " + backendURL,
	}
	lines = append(lines, extraLines...)
	return strings.Join(lines, "\n") + "\n"
}

// TestResearchCLISearch (issue #55, AC-1): `research search <query>`
// dispatches to ResearchSearch and returns the bounded report main() prints
// — action/query, the winning provider, the provider's hits and the ok
// attempt metadata (issue #54). The loopback httptest server stands in for
// SearXNG (same convention as webresearch_test.go — no external network).
func TestResearchCLISearch(t *testing.T) {
	searxng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://a.example","title":"A","content":"c"}]}`)
	}))
	defer searxng.Close()
	cfg := writeResearchCLICfg(t, t.TempDir(), researchEnabledBlock(searxng.URL))
	report, err := runResearch(context.Background(), cfg, []string{"search", "test query"})
	if err != nil {
		t.Fatalf("search dispatch must succeed: %v", err)
	}
	if report.Action != "search" || report.Query != "test query" {
		t.Fatalf("report must name the search action and query: %+v", report)
	}
	if report.Provider != "searxng" {
		t.Fatalf("report must name the winning provider: %+v", report)
	}
	if len(report.Results) != 1 || report.Results[0].URL != "https://a.example" || report.Results[0].Provider != "searxng" {
		t.Fatalf("report must carry the single provider hit: %+v", report.Results)
	}
	if len(report.Attempts) != 1 || report.Attempts[0].Class != "ok" {
		t.Fatalf("report must carry exactly one ok attempt: %+v", report.Attempts)
	}
	// main() prints json.MarshalIndent(report, "", "  "): the CLI output is
	// pretty-printed JSON of exactly this report.
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("CLI report must marshal to JSON: %v", err)
	}
	if wire["action"] != "search" || wire["query"] != "test query" || wire["provider"] != "searxng" {
		t.Fatalf("marshaled report must carry action/query/provider: %s", data)
	}
}

// TestResearchCLIFetch (issue #55, AC-1): `research fetch <url>` dispatches
// to ResearchFetch under the security envelope — plain http only for the
// allowlisted loopback host (http_exceptions) — and returns the bounded
// document (body, status, byte count, truncation flag). The loopback
// allowlist entry is set in memory on the loaded config (same convention as
// webresearch_test.go's sidecar fetch tests).
func TestResearchCLIFetch(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "page-body-12345")
	}))
	defer page.Close()
	cfg := writeResearchCLICfg(t, t.TempDir(), researchEnabledBlock("http://127.0.0.1:8080"))
	cfg.WebResearch.HTTPExceptions = []string{page.Listener.Addr().String()}
	report, err := runResearch(context.Background(), cfg, []string{"fetch", page.URL})
	if err != nil {
		t.Fatalf("allowlisted fetch dispatch must succeed: %v", err)
	}
	if report.Action != "fetch" || report.URL != page.URL {
		t.Fatalf("report must name the fetch action and URL: %+v", report)
	}
	if len(report.Docs) != 1 {
		t.Fatalf("report must carry exactly one document: %+v", report.Docs)
	}
	doc := report.Docs[0]
	if doc.Text != "page-body-12345" || doc.StatusCode != 200 || doc.Bytes != len("page-body-12345") || doc.Truncated {
		t.Fatalf("document must be the bounded, untruncated page body: %+v", doc)
	}
}

// TestResearchCLIMalformed (issue #55, AC-1): wrong arg counts and unknown
// subcommands return a bounded usage error — the same "usage:" probe main()
// uses to map it to usage() + os.Exit(2) (exit code preserved by the
// refactor, issue #55 §5).
func TestResearchCLIMalformed(t *testing.T) {
	cfg := writeResearchCLICfg(t, t.TempDir(), researchEnabledBlock("http://127.0.0.1:8080"))
	cases := []struct {
		name string
		args []string
	}{
		{"missing-query", []string{"search"}},
		{"extra-arg", []string{"search", "q", "extra"}},
		{"unknown-subcommand", []string{"bogus"}},
		{"missing-url", []string{"fetch"}},
		{"no-args", []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report, err := runResearch(context.Background(), cfg, tc.args)
			if err == nil {
				t.Fatalf("malformed input must fail: report=%+v", report)
			}
			if report != nil {
				t.Fatalf("usage error must carry no report: %+v", report)
			}
			if !strings.Contains(err.Error(), "usage:") {
				t.Fatalf("usage error must name the usage (main() probes for it): %v", err)
			}
		})
	}
}

// TestResearchCLIProviderFailure (issue #55, AC-1): provider failures are
// bounded and classified — the default-off gate refuses a disabled feature
// (the pure decision main() maps to log.Fatal), a dead search backend fails
// search-unavailable, and an unallowlisted http fetch is blocked before any
// network (fetch-blocked).
func TestResearchCLIProviderFailure(t *testing.T) {
	t.Run("disabled-feature-gate", func(t *testing.T) {
		cfg := writeResearchCLICfg(t, t.TempDir(), "web_research:\n  enabled: false\n")
		if cfg.WebResearch.Enabled {
			t.Fatal("disabled config must load with the feature off")
		}
		if err := researchGateError(cfg); err == nil {
			t.Fatal("gate must refuse a disabled feature")
		} else if !strings.Contains(err.Error(), "web_research is disabled in config.yaml") {
			t.Fatalf("gate error must name the disabled feature: %v", err)
		}
		// The same config, enabled, passes the gate (the rest of the
		// subcommand is exercised by the sibling tests).
		cfg.WebResearch.Enabled = true
		if err := researchGateError(cfg); err != nil {
			t.Fatalf("enabled feature must pass the gate: %v", err)
		}
	})
	t.Run("search-backend-down", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		cfg := writeResearchCLICfg(t, t.TempDir(), researchEnabledBlock(srv.URL))
		report, err := runResearch(context.Background(), cfg, []string{"search", "q"})
		if err == nil {
			t.Fatalf("dead backend must fail the search: %+v", report)
		}
		if report == nil || len(report.Failures) != 1 || report.Failures[0].Class != string(autopilot.FailureSearchUnavailable) {
			t.Fatalf("failure must be recorded as bounded search-unavailable: %+v", report)
		}
		if !strings.Contains(err.Error(), string(autopilot.FailureSearchUnavailable)) {
			t.Fatalf("error must carry the failure class: %v", err)
		}
	})
	t.Run("fetch-blocked-unallowlisted", func(t *testing.T) {
		// No http_exceptions: the scheme gate blocks before any DNS or
		// connection (the host never exists — determinism without network).
		cfg := writeResearchCLICfg(t, t.TempDir(), researchEnabledBlock("http://127.0.0.1:8080"))
		report, err := runResearch(context.Background(), cfg, []string{"fetch", "http://unallowlisted.example/page"})
		if err == nil {
			t.Fatalf("unallowlisted http fetch must fail: %+v", report)
		}
		if report == nil || len(report.Failures) != 1 || report.Failures[0].Class != string(autopilot.FailureFetchBlocked) {
			t.Fatalf("failure must be bounded fetch-blocked: %+v", report)
		}
		if !strings.Contains(err.Error(), string(autopilot.FailureFetchBlocked)) {
			t.Fatalf("error must carry the failure class: %v", err)
		}
	})
}

// TestResearchCLIOutputBounds (issue #55, AC-1): the CLI output stays
// bounded — the report marshals to pretty-printed JSON carrying only the
// bounded ResearchReport fields, failure messages stay capped (boundedError
// cap + class prefix), fetch bodies truncate at fetch_max_bytes, and search
// results clamp to max_results.
func TestResearchCLIOutputBounds(t *testing.T) {
	t.Run("json-format", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[{"url":"https://a.example","title":"A","content":"c"}]}`)
		}))
		defer srv.Close()
		cfg := writeResearchCLICfg(t, t.TempDir(), researchEnabledBlock(srv.URL))
		report, err := runResearch(context.Background(), cfg, []string{"search", "q"})
		if err != nil {
			t.Fatalf("search must succeed: %v", err)
		}
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(data, &wire); err != nil {
			t.Fatalf("report must marshal to JSON: %v", err)
		}
		// Only the bounded ResearchReport fields may appear on the wire.
		for k := range wire {
			switch k {
			case "action", "query", "url", "provider", "results", "docs", "failures", "attempts":
			default:
				t.Fatalf("unexpected report field %q: %s", k, data)
			}
		}
		results, ok := wire["results"].([]any)
		if !ok || len(results) > 8 { // default max_results
			t.Fatalf("results must be an array bounded by max_results: %s", data)
		}
		// Pretty-printed: nested values carry the 2-space indent main() uses.
		if !strings.Contains(string(data), "\n  ") {
			t.Fatalf("CLI output must be pretty-printed (2-space indent): %s", data)
		}
	})
	t.Run("bounded-failure-message", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		cfg := writeResearchCLICfg(t, t.TempDir(), researchEnabledBlock(srv.URL))
		report, err := runResearch(context.Background(), cfg, []string{"search", "q"})
		if err == nil {
			t.Fatal("dead backend must fail")
		}
		// The recorded failure message is capped by boundedError (300 chars
		// + ellipsis); the error main() log.Fatals adds the class prefix and
		// the router's one-line wrapper (repo convention: <= 340 chars).
		if report == nil || len(report.Failures) != 1 || len(report.Failures[0].Message) > 303 {
			t.Fatalf("failure message must stay bounded: %+v", report)
		}
		if len(err.Error()) > 340 {
			t.Fatalf("CLI error must stay bounded: %d chars: %v", len(err.Error()), err)
		}
	})
	t.Run("fetch-body-cap", func(t *testing.T) {
		page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, strings.Repeat("x", 2*1024))
		}))
		defer page.Close()
		cfg := writeResearchCLICfg(t, t.TempDir(),
			researchEnabledBlock("http://127.0.0.1:8080", "  fetch_max_bytes: 1024"))
		cfg.WebResearch.HTTPExceptions = []string{page.Listener.Addr().String()}
		report, err := runResearch(context.Background(), cfg, []string{"fetch", page.URL})
		if err != nil {
			t.Fatalf("capped fetch must succeed: %v", err)
		}
		if report == nil || len(report.Docs) != 1 {
			t.Fatalf("expected exactly one document: %+v", report)
		}
		doc := report.Docs[0]
		if !doc.Truncated || doc.Bytes != 1024 || len(doc.Text) != 1024 {
			t.Fatalf("body must truncate at fetch_max_bytes: bytes=%d truncated=%v text_len=%d", doc.Bytes, doc.Truncated, len(doc.Text))
		}
	})
	t.Run("results-clamped", func(t *testing.T) {
		hits := make([]string, 100)
		for i := range hits {
			hits[i] = fmt.Sprintf(`{"url":"https://h%d.example","title":"t%d","content":"c"}`, i, i)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[`+strings.Join(hits, ",")+`]}`)
		}))
		defer srv.Close()
		cfg := writeResearchCLICfg(t, t.TempDir(),
			researchEnabledBlock(srv.URL, "  max_results: 5"))
		report, err := runResearch(context.Background(), cfg, []string{"search", "q"})
		if err != nil {
			t.Fatalf("clamped search must succeed: %v", err)
		}
		if report == nil || len(report.Results) != 5 {
			t.Fatalf("results must clamp to max_results=5: got %d", len(report.Results))
		}
	})
}
