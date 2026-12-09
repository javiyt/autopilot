package autopilot

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// helperConfigBase returns a valid minimal config YAML body that passes
// ReadConfig validation (state_dir, models, allowed_models, telegram_chat_id).
func helperConfigBase(stateDir string) string {
	return `state_dir: ` + stateDir + `
models:
  investigate:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
  plan:
    provider: ollama
    id: qwen2.5:7b
    thinking: medium
  implement:
    provider: ollama
    id: qwen2.5:7b
    thinking: "off"
  review:
    provider: ollama
    id: qwen2.5:1.5b
    thinking: low
  chat:
    provider: ollama
    id: qwen2.5:7b
    thinking: low
allowed_models:
  - qwen2.5:7b
  - qwen2.5:1.5b
telegram_chat_id: 12345
`
}

// TestReadConfigLegacyUnchanged verifies that a legacy config (no projects)
// loads with the same effective config as before the multi-project change.
func TestReadConfigLegacyUnchanged(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `repo: owner/repo
milestone: "v1.0"
label: agent-ready
poll_seconds: 30
auto_merge: true
check_commands:
  - make check
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repo != "owner/repo" {
		t.Errorf("Repo = %q, want owner/repo", cfg.Repo)
	}
	if cfg.Milestone != "v1.0" {
		t.Errorf("Milestone = %q, want v1.0", cfg.Milestone)
	}
	if cfg.AutoMerge != true {
		t.Errorf("AutoMerge = %v, want true", cfg.AutoMerge)
	}
	if cfg.PollSeconds != 30 {
		t.Errorf("PollSeconds = %d, want 30", cfg.PollSeconds)
	}
	if len(cfg.Projects) != 0 {
		t.Errorf("Projects = %v, want empty", cfg.Projects)
	}
	if cfg.SchemaVersion != 0 {
		t.Errorf("SchemaVersion = %d, want 0 (unset)", cfg.SchemaVersion)
	}
	if !filepath.IsAbs(cfg.StateDir) {
		t.Errorf("StateDir = %q, want absolute", cfg.StateDir)
	}
}

// TestLegacyManualConfigLoads verifies that the shipped config.manual.yaml
// parses without KnownFields regression (no unknown top-level keys).
// It uses a raw strict YAML decode rather than ReadConfig because the file
// is a macOS example (omlx without base_url) and the platform guard
// correctly rejects it on non-macOS hosts — that is not a KnownFields issue.
func TestLegacyManualConfigLoads(t *testing.T) {
	manualPath := filepath.Join("..", "..", "config.manual.yaml")
	if _, err := os.Stat(manualPath); err != nil {
		t.Skipf("config.manual.yaml not found at %s", manualPath)
	}
	data, err := os.ReadFile(manualPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		t.Errorf("config.manual.yaml failed strict YAML parse: %v", err)
	}
}

// TestImplicitDefaultProject verifies that legacy config → implicitDefault()
// preserves repo/state_dir/auto_merge exactly.
func TestImplicitDefaultProject(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `repo: owner/repo
auto_merge: false
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := cfg.implicitDefault()
	if err != nil {
		t.Fatal(err)
	}
	if eff.Repo != cfg.Repo {
		t.Errorf("Repo changed: %q -> %q", cfg.Repo, eff.Repo)
	}
	if eff.StateDir != cfg.StateDir {
		t.Errorf("StateDir changed: %q -> %q", cfg.StateDir, eff.StateDir)
	}
	if eff.AutoMerge != cfg.AutoMerge {
		t.Errorf("AutoMerge changed: %v -> %v", cfg.AutoMerge, eff.AutoMerge)
	}
	if len(eff.Projects) != 0 {
		t.Errorf("Projects should be empty in legacy mode, got %v", eff.Projects)
	}
}

// TestMultiProjectIndependent verifies that two projects can be configured
// independently and each SelectProject yields its own values.
func TestMultiProjectIndependent(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    milestone: "v1.0"
    label: agent-ready
    priority: 1
    enabled: true
    state_dir: ./state-alpha
    check_commands:
      - make check-alpha
    auto_merge: true
    models:
      plan:
        provider: ollama
        id: qwen2.5:14b
        thinking: high
  - id: beta
    repo: owner/beta
    milestone: "v2.0"
    priority: 0
    enabled: true
    state_dir: ./state-beta
    check_commands:
      - make check-beta
    auto_merge: false
` + helperConfigBase("./state-global")
	// Add qwen2.5:14b to allowed_models
	content = strings.Replace(content, "  - qwen2.5:1.5b\n", "  - qwen2.5:1.5b\n  - qwen2.5:14b\n", 1)
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repo != "" {
		t.Errorf("multi mode: top-level repo must be empty, got %q", cfg.Repo)
	}
	if len(cfg.Projects) != 2 {
		t.Fatalf("Projects = %d, want 2", len(cfg.Projects))
	}

	// Select alpha
	effAlpha, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if effAlpha.Repo != "owner/alpha" {
		t.Errorf("alpha Repo = %q, want owner/alpha", effAlpha.Repo)
	}
	if effAlpha.Milestone != "v1.0" {
		t.Errorf("alpha Milestone = %q, want v1.0", effAlpha.Milestone)
	}
	if effAlpha.Label != "agent-ready" {
		t.Errorf("alpha Label = %q, want agent-ready", effAlpha.Label)
	}
	if effAlpha.AutoMerge != true {
		t.Errorf("alpha AutoMerge = %v, want true", effAlpha.AutoMerge)
	}
	if effAlpha.SelectedProjectID != "alpha" {
		t.Errorf("alpha SelectedProjectID = %q, want alpha", effAlpha.SelectedProjectID)
	}
	if !strings.Contains(effAlpha.StateDir, "state-alpha") {
		t.Errorf("alpha StateDir = %q, want to contain state-alpha", effAlpha.StateDir)
	}
	if effAlpha.Models["plan"].ID != "qwen2.5:14b" {
		t.Errorf("alpha plan model = %q, want qwen2.5:14b", effAlpha.Models["plan"].ID)
	}
	if effAlpha.Models["investigate"].ID != "qwen2.5:7b" {
		t.Errorf("alpha investigate model = %q, want qwen2.5:7b (inherited)", effAlpha.Models["investigate"].ID)
	}
	if len(effAlpha.CheckCommands) != 1 || effAlpha.CheckCommands[0] != "make check-alpha" {
		t.Errorf("alpha CheckCommands = %v, want [make check-alpha]", effAlpha.CheckCommands)
	}

	// Select beta
	effBeta, err := cfg.SelectProject("beta")
	if err != nil {
		t.Fatal(err)
	}
	if effBeta.Repo != "owner/beta" {
		t.Errorf("beta Repo = %q, want owner/beta", effBeta.Repo)
	}
	if effBeta.Milestone != "v2.0" {
		t.Errorf("beta Milestone = %q, want v2.0", effBeta.Milestone)
	}
	if effBeta.AutoMerge != false {
		t.Errorf("beta AutoMerge = %v, want false", effBeta.AutoMerge)
	}
	if effBeta.SelectedProjectID != "beta" {
		t.Errorf("beta SelectedProjectID = %q, want beta", effBeta.SelectedProjectID)
	}
	if !strings.Contains(effBeta.StateDir, "state-beta") {
		t.Errorf("beta StateDir = %q, want to contain state-beta", effBeta.StateDir)
	}
	if effBeta.Models["plan"].ID != "qwen2.5:7b" {
		t.Errorf("beta plan model = %q, want qwen2.5:7b (inherited)", effBeta.Models["plan"].ID)
	}
}

// TestSelectProjectUnknownID verifies that selecting an unknown project ID
// returns an error.
func TestSelectProjectUnknownID(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cfg.SelectProject("nonexistent")
	if err == nil {
		t.Error("SelectProject(nonexistent) should return an error")
	}
	if !strings.Contains(err.Error(), "unknown project") {
		t.Errorf("error should mention unknown project, got: %v", err)
	}
}

// TestSelectProjectAmbiguous verifies that selecting with no ID when multiple
// projects are enabled returns an error listing the valid IDs.
func TestSelectProjectAmbiguous(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
  - id: beta
    repo: owner/beta
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cfg.SelectProject("")
	if err == nil {
		t.Error("SelectProject('') with multiple enabled projects should return an error")
	}
	if !strings.Contains(err.Error(), "multiple enabled projects") {
		t.Errorf("error should mention multiple enabled projects, got: %v", err)
	}
	if !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "beta") {
		t.Errorf("error should list valid project ids, got: %v", err)
	}
}

// TestSelectProjectPaused verifies that a paused project is excluded from
// automatic selection, and explicit selection of a paused project fails.
func TestSelectProjectPaused(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    enabled: true
  - id: beta
    repo: owner/beta
    enabled: false
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// Automatic selection should pick alpha (the only enabled one)
	eff, err := cfg.SelectProject("")
	if err != nil {
		t.Fatal(err)
	}
	if eff.Repo != "owner/alpha" {
		t.Errorf("auto-selected Repo = %q, want owner/alpha", eff.Repo)
	}
	// Explicit selection of paused project should fail
	_, err = cfg.SelectProject("beta")
	if err == nil {
		t.Error("SelectProject(beta) for paused project should return an error")
	}
	if !strings.Contains(err.Error(), "paused") {
		t.Errorf("error should mention paused, got: %v", err)
	}
}

// TestDuplicateProjectID verifies that duplicate project IDs are rejected.
func TestDuplicateProjectID(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
  - id: alpha
    repo: owner/beta
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("duplicate project id should be rejected")
	}
	if !strings.Contains(err.Error(), "duplicate project id") {
		t.Errorf("error should mention duplicate project id, got: %v", err)
	}
}

// TestDuplicateRepoCaseInsensitive verifies that duplicate repos (case-
// insensitive) are rejected.
func TestDuplicateRepoCaseInsensitive(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: Owner/Alpha
  - id: beta
    repo: owner/alpha
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("duplicate repo (case-insensitive) should be rejected")
	}
	if !strings.Contains(err.Error(), "duplicate repository target") {
		t.Errorf("error should mention duplicate repository target, got: %v", err)
	}
}

// TestNestedStateDirs verifies that nested state dirs are rejected.
func TestNestedStateDirs(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    state_dir: ./state
  - id: beta
    repo: owner/beta
    state_dir: ./state/beta
` + helperConfigBase("./state-global")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("nested state dirs should be rejected")
	}
	if !strings.Contains(err.Error(), "work directories must not nest") {
		t.Errorf("error should mention nested directories, got: %v", err)
	}
}

// TestMissingBackend verifies that a project model referencing a missing
// backend is rejected.
func TestMissingBackend(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    models:
      plan:
        backend: nonexistent
        id: qwen2.5:7b
  - id: beta
    repo: owner/beta
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("missing backend reference should be rejected")
	}
	if !strings.Contains(err.Error(), "references missing backend") {
		t.Errorf("error should mention missing backend, got: %v", err)
	}
}

// TestUnsupportedSchemaVersion verifies that an unsupported schema version
// is rejected.
func TestUnsupportedSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 2
repo: owner/repo
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("unsupported schema version should be rejected")
	}
	if !strings.Contains(err.Error(), "unsupported schema version") {
		t.Errorf("error should mention unsupported schema version, got: %v", err)
	}
}

// TestKnownFieldsStillRejects verifies that KnownFields(true) still rejects
// unknown top-level keys.
func TestKnownFieldsStillRejects(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `repo: owner/repo
unknown_key: value
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("unknown key should be rejected by KnownFields(true)")
	}
}

// TestUnsafeStateDirTraversal verifies that state_dir with .. segments is
// rejected.
func TestUnsafeStateDirTraversal(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    state_dir: ../../etc
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("unsafe state_dir with .. should be rejected")
	}
	if !strings.Contains(err.Error(), "unsafe state_dir") {
		t.Errorf("error should mention unsafe state_dir, got: %v", err)
	}
}

// TestMultiProjectRepoConflict verifies that setting both top-level repo
// and projects is rejected.
func TestMultiProjectRepoConflict(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
repo: owner/repo
projects:
  - id: alpha
    repo: owner/alpha
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("top-level repo with projects should be rejected")
	}
	if !strings.Contains(err.Error(), "cannot set both repo and projects") {
		t.Errorf("error should mention repo/projects conflict, got: %v", err)
	}
}

// TestManualModeWithProjects verifies that manual_repo with projects is
// rejected.
func TestManualModeWithProjects(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
manual_repo: owner/manual
projects:
  - id: alpha
    repo: owner/alpha
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("manual_repo with projects should be rejected")
	}
	if !strings.Contains(err.Error(), "manual mode is not supported in multi-project configs") {
		t.Errorf("error should mention manual mode not supported, got: %v", err)
	}
}

// TestBackendResolution verifies that a project model with a backend reference
// resolves provider/base_url from the named backend.
func TestBackendResolution(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
inference:
  backends:
    - name: ollama-local
      provider: ollama
      base_url: http://localhost:11434
projects:
  - id: alpha
    repo: owner/alpha
    models:
      plan:
        backend: ollama-local
        id: qwen2.5:7b
        thinking: high
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	plan := eff.Models["plan"]
	if plan.Provider != "ollama" {
		t.Errorf("plan Provider = %q, want ollama", plan.Provider)
	}
	if plan.BaseURL != "http://localhost:11434" {
		t.Errorf("plan BaseURL = %q, want http://localhost:11434", plan.BaseURL)
	}
	if plan.Backend != "" {
		t.Errorf("plan Backend should be cleared after resolution, got %q", plan.Backend)
	}
	if plan.ID != "qwen2.5:7b" {
		t.Errorf("plan ID = %q, want qwen2.5:7b", plan.ID)
	}
}

// TestBackendMixError verifies that mixing backend with explicit provider
// is rejected.
func TestBackendMixError(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
inference:
  backends:
    - name: ollama-local
      provider: ollama
      base_url: http://localhost:11434
projects:
  - id: alpha
    repo: owner/alpha
    models:
      plan:
        backend: ollama-local
        provider: openai
        id: qwen2.5:7b
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("mixing backend with explicit provider should be rejected")
	}
	if !strings.Contains(err.Error(), "cannot mix backend with explicit provider or base_url") {
		t.Errorf("error should mention backend/provider mix, got: %v", err)
	}
}

// TestResolutionDeterministic verifies that two ReadConfig + SelectProject
// calls on the same file produce identical effective configs.
func TestResolutionDeterministic(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    milestone: "v1.0"
    state_dir: ./state-alpha
` + helperConfigBase("./state-global")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg1, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	eff1, err := cfg1.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	cfg2, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	eff2, err := cfg2.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if eff1.Repo != eff2.Repo {
		t.Errorf("Repo differs: %q vs %q", eff1.Repo, eff2.Repo)
	}
	if eff1.StateDir != eff2.StateDir {
		t.Errorf("StateDir differs: %q vs %q", eff1.StateDir, eff2.StateDir)
	}
	if eff1.Milestone != eff2.Milestone {
		t.Errorf("Milestone differs: %q vs %q", eff1.Milestone, eff2.Milestone)
	}
	for role := range eff1.Models {
		// ModelProfile carries reference fields (candidates, fallback), so
		// compare by deep equality rather than ==.
		if !reflect.DeepEqual(eff1.Models[role], eff2.Models[role]) {
			t.Errorf("Model %s differs: %+v vs %+v", role, eff1.Models[role], eff2.Models[role])
		}
	}
}

// TestDuplicateStateDirViaRelativeAlias verifies that two projects with
// different relative paths that resolve to the same absolute directory
// are rejected.
func TestDuplicateStateDirViaRelativeAlias(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    state_dir: ./state
  - id: beta
    repo: owner/beta
    state_dir: state
` + helperConfigBase("./state-global")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("duplicate state dir via relative alias should be rejected")
	}
	if !strings.Contains(err.Error(), "duplicate work directory") {
		t.Errorf("error should mention duplicate work directory, got: %v", err)
	}
}

// TestDuplicateBackendName verifies that duplicate inference backend names
// are rejected.
func TestDuplicateBackendName(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
inference:
  backends:
    - name: ollama
      provider: ollama
      base_url: http://localhost:11434
    - name: ollama
      provider: ollama
      base_url: http://localhost:11435
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("duplicate backend name should be rejected")
	}
	if !strings.Contains(err.Error(), "duplicate backend") {
		t.Errorf("error should mention duplicate backend, got: %v", err)
	}
}

// TestProjectInvalidRepo verifies that a project with a malformed repo
// is rejected.
func TestProjectInvalidRepo(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: "not-a-repo"
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("project with malformed repo should be rejected")
	}
	if !strings.Contains(err.Error(), "repo must be owner/repo") {
		t.Errorf("error should mention repo format, got: %v", err)
	}
}

// TestProjectMissingRepo verifies that a project without a repo is rejected.
func TestProjectMissingRepo(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("project without repo should be rejected")
	}
	if !strings.Contains(err.Error(), "repo is required") {
		t.Errorf("error should mention repo required, got: %v", err)
	}
}

// TestProjectMissingID verifies that a project without an id is rejected.
func TestProjectMissingID(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - repo: owner/alpha
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("project without id should be rejected")
	}
	if !strings.Contains(err.Error(), "id is required") {
		t.Errorf("error should mention id required, got: %v", err)
	}
}

// TestReservedProjectID (issue #22): the Telegram command-scope keywords
// "all" (/pause all, /status all) and "projects" (/projects) are reserved:
// a project id colliding with them would make command routing ambiguous, so
// config loading fails loudly with a clear error.
func TestReservedProjectID(t *testing.T) {
	for _, id := range []string{"all", "projects"} {
		t.Run(id, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.yaml")
			content := "version: 1\nprojects:\n  - id: " + id + "\n    repo: owner/alpha\n" + helperConfigBase("./state")
			if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			_, err := ReadConfig(cfgPath)
			if err == nil {
				t.Fatalf("project id %q must be rejected as reserved", id)
			}
			if !strings.Contains(err.Error(), "reserved") {
				t.Errorf("error should name the reserved id, got: %v", err)
			}
		})
	}
}

// TestWorkersNegative verifies that negative workers.max_parallel is rejected.
func TestWorkersNegative(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
workers:
  max_parallel: -1
repo: owner/repo
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err == nil {
		t.Error("negative workers.max_parallel should be rejected")
	}
	if !strings.Contains(err.Error(), "workers.max_parallel") {
		t.Errorf("error should mention workers.max_parallel, got: %v", err)
	}
}

// TestWorkersZero verifies that workers.max_parallel=0 (not set) is accepted.
func TestWorkersZero(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
workers:
  max_parallel: 0
repo: owner/repo
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadConfig(cfgPath)
	if err != nil {
		t.Errorf("workers.max_parallel=0 should be accepted (not set), got: %v", err)
	}
}

// TestLoadStateLegacyRun verifies that a saved state.json from an old run
// loads correctly with the new Config structure.
func TestLoadStateLegacyRun(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	stateJSON := `{
  "issue": {"number": 42, "title": "Test Issue", "state": "open"},
  "phase": "implement",
  "repo": "owner/repo",
  "merge_policy": "auto",
  "model_overrides_v2": true,
  "role_models": {"plan": "qwen2.5:7b"},
  "attempts": {},
  "stage_runs": {},
  "ci_reruns": {}
}`
	if err := os.WriteFile(statePath, []byte(stateJSON), 0644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `repo: owner/repo
` + helperConfigBase(dir)
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(statePath, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if state.Issue.Number != 42 {
		t.Errorf("Issue.Number = %d, want 42", state.Issue.Number)
	}
	if state.Phase != "implement" {
		t.Errorf("Phase = %q, want implement", state.Phase)
	}
	if state.MergePolicy != "auto" {
		t.Errorf("MergePolicy = %q, want auto", state.MergePolicy)
	}
}

// TestProjectModelNotAllowed verifies that a project model override whose id
// is not in allowed_models is rejected with the project id prefixed.
func TestProjectModelNotAllowed(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    models:
      plan:
        provider: ollama
        id: not-allowed-model
        thinking: low
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cfg.SelectProject("alpha")
	if err == nil {
		t.Fatal("SelectProject(alpha) with a model not in allowed_models should error")
	}
	if !strings.Contains(err.Error(), `project "alpha"`) {
		t.Errorf("error should be prefixed with the project id, got: %v", err)
	}
	if !strings.Contains(err.Error(), "not in allowed_models") {
		t.Errorf("error should mention allowed_models, got: %v", err)
	}
}

// TestSingleProjectAutoSelect verifies that a multi-project config with
// exactly one enabled project auto-selects it when no -project is given.
func TestSingleProjectAutoSelect(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// No -project: should auto-select alpha (the only enabled project)
	eff, err := cfg.SelectProject("")
	if err != nil {
		t.Fatal(err)
	}
	if eff.Repo != "owner/alpha" {
		t.Errorf("auto-selected Repo = %q, want owner/alpha", eff.Repo)
	}
	if eff.SelectedProjectID != "alpha" {
		t.Errorf("SelectedProjectID = %q, want alpha", eff.SelectedProjectID)
	}
}

// TestNoEnabledProjects verifies that a multi-project config with no enabled
// projects fails on selection.
func TestNoEnabledProjects(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
    enabled: false
  - id: beta
    repo: owner/beta
    enabled: false
` + helperConfigBase("./state")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cfg.SelectProject("")
	if err == nil {
		t.Error("SelectProject('') with no enabled projects should return an error")
	}
	if !strings.Contains(err.Error(), "no enabled projects") {
		t.Errorf("error should mention no enabled projects, got: %v", err)
	}
}

// TestPerProjectStateDirDefault verifies that a project without an explicit
// state_dir gets <global state_dir>/<id> as its state dir.
func TestPerProjectStateDirDefault(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `version: 1
projects:
  - id: alpha
    repo: owner/alpha
` + helperConfigBase("./state-global")
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := cfg.SelectProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	// StateDir should be <global state_dir>/alpha
	expected := filepath.Join(cfg.StateDir, "alpha")
	if eff.StateDir != expected {
		t.Errorf("StateDir = %q, want %q", eff.StateDir, expected)
	}
}
