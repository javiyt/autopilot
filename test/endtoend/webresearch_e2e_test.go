// Native web research end-to-end coverage (issue #67).
//
// The fixtures in this file drive the REAL seams the operator touches:
//
//   - the built pi-autopilot binary (`research search` / `research fetch`,
//     exit codes and bounded JSON report on stdout),
//   - the supervisor-managed Pi session lifecycle (stub pi/gh binaries,
//     generated pi-webresearch entry, per-session loopback sidecar),
//   - the provider chain (SearXNG primary + JSON API adapter fallback),
//   - the secure fetch envelope (http_exceptions loopback allowlist).
//
// Hermeticity contract (same as e2e_test.go): t.TempDir() roots only, no
// external network — every provider/adapter/endpoint is an httptest
// loopback stub, and the "search outage" is a CLOSED loopback port. The
// optional live smoke tests against a configured SearXNG/Camofox/4get
// instance live in test/live (skipped unless explicitly enabled).
package endtoend

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

// --- Built-binary CLI fixture -------------------------------------------------

var (
	cliBuildOnce sync.Once
	cliBuildErr  error
	cliBinPath   string
)

// researchCLIBinary builds the real pi-autopilot binary once per test binary
// (the CLI exercises the real main(): config load, gate, dispatch, exit
// codes — nothing stubbed). Offline: `go build` only reads the module cache.
func researchCLIBinary(t *testing.T) string {
	t.Helper()
	cliBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "e2e-webresearch-cli")
		if err != nil {
			cliBuildErr = err
			return
		}
		cliBinPath = filepath.Join(dir, "pi-autopilot")
		repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			cliBuildErr = err
			return
		}
		cmd := exec.Command("go", "build", "-o", cliBinPath, "./cmd/pi-autopilot")
		cmd.Dir = repoRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			cliBuildErr = fmt.Errorf("go build pi-autopilot: %w\n%s", err, out)
		}
	})
	if cliBuildErr != nil {
		t.Fatal(cliBuildErr)
	}
	return cliBinPath
}

// runResearchCLI executes `<binary> research -config <cfg> <args...>` and
// returns stdout, stderr and the exit code.
func runResearchCLI(t *testing.T, bin, cfgPath string, args ...string) (string, string, int) {
	t.Helper()
	full := append([]string{"research", "-config", cfgPath}, args...)
	cmd := exec.Command(bin, full...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("running pi-autopilot research: %v", err)
		}
		code = exitErr.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

// webResearchCLIBaseYAML is a minimal valid supervisor config (same shape as
// cmd/pi-autopilot's researchCLIBaseYAML) without the web_research block.
const webResearchCLIBaseYAML = `repo: owner/repo
state_dir: %s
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

// writeWebResearchCLIConfig writes a config for the CLI fixtures and returns
// its path. wrBlock is the web_research YAML block (may be empty).
func writeWebResearchCLIConfig(t *testing.T, wrBlock string) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf(webResearchCLIBaseYAML, filepath.Join(dir, "work")) + wrBlock
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// searxngStub answers the documented SearXNG JSON contract.
func searxngStub(hits string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"results":%s}`, hits)
	}))
}

// txtServer serves one known plain-text document at /known.txt.
func txtServer(payload string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/known.txt" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, payload)
	}))
}

// loopbackException renders the http_exceptions YAML line for an httptest
// server URL (plain http is only allowed for explicitly allowlisted hosts).
func loopbackException(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	hostPort := host + ":" + port
	// The allowlist matches the URL's Host, which carries the port for
	// non-default-port endpoints — the exception entry must include it.
	return "  http_exceptions: [\"" + hostPort + "\"]\n"
}

// cliResearchReport decodes the bounded JSON report main() prints.
func cliResearchReport(t *testing.T, stdout string) map[string]any {
	t.Helper()
	var report map[string]any
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("CLI must print the bounded JSON report: %v\nstdout: %s", err, stdout)
	}
	return report
}

// TestE2EWebResearchBinaryCLI: the real binary's `research` entrypoint —
// search returns the bounded report of the configured backend, fetch returns
// the document under the security envelope (http_exceptions loopback), and
// malformed usage exits 2.
func TestE2EWebResearchBinaryCLI(t *testing.T) {
	bin := researchCLIBinary(t)
	searxng := searxngStub(`[{"url":"https://a.example/doc","title":"A","content":"snippet"}]`)
	defer searxng.Close()
	txt := txtServer("known payload 67")
	defer txt.Close()

	cfg := writeWebResearchCLIConfig(t, strings.Join([]string{
		"web_research:",
		"  enabled: true",
		"  allowed_roles: [investigate]",
		"  search:",
		"    backend: searxng",
		"    backend_url: " + searxng.URL,
	}, "\n")+"\n"+loopbackException(t, txt))

	// Search: exit 0, bounded report with the winning provider.
	stdout, searchErr, code := runResearchCLI(t, bin, cfg, "search", "pi autopilot")
	_ = searchErr
	if code != 0 {
		t.Fatalf("research search must succeed (exit 0), got %d", code)
	}
	report := cliResearchReport(t, stdout)
	if report["action"] != "search" || report["provider"] != "searxng" {
		t.Fatalf("report must carry action/provider: %s", stdout)
	}

	// Fetch: exit 0, the known TXT document body under the envelope.
	stdout, fetchErr, code := runResearchCLI(t, bin, cfg, "fetch", txt.URL+"/known.txt")
	if code != 0 {
		yamlBody, _ := os.ReadFile(cfg)
		t.Fatalf("research fetch must succeed (exit 0), got %d; stderr: %s\nconfig:\n%s", code, fetchErr, yamlBody)
	}
	report = cliResearchReport(t, stdout)
	docs, _ := report["docs"].([]any)
	if len(docs) != 1 {
		t.Fatalf("report must carry exactly one document: %s", stdout)
	}
	doc := docs[0].(map[string]any)
	if doc["text"] != "known payload 67" || doc["status"] != float64(200) {
		t.Fatalf("document must carry the known TXT payload: %v", doc)
	}

	// Malformed usage: exit 2.
	_, _, code = runResearchCLI(t, bin, cfg)
	if code != 2 {
		t.Fatalf("malformed research usage must exit 2, got %d", code)
	}
}

// TestE2EWebResearchFetchSurvivesSearchOutage (issue #67, AC-1): the
// end-to-end outage scenario — the configured search backend is DOWN while a
// known TXT document is fetchable. The search fails closed with the bounded
// search-unavailable class; the fetch of the known document still succeeds
// through the secure fetcher (search-backend health never gates fetch).
func TestE2EWebResearchFetchSurvivesSearchOutage(t *testing.T) {
	bin := researchCLIBinary(t)
	// Dead search backend: a closed loopback port (connection refused).
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	txt := txtServer("outage survivor payload")
	defer txt.Close()

	cfg := writeWebResearchCLIConfig(t, strings.Join([]string{
		"web_research:",
		"  enabled: true",
		"  allowed_roles: [investigate]",
		"  search:",
		"    backend: searxng",
		"    backend_url: " + deadURL,
	}, "\n")+"\n"+loopbackException(t, txt))

	// Search: fails closed with the bounded failure class.
	_, stderr, code := runResearchCLI(t, bin, cfg, "search", "any query")
	if code == 0 {
		t.Fatal("research search against a dead backend must fail")
	}
	if !strings.Contains(stderr, "search-unavailable") {
		t.Fatalf("search failure must carry the bounded search-unavailable class: %s", stderr)
	}

	// Fetch: still succeeds — the known TXT is retrieved despite the search
	// outage (issue #67 AC-1).
	stdout, fetchErr, code := runResearchCLI(t, bin, cfg, "fetch", txt.URL+"/known.txt")
	if code != 0 {
		t.Fatalf("fetch must succeed while search is down (exit 0), got %d; stderr: %s", code, fetchErr)
	}
	report := cliResearchReport(t, stdout)
	docs, _ := report["docs"].([]any)
	if len(docs) != 1 {
		t.Fatalf("report must carry the fetched document: %s", stdout)
	}
	doc := docs[0].(map[string]any)
	if doc["text"] != "outage survivor payload" {
		t.Fatalf("document must carry the known TXT payload: %v", doc)
	}
}

// TestE2EWebResearchFallbackAdapterChain: the explicit fallback policy
// (issue #54) end to end through the real binary — the primary SearXNG
// backend answers 500 (search-unavailable), the operator-declared JSON API
// adapter joins the chain and wins, and the report records the ordered,
// content-free attempt metadata.
func TestE2EWebResearchFallbackAdapterChain(t *testing.T) {
	bin := researchCLIBinary(t)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "backend down", http.StatusInternalServerError)
	}))
	defer broken.Close()
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("q") != "vendor contract" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"url":"https://adapter.example/doc","title":"Adapter hit"}]}`)
	}))
	defer adapter.Close()

	cfg := writeWebResearchCLIConfig(t, strings.Join([]string{
		"web_research:",
		"  enabled: true",
		"  allowed_roles: [investigate]",
		"  fallback: [search-unavailable]",
		"  search:",
		"    backend: searxng",
		"    backend_url: " + broken.URL,
		"  adapters:",
		"    - name: internal-api",
		"      base_url: " + adapter.URL,
		"      capabilities: [search]",
		"      search:",
		"        path: /search",
		"        query: {q: \"{query}\"}",
		"        results_path: results",
		"        fields: {url: url, title: title}",
	}, "\n")+"\n")

	stdout, _, code := runResearchCLI(t, bin, cfg, "search", "vendor contract")
	if code != 0 {
		t.Fatalf("fallback search must succeed (exit 0), got %d", code)
	}
	report := cliResearchReport(t, stdout)
	if report["provider"] != "internal-api" {
		t.Fatalf("the adapter must win the fallback chain: %s", stdout)
	}
	attempts, _ := report["attempts"].([]any)
	if len(attempts) != 2 {
		t.Fatalf("chain must record one attempt per provider consulted: %s", stdout)
	}
	first := attempts[0].(map[string]any)
	second := attempts[1].(map[string]any)
	if first["provider"] != "searxng" || first["class"] != "search-unavailable" {
		t.Fatalf("first attempt must be the failed primary: %v", first)
	}
	if second["provider"] != "internal-api" || second["class"] != "ok" {
		t.Fatalf("second attempt must be the winning adapter: %v", second)
	}
	results, _ := report["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("report must carry the adapter hit: %s", stdout)
	}
}

// TestE2EWebResearchDisabledCLI: the default-off contract through the real
// binary — a config without the block (enabled: false) refuses the research
// commands with the bounded disabled message (exit 1).
func TestE2EWebResearchDisabledCLI(t *testing.T) {
	bin := researchCLIBinary(t)
	cfg := writeWebResearchCLIConfig(t, "web_research:\n  enabled: false\n")
	_, stderr, code := runResearchCLI(t, bin, cfg, "search", "any query")
	if code != 1 {
		t.Fatalf("disabled research must exit 1, got %d", code)
	}
	if !strings.Contains(stderr, "web_research is disabled") {
		t.Fatalf("disabled gate must print the bounded message: %s", stderr)
	}
}

// --- Supervisor-driven evidence fixture ----------------------------------------

// TestE2EWebResearchSidecarEvidence: the research-capable session's tool call
// actually traverses the real path — the stub pi POSTs to the per-session
// loopback sidecar (the same endpoint the generated entry calls), the sidecar
// routes the search through the real router/provider chain, and the bounded
// source record lands in the immutable per-attempt evidence artifact.
func TestE2EWebResearchSidecarEvidence(t *testing.T) {
	env := installStubs(t)
	recordDir := t.TempDir()
	t.Setenv("PI_STUB_RECORD_DIR", recordDir)
	t.Setenv("PI_STUB_RESEARCH", "1")
	makeBareOrigin(t)
	root := t.TempDir()

	searxng := searxngStub(`[{"url":"https://vendor.example/docs","title":"Vendor docs","content":"c"}]`)
	defer searxng.Close()

	cfg := baseCfg(root, projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil))
	cfg.WebResearch = autopilot.WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"plan"},
		Search:       autopilot.WebResearchSearch{Backend: "searxng", BackendURL: searxng.URL},
	}
	seedState(t, filepath.Join(root, "alpha"), 1, "plan", "fixture/repo-a")
	startSupervisor(t, cfg)
	env.releaseAll(t)
	waitUntil(t, "project settles blocked on review", func() bool {
		st := readState(t, filepath.Join(root, "alpha"))
		return st.Phase == "blocked" && st.BlockedPhase == "review"
	})

	// The research-capable session reached the sidecar and got a 200 report.
	data, err := os.ReadFile(filepath.Join(recordDir, "research.log"))
	if err != nil {
		t.Fatalf("research playback log must exist (sidecar must be reachable): %v", err)
	}
	if !strings.Contains(string(data), "sidecar_status=200") {
		t.Fatalf("sidecar must answer the search with 200: %s", data)
	}

	// The bounded evidence artifact persisted under the attempt tree.
	attemptsDir := filepath.Join(root, "alpha", "artifacts", "1", "attempts", "plan")
	entries, err := os.ReadDir(attemptsDir)
	if err != nil {
		t.Fatalf("plan attempt artifacts must exist: %v", err)
	}
	var evidence string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".research.json") {
			body, err := os.ReadFile(filepath.Join(attemptsDir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			evidence += string(body)
		}
	}
	if evidence == "" {
		t.Fatalf("no research evidence artifact found under %s", attemptsDir)
	}
	if !strings.Contains(evidence, "e2e sidecar probe") || !strings.Contains(evidence, "searxng") {
		t.Fatalf("evidence must record the query and producing provider: %s", evidence)
	}
}

// TestE2EWebResearchDisabledSessions: the disabled/legacy contract — without
// the web_research block the supervisor generates NO pi-webresearch entry or
// manifest, no session carries the web_research tool or the sidecar env, and
// the default-off argv contract of TestE2EWebResearch's sibling roles holds.
func TestE2EWebResearchDisabledSessions(t *testing.T) {
	env := installStubs(t)
	recordDir := t.TempDir()
	t.Setenv("PI_STUB_RECORD_DIR", recordDir)
	makeBareOrigin(t)
	root := t.TempDir()
	cfg := baseCfg(root, projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil))
	// No cfg.WebResearch: default off.
	seedState(t, filepath.Join(root, "alpha"), 1, "plan", "fixture/repo-a")
	startSupervisor(t, cfg)
	env.releaseAll(t)
	waitUntil(t, "project settles blocked on review", func() bool {
		st := readState(t, filepath.Join(root, "alpha"))
		return st.Phase == "blocked" && st.BlockedPhase == "review"
	})

	agentDir := filepath.Join(root, "pi", "agent")
	if _, err := os.Stat(filepath.Join(agentDir, "extensions", "pi-webresearch")); !os.IsNotExist(err) {
		t.Fatalf("disabled web research must not generate the pi-webresearch entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agentDir, "webresearch.json")); !os.IsNotExist(err) {
		t.Fatalf("disabled web research must not generate the manifest: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(recordDir, "sessions.log"))
	if err != nil {
		t.Fatalf("sessions log must exist: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if tools := sessionField(line, "tools="); tools != "" && strings.Contains(tools, "web_research") {
			t.Fatalf("no session may carry web_research while disabled: %s", line)
		}
		if sessionField(line, "research_url=") == "1" || sessionField(line, "research_token=") == "1" {
			t.Fatalf("no session may carry the sidecar env while disabled: %s", line)
		}
	}
}
