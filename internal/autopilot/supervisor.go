package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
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
type Supervisor struct {
	cfg         Config         // base (registry) config
	runners     []*App         // one per enabled project, stable order
	runnerIDs   map[string]int // project id -> index into runners
	telegram    *Telegram
	maxParallel int
	// pool is the single shared BackendPool (issue #20) that bounds concurrent
	// Pi sessions per inference backend across ALL runners. It is built once
	// from the registry config and assigned to every runner. A legacy/multi
	// config with no capacity keys yields a fully permissive pool (legacy no-op).
	pool      *BackendPool
	mu        sync.Mutex
	statePath string // <global>/supervisor.json
	lockFile  *os.File
	// selectedMu guards selected: the session-scoped per-user default project
	// cursor (issue #22, AC-2/AC-4). Maps Telegram userID -> index into
	// runners. It is a UI convenience held in memory only: a restart reverts
	// to the no-selection guard, which is the safe direction.
	selectedMu sync.Mutex
	selected   map[int64]int
	// pendingGlobalMu guards pendingGlobal: the in-flight registry-wide
	// confirmation for /pause all (issue #22, AC-4). One pending action per
	// user at a time, with a bounded TTL.
	pendingGlobalMu sync.Mutex
	pendingGlobal   *pendingGlobalAction
}

// NewSupervisor resolves the enabled projects of a multi-project config,
// acquires the registry lock, migrates any legacy root layout, and constructs
// one runner per enabled project (each with its own state dir, per-project
// lock, managed Pi registry and state). It does not start work; call Work.
func NewSupervisor(cfg Config, botToken string) (*Supervisor, error) {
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
		return nil, fmt.Errorf("another supervisor may already be using %s: %w", cfg.StateDir, err)
	}

	// Legacy layout migration (AC-4): move a pre-#18 root state tree into the
	// single enabled project's dir, or fail explicitly when ambiguous/corrupt.
	if err := migrateLegacy(cfg); err != nil {
		lockFile.Close()
		return nil, err
	}

	enabled := enabledProjectIDs(cfg)
	if len(enabled) == 0 {
		lockFile.Close()
		return nil, errors.New("no enabled projects in config")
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
		cfg:         cfg,
		runnerIDs:   map[string]int{},
		telegram:    telegram,
		maxParallel: maxParallelOf(cfg),
		lockFile:    lockFile,
		statePath:   filepath.Join(cfg.StateDir, "supervisor.json"),
		selected:    map[int64]int{},
	}
	// Build the single shared backend pool (issue #20) from the registry
	// config. It is shared by every runner so a named backend's capacity is
	// enforced across projects that resolve to the same PiProviderKey.
	s.pool = NewBackendPool(BuildPoolSpec(cfg))
	for i, id := range enabled {
		eff, err := cfg.SelectProject(id)
		if err != nil {
			s.closeRunners()
			s.Close()
			return nil, fmt.Errorf("project %q: %w", id, err)
		}
		app, err := NewApp(eff, "") // no per-runner Telegram; the shared poller routes to it
		if err != nil {
			s.closeRunners()
			s.Close()
			return nil, fmt.Errorf("project %q: %w", id, err)
		}
		app.telegram = s.telegram // shared bot for notifications (no per-runner poll)
		app.pollTelegram = false  // the Supervisor owns the single poll loop
		app.multiMode = true      // /begin and repo switching are fail-close
		app.pool = s.pool         // shared registry-wide backend pool (issue #20)
		s.runners = append(s.runners, app)
		s.runnerIDs[eff.SelectedProjectID] = i
	}
	return s, nil
}

// closeRunners closes any runners constructed so far (used on a failed NewSupervisor).
func (s *Supervisor) closeRunners() {
	for _, r := range s.runners {
		_ = r.Close()
	}
	s.runners = nil
}

// Close releases the registry lock and every runner.
func (s *Supervisor) Close() error {
	var first error
	for _, r := range s.runners {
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
func (s *Supervisor) Work(ctx context.Context, _ bool) error {
	if s.telegram != nil {
		go s.poll(ctx)
	}
	s.notify(fmt.Sprintf("Pi Autopilot supervisor started with %d project(s): %s. Use /help for commands.", len(s.runners), strings.Join(s.ids(), ", ")))
	var wg sync.WaitGroup
	errs := make([]error, len(s.runners))
	sem := make(chan struct{}, s.maxParallel)
	for i, r := range s.runners {
		wg.Add(1)
		go func(i int, r *App) {
			defer wg.Done()
			sem <- struct{}{} // bound live runners to maxParallel
			defer func() { <-sem }()
			errs[i] = r.Work(ctx, false) // per-runner write to a distinct index: race-free
		}(i, r)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil && !errors.Is(e, context.Canceled) {
			return e
		}
	}
	return ctx.Err()
}

// poll is the single shared Telegram loop for the whole registry (AC-2): one
// getUpdates stream, one persisted offset, commands routed to the owning
// runner. It mirrors Telegram.Poll but decouples the offset from any single
// runner's state so every project shares the same bot cursor.
func (s *Supervisor) poll(ctx context.Context) {
	offset := s.loadOffset()
	for ctx.Err() == nil {
		pollCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		var updates []telegramUpdate
		err := s.telegram.request(pollCtx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 30, "allowed_updates": []string{"message"},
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
	if len(s.runners) == 1 {
		s.runners[0].HandleTelegram(ctx, userID, text)
		return
	}
	commandText, id, found := stripTrailingProjectID(text, s.ids())
	if !found {
		// Unqualified command: the user's /select cursor targets it when set
		// (AC-4); otherwise fail closed — a state-changing command gets
		// explicit usage guidance, anything else the generic routing hint.
		cmd := commandName(text)
		if idx, ok := s.selectedFor(userID); ok {
			s.runners[idx].HandleTelegram(ctx, userID, text)
			return
		}
		if stateChangingCommands[cmd] {
			s.notify(fmt.Sprintf("%s can change a project's state and needs a target. Append the project id as the last word (e.g. %s %s) or /select <id> to set your default project. Projects: %s.",
				cmd, cmd, s.ids()[0], strings.Join(s.ids(), ", ")))
			return
		}
		s.notify(fmt.Sprintf("Multiple projects running (%s). Address one by appending its id as the last word, e.g. /status %s.", strings.Join(s.ids(), ", "), s.ids()[0]))
		return
	}
	idx, ok := s.runnerIDs[id]
	if !ok {
		s.notify(fmt.Sprintf("Unknown project %q (valid: %s).", id, strings.Join(s.ids(), ", ")))
		return
	}
	s.runners[idx].HandleTelegram(ctx, userID, commandText)
}

// routeRegistryCommand handles registry-level commands (issue #22) at the
// Supervisor level: /projects, /status all, /select, /pause all, /resume all,
// the multi-project /help, and the "confirm <action> all" reply that arms and
// disarms the /pause all confirmation. It returns handled=true when the
// message was a registry command (never delegated to a runner).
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
		return false
	case "/resume":
		if rest == "all" {
			s.resumeAll()
			return true
		}
		return false
	}
	// "confirm <action> all" — the explicit confirmation reply for /pause all
	// (issue #22, AC-4). Only the exact scope "all" and known actions are
	// accepted; anything else is refused, never routed to a runner.
	if cmd == "confirm" {
		fields := strings.Fields(text)
		if len(fields) == 3 && fields[2] == "all" && (fields[1] == "pause" || fields[1] == "resume") {
			s.confirmGlobal(userID, fields[1])
			return true
		}
		s.notify("Nothing to confirm. Use /pause all to request a registry-wide pause.")
		return true
	}
	return false
}

// selectProject sets (or reports) the caller's default project for
// unqualified commands (issue #22, AC-2/AC-4). The selection is session-
// scoped: a UI cursor held in memory per user under selectedMu. It is not
// durable — a restart reverts to the no-selection guard, which is the safe
// direction. Unknown ids are refused with the valid list, never guessed.
func (s *Supervisor) selectProject(userID int64, id string) {
	if id == "" {
		if idx, ok := s.selectedFor(userID); ok {
			s.notify("Default project: " + s.runners[idx].ctx.ID + ". Unqualified commands target it until you /select another.")
		} else {
			s.notify("No default project selected. Usage: /select <id> (valid ids: " + strings.Join(s.ids(), ", ") + ")")
		}
		return
	}
	idx, ok := s.runnerIDs[id]
	if !ok {
		s.notify(fmt.Sprintf("Unknown project %q (valid: %s).", id, strings.Join(s.ids(), ", ")))
		return
	}
	s.selectedMu.Lock()
	if s.selected == nil { // test-constructed supervisors may omit the map
		s.selected = map[int64]int{}
	}
	s.selected[userID] = idx
	s.selectedMu.Unlock()
	s.notify("Default project set to " + id + ". Unqualified commands now target " + id + " until you /select another.")
}

// selectedFor reports the caller's selected runner index (issue #22, AC-2).
func (s *Supervisor) selectedFor(userID int64) (int, bool) {
	s.selectedMu.Lock()
	defer s.selectedMu.Unlock()
	idx, ok := s.selected[userID]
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
	"/pause":  true,
	"/resume": true,
	"/retry":  true,
	"/skip":   true,
	"/fix":    true,
	"/reset":  true,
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
	if len(s.runners) == 1 {
		s.applyGlobal("pause")
		return
	}
	s.pendingGlobalMu.Lock()
	s.pendingGlobal = &pendingGlobalAction{userID: userID, action: "pause", exp: time.Now().Add(globalConfirmTTL)}
	s.pendingGlobalMu.Unlock()
	s.notify(fmt.Sprintf("/pause all will pause ALL %d projects (%s). Send `confirm pause all` within 10 minutes to confirm.", len(s.runners), strings.Join(s.ids(), ", ")))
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
	for _, r := range s.runners {
		_ = r.update(func(st *State) {
			if action == "pause" {
				st.Paused = true
			} else {
				st.Paused, st.ChatMode = false, false
			}
		})
	}
	if action == "pause" {
		s.notify(fmt.Sprintf("Paused all %d projects (%s). Use /resume all to restart them.", len(s.runners), strings.Join(s.ids(), ", ")))
	} else {
		s.notify(fmt.Sprintf("Resumed all %d projects (%s).", len(s.runners), strings.Join(s.ids(), ", ")))
	}
}

// projectListing renders the /projects output (issue #22, AC-1): one line per
// project with alias, repo, issue (number + title), phase, paused/blocked
// reason, followed by the shared backend pool section when it has content.
// It never prints credentials, recovery-prompt content or chat history.
func (s *Supervisor) projectListing() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Projects (%d):\n", len(s.runners))
	for _, r := range s.runners {
		b.WriteString(s.projectOverview(r))
	}
	if section := s.pool.poolSummary(); section != "" {
		b.WriteString(section)
	}
	return strings.TrimRight(b.String(), "\n")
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
	return line + "\n"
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
<command> <id>: run /status, /models, /use, /pause, /resume, /retry, /skip, /fix, /chat, /ask, /exit on one project — the project id goes LAST
Unqualified commands only run after /select <id>. /begin is not available in multi-project mode.`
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
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := sendTelegram(s.telegram, ctx, msg); err != nil {
			log.Printf("Telegram notification failed: %s", s.telegram.Redact(err.Error()))
		}
	}()
}

// Status aggregates the registry status for /status all (issue #22, AC-1):
// each runner's self-describing multi-project status (alias + repo header,
// issue, phase, pause/block state, models, backends) followed by the shared
// backend pool section when it has content.
func (s *Supervisor) Status() string {
	var b strings.Builder
	if len(s.runners) > 1 {
		fmt.Fprintf(&b, "Registry: %d projects (%s)\n", len(s.runners), strings.Join(s.ids(), ", "))
	}
	for _, r := range s.runners {
		b.WriteString(r.Status())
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

// ids returns the runner project ids in stable (config) order.
func (s *Supervisor) ids() []string {
	ids := make([]string, 0, len(s.runners))
	for _, r := range s.runners {
		ids = append(ids, r.ctx.ID)
	}
	return ids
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
