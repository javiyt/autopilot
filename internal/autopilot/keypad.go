package autopilot

// Interactive Telegram inline-keyboard workflows (issue #129).
//
// Telegram's native command menu (issue #128) can only insert a command
// NAME, never its arguments. This file adds deterministic, server-side-bound
// inline-keyboard flows for the supported parameterized commands so an
// operator can manage projects, models and scheduling from a phone without
// memorizing syntax. Textual commands stay fully backward compatible: an
// explicit textual argument always goes through the original parser, and the
// keyboard flows execute the SAME validated command handlers by synthesizing
// the textual command (authorization, confirmations, leases and merge
// policies are re-checked there — a menu never bypasses anything).
//
// Design rules (issue #129 security contract):
//   - callback_data is opaque and short ("k:" + 12 hex chars, well inside
//     Telegram's 64-byte limit). It never encodes prompts, credentials or
//     repository content: all state lives server-side in keypadStore.
//   - every interaction is bound to the authorized user, the configured
//     chat, the source message, the operation and a TTL; authorization and
//     current state are re-validated on EVERY callback and again before the
//     final action executes.
//   - confirmed mutations are idempotent: a consumed interaction is marked
//     done under the store lock, so duplicate taps, reordered callbacks and
//     Telegram redelivery can never repeat a mutation.
//   - expired, stale (post-restart) or unknown tokens never execute; the
//     operator is offered a fresh menu instead.
//   - nothing here performs inference: navigation and management actions are
//     pure Go + Telegram API calls.
import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// keypadCallbackPrefix marks callback_data that belongs to the keypad
	// flow; everything else keeps the legacy ALREADY_DONE decision routing.
	keypadCallbackPrefix = "k:"
	// keypadTTL bounds how long an interaction (and its buttons) stay valid.
	keypadTTL = 10 * time.Minute
	// keypadMaxInteractions bounds the server-side state; the oldest
	// interactions are evicted first (an evicted button behaves like an
	// expired one: a fresh menu, never an execution).
	keypadMaxInteractions = 256
	// keypadMaxButtons caps one rendered menu (Telegram has no hard limit we
	// need, but a menu is navigation, not a directory dump).
	keypadMaxButtons = 24
	// keypadPageButtons caps buttons per page for the paginated selectors.
	keypadPageButtons = 12
)

// keypadInteraction is one server-side interaction: a rendered menu (or a
// pending confirmation/prompt) bound to the operator who may advance it.
type keypadInteraction struct {
	token     string
	user      int64 // authorized user id allowed to advance it
	chat      int64 // configured chat id (never taken from callback data)
	messageID int   // menu message this interaction edits in place
	op        string
	data      map[string]string
	created   time.Time
	expires   time.Time
	done      bool   // a terminal action already ran for this interaction
	result    string // what it ran, for duplicate-tap reporting
}

// keypadStore is the process-scoped interaction registry. In-memory by
// design: after a restart old buttons fail closed (fresh menu, never an
// execution), which is the required restart behavior.
type keypadStore struct {
	mu    sync.Mutex
	items map[string]*keypadInteraction
	order []string // insertion order for bounded eviction
	now   func() time.Time
}

var (
	appKeypads        = &keypadStore{items: map[string]*keypadInteraction{}, now: time.Now}
	supervisorKeypads = &keypadStore{items: map[string]*keypadInteraction{}, now: time.Now}
)

func newKeypadToken() string {
	buf := make([]byte, 6) // 12 hex chars: opaque, short, collision-averse
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func (st *keypadStore) put(in *keypadInteraction) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.pruneLocked()
	in.token = newKeypadToken()
	in.created = st.clock()
	in.expires = in.created.Add(keypadTTL)
	st.items[in.token] = in
	st.order = append(st.order, in.token)
	for len(st.order) > keypadMaxInteractions {
		old := st.order[0]
		st.order = st.order[1:]
		delete(st.items, old)
	}
	return in.token
}

func (st *keypadStore) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

// get returns the live interaction for a token (expired tokens are dropped).
func (st *keypadStore) get(token string) (*keypadInteraction, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	in, ok := st.items[token]
	if !ok {
		return nil, false
	}
	if st.clock().After(in.expires) {
		delete(st.items, token)
		return nil, false
	}
	return in, true
}

// take atomically claims a NOT-YET-DONE interaction: the first duplicate or
// reordered callback wins, later ones see done=true and must not re-execute.
func (st *keypadStore) take(token string) (*keypadInteraction, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	in, ok := st.items[token]
	if !ok || st.clock().After(in.expires) {
		delete(st.items, token)
		return nil, false
	}
	if in.done {
		return in, true
	}
	in.done = true
	return in, true
}

func (st *keypadStore) markDone(token, result string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if in, ok := st.items[token]; ok {
		in.done = true
		in.result = result
	}
}

func (st *keypadStore) remove(token string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.items, token)
	for i, t := range st.order {
		if t == token {
			st.order = append(st.order[:i], st.order[i+1:]...)
			break
		}
	}
}

func (st *keypadStore) pruneLocked() {
	now := st.clock()
	for len(st.order) > 0 {
		first := st.order[0]
		if in, ok := st.items[first]; !ok || now.After(in.expires) {
			st.order = st.order[1:]
			delete(st.items, first)
			continue
		}
		break
	}
}

// resetKeypadsForTest swaps in empty stores and returns a restore func.
func resetKeypadsForTest() func() {
	appSave, supSave := appKeypads, supervisorKeypads
	appKeypads = &keypadStore{items: map[string]*keypadInteraction{}, now: time.Now}
	supervisorKeypads = &keypadStore{items: map[string]*keypadInteraction{}, now: time.Now}
	return func() { appKeypads, supervisorKeypads = appSave, supSave }
}

// keypadRow renders one keyboard row from label/token pairs.
func keypadRow(pairs ...[2]string) []InlineButton {
	row := make([]InlineButton, 0, len(pairs))
	for _, p := range pairs {
		row = append(row, InlineButton{Text: p[0], CallbackData: p[1]})
	}
	return row
}

func keypadCallbackToken(in *keypadInteraction, st *keypadStore) string {
	return keypadCallbackPrefix + st.put(in)
}

// keypadStaleLine is the replacement view for unknown/expired tokens: a menu
// can never EXECUTE after expiry — the operator is told to re-invoke.
const keypadStaleLine = "This menu expired. Send the command again to get a fresh one."

// keypadAuthorized reports whether the callback comes from the bound user
// and chat. Authorization is re-checked on EVERY callback (issue #129 AC),
// never only at render time.
func keypadAuthorized(in *keypadInteraction, userID, chatID int64) bool {
	return in.user == userID && in.chat == chatID
}

// ---------- app-level flows (single runner) ----------

// keypadEnabled reports whether interactive menus may be offered at all.
func keypadEnabled(cfg *Config, hasTelegram bool) bool {
	return hasTelegram && !cfg.TelegramCommandsDisabled
}

// offerUseKeypad starts the project-free /use selector: phase (role) first,
// then the eligible models of that phase. Unavailable roles are never shown.
func offerUseKeypad(ctx context.Context, a *App, userID int64) bool {
	if !keypadEnabled(&a.cfg, a.telegram != nil) {
		return false
	}
	roles := useRoleList(&a.cfg)
	if len(roles) == 0 {
		return false
	}
	a.renderUseRoleMenu(ctx, userID, roles)
	return true
}

func (a *App) renderUseRoleMenu(ctx context.Context, userID int64, roles []string) {
	var rows [][]InlineButton
	for _, role := range roles {
		role := role
		in := &keypadInteraction{op: "use-role", user: userID, chat: a.cfg.TelegramChatID, data: map[string]string{"role": role}}
		rows = append(rows, keypadRow([2]string{"Use: " + role, keypadCallbackPrefix + appKeypads.put(in)}))
	}
	rows = append(rows, keypadRow([2]string{"✕ Cancel", a.keypadCancelToken(userID, "use-cancel")}))
	a.sendKeypadMenu(ctx, fmt.Sprintf("/use — pick the phase to override. Models: %s. The override applies to the next Pi session for that phase only.", strings.Join(roles, ", ")), rows)
}

func (a *App) renderUseModelMenu(ctx context.Context, userID int64, role string) {
	models := a.cfg.AllowedModels
	if len(models) == 0 {
		a.sendKeypadMenu(ctx, fmt.Sprintf("No models are allowed for phase %q. Current /use selections stay untouched.", role),
			[][]InlineButton{keypadRow([2]string{"⟲ Back", a.useRolesBackToken(userID)})})
		return
	}
	var rows [][]InlineButton
	for i, m := range models {
		m := m
		in := &keypadInteraction{op: "use-confirm", user: userID, chat: a.cfg.TelegramChatID,
			data: map[string]string{"role": role, "index": fmt.Sprint(i + 1), "model": m}}
		rows = append(rows, keypadRow([2]string{fmt.Sprintf("%d. %s", i+1, m), keypadCallbackPrefix + appKeypads.put(in)}))
	}
	rows = append(rows, keypadRow([2]string{"⟲ Back", a.useRolesBackToken(userID)}, [2]string{"✕ Cancel", a.keypadCancelToken(userID, "use-cancel")}))
	a.sendKeypadMenu(ctx, fmt.Sprintf("/use %s — pick a model. Cloud models require the double cloud gate and never apply silently.", role), rows)
}

func (a *App) useRolesBackToken(userID int64) string {
	in := &keypadInteraction{op: "use-roles", user: userID, chat: a.cfg.TelegramChatID}
	return keypadCallbackPrefix + appKeypads.put(in)
}

func (a *App) keypadCancelToken(userID int64, op string) string {
	in := &keypadInteraction{op: op, user: userID, chat: a.cfg.TelegramChatID}
	return keypadCallbackPrefix + appKeypads.put(in)
}

func (a *App) sendKeypadMenu(ctx context.Context, text string, rows [][]InlineButton) {
	if a.telegram == nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := a.telegram.SendKeyboard(sendCtx, text, rows); err != nil {
		log.Printf("Telegram keypad menu: %v", a.telegram.Redact(err.Error()))
	}
}

// offerFixKeypad starts the /fix flow: the runner asks for the recovery
// instruction as the NEXT chat message (a prompt, not a menu), because free
// text cannot be encoded in callback_data. Unrelated messages are never
// consumed while no prompt is pending; /cancel aborts.
func offerFixKeypad(ctx context.Context, a *App, userID int64) bool {
	if !keypadEnabled(&a.cfg, a.telegram != nil) {
		return false
	}
	snap := a.snapshot()
	if snap.Phase != "blocked" {
		return false
	}
	in := &keypadInteraction{op: "fix-prompt", user: userID, chat: a.cfg.TelegramChatID}
	token := appKeypads.put(in)
	a.mu.Lock()
	a.keypadPrompt = in
	a.keypadPromptToken = token
	a.mu.Unlock()
	a.sendKeypadMenu(ctx, "Send the recovery instruction as your next message (it is used verbatim as /fix <instruction>). Send /cancel to abort.", nil)
	return true
}

// takeKeypadPrompt consumes the pending /fix prompt if the message is free
// text from the bound user. Returns the instruction to execute.
func (a *App) takeKeypadPrompt(userID int64, text string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.keypadPrompt == nil || a.keypadPrompt.user != userID {
		return "", false
	}
	prompt := a.keypadPrompt
	a.keypadPrompt = nil
	a.keypadPromptToken = ""
	if time.Now().After(prompt.expires) {
		appKeypads.remove(prompt.token)
		return "", false
	}
	prompt.done = true
	appKeypads.markDone(prompt.token, "prompt consumed")
	return text, true
}

// handleAppKeypad advances one app-level interaction. It is invoked from
// HandleTelegramCallback ONLY for "k:"-prefixed callback data; everything
// else keeps the legacy ALREADY_DONE routing untouched.
func (a *App) handleAppKeypad(ctx context.Context, userID, chatID int64, data string) {
	token := strings.TrimPrefix(data, keypadCallbackPrefix)
	in, ok := appKeypads.get(token)
	if !ok {
		a.notify(keypadStaleLine)
		return
	}
	if !keypadAuthorized(in, userID, chatID) {
		a.notify("Access denied. This menu belongs to another operator/chat.")
		return
	}
	switch in.op {
	case "cancel", "use-cancel":
		appKeypads.remove(token)
		a.mu.Lock()
		if a.keypadPrompt == in {
			a.keypadPrompt = nil
			a.keypadPromptToken = ""
		}
		a.mu.Unlock()
		a.notify("Cancelled. No change was made.")
	case "use-roles":
		a.renderUseRoleMenu(ctx, userID, useRoleList(&a.cfg))
	case "use-role":
		appKeypads.markDone(token, "phase selected: "+in.data["role"])
		a.renderUseModelMenu(ctx, userID, in.data["role"])
	case "use-confirm":
		a.notify(fmt.Sprintf("Confirm: /use %s %s (%s). Tap the confirm button to apply, or Cancel to keep the current selection.",
			in.data["role"], in.data["index"], in.data["model"]))
		confirm := &keypadInteraction{op: "use-exec", user: userID, chat: chatID,
			data: map[string]string{"cmd": "/use " + in.data["role"] + " " + in.data["index"]}}
		appKeypads.markDone(token, "awaiting confirmation")
		a.sendKeypadMenu(ctx, "Apply the model override?", [][]InlineButton{
			keypadRow([2]string{"✔ Confirm /use", keypadCallbackPrefix + appKeypads.put(confirm)}, [2]string{"✕ Cancel", a.keypadCancelToken(userID, "use-cancel")}),
		})
	case "use-exec":
		a.executeKeypadCommand(ctx, userID, chatID, token, in.data["cmd"])
	default:
		a.notify(keypadStaleLine)
	}
}

// executeKeypadCommand runs the synthesized textual command through the
// ORIGINAL handler: revalidation (phase, blocked state, model eligibility,
// budgets) happens there, so a stale menu can never mutate state. Duplicate
// taps hit the done-mark and are refused.
func (a *App) executeKeypadCommand(ctx context.Context, userID, chatID int64, token, cmd string) {
	claimed, ok := appKeypads.take(token)
	if !ok {
		a.notify(keypadStaleLine)
		return
	}
	if claimed.result != "" {
		// A terminal action already ran for this token: duplicates and
		// redeliveries are refused, never re-executed.
		a.notify("This selection was already applied.")
		return
	}
	claimed.result = cmd
	appKeypads.markDone(token, cmd)
	a.HandleTelegram(ctx, userID, cmd)
}

// useRoleList lists the phases /use can override — the same fixed role set
// the textual /use parser accepts. No model selection exists at all when no
// models are allowed, so the flow is unavailable then.
func useRoleList(cfg *Config) []string {
	if len(cfg.AllowedModels) == 0 {
		return nil
	}
	return []string{"investigate", "plan", "verify", "implement", "review", "chat", "triage"}
}

// ---------- supervisor-level flows (registry-wide) ----------

// offerSupervisorKeypad renders the project selector (or the direct mode /
// priority menus) for the registry-wide commands. Only the owning Supervisor
// runs these, so multi-instance deployments never fight over one menu.
func (s *Supervisor) offerSupervisorKeypad(ctx context.Context, cmd string, userID int64) bool {
	if !keypadEnabled(&s.cfg, s.telegram != nil) {
		return false
	}
	ids := s.supervisorProjectIDs()
	switch cmd {
	case "/pause", "/resume":
		if len(ids) < 2 {
			return false // single project: the textual command is unambiguous
		}
		s.renderSupProjectMenu(ctx, cmd, userID, ids, 0)
		return true
	case "/priority":
		if len(ids) == 0 {
			return false
		}
		s.renderSupPriorityMenu(ctx, userID, ids, 0)
		return true
	case "/scheduler":
		s.renderSupSchedulerMenu(ctx, userID)
		return true
	}
	return false
}

func (s *Supervisor) supervisorProjectIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.runnerIDs))
	for id := range s.runnerIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (s *Supervisor) renderSupProjectMenu(ctx context.Context, cmd string, userID int64, ids []string, start int) {
	if start < 0 || start >= len(ids) {
		start = 0
	}
	end := start + keypadPageButtons
	if end > len(ids) {
		end = len(ids)
	}
	var rows [][]InlineButton
	for _, id := range ids[start:end] {
		id := id
		in := &keypadInteraction{op: "sup-confirm", user: userID, chat: s.cfg.TelegramChatID,
			data: map[string]string{"cmd": cmd + " " + id, "cmdname": cmd, "project": id}}
		rows = append(rows, keypadRow([2]string{id, keypadCallbackPrefix + supervisorKeypads.put(in)}))
	}
	if start > 0 {
		rows = append(rows, keypadRow([2]string{"◀ Prev", s.supPageToken(cmd, userID, ids, start-keypadPageButtons)}))
	}
	if end < len(ids) {
		rows = append(rows, keypadRow([2]string{"Next ▶", s.supPageToken(cmd, userID, ids, end)}))
	}
	rows = append(rows, keypadRow([2]string{"✕ Cancel", s.supCancelToken(userID)}))
	s.sendSupKeypad(ctx, fmt.Sprintf("%s — pick the project (current state is re-validated before anything executes):", cmd), rows)
}

func (s *Supervisor) supPageToken(cmd string, userID int64, ids []string, start int) string {
	in := &keypadInteraction{op: "sup-projects", user: userID, chat: s.cfg.TelegramChatID,
		data: map[string]string{"cmd": cmd, "ids": strings.Join(ids, ","), "start": fmt.Sprint(start)}}
	return keypadCallbackPrefix + supervisorKeypads.put(in)
}

func (s *Supervisor) supCancelToken(userID int64) string {
	in := &keypadInteraction{op: "sup-cancel", user: userID, chat: s.cfg.TelegramChatID}
	return keypadCallbackPrefix + supervisorKeypads.put(in)
}

func (s *Supervisor) renderSupPriorityMenu(ctx context.Context, userID int64, ids []string, start int) {
	if start < 0 || start >= len(ids) {
		start = 0
	}
	end := start + keypadPageButtons
	if end > len(ids) {
		end = len(ids)
	}
	var rows [][]InlineButton
	for _, id := range ids[start:end] {
		id := id
		in := &keypadInteraction{op: "sup-priority-value", user: userID, chat: s.cfg.TelegramChatID,
			data: map[string]string{"project": id}}
		rows = append(rows, keypadRow([2]string{"Priority: " + id, keypadCallbackPrefix + supervisorKeypads.put(in)}))
	}
	if start > 0 {
		rows = append(rows, keypadRow([2]string{"◀ Prev", s.supPriorityPageToken(userID, ids, start-keypadPageButtons)}))
	}
	if end < len(ids) {
		rows = append(rows, keypadRow([2]string{"Next ▶", s.supPriorityPageToken(userID, ids, end)}))
	}
	rows = append(rows, keypadRow([2]string{"✕ Cancel", s.supCancelToken(userID)}))
	order := s.drainOrderSnapshot()
	s.mu.Lock()
	mode := s.registrySchedulerModeLocked()
	s.mu.Unlock()
	s.sendSupKeypad(ctx, fmt.Sprintf("Scheduler mode: %s. Drain order: %s. Pick a project to set its priority (lower drains first).", mode, orEmptyOrder(order)), rows)
}

func (s *Supervisor) supPriorityPageToken(userID int64, ids []string, start int) string {
	in := &keypadInteraction{op: "sup-priority-projects", user: userID, chat: s.cfg.TelegramChatID,
		data: map[string]string{"ids": strings.Join(ids, ","), "start": fmt.Sprint(start)}}
	return keypadCallbackPrefix + supervisorKeypads.put(in)
}

func (s *Supervisor) renderSupPriorityValues(ctx context.Context, in *keypadInteraction) {
	project := in.data["project"]
	var rows [][]InlineButton
	for _, v := range []string{"10", "20", "50", "100", "reset"} {
		v := v
		confirm := &keypadInteraction{op: "sup-exec", user: in.user, chat: in.chat,
			data: map[string]string{"cmd": "/priority " + project + " " + v}}
		rows = append(rows, keypadRow([2]string{"Set " + v, keypadCallbackPrefix + supervisorKeypads.put(confirm)}))
	}
	rows = append(rows, keypadRow([2]string{"✕ Cancel", s.supCancelToken(in.user)}))
	s.sendSupKeypad(ctx, fmt.Sprintf("Priority for %q — lower drains first; reset removes the entry. Confirm to apply:", project), rows)
}

func (s *Supervisor) renderSupSchedulerMenu(ctx context.Context, userID int64) {
	s.mu.Lock()
	mode := s.registrySchedulerModeLocked()
	s.mu.Unlock()
	var rows [][]InlineButton
	for _, m := range []string{"parallel", "priority_drain", "default"} {
		m := m
		confirm := &keypadInteraction{op: "sup-exec", user: userID, chat: s.cfg.TelegramChatID,
			data: map[string]string{"cmd": "/scheduler " + m}}
		label := m
		if strings.HasPrefix(mode, m) {
			label = m + " (current)"
		}
		rows = append(rows, keypadRow([2]string{label, keypadCallbackPrefix + supervisorKeypads.put(confirm)}))
	}
	rows = append(rows, keypadRow([2]string{"✕ Cancel", s.supCancelToken(userID)}))
	s.sendSupKeypad(ctx, s.schedulerReportLine()+". Switching modes is disruptive: queued work is re-ordered at safe checkpoints. Pick a mode to confirm:", rows)
}

func (s *Supervisor) sendSupKeypad(ctx context.Context, text string, rows [][]InlineButton) {
	if s.telegram == nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s.telegram.SendKeyboard(sendCtx, text, rows); err != nil {
		log.Printf("Telegram keypad menu: %v", s.telegram.Redact(err.Error()))
	}
}

// handleSupervisorKeypad advances one registry-wide interaction. Every
// terminal action re-runs the FULL textual command through s.route, which
// re-checks authorization, registry state, drain order validity and leases —
// a menu is navigation only and can never bypass those gates.
func (s *Supervisor) handleSupervisorKeypad(ctx context.Context, userID, chatID int64, data string) {
	token := strings.TrimPrefix(data, keypadCallbackPrefix)
	in, ok := supervisorKeypads.get(token)
	if !ok {
		s.notify(keypadStaleLine)
		return
	}
	if !keypadAuthorized(in, userID, chatID) {
		s.notify("Access denied. This menu belongs to another operator/chat.")
		return
	}
	switch in.op {
	case "sup-cancel":
		supervisorKeypads.remove(token)
		s.notify("Cancelled. No change was made.")
	case "sup-projects":
		cmd := in.data["cmd"]
		ids := strings.Split(in.data["ids"], ",")
		start := 0
		if n, err := fmt.Sscan(in.data["start"], &start); err != nil || n != 1 || start < 0 {
			start = 0
		}
		s.renderSupProjectMenu(ctx, cmd, userID, ids, start)
	case "sup-confirm":
		supervisorKeypads.markDone(token, "awaiting confirmation")
		cmdName, project := in.data["cmdname"], in.data["project"]
		warning := fmt.Sprintf("Apply %q to project %q? The current state is re-validated before execution.", cmdName, project)
		if cmdName == "/remove" {
			warning = fmt.Sprintf("Remove project %q? Its local state is archived (nothing is deleted) and the project stops running. Confirm to proceed.", project)
		}
		exec := &keypadInteraction{op: "sup-exec", user: userID, chat: chatID, data: map[string]string{"cmd": in.data["cmd"]}}
		s.sendSupKeypad(ctx, warning, [][]InlineButton{
			keypadRow([2]string{"✔ Confirm", keypadCallbackPrefix + supervisorKeypads.put(exec)}, [2]string{"✕ Cancel", s.supCancelToken(userID)}),
		})
	case "sup-priority-projects":
		ids := strings.Split(in.data["ids"], ",")
		start := 0
		if n, err := fmt.Sscan(in.data["start"], &start); err != nil || n != 1 || start < 0 {
			start = 0
		}
		s.renderSupPriorityMenu(ctx, userID, ids, start)
	case "sup-priority-value":
		supervisorKeypads.markDone(token, "project selected: "+in.data["project"])
		s.renderSupPriorityValues(ctx, in)
	case "sup-exec":
		claimed, ok := supervisorKeypads.take(token)
		if !ok {
			s.notify(keypadStaleLine)
			return
		}
		if claimed.result != "" {
			// A terminal action already ran for this token: duplicates and
			// redeliveries are refused, never re-executed.
			s.notify("This selection was already applied.")
			return
		}
		claimed.result = claimed.data["cmd"]
		supervisorKeypads.markDone(token, claimed.data["cmd"])
		s.route(ctx, userID, claimed.data["cmd"])
	default:
		s.notify(keypadStaleLine)
	}
}

func orEmptyOrder(order []string) string {
	if len(order) == 0 {
		return "(empty)"
	}
	return strings.Join(order, " > ")
}
