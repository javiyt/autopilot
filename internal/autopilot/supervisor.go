package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// SupervisorState is the supervisor-level durable state for the whole registry
// (issue #19): the single shared Telegram polling cursor. Per-project state
// lives in each project's own state.json; only the shared poll offset is
// registry-wide. Persisted at <global state dir>/supervisor.json.
type SupervisorState struct {
	TelegramOffset int64 `json:"telegram_offset"`
}

// Supervisor owns the multi-project registry (issue #19). It materializes one
// immutable ProjectCtx + one App runner per enabled project, isolates each
// runner's state tree, lock, managed Pi registry and state by project, runs the
// runners concurrently bounded by workers.max_parallel (AC-6), and shares ONE
// Telegram poller whose single offset is persisted registry-wide (AC-2).
//
// Legacy single-project configs never reach the Supervisor (main.go runs one
// App directly), so AC-9 (byte-identical legacy behavior) holds by construction.
// runnerHandle is the lifecycle record for one live project runner (issue
// #23): constructed (and registered) before or during Work, started when Work
// runs, drained (cancel + bounded wait) on stop/remove. Guarded by the
// Supervisor's mu.
type runnerHandle struct {
	app     *App
	started bool // Work goroutine launched
	cancel  context.CancelFunc
	done    chan struct{} // closed when the Work goroutine returns
	// preempted marks a drain-slot handoff (issue #117): the watcher cancels
	// the holder itself, so the exit is NOT an abnormal failure.
	preempted bool
}

type Supervisor struct {
	cfg       Config         // base (registry) config
	runners   []*App         // one per live project, stable order
	runnerIDs map[string]int // project id -> index into runners
	// runnerHandles maps project id -> runner lifecycle (issue #23). The live
	// set changes at runtime (add/start/stop/remove), so every reader snapshots
	// under mu; launch/drain are serialized by launchMu.
	runnerHandles map[string]*runnerHandle
	launchMu      sync.Mutex // serializes launch/drain vs Work's initial sweep
	workCtx       context.Context
	workWG        *sync.WaitGroup // non-nil only while Work runs (under launchMu)
	sem           chan struct{}   // worker slots (under launchMu)
	runnerErrs    chan error      // fatal runner errors (under launchMu)
	telegram      *Telegram
	maxParallel   int
	// pool is the single shared BackendPool (issue #20) that bounds concurrent
	// Pi sessions per inference backend across ALL runners. It is built once
	// from the registry config and assigned to every runner. A legacy/multi
	// config with no capacity keys yields a fully permissive pool (legacy no-op).
	pool *BackendPool
	// breakers is the single shared inference health circuit registry
	// (issue #111): every runner probes with the SAME bounded state machine,
	// so health/capacity knowledge is shared across project workers and a
	// recovering Mac Studio is probed once (half-open single flight), not by
	// every worker at once.
	breakers  *CircuitBreakers
	mu        sync.Mutex // guards runners, runnerIDs, runnerHandles
	statePath string     // <global>/supervisor.json
	lockFile  *os.File
	// selectedMu guards selected: the session-scoped per-user default project
	// cursor (issue #22, AC-2/AC-4). Maps Telegram userID -> project id (ids
	// survive runtime runner removal; issue #23). It is a UI convenience held
	// in memory only: a restart reverts to the no-selection guard, which is
	// the safe direction.
	selectedMu sync.Mutex
	selected   map[int64]string
	// pendingGlobalMu guards pendingGlobal: the in-flight registry-wide
	// confirmation (/pause all, issue #22, AC-4; /remove <id> purge, issue
	// #23). One pending action at a time, with a bounded TTL.
	pendingGlobalMu sync.Mutex
	pendingGlobal   *pendingGlobalAction
	// registry is the durable runtime overlay (issue #23): config.yaml stays
	// the static source of truth; registry.json carries runtime lifecycle and
	// runtime-added projects.
	registry *Registry
	// newApp is the runner construction seam (nil = production NewApp). Tests
	// inject a fake so supervisor tests need no git/gh/pi on PATH.
	newApp func(Config) (*App, error)
	// drainTimeout bounds how long DrainProject waits for a runner's Work to
	// return after its context is cancelled (issue #23).
	drainTimeout time.Duration
	// Priority-drain scheduling (issue #117): nil unless
	// scheduler.strategy == "priority_drain". The planner is pure Go and the
	// watcher enforces one active project at a time in deterministic order.
	drainPlanner *drainPlanner
	drainPoll    SchedulerPoll
	drainPreempt bool
	drainSkipBlk bool
	// queueProbe optionally classifies a project's queue before the drain
	// slot is granted (issue #118). ok=false means "no result" and never
	// blocks the slot (the claim gate fails closed on its own).
	queueProbe func(ctx context.Context, projectID string) (ProbeResult, bool)
	// repairPreempt/repairProbe/repairTarget (issue #120) implement the
	// opt-in emergency repair handoff: an open main-health incident routes
	// the slot to its owning project at the next safe boundary.
	repairPreempt bool
	// repairProbe reports whether the named project has an open main-health
	// incident. It is invoked by the drain watcher with s.mu held; it must
	// not re-acquire s.mu (tests inject a deterministic classifier).
	repairProbe  func(projectID string) bool
	repairTarget string
	// Runtime scheduling management (issue #121).
	baseStrategy string             // config.yaml strategy (the override's reset target)
	probeSnap    *ProbeSnapshot     // queue-probe cache (drain mode; /queue reads it)
	drainWatch   bool               // the watcher goroutine was launched
	watchCancel  context.CancelFunc // stops the watcher on a runtime mode switch
	lastSwitch   schedulerSwitch    // last recorded slot movement (/scheduler)
	// Exclusive execution lease (issue #119): nil unless
	// scheduler.strategy == "priority_drain". The durable record names the
	// slot holder (project, issue/run, stage, checkpoint, pending work,
	// switch reason); execEpoch is the in-memory fencing token of the
	// CURRENT acquisition (0 = free), read lock-free by runner fence hooks.
	// pendingExecRelease (under mu) carries the documented checkpoint of a
	// cancel-in-flight handoff: the release runs only once the holder's
	// Work goroutine has returned (mutating subprocesses stopped, state
	// persisted) — never mid-commit, push or merge.
	execLease    *ExecLease
	execEpoch    atomic.Uint64
	execHolderID string // under mu: project currently holding the live epoch
	pendingExec  *execRelease
	// launchWork is the runner-Work seam (tests inject a stub so drain
	// scheduling needs no git/gh/pi). Nil = (*App).Work.
	launchWork func(ctx context.Context, once bool, a *App) error
	// Coordination (issue #24): the supervisor-level leaser guards the SHARED
	// Telegram poll loop (the runners' own leasers guard issue leases via
	// NewApp). pollLeaseKey is the SHA-256-derived token key (never the token
	// itself); pollLeaseLogged (under mu) throttles the wait log.
	leaser          *Leaser
	pollLeaseKey    string
	coordRenew      time.Duration
	pollLeaseLogged time.Time
}

// schedulerSwitch records one slot movement for the /scheduler report.
type schedulerSwitch struct {
	At     time.Time
	From   string
	To     string
	Reason string
}

// NewSupervisor resolves the enabled projects of a multi-project config,
// acquires the registry lock, migrates any legacy root layout, and constructs
// one runner per enabled project (each with its own state dir, per-project
// lock, managed Pi registry and state). It does not start work; call Work.
func NewSupervisor(cfg Config, botToken string) (*Supervisor, error) {
	return newSupervisor(cfg, botToken, nil)
}

// newSupervisor is NewSupervisor with an injectable runner-construction seam
// (issue #23 testability): newAppFn nil = production NewApp; tests inject a
// fake so supervisor lifecycle tests need no git/gh/pi on PATH.
func newSupervisor(cfg Config, botToken string, newAppFn func(Config) (*App, error)) (*Supervisor, error) {
	// Container state_dir resolution/guard (issue #150): validate the
	// effective state dir BEFORE the first state mutation or lock
	// acquisition. Identity for native configs.
	resolved, err := ResolveStateDir(cfg)
	if err != nil {
		return nil, err
	}
	cfg.StateDir = resolved
	if len(cfg.Projects) == 0 {
		return nil, errors.New("supervisor requires a multi-project config (projects:)")
	}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, err
	}
	// Registry lock serializes migration and prevents a concurrent supervisor
	// over the same registry root (plan §6: flock before migration). The lock
	// lives at the root and is distinct from each per-project lock, so a runner
	// can acquire its own lock even while the registry lock is held.
	lockFile, err := os.OpenFile(filepath.Join(cfg.StateDir, "supervisor.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		return nil, fmt.Errorf("unsafe concurrent control: another supervisor instance holds the registry lock for %s — only one supervisor may run per registry root (for separate hosts, enable coordination.mode: distributed with a shared store): %w", cfg.StateDir, err)
	}

	// Legacy layout migration (AC-4): move a pre-#18 root state tree into the
	// single enabled project's dir, or fail explicitly when ambiguous/corrupt.
	if err := migrateLegacy(cfg); err != nil {
		lockFile.Close()
		return nil, err
	}

	// Durable runtime registry overlay (issue #23): config.yaml stays the
	// static source of truth; <state_dir>/registry.json carries runtime
	// lifecycle + runtime-added projects. Absent file => the effective view is
	// exactly the static config and nothing is written yet (byte-identical to
	// base HEAD until the operator mutates the registry).
	registry, err := LoadRegistry(cfg, nil)
	if err != nil {
		lockFile.Close()
		return nil, err
	}
	active := registry.ActiveIDs()
	if len(active) == 0 && !registry.hasFile() {
		lockFile.Close()
		return nil, errors.New("no enabled projects in config")
	}
	// Scheduler-mode override (issue #121): the durable runtime mode wins over
	// the static config strategy until it is reset ("default").
	if mode := registry.SchedulerMode(); mode != "" {
		cfg.Scheduler.Strategy = mode
	}

	var telegram *Telegram
	if botToken != "" {
		telegram = NewTelegram(botToken, cfg.TelegramChatID)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		gerr := telegram.request(ctx, "getMe", map[string]any{}, nil)
		cancel()
		if gerr != nil {
			lockFile.Close()
			return nil, fmt.Errorf("Telegram authentication failed: %w", gerr)
		}
	}

	s := &Supervisor{
		cfg:           cfg,
		runnerIDs:     map[string]int{},
		runnerHandles: map[string]*runnerHandle{},
		telegram:      telegram,
		maxParallel:   maxParallelOf(cfg),
		lockFile:      lockFile,
		statePath:     filepath.Join(cfg.StateDir, "supervisor.json"),
		selected:      map[int64]string{},
		registry:      registry,
		newApp:        newAppFn,
		drainTimeout:  30 * time.Second,
		baseStrategy:  cfg.Scheduler.Strategy,
	}
	// Build the single shared backend pool (issue #20) from the registry
	// config. It is shared by every runner so a named backend's capacity is
	// enforced across projects that resolve to the same PiProviderKey.
	s.pool = NewBackendPool(BuildPoolSpec(cfg))
	// Shared inference health breakers (issue #111): one registry for all
	// runners — health state is shared across project workers.
	s.breakers = NewCircuitBreakers(nil)
	// Coordination (issue #24): distributed mode is explicit opt-in and fails
	// closed at startup — a store that cannot be flocked is a fatal error,
	// never a silent standalone fallback. The identity is durable 0600
	// metadata under the GLOBAL state dir (never per-project: a /remove purge
	// must not fork instance identities); the poll lease key is the token's
	// SHA-256 prefix — the token itself is never stored.
	if cfg.Coordination.Enabled() {
		store, err := openCoordinationStore(cfg.Coordination.Store.Path)
		if err != nil {
			lockFile.Close()
			return nil, err
		}
		idPath := cfg.Coordination.IdentityFile
		if idPath == "" {
			idPath = filepath.Join(cfg.StateDir, "instance.json")
		}
		id, err := loadOrCreateIdentity(idPath)
		if err != nil {
			lockFile.Close()
			return nil, err
		}
		s.leaser = newLeaser(store, id, cfg.Coordination.leaseTTL())
		s.coordRenew = cfg.Coordination.renewInterval()
		if botToken != "" {
			s.pollLeaseKey = TelegramResourceKey(botToken)
		}
	}
	registry.setRunner(s) // wire the live-runner seam (Supervisor implements RegistryRunner)
	// Priority-drain scheduling (issue #117): opt-in. The drain order is
	// computed once from the effective active set (config order for ties);
	// runtime /add appends, so tie semantics stay stable (documented).
	if cfg.Scheduler.drainEnabled() {
		s.drainPlanner = newDrainPlanner(DrainOrder(active, s.priorityFor), cfg.Scheduler.Poll.drainIdle(), cfg.Scheduler.drainSkipBlocked())
		s.drainPoll = cfg.Scheduler.Poll
		s.drainPreempt = cfg.Scheduler.Preemption.Enabled
		s.drainSkipBlk = cfg.Scheduler.drainSkipBlocked()
		if cfg.Scheduler.RepairPreemption {
			s.repairPreempt = true
			s.repairProbe = func(id string) bool {
				// Caller holds s.mu (drain watcher); read the runner's durable
				// incident record without re-locking.
				h := s.runnerHandles[id]
				if h == nil || h.app == nil {
					return false
				}
				return h.app.currentIncident() != nil
			}
		}
		// Issue #118: classify each project's queue (bounded, cached,
		// backoff-paced) before granting the drain slot. A blocked or
		// unreachable project yields to an independent runnable one.
		snap := NewProbeSnapshot()
		s.probeSnap = snap
		s.queueProbe = func(ctx context.Context, id string) (ProbeResult, bool) {
			return probeSupervisorProject(ctx, cfg, snap, id)
		}
		// Issue #119: the durable exclusive execution lease. Drain is
		// single-host by construction (validateScheduler refuses
		// coordination.mode: distributed with priority_drain), so the owner
		// identity is the host name — metadata only, never a secret.
		host, herr := os.Hostname()
		if herr != nil || host == "" {
			host = "unknown-host"
		}
		s.execLease = NewExecLease(cfg.StateDir, host)
	}
	for _, id := range active {
		if err := s.launchProject(id); err != nil {
			s.closeRunners()
			s.Close()
			return nil, fmt.Errorf("project %q: %w", id, err)
		}
	}
	return s, nil
}

// closeRunners closes and drops every runner (used on a failed NewSupervisor).
func (s *Supervisor) closeRunners() {
	s.mu.Lock()
	runners := s.runners
	s.runners = nil
	s.runnerHandles = map[string]*runnerHandle{}
	s.runnerIDs = map[string]int{}
	s.mu.Unlock()
	for _, r := range runners {
		_ = r.Close()
	}
}

// Close releases the coordination leases, the registry lock and every runner.
func (s *Supervisor) Close() error {
	// Coordination (issue #24): a clean shutdown drops the shared poll lease
	// so the store frees immediately (bounded: a dead store never hangs Close).
	if s.leaser != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.leaser.ReleaseAll(ctx)
		cancel()
	}
	var first error
	s.mu.Lock()
	runners := s.runners
	s.runners = nil
	s.runnerHandles = map[string]*runnerHandle{}
	s.runnerIDs = map[string]int{}
	s.mu.Unlock()
	for _, r := range runners {
		if err := r.Close(); err != nil && first == nil {
			first = err
		}
	}
	if s.lockFile != nil {
		_ = syscall.Flock(int(s.lockFile.Fd()), syscall.LOCK_UN)
		if err := s.lockFile.Close(); err != nil && first == nil {
			first = err
		}
		s.lockFile = nil
	}
	return first
}

// Work runs every project runner concurrently, bounded by the semaphore to
// maxParallel (AC-6), and (when a bot is configured) runs the single shared
// Telegram poll loop. Independent projects proceed in parallel; a runner's
// failure is recorded in its own state and never blocks a sibling (AC-2). The
// once flag is a single-runner concept (stop after the active issue merges) and
// is a no-op for the multi-project supervisor, which runs until ctx is done.
//
// The live runner set is dynamic (issue #23): runners registered before Work
// start here; runtime adds (launchProject) start into the same WaitGroup;
// drains (drainProject) cancel a runner's own context — never the Work ctx —
// so one project's stop never interrupts another.
func (s *Supervisor) Work(ctx context.Context, _ bool) error {
	s.launchMu.Lock()
	s.workCtx = ctx
	s.workWG = new(sync.WaitGroup)
	s.sem = make(chan struct{}, s.maxParallel)
	s.runnerErrs = make(chan error, 16)
	// Issue #119: a crashed process may have left the exclusive execution
	// lease held. Reconcile it BEFORE any slot claim: a fresh process has no
	// mutating workers, and the abandoned record tells the restart which
	// external GitHub effects to reconcile first.
	if s.execLease != nil {
		rctx, cancel := context.WithTimeout(ctx, execOpTimeout)
		s.reconcileExecLease(rctx)
		cancel()
	}
	s.mu.Lock()
	if s.drainPlanner != nil {
		// Drain mode (issue #117): only the highest-priority eligible project
		// starts; the watcher advances the slot as projects idle/exit.
		if next := s.drainPlanner.Candidate(); next != "" {
			// Issue #119: claim the exclusive execution lease before the
			// runner starts (no mutating worker exists in a fresh process).
			if err := s.acquireDrainSlotLocked(ctx, next, "drain start"); err != nil {
				log.Printf("exec-lease: slot %s not started: %v", next, err)
			} else if h, ok := s.runnerHandles[next]; ok {
				s.startRunnerLocked(next, h)
			}
		}
	} else {
		for id, h := range s.runnerHandles {
			if !h.started {
				s.startRunnerLocked(id, h)
			}
		}
	}
	count := len(s.runners)
	s.mu.Unlock()
	s.launchMu.Unlock()

	if s.drainPlanner != nil {
		// Issue #121: the watcher runs on a cancellable child context so a
		// runtime mode switch (/scheduler parallel) can stop it cleanly.
		wctx, wcancel := context.WithCancel(ctx)
		s.mu.Lock()
		s.drainWatch = true
		s.watchCancel = wcancel
		s.mu.Unlock()
		go s.drainMonitor(wctx)
	}

	if s.telegram != nil {
		go s.poll(ctx)
	}
	if count > 0 {
		s.notify(fmt.Sprintf("Pi Autopilot supervisor started with %d project(s): %s. Use /help for commands.", count, strings.Join(s.ids(), ", ")))
	} else {
		s.notify("Pi Autopilot supervisor started with no active projects. Use /add <alias> <owner/repo> to register one, or /start <project-id> to resume an archived project. Use /help for commands.")
	}

	var fatal error
	select {
	case <-ctx.Done():
	case fatal = <-s.runnerErrs:
	}
	if fatal != nil {
		// A runner failed fatally: cancel the remaining runners (per-runner
		// contexts, bounded), wait for them to drain, then report.
		s.cancelAllRunners()
		s.waitRunners()
		s.releaseExecLeaseShutdown()
		s.releaseWorkState()
		return fatal
	}
	s.cancelAllRunners()
	s.waitRunners()
	s.releaseExecLeaseShutdown()
	s.releaseWorkState()
	return ctx.Err()
}

// releaseWorkState releases the shared Work state. It MUST run only after
// waitRunners has returned: every runner goroutine captured its own
// WaitGroup/sem/errs locally at launch, so no goroutine references these
// fields once the Wait is done.
func (s *Supervisor) releaseWorkState() {
	s.launchMu.Lock()
	s.workWG = nil
	s.workCtx = nil
	s.sem = nil
	s.runnerErrs = nil
	s.launchMu.Unlock()
}

// waitRunners blocks until every started runner goroutine has returned.
func (s *Supervisor) waitRunners() {
	s.launchMu.Lock()
	wg := s.workWG
	s.launchMu.Unlock()
	if wg != nil {
		wg.Wait()
	}
}

// cancelAllRunners cancels every live runner context (bounded shutdown).
func (s *Supervisor) cancelAllRunners() {
	s.launchMu.Lock()
	s.mu.Lock()
	for _, h := range s.runnerHandles {
		if h.started && h.cancel != nil {
			h.cancel()
		}
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
}

// buildRunner constructs one runner from a materialized effective config.
// Production path: NewApp (PATH check, state dir, managed Pi registry,
// per-project lock, state restore) — identical to the pre-#23 startup
// sequence. Tests inject s.newApp to bypass the external binaries.
func (s *Supervisor) buildRunner(eff Config) (*App, error) {
	// Coordination (issue #24): the runner's instance identity defaults to
	// the GLOBAL state dir (not the project state dir): a /remove purge of
	// one project must not fork or delete the instance identity that other
	// projects' leases reference.
	if eff.Coordination.Enabled() && eff.Coordination.IdentityFile == "" {
		eff.Coordination.IdentityFile = filepath.Join(s.cfg.StateDir, "instance.json")
	}
	if s.newApp != nil {
		return s.newApp(eff)
	}
	return NewApp(eff, "") // no per-runner Telegram; the shared poller routes to it
}

// launchProject registers the runner for id and — when Work is running —
// starts its Work goroutine into the shared WaitGroup. Idempotent: an
// existing live runner is a no-op. The materialized config is resolved
// through the registry overlay, so runtime-added projects materialize exactly
// like static ones (issue #23). Launch and drain are serialized by launchMu.
func (s *Supervisor) launchProject(id string) error {
	s.mu.Lock()
	if s.runnerByIDLocked(id) != nil {
		s.mu.Unlock()
		return nil // idempotent: already registered
	}
	s.mu.Unlock()

	merged := s.registry.mergedView()
	eff, err := merged.SelectProject(id)
	if err != nil {
		return fmt.Errorf("project %q: %w", id, err)
	}
	app, err := s.buildRunner(eff)
	if err != nil {
		return fmt.Errorf("project %q: %w", id, err)
	}
	app.telegram = s.telegram // shared bot for notifications (no per-runner poll)
	app.pollTelegram = false  // the Supervisor owns the single poll loop
	app.multiMode = true      // registry-level commands are fail-close
	app.pool = s.pool         // shared registry-wide backend pool (issue #20)
	app.breakers = s.breakers // shared registry-wide health breakers (issue #111)
	if s.execLease != nil {
		// Issue #119: fence + mark the durable execution lease from the runner.
		s.installExecLeaseHooks(app, id)
	}

	s.launchMu.Lock()
	s.mu.Lock()
	if cur := s.runnerByIDLocked(id); cur != nil {
		// Lost a race: keep the winner's runner.
		s.mu.Unlock()
		s.launchMu.Unlock()
		_ = app.Close()
		return nil
	}
	h := &runnerHandle{app: app}
	s.runnerHandles[id] = h
	s.runners = append(s.runners, app)
	s.rebuildRunnerIDsLocked()
	if s.workWG != nil {
		if s.drainPlanner != nil {
			// Drain mode (issue #117): register only — the watcher starts the
			// candidate in drain order. A runtime-added higher-priority
			// project preempts the holder at the next checkpoint when
			// scheduler.preemption is enabled.
		} else {
			s.startRunnerLocked(id, h)
		}
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
	s.refreshBeginAllowed()
	return nil
}

// refreshBeginAllowed re-evaluates the single-project /begin exception for
// every live runner (issue #23, AC-4): exactly the sole runner of the
// current effective registry keeps the legacy in-project /begin semantics;
// everyone else fails close. Called on every live-set change (launch/drain)
// so a runtime /add revokes the exception and a /stop or /remove restores it.
// Lock order: soleID is computed WITHOUT s.mu (registry.mu), so the
// registry.mu -> launchMu -> mu chain used by Stop/Start never cycles back
// into registry.mu.
func (s *Supervisor) refreshBeginAllowed() {
	s.mu.Lock()
	reg := s.registry
	s.mu.Unlock()
	if reg == nil {
		return
	}
	sole, ok := reg.soleID()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, h := range s.runnerHandles {
		h.app.beginAllowed.Store(ok && id == sole)
	}
}

// startRunnerLocked starts the Work goroutine for a registered handle. It
// requires s.launchMu AND s.mu held. The goroutine holds one worker slot for
// its lifetime (maxParallel bounds live runners) and reports non-context
// errors on runnerErrs.
func (s *Supervisor) startRunnerLocked(id string, h *runnerHandle) {
	if h.started || s.workWG == nil || s.workCtx == nil {
		return // Work is not running yet; Work starts it on its sweep.
	}
	h.started = true
	hctx, cancel := context.WithCancel(s.workCtx)
	h.cancel = cancel
	h.done = make(chan struct{})
	sem := s.sem
	errs := s.runnerErrs
	wg := s.workWG
	wg.Add(1)
	go func() {
		// wg/sem/errs are captured at launch (under launchMu): the goroutine
		// never re-reads the shared fields, so Work can release them after the
		// Wait without racing this defer.
		defer wg.Done()
		defer close(h.done)
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-hctx.Done():
				return
			}
		}
		if hctx.Err() != nil {
			return
		}
		workFn := func(ctx context.Context, once bool) error { return h.app.Work(ctx, once) }
		if s.launchWork != nil {
			workFn = func(ctx context.Context, once bool) error { return s.launchWork(ctx, once, h.app) }
		}
		if err := workFn(hctx, false); err != nil && hctx.Err() == nil {
			if errs != nil {
				select {
				case errs <- err:
				default:
				}
			}
		}
	}()
}

// drainMonitor is the priority-drain watcher (issue #117): it runs while
// Work is active and enforces ONE active project at a time in drain order.
// Per tick it observes the holder's status (active/idle/blocked), releases
// the slot to the next project when the holder idles past
// poll.idle_interval_seconds, is blocked under the skip-blocked policy, or
// (opt-in) a strictly higher-priority project exists; and starts the next
// candidate when no holder runs. A holder that exits abnormally is skipped
// for the pass (skip-blocked policy) and the next start is paced by
// poll.failure_backoff_seconds. Lock order: launchMu -> mu (same chain as
// Start/Stop).
func (s *Supervisor) drainMonitor(ctx context.Context) {
	tick := s.drainPoll.drainInterval()
	if s.drainPoll.drainIdle() < tick {
		tick = s.drainPoll.drainIdle()
	}
	s.drainMonitorTick(ctx, tick)
}

// drainMonitorTick is the watcher loop with an injectable tick (tests use a
// fast tick; production derives it from the poll policy).
func (s *Supervisor) drainMonitorTick(ctx context.Context, tick time.Duration) {
	backoff := s.drainPoll.drainBackoff()
	t := time.NewTicker(tick)
	defer t.Stop()
	var lastExit time.Time
	var lastReleased string
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.launchMu.Lock()
		if s.workCtx == nil || s.workCtx.Err() != nil {
			s.launchMu.Unlock()
			return
		}
		s.mu.Lock()
		var holderID string
		var holder *runnerHandle
		exited := ""
		for id, h := range s.runnerHandles {
			if !h.started {
				continue
			}
			if doneClosed(h.done) {
				h.started = false
				if h.preempted {
					h.preempted = false
					// Issue #119: the holder's mutating workers stopped and its
					// state is durable — release the execution lease from the
					// documented checkpoint recorded at handoff time.
					if s.pendingExec != nil && s.pendingExec.id == id {
						s.releaseExecLeaseLocked(id, s.pendingExec.reason, s.pendingExec.checkpoint)
						s.pendingExec = nil
					} else {
						s.releaseExecLeaseLocked(id, "slot handoff", ExecCheckpointIssueBoundary)
					}
				} else {
					exited = id
					lastExit = time.Now()
					// Issue #119: abnormal exit — the worker is gone, so free the
					// lease from the crash checkpoint; the next holder reconciles.
					s.releaseExecLeaseLocked(id, "abnormal exit", ExecCheckpointCrash)
				}
				h.cancel = nil
				continue
			}
			if holderID == "" {
				holderID, holder = id, h
			}
		}
		if exited != "" {
			s.drainPlanner.MarkFailed(exited)
		}
		// Issue #120: opt-in emergency repair handoff. An open main-health
		// incident (#75) routes the slot to its OWNING project at the next safe
		// boundary, even when that project ranks lower. The handoff uses the
		// same deferred release as any other switch (never mid-commit/push/
		// merge); an explicitly paused project is never granted, and budget/
		// provider gates stay enforced inside the runner.
		if s.repairPreempt && s.repairProbe != nil {
			target := ""
			for _, id := range s.drainPlanner.order {
				if id == holderID || !s.repairProbe(id) {
					continue
				}
				if h, ok := s.runnerHandles[id]; ok && h.app.DrainStatus() == DrainBlocked {
					continue // explicit pause (or blocked phase): never bypassed
				}
				target = id
				break
			}
			s.repairTarget = target
			if target != "" && holder != nil && holder.cancel != nil {
				s.pendingExec = &execRelease{id: holderID, checkpoint: ExecCheckpointIssueBoundary, reason: "emergency repair preemption"}
				holder.preempted = true
				holder.cancel()
			}
		}
		switch {
		case holder != nil:
			st := holder.app.DrainStatus()
			release := s.drainPlanner.Observe(holderID, st, time.Now())
			// Issue #120: re-check the active repository at safe checkpoints.
			// A CONFIRMED empty queue (bounded probe) releases the slot at
			// once — without waiting out the idle grace — but only when the
			// next project in drain order has confirmed runnable work to take
			// over; an all-empty fleet keeps the plain idle policy so nothing
			// churns. Runnable work re-confirmed on the holder keeps it active
			// (the idle clock restarts). An unreachable probe (unknown) never
			// proves either way: the idle policy governs, so a GitHub outage
			// cannot look like exhaustion.
			if st == DrainIdle && s.queueProbe != nil {
				if res, ok := s.queueProbe(ctx, holderID); ok {
					if res.State == QueueEmpty {
						if next := s.drainPlanner.NextAfter(holderID); next != "" {
							if res2, ok2 := s.queueProbe(ctx, next); ok2 && res2.State == QueueRunnable {
								release = true
							}
						}
					} else if len(res.Runnable) > 0 {
						s.drainPlanner.Hold(holderID)
						release = false
					}
				}
			}
			if s.drainPreempt && s.drainPlanner.HigherPriority(holderID) != "" {
				release = true
			}
			if release && holder.cancel != nil {
				lastReleased = holderID
				// Issue #119: record the documented checkpoint of this handoff;
				// the lease release itself is deferred until the holder's worker
				// returns (done closed) — never mid-commit, push or merge.
				checkpoint, reason := ExecCheckpointIssueBoundary, "drain handoff"
				if s.drainSkipBlk && st == DrainBlocked {
					// A paused/blocked project yields for the remainder of
					// the pass (a fresh pass retries it).
					checkpoint, reason = ExecCheckpointBlocked, "blocked project yield"
					s.drainPlanner.MarkFailed(holderID)
				} else if st == DrainIdle {
					// Issue #120: the idle grace expired OR the bounded probe
					// just confirmed the queue empty — either way the holder is
					// drained and yields at this safe boundary.
					checkpoint, reason = ExecCheckpointDrained, "queue drained"
				}
				s.pendingExec = &execRelease{id: holderID, checkpoint: checkpoint, reason: reason}
				holder.preempted = true
				holder.cancel()
			}
		case exited == "" || time.Since(lastExit) >= backoff:
			// No holder: start the next candidate after any failure backoff.
			// After a release the slot ROTATES to the next project in drain
			// order (NextAfter), so an idle holder is not instantly re-elected.
			if s.repairPreempt && s.repairTarget != "" {
				// Issue #120: the emergency repair project takes the slot next
				// (its queue holds the generated repair issue; the incident
				// closes through the normal main-health pipeline).
				if h, ok := s.runnerHandles[s.repairTarget]; ok && !h.started {
					if lerr := s.acquireDrainSlotLocked(ctx, s.repairTarget, "emergency repair"); lerr == nil {
						s.startRunnerLocked(s.repairTarget, h)
					} else {
						log.Printf("supervisor | repair preemption for %s deferred: %v", s.repairTarget, lerr)
					}
				}
				break
			}
			next := ""
			if lastReleased != "" {
				next = s.drainPlanner.NextAfter(lastReleased)
				lastReleased = ""
			}
			if next == "" {
				next = s.drainPlanner.Candidate()
			}
			// Issue #118: a project whose queue is blocked (unresolved
			// dependencies, exhausted retries) or unreachable does NOT take
			// the slot — a blocked high-priority project cannot stall an
			// independent runnable lower-priority one. The scan is bounded
			// by the visited set; an exhausted pass resets so nobody is
			// permanently skipped.
			if s.queueProbe != nil {
				visited := map[string]bool{}
				for next != "" && !visited[next] {
					visited[next] = true
					res, ok := s.queueProbe(ctx, next)
					if !ok || !BlocksDrainSlot(res) {
						break
					}
					s.drainPlanner.MarkFailed(next)
					s.drainPlanner.ResetSkipsIfExhausted()
					if lastReleased != "" {
						next = s.drainPlanner.NextAfter(lastReleased)
						lastReleased = ""
					} else {
						next = s.drainPlanner.Candidate()
					}
				}
			}
			if next == "" {
				// Idle polling: every project is skipped/exhausted — start a
				// fresh pass so a transiently failing project is retried.
				s.drainPlanner.ResetSkipsIfExhausted()
			} else if h, ok := s.runnerHandles[next]; ok && !h.started {
				// Issue #119: claim the exclusive execution lease BEFORE the
				// runner starts. holder==nil here means every mutating worker has
				// returned, so a foreign hold could only be stale — a busy
				// refusal is logged and retried on the next tick.
				reason := "drain switch"
				if s.execEpoch.Load() == 0 {
					reason = "drain start"
				}
				if err := s.acquireDrainSlotLocked(ctx, next, reason); err != nil {
					log.Printf("exec-lease: slot %s not started: %v", next, err)
				} else {
					// Issue #121: record and announce the switch. The notification
					// fires ONLY on an actual slot movement to another project
					// (no idle/unreachable spam); runnable counts come from the
					// bounded probe and are reported as unknown when unprobed.
					from := s.lastSwitch.To
					s.lastSwitch = schedulerSwitch{At: time.Now().UTC(), From: from, To: next, Reason: reason}
					s.startRunnerLocked(next, h)
					if from != "" && from != next {
						s.notifySwitch(next, from, reason)
					}
				}
			}
		}
		s.mu.Unlock()
		s.launchMu.Unlock()
	}
}

// --- runtime scheduling management (issue #121) ---

// priorityFor resolves the effective drain priority of id: the durable
// runtime override (registry) wins; otherwise the configured priority
// (absent = 0). Scheduling stays deterministic Go — no LLM is involved.
func (s *Supervisor) priorityFor(id string) int {
	if s.registry != nil {
		if p, ok := s.registry.Priority(id); ok {
			return p
		}
	}
	for _, p := range s.cfg.Projects {
		if p.ID == id {
			return p.Priority
		}
	}
	return 0
}

// refreshDrainOrderLocked recomputes the drain order from the LIVE ids and
// effective priorities (after /priority or /add-while-draining). The current
// holder is NOT preempted: reordering affects future selection, and the
// operator requests an explicit yield with /nextproject.
func (s *Supervisor) refreshDrainOrderLocked() {
	if s.drainPlanner == nil {
		return
	}
	ids := idsOf(s.runners)
	s.drainPlanner.order = DrainOrder(ids, s.priorityFor)
}

// queueInfo serves the cached probe classification for id, or ok=false when
// no probe result is available (parallel mode, first tick, or expired
// backoff). Counts are NEVER guessed: unknown stays unknown.
func (s *Supervisor) queueInfo(id string) (ProbeResult, bool) {
	if s.probeSnap == nil {
		return ProbeResult{}, false
	}
	return s.probeSnap.Get(id, time.Now(), 10*time.Minute)
}

// notifySwitch announces an actual slot movement (issue #121). It fires only
// when the slot moved to ANOTHER project — idle/unreachable states produce
// no messages (deduplicated by construction).
func (s *Supervisor) notifySwitch(to, from, reason string) {
	parts := []string{fmt.Sprintf("Slot → %s (%s). Previous holder: %s.", to, reason, from)}
	if res, ok := s.queueInfo(to); ok {
		switch res.State {
		case QueueRunnable:
			parts = append(parts, fmt.Sprintf("%s queue: runnable (%d eligible issue(s) known).", to, len(res.Runnable)))
		case QueueEmpty:
			parts = append(parts, to+" queue: empty.")
		case QueueUnknown:
			parts = append(parts, to+" queue: unknown (unreachable).")
		default:
			parts = append(parts, fmt.Sprintf("%s queue: %s.", to, res.State))
		}
	} else {
		parts = append(parts, to+" queue: unknown.")
	}
	if next := s.drainPlanner.NextAfter(to); next != "" && next != to {
		parts = append(parts, "Next candidate: "+next+".")
	}
	s.notify(strings.Join(parts, " "))
}

// SetSchedulerMode switches the scheduler mode at runtime WITHOUT a restart
// (issue #121): "parallel", "priority_drain" or "" (reset to the config
// strategy). The change is persisted atomically through the registry first;
// invalid modes never write. Entering exclusive mode cancels the extra
// runners (bounded, durable state — they stop at their next checkpoint) so
// the single-active-project invariant holds; leaving it stops the watcher,
// releases the execution lease at the operator checkpoint and restarts the
// remaining runners. Coordination (distributed) configs refuse the switch to
// priority_drain, mirroring the load-time validation.
func (s *Supervisor) SetSchedulerMode(mode string) error {
	if mode != "" && mode != SchedulerParallel && mode != SchedulerPriorityDrain {
		return fmt.Errorf("unknown scheduler mode %q (use parallel, priority_drain, or default to reset)", mode)
	}
	eff := mode
	if eff == "" {
		eff = s.baseStrategy
	}
	if eff == SchedulerPriorityDrain && s.cfg.Coordination.Enabled() {
		return errors.New("priority_drain is single-host: coordination.mode distributed refuses the switch (same rule as config load)")
	}
	if s.registry == nil {
		return errors.New("no runtime registry: edit scheduler.strategy in config.yaml instead")
	}
	if err := s.registry.SetSchedulerMode(mode); err != nil {
		return err
	}
	if eff == SchedulerPriorityDrain {
		return s.enableDrainRuntime()
	}
	return s.enableParallelRuntime()
}

// enableDrainRuntime enters priority-drain mode while the supervisor runs:
// build the drain infrastructure when absent, cancel the extra runners so
// exactly one project advances, and make sure the watcher is live. Caller:
// SetSchedulerMode (validated + persisted beforehand).
func (s *Supervisor) enableDrainRuntime() error {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	if s.workCtx == nil || s.workCtx.Err() != nil {
		return errors.New("supervisor is not running; the persisted mode applies on the next start")
	}
	s.mu.Lock()
	if s.drainPlanner == nil {
		s.drainPlanner = newDrainPlanner(DrainOrder(idsOf(s.runners), s.priorityFor), s.cfg.Scheduler.Poll.drainIdle(), s.cfg.Scheduler.drainSkipBlocked())
		s.drainPoll = s.cfg.Scheduler.Poll
		s.drainPreempt = s.cfg.Scheduler.Preemption.Enabled
		s.drainSkipBlk = s.cfg.Scheduler.drainSkipBlocked()
		if s.cfg.Scheduler.RepairPreemption {
			s.repairPreempt = true
			if s.repairProbe == nil {
				s.repairProbe = func(id string) bool {
					h := s.runnerHandles[id]
					if h == nil || h.app == nil {
						return false
					}
					return h.app.currentIncident() != nil
				}
			}
		}
		if s.probeSnap == nil {
			snap := NewProbeSnapshot()
			s.probeSnap = snap
			cfg := s.cfg
			s.queueProbe = func(ctx context.Context, id string) (ProbeResult, bool) {
				return probeSupervisorProject(ctx, cfg, snap, id)
			}
		}
		if s.execLease == nil {
			host, herr := os.Hostname()
			if herr != nil || host == "" {
				host = "unknown-host"
			}
			s.execLease = NewExecLease(s.cfg.StateDir, host)
		}
	} else {
		s.refreshDrainOrderLocked()
	}
	// Drain existing workers to safe checkpoints: every started runner except
	// the target candidate is cancelled (bounded; durable state; the workers
	// stop at their next checkpoint — same mechanism as a drain handoff).
	target := s.drainPlanner.Candidate()
	for id, h := range s.runnerHandles {
		if id == target || !h.started || h.cancel == nil {
			continue
		}
		h.preempted = true
		h.cancel()
	}
	if !s.drainWatch {
		wctx, wcancel := context.WithCancel(s.workCtx)
		s.watchCancel = wcancel
		s.drainWatch = true
		go s.drainMonitor(wctx)
	}
	if target != "" {
		if h, ok := s.runnerHandles[target]; ok && !h.started {
			if err := s.acquireDrainSlotLocked(context.Background(), target, "mode switch to priority_drain"); err == nil {
				s.startRunnerLocked(target, h)
			}
		}
	}
	s.lastSwitch = schedulerSwitch{At: time.Now().UTC(), Reason: "mode switch to priority_drain"}
	s.mu.Unlock()
	return nil
}

// enableParallelRuntime leaves exclusive mode: stop the watcher, release the
// execution lease at the operator checkpoint (the deferred release no-ops
// when no lease is held), and restart every registered runner. Caller:
// SetSchedulerMode.
func (s *Supervisor) enableParallelRuntime() error {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	if s.workCtx == nil || s.workCtx.Err() != nil {
		return errors.New("supervisor is not running; the persisted mode applies on the next start")
	}
	s.mu.Lock()
	if s.watchCancel != nil {
		s.watchCancel()
		s.watchCancel = nil
		s.drainWatch = false
	}
	s.drainPlanner = nil
	s.repairTarget = ""
	if s.execLease != nil && s.execEpoch.Load() != 0 && s.execHolderID != "" {
		s.releaseExecLeaseLocked(s.execHolderID, "operator switch to parallel", ExecCheckpointOperator)
	}
	for id, h := range s.runnerHandles {
		if h.started && h.done != nil {
			// The drain switch cancelled this runner and its worker returned;
			// reset the handle so the restart actually re-launches it.
			select {
			case <-h.done:
				h.started = false
				h.cancel = nil
				h.done = nil
				h.preempted = false
			default:
				continue // still draining: the normal exit path handles it
			}
		}
		if !h.started {
			s.startRunnerLocked(id, h)
		}
	}
	s.lastSwitch = schedulerSwitch{At: time.Now().UTC(), Reason: "mode switch to parallel"}
	s.mu.Unlock()
	return nil
}

// execOpTimeout bounds every exec-lease file operation driven from a runner
// or shutdown path (a healthy local disk answers in milliseconds).
const execOpTimeout = 5 * time.Second

// execRelease carries the documented checkpoint of a cancel-in-flight drain
// handoff: the execution lease is released only once the holder's Work
// goroutine has returned (mutating subprocesses stopped, state persisted).
// Guarded by the Supervisor's mu.
type execRelease struct {
	id         string
	checkpoint string
	reason     string
}

// installExecLeaseHooks wires a runner to the supervisor's exclusive
// execution lease (issue #119): fenceGate re-verifies the slot fence before
// every irreversible GitHub mutation, and issue/stage transitions mark the
// durable record best-effort. No-op semantics outside priority-drain
// (execLease nil: the hooks are never installed).
func (s *Supervisor) installExecLeaseHooks(a *App, id string) {
	a.execLeaseFence = func(ctx context.Context) error {
		return s.execLease.Verify(ctx, id, s.execEpoch.Load())
	}
	a.execLeaseMark = func(issue int, runID, stage string, pending []string) {
		ep := s.execEpoch.Load()
		if ep == 0 {
			return // slot free: nothing to mark (transitions between holds)
		}
		ctx, cancel := context.WithTimeout(context.Background(), execOpTimeout)
		defer cancel()
		if err := s.execLease.Update(ctx, id, ep, issue, runID, stage, pending); err != nil {
			log.Printf("exec-lease: %s: mark update failed: %v", id, err)
		}
	}
}

// reconcileExecLease frees a stale execution-lease hold left by a crashed
// process at Work startup (issue #119). A fresh process cannot have mutating
// workers, so the hold is unsafe to keep; the abandoned record (project,
// issue, stage, pending work) is logged so the restart reconciles external
// GitHub effects before resuming. Worktrees, untracked files, artifacts and
// retry counters are never touched.
func (s *Supervisor) reconcileExecLease(ctx context.Context) {
	if s.execLease == nil {
		return
	}
	prev, held, err := s.execLease.Reconcile(ctx, ExecCheckpointRestartReconcile)
	if err != nil {
		log.Printf("exec-lease: restart reconcile failed: %v", err)
		return
	}
	if held {
		log.Printf("exec-lease: reconciled stale hold by %s (issue=%d stage=%s pending=%v): reconcile external GitHub effects before resuming", prev.Project, prev.Issue, prev.Stage, prev.Pending)
		s.notify(fmt.Sprintf("♻️ Execution lease reconciled after restart: %s held it (issue #%d, stage %s). Reconciling external effects before resuming.", prev.Project, prev.Issue, prev.Stage))
	}
}

// acquireDrainSlotLocked claims the exclusive execution lease for id BEFORE
// its runner starts (issue #119). Callers hold launchMu+mu and must have
// established that no mutating worker is live (holder==nil), so a foreign
// hold can only be a stale/crashed one — refused here as
// *ExecLeaseBusyError and retried on the next watcher tick. On success the
// epoch becomes the live fence (execHolderID under mu).
func (s *Supervisor) acquireDrainSlotLocked(ctx context.Context, id, reason string) error {
	if s.execLease == nil {
		return nil
	}
	epoch, err := s.execLease.Acquire(ctx, id, reason)
	if err != nil {
		return err
	}
	s.execEpoch.Store(epoch)
	s.execHolderID = id
	return nil
}

// releaseExecLeaseLocked frees the execution lease for project (the live
// epoch must match). Uses a bounded background context: the release is part
// of the handoff/shutdown path, which must not fail on an already-dead
// watcher context. Caller holds s.mu.
func (s *Supervisor) releaseExecLeaseLocked(project, reason, checkpoint string) {
	if s.execLease == nil || s.execEpoch.Load() == 0 || s.execHolderID != project {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), execOpTimeout)
	defer cancel()
	if err := s.execLease.Release(ctx, project, s.execEpoch.Load(), reason, checkpoint, ""); err != nil {
		log.Printf("exec-lease: release for %s failed: %v", project, err)
	}
	s.execEpoch.Store(0)
	s.execHolderID = ""
}

// releaseExecLeaseShutdown releases the lease at supervisor shutdown, AFTER
// every runner's Work goroutine returned (waitRunners): mutating
// subprocesses are stopped and recoverable state is durable, so the
// "shutdown" checkpoint is a documented safe release.
func (s *Supervisor) releaseExecLeaseShutdown() {
	if s.execLease == nil {
		return
	}
	s.mu.Lock()
	id := s.execHolderID
	s.mu.Unlock()
	if id != "" {
		s.mu.Lock()
		s.releaseExecLeaseLocked(id, "supervisor shutdown", ExecCheckpointShutdown)
		s.mu.Unlock()
	}
}

// doneClosed reports whether the Work goroutine has returned (non-blocking).
// Caller holds s.mu.
func doneClosed(done chan struct{}) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// drainProject stops the runner for id (cancel its context) and waits, bounded
// by drainTimeout, for its Work goroutine to return, then drops it from the
// live set. Idempotent: unknown or already-dropped ids return nil. It NEVER
// cancels the Work ctx or touches a sibling runner (issue #23, AC-1).
func (s *Supervisor) drainProject(id string) error {
	s.launchMu.Lock()
	s.mu.Lock()
	h, ok := s.runnerHandles[id]
	switch {
	case !ok:
		// unknown id: idempotent no-op
	case !h.started:
		s.dropRunnerLocked(id) // constructed but not started: just drop
		h = nil
	default:
		// Stop ONLY this runner: cancel its own context (never the Work ctx,
		// never a sibling). The Work goroutine closes h.done on return.
		h.cancel()
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
	if !ok || h == nil {
		return nil
	}
	select {
	case <-h.done:
	case <-time.After(s.drainTimeout):
		// The context is already cancelled; the goroutine exits at its next
		// checkpoint. Proceed: the registry state was persisted BEFORE the
		// drain (safe direction — a restart relaunches, nothing is lost).
	}
	s.launchMu.Lock()
	s.mu.Lock()
	if cur := s.runnerHandles[id]; cur == h {
		s.dropRunnerLocked(id)
	}
	if s.execLease != nil && s.execHolderID == id {
		// Issue #119: operator stop — the runner's worker returned and its
		// state is durable; release the lease from the issue-boundary
		// checkpoint so the next project may claim the slot.
		s.releaseExecLeaseLocked(id, "operator stop", ExecCheckpointIssueBoundary)
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
	s.refreshBeginAllowed()
	return nil
}

// runnerByIDLocked reports the live runner for id (nil when not running).
// Caller holds s.mu.
func (s *Supervisor) runnerByIDLocked(id string) *App {
	if idx, ok := s.runnerIDs[id]; ok {
		return s.runners[idx]
	}
	return nil
}

// runnerLive reports whether a live runner exists for id (issue #23).
func (s *Supervisor) runnerLive(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runnerByIDLocked(id) != nil
}

// runRegistryMutation runs one registry mutation against the durable overlay
// (issue #23). The registry's ops already validate against the merged view
// BEFORE writing, persist atomically, and drive the live-runner seam
// (LaunchProject/DrainProject). A test-constructed Supervisor without a
// registry fails closed.
func (s *Supervisor) runRegistryMutation(mutate func(*Registry) error) error {
	s.mu.Lock()
	reg := s.registry
	s.mu.Unlock()
	if reg == nil {
		return errors.New("registry unavailable")
	}
	if err := mutate(reg); err != nil {
		return err
	}
	// Every successful mutation can change the effective registry size (a
	// purge of a STOPPED project changes sole-ness without any live-set
	// change), so the /begin exception is re-evaluated here in addition to
	// the launch/drain refreshes.
	s.refreshBeginAllowed()
	return nil
}

// dropRunnerLocked removes a handle from the live set (runners + runnerIDs +
// runnerHandles). It requires s.mu held.
func (s *Supervisor) dropRunnerLocked(id string) {
	h := s.runnerHandles[id]
	if h == nil {
		return
	}
	if h.started && h.cancel != nil {
		h.cancel()
	}
	delete(s.runnerHandles, id)
	for i, r := range s.runners {
		if r == h.app {
			s.runners = append(s.runners[:i], s.runners[i+1:]...)
			break
		}
	}
	s.rebuildRunnerIDsLocked()
}

// rebuildRunnerIDsLocked recomputes the id -> index map after live-set
// changes (issue #23: runtime removal shifts indices; the /select cursor is
// id-based and survives). Requires s.mu held.
func (s *Supervisor) rebuildRunnerIDsLocked() {
	s.runnerIDs = make(map[string]int, len(s.runners))
	for i, r := range s.runners {
		s.runnerIDs[r.ctx.ID] = i
	}
}

// LaunchProject implements RegistryRunner (issue #23): the registry calls it
// after persisting an add/start.
func (s *Supervisor) LaunchProject(id string) error {
	return s.launchProject(id)
}

// DrainProject implements RegistryRunner (issue #23): the registry calls it
// before persisting a stop/remove.
func (s *Supervisor) DrainProject(id string) error {
	return s.drainProject(id)
}

// registryAdd implements /add <alias> <owner/repo> (issue #23, AC-2): the
// project is registered (validated + materialized against the merged view),
// persisted atomically and launched — no restart.
func (s *Supervisor) registryAdd(rest string) {
	fields := strings.Fields(rest)
	if len(fields) != 2 {
		s.notify("Usage: /add <alias> <owner/repo> — the project is registered and started immediately (no restart).")
		return
	}
	alias, repo := fields[0], fields[1]
	if err := s.runRegistryMutation(func(r *Registry) error {
		return r.Add(RegistryEntry{ID: alias, Repo: repo, Origin: registryOriginRuntime})
	}); err != nil {
		s.notify(err.Error())
		return
	}
	s.notify(fmt.Sprintf("Project %s registered and running (repo %s).", alias, repo))
}

// registryStop implements /stop <id> (issue #23, AC-1): drains the live runner
// FIRST, then persists state=stopped so a restart does not relaunch it. The
// state tree is kept; /start resumes the same project.
func (s *Supervisor) registryStop(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		s.notify("Usage: /stop <project-id> — archives the project (state kept); /start <project-id> resumes it without a restart.")
		return
	}
	if err := s.runRegistryMutation(func(r *Registry) error { return r.Stop(id) }); err != nil {
		s.notify(err.Error())
		return
	}
	s.notify(fmt.Sprintf("Project %s archived (state kept). /start %s resumes it without a restart.", id, id))
}

// registryStart implements /start <id> (issue #23, AC-1): validates that the
// project still materializes (SelectProject), persists state="" and relaunches
// the runner. A purged id is refused with the recovery path (/add).
func (s *Supervisor) registryStart(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		s.notify("Usage: /start <project-id> — resumes an archived project (no restart).")
		return
	}
	if s.runnerLive(id) {
		s.notify(fmt.Sprintf("Project %s is already running.", id))
		return
	}
	if err := s.runRegistryMutation(func(r *Registry) error { return r.Start(id) }); err != nil {
		s.notify(err.Error())
		return
	}
	s.notify(fmt.Sprintf("Project %s resumed and running.", id))
}

// registryRemove implements /remove <id> [purge] (issue #23, AC-3/AC-5).
// Without purge the project is archived immediately (drain + stopped, state
// kept). With purge a bounded confirmation is armed: deletion + tombstone
// happen only on "confirm remove <id> purge".
func (s *Supervisor) registryRemove(userID int64, rest string) {
	fields := strings.Fields(rest)
	if len(fields) == 0 || (len(fields) > 1 && fields[1] != "purge") {
		s.notify("Usage: /remove <project-id> [purge] — omit purge to archive (state kept); purge deletes the state tree after confirmation.")
		return
	}
	id := fields[0]
	if len(fields) == 2 {
		action := "remove " + id + " purge"
		s.pendingGlobalMu.Lock()
		s.pendingGlobal = &pendingGlobalAction{userID: userID, action: action, exp: time.Now().Add(globalConfirmTTL)}
		s.pendingGlobalMu.Unlock()
		s.notify(fmt.Sprintf("This will permanently delete project %s's state tree and keep a tombstone (the id stays reserved). Send `confirm remove %s purge` within 10 minutes to confirm.", id, id))
		return
	}
	if err := s.runRegistryMutation(func(r *Registry) error { return r.Remove(id, false) }); err != nil {
		s.notify(err.Error())
		return
	}
	s.notify(fmt.Sprintf("Project %s archived (state kept). /start %s resumes it; /remove %s purge deletes its state after confirmation.", id, id, id))
}

// registryInspect implements /inspect <id> (issue #23): the durable registry
// record for one project — lifecycle state, origin (config vs runtime),
// definition fields and updated_at. Purged tombstones are visible; unknown
// ids are refused with the usage line.
func (s *Supervisor) registryInspect(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		s.notify("Usage: /inspect <project-id> — show the durable registry record for one project.")
		return
	}
	s.mu.Lock()
	reg := s.registry
	s.mu.Unlock()
	if reg == nil {
		s.notify("Registry unavailable.")
		return
	}
	e, ok := reg.Inspect(id)
	if !ok {
		s.notify(fmt.Sprintf("Unknown project %q. /projects lists the registry.", id))
		return
	}
	state := e.State
	if state == "" {
		state = "active"
	}
	line := fmt.Sprintf("Project %s: state=%s origin=%s repo=%s", e.ID, state, e.Origin, e.Repo)
	if e.Milestone != "" {
		line += " milestone=" + e.Milestone
	}
	if e.StateDir != "" {
		line += " state_dir=" + e.StateDir
	}
	if !e.UpdatedAt.IsZero() {
		line += " updated=" + e.UpdatedAt.Format(time.RFC3339)
	}
	s.notify(line)
}

// --- issue #121: priority / scheduler / queue / nextproject controls ---

// registryPriority implements "/priority [<id> <int|reset>]". With no
// arguments it reports the effective priorities in drain order; with an id
// it validates and persists a runtime override atomically (invalid or unknown
// ids change nothing). Reordering affects future selection — the current
// holder is not preempted; /nextproject requests the explicit yield.
func (s *Supervisor) registryPriority(rest string) {
	fields := strings.Fields(strings.TrimSpace(rest))
	s.mu.Lock()
	reg := s.registry
	s.mu.Unlock()
	if reg == nil {
		s.notify("Registry unavailable.")
		return
	}
	if len(fields) == 0 {
		order := s.drainOrderSnapshot()
		mode := "parallel"
		if s.drainModeActive() {
			mode = "priority_drain"
		}
		if len(order) == 0 {
			s.notify(fmt.Sprintf("Scheduler mode: %s. Drain order: (empty).", mode))
			return
		}
		s.notify(fmt.Sprintf("Scheduler mode: %s. Drain order: %s. Set with: /priority <id> <int|reset>.", mode, strings.Join(order, " > ")))
		return
	}
	if len(fields) != 2 {
		s.notify("Usage: /priority <project-id> <int -1000..1000|reset> — or /priority to show the effective drain order.")
		return
	}
	id, arg := fields[0], fields[1]
	if _, ok := reg.Inspect(id); !ok {
		s.notify(fmt.Sprintf("Unknown project %q — /priority changed nothing. /projects lists the registry ids.", id))
		return
	}
	if arg == "reset" {
		if err := reg.SetPriority(id, 0, true); err != nil {
			s.notify("/priority failed: " + err.Error())
			return
		}
		s.applyPriorityOrderLocked()
		s.notify(fmt.Sprintf("Priority override cleared for %s — the configured priority applies again. Reordering affects future selection; /nextproject requests a safe yield now.", id))
		return
	}
	var prio int
	if !allDigits(arg) {
		s.notify(fmt.Sprintf("Invalid priority %q — /priority changed nothing. Use an integer in -1000..1000 or 'reset'.", arg))
		return
	}
	if n, err := strconv.Atoi(arg); err != nil || n < -1000 || n > 1000 {
		s.notify(fmt.Sprintf("Invalid priority %q — /priority changed nothing. Use an integer in -1000..1000 or 'reset'.", arg))
		return
	} else {
		prio = n
	}
	if err := reg.SetPriority(id, prio, false); err != nil {
		s.notify("/priority failed: " + err.Error())
		return
	}
	s.applyPriorityOrderLocked()
	s.notify(fmt.Sprintf("Priority override for %s set to %d (runtime override wins over config). Reordering affects future selection; /nextproject requests a safe yield now.", id, prio))
}

// allDigits reports whether s is a plain base-10 integer (optional leading
// sign), so "12abc" never coerces to 12.
func allDigits(s string) bool {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "+"), "-")
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// applyPriorityOrderLocked recomputes the drain order after a priority change.
func (s *Supervisor) applyPriorityOrderLocked() {
	s.launchMu.Lock()
	s.mu.Lock()
	s.refreshDrainOrderLocked()
	s.mu.Unlock()
	s.launchMu.Unlock()
}

// drainModeActive reports whether the exclusive drain scheduler is live.
func (s *Supervisor) drainModeActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drainPlanner != nil
}

// registryScheduler implements "/scheduler [<mode>]": with no argument it
// reports the mode, drain order, active project, next candidate, probe
// freshness and the last switch; with a mode it switches at runtime
// (persisted first; invalid modes change nothing).
func (s *Supervisor) registryScheduler(rest string) {
	arg := strings.TrimSpace(rest)
	if arg == "" {
		s.notify(s.schedulerReportLine())
		return
	}
	if arg == "default" {
		arg = ""
	}
	if err := s.SetSchedulerMode(arg); err != nil {
		s.notify("Scheduler switch refused: " + err.Error())
		return
	}
	mode := arg
	if mode == "" {
		mode = "default"
	}
	s.notify(fmt.Sprintf("Scheduler mode set to %q (persisted; survives restart). Drain/parallel transition happens at safe checkpoints — no issue is lost.", mode))
}

// schedulerReportLine builds the "/scheduler" status report. It is shared by
// the textual command and the issue #129 interactive menu, so both always
// carry the SAME information (mode, order, active project, next candidate and
// last switch).
func (s *Supervisor) schedulerReportLine() string {
	order := s.drainOrderSnapshot()
	s.mu.Lock()
	active := ""
	for id, h := range s.runnerHandles {
		if h.started {
			active = id
			break
		}
	}
	var next string
	if s.drainPlanner != nil {
		if active != "" {
			next = s.drainPlanner.NextAfter(active)
		}
		if next == "" {
			next = s.drainPlanner.Candidate()
		}
	}
	sw := s.lastSwitch
	mode := "parallel"
	if s.drainPlanner != nil {
		mode = "priority_drain"
	}
	s.mu.Unlock()
	line := "Scheduler: " + mode
	if len(order) > 0 {
		line += " | order: " + strings.Join(order, " > ")
	}
	if active != "" {
		line += " | active: " + active
		if res, ok := s.queueInfo(active); ok {
			line += " [" + string(res.State)
			if res.State == QueueRunnable {
				line += fmt.Sprintf(", %d eligible", len(res.Runnable))
			}
			line += "]"
		}
	}
	if next != "" {
		line += " | next candidate: " + next
	}
	if !sw.At.IsZero() {
		line += " | last switch: " + sw.Reason
		if sw.From != "" {
			line = fmt.Sprintf("%s (%s → %s)", line, sw.From, sw.To)
		}
		line += " at " + sw.At.Format(time.RFC3339)
	}
	return line
}

// registrySchedulerModeLocked describes the effective scheduler mode.
func (s *Supervisor) registrySchedulerModeLocked() string {
	switch {
	case s.drainPlanner != nil:
		return "priority_drain (runtime)"
	default:
		return "parallel"
	}
}

// registryQueue implements "/queue": the per-project queue classification.
// Blocked and empty are ALWAYS distinct, and counts are only reported when
// the bounded probe actually produced them (never guessed).
func (s *Supervisor) registryQueue() {
	order := s.drainOrderSnapshot()
	s.mu.Lock()
	mode := s.registrySchedulerModeLocked()
	s.mu.Unlock()
	if len(order) == 0 {
		s.notify("Queue report: no projects.")
		return
	}
	line := "Queue report (" + mode + "): "
	first := true
	for _, entry := range order {
		id := entry
		if i := strings.IndexByte(entry, '('); i >= 0 {
			id = entry[:i]
		}
		res, ok := s.queueInfo(id)
		if !first {
			line += " | "
		}
		first = false
		if !ok {
			line += id + ": unknown (not probed yet)"
			continue
		}
		line += id + ": " + string(res.State)
		switch res.State {
		case QueueRunnable:
			line += fmt.Sprintf(" (%d eligible)", len(res.Runnable))
		case QueueBlocked:
			line += " (" + res.Reason + ")"
		case QueueUnknown:
			line += " (" + res.Reason + ")"
		}
		if !res.ProbedAt.IsZero() {
			line += " probed " + time.Since(res.ProbedAt).Round(time.Second).String() + " ago"
		}
	}
	s.notify(line)
}

// registryNextProject implements "/nextproject": an explicit safe yield from
// the current holder. The worker is cancelled with a bounded deadline and
// persists its state (the execution lease records the issue_boundary
// checkpoint); the slot then rotates to the next drain candidate. Parallel
// mode has no slot to rotate — the command says so instead of acting.
func (s *Supervisor) registryNextProject() {
	s.launchMu.Lock()
	s.mu.Lock()
	if s.drainPlanner == nil {
		s.mu.Unlock()
		s.launchMu.Unlock()
		s.notify("nextproject requires scheduler.mode priority_drain (no exclusive slot to yield in parallel mode).")
		return
	}
	var holder string
	for id, h := range s.runnerHandles {
		if h.started && h.cancel != nil {
			holder = id
			s.drainPlanner.MarkFailed(id)
			s.pendingExec = &execRelease{id: id, checkpoint: ExecCheckpointIssueBoundary, reason: "operator nextproject"}
			h.preempted = true
			h.cancel()
			break
		}
	}
	next := s.drainPlanner.NextAfter(holder)
	if next == "" {
		next = s.drainPlanner.Candidate()
	}
	if holder != "" {
		s.lastSwitch = schedulerSwitch{At: time.Now().UTC(), From: holder, To: next, Reason: "operator nextproject"}
	}
	s.mu.Unlock()
	s.launchMu.Unlock()
	if holder == "" {
		s.notify("No active project to yield — the next candidate will start on its own: " + next)
		return
	}
	s.notify(fmt.Sprintf("Safe yield requested for %s: the worker stops at its next checkpoint (durable state kept, lease released on return). Next candidate: %s.", holder, next))
}

// drainOrderSnapshot renders the current drain order for reports: ids in
// order with their effective priorities and the override marker.
func (s *Supervisor) drainOrderSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	order := idsOf(s.runners)
	if s.drainPlanner != nil {
		order = s.drainPlanner.order
	}
	out := make([]string, 0, len(order))
	for _, id := range order {
		mark := ""
		if s.registry != nil {
			if _, ok := s.registry.Priority(id); ok {
				mark = " (override)"
			}
		}
		out = append(out, fmt.Sprintf("%s(prio %d%s)", id, s.priorityFor(id), mark))
	}
	return out
}

// confirmRemove executes a pending /remove <id> purge confirmation (issue #23,
// AC-5): same user, exact scope and live TTL — never guessed.
func (s *Supervisor) confirmRemove(userID int64, id string) {
	action := "remove " + id + " purge"
	s.pendingGlobalMu.Lock()
	pending := s.pendingGlobal
	matched := pending != nil && pending.userID == userID && pending.action == action && !pending.exp.Before(time.Now())
	if matched {
		s.pendingGlobal = nil
	}
	s.pendingGlobalMu.Unlock()
	if !matched {
		s.notify("Nothing to confirm (no pending \"" + action + "\" confirmation, or it expired). Send /remove " + id + " purge first.")
		return
	}
	if err := s.runRegistryMutation(func(r *Registry) error { return r.Remove(id, true) }); err != nil {
		s.notify(err.Error())
		return
	}
	s.notify(fmt.Sprintf("Project %s removed: state tree deleted, tombstone kept. /add %s re-registers it.", id, id))
}

// poll is the single shared Telegram loop for the whole registry (AC-2): one
// getUpdates stream, one persisted offset, commands routed to the owning
// runner. It mirrors Telegram.Poll but decouples the offset from any single
// runner's state so every project shares the same bot cursor.
func (s *Supervisor) poll(ctx context.Context) {
	offset := s.loadOffset()
	for ctx.Err() == nil {
		// Coordination gate (issue #24 AC-1): only the poll-lease holder may
		// call getUpdates for this bot token. A non-holder — or an unreachable
		// store (fail closed) — waits locally with bounded cadence and NEVER
		// polls: two pollers on one token consume each other's updates.
		if s.leaser != nil && s.pollLeaseKey != "" {
			if err := s.leaser.PollLease(ctx, s.pollLeaseKey); err != nil {
				if ctx.Err() != nil {
					return
				}
				s.logPollLease(err)
				_ = wait(ctx, s.coordWaitInterval())
				continue
			}
		}
		// Native command menu (issue #128): the supervisor owns the bot and
		// is the ONLY controller that registers the registry-wide menu. The
		// call sits behind the poll-lease gate, is bounded and non-fatal.
		s.telegram.SyncCommandMenuOnce(ctx, &App{cfg: s.cfg}, true)
		pollCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		var updates []telegramUpdate
		err := s.telegram.request(pollCtx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 30, "allowed_updates": []string{"message", "callback_query"},
		}, &updates)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("Telegram polling: %s", s.telegram.Redact(err.Error()))
			_ = wait(ctx, 5*time.Second)
			continue
		}
		for _, u := range updates {
			if u.UpdateID < offset {
				continue
			}
			if u.Message.Chat.ID == s.telegram.chatID && !u.Message.From.IsBot && strings.TrimSpace(u.Message.Text) != "" {
				s.route(ctx, u.Message.From.UserID, u.Message.Text)
			}
			// Inline-keyboard callbacks (ALREADY_DONE decision buttons): route by
			// the project id embedded in the button's callback_data (no free text
			// to strip), then answer so the client spinner clears.
			if u.CallbackQuery.ID != "" && u.CallbackQuery.From.UserID != 0 && s.telegram.ownsChat(u.CallbackQuery.Message.Chat.ID) {
				s.routeCallback(ctx, u.CallbackQuery.From.UserID, u.CallbackQuery.Data)
				acCtx, acCancel := context.WithTimeout(ctx, 10*time.Second)
				_ = s.telegram.AnswerCallback(acCtx, u.CallbackQuery.ID)
				acCancel()
			}
			if err := s.saveOffset(u.UpdateID + 1); err != nil {
				log.Printf("Unable to persist Telegram offset: %v", err)
				break
			}
			offset = u.UpdateID + 1
		}
	}
}

// route dispatches one incoming Telegram message (issue #22): the registry-
// wide allowlist gate first (AC-3), then registry-level commands (AC-1/AC-2),
// then per-project routing. With a single runner every remaining message goes
// to it (no id needed). With multiple runners the target is the trailing
// project-id token, or the caller's /select cursor when the command is
// unqualified; an unresolvable target is never guessed — the operator gets
// usage instead (AC-2).
func (s *Supervisor) route(ctx context.Context, userID int64, text string) {
	// AC-3: registry-wide allowlist gate. Supervisor-level commands run below
	// before any runner delegation, so the Supervisor applies the same check
	// App.HandleTelegram uses: unauthorized users are answered once and never
	// reach any command, read-only or otherwise.
	if s.cfg.AuthorizedUserID > 0 && userID != s.cfg.AuthorizedUserID {
		s.notify("Access denied. Only authorized users can control this bot.")
		return
	}
	// Registry-level commands (issue #22) are handled at the Supervisor level
	// for every registry — including single-project ones — so the command
	// surface is identical regardless of registry size. They are intercepted
	// BEFORE trailing-id stripping: the scope keyword "all" and the registry
	// command names themselves are never misread as project ids.
	if handled := s.routeRegistryCommand(ctx, userID, text); handled {
		return
	}
	// Snapshot the live runner set: it changes at runtime (issue #23), so
	// routing must never observe a torn runners/runnerIDs pair.
	selected := s.selectedID(userID)
	s.mu.Lock()
	runners := make([]*App, len(s.runners))
	copy(runners, s.runners)
	ids := idsOf(runners)
	var (
		targetIdx  int
		targetText string
		unknownID  string
		haveTarget bool
	)
	if len(runners) == 1 {
		// Single runner: every remaining command goes to it (no id needed).
		targetIdx, targetText, haveTarget = 0, text, true
	} else if commandText, id, found := stripTrailingProjectID(text, ids); found {
		if idx, ok := s.runnerIDs[id]; ok {
			targetIdx, targetText, haveTarget = idx, commandText, true
		} else {
			unknownID = id
		}
	} else if selected != "" {
		if idx, ok := s.runnerIDs[selected]; ok {
			targetIdx, targetText, haveTarget = idx, text, true
		}
		// selected but not live: answered below
	}
	s.mu.Unlock()
	if len(runners) == 1 {
		runners[0].HandleTelegram(ctx, userID, text)
		return
	}
	if unknownID != "" {
		s.notify(fmt.Sprintf("Unknown project %q (valid: %s).", unknownID, strings.Join(ids, ", ")))
		return
	}
	if haveTarget {
		runners[targetIdx].HandleTelegram(ctx, userID, targetText)
		return
	}
	// Unqualified command: the user's /select cursor targets it when set and
	// live (AC-4); a cursor on a stopped/removed project is reported, never
	// guessed; otherwise fail closed — a state-changing command gets explicit
	// usage guidance, anything else the generic routing hint.
	if selected != "" {
		s.notify(fmt.Sprintf("Project %s is not running. /start %s resumes it (no restart).", selected, selected))
		return
	}
	cmd := commandName(text)
	if stateChangingCommands[cmd] {
		s.notify(fmt.Sprintf("%s can change a project's state and needs a target. Append the project id as the last word (e.g. %s %s) or /select <id> to set your default project. Projects: %s.",
			cmd, cmd, ids[0], strings.Join(ids, ", ")))
		return
	}
	s.notify(fmt.Sprintf("Multiple projects running (%s). Address one by appending its id as the last word, e.g. /status %s.", strings.Join(ids, ", "), ids[0]))
}

// routeCallback dispatches one inline-keyboard callback (ALREADY_DONE decision
// buttons). The button's callback_data is "<project id>|<action>" when the
// registry has multiple runners (embedded by App.callbackData at render time)
// or a bare action from a single-runner context. Like route, an unresolvable
// target is never guessed — the operator gets guidance.
func (s *Supervisor) routeCallback(ctx context.Context, userID int64, data string) {
	// AC-3 parity with route: unauthorized users are answered once and never
	// reach any action.
	if s.cfg.AuthorizedUserID > 0 && userID != s.cfg.AuthorizedUserID {
		s.notify("Access denied. Only authorized users can control this bot.")
		return
	}
	// Interactive keypad flows (issue #129): "k:"-prefixed tokens advance a
	// server-bound registry menu; the legacy "<project id>|<action>" routing
	// is untouched for everything else.
	if strings.HasPrefix(data, keypadCallbackPrefix) {
		s.handleSupervisorKeypad(ctx, userID, s.cfg.TelegramChatID, data)
		return
	}
	projID, action := "", data
	if i := strings.Index(data, "|"); i >= 0 {
		projID, action = data[:i], data[i+1:]
	}
	s.mu.Lock()
	runners := make([]*App, len(s.runners))
	copy(runners, s.runners)
	idx, ok := -1, false
	if projID != "" {
		if i, found := s.runnerIDs[projID]; found {
			idx, ok = i, true
		}
	} else if len(runners) == 1 {
		idx, ok = 0, true
	}
	s.mu.Unlock()
	if len(runners) == 0 {
		s.notify("No projects are running, so this button has nowhere to go. Send /projects to see the registry.")
		return
	}
	if !ok {
		s.notify(fmt.Sprintf("Cannot route this button to project %q. Send the equivalent command with the project id as the last word (e.g. /close). Projects: %s.", projID, strings.Join(idsOf(runners), ", ")))
		return
	}
	if action == "" {
		s.notify("Unknown button. Send /help for the command list.")
		return
	}
	runners[idx].HandleTelegramCallback(ctx, userID, action)
}

// routeRegistryCommand handles registry-level commands (issues #22/#23) at
// the Supervisor level: /projects, /status all, /select, /pause all, /resume
// all, the runtime registry ops (/add, /stop, /start <id>, /remove <id>
// [purge], /inspect <id>), the multi-project /help, and the "confirm ..."
// replies that arm and execute the bounded confirmations. It returns
// handled=true when the message was a registry command (never delegated to a
// runner). Registry ops are intercepted BEFORE trailing-id stripping: the
// scope keywords and the command arguments are never misread as project ids.
func (s *Supervisor) routeRegistryCommand(ctx context.Context, userID int64, text string) bool {
	text = strings.TrimSpace(text)
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return false
	}
	cmd := strings.SplitN(parts[0], "@", 2)[0]
	rest := strings.TrimSpace(strings.TrimPrefix(text, parts[0]))
	switch cmd {
	case "/projects":
		s.notify(s.projectListing())
		return true
	case "/select":
		// Bare /select keeps its issue #22 reporting contract; the selector
		// menu is offered by the state-changing commands below.
		s.selectProject(userID, rest)
		return true
	case "/help":
		s.notify(supervisorHelp())
		return true
	case "/status":
		if rest == "all" {
			s.notify(s.Status())
			return true
		}
		return false
	case "/pause":
		if rest == "all" {
			s.pauseAll(userID)
			return true
		}
		// Issue #129: a cursorless bare /pause (the ambiguous case the
		// issue-22 guard used to reject) opens the project selector; with a
		// /select cursor or a single project the textual routing is exact
		// and stays byte-compatible.
		if rest == "" && s.selectedID(userID) == "" && s.offerSupervisorKeypad(ctx, cmd, userID) {
			return true
		}
		return false
	case "/resume":
		if rest == "all" {
			s.resumeAll()
			return true
		}
		if rest == "" && s.selectedID(userID) == "" && s.offerSupervisorKeypad(ctx, cmd, userID) {
			return true
		}
		return false
	case "/add":
		s.registryAdd(rest)
		return true
	case "/stop":
		s.registryStop(rest)
		return true
	case "/start":
		// Bare /start falls through to per-project routing: on a single-runner
		// registry it is the legacy /begin alias (beginAllowed).
		if rest == "" {
			return false
		}
		s.registryStart(rest)
		return true
	case "/remove":
		s.registryRemove(userID, rest)
		return true
	case "/inspect":
		s.registryInspect(rest)
		return true
	case "/priority":
		if rest == "" && s.offerSupervisorKeypad(ctx, cmd, userID) {
			return true
		}
		s.registryPriority(rest)
		return true
	case "/scheduler":
		if rest == "" && s.offerSupervisorKeypad(ctx, cmd, userID) {
			return true
		}
		s.registryScheduler(rest)
		return true
	case "/queue":
		s.registryQueue()
		return true
	case "/nextproject":
		s.registryNextProject()
		return true
	}
	// "confirm ..." — the explicit confirmation replies (issue #22 AC-4 for
	// /pause all; issue #23 AC-5 for /remove <id> purge). Only the exact
	// scopes are accepted; anything else is refused, never routed to a runner.
	if cmd == "confirm" {
		fields := strings.Fields(text)
		if len(fields) == 3 && fields[2] == "all" && (fields[1] == "pause" || fields[1] == "resume") {
			s.confirmGlobal(userID, fields[1])
			return true
		}
		if len(fields) == 4 && fields[1] == "remove" && fields[3] == "purge" {
			s.confirmRemove(userID, fields[2])
			return true
		}
		s.notify("Nothing to confirm. Use /pause all to request a registry-wide pause or /remove <id> purge to delete a project after confirmation.")
		return true
	}
	return false
}

// selectProject sets (or reports) the caller's default project for
// unqualified commands (issue #22, AC-2/AC-4). The selection is session-
// scoped: a UI cursor held in memory per user under selectedMu. It is not
// durable — a restart reverts to the no-selection guard, which is the safe
// direction. Unknown ids are refused with the valid list, never guessed.
// The cursor stores the project ID (issue #23): ids survive runtime runner
// removal; resolution to a live runner happens at route time.
func (s *Supervisor) selectProject(userID int64, id string) {
	if id == "" {
		if cur := s.selectedID(userID); cur != "" {
			s.notify("Default project: " + cur + ". Unqualified commands target it until you /select another.")
		} else {
			s.notify("No default project selected. Usage: /select <id> (valid ids: " + strings.Join(s.ids(), ", ") + ")")
		}
		return
	}
	s.mu.Lock()
	_, known := s.runnerIDs[id]
	s.mu.Unlock()
	if !known {
		s.notify(fmt.Sprintf("Unknown project %q (valid: %s).", id, strings.Join(s.ids(), ", ")))
		return
	}
	s.selectedMu.Lock()
	if s.selected == nil { // test-constructed supervisors may omit the map
		s.selected = map[int64]string{}
	}
	s.selected[userID] = id
	s.selectedMu.Unlock()
	s.notify("Default project set to " + id + ". Unqualified commands now target " + id + " until you /select another.")
}

// selectedID reports the caller's selected project id ("" when unset).
func (s *Supervisor) selectedID(userID int64) string {
	s.selectedMu.Lock()
	defer s.selectedMu.Unlock()
	return s.selected[userID]
}

// selectedFor resolves the caller's selected project id to a live runner
// index (issue #22, AC-2; issue #23: ids survive runtime removal). A cursor
// whose project is not currently running reports absent — route answers with
// /start guidance instead of guessing.
func (s *Supervisor) selectedFor(userID int64) (int, bool) {
	id := s.selectedID(userID)
	if id == "" {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, ok := s.runnerIDs[id]
	return idx, ok
}

// commandName extracts the slash-command token of a message (bot suffix
// stripped), matching the runner's parser in HandleTelegram.
func commandName(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	return strings.SplitN(fields[0], "@", 2)[0]
}

// stateChangingCommands are the commands that must never be guessed at when
// multiple projects exist and the caller has no /select cursor (issue #22,
// AC-2): each one mutates a project's state, so an unqualified invocation is
// rejected with usage guidance instead of routed.
var stateChangingCommands = map[string]bool{
	"/pause":         true,
	"/resume":        true,
	"/retry":         true,
	"/skip":          true,
	"/fix":           true,
	"/reset":         true,
	"/close":         true,
	"/reinvestigate": true,
}

// globalConfirmTTL bounds how long a /pause all confirmation stays valid
// (issue #22, AC-4): an accidental or injected message cannot freeze the
// registry later than this.
const globalConfirmTTL = 10 * time.Minute

// pendingGlobalAction is the in-flight registry-wide confirmation, held under
// pendingGlobalMu (issue #22, AC-4).
type pendingGlobalAction struct {
	userID int64
	action string // "pause"
	exp    time.Time
}

// pauseAll implements /pause all (issue #22, AC-4). A single-project registry
// executes immediately (no confirmation round-trip). A multi-project registry
// arms a bounded confirmation: the operator must reply "confirm pause all".
func (s *Supervisor) pauseAll(userID int64) {
	s.mu.Lock()
	count, ids := len(s.runners), idsOf(s.runners)
	s.mu.Unlock()
	if count == 1 {
		s.applyGlobal("pause")
		return
	}
	s.pendingGlobalMu.Lock()
	s.pendingGlobal = &pendingGlobalAction{userID: userID, action: "pause", exp: time.Now().Add(globalConfirmTTL)}
	s.pendingGlobalMu.Unlock()
	s.notify(fmt.Sprintf("/pause all will pause ALL %d projects (%s). Send `confirm pause all` within 10 minutes to confirm.", count, strings.Join(ids, ", ")))
}

// resumeAll implements /resume all (issue #22, AC-4): resuming only un-pauses,
// so it executes directly (still authorized via route). Any pending pause
// confirmation is voided: the state it described no longer holds.
func (s *Supervisor) resumeAll() {
	s.pendingGlobalMu.Lock()
	s.pendingGlobal = nil
	s.pendingGlobalMu.Unlock()
	s.applyGlobal("resume")
}

// confirmGlobal executes the pending registry-wide action after its explicit
// confirmation reply (issue #22, AC-4). It requires the same user, the same
// action and a live TTL; any mismatch is refused, never guessed.
func (s *Supervisor) confirmGlobal(userID int64, action string) {
	s.pendingGlobalMu.Lock()
	pending := s.pendingGlobal
	matched := pending != nil && pending.userID == userID && pending.action == action && !pending.exp.Before(time.Now())
	if matched {
		s.pendingGlobal = nil
	}
	s.pendingGlobalMu.Unlock()
	if !matched {
		s.notify("Nothing to confirm (no pending \"" + action + " all\" confirmation, or it expired). Send /" + action + " all first.")
		return
	}
	s.applyGlobal(action)
}

// applyGlobal applies a registry-wide pause/resume to every runner (issue
// #22, AC-4). Each write goes through the runner's own atomic state path.
func (s *Supervisor) applyGlobal(action string) {
	s.mu.Lock()
	runners := make([]*App, len(s.runners))
	copy(runners, s.runners)
	ids := idsOf(runners)
	s.mu.Unlock()
	for _, r := range runners {
		_ = r.update(func(st *State) {
			if action == "pause" {
				st.Paused = true
			} else {
				st.Paused, st.ChatMode = false, false
			}
		})
	}
	if action == "pause" {
		s.notify(fmt.Sprintf("Paused all %d projects (%s). Use /resume all to restart them.", len(runners), strings.Join(ids, ", ")))
	} else {
		s.notify(fmt.Sprintf("Resumed all %d projects (%s).", len(runners), strings.Join(ids, ", ")))
	}
}

// projectListing renders the /projects output (issue #22, AC-1): one line per
// project with alias, repo, issue (number + title), phase, paused/blocked
// reason, followed by the shared backend pool section when it has content.
// It never prints credentials, recovery-prompt content or chat history.
func (s *Supervisor) projectListing() string {
	s.mu.Lock()
	runners := make([]*App, len(s.runners))
	copy(runners, s.runners)
	s.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "Projects (%d):\n", len(runners))
	for _, r := range runners {
		b.WriteString(s.projectOverview(r))
	}
	if section := s.archivedSection(); section != "" {
		b.WriteString(section)
		b.WriteString("\n")
	}
	if section := s.pool.poolSummary(); section != "" {
		b.WriteString(section)
	}
	return strings.TrimRight(b.String(), "\n")
}

// archivedSection renders the archived (stopped) projects of the durable
// registry (issue #23): visible so the operator knows what /start can resume.
// A test-constructed Supervisor without a registry renders nothing.
func (s *Supervisor) archivedSection() string {
	s.mu.Lock()
	reg := s.registry
	s.mu.Unlock()
	if reg == nil {
		return ""
	}
	stopped := reg.StoppedIDs()
	if len(stopped) == 0 {
		return ""
	}
	return "Archived: " + strings.Join(stopped, ", ") + " (/start <id> resumes)"
}

// projectOverview renders one project's /projects line (issue #22, AC-1):
// alias, repo, issue number + title (or "no active issue"), phase,
// paused/blocked state and the truncated failure reason.
func (s *Supervisor) projectOverview(r *App) string {
	st := r.snapshot()
	line := "  " + r.ctx.ID + " (" + r.ctx.Repo + "): "
	if st.Issue.Number > 0 {
		line += fmt.Sprintf("issue #%d %q", st.Issue.Number, truncate(st.Issue.Title, 120))
	} else {
		line += "no active issue"
	}
	line += " | phase: " + st.Phase
	if st.Paused {
		line += " | paused"
	}
	if st.BlockedPhase != "" {
		line += " | blocked on " + st.BlockedPhase
	}
	if st.LastError != "" {
		line += ": " + truncate(st.LastError, 200)
	}
	// Coordination (issue #24, AC-1 display): the instance identity and the
	// active issue's lease state. Appended only in distributed mode —
	// standalone /projects output stays byte-identical. It never contains a
	// token: owners are instance identities.
	if suffix := coordinationOverviewSuffix(r, st); suffix != "" {
		line += suffix
	}
	return line + "\n"
}

// coordinationOverviewSuffix renders the /projects coordination tail
// (issue #24): " | instance: <id>" and " | lease: held(gen) | none | held-by
// <owner>" for the runner's active issue lease. Empty in standalone mode
// (nil leaser) or when no issue is active.
func coordinationOverviewSuffix(r *App, st State) string {
	if r.leaser == nil {
		return ""
	}
	suffix := " | instance: " + r.leaser.Identity().ID
	if st.Issue.Number == 0 {
		return suffix
	}
	repo := st.Repo
	if repo == "" {
		repo = r.cfg.Repo
	}
	key := IssueResourceKey(repo, st.Issue.Number)
	info, err := r.leaser.store.Peek(context.Background(), key)
	if err != nil {
		suffix += " | lease: store unreachable"
		return suffix
	}
	gen := r.leaser.HoldGen(key)
	switch {
	case gen != 0 && info.Held && info.Owner == r.leaser.Identity().ID:
		suffix += fmt.Sprintf(" | lease: held (gen %d)", gen)
	case info.Held:
		suffix += " | lease: held-by " + info.Owner
	case gen != 0:
		suffix += " | lease: expired (stale)"
	default:
		suffix += " | lease: none"
	}
	return suffix
}

// supervisorHelp is the multi-project /help text (issue #22): the registry
// commands plus the trailing-id routing syntax. The legacy single-project
// /help text is unchanged (byte-identical, AC-9).
func supervisorHelp() string {
	return `Commands (multi-project registry):
/projects: list every project (issue, phase, paused/blocked, backend pool)
/status all: full registry status
/status <id>: inspect one project
/select <id>: set your default project for unqualified commands
/pause all: pause every project (asks for confirmation)
/resume all: resume every project
/add <alias> <owner/repo>: register and start a project at runtime (no restart)
/stop <id>: archive a project (state kept; not relaunched on restart)
/start <id>: resume an archived project (no restart)
/remove <id> [purge]: archive a project; purge deletes its state tree after confirmation
/inspect <id>: show one project's durable registry record (state, origin, definition)
/priority [<id> <int|reset>]: show effective priorities (drain order) or set/clear a runtime priority override (no restart; future selection)
/scheduler: show the scheduling mode, drain order, active project, next candidate and last switch
/scheduler <parallel|priority_drain|default>: switch mode at runtime (default resets to config.yaml; workers drain to safe checkpoints)
/queue: per-project queue classification (runnable/blocked/empty/unknown) with freshness when probed
/nextproject: request a safe yield from the current project (stops at the next checkpoint; the slot advances)
<command> <id>: run /status, /models, /use, /pause, /resume, /retry, /skip, /fix, /chat, /ask, /close, /reinvestigate, /exit on one project — the project id goes LAST
Unqualified commands only run after /select <id>. /begin is not available in multi-project mode (except a single-project registry).`
}

// stripTrailingProjectID splits a multi-project command into its text and the
// trailing project-id token. The id must be the last whitespace-separated token
// and match a known enabled project id; otherwise found=false and the message
// is returned intact (never routed to the wrong project).
func stripTrailingProjectID(text string, ids []string) (string, string, bool) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return text, "", false
	}
	last := fields[len(fields)-1]
	if !knownProjectID(last, ids) {
		return text, "", false
	}
	return strings.Join(fields[:len(fields)-1], " "), last, true
}

func knownProjectID(token string, ids []string) bool {
	for _, id := range ids {
		if token == id {
			return true
		}
	}
	return false
}

// notify sends a registry-level notification to the shared bot (and logs it).
// The message is prefixed with the "supervisor" alias so an operator can tell
// registry-level notifications apart from a project's scoped notifications
// (issue #22, AC-6).
func (s *Supervisor) notify(message string) {
	msg := "supervisor | " + message
	log.Println(msg)
	if s.telegram == nil {
		return
	}
	pendingNotifies.Add(1)
	go func() {
		defer pendingNotifies.Add(-1)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := sendTelegram(s.telegram, ctx, msg); err != nil {
			log.Printf("Telegram notification failed: %s", s.telegram.Redact(err.Error()))
		}
	}()
}

// idsOf extracts the project ids of a live runner slice (order preserved).
func idsOf(runners []*App) []string {
	ids := make([]string, len(runners))
	for i, r := range runners {
		ids[i] = r.ctx.ID
	}
	return ids
}

// Status aggregates the registry status for /status all (issue #22, AC-1):
// each runner's self-describing multi-project status (alias + repo header,
// issue, phase, pause/block state, models, backends) followed by the shared
// backend pool section when it has content.
func (s *Supervisor) Status() string {
	s.mu.Lock()
	runners := make([]*App, len(s.runners))
	copy(runners, s.runners)
	ids := idsOf(runners)
	s.mu.Unlock()
	var b strings.Builder
	if len(runners) > 1 {
		fmt.Fprintf(&b, "Registry: %d projects (%s)\n", len(runners), strings.Join(ids, ", "))
	}
	// Coordination section (issue #24, AC-1/AC-5): instance identity and the
	// shared poll lease state. Empty in standalone mode (byte-identical).
	if section := s.coordinationStatus(); section != "" {
		b.WriteString(section)
		b.WriteString("\n")
	}
	for _, r := range runners {
		b.WriteString(r.Status())
		b.WriteString("\n")
	}
	// Archived projects (issue #23): visible so the operator knows what
	// /start can resume. Omitted when nothing is archived (byte-identical).
	if section := s.archivedSection(); section != "" {
		b.WriteString(section)
		b.WriteString("\n")
	}
	// Backend pool section (issue #20, AC-6): per-backend held/queue, per-
	// project wait reason. Omitted when the pool is empty/permissive so a
	// feature-off registry renders exactly as before (byte-identical).
	if section := s.pool.poolSummary(); section != "" {
		b.WriteString("\n")
		b.WriteString(section)
	}
	return strings.TrimRight(b.String(), "\n")
}

// coordinationStatus renders the registry-level coordination section for
// /status all (issue #24): the instance identity and the shared Telegram poll
// lease state. Empty when coordination is off (byte-identical /status). It
// never contains a token: the key is a SHA-256 prefix and owners are instance
// identities.
func (s *Supervisor) coordinationStatus() string {
	if s.leaser == nil {
		return ""
	}
	id := s.leaser.Identity()
	line := "Coordination: distributed, instance " + id.ID
	if s.pollLeaseKey != "" {
		if info, err := s.leaser.store.Peek(context.Background(), s.pollLeaseKey); err == nil {
			switch {
			case s.leaser.Hold(s.pollLeaseKey):
				line += "; telegram poll: polling (lease held)"
			case info.Held:
				line += "; telegram poll: waiting (owned by " + info.Owner + ")"
			default:
				line += "; telegram poll: no active lease"
			}
		}
	}
	return line
}

// logPollLease reports a failed poll-lease check, throttled to one line per
// 30s (throttled on the supervisor's mu; pollLeaseLogged is only touched from
// the poll goroutine, the only caller).
func (s *Supervisor) logPollLease(err error) {
	var held *LeaseHeldError
	s.mu.Lock()
	stale := s.pollLeaseLogged.IsZero() || time.Since(s.pollLeaseLogged) > 30*time.Second
	if stale {
		s.pollLeaseLogged = time.Now()
	}
	s.mu.Unlock()
	if !stale {
		return
	}
	if errors.As(err, &held) {
		log.Printf("coordination: telegram poll lease owned by %s (until %s); this instance waits locally without calling getUpdates", held.Owner, held.Expires.UTC().Format(time.RFC3339))
	} else {
		log.Printf("coordination: telegram poll lease unavailable (failing closed, no getUpdates): %v", err)
	}
}

// coordWaitInterval bounds a non-holder's local wait between lease checks:
// the coordinator's renew interval when set, else 5s.
func (s *Supervisor) coordWaitInterval() time.Duration {
	if s.coordRenew > 0 {
		return s.coordRenew
	}
	return 5 * time.Second
}

// ids returns the live runner project ids in stable order (issue #23: the
// live set changes at runtime, so it is snapshotted under mu).
func (s *Supervisor) ids() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return idsOf(s.runners)
}

// loadOffset reads the persisted shared Telegram cursor (0 when absent).
func (s *Supervisor) loadOffset() int64 {
	data, err := os.ReadFile(s.statePath)
	if err != nil {
		return 0
	}
	var st SupervisorState
	if err := json.Unmarshal(data, &st); err != nil {
		return 0
	}
	return st.TelegramOffset
}

// saveOffset persists the shared Telegram cursor atomically.
func (s *Supervisor) saveOffset(offset int64) error {
	return atomicJSON(s.statePath, SupervisorState{TelegramOffset: offset})
}

// enabledProjectIDs returns the enabled project ids in config order (the
// Supervisor's stable runner order). Enabled means Enabled unset or true.
func enabledProjectIDs(cfg Config) []string {
	var ids []string
	for _, p := range cfg.Projects {
		if p.Enabled == nil || *p.Enabled {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// maxParallelOf resolves workers.max_parallel, defaulting to 1 (AC-6: existing
// configs keep single-runner behavior until the operator raises the knob).
func maxParallelOf(cfg Config) int {
	mp := cfg.Workers.MaxParallel
	if mp < 1 {
		mp = 1
	}
	return mp
}

// priorityOf resolves the priority of the selected project in a materialized
// effective config (issue #20): the BackendPool uses it to order waiters on a
// saturated backend (higher first). In legacy single-project mode there is no
// registry entry, so the priority is 0 (baseline).
func priorityOf(cfg Config) int {
	if cfg.SelectedProjectID == "" {
		return 0
	}
	for _, p := range cfg.Projects {
		if p.ID == cfg.SelectedProjectID {
			return p.Priority
		}
	}
	return 0
}

// runBounded runs one worker per item concurrently, at most n items in flight
// (n <= 0 means unbounded). It is the shared concurrency primitive for the
// Supervisor and for the race/integration tests (AC-5). Workers write to their
// own result slot, so concurrent writes never race. Returns per-item errors.
func runBounded[T any](ctx context.Context, n int, items []T, worker func(ctx context.Context, item T) error) []error {
	if n <= 0 {
		n = len(items)
	}
	if n < 1 {
		n = 1
	}
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	errs := make([]error, len(items))
	for i, item := range items {
		wg.Add(1)
		go func(i int, item T) {
			defer wg.Done()
			if ctx.Err() != nil {
				errs[i] = ctx.Err()
				return
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = worker(ctx, item)
		}(i, item)
	}
	wg.Wait()
	return errs
}

// runIDCounter backs newRunID: a process-unique, monotonically increasing
// suffix so repeated attempts on the same issue number get distinct run ids.
var runIDCounter uint64

// newRunID returns a durable, per-attempt run identifier (issue #19): recorded
// in State.RunID at beginIssue and in handoff manifests so repeated attempts on
// the same issue number are distinguishable in durable artifacts.
func newRunID() string {
	n := atomic.AddUint64(&runIDCounter, 1)
	return fmt.Sprintf("run-%d-%d", time.Now().UTC().UnixNano(), n)
}
