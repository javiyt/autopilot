package main

import (
	"encoding/json"
	"fmt"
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
