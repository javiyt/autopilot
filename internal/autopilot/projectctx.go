package autopilot

import (
	"path/filepath"
)

// ProjectCtx is the immutable per-project identity and configuration snapshot
// for one project runner (issue #19, AC-7). It is value-typed and carries no
// setters: a runner reads its repository, state tree, models and checks only
// from this context, never from a shared mutable Config. The Supervisor builds
// one ProjectCtx per enabled project from the materialized effective Config
// (SelectProject) and hands it to the runner at construction.
//
// Isolation guarantee (AC-1): every path field is rooted at the project's own
// StateDir, so two projects with the same issue number never share files,
// state, logs or commands. Returning the context by value (projectCtx) makes
// the immutability visible to callers: a copy cannot be mutated by a sibling.
type ProjectCtx struct {
	ID              string // project id, "" in legacy single-project mode
	Repo            string // owner/repo
	Milestone       string
	Label           string
	StateDir        string // per-project state tree root
	CheckoutDir     string // <StateDir>/worktrees (per-issue checkouts live below)
	ArtifactsDir    string // <StateDir>/artifacts
	SessionsDir     string // <StateDir>/sessions
	AutoMerge       bool
	MaxStageRetries int
	PollSeconds     int
	// Priority is the project's ordering weight (issue #19). The Supervisor
	// uses it to tie-break the work pool; the shared BackendPool (issue #20)
	// uses it to order waiters on a saturated backend (higher first).
	Priority int
}

// BuildProjectCtx derives the immutable per-project context from a
// materialized effective Config. Legacy (no registry) yields ID "" and the
// top-level repo; multi mode yields the selected project's identity. The
// context is a value: callers receive a copy they cannot use to rewrite the
// runner's identity.
func BuildProjectCtx(cfg Config) ProjectCtx {
	return ProjectCtx{
		ID:              cfg.SelectedProjectID,
		Repo:            cfg.Repo,
		Milestone:       cfg.Milestone,
		Label:           cfg.Label,
		StateDir:        cfg.StateDir,
		CheckoutDir:     filepath.Join(cfg.StateDir, "worktrees"),
		ArtifactsDir:    filepath.Join(cfg.StateDir, "artifacts"),
		SessionsDir:     filepath.Join(cfg.StateDir, "sessions"),
		AutoMerge:       cfg.AutoMerge,
		MaxStageRetries: cfg.MaxStageRetries,
		PollSeconds:     cfg.PollSeconds,
		Priority:        priorityOf(cfg),
	}
}
