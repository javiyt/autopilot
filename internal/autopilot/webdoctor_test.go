package autopilot

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Issue #62 — web provider diagnostics for the doctor.
//
// Mock tests cover healthy/degraded/unavailable providers (httptest
// stand-ins for searxng/4get/camofox), no secrets in the output, the
// 401-vs-network-vs-config distinction, and the status/exit semantics
// (unavailable drives a doctor failure, degraded a WARNING). DoctorBrief
// remains PATH-only and offline (existing DoctorBrief tests, extended).

// webDoctorTestKey is a DELIBERATELY distinctive literal key: every test
// asserts it never appears in any rendered output (redaction, AC-3).
const webDoctorTestKey = "super-secret-key-doctor"

// webDoctorTestCfg builds an enabled web_research config rooted in a
// temp state dir (so the registration check is self-contained).
func webDoctorTestCfg(t *testing.T, backend, backendURL string) Config {
	t.Helper()
	return Config{
		StateDir: t.TempDir(),
		WebResearch: WebResearch{
			Enabled:      true,
			AllowedRoles: []string{"investigate"},
			Search: WebResearchSearch{
				Backend:    backend,
				BackendURL: backendURL,
				APIKey:     webDoctorTestKey,
			},
		},
	}
}

// installWebResearchEntry writes the supervisor-generated entry tree +
// manifest exactly as SyncWebResearchEntry would, so the registration
// check reports healthy (tamper tests mutate the content afterwards).
func installWebResearchEntry(t *testing.T, cfg Config) {
	t.Helper()
	manifestPath, entryDir := webResearchPaths(cfg)
	if err := os.MkdirAll(filepath.Join(entryDir, ".."), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(entryDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entryDir, "index.js"), webResearchEntryJS, 0600); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(webResearchManifest{
		Source: webResearchBuiltinSource,
		SHA256: webResearchEntryHash(),
		Entry:  entryDir,
	})
	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// closedPort returns a 127.0.0.1 URL whose port is guaranteed closed
// (an httptest-style "unavailable" endpoint: nothing to reach).
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

// assertNoSecret asserts no rendered line carries the literal key value.
func assertNoSecret(t *testing.T, out string) {
	t.Helper()
	if strings.Contains(out, webDoctorTestKey) {
		t.Fatalf("secret leaked into web doctor output:\n%s", out)
	}
}

// findCheck returns one check by component (missing -> fail).
func findCheck(t *testing.T, r *WebDoctorReport, component string) WebDoctorCheck {
	t.Helper()
	for _, c := range r.Checks {
		if c.Component == component {
			return c
		}
	}
	t.Fatalf("no %q check in report %+v", component, r)
	return WebDoctorCheck{}
}

// TestWebDoctorDisabled proves a default-off feature produces no probes and
// no lines: report disabled, healthy (nothing to check), nil lines.
func TestWebDoctorDisabled(t *testing.T) {
	report, err := WebDoctor(context.Background(), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Enabled {
		t.Fatalf("disabled feature must not report enabled: %+v", report)
	}
	if report.Status != WebDoctorHealthy || len(report.Checks) != 0 {
		t.Fatalf("disabled report must be healthy with no checks: %+v", report)
	}
	if lines := webDoctorLines(report); lines != nil {
		t.Fatalf("disabled feature renders no doctor lines: %v", lines)
	}
}

// TestWebDoctorSearxngHealthy proves a healthy provider: probe search
// succeeds (connectivity + auth + JSON schema all verified by the
// provider), registration verified, overall healthy, key source printed
// but never the key value.
func TestWebDoctorSearxngHealthy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/search") {
			http.NotFound(w, r)
			return
		}
		// A configured key arrives as the Bearer header (contract).
		if got := r.Header.Get("Authorization"); got != "Bearer "+webDoctorTestKey {
			t.Errorf("authorization header = %q, want bearer key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{"url": "https://example.com", "title": "t", "content": "c", "score": 1}},
		})
	}))
	defer srv.Close()

	cfg := webDoctorTestCfg(t, "searxng", srv.URL)
	installWebResearchEntry(t, cfg)

	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != WebDoctorHealthy {
		t.Fatalf("overall = %s, want healthy: %+v", report.Status, report)
	}
	search := findCheck(t, report, "search")
	if search.Status != WebDoctorHealthy {
		t.Fatalf("search = %+v, want healthy", search)
	}
	if search.LatencyMS < 0 {
		t.Fatalf("search latency = %d, want >= 0", search.LatencyMS)
	}
	if reg := findCheck(t, report, "registration"); reg.Status != WebDoctorHealthy {
		t.Fatalf("registration = %+v, want healthy", reg)
	}
	if fetch := findCheck(t, report, "fetch"); fetch.Status != WebDoctorHealthy {
		t.Fatalf("fetch = %+v, want healthy", fetch)
	}
	out := strings.Join(webDoctorLines(report), "\n")
	if !strings.Contains(out, "web doctor: healthy (backend: searxng)") {
		t.Fatalf("missing healthy summary line:\n%s", out)
	}
	assertNoSecret(t, out)
}

// TestWebDoctorSearxngAuth401 proves the 401 distinction: the provider
// ANSWERED and rejected the credential -> degraded (not unavailable),
// detail carries the HTTP status, remediation names the api_key field and
// the key SOURCE (never the value), overall degraded.
func TestWebDoctorSearxngAuth401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()

	cfg := webDoctorTestCfg(t, "searxng", srv.URL)
	installWebResearchEntry(t, cfg)

	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	search := findCheck(t, report, "search")
	if search.Status != WebDoctorDegraded {
		t.Fatalf("search = %+v, want degraded (401 is auth, not network)", search)
	}
	if report.Status != WebDoctorDegraded {
		t.Fatalf("overall = %s, want degraded", report.Status)
	}
	if !strings.Contains(search.Detail, "401") {
		t.Fatalf("detail must carry the HTTP status: %q", search.Detail)
	}
	if !strings.Contains(search.Remediation, "web_research.search.api_key") {
		t.Fatalf("remediation must name the config field: %q", search.Remediation)
	}
	out := strings.Join(webDoctorLines(report), "\n")
	if !strings.Contains(out, "WARNING: web search: degraded") {
		t.Fatalf("degraded search must render a WARNING line:\n%s", out)
	}
	assertNoSecret(t, out)
}

// TestWebDoctorUnavailable proves a network failure (closed port) maps to
// unavailable with a network remediation — distinct from auth (degraded).
func TestWebDoctorUnavailable(t *testing.T) {
	cfg := webDoctorTestCfg(t, "searxng", closedPort(t))
	installWebResearchEntry(t, cfg)

	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	search := findCheck(t, report, "search")
	if search.Status != WebDoctorUnavailable {
		t.Fatalf("search = %+v, want unavailable (network failure)", search)
	}
	if report.Status != WebDoctorUnavailable {
		t.Fatalf("overall = %s, want unavailable", report.Status)
	}
	if !strings.Contains(search.Detail, "unreachable") {
		t.Fatalf("detail must say unreachable: %q", search.Detail)
	}
	if !strings.Contains(strings.ToLower(search.Remediation), "network") {
		t.Fatalf("remediation must point at the network: %q", search.Remediation)
	}
	assertNoSecret(t, strings.Join(webDoctorLines(report), "\n"))
}

// TestWebDoctor4getHealthyAndSchema proves the 4get contract: the
// documented success marker ("status":"ok") is healthy; a 200 with a wrong
// success marker is a SCHEMA failure -> degraded (reachable, wrong).
func TestWebDoctor4getHealthyAndSchema(t *testing.T) {
	mk := func(status string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": status, "web": []any{}})
		}))
	}

	ok := mk("ok")
	defer ok.Close()
	cfg := webDoctorTestCfg(t, "4get", ok.URL)
	installWebResearchEntry(t, cfg)
	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != WebDoctorHealthy {
		t.Fatalf("4get healthy: overall = %s, want healthy: %+v", report.Status, report)
	}

	bad := mk("error")
	defer bad.Close()
	cfg = webDoctorTestCfg(t, "4get", bad.URL)
	installWebResearchEntry(t, cfg)
	report, err = WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	badSearch := findCheck(t, report, "search")
	if badSearch.Status != WebDoctorDegraded {
		t.Fatalf("4get schema: search = %+v, want degraded", badSearch)
	}
	if !strings.Contains(badSearch.Detail, `"error"`) {
		t.Fatalf("detail must carry the server status marker: %q", badSearch.Detail)
	}
}

// TestWebDoctorCamofoxAuth403 proves the camofox auth distinction (403 is
// the server's missing/rejected-access-key answer) and that the camofox
// FETCH check inherits the control-endpoint outcome instead of probing
// twice.
func TestWebDoctorCamofoxAuth403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"Forbidden"}`, http.StatusForbidden)
	}))
	defer srv.Close()

	cfg := webDoctorTestCfg(t, "camofox", srv.URL)
	installWebResearchEntry(t, cfg)

	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	search := findCheck(t, report, "search")
	if search.Status != WebDoctorDegraded {
		t.Fatalf("camofox search = %+v, want degraded (403 is auth)", search)
	}
	if !strings.Contains(search.Detail, "403") {
		t.Fatalf("detail must carry the HTTP status: %q", search.Detail)
	}
	if !strings.Contains(search.Remediation, "CAMOFOX_ACCESS_KEY") {
		t.Fatalf("remediation must name the env/key: %q", search.Remediation)
	}
	fetch := findCheck(t, report, "fetch")
	if fetch.Status != WebDoctorDegraded || fetch.LatencyMS != 0 {
		t.Fatalf("camofox fetch must inherit the search outcome: %+v", fetch)
	}
	assertNoSecret(t, strings.Join(webDoctorLines(report), "\n"))
}

// TestWebDoctorCamofoxHealthy proves a full happy-path camofox probe:
// open tab -> macro navigate -> links, all verified JSON shapes.
func TestWebDoctorCamofoxHealthy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tabs":
			json.NewEncoder(w).Encode(map[string]any{"tabId": "t1", "url": "", "httpStatus": nil, "navigationOk": true})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/navigate"):
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "tabId": "t1", "url": "https://www.google.com/search", "httpStatus": 200, "navigationOk": true})
		case strings.HasSuffix(r.URL.Path, "/links"):
			json.NewEncoder(w).Encode(map[string]any{"links": []any{}})
		default:
			json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()

	cfg := webDoctorTestCfg(t, "camofox", srv.URL)
	installWebResearchEntry(t, cfg)

	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != WebDoctorHealthy {
		t.Fatalf("camofox healthy: overall = %s: %+v", report.Status, report)
	}
	if search := findCheck(t, report, "search"); search.Status != WebDoctorHealthy || search.LatencyMS < 0 {
		t.Fatalf("search = %+v, want healthy", search)
	}
}

// TestWebDoctorConfigFailure proves a local configuration failure (invalid
// backend_url -> provider build error) is degraded with a config remediation
// — never "unavailable" (nothing to reach) and no network I/O.
func TestWebDoctorConfigFailure(t *testing.T) {
	cfg := webDoctorTestCfg(t, "searxng", "not-a-url")
	installWebResearchEntry(t, cfg)

	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	search := findCheck(t, report, "search")
	if search.Status != WebDoctorDegraded {
		t.Fatalf("search = %+v, want degraded (config failure)", search)
	}
	if !strings.HasPrefix(search.Detail, "config:") {
		t.Fatalf("detail must be marked as a config failure: %q", search.Detail)
	}
	if !strings.Contains(search.Remediation, "backend_url") {
		t.Fatalf("remediation must name backend_url: %q", search.Remediation)
	}
}

// TestWebDoctorRegistrationTampered proves an unregistered/tampered Pi
// entry is degraded (not healthy) with the setup remediation, and drives
// the overall status even when the provider probe is healthy.
func TestWebDoctorRegistrationTampered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
	}))
	defer srv.Close()

	cfg := webDoctorTestCfg(t, "searxng", srv.URL)
	installWebResearchEntry(t, cfg)
	// Tamper the entry content after the manifest was pinned.
	manifestPath, entryDir := webResearchPaths(cfg)
	_ = manifestPath
	if err := os.WriteFile(filepath.Join(entryDir, "index.js"), []byte("tampered\n"), 0600); err != nil {
		t.Fatal(err)
	}

	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	reg := findCheck(t, report, "registration")
	if reg.Status != WebDoctorDegraded {
		t.Fatalf("registration = %+v, want degraded (tampered)", reg)
	}
	if !strings.Contains(reg.Remediation, "setup") {
		t.Fatalf("remediation must point at setup: %q", reg.Remediation)
	}
	if report.Status != WebDoctorDegraded {
		t.Fatalf("overall = %s, want degraded (worst check)", report.Status)
	}
}

// TestWebDoctorLinesRedacted proves the rendered lines carry the key
// SOURCE (not the value) for an auth failure with a literal YAML key.
func TestWebDoctorLinesRedacted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer srv.Close()

	cfg := webDoctorTestCfg(t, "searxng", srv.URL)
	installWebResearchEntry(t, cfg)
	report, err := WebDoctor(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	out := strings.Join(webDoctorLines(report), "\n")
	if !strings.Contains(out, "key source: literal in YAML") {
		t.Fatalf("lines must carry the key source:\n%s", out)
	}
	assertNoSecret(t, out)
	// The summary line always leads the section.
	if !strings.HasPrefix(out, "web doctor: ") {
		t.Fatalf("section must start with the summary line:\n%s", out)
	}
}
