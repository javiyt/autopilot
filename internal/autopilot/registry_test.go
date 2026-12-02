package autopilot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// registryTestConfig builds a two-project registry config over dir with the
// model roles SelectProject/finalizeModels require (mirrors testConfig).
// Models are switched to a platform-neutral provider: registry operations run
// the config through SelectProject -> finalizeModels ->
// validateModelsForPlatform, and testConfig's omlx-without-base_url profiles
// are rejected on non-macOS hosts (CI runs ubuntu-latest; issue #23 rework —
// run 46859816355 failed every supervisor/registry test on linux). ollama has
// no platform guard and the ids stay within AllowedModels.
func registryTestConfig(dir string) Config {
	cfg := testConfig(dir)
	cfg.Repo = ""
	cfg.Projects = []Project{
		{ID: "alpha", Repo: "owner/alpha"},
		{ID: "beta", Repo: "owner/beta"},
	}
	for role, p := range cfg.Models {
		p.Provider = "ollama"
		cfg.Models[role] = p
	}
	return cfg
}

// TestRegistryTestConfigPassesPlatformGuard (issue #23 rework, regression):
// the shared registry test config must pass the model platform guard on every
// CI host, not just macOS. The previous config carried omlx-without-base_url
// profiles, which finalizeModels rejects on linux — that broke every
// supervisor/registry test on ubuntu-latest (run 46859816355).
func TestRegistryTestConfigPassesPlatformGuard(t *testing.T) {
	cfg := registryTestConfig(t.TempDir())
	// finalizeModels is the exact path registry operations take
	// (SelectProject -> finalizeModels); it must succeed on this host.
	if err := finalizeModels(&cfg); err != nil {
		t.Fatalf("finalizeModels(registryTestConfig) on %s: %v", detectPlatform(), err)
	}
	// The platform guard directly, for a non-macOS host.
	if err := validateModelsForPlatform(cfg.Models, detectPlatformFrom("linux", "amd64")); err != nil {
		t.Fatalf("registry test config must be linux-clean: %v", err)
	}
}

// readRegistryFile parses the durable registry file directly (independent of
// the in-memory view) so tests prove the on-disk shape, not the cache.
func readRegistryFile(t *testing.T, dir string) RegistryFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "registry.json"))
	if err != nil {
		t.Fatalf("reading registry.json: %v", err)
	}
	var f RegistryFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("registry.json is not valid JSON: %v", err)
	}
	return f
}

func fileEntry(t *testing.T, f RegistryFile, id string) (RegistryEntry, bool) {
	t.Helper()
	for _, e := range f.Entries {
		if e.ID == id {
			return e, true
		}
	}
	return RegistryEntry{}, false
}

// TestRegistryLoadAbsentFileIsStaticView (issue #23, plan §4): with no durable
// file the effective view is exactly the static config, nothing is written,
// and the registry reports the file as unseen (the "no active projects"
// startup gate relies on this).
func TestRegistryLoadAbsentFileIsStaticView(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reg.hasFile() {
		t.Fatal("absent file must report hasFile=false")
	}
	if got, want := reg.ActiveIDs(), []string{"alpha", "beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ActiveIDs = %v, want %v", got, want)
	}
	if len(reg.List()) != 0 {
		t.Fatalf("List must reflect the (absent) file, got %v", reg.List())
	}
	merged := reg.mergedView()
	if len(merged.Projects) != 2 || merged.Projects[0].ID != "alpha" || merged.Projects[1].ID != "beta" {
		t.Fatalf("merged view must equal the static config: %+v", merged.Projects)
	}
	// Nothing may have been written: the state dir stays empty.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("absent-file load must not write anything; dir has %d entries", len(entries))
	}
}

// TestRegistryLoadRejectsCorruptAndVersionMismatch (issue #23, plan §5): a
// corrupt or unsupported-version file fails loudly; it is never auto-repaired.
func TestRegistryLoadRejectsCorruptAndVersionMismatch(t *testing.T) {
	corrupt := t.TempDir()
	if err := os.WriteFile(filepath.Join(corrupt, "registry.json"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRegistry(registryTestConfig(corrupt), nil); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("corrupt file must fail loudly, got %v", err)
	}
	wrongVer := t.TempDir()
	if err := os.WriteFile(filepath.Join(wrongVer, "registry.json"), []byte(`{"version": 2, "entries": []}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRegistry(registryTestConfig(wrongVer), nil); err == nil || !strings.Contains(err.Error(), "unsupported version") {
		t.Fatalf("version mismatch must fail loudly, got %v", err)
	}
	// Legacy config (no projects) is refused.
	legacy := testConfig(t.TempDir())
	if _, err := LoadRegistry(legacy, nil); err == nil {
		t.Fatal("registry requires a multi-project config")
	}
}

// TestRegistryStopStartLifecycle (issue #23, AC-1): Stop drains first, persists
// state=stopped (restart does not relaunch); Start persists state="" and
// relaunches. Both are idempotent and never touch config.yaml. A static
// project with no prior durable record must still persist its lifecycle state
// under its OWN id (regression: the synthesized record used to land under an
// empty id and be dropped, leaving the project "active" on disk).
func TestRegistryStopStartLifecycle(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Stop("alpha"); err != nil {
		t.Fatalf("Stop(alpha): %v", err)
	}
	f := readRegistryFile(t, dir)
	e, ok := fileEntry(t, f, "alpha")
	if !ok || e.State != "stopped" || e.Origin != "config" {
		t.Fatalf("alpha must persist under its own id with state=stopped: %+v (entries=%v)", e, f.Entries)
	}
	for _, e := range f.Entries {
		if e.ID == "" {
			t.Fatalf("no entry may persist under an empty id: %+v", f.Entries)
		}
	}
	if got, want := reg.ActiveIDs(), []string{"beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ActiveIDs after Stop = %v, want %v", got, want)
	}
	if got, want := reg.StoppedIDs(), []string{"alpha"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("StoppedIDs = %v, want %v", got, want)
	}

	if err := reg.Stop("alpha"); err != nil {
		t.Fatalf("Stop must be idempotent: %v", err)
	}
	if err := reg.Start("alpha"); err != nil {
		t.Fatalf("Start(alpha): %v", err)
	}
	f = readRegistryFile(t, dir)
	e, _ = fileEntry(t, f, "alpha")
	if e.State != "" {
		t.Fatalf("Start must clear the durable state: %+v", e)
	}
	if got, want := reg.ActiveIDs(), []string{"alpha", "beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ActiveIDs after Start = %v, want %v", got, want)
	}
	if err := reg.Start("alpha"); err != nil {
		t.Fatalf("Start must be idempotent: %v", err)
	}

	// Unknown ids are refused.
	if err := reg.Stop("delta"); err == nil {
		t.Fatal("Stop(unknown) must fail")
	}
	if err := reg.Start("delta"); err == nil {
		t.Fatal("Start(unknown) must fail")
	}
}

// TestRegistryAddRuntimeProject (issue #23, AC-2): /add validates against the
// merged view BEFORE writing, persists origin=runtime, materializes through
// SelectProject, and is idempotent. Config-defined ids and duplicate repos are
// refused; a purged id is re-registerable.
func TestRegistryAddRuntimeProject(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Add(RegistryEntry{ID: "gamma", Repo: "owner/gamma"}); err != nil {
		t.Fatalf("Add(gamma): %v", err)
	}
	f := readRegistryFile(t, dir)
	e, ok := fileEntry(t, f, "gamma")
	if !ok || e.Origin != "runtime" || e.Repo != "owner/gamma" || e.State != "" {
		t.Fatalf("gamma must persist as a runtime entry: %+v", e)
	}
	// Materialization: the merged view carries gamma with a per-project tree.
	merged := reg.mergedView()
	eff, err := merged.SelectProject("gamma")
	if err != nil {
		t.Fatalf("SelectProject(gamma): %v", err)
	}
	if eff.Repo != "owner/gamma" || eff.StateDir != filepath.Join(dir, "gamma") {
		t.Fatalf("gamma materialization wrong: repo=%q state_dir=%q", eff.Repo, eff.StateDir)
	}

	// Idempotent re-add: no error, exactly one gamma record.
	if err := reg.Add(RegistryEntry{ID: "gamma", Repo: "owner/gamma"}); err != nil {
		t.Fatalf("re-Add must be idempotent: %v", err)
	}
	f = readRegistryFile(t, dir)
	n := 0
	for _, e := range f.Entries {
		if e.ID == "gamma" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("re-Add must not duplicate the record: %d gamma entries", n)
	}

	// Config ids: the YAML is the source of truth there.
	if err := reg.Add(RegistryEntry{ID: "alpha", Repo: "owner/x"}); err == nil || !strings.Contains(err.Error(), "config.yaml") {
		t.Fatalf("Add(config id) must be refused: %v", err)
	}
	// Duplicate repo (case-insensitive) is refused by the merged-view validation.
	if err := reg.Add(RegistryEntry{ID: "delta", Repo: "OWNER/BETA"}); err == nil {
		t.Fatal("Add with a repo already used must be refused")
	}
	// Id pattern violations are refused.
	if err := reg.Add(RegistryEntry{ID: "bad id", Repo: "owner/x"}); err == nil {
		t.Fatal("Add with an invalid id must be refused")
	}
	// Missing repo is refused.
	if err := reg.Add(RegistryEntry{ID: "delta"}); err == nil {
		t.Fatal("Add without a repo must be refused")
	}

	// Purged id: re-registerable (the tombstone is replaced).
	if err := reg.Add(RegistryEntry{ID: "epsilon", Repo: "owner/epsilon"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove("epsilon", true); err != nil {
		t.Fatal(err)
	}
	merged = reg.mergedView()
	for _, p := range merged.Projects {
		if p.ID == "epsilon" {
			t.Fatal("purged project must stay out of the merged view")
		}
	}
	if err := reg.Add(RegistryEntry{ID: "epsilon", Repo: "owner/epsilon2"}); err != nil {
		t.Fatalf("re-Add of a purged id must succeed: %v", err)
	}
	f = readRegistryFile(t, dir)
	e, _ = fileEntry(t, f, "epsilon")
	if e.State != "" || e.Repo != "owner/epsilon2" {
		t.Fatalf("re-Add must replace the tombstone with an active runtime entry: %+v", e)
	}
}

// TestRegistryRemoveArchiveAndPurge (issue #23, AC-3/AC-5): without purge the
// project is archived (state kept, tombstone absent); with purge the state
// tree is deleted and a durable tombstone is left (the id stays reserved).
// Purge persists the tombstone BEFORE deleting the tree, and is idempotent.
func TestRegistryRemoveArchiveAndPurge(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	// Seed both projects' state trees with markers.
	for _, id := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(dir, id), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id, "marker.txt"), []byte(id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Archive (no purge): state kept, no tombstone.
	if err := reg.Remove("alpha", false); err != nil {
		t.Fatalf("Remove(alpha): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "alpha", "marker.txt")); err != nil {
		t.Fatalf("archive must keep the state tree: %v", err)
	}
	f := readRegistryFile(t, dir)
	e, _ := fileEntry(t, f, "alpha")
	if e.State != "stopped" {
		t.Fatalf("archive must persist state=stopped: %+v", e)
	}

	// Purge beta: tree deleted, tombstone kept.
	if err := reg.Remove("beta", true); err != nil {
		t.Fatalf("Remove(beta, purge): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "beta")); !os.IsNotExist(err) {
		t.Fatalf("purge must delete the state tree (err=%v)", err)
	}
	f = readRegistryFile(t, dir)
	e, ok := fileEntry(t, f, "beta")
	if !ok || e.State != "purged" {
		t.Fatalf("purge must persist a tombstone: %+v", e)
	}
	if _, ok := reg.Inspect("beta"); !ok {
		t.Fatal("tombstones must be visible to Inspect")
	}
	// Purged ids refuse Start; the id stays reserved (Add re-registers it).
	if err := reg.Start("beta"); err == nil || !strings.Contains(err.Error(), "purged") {
		t.Fatalf("Start of a purged id must be refused: %v", err)
	}
	// Idempotent second purge (cleanup retry path).
	if err := reg.Remove("beta", true); err != nil {
		t.Fatalf("second purge must be idempotent: %v", err)
	}
	// Unknown purge is refused.
	if err := reg.Remove("delta", true); err == nil {
		t.Fatal("Remove(unknown, purge) must fail")
	}
	// alpha's tree survived beta's purge (sibling isolation).
	if _, err := os.Stat(filepath.Join(dir, "alpha", "marker.txt")); err != nil {
		t.Fatalf("sibling tree must survive a purge: %v", err)
	}
}

// TestRegistryRemovePreservesSiblingState (issue #23, plan §5): removing one
// project never touches the sibling's durable tree or registry record.
func TestRegistryRemovePreservesSiblingState(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	for _, id := range []string{"alpha", "beta"} {
		sub := filepath.Join(dir, id, "artifacts")
		if err := os.MkdirAll(sub, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "state.json"), []byte(`{"phase":"plan"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg, _ := LoadRegistry(cfg, nil)
	if err := reg.Remove("alpha", true); err != nil {
		t.Fatal(err)
	}
	betaState, err := os.ReadFile(filepath.Join(dir, "beta", "artifacts", "state.json"))
	if err != nil || string(betaState) != `{"phase":"plan"}` {
		t.Fatalf("beta's durable state must survive byte-identical: %q err=%v", betaState, err)
	}
	f := readRegistryFile(t, dir)
	e, ok := fileEntry(t, f, "beta")
	if !ok || e.Origin != "config" || e.State != "" {
		t.Fatalf("beta must keep its active config-origin record: %+v", e)
	}
}

// TestSafePurgeTargetGuards (issue #23, plan §6 + purge incident regression):
// a crafted id/state_dir can never resolve to a deletion target that is, or
// contains, the registry root, the process cwd, or the config file's
// directory; a relative state_dir without a config path is refused instead of
// resolving against the process cwd (the original incident).
func TestSafePurgeTargetGuards(t *testing.T) {
	root := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	base := registryTestConfig(root)

	cases := []struct {
		name    string
		cfg     Config
		id      string
		entry   *RegistryEntry
		wantErr string // substring; "" = must succeed
		wantTgt string // when wantErr == ""
	}{
		{"default target under registry root", base, "alpha", nil, "", filepath.Join(root, "alpha")},
		{"relative state_dir without config path is refused", base, "alpha", &RegistryEntry{StateDir: "alpha-extra"}, "without a config path", ""},
		{"absolute project dir", base, "alpha", &RegistryEntry{StateDir: "/tmp/pi-ap-somewhere"}, "", "/tmp/pi-ap-somewhere"},
		{"target is the registry root", base, "alpha", &RegistryEntry{StateDir: root}, "registry root", ""},
		{"target contains the registry root", base, "alpha", &RegistryEntry{StateDir: filepath.Dir(root)}, "registry root", ""},
		{"target is the process cwd", base, "alpha", &RegistryEntry{StateDir: cwd}, "working directory", ""},
		{"target contains the process cwd", base, "alpha", &RegistryEntry{StateDir: filepath.Dir(cwd)}, "working directory", ""},
		{"filesystem root", base, "alpha", &RegistryEntry{StateDir: string(filepath.Separator)}, "filesystem root", ""},
		{"dotdot component", base, "alpha", &RegistryEntry{StateDir: "../sneaky"}, "unsafe state_dir", ""},
	}
	// Config-dir cases use their OWN registry root (confRoot) in a separate
	// temp tree: an ancestor of confDir must not contain the registry root,
	// or the registry-root guard (checked first) would shadow the config-dir
	// guard under test. confDir is nested so filepath.Dir(confDir) is a
	// distinct directory.
	confRoot := t.TempDir()
	confCfg := registryTestConfig(confRoot)
	confDir := filepath.Join(t.TempDir(), "conf")
	confCfg.Path = filepath.Join(confDir, "config.yaml")
	cases = append(cases,
		struct {
			name    string
			cfg     Config
			id      string
			entry   *RegistryEntry
			wantErr string
			wantTgt string
		}{"target is the config dir", confCfg, "alpha", &RegistryEntry{StateDir: confDir}, "config file's directory", ""},
		struct {
			name    string
			cfg     Config
			id      string
			entry   *RegistryEntry
			wantErr string
			wantTgt string
		}{"target contains the config dir", confCfg, "alpha", &RegistryEntry{StateDir: filepath.Dir(confDir)}, "config file's directory", ""},
		struct {
			name    string
			cfg     Config
			id      string
			entry   *RegistryEntry
			wantErr string
			wantTgt string
		}{"relative dir anchored by config path", confCfg, "alpha", &RegistryEntry{StateDir: "some/where"}, "", filepath.Join(confDir, "some/where")},
	)
	for _, c := range cases {
		tgt, err := safePurgeTarget(c.cfg, c.id, c.entry)
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", c.name, err)
				continue
			}
			if tgt != c.wantTgt {
				t.Errorf("%s: target = %q, want %q", c.name, tgt, c.wantTgt)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: want error containing %q, got %v (target %q)", c.name, c.wantErr, err, tgt)
		}
	}

	// Relative state_dir with NO config path: refuse, never resolve against
	// the process cwd (the purge incident).
	cwdOnly := registryTestConfig(root) // cfg.Path == ""
	if _, err := safePurgeTarget(cwdOnly, "alpha", &RegistryEntry{StateDir: "."}); err == nil || !strings.Contains(err.Error(), "without a config path") {
		t.Fatalf("relative state_dir without a config path must be refused: %v", err)
	}
}

// TestRemoveRefusesUnanchoredRelativeStateDir (issue #23, incident regression,
// full op path): a durable runtime entry whose state_dir cannot be anchored to
// a config path must fail the purge WITHOUT deleting anything — the process
// cwd and the registry root survive untouched.
func TestRemoveRefusesUnanchoredRelativeStateDir(t *testing.T) {
	root := t.TempDir()
	cfg := registryTestConfig(root) // cfg.Path == ""
	// Craft the durable file directly: a runtime entry with state_dir ".".
	seed := RegistryFile{Version: 1, Entries: []RegistryEntry{
		{ID: "gamma", Repo: "owner/gamma", StateDir: ".", Origin: "runtime"},
	}}
	data, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "registry.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	// cwd marker: the incident deleted the source tree out from under the
	// process; it must survive here.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(cwd, "issue23-purge-regression-marker.txt")
	if err := os.WriteFile(marker, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(marker)

	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove("gamma", true); err == nil || !strings.Contains(err.Error(), "without a config path") {
		t.Fatalf("purge of an unanchored relative state_dir must be refused: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the process cwd must survive a refused purge: %v", err)
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("the registry root must survive a refused purge: %v", err)
	}
}

// TestRegistryRedactsAPIKeys (issue #23, security invariance): registry.json
// never carries literal api_key values; environment references are kept.
func TestRegistryRedactsAPIKeys(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	seed := RegistryFile{Version: 1, Entries: []RegistryEntry{{
		ID:     "gamma",
		Repo:   "owner/gamma",
		Origin: "runtime",
		Models: map[string]ModelProfile{
			"plan": {Provider: "omlx", ID: "planner", Thinking: "off", APIKey: "sk-literal-secret-123"},
			"chat": {Provider: "omlx", ID: "planner", Thinking: "low", APIKey: "${OMLX_API_KEY}"},
		},
	}}}
	data, err := json.Marshal(seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Any persist rewrites the file through redaction.
	if err := reg.Stop("gamma"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-literal-secret-123") {
		t.Fatalf("registry.json must never carry a literal api_key:\n%s", raw)
	}
	if !strings.Contains(string(raw), "${OMLX_API_KEY}") {
		t.Fatalf("environment references must be preserved:\n%s", raw)
	}
	if got := redactAPIKey("sk-x"); got != "" {
		t.Fatalf("redactAPIKey must drop literal keys, got %q", got)
	}
	if got := redactAPIKey("${OMLX_API_KEY}"); got != "${OMLX_API_KEY}" {
		t.Fatalf("redactAPIKey must keep env references, got %q", got)
	}
}

// TestRegistryUpdateValidated (issue #23, AC-7): definition updates apply only
// to runtime-added entries, are validated against the merged view BEFORE
// writing (a rejected update leaves the file unchanged), and config-defined
// entries are refused with the YAML as the path.
func TestRegistryUpdateValidated(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Add(RegistryEntry{ID: "gamma", Repo: "owner/gamma"}); err != nil {
		t.Fatal(err)
	}

	// Valid update: a milestone is set and persisted.
	if err := reg.Update("gamma", RegistryEntry{Milestone: "v9.9"}); err != nil {
		t.Fatalf("Update(gamma, milestone): %v", err)
	}
	e, _ := reg.Inspect("gamma")
	if e.Milestone != "v9.9" {
		t.Fatalf("milestone must be applied: %+v", e)
	}
	f := readRegistryFile(t, dir)
	pe, _ := fileEntry(t, f, "gamma")
	if pe.Milestone != "v9.9" {
		t.Fatalf("milestone must be persisted: %+v", pe)
	}

	// Invalid update (repo already owned by beta): rejected, file unchanged.
	if err := reg.Update("gamma", RegistryEntry{Repo: "owner/beta"}); err == nil {
		t.Fatal("update to a duplicate repo must be refused")
	}
	f = readRegistryFile(t, dir)
	pe, _ = fileEntry(t, f, "gamma")
	if pe.Repo != "owner/gamma" {
		t.Fatalf("rejected update must leave the file unchanged: %+v", pe)
	}

	// Config-defined entry: refused, the YAML is the source of truth.
	if err := reg.Update("alpha", RegistryEntry{Milestone: "v1"}); err == nil || !strings.Contains(err.Error(), "config.yaml") {
		t.Fatalf("Update of a config-defined project must be refused: %v", err)
	}
	// Unknown id.
	if err := reg.Update("delta", RegistryEntry{Milestone: "v1"}); err == nil {
		t.Fatal("Update(unknown) must fail")
	}
}

// TestRegistryRestartRestoresLifecycle (issue #23, plan §5): a fresh load over
// the same durable file restores the exact lifecycle (stopped projects stay
// out of ActiveIDs) and subsequent mutations continue from that state.
func TestRegistryRestartRestoresLifecycle(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	reg1, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg1.Stop("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := reg1.Add(RegistryEntry{ID: "gamma", Repo: "owner/gamma"}); err != nil {
		t.Fatal(err)
	}
	// "Restart": a fresh load from disk.
	reg2, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := reg2.ActiveIDs(), []string{"beta", "gamma"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reloaded ActiveIDs = %v, want %v", got, want)
	}
	if got, want := reg2.StoppedIDs(), []string{"alpha"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reloaded StoppedIDs = %v, want %v", got, want)
	}
	// Mutations continue from the restored state.
	if err := reg2.Start("alpha"); err != nil {
		t.Fatal(err)
	}
	reg3, _ := LoadRegistry(cfg, nil)
	if got, want := reg3.ActiveIDs(), []string{"alpha", "beta", "gamma"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ActiveIDs after restart+Start = %v, want %v", got, want)
	}
}

// TestRegistrySoleID (issue #23, AC-4): exactly one effective project marks
// the single-project registry (legacy in-project /begin allowed). Stopped
// entries count; purged tombstones do not.
func TestRegistrySoleID(t *testing.T) {
	dir := t.TempDir()
	one := registryTestConfig(dir)
	one.Projects = one.Projects[:1]
	reg, _ := LoadRegistry(one, nil)
	if id, ok := reg.soleID(); !ok || id != "alpha" {
		t.Fatalf("single-project registry must report soleID alpha: %q %v", id, ok)
	}
	reg2, _ := LoadRegistry(registryTestConfig(dir), nil)
	if _, ok := reg2.soleID(); ok {
		t.Fatal("two-project registry must not report a sole id")
	}
	// A stopped runtime addition breaks sole-ness.
	if err := reg.Add(RegistryEntry{ID: "gamma", Repo: "owner/gamma"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.soleID(); ok {
		t.Fatal("sole registry + runtime addition must not report a sole id")
	}
	// A purged runtime addition does not count.
	if err := reg.Remove("gamma", true); err != nil {
		t.Fatal(err)
	}
	if id, ok := reg.soleID(); !ok || id != "alpha" {
		t.Fatalf("purged runtime entries must not count for soleID: %q %v", id, ok)
	}
}

// TestConcurrentRegistryOps (issue #23, plan §5): interleaved stop/start/add/
// remove across goroutines must be race-free, never lose the durable file, and
// end in a consistent record set (no duplicate ids, no empty ids).
func TestConcurrentRegistryOps(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	reg, err := LoadRegistry(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	const goroutines, perGoroutine = 6, 10
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			id := "w" + string(rune('a'+g))
			repo := "owner/" + id
			for j := 0; j < perGoroutine; j++ {
				switch (g + j) % 4 {
				case 0:
					_ = reg.Stop("alpha")
				case 1:
					_ = reg.Start("alpha")
				case 2:
					if err := reg.Add(RegistryEntry{ID: id, Repo: repo}); err != nil {
						t.Errorf("Add(%s): %v", id, err)
						return
					}
				case 3:
					_ = reg.Remove(id, false)
				}
			}
		}(g)
	}
	wg.Wait()
	// The file must exist, parse, and carry a consistent record set.
	f := readRegistryFile(t, dir)
	seen := map[string]int{}
	for _, e := range f.Entries {
		seen[e.ID]++
		if e.ID == "" {
			t.Fatalf("no entry may persist under an empty id: %+v", f.Entries)
		}
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("duplicate durable records for %q: %d", id, n)
		}
	}
	// Every runtime project the workers added must be present exactly once and
	// active-or-stopped (never corrupt).
	for g := 0; g < goroutines; g++ {
		id := "w" + string(rune('a'+g))
		e, ok := fileEntry(t, f, id)
		if !ok {
			t.Fatalf("worker project %q must have a durable record: %+v", id, f.Entries)
		}
		if e.State != "" && e.State != "stopped" && e.State != "purged" {
			t.Fatalf("worker project %q has an invalid state %q", id, e.State)
		}
	}
}

// TestAcquireRegistryLockExclusive (issue #23, plan §6): the CLI mutation lock
// and the supervisor lock are the same non-blocking flock — a second acquirer
// fails while the first holds, and succeeds after release.
func TestAcquireRegistryLockExclusive(t *testing.T) {
	dir := t.TempDir()
	cfg := registryTestConfig(dir)
	lock, err := AcquireRegistryLock(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireRegistryLock(cfg); err == nil {
		t.Fatal("a second non-blocking acquire must fail while the first holds")
	}
	lock.Close()
	lock2, err := AcquireRegistryLock(cfg)
	if err != nil {
		t.Fatalf("acquire after release must succeed: %v", err)
	}
	lock2.Close()
}
