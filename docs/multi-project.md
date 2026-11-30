# Multi-Project Configuration Registry (Issue #18)

Autopilot supports a backward-compatible multi-project configuration registry.
One `config.yaml` can define multiple independent projects, each with its own
repository, milestone, label, state directory, check commands, merge policy,
and model overrides.

## Key Constraint

**One supervisor process runs one project at a time.** This issue changes
configuration only — it does not provide concurrent execution. Per-project
state isolation and scheduling arrive in later issues.

## Schema Overview

```yaml
version: 1            # optional; absent = 1; only 1 is supported

# Legacy single-project scalars (global defaults in multi mode)
repo: ""              # MUST be empty in multi mode
milestone: ""
label: ""
state_dir: ./autopilot-state

projects:             # absent/empty = legacy mode
  - id: alpha
    repo: owner/alpha
    # ... see per-project fields below

inference:
  backends:           # named endpoints referenced by project model profiles
    - name: mac-studio
      provider: omlx
      base_url: https://mac-studio:8000/v1
      api_key: "${OMLX_API_KEY}"

workers:
  max_parallel: 1     # validated, stored, NOT enforced yet
```

## Mode Rules

| Condition | Mode | Behavior |
|-----------|------|----------|
| `projects` absent/empty | **Legacy** | Exact current behavior. Top-level scalars define the single project. |
| `projects` non-empty | **Multi** | Top-level `repo` must be empty. `manual_repo`/`manual_milestone` rejected. Top-level scalars act as global defaults. |

## Per-Project Fields

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| `id` | string | **required** | Stable alias `[A-Za-z0-9_-]+`; unique, case-sensitive |
| `repo` | string | **required** | `owner/name` format |
| `milestone` | string | inherit global | `""` = inherit |
| `label` | string | inherit global | `""` = inherit |
| `priority` | int | 0 | `>= 0`; stored, not used for scheduling yet |
| `enabled` | bool | `true` | `false` = paused; excluded from auto-selection |
| `state_dir` | string | `<global state_dir>/<id>` | Relative to config dir |
| `check_commands` | []string | inherit global | Empty list = inherit |
| `auto_merge` | bool | inherit global | `null`/absent = inherit |
| `models` | map | inherit global | Per-role override; absent roles inherit |

## Resolution Order

Per project, field-by-field:

1. **Explicit project field** (non-zero / non-nil / non-empty)
2. **Global default** (top-level scalar in the same file)
3. **Built-in default** (existing `ReadConfig` defaults, e.g. `poll_seconds: 60`)

### Model Merge

Per-role: a project model entry wins **wholesale** for that role. Roles absent
in the project inherit the global profile. `triage`/`verify` inheritance rules
and the platform guard (`validateModelsForPlatform`) run **after** merge, on
the effective config.

### Backend References

A project model profile can reference a named backend from `inference.backends`:

```yaml
models:
  plan:
    backend: mac-studio
    id: Qwen3.8-27B-4bit
    thinking: high
```

This fills `provider`, `base_url`, and `api_key` from the backend entry.
A profile **cannot** mix `backend:` with an explicit `provider` or `base_url`
(ambiguity is a config bug → error).

### State Directory

Per-project `state_dir` defaults to `<global state_dir>/<id>`. Per-project
worktree (`<state_dir>/worktrees`) and `supervisor.lock`/`state.json` are
therefore isolated per project.

## Project Selection

```bash
# Explicit selection
pi-autopilot run -config config.yaml -project alpha

# Auto-selection (exactly one enabled project)
pi-autopilot run -config config.yaml

# Error: multiple enabled projects, no -project
pi-autopilot run -config config.yaml
# → "multiple enabled projects (alpha, beta); use -project to select one"
```

## Validation Rules

All validation is fail-close at `ReadConfig`. Each error names the offending
project id / key.

| Rule | Error |
|------|-------|
| `version` present and ≠ 1 | `unsupported schema version N: only 1 is supported` |
| Duplicate `projects[].id` (case-sensitive) | `duplicate project id %q` |
| Duplicate repo across projects (case-insensitive) | `duplicate repository target owner/name (projects %q and %q)` |
| Duplicate per-project `state_dir` after `filepath.Abs(Clean)` | `duplicate work directory ...` |
| One project's `state_dir` is a parent/child of another's | `work directories must not nest` |
| `state_dir` containing `..` segments | `unsafe state_dir %q` |
| `backend:` referencing a missing `inference.backends` name | `project %q model %q references missing backend %q` |
| Duplicate `inference.backends` name | `duplicate backend %q` |
| Project model `id` not in `allowed_models` | existing message, prefixed with project id |
| `projects` non-empty + top-level `repo` non-empty | `cannot set both repo and projects` |
| `manual_repo`/`manual_milestone` set with `projects` | `manual mode is not supported in multi-project configs` |
| Project `repo` malformed | `project %q: repo must be owner/repo` |
| `workers.max_parallel` < 0 | `workers.max_parallel must be >= 0` |
| Unknown top-level key | unchanged — `KnownFields(true)` still rejects typos |

## Migration Semantics

A legacy config (no `projects`) is adapted in memory to exactly one implicit
project. The YAML file is **never** rewritten. The implicit project keeps the
identical `state_dir`, so saved runs load without data loss.

## Single Supervisor Contract

- One supervisor process = one project.
- Selection is explicit (`-project <id>`) or automatic only when the enabled
  set is unambiguous (exactly one enabled project).
- Never "run the first one".
- Per-project state: `<state_dir>/worktrees/`, `<state_dir>/state.json`,
  `<state_dir>/supervisor.lock`, `<state_dir>/pi/agent/`, `<state_dir>/artifacts/`.
