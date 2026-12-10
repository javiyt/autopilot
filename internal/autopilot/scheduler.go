package autopilot

// Priority-drain repository scheduling (issue #117, extends #18/#20):
// an OPT-IN scheduler strategy that drains one repository at a time in a
// deterministic priority order, designed for a single Raspberry Pi
// supervisor. The default/legacy configuration is untouched: absent
// `scheduler:` the Supervisor behaves exactly as before (parallel runners
// bounded by workers.max_parallel).
//
// Conventions (documented in docs/multi-project.md):
//   - priority: LOWER integer means HIGHER priority (issue #117). An absent
//     priority is 0 (the Go zero value of projects[].priority) — backward
//     compatible and deterministic.
//   - Ties are broken by STABLE REGISTRY ORDER: the order of the ids handed
//     to the scheduler (config order for config projects; runtime-added
//     projects append, so reordering the registry never changes tie results
//     silently).
//
// The planner below is pure Go and fully deterministic: no LLM ever chooses
// a repository. Enforcement lives in the Supervisor (one active project
// runner at a time), which is why the cap covers ALL automated issue work —
// Pi sessions, local checks and handoffs alike — not just inference.

import (
	"fmt"
	"sort"
	"time"
)

// Scheduler strategy values.
const (
	// SchedulerParallel is the default/legacy strategy: independent projects
	// run in parallel, bounded by workers.max_parallel.
	SchedulerParallel = "parallel"
	// SchedulerPriorityDrain drains one project at a time in priority order.
	SchedulerPriorityDrain = "priority_drain"
)

// Default drain polling policy (seconds). Bounded so a misconfigured install
// can never stall scheduling for days or spin hot.
const (
	defaultDrainIntervalSeconds    = 30
	defaultDrainIdleSeconds        = 300
	defaultDrainFailureBackoffSecs = 60
	maxSchedulerPollSeconds        = 86400
)

// SchedulerConfig is the `scheduler:` section. Absent = legacy parallel
// scheduling (byte-identical behavior).
type SchedulerConfig struct {
	// Strategy is "" (legacy/default), "parallel" or "priority_drain".
	Strategy string `yaml:"strategy"`
	// MaxActiveProjects bounds concurrent automated issue work. Only valid
	// (and required to be exactly 1, or absent) with strategy priority_drain.
	MaxActiveProjects int `yaml:"max_active_projects"`
	// Preemption is opt-in and default-off: a strictly higher-priority
	// project may take the drain slot from the current holder at the next
	// scheduler checkpoint. The preempted project keeps its durable state and
	// resumes when the slot comes back around.
	Preemption SchedulerPreemption `yaml:"preemption"`
	// RepairPreemption is opt-in and default-off (issue #120): an open
	// main-health incident (#75) hands the drain slot to its OWNING project
	// at the next safe boundary, even when that project ranks lower. The
	// handoff uses the same safe release path as any other switch (never
	// mid-commit/push/merge); explicit operator pause is never bypassed and
	// budget/provider gates stay enforced inside the runner.
	RepairPreemption bool `yaml:"repair_preemption"`
	// Poll configures bounded polling, idle polling and transient-failure
	// backoff of the drain watcher.
	Poll SchedulerPoll `yaml:"poll"`
	// SkipBlocked toggles blocked-project skipping (default true under
	// priority_drain): a paused/blocked project yields the slot instead of
	// stalling the whole registry. When false the holder keeps the slot even
	// while blocked.
	SkipBlocked *bool `yaml:"skip_blocked"`
}

// SchedulerPreemption is the opt-in preemption policy.
type SchedulerPreemption struct {
	Enabled bool `yaml:"enabled"`
}

// SchedulerPoll holds the drain watcher's intervals in seconds. Zero = the
// documented default.
type SchedulerPoll struct {
	// IntervalSeconds bounds how often the drain watcher re-evaluates the
	// active project (default 30).
	IntervalSeconds int `yaml:"interval_seconds"`
	// IdleIntervalSeconds is how long a project must stay idle (no assigned
	// issue) before the slot moves to the next project in drain order
	// (default 300). It doubles as the idle polling period when no project
	// has work.
	IdleIntervalSeconds int `yaml:"idle_interval_seconds"`
	// FailureBackoffSeconds delays handing the slot to the next project
	// after a holder exits abnormally (transient-failure backoff, default
	// 60).
	FailureBackoffSeconds int `yaml:"failure_backoff_seconds"`
}

// drainInterval resolves the watcher check interval.
func (p SchedulerPoll) drainInterval() time.Duration {
	if p.IntervalSeconds > 0 {
		return time.Duration(p.IntervalSeconds) * time.Second
	}
	return defaultDrainIntervalSeconds * time.Second
}

// drainIdle resolves the idle-release / idle-poll period.
func (p SchedulerPoll) drainIdle() time.Duration {
	if p.IdleIntervalSeconds > 0 {
		return time.Duration(p.IdleIntervalSeconds) * time.Second
	}
	return defaultDrainIdleSeconds * time.Second
}

// drainBackoff resolves the transient-failure backoff.
func (p SchedulerPoll) drainBackoff() time.Duration {
	if p.FailureBackoffSeconds > 0 {
		return time.Duration(p.FailureBackoffSeconds) * time.Second
	}
	return defaultDrainFailureBackoffSecs * time.Second
}

// drainEnabled reports whether priority-drain scheduling is on.
func (s SchedulerConfig) drainEnabled() bool { return s.Strategy == SchedulerPriorityDrain }

// drainSkipBlocked resolves the blocked-project skip policy (default true
// under priority_drain).
func (s SchedulerConfig) drainSkipBlocked() bool {
	if s.SkipBlocked == nil {
		return true
	}
	return *s.SkipBlocked
}

// validateScheduler enforces the load-time rules:
//   - strategy must be "", "parallel" or "priority_drain";
//   - priority_drain requires a project registry and rejects any
//     max_active_projects other than 1 (absent = 1);
//   - max_active_projects is rejected outside priority_drain (contradictory
//     limit);
//   - workers.max_parallel > 1 contradicts priority_drain;
//   - preemption is only meaningful under priority_drain;
//   - poll durations must be within (0, maxSchedulerPollSeconds].
func validateScheduler(cfg Config) error {
	switch cfg.Scheduler.Strategy {
	case "", SchedulerParallel:
	case SchedulerPriorityDrain:
	default:
		return fmt.Errorf("scheduler.strategy %q is not supported (use %q or %q)", cfg.Scheduler.Strategy, SchedulerParallel, SchedulerPriorityDrain)
	}
	drain := cfg.Scheduler.drainEnabled()
	if !drain {
		if cfg.Scheduler.MaxActiveProjects != 0 {
			return fmt.Errorf("scheduler.max_active_projects is only valid with strategy %q (scheduler.strategy is %q)", SchedulerPriorityDrain, cfg.Scheduler.Strategy)
		}
		if cfg.Scheduler.Preemption.Enabled {
			return fmt.Errorf("scheduler.preemption is only valid with strategy %q", SchedulerPriorityDrain)
		}
		if cfg.Scheduler.RepairPreemption {
			return fmt.Errorf("scheduler.repair_preemption is only valid with strategy %q", SchedulerPriorityDrain)
		}
		return nil
	}
	if len(cfg.Projects) == 0 {
		return fmt.Errorf("scheduler.strategy %q requires a projects registry", SchedulerPriorityDrain)
	}
	if cfg.Coordination.Enabled() {
		// Issue #119: the exclusive execution lease is single-host by design
		// (the registry lock allows one supervisor per registry root). A
		// multi-host topology is REFUSED instead of being guarded by local
		// locks across machines; use coordination.mode: distributed (#24)
		// without drain scheduling for multiple instances.
		return fmt.Errorf("scheduler.strategy %q supports a single-host supervisor: coordination.mode %q (multi-instance) is not supported with drain scheduling (remove one of the two)", SchedulerPriorityDrain, "distributed")
	}
	if cfg.Scheduler.MaxActiveProjects != 0 && cfg.Scheduler.MaxActiveProjects != 1 {
		return fmt.Errorf("scheduler.max_active_projects must be 1 with strategy %q (got %d)", SchedulerPriorityDrain, cfg.Scheduler.MaxActiveProjects)
	}
	if cfg.Workers.MaxParallel > 1 {
		return fmt.Errorf("workers.max_parallel %d contradicts scheduler.strategy %q: drain scheduling allows exactly one active project (remove the workers limit or drop the strategy)", cfg.Workers.MaxParallel, SchedulerPriorityDrain)
	}
	for name, v := range map[string]int{
		"scheduler.poll.interval_seconds":        cfg.Scheduler.Poll.IntervalSeconds,
		"scheduler.poll.idle_interval_seconds":   cfg.Scheduler.Poll.IdleIntervalSeconds,
		"scheduler.poll.failure_backoff_seconds": cfg.Scheduler.Poll.FailureBackoffSeconds,
	} {
		if v < 0 || v > maxSchedulerPollSeconds {
			return fmt.Errorf("%s must be within 1..%d seconds (0 = default, got %d)", name, maxSchedulerPollSeconds, v)
		}
	}
	return nil
}

// DrainStatus is what the Supervisor observes about a project's runner.
type DrainStatus int

const (
	// DrainActive: the project is doing automated issue work.
	DrainActive DrainStatus = iota
	// DrainIdle: no assigned issue and the project is waiting for work.
	DrainIdle
	// DrainBlocked: the project is paused or blocked — a blocked-project
	// yield candidate (when scheduler.poll skip policy allows).
	DrainBlocked
)

// drainPlanner is the pure, deterministic drain-order policy. It holds no
// locks: the Supervisor calls it under its own launchMu.
type drainPlanner struct {
	order       []string
	skip        map[string]bool
	idleSince   map[string]time.Time
	idleRelease time.Duration
	skipBlocked bool
}

func newDrainPlanner(order []string, idleRelease time.Duration, skipBlocked bool) *drainPlanner {
	return &drainPlanner{
		order:       order,
		skip:        map[string]bool{},
		idleSince:   map[string]time.Time{},
		idleRelease: idleRelease,
		skipBlocked: skipBlocked,
	}
}

// DrainOrder returns ids in priority-drain order: priority ASCENDING (lower
// integer = higher priority, issue #117), ties broken by the given stable
// order (registry order). The sort is stable, so equal priorities keep
// registry order deterministically. An absent priority is the zero value (0)
// supplied by the caller's priority function.
func DrainOrder(ids []string, priority func(id string) int) []string {
	type entry struct {
		id string
		pr int
	}
	es := make([]entry, 0, len(ids))
	for _, id := range ids {
		es = append(es, entry{id: id, pr: priority(id)})
	}
	sort.SliceStable(es, func(i, j int) bool { return es[i].pr < es[j].pr })
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.id
	}
	return out
}

// Candidate returns the next project to run: the first un-skipped id in
// drain order. "" means nothing is eligible (idle polling).
func (p *drainPlanner) Candidate() string {
	for _, id := range p.order {
		if !p.skip[id] {
			return id
		}
	}
	return ""
}

// Other returns an un-skipped candidate id other than holder (the next
// project the slot would move to), or "".
func (p *drainPlanner) Other(holder string) string {
	for _, id := range p.order {
		if id != holder && !p.skip[id] {
			return id
		}
	}
	return ""
}

// NextAfter returns the next project to hold the slot after holder released
// it: the first un-skipped id after holder in circular drain order
// (rotation), so an idle holder is not immediately re-selected — every
// project gets the slot in turn while the registry is idle. "" means
// holder is the only candidate (caller should reset the pass and fall back
// to Candidate).
func (p *drainPlanner) NextAfter(holder string) string {
	idx := -1
	for i, id := range p.order {
		if id == holder {
			idx = i
			break
		}
	}
	if idx < 0 {
		return p.Candidate()
	}
	n := len(p.order)
	for i := 1; i <= n; i++ {
		id := p.order[(idx+i)%n]
		if id != holder && !p.skip[id] {
			return id
		}
	}
	return ""
}

// HigherPriority returns an un-skipped candidate strictly ahead of holder in
// drain order (a preemption target), or "".
func (p *drainPlanner) HigherPriority(holder string) string {
	holderIdx := -1
	for i, id := range p.order {
		if id == holder {
			holderIdx = i
			break
		}
	}
	if holderIdx < 0 {
		return ""
	}
	for _, id := range p.order[:holderIdx] {
		if !p.skip[id] {
			return id
		}
	}
	return ""
}

// Observe records the holder's status at now and reports whether the slot
// should move to another project. A release is only ever recommended when
// ANOTHER eligible project exists (Other != "") — a lone project keeps the
// slot even while idle, so drain mode never churns a single-project
// registry.
func (p *drainPlanner) Observe(holder string, st DrainStatus, now time.Time) bool {
	other := p.Other(holder)
	switch st {
	case DrainBlocked:
		if p.skipBlocked && other != "" {
			return true
		}
		delete(p.idleSince, holder)
		return false
	case DrainIdle:
		if _, seen := p.idleSince[holder]; !seen {
			p.idleSince[holder] = now
			return false
		}
		if other != "" && now.Sub(p.idleSince[holder]) >= p.idleRelease {
			return true
		}
		return false
	default: // DrainActive
		delete(p.idleSince, holder)
		return false
	}
}

// MarkFailed records an abnormally-exited holder: under the skip-blocked
// policy it is skipped for the remainder of this pass (the caller gates the
// next start with the failure backoff).
func (p *drainPlanner) MarkFailed(holder string) {
	if p.skipBlocked {
		p.skip[holder] = true
	}
	delete(p.idleSince, holder)
}

// Hold records that the holder still has work (issue #120): the idle clock
// restarts, so a project whose queue was just re-checked and still has
// confirmed runnable work is never rotated out while it can advance.
func (p *drainPlanner) Hold(holder string) {
	delete(p.idleSince, holder)
}

// ResetSkipsIfExhausted starts a fresh pass when every project is skipped
// (idle polling cycles): the next pass retries all projects, so a transiently
// failing project is never permanently starved. It reports whether a reset
// happened.
func (p *drainPlanner) ResetSkipsIfExhausted() bool {
	if len(p.skip) == 0 {
		return false
	}
	if p.Candidate() != "" {
		return false
	}
	p.skip = map[string]bool{}
	return true
}

// drainPriorities maps project ids to their configured priority (absent =
// 0, backward compatible).
func drainPriorities(cfg Config) func(string) int {
	return func(id string) int {
		for _, p := range cfg.Projects {
			if p.ID == id {
				return p.Priority
			}
		}
		return 0
	}
}

// DrainStatus reports the project's scheduling status for the drain watcher
// (issue #117): a paused or blocked project is blocked; a project with no
// assigned issue waiting for work is idle; everything else is active. The
// watcher only ever OBSERVES this — scheduling decisions stay in the
// Supervisor and no LLM is involved.
func (a *App) DrainStatus() DrainStatus {
	s := a.snapshot()
	if s.Paused || s.Phase == "blocked" {
		return DrainBlocked
	}
	if s.Issue.Number == 0 && (s.Phase == "no_work" || s.Phase == "waiting_for_start") {
		return DrainIdle
	}
	return DrainActive
}
