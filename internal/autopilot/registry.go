package autopilot

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Runtime project registry (issue #23).
//
// config.yaml remains the static, operator-authored source of truth for
// project definitions. The Supervisor additionally persists runtime lifecycle
// state (and runtime-added projects) in <state_dir>/registry.json. The
// effective registry is the static config OVERLAID by the durable file:
//
//   - static definitions win for ids present in config.yaml;
//   - durable lifecycle (state) wins for shared ids;
//   - runtime-added ids materialize from durable definitions;
//   - purged ids are tombstones: excluded from the live view, never deleted
//     from the file while a record exists.
//
// Registry ops NEVER rewrite config.yaml, never read, log or emit api_key
// values, and persist atomically (temp file + fsync + rename via
// atomicBytes). The Supervisor holds the registry lock (supervisor.lock) for
// the whole process; CLI mutations take the same lock non-blockingly, so a
// second process can never interleave a file mutation.

const (
	registryFileVersion = 1
	registryFileName    = "registry.json"

	// Durable lifecycle states ("").
	registryStateStopped = "stopped"
	registryStatePurged  = "purged"

	registryOriginConfig  = "config"
	registryOriginRuntime = "runtime"
)

// RegistryEntry is one durable record of the runtime registry (persisted
// shape of registry.json). Definition fields are authoritative only for
// runtime-added entries (Origin "runtime"); entries for config.yaml ids carry
// lifecycle only — the YAML definition wins and stays editable there.
type RegistryEntry struct {
	ID string `json:"id"`

	// Definition (runtime-added projects only; config-origin entries keep
	// their YAML definitions).
	Repo      string `json:"repo,omitempty"`
	Milestone string `json:"milestone,omitempty"`
	Label     string `json:"label,omitempty"`
	Priority  int    `json:"priority,omitempty"`
	// PriorityOverride is the runtime priority override (issue #121): when
	// set it WINS over the static YAML priority for config-origin entries and
	// over the runtime Priority for runtime entries. Cleared by the explicit
	// reset (the YAML/default priority applies again).
	PriorityOverride     *int                    `json:"priority_override,omitempty"`
	StateDir             string                  `json:"state_dir,omitempty"`
	CheckCommands        []string                `json:"check_commands,omitempty"`
	AutoMerge            *bool                   `json:"auto_merge,omitempty"`
	Models               map[string]ModelProfile `json:"models,omitempty"`
	MaxInferenceSessions int                     `json:"max_inference_sessions,omitempty"`

	// Lifecycle (durable; wins over static config).
	State     string    `json:"state,omitempty"` // "" (active) | "stopped" | "purged"
	Origin    string    `json:"origin"`          // "config" | "runtime"
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// RegistryFile is the persisted shape of <state_dir>/registry.json.
type RegistryFile struct {
	Version int `json:"version"`
	// Scheduler is the durable scheduler-mode override (issue #121):
	// "" (absent) = the config.yaml strategy applies; "parallel" or
	// "priority_drain" wins over the static config until reset. Additive
	// field: the version is unchanged and old builds ignore it.
	Scheduler string          `json:"scheduler,omitempty"`
	Entries   []RegistryEntry `json:"entries"`
}

// RegistryRunner is the live-runner seam the registry uses for lifecycle
// operations (issue #23). The Supervisor implements it; CLI mode passes nil
// (ops persist without a live runner).
type RegistryRunner interface {
	// LaunchProject registers and starts the runner for id. Idempotent.
	LaunchProject(id string) error
	// DrainProject stops the runner for id (cancel its context, wait bounded)
	// and removes it. Idempotent.
	DrainProject(id string) error
}

// Registry is the durable runtime overlay over the static config registry
// (issue #23). All mutation ops are idempotent, validated against the merged
// view BEFORE writing, and persisted atomically under the global state dir.
type Registry struct {
	mu        sync.Mutex
	cfg       Config
	path      string
	entries   []RegistryEntry
	scheduler string         // durable mode override ("" = config applies)
	runner    RegistryRunner // nil in CLI mode (no live runners)
	fileSeen  bool           // durable file existed at load (or was written)
}

// LoadRegistry loads the durable overlay for cfg's global state dir. It
// requires a multi-project config. When the file is absent (the legacy case)
// the effective view is exactly the static config and NOTHING is written
// until the first mutating op — so an untouched supervisor behaves
// byte-identically to base HEAD. Corrupt or version-mismatched files fail
// loudly; the file is never auto-repaired.
func LoadRegistry(cfg Config, runner RegistryRunner) (*Registry, error) {
	// Container state_dir resolution/guard (issue #150): the registry file
	// and per-project state trees live under the effective state dir;
	// validate before any state mutation. Identity for native configs.
	resolved, err := ResolveStateDir(cfg)
	if err != nil {
		return nil, err
	}
	cfg.StateDir = resolved
	if len(cfg.Projects) == 0 {
		return nil, errors.New("registry requires a multi-project config (projects:)")
	}
	path := filepath.Join(cfg.StateDir, registryFileName)
	fileSeen := false
	entries := []RegistryEntry{}
	scheduler := ""
	if data, err := os.ReadFile(path); err == nil {
		fileSeen = true
		var file RegistryFile
		if err := json.Unmarshal(data, &file); err != nil {
			return nil, fmt.Errorf("registry %s is corrupt: %v (move or repair it, then retry)", path, err)
		}
		if file.Version != registryFileVersion {
			return nil, fmt.Errorf("registry %s has unsupported version %d (this build supports %d)", path, file.Version, registryFileVersion)
		}
		if file.Entries != nil {
			entries = file.Entries
		}
		scheduler = file.Scheduler
	}
	return &Registry{cfg: cfg, path: path, entries: entries, scheduler: scheduler, runner: runner, fileSeen: fileSeen}, nil
}

// setRunner wires the live-runner seam (the Supervisor) after construction.
func (r *Registry) setRunner(runner RegistryRunner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runner = runner
}

// hasFile reports whether the durable file existed at load (or was written).
func (r *Registry) hasFile() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fileSeen
}

// mergedView returns the effective registry: static config overlaid by the
// durable entries (definition: static wins; lifecycle: durable wins;
// runtime-added entries materialize; purged entries are tombstones, excluded).
func (r *Registry) mergedView() Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return mergeRegistry(r.cfg, r.entries)
}

// mergeRegistry overlays durable entries onto the static config (see
// mergedView). It never mutates its inputs.
func mergeRegistry(base Config, entries []RegistryEntry) Config {
	merged := base
	static := make(map[string]bool, len(base.Projects))
	byID := make(map[string]*RegistryEntry, len(entries))
	for i := range entries {
		byID[entries[i].ID] = &entries[i]
	}
	out := make([]Project, 0, len(base.Projects)+len(entries))
	for _, p := range base.Projects {
		static[p.ID] = true
		if e := byID[p.ID]; e != nil && e.State == registryStatePurged {
			continue // tombstone wins: a purged project stays out of the view
		}
		if e := byID[p.ID]; e != nil && e.PriorityOverride != nil {
			// Runtime override wins over the static YAML priority (#121).
			p.Priority = *e.PriorityOverride
		}
		out = append(out, p)
	}
	for i := range entries {
		e := &entries[i]
		if static[e.ID] || e.State == registryStatePurged {
			continue
		}
		proj := projectFromEntry(*e)
		if e.PriorityOverride != nil {
			proj.Priority = *e.PriorityOverride // explicit override wins (#121)
		}
		out = append(out, proj)
	}
	merged.Projects = out
	return merged
}

// projectFromEntry materializes a Project from a runtime-added durable entry.
func projectFromEntry(e RegistryEntry) Project {
	return Project{
		ID:                   e.ID,
		Repo:                 e.Repo,
		Milestone:            e.Milestone,
		Label:                e.Label,
		Priority:             e.Priority,
		StateDir:             e.StateDir,
		CheckCommands:        e.CheckCommands,
		AutoMerge:            e.AutoMerge,
		Models:               e.Models,
		MaxInferenceSessions: e.MaxInferenceSessions,
	}
}

// ActiveIDs returns the project ids that should be running after a restart:
// enabled in the effective view and not stopped/purged. Order: static config
// order first, then runtime entries in file order.
func (r *Registry) ActiveIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	merged := mergeRegistry(r.cfg, r.entries)
	inactive := make(map[string]bool, len(r.entries))
	for i := range r.entries {
		if r.entries[i].State != "" {
			inactive[r.entries[i].ID] = true
		}
	}
	var out []string
	for _, p := range merged.Projects {
		if p.Enabled != nil && !*p.Enabled {
			continue
		}
		if inactive[p.ID] {
			continue
		}
		out = append(out, p.ID)
	}
	return out
}

// StoppedIDs returns the ids of durable entries in state=stopped (archived
// projects, issue #23): visible in /status and resumable with /start.
func (r *Registry) StoppedIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.entries {
		if e.State == registryStateStopped {
			out = append(out, e.ID)
		}
	}
	sort.Strings(out)
	return out
}

// soleID reports the id when the registry has exactly one effective entry
// (single-project registry, issue #23 AC-4). Stopped entries still count;
// purged tombstones do not.
func (r *Registry) soleID() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.cfg.Projects)+len(r.entries))
	seen := make(map[string]bool, len(r.cfg.Projects)+len(r.entries))
	for _, p := range r.cfg.Projects {
		ids = append(ids, p.ID)
		seen[p.ID] = true
	}
	for _, e := range r.entries {
		if e.State == registryStatePurged || seen[e.ID] {
			continue
		}
		ids = append(ids, e.ID)
		seen[e.ID] = true
	}
	if len(ids) != 1 {
		return "", false
	}
	return ids[0], true
}

// Inspect returns a copy of the effective entry for id (durable record when
// present, otherwise the static YAML definition synthesized for display;
// purged tombstones included).
func (r *Registry) Inspect(id string) (RegistryEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var cfgProj *Project
	for i := range r.cfg.Projects {
		if r.cfg.Projects[i].ID == id {
			cfgProj = &r.cfg.Projects[i]
			break
		}
	}
	e, hasEntry := r.entryForLocked(id)
	if cfgProj != nil {
		// Config-defined project: base the record on the static config so a
		// lifecycle entry (state=stopped, ...) carries the project's actual
		// repo and settings; overlay the durable entry's lifecycle fields.
		out := RegistryEntry{
			ID:                   cfgProj.ID,
			Repo:                 cfgProj.Repo,
			Milestone:            cfgProj.Milestone,
			Label:                cfgProj.Label,
			Priority:             cfgProj.Priority,
			StateDir:             cfgProj.StateDir,
			CheckCommands:        cfgProj.CheckCommands,
			AutoMerge:            cfgProj.AutoMerge,
			Models:               cfgProj.Models,
			MaxInferenceSessions: cfgProj.MaxInferenceSessions,
			Origin:               registryOriginConfig,
		}
		if hasEntry {
			if e.State != "" {
				out.State = e.State
			}
			if e.Repo != "" {
				out.Repo = e.Repo
			}
			out.UpdatedAt = e.UpdatedAt
		}
		return out, true
	}
	if hasEntry {
		return e, true
	}
	return RegistryEntry{}, false
}

// List returns copies of all durable entries (stopped and purged included).
// Note: static projects that were never mutated at runtime have no durable
// record while the file is absent; List reflects the FILE, not the merged
// view.
func (r *Registry) List() []RegistryEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RegistryEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

// SetPriority sets (or, with reset, clears) the durable runtime priority
// override for id (issue #121). Precedence: override > YAML/runtime priority
// > zero. Any known project id is accepted (config-origin included — the
// override is lifecycle-adjacent, the YAML definition stays authoritative for
// everything else). Invalid priorities (out of the documented -1000..1000
// band) and unknown aliases fail WITHOUT partial changes; the file is written
// atomically only after validation.
func (r *Registry) SetPriority(id string, priority int, reset bool) error {
	id = strings.TrimSpace(id)
	if !reset && (priority < -1000 || priority > 1000) {
		return fmt.Errorf("priority %d out of range (-1000..1000)", priority)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	view := mergeRegistry(r.cfg, r.entries)
	known := false
	for _, p := range view.Projects {
		if p.ID == id {
			known = true
			break
		}
	}
	if !known {
		return fmt.Errorf("unknown project %q", id)
	}
	cur, ok := r.entryForLocked(id)
	if !ok {
		cur = RegistryEntry{ID: id, Origin: registryOriginConfig}
	}
	if reset {
		cur.PriorityOverride = nil
	} else {
		cur.PriorityOverride = &priority
	}
	cur.UpdatedAt = time.Now().UTC()
	r.setEntryLocked(cur)
	if err := r.persistLocked(); err != nil {
		return fmt.Errorf("priority %q: persisting registry: %w", id, err)
	}
	return nil
}

// Priority reports the durable runtime priority override for id (ok=false
// when unset — the static/runtime priority applies).
func (r *Registry) Priority(id string) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entryForLocked(id); ok && e.PriorityOverride != nil {
		return *e.PriorityOverride, true
	}
	return 0, false
}

// SetSchedulerMode persists the durable scheduler-mode override (issue
// #121). "" resets to the config.yaml strategy; "parallel" and
// "priority_drain" win over the static config. Anything else fails without
// writing.
func (r *Registry) SetSchedulerMode(mode string) error {
	switch mode {
	case "", SchedulerParallel, SchedulerPriorityDrain:
	default:
		return fmt.Errorf("unknown scheduler mode %q (use parallel, priority_drain, or default to reset)", mode)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scheduler = mode
	if err := r.persistLocked(); err != nil {
		return fmt.Errorf("scheduler mode: persisting registry: %w", err)
	}
	return nil
}

// SchedulerMode reports the durable mode override ("" = config applies).
func (r *Registry) SchedulerMode() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scheduler
}

// Add registers a project at runtime (issue #23). The merged view including
// the new entry is validated (validateProjects rules: id pattern, reserved
// ids, unique id, unique repo case-insensitive, state dir nesting, backend
// refs) AND materialized (SelectProject: finalizeModels) before anything is
// written. On success the entry is persisted atomically and the runner is
// launched through the seam. Idempotent: re-adding an existing active/stopped
// entry is a no-op; a purged id is refused; an id defined in config.yaml is
// refused (the YAML is the source of truth there).
func (r *Registry) Add(e RegistryEntry) error {
	e.ID = strings.TrimSpace(e.ID)
	e.State = ""
	e.Origin = registryOriginRuntime
	if e.Repo == "" {
		return errors.New("repo is required (owner/repo)")
	}
	r.mu.Lock()
	for _, p := range r.cfg.Projects {
		if p.ID == e.ID {
			r.mu.Unlock()
			return fmt.Errorf("project %q is already defined in config.yaml (projects:); edit the YAML to change it", e.ID)
		}
	}
	replacing := false // purged tombstone: /add re-registers the id (AC-3)
	if cur, ok := r.entryForLocked(e.ID); ok {
		if cur.State != registryStatePurged {
			r.mu.Unlock()
			return nil // idempotent: already registered
		}
		replacing = true
	}
	view := mergeRegistry(r.cfg, r.entries)
	view.Projects = append(view.Projects, projectFromEntry(e))
	if err := validateProjects(view); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("add %q: %w", e.ID, err)
	}
	if _, err := view.SelectProject(e.ID); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("add %q: %w", e.ID, err)
	}
	e.UpdatedAt = time.Now().UTC()
	if replacing {
		r.setEntryLocked(e) // replaces the tombstone
	} else {
		r.entries = append(r.entries, e)
	}
	if err := r.persistLocked(); err != nil {
		r.entries = r.entries[:len(r.entries)-1]
		r.mu.Unlock()
		return fmt.Errorf("add %q: persisting registry: %w", e.ID, err)
	}
	runner := r.runner
	r.mu.Unlock()
	if runner != nil {
		if err := runner.LaunchProject(e.ID); err != nil {
			// The entry stays registered (it is persisted): a restart or
			// Start retries the launch. The operator is told explicitly.
			return fmt.Errorf("add %q: registered, but launch failed: %w", e.ID, err)
		}
	}
	return nil
}

// Stop archives id (issue #23): drains the live runner first, then persists
// state=stopped so a restart does NOT relaunch it. The state tree is kept —
// Start restores the same project, not a new one. Idempotent.
func (r *Registry) Stop(id string) error {
	id = strings.TrimSpace(id)
	r.mu.Lock()
	e, ok := r.entryForLocked(id)
	if !ok {
		if !r.cfgHasProjectLocked(id) {
			r.mu.Unlock()
			return fmt.Errorf("unknown project %q", id)
		}
		e = RegistryEntry{ID: id, Origin: registryOriginConfig}
	}
	switch e.State {
	case registryStatePurged:
		r.mu.Unlock()
		return fmt.Errorf("project %q was purged; /add %q re-registers it", id, id)
	case registryStateStopped:
		r.mu.Unlock()
		return nil // already archived: idempotent
	}
	runner := r.runner
	r.mu.Unlock()
	if runner != nil {
		if err := runner.DrainProject(id); err != nil {
			return fmt.Errorf("stop %q: draining runner: %w", id, err)
		}
	}
	r.mu.Lock()
	cur, ok := r.entryForLocked(id)
	if !ok {
		cur = e
	}
	if cur.State != "" {
		r.mu.Unlock()
		return nil // archived concurrently: idempotent
	}
	cur.State = registryStateStopped
	cur.UpdatedAt = time.Now().UTC()
	r.setEntryLocked(cur)
	if err := r.persistLocked(); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("stop %q: persisting registry: %w", id, err)
	}
	r.mu.Unlock()
	return nil
}

// Start resumes an archived project (issue #23): validates that the entry
// still materializes (SelectProject: definition + finalizeModels), persists
// state="" atomically, then launches through the runner seam. Idempotent for
// an active entry (launch is a no-op when the runner is live). A purged id is
// refused; a config-disabled (enabled: false) project is refused with the
// existing "paused" message.
func (r *Registry) Start(id string) error {
	id = strings.TrimSpace(id)
	r.mu.Lock()
	e, ok := r.entryForLocked(id)
	inStatic := false
	for _, p := range r.cfg.Projects {
		if p.ID == id {
			inStatic = true
			break
		}
	}
	if !ok && !inStatic {
		r.mu.Unlock()
		return fmt.Errorf("unknown project %q", id)
	}
	if e.State == registryStatePurged {
		r.mu.Unlock()
		return fmt.Errorf("project %q was purged; /add %q re-registers it", id, id)
	}
	view := mergeRegistry(r.cfg, r.entries)
	if _, err := view.SelectProject(id); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("start %q: %w", id, err)
	}
	if e.State != "" {
		e.State = ""
		e.UpdatedAt = time.Now().UTC()
		r.setEntryLocked(e)
		if err := r.persistLocked(); err != nil {
			r.mu.Unlock()
			return fmt.Errorf("start %q: persisting registry: %w", id, err)
		}
	}
	runner := r.runner
	r.mu.Unlock()
	if runner != nil {
		if err := runner.LaunchProject(id); err != nil {
			return fmt.Errorf("start %q: %w", id, err)
		}
	}
	return nil
}

// Remove archives id (purge=false): same as Stop — drain runner, persist
// stopped, state tree kept. With purge=true it additionally deletes the
// state tree and leaves a durable tombstone (state=purged). The purge target
// is resolved exactly like SelectProject (per-project state_dir, else
// <global state_dir>/<id>) and is refused when it is, or contains, the
// registry root — and by the safePurgeTarget guards below, when it is or
// contains the process's own working directory or the config file's
// directory, or when a relative state_dir cannot be anchored to a real
// config path: a crafted id/state_dir can never delete out from under the
// registry, the process or the operator's config. Idempotent for an
// already-purged id (the tree deletion is retried as cleanup).
func (r *Registry) Remove(id string, purge bool) error {
	id = strings.TrimSpace(id)
	if !purge {
		return r.Stop(id)
	}
	r.mu.Lock()
	e, ok := r.entryForLocked(id)
	if !ok {
		if !r.cfgHasProjectLocked(id) {
			r.mu.Unlock()
			return fmt.Errorf("unknown project %q", id)
		}
		e = RegistryEntry{ID: id, Origin: registryOriginConfig}
	}
	target, err := safePurgeTarget(r.cfg, id, &e)
	runner := r.runner
	r.mu.Unlock()
	if err != nil {
		return fmt.Errorf("remove %q: %w", id, err)
	}
	if runner != nil {
		if err := runner.DrainProject(id); err != nil {
			return fmt.Errorf("remove %q: draining runner: %w", id, err)
		}
	}
	r.mu.Lock()
	cur, ok := r.entryForLocked(id)
	if !ok {
		cur = e
	}
	if cur.State == registryStatePurged {
		// Tombstoned already (possibly by a crashed earlier attempt): no
		// rewrite; still ensure the tree is gone (RemoveAll of an absent
		// path is a no-op).
		r.mu.Unlock()
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("remove %q: tombstone present but deleting state tree: %w", id, err)
		}
		return nil
	}
	cur.State = registryStatePurged
	cur.UpdatedAt = time.Now().UTC()
	r.setEntryLocked(cur)
	// Persist the tombstone BEFORE deleting the tree: a crash between the two
	// leaves the project out of the live view with an orphan tree (safe:
	// nothing is lost, the tree is garbage); the reverse order would leave a
	// deleted tree with the project still "active" in the registry.
	if err := r.persistLocked(); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("remove %q: persisting registry: %w", id, err)
	}
	r.mu.Unlock()
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("remove %q: tombstone persisted but deleting state tree: %w (the tree may remain; delete it manually)", id, err)
	}
	return nil
}

// safePurgeTarget resolves the state tree purge will delete for id, using the
// exact resolution SelectProject uses (per-project state_dir, else
// <global state_dir>/<id>), and refuses every target that is not a safe
// project tree: the filesystem root, the registry root (or its ancestor), the
// process working directory (or its ancestor), the config file's directory
// (or its ancestor), or a relative state_dir that cannot be anchored to a
// real config path (cfg.Path unset — synthesized configs must never resolve
// deletions against the process cwd). Returns the absolute, cleaned target.
func safePurgeTarget(cfg Config, id string, e *RegistryEntry) (string, error) {
	sd := ""
	if e != nil {
		sd = e.StateDir
	}
	if sd == "" {
		for _, p := range cfg.Projects {
			if p.ID == id {
				sd = p.StateDir
				break
			}
		}
	}
	var target string
	if sd == "" {
		target = filepath.Join(cfg.StateDir, id)
	} else {
		for _, part := range strings.Split(filepath.ToSlash(sd), "/") {
			if part == ".." {
				return "", fmt.Errorf("unsafe state_dir %q for project %q", sd, id)
			}
		}
		if filepath.IsAbs(sd) {
			target = filepath.Clean(sd)
		} else if cfg.Path == "" {
			// No anchor: filepath.Dir("") would resolve against the process
			// cwd, which an operator did not choose. Refuse instead of
			// guessing (SelectProject has the same latent behavior, but a
			// runner only CREATES files there — purge DELETES, so it must
			// be explicit).
			return "", fmt.Errorf("cannot resolve relative state_dir %q for project %q without a config path; refusing to guess a deletion target", sd, id)
		} else {
			target = filepath.Join(filepath.Dir(cfg.Path), sd)
		}
	}
	target = filepath.Clean(target)
	if !filepath.IsAbs(target) {
		abs, err := filepath.Abs(target)
		if err != nil {
			return "", fmt.Errorf("resolving state tree for project %q: %w", id, err)
		}
		target = abs
	}
	if target == string(filepath.Separator) {
		return "", fmt.Errorf("refusing to delete the filesystem root")
	}
	// Guard 1: the registry root (global state dir) and everything above it.
	if root, err := filepath.Abs(cfg.StateDir); err == nil {
		root = filepath.Clean(root)
		if target == root || strings.HasPrefix(root, target+string(filepath.Separator)) {
			return "", fmt.Errorf("refusing to delete %s (it is or contains the registry root)", target)
		}
	}
	// Guard 2: the process working directory and everything above it — a
	// running process must never be deleted out from under its own feet.
	if cwd, err := os.Getwd(); err == nil {
		cwd = filepath.Clean(cwd)
		if target == cwd || strings.HasPrefix(cwd, target+string(filepath.Separator)) {
			return "", fmt.Errorf("refusing to delete %s (it is or contains the process working directory)", target)
		}
	}
	// Guard 3: the config file's directory and everything above it — the
	// operator's config.yaml must survive a per-project purge.
	if cfg.Path != "" {
		if confDir := filepath.Clean(filepath.Dir(cfg.Path)); confDir != "" {
			if target == confDir || strings.HasPrefix(confDir, target+string(filepath.Separator)) {
				return "", fmt.Errorf("refusing to delete %s (it is or contains the config file's directory)", target)
			}
		}
	}
	return target, nil
}

// cfgHasProjectLocked reports whether id is defined in the static config.
// Caller holds r.mu.
func (r *Registry) cfgHasProjectLocked(id string) bool {
	for _, p := range r.cfg.Projects {
		if p.ID == id {
			return true
		}
	}
	return false
}

// Update mutates a runtime-added project's definition (issue #23 AC-7): the
// merged view with the updated entry is validated (validateProjects) and
// materialized (SelectProject → finalizeModels) BEFORE writing; a rejected
// update leaves in-memory state and the file unchanged. Definitions for
// projects defined in config.yaml live in the YAML (explicit refusal). A
// running runner keeps its config snapshot until Stop+Start — the caller
// communicates that.
func (r *Registry) Update(id string, e RegistryEntry) error {
	id = strings.TrimSpace(id)
	r.mu.Lock()
	cur, ok := r.entryForLocked(id)
	inStatic := false
	for _, p := range r.cfg.Projects {
		if p.ID == id {
			inStatic = true
			break
		}
	}
	if !ok && !inStatic {
		r.mu.Unlock()
		return fmt.Errorf("unknown project %q", id)
	}
	if inStatic || cur.Origin == registryOriginConfig {
		r.mu.Unlock()
		return fmt.Errorf("project %q is defined in config.yaml; edit the YAML for definition changes (Stop/Start manage its lifecycle)", id)
	}
	if e.Repo != "" {
		cur.Repo = e.Repo
	}
	if e.Milestone != "" {
		cur.Milestone = e.Milestone
	}
	if e.Label != "" {
		cur.Label = e.Label
	}
	if e.Priority > 0 {
		cur.Priority = e.Priority
	}
	if e.StateDir != "" {
		cur.StateDir = e.StateDir
	}
	if e.CheckCommands != nil {
		cur.CheckCommands = e.CheckCommands
	}
	if e.AutoMerge != nil {
		cur.AutoMerge = e.AutoMerge
	}
	if e.Models != nil {
		cur.Models = e.Models
	}
	if e.MaxInferenceSessions > 0 {
		cur.MaxInferenceSessions = e.MaxInferenceSessions
	}
	view := mergeRegistry(r.cfg, r.entries)
	proj := projectFromEntry(cur)
	found := false
	for i := range view.Projects {
		if view.Projects[i].ID == id {
			view.Projects[i] = proj
			found = true
		}
	}
	if !found {
		view.Projects = append(view.Projects, proj)
	}
	if err := validateProjects(view); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("update %q: %w", id, err)
	}
	if _, err := view.SelectProject(id); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("update %q: %w", id, err)
	}
	cur.UpdatedAt = time.Now().UTC()
	r.setEntryLocked(cur)
	if err := r.persistLocked(); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("update %q: persisting registry: %w", id, err)
	}
	r.mu.Unlock()
	return nil
}

// persistLocked rewrites the durable file with the canonical entry set:
// one lifecycle-only record per static project (definition stays in YAML),
// full definition records for runtime-added projects, and purged tombstones.
// Orphaned config-origin records (the project left config.yaml) are dropped.
// Must be called holding r.mu.
func (r *Registry) persistLocked() error {
	r.fileSeen = true
	now := time.Now().UTC()
	file := RegistryFile{Version: registryFileVersion, Scheduler: r.scheduler, Entries: make([]RegistryEntry, 0, len(r.cfg.Projects)+len(r.entries))}
	seen := make(map[string]bool, len(r.cfg.Projects))
	for _, p := range r.cfg.Projects {
		e := RegistryEntry{ID: p.ID, Origin: registryOriginConfig, UpdatedAt: now}
		if cur, ok := r.entryForLocked(p.ID); ok {
			e.State = cur.State
			e.UpdatedAt = cur.UpdatedAt
			e.PriorityOverride = cur.PriorityOverride // lifecycle-adjacent: durable (#121)
		}
		file.Entries = append(file.Entries, redactEntry(e))
		seen[p.ID] = true
	}
	for _, e := range r.entries {
		if seen[e.ID] {
			continue
		}
		if e.State != registryStatePurged && e.Origin != registryOriginRuntime {
			continue // orphaned config-origin record: the project left config.yaml
		}
		file.Entries = append(file.Entries, redactEntry(e))
	}
	r.entries = file.Entries
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	return atomicBytes(r.path, append(data, '\n'))
}

// entryForLocked returns a copy of the durable entry for id. Caller holds r.mu.
func (r *Registry) entryForLocked(id string) (RegistryEntry, bool) {
	for _, e := range r.entries {
		if e.ID == id {
			return e, true
		}
	}
	return RegistryEntry{}, false
}

// setEntryLocked inserts or replaces the durable entry for e.ID.
// Caller holds r.mu.
func (r *Registry) setEntryLocked(e RegistryEntry) {
	for i := range r.entries {
		if r.entries[i].ID == e.ID {
			r.entries[i] = e
			return
		}
	}
	r.entries = append(r.entries, e)
}

// redactEntry strips literal api_key values from entry model profiles
// (issue #23 security invariance: registry.json must never carry
// credentials). Environment references (${VAR}) are kept: they are not
// secrets. rawAPIKey is unexported and never serialized.
func redactEntry(e RegistryEntry) RegistryEntry {
	if len(e.Models) == 0 {
		return e
	}
	models := make(map[string]ModelProfile, len(e.Models))
	for role, m := range e.Models {
		m.APIKey = redactAPIKey(m.APIKey)
		if m.Fallback != nil {
			fb := *m.Fallback
			fb.APIKey = redactAPIKey(fb.APIKey)
			m.Fallback = &fb
		}
		models[role] = m
	}
	e.Models = models
	return e
}

// redactAPIKey keeps environment references and drops literal keys.
func redactAPIKey(v string) string {
	if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
		return v
	}
	return ""
}

// AcquireRegistryLock opens and exclusively (non-blockingly) locks
// <state_dir>/supervisor.lock so a CLI registry mutation can never interleave
// with a running supervisor (issue #23, plan §6). The caller closes the
// returned file to release.
func AcquireRegistryLock(cfg Config) (*os.File, error) {
	// Container state_dir resolution/guard (issue #150): validate the lock
	// target BEFORE mkdir/lock acquisition. Identity for native configs.
	resolved, err := ResolveStateDir(cfg)
	if err != nil {
		return nil, err
	}
	cfg.StateDir = resolved
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(cfg.StateDir, "supervisor.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("unsafe concurrent control: another supervisor instance holds the registry lock for %s and no coordination backend is configured — standalone mode permits exactly one instance per bot token (enable coordination.mode: distributed with a shared store to coordinate multiple hosts): %w", cfg.StateDir, err)
	}
	return f, nil
}
