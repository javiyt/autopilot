package autopilot

// Supervisor-level exclusive repository execution lease (issue #119).
//
// Priority-drain scheduling (issue #117) enforces ONE active project at a
// time in process memory. This lease makes that exclusivity DURABLE and
// FENCED: a single JSON record at <global state dir>/exec_lease.json names
// the owner project, its issue/run, the current stage, the documented
// checkpoint it may safely release from, its pending work and the last
// switch reason. Every mutation of the record runs under a sibling flock
// and publishes through an atomic rename, so a crash never leaves a torn
// record.
//
// Relationship to the other leases:
//   - the Pi-session/backend pool (#20) bounds concurrent inference sessions;
//   - the coordination issue leases (#24) serialize one repo/issue ACROSS
//     instances on a shared store;
//   - THIS lease serializes the whole delivery pipeline of ONE repository
//     (deterministic steps, issue stages and repair agents included) inside
//     the single supervisor. Read-only monitoring (queue probes, CI
//     watchdogs) is not covered and may run concurrently.
//
// Drain scheduling is single-host by construction (the registry lock already
// allows one supervisor per registry root); a multi-host topology is refused
// at config load instead of being guarded by local locks (see
// validateScheduler). Cross-instance deployments use coordination.mode:
// distributed (#24), which does not allow priority_drain.
//
// Lifecycle rules (issue #119 acceptance criteria):
//   - A lease is held while its project is runnable; the epoch is a fencing
//     token that strictly increases on every acquisition, and Verify is
//     re-checked before irreversible operations (publish/merge gates).
//   - Release is only accepted from a DOCUMENTED durable checkpoint or an
//     external wait (below) — an arbitrary release is a programming error.
//   - A held lease blocks acquisition by any other project (Acquire fails
//     with *ExecLeaseBusyError): a new project is never claimed while the
//     previous one still has a mutating worker or recovery agent running.
//     The Supervisor only ever calls Acquire once the previous runner's
//     Work goroutine has returned (state saved, subprocesses stopped).
//   - Reconcile frees a stale hold left by a crashed process. The record it
//     returns names the abandoned project, issue, stage and pending work so
//     the restart can reconcile external GitHub effects before resuming;
//     worktrees, untracked files, artifacts and retry counters are never
//     touched by the lease itself.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// execLeaseFileName is the durable record inside the global state dir.
const execLeaseFileName = "exec_lease.json"

// execLeaseLockWait bounds how long a record mutation waits for the record
// flock (same reasoning as the coordination store: a healthy local disk
// releases in milliseconds; a long wait means a stuck writer).
const execLeaseLockWait = 5 * time.Second

// Documented durable checkpoints (release sources). A release is only
// accepted from one of these or with an external wait below:
//   - ExecCheckpointIssueBoundary: the holder was handed off at an issue
//     boundary (preemption or operator stop) — no commit/push/merge was
//     in flight; durable state was saved by the runner.
//   - ExecCheckpointDrained: the holder ran out of eligible work (idle
//     release); its queue was re-checked before the slot moved.
//   - ExecCheckpointBlocked: the holder is paused/blocked under the
//     skip-blocked policy and yields for the remainder of the pass.
//   - ExecCheckpointShutdown: the supervisor is shutting down after every
//     mutating worker returned (bounded cancellation, state persisted).
//   - ExecCheckpointCrash: the holder's Work goroutine exited abnormally;
//     the supervisor releases only after the worker is gone, and the next
//     holder reconciles external GitHub effects before resuming.
//   - ExecCheckpointRestartReconcile: a crashed process left the lease
//     held; Reconcile frees it at startup (no mutating worker can exist in
//     a fresh process).
const (
	ExecCheckpointIssueBoundary    = "issue_boundary"
	ExecCheckpointDrained          = "drained"
	ExecCheckpointBlocked          = "blocked"
	ExecCheckpointShutdown         = "shutdown"
	ExecCheckpointCrash            = "crash"
	ExecCheckpointRestartReconcile = "restart_reconcile"
	// ExecCheckpointOperator (issue #121): the operator switched the scheduler
	// mode out of exclusive drain (e.g. /scheduler parallel). Every mutating
	// worker has been requested to stop at its next checkpoint; the release
	// happens only after they returned.
	ExecCheckpointOperator = "operator"
)

// Documented durable external waits. A lease released with one of these is
// waiting on something OUTSIDE this process; reacquisition happens with the
// same project (the runner resumes from its durable state, re-checking
// GitHub before continuing or merging).
const (
	ExecWaitNone   = ""
	ExecWaitCI     = "ci"     // durable CI run in flight
	ExecWaitManual = "manual" // manual approval / operator gate
	ExecWaitReview = "review" // external review wait
	ExecWaitBudget = "budget" // shared budget exhausted
)

// validExecWait reports whether wait is a documented external wait.
func validExecWait(wait string) bool {
	switch wait {
	case ExecWaitNone, ExecWaitCI, ExecWaitManual, ExecWaitReview, ExecWaitBudget:
		return true
	}
	return false
}

// validExecCheckpoint reports whether checkpoint is a documented durable
// checkpoint.
func validExecCheckpoint(checkpoint string) bool {
	switch checkpoint {
	case ExecCheckpointIssueBoundary, ExecCheckpointDrained, ExecCheckpointBlocked,
		ExecCheckpointShutdown, ExecCheckpointCrash, ExecCheckpointRestartReconcile,
		ExecCheckpointOperator:
		return true
	}
	return false
}

// ExecLeaseRecord is the durable exclusive-execution-lease record. Active
// distinguishes a held lease (Active=true) from a freed one: a freed record
// keeps the last holder, checkpoint and timestamps for observability while
// Epoch stays at its last value so the next acquisition strictly increases
// the fence.
type ExecLeaseRecord struct {
	Project    string    `json:"project,omitempty"`    // owner project id
	Owner      string    `json:"owner,omitempty"`      // supervisor identity (host)
	Epoch      uint64    `json:"epoch,omitempty"`      // fencing token: +1 per acquisition
	Active     bool      `json:"active,omitempty"`     // false = free
	Issue      int       `json:"issue,omitempty"`      // active issue number (0 = unassigned)
	RunID      string    `json:"run_id,omitempty"`     // durable per-issue run id
	Stage      string    `json:"stage,omitempty"`      // current stage/phase
	Checkpoint string    `json:"checkpoint,omitempty"` // last documented checkpoint
	Pending    []string  `json:"pending,omitempty"`    // pending work (queue issue numbers)
	Reason     string    `json:"reason,omitempty"`     // last acquire/release/switch reason
	Wait       string    `json:"wait,omitempty"`       // durable external wait ("" = none)
	AcquiredAt time.Time `json:"acquired_at,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitempty"`
}

// ErrExecLeaseLost signals that the caller no longer holds the exclusive
// execution lease (freed, taken over, or the epoch is stale). Callers fence
// exactly like a coordination lease loss: no irreversible operation.
var ErrExecLeaseLost = errors.New("execution lease lost (fenced)")

// ExecLeaseBusyError reports that another project holds the exclusive
// execution lease: the supervisor must not claim a slot for a different
// project until the holder's mutating workers stopped and it released.
type ExecLeaseBusyError struct {
	Project string
	Owner   string
	Epoch   uint64
	Updated time.Time
}

func (e *ExecLeaseBusyError) Error() string {
	return fmt.Sprintf("execution lease is held by project %q (owner=%s epoch=%d since %s)", e.Project, e.Owner, e.Epoch, e.Updated.UTC().Format(time.RFC3339))
}

// ExecLease is the in-process handle over the durable record. Every
// operation runs under mu plus the record flock, so concurrent workers
// (drain watcher, runner fence hooks, shutdown) serialize cleanly.
type ExecLease struct {
	path  string
	owner string
	mu    sync.Mutex
}

// NewExecLease binds a lease to the global state dir and the supervisor
// identity recorded in Owner (metadata only — never a secret).
func NewExecLease(stateDir, owner string) *ExecLease {
	return &ExecLease{path: filepath.Join(stateDir, execLeaseFileName), owner: owner}
}

// Path returns the durable record path.
func (l *ExecLease) Path() string { return l.path }

func (l *ExecLease) lockPath() string { return l.path[:len(l.path)-len(".json")] + ".lock" }

// lock takes the record flock with a bounded wait (mirrors the coordination
// store: LOCK_NB + deadline, never an unbounded blocking flock).
func (l *ExecLease) lock(ctx context.Context) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(l.path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(l.lockPath(), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("exec lease lock: %w", err)
	}
	deadline := time.Now().Add(execLeaseLockWait)
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return f, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("exec lease lock busy for %s (a writer is stuck)", execLeaseLockWait)
		}
		if err := wait(ctx, 50*time.Millisecond); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
}

// read returns the current record. A corrupt record fails loudly (it must
// never silently free the lease); a missing record is the zero value.
func (l *ExecLease) read() (ExecLeaseRecord, error) {
	data, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return ExecLeaseRecord{}, nil
	}
	if err != nil {
		return ExecLeaseRecord{}, fmt.Errorf("exec lease %s: %w", l.path, err)
	}
	var rec ExecLeaseRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return ExecLeaseRecord{}, fmt.Errorf("exec lease %s: corrupt record: %w", l.path, err)
	}
	return rec, nil
}

func (l *ExecLease) write(rec ExecLeaseRecord) error {
	rec.UpdatedAt = time.Now().UTC()
	return atomicJSON(l.path, rec)
}

// Current returns the record without mutating it (status/doctor views).
func (l *ExecLease) Current() (ExecLeaseRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.read()
}

// Held reports whether a project actively holds the lease.
func (l *ExecLease) Held() (bool, string, error) {
	rec, err := l.Current()
	if err != nil {
		return false, "", err
	}
	return rec.Active, rec.Project, nil
}

// Acquire claims the lease for project and returns the new fencing epoch
// (strictly greater than the last one). A live hold by ANOTHER project is
// refused with *ExecLeaseBusyError — the supervisor must stop the holder's
// mutating workers and release first. Re-acquiring a free record keeps the
// monotonic epoch (never resets), so a stale worker from a previous
// acquisition can never pass Verify.
func (l *ExecLease) Acquire(ctx context.Context, project, reason string) (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.lock(ctx)
	if err != nil {
		return 0, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	defer f.Close()
	rec, err := l.read()
	if err != nil {
		return 0, err
	}
	if rec.Active && rec.Project != project {
		return 0, &ExecLeaseBusyError{Project: rec.Project, Owner: rec.Owner, Epoch: rec.Epoch, Updated: rec.UpdatedAt}
	}
	rec.Project = project
	rec.Owner = l.owner
	rec.Epoch++
	rec.Active = true
	rec.Issue, rec.RunID, rec.Stage = 0, "", ""
	rec.Pending = nil
	rec.Checkpoint, rec.Wait = "", ""
	rec.Reason = reason
	rec.AcquiredAt = time.Now().UTC()
	if err := l.write(rec); err != nil {
		return 0, fmt.Errorf("exec lease acquire: %w", err)
	}
	return rec.Epoch, nil
}

// Update refreshes the holder's issue/run/stage/pending fields. It is
// fenced: a stale project/epoch (taken over, freed or reconciled) fails
// with ErrExecLeaseLost and writes nothing. A nil pending leaves the
// recorded pending work untouched; a non-nil value replaces it.
func (l *ExecLease) Update(ctx context.Context, project string, epoch uint64, issue int, runID, stage string, pending []string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.lock(ctx)
	if err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	defer f.Close()
	rec, err := l.read()
	if err != nil {
		return err
	}
	if !rec.Active || rec.Project != project || rec.Epoch != epoch {
		return fmt.Errorf("%w: update by %s@epoch%d does not match holder %s@epoch%d", ErrExecLeaseLost, project, epoch, rec.Project, rec.Epoch)
	}
	if issue != 0 {
		rec.Issue = issue
	}
	if runID != "" {
		rec.RunID = runID
	}
	if stage != "" {
		rec.Stage = stage
	}
	if pending != nil {
		rec.Pending = pending
	}
	if err := l.write(rec); err != nil {
		return fmt.Errorf("exec lease update: %w", err)
	}
	return nil
}

// SetWait records a durable external wait for the holder ("" clears it).
// Only documented waits are accepted; fenced like Update.
func (l *ExecLease) SetWait(ctx context.Context, project string, epoch uint64, wait string) error {
	if !validExecWait(wait) {
		return fmt.Errorf("exec lease: %q is not a documented external wait", wait)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.lock(ctx)
	if err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	defer f.Close()
	rec, err := l.read()
	if err != nil {
		return err
	}
	if !rec.Active || rec.Project != project || rec.Epoch != epoch {
		return fmt.Errorf("%w: wait update by %s@epoch%d does not match holder %s@epoch%d", ErrExecLeaseLost, project, epoch, rec.Project, rec.Epoch)
	}
	rec.Wait = wait
	if err := l.write(rec); err != nil {
		return fmt.Errorf("exec lease wait: %w", err)
	}
	return nil
}

// Release frees the lease. It is fenced (project+epoch must match) and only
// accepts a DOCUMENTED checkpoint or external wait: an arbitrary release is
// rejected, so a slot can never be handed over from an unsafe point. The
// freed record keeps the holder metadata (observability); Epoch is NOT
// reset, keeping the fence monotonic.
func (l *ExecLease) Release(ctx context.Context, project string, epoch uint64, reason, checkpoint, wait string) error {
	if !validExecCheckpoint(checkpoint) && !validExecWait(wait) {
		return fmt.Errorf("exec lease: release from %q with wait %q: checkpoint and wait must be documented (safe-release policy)", checkpoint, wait)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.lock(ctx)
	if err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	defer f.Close()
	rec, err := l.read()
	if err != nil {
		return err
	}
	if !rec.Active || rec.Project != project || rec.Epoch != epoch {
		return fmt.Errorf("%w: release by %s@epoch%d does not match holder %s@epoch%d", ErrExecLeaseLost, project, epoch, rec.Project, rec.Epoch)
	}
	rec.Active = false
	rec.Reason = reason
	if checkpoint != "" {
		rec.Checkpoint = checkpoint
	}
	rec.Wait = wait
	if err := l.write(rec); err != nil {
		return fmt.Errorf("exec lease release: %w", err)
	}
	return nil
}

// Verify is the fence check for irreversible operations: it succeeds only
// while project still holds the lease at exactly epoch. A freed, taken-over
// or stale record fails with ErrExecLeaseLost — the caller must abort
// before touching GitHub (publish/merge gates), never assume.
func (l *ExecLease) Verify(ctx context.Context, project string, epoch uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.lock(ctx)
	if err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	defer f.Close()
	rec, err := l.read()
	if err != nil {
		return err
	}
	if !rec.Active || rec.Project != project || rec.Epoch != epoch {
		return fmt.Errorf("%w: %s@epoch%d vs holder %s@epoch%d (active=%t)", ErrExecLeaseLost, project, epoch, rec.Project, rec.Epoch, rec.Active)
	}
	return nil
}

// Reconcile frees a stale hold left by a crashed process and returns the
// abandoned record. It is the restart-recovery entry point: a fresh process
// cannot have mutating workers, so the hold is unsafe to keep; the returned
// record names the project, issue, stage and pending work so the restart
// reconciles external GitHub effects (handoff receipts, PR/merge state)
// before resuming. Reconciling a free lease is a no-op (held=false).
func (l *ExecLease) Reconcile(ctx context.Context, reason string) (ExecLeaseRecord, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.lock(ctx)
	if err != nil {
		return ExecLeaseRecord{}, false, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	defer f.Close()
	rec, err := l.read()
	if err != nil {
		return ExecLeaseRecord{}, false, err
	}
	if !rec.Active {
		return rec, false, nil
	}
	prev := rec
	rec.Active = false
	rec.Reason = reason
	rec.Checkpoint = ExecCheckpointRestartReconcile
	rec.Wait = ""
	if err := l.write(rec); err != nil {
		return ExecLeaseRecord{}, false, fmt.Errorf("exec lease reconcile: %w", err)
	}
	return prev, true, nil
}
