// Package live holds OPTIONAL operator-driven smoke tests for the native
// web research stack (issue #67). They are skipped unless the operator
// explicitly enables them and points them at a configured instance — the
// standard CI gates (test.yml) never reach the network through this package.
//
// Enabling (all off by default):
//
//	AUTOPILOT_LIVE_WEBRESEARCH=1        master switch for the package
//	AUTOPILOT_LIVE_SEARXNG_URL=http://searxng:8080        (+ _KEY optional)
//	AUTOPILOT_LIVE_4GET_URL=https://4get.ca               (+ _PASS optional)
//	AUTOPILOT_LIVE_CAMOFOX_URL=http://camofox:9377        (+ _KEY optional)
//
// Each backend subtest runs one bounded search and one bounded fetch through
// the REAL load path (ReadConfig → NewResearchRouter) and asserts only the
// report contract (bounded, classified, no raw provider internals) — never
// the quality of the live instance's answers.
package live

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

const baseYAML = `repo: owner/repo
state_dir: %s
check_commands: ["true"]
models:
  investigate: {provider: ollama, id: reviewer, thinking: low}
  plan: {provider: ollama, id: planner, thinking: medium}
  implement: {provider: ollama, id: coder, thinking: "off"}
  review: {provider: ollama, id: reviewer, thinking: low}
  chat: {provider: ollama, id: reviewer, thinking: low}
allowed_models: [planner, coder, reviewer]
telegram_chat_id: 123
web_research:
  enabled: true
  allowed_roles: [investigate]
  timeout_seconds: 30
  search:
    backend: %s
    backend_url: %s
%s`

// loadConfig writes a live web_research config through the real ReadConfig
// path (validation + env expansion included).
func loadConfig(t *testing.T, backend, backendURL, apiKeyLine string) autopilot.Config {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf(baseYAML, filepath.Join(dir, "work"), backend, backendURL, apiKeyLine)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(path)
	if err != nil {
		t.Fatalf("live config must load: %v", err)
	}
	return cfg
}

// smokeBackend runs one bounded search + fetch against a configured backend.
func smokeBackend(t *testing.T, backend, backendURL, apiKeyLine string) {
	t.Helper()
	cfg := loadConfig(t, backend, backendURL, apiKeyLine)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	report, err := autopilot.ResearchSearch(ctx, cfg, "golang errgroup")
	if err != nil {
		t.Fatalf("live %s search failed: %v (failures: %+v)", backend, err, report.Failures)
	}
	if report.Provider != backend {
		t.Fatalf("live %s search must be produced by the configured backend, got %q", backend, report.Provider)
	}
	if len(report.Results) == 0 {
		t.Fatalf("live %s search returned no results — check the instance", backend)
	}
	for _, hit := range report.Results {
		if hit.URL == "" {
			t.Fatalf("live %s search hit without URL leaked through: %+v", backend, hit)
		}
	}

	fetch, err := autopilot.ResearchFetch(ctx, cfg, "https://example.com/")
	if err != nil {
		t.Fatalf("live %s fetch failed: %v (failures: %+v)", backend, err, fetch.Failures)
	}
	if len(fetch.Docs) != 1 || fetch.Docs[0].Text == "" {
		t.Fatalf("live %s fetch must return one bounded document: %+v", backend, fetch.Docs)
	}
}

func TestLiveWebResearch(t *testing.T) {
	if os.Getenv("AUTOPILOT_LIVE_WEBRESEARCH") != "1" {
		t.Skip("live web research smoke disabled (set AUTOPILOT_LIVE_WEBRESEARCH=1 plus a backend URL to run)")
	}

	if url := os.Getenv("AUTOPILOT_LIVE_SEARXNG_URL"); url != "" {
		key := ""
		if k := os.Getenv("AUTOPILOT_LIVE_SEARXNG_KEY"); k != "" {
			key = "    api_key: " + k
		}
		t.Run("searxng", func(t *testing.T) { smokeBackend(t, "searxng", url, key) })
	}
	if url := os.Getenv("AUTOPILOT_LIVE_4GET_URL"); url != "" {
		pass := ""
		if k := os.Getenv("AUTOPILOT_LIVE_4GET_PASS"); k != "" {
			pass = "    api_key: " + k
		}
		t.Run("4get", func(t *testing.T) { smokeBackend(t, "4get", url, pass) })
	}
	if url := os.Getenv("AUTOPILOT_LIVE_CAMOFOX_URL"); url != "" {
		key := ""
		if k := os.Getenv("AUTOPILOT_LIVE_CAMOFOX_KEY"); k != "" {
			key = "    api_key: " + k
		}
		t.Run("camofox", func(t *testing.T) { smokeBackend(t, "camofox", url, key) })
	}
}
