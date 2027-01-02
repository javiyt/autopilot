package autopilot

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type App struct {
	cfg       Config
	checkout  string
	statePath string
	state     State
	mu        sync.Mutex
	telegram  *Telegram
	chatMu    sync.Mutex
	// chatSession is the chat-role session seam (telegram ask + blockdiag.go):
	// nil = the production chat-role session (read-only, or write-capable in
	// the issue worktree when chat_agent is enabled); tests inject a fake so
	// the diagnosis and /chat paths need no Pi binary.
	chatSession func(ctx context.Context, prompt string, readOnly bool) (string, error)
	// keypadPrompt is the pending /fix inline-keyboard prompt (issue #129):
	// the next plain message from the bound operator is consumed verbatim as
	// the recovery instruction; /cancel or expiry aborts it.
	keypadPrompt      *keypadInteraction
	keypadPromptToken string
	stageRunning      atomic.Bool
	lockFile          *os.File
	// ctx is the immutable per-project identity/config snapshot (issue #19,
	// AC-7). It is a value: a runner never mutates a shared Config to switch
	// repositories. multiMode marks a runner owned by a Supervisor (fail-close
	// for /begin and repo switching); pollTelegram controls whether this runner
	// starts its own Telegram poll (Supervisor-owned runners share one poller).
	ctx          ProjectCtx
	multiMode    bool
	pollTelegram bool
	// pool is the shared BackendPool (issue #20) that bounds this runner's Pi
	// sessions by inference-backend capacity. It is set by the Supervisor for
	// every runner (shared registry-wide) and is nil for a standalone legacy
	// App, where every acquisition is an immediate no-op (feature-off).
	pool *BackendPool
	// breakers is the shared inference health circuit registry (issue #111):
	// bounded, jittered, fake-clock-deterministic state machine guarding the
	// remote pre-flight. The Supervisor shares ONE registry across all runners;
	// standalone Apps get their own. Nil disables the breaker (legacy no-op).
	breakers *CircuitBreakers
	// beginAllowed is the single-project exception to the multi-project /begin
	// fail-close (issue #23, AC-4): a single-project registry keeps the legacy
	// in-project /begin semantics (re-target the sole runner's repo, back up
	// and clear its prior state). The Supervisor re-evaluates it on every
	// live-set change (launch/drain): a runtime /add revokes the exception and
	// a /remove restores it, so a registry that grows beyond one project can
	// never keep re-targeting a runner outside the registry. atomic because
	// the Supervisor may flip it while the runner is live.
	beginAllowed atomic.Bool

	// Coordination (issue #24). leaser is nil in standalone mode (the
	// default): every fence/gate helper is a no-op and behavior is
	// byte-identical to pre-#24. pollLeaseKey is the SHA-256-derived key of
	// the bot token for the shared Telegram poll lease (the token itself is
	// never stored); coordRenew bounds a non-holder's local wait between
	// lease checks; pollLeaseLogged throttles the "waiting on another
	// instance" daemon log (protected by mu). stageCancel is the cancel of
	// the CURRENT in-flight stage context: the lease monitor cancels exactly
	// that stage on confirmed lease loss, and each step run registers a
	// fresh context so a fenced cancellation never poisons the next run.
	leaser          *Leaser
	pollLeaseKey    string
	coordRenew      time.Duration
	pollLeaseLogged time.Time
	stageCancelMu   sync.Mutex
	stageCancel     context.CancelFunc

	// Exclusive execution lease (issue #119). The Supervisor installs both
	// hooks in priority-drain mode; standalone/parallel runners keep nil
	// (byte-identical legacy behavior). execLeaseFence is re-checked inside
	// fenceGate before every irreversible GitHub mutation; execLeaseMark is
	// a best-effort durable update of the lease record (issue/run/stage +
	// pending queue) at issue boundaries and stage transitions.
	execLeaseFence func(ctx context.Context) error
	execLeaseMark  func(issue int, runID, stage string, pending []string)

	// Main-health watchdog (issue #75). mhMu serializes every read/write of
	// the durable watchdog state file (monitor goroutine, merge steps and
	// Telegram commands all touch it). mhNow is the fake-clock seam for
	// tests (nil means time.Now).
	mhMu  sync.Mutex
	mhNow func() time.Time
}

func NewApp(cfg Config, botToken string) (*App, error) {
	// Container state_dir resolution/guard (issue #150): validate the
	// effective state dir BEFORE the first state mutation (MkdirAll below).
	// Identity for native configs (relative dirs keep working-directory
	// semantics).
	resolved, err := ResolveStateDir(cfg)
	if err != nil {
		return nil, err
	}
	cfg.StateDir = resolved
	for _, tool := range []string{"git", "gh", "pi"} {
		if _, err := exec.LookPath(tool); err != nil {
			return nil, fmt.Errorf("%s not on PATH", tool)
		}
	}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, err
	}
	// The supervisor always runs Pi against the managed agent directory;
	// fail startup loudly when the registry cannot be generated, rather than
	// silently falling back to the user's global Pi configuration.
	if err := SyncManagedPi(cfg); err != nil {
		return nil, fmt.Errorf("managed Pi installation: %w", err)
	}
	lockFile, err := os.OpenFile(filepath.Join(cfg.StateDir, "supervisor.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		if cfg.Coordination.Enabled() {
			return nil, fmt.Errorf("unsafe concurrent control: another instance holds the state lock for %s — only one runner may run per project state dir (distributed coordination coordinates separate instances, never two runners on the same state dir): %w", cfg.StateDir, err)
		}
		return nil, fmt.Errorf("unsafe concurrent control: another instance holds the state lock for %s and no coordination backend is configured — standalone mode permits exactly one instance per bot token (enable coordination.mode: distributed with a shared store to coordinate multiple hosts): %w", cfg.StateDir, err)
	}
	statePath := filepath.Join(cfg.StateDir, "state.json")
	s, err := LoadState(statePath, cfg)
	if err != nil {
		lockFile.Close()
		return nil, err
	}

	// A config without a repository resumes the one persisted with the issue,
	// so a service restart in manual mode does not lose its target.
	if cfg.Repo == "" && s.Repo != "" {
		cfg.Repo = s.Repo
		cfg.Milestone = s.Milestone
	}

	// Apply manual repo/milestone from config if state has no active issue
	if s.Issue.Number == 0 && (cfg.Repo == "" || cfg.ManualRepo != "" || cfg.ManualMilestone != "") {
		_ = cfg.applyManualConfig(&s)
	}

	a := &App{cfg: cfg, checkout: filepath.Join(cfg.StateDir, "worktrees", fmt.Sprintf("issue-%d", s.Issue.Number)), statePath: statePath, state: s, lockFile: lockFile}
	// Inference health breakers (issue #111): standalone Apps carry their own
	// registry; the Supervisor replaces this with the shared one.
	a.breakers = NewCircuitBreakers(nil)
	// Immutable per-project identity (AC-7): derived from the materialized
	// effective config, never mutated by the runner afterwards.
	a.ctx = BuildProjectCtx(cfg)
	// A standalone App runs its own Telegram poll; a Supervisor-owned runner
	// shares the registry poller (pollTelegram=false is set by the Supervisor).
	a.pollTelegram = true
	// pool is nil here: a standalone legacy App is feature-off (issue #20). The
	// Supervisor assigns the shared pool to every runner after construction.
	// Coordination (issue #24): distributed mode is explicit opt-in. The store
	// must be flockable at startup (fail closed — never a silent standalone
	// fallback); the instance identity is durable 0600 metadata, never a token.
	if cfg.Coordination.Enabled() {
		store, err := openCoordinationStore(cfg.Coordination.Store.Path)
		if err != nil {
			_ = lockFile.Close()
			return nil, err
		}
		idPath := cfg.Coordination.IdentityFile
		if idPath == "" {
			idPath = filepath.Join(cfg.StateDir, "instance.json")
		}
		id, err := loadOrCreateIdentity(idPath)
		if err != nil {
			_ = lockFile.Close()
			return nil, err
		}
		a.leaser = newLeaser(store, id, cfg.Coordination.leaseTTL())
		a.coordRenew = cfg.Coordination.renewInterval()
	}
	if botToken != "" {
		a.telegram = NewTelegram(botToken, cfg.TelegramChatID)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = a.telegram.request(ctx, "getMe", map[string]any{}, nil)
		cancel()
		if err != nil {
			a.Close()
			return nil, fmt.Errorf("Telegram authentication failed: %w", err)
		}
		// The poll lease key is derived from the token hash (issue #24 AC-1):
		// two instances with the same token converge on the same key, and the
		// token itself is never stored in coordination state.
		if a.leaser != nil {
			a.pollLeaseKey = TelegramResourceKey(botToken)
		}
	}
	return a, nil
}

func (a *App) Close() error {
	// Coordination (issue #24): drop every held lease on a clean shutdown so
	// the shared store frees immediately; the release is bounded so a dead
	// store never hangs a closing runner.
	if a.leaser != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		a.leaser.ReleaseAll(ctx)
		cancel()
	}
	if a.lockFile == nil {
		return nil
	}
	_ = syscall.Flock(int(a.lockFile.Fd()), syscall.LOCK_UN)
	return a.lockFile.Close()
}

func (a *App) snapshot() State {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.state
	s.Attempts = make(map[string]int, len(a.state.Attempts))
	for k, v := range a.state.Attempts {
		s.Attempts[k] = v
	}
	s.StageRuns = make(map[string]int, len(a.state.StageRuns))
	for k, v := range a.state.StageRuns {
		s.StageRuns[k] = v
	}
	s.CIReruns = make(map[string]int, len(a.state.CIReruns))
	for k, v := range a.state.CIReruns {
		s.CIReruns[k] = v
	}
	s.RoleModels = make(map[string]string, len(a.state.RoleModels))
	for k, v := range a.state.RoleModels {
		s.RoleModels[k] = v
	}
	return s
}

func (a *App) update(fn func(*State)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(&a.state)
	a.state.UpdatedAt = time.Now().UTC()
	return atomicJSON(a.statePath, a.state)
}

// telegramTokenOf returns the configured Telegram token value, or "" when no
// Telegram bot is configured. The token value is used only to redact check
// logs (issue #8); it is never logged or written to disk.
func telegramTokenOf(a *App) string {
	if a.telegram == nil {
		return ""
	}
	return a.telegram.token
}

func (a *App) notify(message string) {
	msg := a.notifyMessage(message)
	log.Println(msg)
	if a.telegram == nil {
		return
	}
	pendingNotifies.Add(1)
	go func() {
		defer pendingNotifies.Add(-1)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := sendTelegram(a.telegram, ctx, msg); err != nil {
			log.Printf("Telegram notification failed: %s", a.telegram.Redact(err.Error()))
		}
	}()
}

// notifyKeyboard is notify for messages that carry an inline keyboard (the
// ALREADY_DONE decision, issue #104 follow-up): same scoping/logging/drain
// semantics, but the delivery goes through the keyboard send seam so tests
// capture the text without any HTTP.
func (a *App) notifyKeyboard(message string, rows [][]InlineButton) {
	msg := a.notifyMessage(message)
	log.Println(msg)
	if a.telegram == nil {
		return
	}
	pendingNotifies.Add(1)
	go func() {
		defer pendingNotifies.Add(-1)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := sendTelegramKeyboard(a.telegram, ctx, msg, rows); err != nil {
			log.Printf("Telegram notification failed: %s", a.telegram.Redact(err.Error()))
		}
	}()
}

// notifyMessage prefixes outgoing notifications with this runner's project
// scope (issue #22, AC-6): alias, repository, active issue number and phase.
// In legacy single-project mode (ctx.ID == "") the scope is empty and the
// message is byte-identical to today, keeping the single-project regression
// suite unchanged. It never carries credentials or recovery-prompt content.
func (a *App) notifyMessage(message string) string {
	if a.ctx.ID == "" {
		return message
	}
	s := a.snapshot()
	scope := a.ctx.ID + " | " + a.ctx.Repo
	if s.Issue.Number > 0 {
		scope += fmt.Sprintf(" | issue #%d (%s)", s.Issue.Number, s.Phase)
	}
	return scope + " | " + message
}

// statusHeader returns the self-describing header /status output gets in
// multi-project mode (issue #22, AC-2): the runner names its own alias and
// repository so an operator reading /status <id> output knows which project
// it belongs to. Legacy mode returns "" (byte-identical output).
func (a *App) statusHeader() string {
	if a.ctx.ID == "" {
		return ""
	}
	return "Project " + a.ctx.ID + " (" + a.ctx.Repo + "):\n"
}

func (a *App) startManualIssue(ctx context.Context, repo, milestone string) error {
	// Multi-project runners have a fixed repository per registry entry; a
	// runtime /begin would mutate the runner's target and break isolation
	// (issue #19, AC-7/AC-8). Fail close, mirroring the #18 config-load rejection.
	// Exception (issue #23, AC-4): a single-project registry keeps the legacy
	// in-project /begin semantics — the Supervisor marks exactly that one
	// runner beginAllowed.
	if a.multiMode && !a.beginAllowed.Load() {
		return fmt.Errorf("/begin is not available in multi-project mode: project %q's repository is fixed by its registry entry (register a new project via the supervisor: /add <alias> <owner/repo>)", a.ctx.ID)
	}
	if !repoPattern.MatchString(repo) {
		return fmt.Errorf("repo must be owner/repo")
	}
	// A stage in flight (Pi session) owns the current issue's state and
	// worktree: resetting the target underneath it orphans the session — it
	// keeps writing into the worktree for the duration of the run, its late
	// handoff/transition lands in the replacement state, and the fresh run's
	// repository_setup then finds a dirty checkout to refuse. The other
	// state-mutating commands (/skip, /close, /reinvestigate, /ask) already
	// wait on the same flag; /begin is the one reset that must.
	if a.stageRunning.Load() {
		return fmt.Errorf("/begin refused while a stage is running: the in-flight session would be orphaned mid-work. Wait for it to finish (it never exceeds its stage timeout), then send /begin again")
	}
	// If there's already an active issue, save backup and clear it
	s := a.snapshot()
	if s.Issue.Number != 0 {
		if data, err := os.ReadFile(a.statePath); err == nil {
			backupPath := filepath.Join(a.cfg.StateDir, "backup-issue-"+strconv.Itoa(s.Issue.Number)+".json")
			if err := atomicBytes(backupPath, data); err != nil {
				return fmt.Errorf("cannot backup current issue state: %w", err)
			}
		}
	}
	// Apply new repo/milestone; the pipeline immediately re-triages against it.
	a.cfg.Repo = repo
	a.cfg.Milestone = milestone
	a.cfg.ManualRepo = ""
	a.cfg.ManualMilestone = ""
	backupNote := ""
	if s.Issue.Number != 0 {
		backupNote = fmt.Sprintf(" Previous issue #%d state was backed up.", s.Issue.Number)
	}
	err := a.update(func(st *State) {
		if st.Issue.Number != 0 {
			roleModels, offset := st.RoleModels, st.TelegramOffset
			*st = DefaultState(a.cfg)
			st.RoleModels, st.TelegramOffset = roleModels, offset
			st.Paused = false
		}
		st.Repo = repo
		st.Milestone = milestone
		st.Phase = "triage"
		st.Queue = nil
		st.NoWorkNotified = false
		st.LastError = ""
		// The triage baseline belongs to the previous target: issue numbers
		// are per repository, so it must be re-planned for the new one.
		st.TriagedRepo, st.TriagedSeen, st.TriagedOrder = "", nil, nil
	})
	if err != nil {
		return err
	}
	a.notify(fmt.Sprintf("Manual mode: repo=%s, milestone=%s. Ordering the open issues with label filter %q.%s", repo, milestone, a.cfg.Label, backupNote))
	return nil
}

func (a *App) resetManualConfig() error {
	// Clear manual repo/milestone
	a.cfg.ManualRepo = ""
	a.cfg.ManualMilestone = ""

	// Save config manually
	return atomicJSON(filepath.Join(a.cfg.StateDir, "config-manual-reset.json"), a.cfg)
}

func (a *App) Status() string {
	s := a.snapshot()
	header := a.statusHeader()
	if s.Issue.Number == 0 {
		if s.Paused {
			return header + "Autopilot paused. No active issue."
		}
		if s.Phase == "waiting_for_start" {
			return header + "Autopilot waiting for manual /begin <repo> [milestone] command."
		}
		if s.Phase == "no_work" {
			return header + "Autopilot idle: no eligible open issues for " + a.cfg.Repo + "; waiting for new work."
		}
		return header + "Autopilot idle; auto-discover mode; waiting for eligible GitHub issues."
	}
	status := header + fmt.Sprintf("Issue #%d: %s\nPhase: %s\nMerge policy: %s\nPaused: %t\nPR: #%d\nRetries: %d\nModels: investigate=%s, plan=%s, verify=%s, implement=%s, review=%s, chat=%s, triage=%s",
		s.Issue.Number, s.Issue.Title, s.Phase, s.MergePolicy, s.Paused, s.PRNumber, s.Attempts[s.Phase], a.modelFor(s, "investigate").ID,
		a.modelFor(s, "plan").ID, a.modelFor(s, "verify").ID, a.modelFor(s, "implement").ID, a.modelFor(s, "review").ID, a.chatModel(s), a.modelFor(s, "triage").ID)
	// Coordination section (issue #24, AC-1/AC-5): instance identity and lease
	// state. Empty in standalone mode (byte-identical /status).
	if section := a.coordinationStatusLine(s); section != "" {
		status += "\n" + section
	}
	// Backends section (issue #21, AC-6): show per-role backend/endpoint and
	// configured fallback. Legacy configs with only default endpoints render
	// byte-identical to today (no Backends line when nothing is configured).
	if backends := a.backendsStatusLine(s); backends != "" {
		status += "\n" + backends
	}
	if len(s.Queue) > 0 {
		status += "\nQueue: " + queueSummary(s.Queue)
	}
	if s.PendingClose {
		status += "\nPending decision: investigation reports the work is ALREADY DONE — /close (close with a comment) or /reinvestigate [model number]"
	}
	if s.LastError != "" {
		status += "\nLast error: " + truncate(s.LastError, 500)
	}
	if !s.RemoteOutageSince.IsZero() {
		status += fmt.Sprintf("\nRemote outage: %s offline since %s (probe %d; next probe by %s)",
			s.RemoteHost, s.RemoteOutageSince.Format("2006-01-02 15:04 MST"), s.RemoteProbeCount,
			s.RemoteBackoffUntil.Format("2006-01-02 15:04 MST"))
	}
	if s.OOMCount > 0 {
		status += fmt.Sprintf("\nProvider OOM/context failures: %d/%d (separate from code-fix retries)", s.OOMCount, maxOOMRetries)
	}
	// Main-health section (issue #75): empty when the watchdog is disabled,
	// so legacy /status stays byte-identical.
	if mh := a.mainHealthStatusLine(); mh != "" {
		status += "\n" + mh
	}
	return status
}

func queueSummary(queue []int) string {
	var shown []string
	for _, n := range queue {
		shown = append(shown, "#"+strconv.Itoa(n))
		if len(shown) >= 10 {
			break
		}
	}
	summary := strings.Join(shown, ", ")
	if len(queue) > len(shown) {
		summary += fmt.Sprintf(" +%d more", len(queue)-len(shown))
	}
	return summary
}

func (a *App) chatModel(s State) string {
	return a.modelFor(s, "chat").ID
}

// backendsStatusLine returns the "Backends:" section for /status (issue #21,
// AC-6). It is empty when no profile has an explicit backend ref or non-default
// endpoint, so legacy configs render byte-identical to today (AC-8).
func (a *App) backendsStatusLine(s State) string {
	var parts []string
	hasNonDefault := false
	for _, role := range []string{"investigate", "plan", "verify", "implement", "review", "chat", "triage"} {
		p := a.modelFor(s, role)
		if p.Backend != "" || p.BaseURL != "" {
			hasNonDefault = true
			r := ResolveRole(a.cfg, s, role)
			entry := role + ": " + r.Provider + "/" + r.Model
			if r.BackendName != "" {
				entry += " (backend: " + r.BackendName + ")"
			}
			if r.EndpointHost != "local" {
				entry += " @ " + r.EndpointHost
			}
			if p.HasFallback() {
				fr := routingForProfile(*p.Fallback)
				entry += "; fallback: " + fr.Provider + "/" + fr.Model
				if fr.BackendName != "" {
					entry += " (backend: " + fr.BackendName + ")"
				}
				if fr.EndpointHost != "local" {
					entry += " @ " + fr.EndpointHost
				}
			}
			parts = append(parts, entry)
		}
	}
	if !hasNonDefault {
		return ""
	}
	return "Backends: " + strings.Join(parts, "; ")
}

func (a *App) modelFor(s State, role string) ModelProfile {
	profile := a.cfg.Models[role]
	if profile.ID == "" && (role == "triage" || role == "verify") {
		profile = a.cfg.Models["plan"]
	}
	if override := s.RoleModels[role]; override != "" {
		profile.ID = override
	}
	return profile
}

func (a *App) Work(ctx context.Context, once bool) error {
	if a.telegram != nil && a.pollTelegram {
		go a.telegram.Poll(ctx, a)
	}
	// Show startup message only if there's a repo or milestone configured
	if a.cfg.Repo != "" {
		a.notify("Pi Autopilot started for " + a.cfg.Repo + ". Use /help for commands.")
	} else if a.cfg.ManualRepo != "" {
		a.notify("Pi Autopilot started. Waiting for /begin <repo> [milestone] command.")
	} else {
		a.notify("Pi Autopilot started. No repository configured; waiting for /begin <repo> [milestone] command.")
	}
	// Coordination (issue #24): each step run gets its own cancellable stage
	// context (a lost lease cancels exactly the in-flight Pi session) and the
	// lease monitor renews the held issue lease on the coordinator's renew
	// interval — the monitor runs on the WORK context (never the stage
	// context it cancels) so it survives a fence and keeps renewing after a
	// /retry re-acquires the lease.
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	if a.leaser != nil {
		go a.leaseMonitor(workCtx)
	}
	// Main-health watchdog (issue #75): background monitoring is pure Go +
	// gh and independent of Pi sessions; it survives stages, preemption and
	// restarts (state reloads from <state_dir>/mainhealth.json).
	if a.mainHealthEnabled() {
		go a.mainHealthMonitor(ctx)
	}
	// Reports monitor (issue #114): the opt-in daily summary and the
	// deduplicated budget alerts run in the background — independent of Pi
	// sessions, restart-safe via durable state.
	go a.reportsMonitor(ctx)
	var initialIssue int
	for ctx.Err() == nil {
		s := a.snapshot()
		if s.Paused || s.Phase == "blocked" {
			if err := wait(ctx, 2*time.Second); err != nil {
				return err
			}
			continue
		}
		// A recovery chat can outlive /resume; never contend for local inference memory.
		if a.stageRunning.Load() {
			if err := wait(ctx, 2*time.Second); err != nil {
				return err
			}
			continue
		}
		// Main-health gate (issue #75): with an open incident, ordinary work
		// is suspended and the repair issue (when diagnosed) is activated
		// through the normal pipeline. Explicit operator pause is respected.
		if handled, err := a.mainHealthWorkGate(ctx, s); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("main-health: work gate action failed, waiting: %v", err)
			_ = wait(ctx, 5*time.Second)
			continue
		} else if handled {
			_ = wait(ctx, 2*time.Second)
			continue
		}
		if s.Issue.Number == 0 {
			switch s.Phase {
			case "waiting_for_start":
				if err := wait(ctx, time.Duration(a.cfg.PollSeconds)*time.Second); err != nil {
					return err
				}
				continue
			case "no_work":
				if err := wait(ctx, time.Duration(a.cfg.PollSeconds)*time.Second); err != nil {
					return err
				}
				if err := a.transition("triage"); err != nil {
					return err
				}
				continue
			}
			if s.Phase != "triage" {
				if err := a.transition("triage"); err != nil {
					return err
				}
				continue
			}
			issues, queue, err := a.nextTaskQueue(ctx, s)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				a.fail(ctx, "triage", err)
				_ = wait(ctx, 10*time.Second)
				continue
			}
			head, ok := a.headIssue(issues, queue)
			if !ok {
				a.enterNoWork()
				continue
			}
			if once && initialIssue != 0 && head.Number != initialIssue {
				return nil
			}
			if initialIssue == 0 {
				initialIssue = head.Number
			}
			if err := a.beginIssue(ctx, head, queue); err != nil {
				return err
			}
			continue
		}
		if initialIssue == 0 {
			initialIssue = s.Issue.Number
		}
		// Coordination gate (issue #24 AC-2): a distributed runner processes
		// its active issue only while holding the issue lease. A foreign-held
		// lease fences the runner (operator /retry after ownership resolves);
		// a store error waits without touching state (fail closed: no work,
		// no mutation, no silent standalone degradation).
		if a.leaser != nil && s.Issue.Number != 0 {
			repo := s.Repo
			if repo == "" {
				repo = a.cfg.Repo
			}
			key := IssueResourceKey(repo, s.Issue.Number)
			if _, err := a.ensureLease(ctx, key); err != nil {
				var held *LeaseHeldError
				if errors.As(err, &held) {
					a.blockFenced(s.Phase, fmt.Sprintf("issue #%d lease held by %s (until %s)", s.Issue.Number, held.Owner, held.Expires.UTC().Format(time.RFC3339)))
				} else if ctx.Err() == nil {
					log.Printf("coordination: lease %s acquire failed, waiting: %v", key, err)
					_ = wait(ctx, 5*time.Second)
				}
				continue
			}
		}
		a.checkout = filepath.Join(a.cfg.StateDir, "worktrees", fmt.Sprintf("issue-%d", s.Issue.Number))
		if advanced, err := a.reconcileHandoff(s); err != nil {
			return err
		} else if advanced {
			continue
		}
		if err := a.ensureCheckout(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if a.staleStep(s, s.Phase) {
				log.Printf("stale ensureCheckout failure ignored, state superseded mid-step: %v", err)
			} else {
				a.fail(ctx, s.Phase, err)
			}
			_ = wait(ctx, 10*time.Second)
			continue
		}
		if err := a.step(a.newStageCtx(workCtx), s); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// The recovery waiters (stage retry, outage probe) run on the
			// process context, not the cancellable stage context: a lease loss
			// cancels the in-flight stage (step above) but must not kill the
			// runner — the fenced blocked state is resumed via /retry. A
			// fenced cancellation is stale (the phase is already "blocked"),
			// so staleStep in handleStepFailure ignores it — no retry counter
			// is burned by the fence itself.
			if err := a.handleStepFailure(ctx, s, s.Phase, err); err != nil {
				return err
			}
			continue
		}
		if once && a.snapshot().Issue.Number == 0 {
			return nil
		}
	}
	return ctx.Err()
}

func wait(ctx context.Context, duration time.Duration) error {
	t := time.NewTimer(duration)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// --- Cross-instance coordination gates (issue #24) ---------------------------

// newStageCtx creates the cancellable context for one step run and registers
// its cancel as the CURRENT stage cancel (issue #24): the lease monitor
// cancels exactly the in-flight stage on confirmed lease loss, and each step
// run gets a fresh context so a fenced cancellation never poisons the next
// run (the Work loop resumes via /retry with a live stage context).
func (a *App) newStageCtx(parent context.Context) context.Context {
	sc, cancel := context.WithCancel(parent)
	a.stageCancelMu.Lock()
	if prev := a.stageCancel; prev != nil {
		prev()
	}
	a.stageCancel = cancel
	a.stageCancelMu.Unlock()
	return sc
}

// cancelCurrentStage cancels the in-flight stage (confirmed lease loss,
// issue #24). No-op when no stage is registered.
func (a *App) cancelCurrentStage() {
	a.stageCancelMu.Lock()
	cancel := a.stageCancel
	a.stageCancel = nil
	a.stageCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// ensureLease returns a verified fence for key: it renews the lease this
// instance already holds, or acquires it when it holds no lease (e.g. after a
// restart). Standalone (nil leaser) always succeeds with an empty fence.
// A lease loss falls through to (re-)acquire: a retake on a genuinely
// expired record is safe (no live owner), while a live foreign owner fails
// the acquire with *LeaseHeldError.
func (a *App) ensureLease(ctx context.Context, key string) (Fence, error) {
	if a.leaser == nil {
		return Fence{}, nil
	}
	if a.leaser.Hold(key) {
		if fence, err := a.leaser.Refresh(ctx, key); err == nil {
			return fence, nil
		} else if errors.Is(err, ErrLeaseLost) {
			// no longer held: fall through to (re-)acquire below
		} else {
			return Fence{}, err // store unreachable: fail closed
		}
	}
	return a.leaser.Acquire(ctx, key)
}

// fenceGate (AC-3) re-verifies this instance's lease for the active issue
// immediately before a GitHub-mutating operation (git push, pr create, pr
// merge, workflow dispatch, ruleset rewrite, project item update). Standalone
// is a no-op. A foreign-held or lost lease aborts BEFORE any gh/git-push
// call; a store error aborts too — the fence must be verified, never assumed.
// The error flows to the step; the normal retry/block logic applies and the
// fence text is persisted as LastError.
func (a *App) fenceGate(ctx context.Context) error {
	if a.leaser == nil {
		return nil
	}
	s := a.snapshot()
	if s.Issue.Number == 0 {
		return nil
	}
	repo := s.Repo
	if repo == "" {
		repo = a.cfg.Repo
	}
	key := IssueResourceKey(repo, s.Issue.Number)
	if _, err := a.ensureLease(ctx, key); err != nil {
		var held *LeaseHeldError
		if errors.As(err, &held) {
			return fmt.Errorf("fenced: issue #%d lease is held by another instance (owner %s, until %s); no GitHub mutations until ownership resolves", s.Issue.Number, held.Owner, held.Expires.UTC().Format(time.RFC3339))
		}
		if errors.Is(err, ErrLeaseLost) {
			return fmt.Errorf("fenced: issue #%d lease lost (stale owner); no GitHub mutations until this instance reacquires it", s.Issue.Number)
		}
		return fmt.Errorf("fenced: issue #%d lease unverifiable (coordination store error); no GitHub mutations: %v", s.Issue.Number, err)
	}
	// Exclusive execution lease (issue #119): in priority-drain mode the
	// supervisor's slot lease is re-verified too — a takeover, reconcile or
	// stale epoch fences the runner BEFORE any GitHub mutation, so two
	// projects can never mutate concurrently even across a slot handoff.
	if a.execLeaseFence != nil {
		if err := a.execLeaseFence(ctx); err != nil {
			return fmt.Errorf("fenced: exclusive execution lease: %w", err)
		}
	}
	return nil
}

// blockFenced moves the runner into a blocked phase with a fenced reason
// (AC-3/AC-5). It is used where the loss is detected OUTSIDE a step (the
// work-loop gate and the lease monitor), so no in-flight step can overwrite
// the blocked state afterwards. /retry is the operator's unblock: the gate
// then re-attempts acquisition and clears the fence only on success.
func (a *App) blockFenced(phase, reason string) {
	_ = a.update(func(s *State) {
		if s.Phase != "blocked" {
			s.BlockedPhase = phase
			s.Phase = "blocked"
		}
		s.LastError = "fenced: " + reason
	})
	a.notify(fmt.Sprintf("⛔ Fenced: %s\nThis instance no longer owns the lease; the runner is blocked and will perform no repository or GitHub work. Send /retry once ownership resolves.", reason))
}

// releaseIssueLease drops this instance's lease for one issue (best effort).
// Standalone is a no-op. Callers: issue completion, /skip, and manual /begin
// resets — a lease must never outlive the issue state that justified it.
func (a *App) releaseIssueLease(repo string, number int) {
	if a.leaser == nil || number == 0 {
		return
	}
	if repo == "" {
		repo = a.cfg.Repo
	}
	_ = a.leaser.Release(context.Background(), IssueResourceKey(repo, number))
}

// leaseMonitor renews this instance's held issue lease on the coordinator's
// renew interval while a stage is in flight (the work loop spins between
// stage starts, so during a long Pi session the monitor is the renewer). It
// runs on the WORK context — never the stage context it cancels — and KEEPS
// running after a fence: a /retry re-acquisition (work-loop gate) is renewed
// again on the next tick, and a later loss fences again. On lease loss it
// cancels the in-flight stage context BEFORE the blocked state lands (AC-3:
// the stale owner stops mutating immediately) and fences the runner.
// Transient store errors are logged without blocking: the local hold is
// preserved and the publish gate still fails closed on the next mutation.
func (a *App) leaseMonitor(ctx context.Context) {
	tick := a.cfg.Coordination.renewInterval()
	if tick <= 0 {
		tick = 10 * time.Second
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s := a.snapshot()
		if s.Phase == "blocked" || s.Paused {
			continue // blocked: the /retry gate re-acquires; paused: the lease
			// may expire (another instance may take it); on resume the gate
			// notices the loss via ensureLease and fences if a foreign owner
			// holds it — fail closed either way.
		}
		if s.Issue.Number == 0 {
			continue
		}
		repo := s.Repo
		if repo == "" {
			repo = a.cfg.Repo
		}
		key := IssueResourceKey(repo, s.Issue.Number)
		if !a.leaser.Hold(key) {
			continue // the work-loop gate (re-)acquires
		}
		if _, err := a.leaser.Refresh(ctx, key); err != nil {
			if errors.Is(err, ErrLeaseLost) {
				a.cancelCurrentStage()
				a.blockFenced(s.Phase, "lease lost (fenced): stale owner must not continue; in-flight stage cancelled")
				// No return: keep monitoring (post-/retry renewals and later
				// losses). The runner is blocked, so ticks skip until it
				// unblocks.
				continue
			}
			log.Printf("coordination: lease %s renew failed (store unreachable, holding): %v", key, err)
		}
	}
}

// pollLeaseOK (AC-1): standalone (no leaser or no token) always returns true
// — byte-identical single-instance behavior. Distributed: acquire-or-renew
// this instance's poll lease; false (with throttled logging) when another
// instance owns it or the store is unreachable (fail closed: no getUpdates).
func (a *App) pollLeaseOK(ctx context.Context) bool {
	if a.leaser == nil || a.pollLeaseKey == "" {
		return true
	}
	err := a.leaser.PollLease(ctx, a.pollLeaseKey)
	if err == nil {
		a.mu.Lock()
		a.pollLeaseLogged = time.Time{}
		a.mu.Unlock()
		return true
	}
	var held *LeaseHeldError
	a.mu.Lock()
	stale := a.pollLeaseLogged.IsZero() || time.Since(a.pollLeaseLogged) > 30*time.Second
	if stale {
		a.pollLeaseLogged = time.Now()
	}
	a.mu.Unlock()
	if stale {
		if errors.As(err, &held) {
			log.Printf("coordination: telegram poll lease owned by %s (until %s); this instance waits locally without calling getUpdates", held.Owner, held.Expires.UTC().Format(time.RFC3339))
		} else {
			log.Printf("coordination: telegram poll lease unavailable (failing closed, no getUpdates): %v", err)
		}
	}
	return false
}

// coordWaitInterval bounds a non-holder's local wait between lease checks:
// the coordinator's renew interval when set, else 5s.
func (a *App) coordWaitInterval() time.Duration {
	if a.coordRenew > 0 {
		return a.coordRenew
	}
	return 5 * time.Second
}

// coordinationStatusLine returns the /status coordination section (issue
// #24): the instance identity and the lease states. Empty in standalone mode
// (byte-identical /status). It never contains a token: the Telegram lease
// key is a SHA-256 hash prefix and owners are instance identities.
func (a *App) coordinationStatusLine(s State) string {
	if a.leaser == nil {
		return ""
	}
	id := a.leaser.Identity()
	var b strings.Builder
	fmt.Fprintf(&b, "Instance: %s (distributed)", id.ID)
	if a.pollLeaseKey != "" {
		if info, err := a.leaser.store.Peek(context.Background(), a.pollLeaseKey); err == nil {
			switch {
			case a.leaser.Hold(a.pollLeaseKey):
				b.WriteString("; telegram poll: polling (lease held)")
			case info.Held:
				b.WriteString("; telegram poll: waiting (owned by " + info.Owner + ")")
			default:
				b.WriteString("; telegram poll: no active lease")
			}
		}
	}
	if s.Issue.Number != 0 {
		repo := s.Repo
		if repo == "" {
			repo = a.cfg.Repo
		}
		key := IssueResourceKey(repo, s.Issue.Number)
		gen := a.leaser.HoldGen(key)
		if info, err := a.leaser.store.Peek(context.Background(), key); err == nil {
			switch {
			case gen != 0 && info.Held && info.Owner == id.ID:
				b.WriteString(fmt.Sprintf("\nIssue lease: held (gen %d, expires %s)", gen, info.Expires.Format("15:04:05 MST")))
			case info.Held:
				b.WriteString(fmt.Sprintf("\nIssue lease: held by %s (gen %d, expires %s)", info.Owner, info.Gen, info.Expires.Format("15:04:05 MST")))
			case gen != 0:
				b.WriteString("\nIssue lease: expired (stale)")
			default:
				b.WriteString("\nIssue lease: none")
			}
		}
	}
	return b.String()
}

// stageError carries the remote pre-flight probe result alongside a stage
// failure so ClassifyStageError can tell an unreachable endpoint (outage:
// wait and probe) from a rejected credential (execution: operator acts).
// Error/Unwrap keep the failure text and unwrapping behavior unchanged.
type stageError struct {
	err       error
	preflight *RemoteCheckResult
}

func (e *stageError) Error() string { return e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

// preflightOf extracts the probe result a stageError carried, if any.
func preflightOf(err error) *RemoteCheckResult {
	var se *stageError
	if errors.As(err, &se) {
		return se.preflight
	}
	return nil
}

// handleStepFailure classifies a step failure and routes it to the matching
// recovery path (issue #6):
//   - remote-outage: persist the offline/waiting state, wait and probe with
//     bounded backoff until the endpoint returns; never touch Attempts.
//   - oom: separate bounded counter with its own backoff and block message;
//     never touch Attempts.
//   - execution: the existing fail() code-fix retry→block behavior, unchanged.
//
// A transient connection failure on a stage whose profile has no remote
// endpoint (local provider hiccup, or a deterministic stage) keeps today's
// plain retry: there is no remote endpoint to probe.
func (a *App) handleStepFailure(ctx context.Context, s State, phase string, err error) error {
	// A stale in-flight step (a /begin or a new issue reset the state while
	// the step was running) must not feed the replacement run: no outage
	// wait, no OOM counter, no retry or block on the old phase.
	if a.staleStep(s, phase) {
		log.Printf("stale %s failure ignored, state superseded mid-step: %v", phase, err)
		return nil
	}
	preflight := preflightOf(err)
	class := ClassifyStageError(err, preflight)
	switch class {
	case FailureRemoteOutage:
		s := a.snapshot()
		if preflight == nil && !probeableProfile(a.modelFor(s, phase)) {
			a.fail(ctx, phase, err)
			_ = wait(ctx, stageRetryDelay)
			return nil
		}
		return a.waitOutage(ctx, phase, err)
	case FailureOOM:
		if delay := a.handleOOMFailure(phase, err); delay > 0 {
			_ = wait(ctx, delay)
		}
		return nil
	default:
		a.fail(ctx, phase, err)
		_ = wait(ctx, stageRetryDelay)
		return nil
	}
}

// handleOOMFailure records one provider OOM/context failure in the separate
// OOMCount and returns the retry delay (0 once the phase is blocked). The
// block message is distinct from the code-fix retry block: the operator
// should lower provider load or pick a smaller model, then /retry.
//
// Documented decision (issue #208): there is NO autopilot-side prefill-budget
// early-abort. Estimating prefill headroom requires the inference server's
// resident footprint (oMLX rejects the prompt itself when the batch does not
// fit), which the supervisor cannot observe reliably; a guess would abort
// healthy sessions. The supervisor's contract for the late-rejection path is
// instead: infra classification (ClassifyStageError honours RunPi's kind),
// bounded OOM backoff here, and a blocked-with-message phase that only the
// operator releases (/retry).
func (a *App) handleOOMFailure(phase string, err error) time.Duration {
	_ = a.update(func(s *State) {
		s.OOMCount++
		s.LastError = truncate(err.Error(), 1800)
		if s.OOMCount >= maxOOMRetries {
			s.Phase, s.BlockedPhase = "blocked", phase
		}
	})
	s := a.snapshot()
	if s.Phase == "blocked" {
		a.notify(fmt.Sprintf("⛔ Blocked on issue #%d, stage %s after %d provider memory/context failures (separate bounded counter; code-fix retries untouched).\n%s\n\nLower the provider load or pick a smaller model, then send /retry.",
			s.Issue.Number, phase, s.OOMCount, truncate(err.Error(), 900)))
		return 0
	}
	delay := oomBackoff(s.OOMCount)
	a.notify(fmt.Sprintf("⚠️ Issue #%d: %s hit a provider memory/context limit (%d/%d); retrying in %s without consuming code-fix retries.\n%s",
		s.Issue.Number, phase, s.OOMCount, maxOOMRetries, delay, truncate(err.Error(), 450)))
	return delay
}

// waitOutage persists the offline/waiting state and probes the remote
// endpoints with bounded exponential backoff until they report healthy
// again (AC-2/AC-4). Telegram is notified exactly once on the offline
// transition, once on the online transition, and at most once per hour as a
// "still offline" reminder (AC-5). Stage retry counters are never touched
// (AC-3); on recovery this returns and the Work loop re-runs the step,
// which launches a fresh Pi session from the immutable handoff artifacts.
// Persisted fields survive a supervisor restart: the episode start and the
// backoff deadline are kept, never reset.
func (a *App) waitOutage(ctx context.Context, phase string, err error) error {
	host := a.outageHost(phase)
	_ = a.update(func(s *State) {
		s.LastError = truncate(err.Error(), 1800)
		if s.RemoteHost == "" {
			s.RemoteHost = host
		}
	})
	for ctx.Err() == nil {
		s := a.snapshot()
		now := time.Now().UTC()
		// Respect the persisted backoff deadline (after a restart it may
		// already be set): sleep to it, never re-probe hot.
		if !s.RemoteBackoffUntil.IsZero() && s.RemoteBackoffUntil.After(now) {
			if err := wait(ctx, s.RemoteBackoffUntil.Sub(now)); err != nil {
				return err
			}
		}
		now = time.Now().UTC()
		healthy := a.remoteEndpointsHealthy(ctx)
		if host == "" {
			host = s.RemoteHost
		}
		d := decideOutage(host, phase, s, healthy, s.RemoteProbeCount+1, now)
		_ = a.update(func(st *State) {
			if d.ResetOutage {
				st.RemoteOutageSince = time.Time{}
				st.RemoteHost = ""
				st.RemoteProbeCount = 0
				st.RemoteBackoffUntil = time.Time{}
				st.RemoteNotified = false
				st.RemoteReminderAt = time.Time{}
			} else {
				st.RemoteOutageSince = d.OutageSince
				st.RemoteProbeCount = d.ProbeCount
				st.RemoteBackoffUntil = d.BackoffUntil
				st.RemoteNotified = d.Notified
				st.RemoteReminderAt = d.ReminderAt
			}
		})
		switch {
		case d.NotifyOffline:
			a.notify(d.OfflineMessage)
		case d.NotifyOnline:
			a.notify(d.OnlineMessage)
		}
		if d.NotifyReminder {
			a.notify(d.ReminderMessage)
		}
		if d.ResetOutage {
			return nil
		}
	}
	return ctx.Err()
}

// remoteEndpointsHealthy probes every probeable endpoint in the config and
// reports whether the recovery probe passed: no unreachable or auth-failed
// result. A catalog miss (model-not-found) is tolerated, matching the stage
// pre-flight semantics (only connect/auth errors hard-fail).
func (a *App) remoteEndpointsHealthy(ctx context.Context) bool {
	for _, res := range CheckRemoteEndpoints(ctx, nil, a.cfg) {
		if res.Status == StatusUnreachable || res.Status == StatusAuthFailed {
			return false
		}
	}
	return true
}

// outageHost resolves the host:port shown in outage messages. State wins so
// a restart keeps the same host; otherwise the failing stage's model profile
// supplies it. host:port only — never a key value (repo invariant).
func (a *App) outageHost(phase string) string {
	s := a.snapshot()
	if s.RemoteHost != "" {
		return s.RemoteHost
	}
	if profile := a.modelFor(s, phase); profile.BaseURL != "" && profile.Provider != "ollama" {
		return hostPortOf(profile.BaseURL)
	}
	return "the remote inference endpoint"
}

func (a *App) transition(phase string) error {
	err := a.update(func(s *State) {
		s.Attempts[s.Phase] = 0
		s.Phase, s.LastError, s.RecoveryPrompt = phase, "", ""
		// Leaving a stage ends the already-done decision (PendingClose): a new
		// stage has a fresh decision context, so the flag never bleeds forward.
		s.PendingClose = false
		// A stage boundary ends any remote-outage episode the previous stage
		// persisted (e.g. the supervisor crashed while waiting and the
		// endpoint recovered before the restart): a stale episode must not
		// bleed into the next stage's outage notifications or backoff.
		s.RemoteOutageSince = time.Time{}
		s.RemoteHost = ""
		s.RemoteProbeCount = 0
		s.RemoteBackoffUntil = time.Time{}
		s.RemoteNotified = false
		s.RemoteReminderAt = time.Time{}
	})
	if err != nil {
		return err
	}
	// Execution-lease stage mark (issue #119, best effort, nil outside
	// priority-drain): the durable record tracks the current stage so a
	// restart or an operator can see exactly where the slot holder was.
	if a.execLeaseMark != nil {
		s := a.snapshot()
		if s.Issue.Number != 0 {
			a.execLeaseMark(s.Issue.Number, s.RunID, phase, nil)
		}
	}
	return nil
}

// projectCtx returns the immutable per-project context by value (AC-7):
// callers cannot use the copy to rewrite the runner's identity.
func (a *App) projectCtx() ProjectCtx {
	return a.ctx
}

// beginIssue resets every per-issue counter and moves the supervisor to the
// first delivery stage. The triage queue is persisted so a restarted service
// knows what follows the current task.
func (a *App) beginIssue(ctx context.Context, issue Issue, queue []int) error {
	var runID string
	err := a.update(func(s *State) {
		s.Issue = issue
		// A new issue run gets a fresh durable run id so repeated attempts on
		// the same issue number are distinguishable in state and handoffs.
		s.RunID = newRunID()
		runID = s.RunID
		s.Phase = "repository_setup"
		s.Repo = a.cfg.Repo
		s.Milestone = a.cfg.Milestone
		s.Queue = queue
		s.NoWorkNotified = false
		s.Attempts = map[string]int{}
		s.StageRuns = map[string]int{}
		s.CIReruns = map[string]int{}
		s.ReviewRounds, s.CIFixes, s.LocalFixes, s.BaseSyncRounds, s.PRNumber = 0, 0, 0, 0, 0
		s.BaseBranch, s.ReviewedFingerprint, s.PublishedFingerprint, s.PublishedSHA = "", "", "", ""
		s.CIStartedAt = time.Time{}
		s.CIRerunAt = time.Time{}
		s.CIRunResetSHA = ""
		// Per-issue remote-outage episode and OOM counter reset with every
		// issue (issue #6): a new task starts with a clean outage state.
		s.RemoteOutageSince = time.Time{}
		s.RemoteHost = ""
		s.RemoteProbeCount = 0
		s.RemoteBackoffUntil = time.Time{}
		s.RemoteNotified = false
		s.RemoteReminderAt = time.Time{}
		s.OOMCount = 0
		// Per-issue escalation records reset with every issue (issue
		// #113): the attempt/cost bound is per issue per role.
		s.Escalations = nil
		// Per-issue research gate and alert episode reset with every issue
		// (issue #64): a new task starts without a research-required flag,
		// a degradation or a failure-alert episode.
		s.ResearchRequired = false
		s.ResearchDegraded = false
		s.ResearchAlertNotified = false
		s.ResearchAlertSince = time.Time{}
		s.MergePolicy = "manual"
		if a.cfg.AutoMerge {
			s.MergePolicy = "auto"
		}
		s.RecoveryPrompt, s.LastError, s.BlockedPhase = "", "", ""
	})
	if err != nil {
		return err
	}
	a.checkout = filepath.Join(a.cfg.StateDir, "worktrees", fmt.Sprintf("issue-%d", issue.Number))
	// Execution-lease claim mark (issue #119): the durable record names the
	// active issue/run, the entry stage and the remaining queue as pending
	// work (best effort, nil hook outside priority-drain).
	if a.execLeaseMark != nil {
		pending := make([]string, 0, len(queue))
		for _, n := range queue {
			if n != issue.Number {
				pending = append(pending, strconv.Itoa(n))
			}
		}
		if len(pending) == 0 {
			pending = nil
		}
		a.execLeaseMark(issue.Number, runID, "repository_setup", pending)
	}
	// Materialize the preliminary triage assessment as this issue's durable
	// complexity artifact (issue #124), so fresh sessions and later phases
	// can cite it. Best effort: a failure never blocks the run — an
	// unreadable assessment is unknown, never an implicit rating.
	if prelim := a.snapshot().TriagedComplexity[issue.Number]; prelim.SchemaVersion != 0 {
		if err := a.RecordComplexityAssessment(ctx, a.snapshot(), ComplexitySourceTriage,
			"preliminary triage assessment carried into the run", prelim); err != nil {
			log.Printf("complexity: triage assessment for #%d not recorded: %v", issue.Number, err)
		}
	}
	a.notify(fmt.Sprintf("Started issue #%d: %s\n%s\nQueue: %s", issue.Number, issue.Title, issue.URL, queueSummary(queue)))
	return nil
}

// enterNoWork parks the supervisor while the repository has no eligible open
// issues. The operator is told exactly once per empty episode; subsequent
// empty polls only log and wait.
func (a *App) enterNoWork() {
	s := a.snapshot()
	if !s.NoWorkNotified {
		filter := ""
		if a.cfg.Milestone != "" {
			filter += " milestone=" + a.cfg.Milestone
		}
		if a.cfg.Label != "" {
			filter += " label=" + a.cfg.Label
		}
		a.notify(fmt.Sprintf("🛌 %s%s: no eligible open issues (skipped and completed ones are excluded). I have no work right now and will keep polling every %ds; I start automatically when eligible issues appear. Send /begin <repo> [milestone] to switch target.",
			a.cfg.Repo, filter, a.cfg.PollSeconds))
	}
	_ = a.update(func(st *State) {
		st.Repo = a.cfg.Repo
		st.Milestone = a.cfg.Milestone
		st.Queue = nil
		st.Phase = "no_work"
		st.NoWorkNotified = true
		st.LastError = ""
	})
}

// staleStep reports whether a step that started against snapshot s has been
// superseded: a /begin or a new issue reset the state while the step was in
// flight (issue number, run id or phase no longer match). A superseded
// failure belongs to a run that no longer exists: it must not touch the
// replacement state's counters, phase or notifications.
func (a *App) staleStep(s State, phase string) bool {
	n := a.snapshot()
	return n.Issue.Number != s.Issue.Number || n.RunID != s.RunID || n.Phase != phase
}

// fail records one stage failure. The snapshot for the notification is taken
// BEFORE the counter update so a concurrent /begin reset cannot swap the
// issue identity under the message: it always names the issue and attempt
// count of the run that actually failed.
//
// When the stage blocks and the automatic block diagnosis is enabled
// (block_diagnosis.enabled), the failure is also handed to the read-only
// chat model, which explains the block to the operator and opens the
// diagnostic chat (blockdiag.go). The handoff is fire-and-forget: the block
// notification never waits for the diagnosis.
func (a *App) fail(ctx context.Context, phase string, err error) {
	before := a.snapshot()
	attempt := before.Attempts[phase] + 1
	blocked := attempt >= a.cfg.MaxStageRetries
	_ = a.update(func(s *State) {
		s.Attempts[phase]++
		s.LastError = truncate(err.Error(), 1800)
		if s.Attempts[phase] >= a.cfg.MaxStageRetries {
			s.Phase, s.BlockedPhase = "blocked", phase
		}
	})
	if blocked {
		diagnose := a.blockDiagnosisAllowed(phase) && before.Issue.Number != 0
		msg := fmt.Sprintf("⛔ Blocked on issue #%d, stage %s after %d attempts.\nError: %s\n\nSend /models, /use <role> <model>, /chat or /fix <prompt> to recover.",
			before.Issue.Number, phase, attempt, truncate(err.Error(), 900))
		if diagnose {
			msg += "\n\n🩺 Generating an automatic diagnosis with the chat model; it will arrive shortly and the diagnostic chat stays open."
		}
		a.notify(msg)
		if diagnose {
			a.diagnoseBlock(ctx, phase, err, attempt, before.Issue.Number, before.RunID)
		}
		return
	}
	retryKind := "Retrying the deterministic operation, preserving all evidence."
	if phase == "investigate" || phase == "plan" || phase == "implement" || phase == "review" {
		retryKind = "Relaunching Pi in a completely new session, preserving artifacts and worktree."
	}
	a.notify(fmt.Sprintf("⚠️ Issue #%d: %s failed (%d/%d). %s\n%s",
		before.Issue.Number, phase, attempt, a.cfg.MaxStageRetries, retryKind, truncate(err.Error(), 450)))
}

// resetStageReworkBudget gives a freshly unblocked stage its full rework
// budget back. A limit-based block (local correction limit, review rounds,
// CI fixes, base-sync rounds) otherwise re-hits its limit on the FIRST
// attempt of the retry and blocks again: /retry and /fix would be dead ends
// for code failures — e.g. a local_verify blocked on failing checks would
// re-run the same deterministic gate against the same unchanged code, fail
// identically and block again without ever returning to implementation.
// The stage's guarantees are untouched: the gate still runs and still
// decides; only the rework counter is replenished for the operator-authorized
// retry.
func resetStageReworkBudget(s *State, phase string) {
	switch phase {
	case "local_verify":
		s.LocalFixes = 0
	case "review":
		s.ReviewRounds = 0
	case "ci":
		s.CIFixes = 0
	case "publish":
		s.BaseSyncRounds = 0
	}
}

func (a *App) artifact(issueNumber int, name string) string {
	return filepath.Join(a.cfg.StateDir, "artifacts", strconv.Itoa(issueNumber), name)
}

func (a *App) storeArtifact(issueNumber int, name, text string) error {
	path := a.artifact(issueNumber, name)
	return atomicBytes(path, []byte(text))
}

func (a *App) readArtifact(issueNumber int, name string) string {
	data, _ := os.ReadFile(a.artifact(issueNumber, name))
	return string(data)
}

func (a *App) runStage(ctx context.Context, s State, role, prompt string, readOnly bool) (string, error) {
	res, err := a.runStageIn(ctx, s, role, prompt, readOnly, a.checkout)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// runStageIn runs one Pi session for a role and returns the full result:
// Text is the final assistant message, FullText the whole session record.
func (a *App) runStageIn(ctx context.Context, s State, role, prompt string, readOnly bool, dir string) (PiResult, error) {
	a.stageRunning.Store(true)
	defer a.stageRunning.Store(false)
	// Consume-once /use override (issue #21, AC-6): the override affects this
	// one Pi session only. After the session completes (success or failure),
	// clear the override so the next retry or next issue starts from the
	// primary profile. This is per-project state (isolated from other projects).
	if s.RoleModels[role] != "" {
		defer func() {
			_ = a.update(func(st *State) {
				if st.RoleModels != nil {
					delete(st.RoleModels, role)
				}
			})
		}()
	}
	profile := a.modelFor(s, role)
	// Adaptive tier routing (issue #126): when the role carries an enabled
	// tiers block, the validated assessment picks the cheapest suitable
	// authorized tier BEFORE the session starts — triage ratings for
	// investigation/planning, the fresh planner assessment for
	// implementation/review. Unknown classification waits (or routes the
	// strongest tier per policy); it never silently downgrades. The tier's
	// profile then flows through the unchanged candidate routing, budget,
	// consent, breaker and escalation machinery below.
	tierDecision := TierDecision{}
	adaptive := false
	if a.AdaptiveTiers(s, role) {
		td, ok := a.TierFor(ctx, s, role)
		if ok {
			adaptive = true
			tierDecision = td
			if td.Wait {
				msg := fmt.Sprintf("adaptive tier routing paused: %s", td.Reason)
				return PiResult{Err: errors.New(msg)}, &stageError{err: errors.New(msg),
					preflight: &RemoteCheckResult{ProviderKey: "tiers", Status: StatusUnreachable, Message: td.Reason}}
			}
			profile = td.Tier.Profile
		}
	}
	// Candidate routing (issue #112): when the role carries an ordered
	// catalog candidate list, pick the route deterministically — consent,
	// availability (circuit breakers), tariffs, committed budget and model
	// capacity evaluated per session attempt; the decision (reason,
	// endpoint identity, model) is recorded per attempt. Local-first order is
	// the operator's configured order; a recovered local backend wins the
	// NEXT session automatically. Without candidates, #21 behavior is
	// unchanged.
	routeCfg := a.sessionConfigFor(s)
	if adaptive {
		// RouteStage evaluates cfg.Models[role]: swap in the tier profile on a
		// private copy so the shared config map is never mutated.
		models := make(map[string]ModelProfile, len(routeCfg.Models))
		for k, v := range routeCfg.Models {
			models[k] = v
		}
		models[role] = profile
		routeCfg.Models = models
	}
	if len(profile.Candidates) > 0 {
		decision := RouteStage(routeCfg, role, RouteOptions{
			Breakers:         a.breakers,
			CommittedMicro:   ledgerCommittedMicros(a.cfg),
			Tier:             tierDecision.Tier.Name,
			Complexity:       string(tierDecision.Complexity),
			Risk:             string(tierDecision.Risk),
			AssessmentSource: tierDecision.Source,
		})
		recordRoutingDecision(a.cfg.StateDir, decision)
		if !decision.HasSelection() {
			// No permitted route: self-healing blockers (open circuits, budget
			// exhaustion) pause in the RECOVERABLE waiting state — the
			// remote-outage classification waits with bounded backoff and
			// never burns the retry counter. Operator-action blockers
			// (unauthorized, missing tariff) fail visibly instead.
			msg := fmt.Sprintf("no permitted inference candidate for role %q: %s", role, decision.Reason)
			if decision.AllRejectionsTransient() {
				return PiResult{Err: errors.New(msg)}, &stageError{err: errors.New(msg),
					preflight: &RemoteCheckResult{ProviderKey: "candidates", Status: StatusUnreachable, Message: decision.Reason}}
			}
			return PiResult{Err: errors.New(msg)}, errors.New(msg)
		}
		// PIN the session to the selected provider/model: a fresh session
		// resumes from the validated checkpoint/handoff; no irreversible
		// action is ever replayed by the router.
		profile = candidateProfile(profile, *decision.Selected)
		// Provider-switch notification (issue #114): ONE notification per
		// actual routing transition (deduplicated by the durable last
		// provider — no notification storms).
		if prev := s.LastRoutedProvider; prev != "" && prev != decision.Provider {
			a.notify(fmt.Sprintf("Inference provider switch: %s -> %s (route: %s).", prev, decision.Provider, decision.Reason))
		}
		if decision.Provider != "" && s.LastRoutedProvider != decision.Provider {
			_ = a.update(func(st *State) { st.LastRoutedProvider = decision.Provider })
		}
	}
	// Model escalation (issue #113): after validated QUALITY failures
	// (repeated phase failures, structured review rejection, exhausted
	// context) the configured chain may promote a stronger model for THIS
	// session only — never for infrastructure failures, never beyond
	// max_attempts / max_incremental_usd, never to a model the operator did
	// not allow. The decision (reason, model) is recorded durably; the
	// request-boundary budget admission (#110) and project consent (#112)
	// still apply to any promoted cloud model. Exhaustion notifies the
	// operator once.
	escRec := EscalationRecord{}
	escalated := false
	escStart := time.Time{}
	if profile.Escalation != nil {
		class := FailureExecution
		if s.OOMCount >= 1 {
			class = FailureOOM
		}
		model, rec, reason, ok := PlanEscalation(routeCfg, s, role, class)
		escRec = rec
		if ok {
			escStart = time.Now().UTC()
			log.Printf("escalation [%s]: %s -> %s", role, reason, model)
			if len(profile.Candidates) > 0 {
				// Candidate mode: pin the session to the matching
				// candidate (its consent gate was verified by the engine).
				for _, c := range profile.Candidates {
					if c.Model == model {
						profile = candidateProfile(profile, resolveOneCandidate(a.cfg, c))
						escalated = true
					}
				}
			} else {
				profile.ID = model
				escalated = true
			}
			a.update(func(st *State) {
				if st.Escalations == nil {
					st.Escalations = map[string]*EscalationRecord{}
				}
				cp := escRec
				st.Escalations[role] = &cp
			})
		} else if strings.HasPrefix(reason, "escalation attempts exhausted") {
			// Notify once per exhaustion episode; recovery stays resumable
			// (no retries are bypassed, the work simply waits on the
			// existing retry/block path).
			if prev, has := s.Escalations[role]; (has && prev != nil && !prev.ExhaustedNotified) || !has {
				a.notify(fmt.Sprintf("Escalation exhausted for role %q on issue #%d: %s. Recovery continues on the configured model.", role, s.Issue.Number, reason))
				a.update(func(st *State) {
					if st.Escalations == nil {
						st.Escalations = map[string]*EscalationRecord{}
					}
					cp := recOf(s, role)
					cp.ExhaustedNotified = true
					st.Escalations[role] = &cp
				})
			}
		}
	}
	// Cloud privacy override (issue #114): a legacy (non-candidate) cloud
	// profile with /cloud off fails visibly — local-only keeps running.
	if routeCfg.CloudDisabled && a.profileIsCloud(profile) {
		msg := fmt.Sprintf("%s stage targets cloud provider %q but cloud inference is disabled (/cloud off): the request was NOT transmitted", role, profile.Provider)
		return PiResult{Err: errors.New(msg)}, errors.New(msg)
	}
	// Session jsonl path is computed up front so both the pre-flight-unreachable
	// fallback and the post-run fallback write into the same per-issue file.
	session := time.Now().UTC().Format("20060102T150405.000000000")
	sessionsDir := filepath.Join(a.cfg.StateDir, "sessions")
	if s.Issue.Number > 0 {
		sessionsDir = a.artifact(s.Issue.Number, "sessions")
	}
	path := filepath.Join(sessionsDir, fmt.Sprintf("%s-%s.jsonl", role, session))
	// Research evidence path (issue #63): one immutable attempt artifact per
	// stage session, under the issue's attempts tree, named by the CURRENT
	// phase so the next session's handoff can find it by the handoff's
	// from_phase. "" when there is no issue, the role is not granted
	// web_research, or the phase name is unsafe (traversal defense in
	// depth) — all of which keep pre-#63 behavior byte-identical.
	evidencePath := ""
	if s.Issue.Number > 0 && a.cfg.WebResearchRoleAllowed(role) && safeEvidencePhaseName(s.Phase) {
		evidencePath = a.artifact(s.Issue.Number, filepath.Join("attempts", s.Phase, session+".research.json"))
	}
	// Provider-failure alerts (issue #64): the episode-deduplicated notifier
	// wired into the research sidecar for research-capable sessions with an
	// issue. Nil for every other role (alerts disabled, pre-#64 behavior).
	var alerts *researchFailureAlerts
	if s.Issue.Number > 0 && a.cfg.WebResearchRoleAllowed(role) {
		alerts = newResearchFailureAlerts(a, s.Phase, collectCheckSecrets(a.cfg, telegramTokenOf(a)), nil)
	}
	// Remote no-fallback pre-flight (issue #5): when the role's profile points
	// at a user-declared remote endpoint, verify it is reachable and accepts
	// the credential *before* launching Pi. A down remote endpoint must fail
	// this stage with an actionable error, never silently substitute a local
	// provider (Ollama) for the model the plan was written for.
	//
	// Fallback (issue #21, AC-4): an unreachable pre-flight with a healthy
	// configured fallback runs an explicit fallback session instead of
	// waiting. A pre-flight auth failure or a missing fallback keeps the
	// existing hard-fail (outage wait) path unchanged.
	if err, preflight := a.remotePreflight(ctx, role, profile); err != nil {
		unreachable := preflight != nil && preflight.Status == StatusUnreachable
		if unreachable && profile.HasFallback() {
			if res, done := a.runFallbackSession(ctx, s, role, prompt, readOnly, dir, profile, path, evidencePath, alerts,
				"primary pre-flight unreachable"); done {
				return res, nil
			}
			// Fallback could not run (no lease) — fall through to the outage wait.
			return PiResult{Err: err}, &stageError{err: err, preflight: preflight}
		}
		return PiResult{Err: err}, &stageError{err: err, preflight: preflight}
	}
	// Web-search pre-flight (issue #7): an allowlisted role must run with the
	// pinned extension installed and hash-verified. SyncWebSearchExtension is
	// idempotent (a verified install is a no-op), so the check is cheap on the
	// healthy path; any failure fails the stage — never a silent fallback to
	// an extension-free session.
	if a.cfg.WebSearchRoleAllowed(role) {
		if err := SyncWebSearchExtension(ctx, a.cfg); err != nil {
			wrapped := fmt.Errorf("%s stage: web search extension: %w", role, err)
			return PiResult{Err: wrapped}, &stageError{err: wrapped}
		}
	}
	// Web research pre-flight (issue #49): a role granted web_research must
	// run with the supervisor-generated entry hash-verified.
	// SyncWebResearchEntry is idempotent and local-only (no npm, no network);
	// any failure fails the stage — never a silent fallback to an
	// extension-free session.
	if a.cfg.WebResearchRoleAllowed(role) {
		if err := SyncWebResearchEntry(a.cfg); err != nil {
			wrapped := fmt.Errorf("%s stage: web research entry: %w", role, err)
			return PiResult{Err: wrapped}, &stageError{err: wrapped}
		}
	}
	if s.RecoveryPrompt != "" && role != "chat" {
		prompt += "\n\nAdditional operator instruction after a previous failure:\n" + s.RecoveryPrompt
	}
	handoff := a.handoffContext(s)
	if handoff == "" && role == "implement" {
		// Supports an in-flight v1 issue that predates handoff manifests.
		handoff = "Existing plan (plan.md):\n" + truncate(a.readArtifact(s.Issue.Number, "plan.md"), 12000) + "\n"
	}
	if a.cfg.PrefixCache.Enabled {
		// Prefix-cache stability (issue #142, opt-in): stable phase prompt
		// first, dynamic handoff context appended after the canonical marker
		// so provider prompt caches can hit on the unchanged prefix. Legacy
		// order (handoff first) is untouched when the flag is off.
		prompt = StablePromptAssembly(prompt, handoff)
	} else {
		prompt = handoff + prompt
	}
	// Backend resource pool (issue #20): acquire a session lease on this role's
	// inference backend BEFORE launching Pi, so the endpoint's configured
	// capacity is enforced across all projects. A nil pool (standalone legacy
	// App) or an unenforced cap grants immediately (legacy no-op). The lease is
	// released exactly once when the session ends, via defer (AC-1/AC-2: no
	// lost slot on any exit path). The pre-flight probes above run before the
	// acquire so a down remote fails fast without occupying a slot.
	lease, err := a.pool.Acquire(ctx, PiProviderKey(profile), a.ctx.ID, role, a.ctx.Priority)
	if err != nil {
		return PiResult{Err: err}, err
	}
	defer a.pool.Release(lease) // idempotent: safe even if released manually below
	// Per-session config copy carrying the issue label for cost accounting
	// (issue #110) — never mutate the shared App config.
	sessionCfg := a.sessionConfigFor(s)
	res := RunPi(ctx, sessionCfg, dir, role, PiProviderKey(profile), profile.ID, profile.Thinking, prompt, path, evidencePath, alerts, readOnly)
	if escalated && !escStart.IsZero() {
		// Incremental cost bound (issue #113): the escalated session's
		// recorded usage spend accrues to the durable escalation record so
		// the next escalation respects max_incremental_usd.
		cost := usageCostSinceUSD(a.cfg, role, escStart)
		a.update(func(st *State) {
			if r := st.Escalations[role]; r != nil {
				r.IncrementalUSD += cost
			}
		})
	}
	a.recordSessionHealth(profile, res.Err, ctx)
	if res.Err == nil {
		return res, nil
	}
	// Fallback (issue #21, AC-3): fires ONLY on connection/transient
	// classification — never on OOM, execution, credential, or auth failures.
	// At most one fallback session per stage attempt; if the fallback also
	// fails the stage fails normally (retry → block on the primary).
	if profile.HasFallback() && ClassifyFailure(res.Err.Error()) == "connection/transient" {
		if fbRes, done := a.runFallbackSession(ctx, s, role, prompt, readOnly, dir, profile, path, evidencePath, alerts,
			res.Err.Error()); done {
			return fbRes, nil
		}
		// Could not acquire a fallback lease: normal failure path.
		return res, fmt.Errorf("%s (log: %s)", res.Err, res.LogPath)
	}
	return res, fmt.Errorf("%s (log: %s)", res.Err, res.LogPath)
}

// runFallbackSession executes one bounded fallback Pi session for a stage
// whose primary has failed (issue #21, AC-3/AC-4). It announces the
// activation (log + Telegram), acquires/releases the fallback lease (pool caps
// apply), and runs the fallback into the same session jsonl as the primary.
// It returns the fallback PiResult and done=true when the fallback completed
// (success or failure); done=false means no fallback lease could be acquired,
// in which case the caller surfaces the primary error.
func (a *App) runFallbackSession(ctx context.Context, s State, role, prompt string, readOnly bool, dir string, profile ModelProfile, path, evidencePath string, alerts *researchFailureAlerts, reason string) (PiResult, bool) {
	fb := *profile.Fallback
	fbKey := PiProviderKey(fb)
	// Announce the fallback activation (AC-3: log + Telegram).
	a.notify(fmt.Sprintf("⚠️ Issue #%d: %s stage primary failed (%s); activating fallback %s/%s",
		s.Issue.Number, role, reason, fb.Provider, fb.ID))
	// Acquire a fallback lease on the fallback endpoint (pool caps apply).
	fbLease, fbAcqErr := a.pool.Acquire(ctx, fbKey, a.ctx.ID, role+".fallback", a.ctx.Priority)
	if fbAcqErr != nil {
		// Cannot acquire fallback lease: caller returns the primary error.
		return PiResult{}, false
	}
	defer a.pool.Release(fbLease)
	sessionCfg := a.sessionConfigFor(s)
	fbRes := RunPi(ctx, sessionCfg, dir, role, fbKey, fb.ID, fb.Thinking, prompt, path, evidencePath, alerts, readOnly)
	if fbRes.Err != nil {
		// Fallback also failed: the stage fails normally (primary error).
		log.Printf("issue %d: %s fallback %s/%s also failed: %s", s.Issue.Number, role, fb.Provider, fb.ID, fbRes.Err.Error())
		return PiResult{}, true
	}
	return fbRes, true
}

// recordSessionHealth feeds one Pi session outcome into the shared circuit
// registry (issue #111). Cancellation and context errors are never health
// signals (AC-3: user cancellation never triggers fallback — and never
// opens a circuit); connection/transient failures count as host-unavailable;
// credential/auth failures open the circuit with a sticky reason so they
// are surfaced, not silently retried into paid requests. Everything else
// (execution/OOM/memory) is left out: the breaker guards endpoint HEALTH,
// not session quality.
func (a *App) recordSessionHealth(profile ModelProfile, sessionErr error, ctx context.Context) {
	if a.breakers == nil || profile.BaseURL == "" || profile.Provider == "ollama" {
		return
	}
	key := hostPortOf(profile.BaseURL)
	if sessionErr == nil {
		a.breakers.RecordSuccess(key)
		return
	}
	if errors.Is(sessionErr, context.Canceled) || ctx.Err() == context.Canceled {
		return // cancellation is not a health signal
	}
	switch ClassifyFailure(sessionErr.Error()) {
	case "connection/transient":
		a.breakers.RecordFailure(key, ClassHostUnavailable, sessionErr)
	default:
		if strings.Contains(strings.ToLower(sessionErr.Error()), "credential") || strings.Contains(strings.ToLower(sessionErr.Error()), "auth") {
			a.breakers.RecordFailure(key, ClassAuth, sessionErr)
		}
	}
}

// remotePreflight probes the role's remote endpoint before a Pi session is
// launched. Only profiles with an explicit non-default base_url (a user-
// declared remote endpoint) are checked; local providers and provider
// defaults are skipped so the pre-flight adds latency only where the
// Raspberry→Mac Studio (or similar) topology actually exists. It hard-fails
// on connect and auth errors only; a catalog miss is left to Pi/doctor.
// The probe result is returned (nil when no remote endpoint was probed) so
// the stage failure can be classified: unreachable -> remote-outage (wait
// and probe), auth-failed -> execution (credential does not self-heal).
func (a *App) remotePreflight(ctx context.Context, role string, profile ModelProfile) (error, *RemoteCheckResult) {
	if profile.BaseURL == "" || profile.Provider == "ollama" {
		return nil, nil
	}
	key := hostPortOf(profile.BaseURL)
	// Circuit breaker (issue #111): an open circuit denies WITHOUT probing —
	// bounded probe frequency while the Mac Studio is down — and a half-open
	// circuit admits exactly one recovery probe. Catalog provider health
	// policy (max_failures / cooldown) drives the per-endpoint bounds.
	if a.breakers != nil {
		if prov, ok := providerByName(a.cfg.Inference.Providers, profile.Provider); ok {
			a.breakers.SetPolicy(key, BreakerPolicy{MaxFailures: prov.Health.MaxFailures, Cooldown: time.Duration(prov.Health.CooldownSeconds) * time.Second})
		}
		if allowed, _, reason := a.breakers.Allow(key); !allowed {
			return fmt.Errorf("%s stage: %s", role, reason), &RemoteCheckResult{ProviderKey: key, Status: StatusUnreachable, Message: reason}
		}
	}
	var cfg Config
	cfg.Models = map[string]ModelProfile{"preflight": profile}
	for _, res := range CheckRemoteEndpoints(ctx, nil, cfg) {
		if res.Status == StatusUnreachable || res.Status == StatusAuthFailed {
			if a.breakers != nil {
				class := ClassHostUnavailable
				if res.Status == StatusAuthFailed {
					class = ClassAuth
				}
				a.breakers.RecordFailure(key, class, nil)
			}
			return fmt.Errorf("%s stage: remote endpoint %s: %s — not falling back to a local provider; fix the endpoint or its credential", role, hostPortOf(profile.BaseURL), res.Message), &res
		}
		if a.breakers != nil {
			a.breakers.RecordSuccess(key)
		}
	}
	return nil, nil
}

// profileIsCloud reports whether a resolved stage profile routes to a cloud
// catalog provider (used by the /cloud privacy override, issue #114).
func (a *App) profileIsCloud(profile ModelProfile) bool {
	prov, known := providerByName(a.cfg.Inference.Providers, profile.Provider)
	return known && prov.Kind == "cloud"
}
