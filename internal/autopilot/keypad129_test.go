package autopilot

// Issue #129: interactive Telegram inline-keyboard workflows. Every test is
// offline: the Bot API is a local recorder server (telegramAPIBase seam) and
// notifications are captured through the existing send seam.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// keypadRecorder is a minimal Bot API stand-in: it accepts any method and
// records every request payload, replying ok:true with a message id.
type keypadRecorder struct {
	mu       sync.Mutex
	requests []map[string]any
}

func (r *keypadRecorder) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var payload map[string]any
		json.NewDecoder(req.Body).Decode(&payload)
		r.mu.Lock()
		r.requests = append(r.requests, payload)
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":42}}`)
	})
}

// lastText returns the text of the most recent recorded request.
func (r *keypadRecorder) lastText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.requests) == 0 {
		return ""
	}
	text, _ := r.requests[len(r.requests)-1]["text"].(string)
	return text
}

func (r *keypadRecorder) sent() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]map[string]any, len(r.requests))
	copy(out, r.requests)
	return out
}

// menus returns the recorded keyboard menus: one entry per sendMessage that
// carried a reply_markup, mapping button label -> callback_data.
func (r *keypadRecorder) menus() []map[string]string {
	var menus []map[string]string
	for _, req := range r.sent() {
		raw, ok := req["reply_markup"]
		if !ok {
			continue
		}
		body, _ := json.Marshal(raw)
		var markup struct {
			Keyboard [][]InlineButton `json:"inline_keyboard"`
		}
		if err := json.Unmarshal(body, &markup); err != nil {
			continue
		}
		menu := map[string]string{}
		for _, row := range markup.Keyboard {
			for _, b := range row {
				menu[b.Text] = b.CallbackData
			}
		}
		menus = append(menus, menu)
	}
	return menus
}

func withKeypadAPI(t *testing.T) *keypadRecorder {
	t.Helper()
	rec := &keypadRecorder{}
	srv := httptest.NewServer(rec.handler())
	oldBase := telegramAPIBase
	telegramAPIBase = srv.URL
	t.Cleanup(func() {
		srv.Close()
		telegramAPIBase = oldBase
	})
	return rec
}

// keypadTestApp: an authorized runner with a fake bot attached; notifications
// are captured through the send seam so menu sends and notifies stay apart.
func keypadTestApp(t *testing.T) (*App, *keypadRecorder, *captureSink) {
	t.Helper()
	rec := withKeypadAPI(t)
	a := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	a.cfg.AuthorizedUserID = 7
	a.cfg.TelegramChatID = 123
	a.telegram = NewTelegram("TEST-TOKEN-XYZ", 123)
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	t.Cleanup(func() { resetKeypadsForTest()() })
	return a, rec, sink
}

func lastMenu(t *testing.T, rec *keypadRecorder) map[string]string {
	t.Helper()
	menus := rec.menus()
	if len(menus) == 0 {
		t.Fatalf("no keyboard menu was sent")
	}
	return menus[len(menus)-1]
}

func clickMenu(t *testing.T, a *App, rec *keypadRecorder, userID int64, label string) {
	t.Helper()
	menu := lastMenu(t, rec)
	data, ok := menu[label]
	if !ok {
		t.Fatalf("menu has no button %q (have %v)", label, menuKeys(menu))
	}
	a.HandleTelegramCallback(context.Background(), userID, data)
}

func menuKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// --- framework ---

func TestKeypadStoreBoundaries(t *testing.T) {
	now := time.Now()
	st := &keypadStore{items: map[string]*keypadInteraction{}, now: func() time.Time { return now }}
	token := st.put(&keypadInteraction{op: "x", user: 1, chat: 2})
	if len(keypadCallbackPrefix+token) > 64 {
		t.Fatalf("callback data %q exceeds Telegram's 64-byte limit", keypadCallbackPrefix+token)
	}
	// take claims exactly once; a second take reports done without re-claiming.
	in, ok := st.take(token)
	if !ok || in.done != true || in.result != "" {
		t.Fatalf("first take must claim the interaction")
	}
	in2, ok := st.take(token)
	if !ok || !in2.done {
		t.Fatalf("second take must see the consumed interaction")
	}
	// expiry drops the token: an expired menu never executes.
	now = now.Add(keypadTTL + time.Second)
	if _, ok := st.get(token); ok {
		t.Fatalf("expired interaction must not resolve")
	}
	// bounded size: the oldest interactions are evicted first.
	big := &keypadStore{items: map[string]*keypadInteraction{}, now: func() time.Time { return time.Now() }}
	first := big.put(&keypadInteraction{op: "x"})
	for i := 0; i < keypadMaxInteractions; i++ {
		big.put(&keypadInteraction{op: "x"})
	}
	if _, ok := big.get(first); ok {
		t.Fatalf("oldest interaction must be evicted beyond the bound")
	}
}

func TestKeypadAuthorizationBinding(t *testing.T) {
	in := &keypadInteraction{user: 7, chat: 123}
	if !keypadAuthorized(in, 7, 123) {
		t.Fatal("bound operator must be authorized")
	}
	if keypadAuthorized(in, 8, 123) || keypadAuthorized(in, 7, 999) {
		t.Fatal("cross-user or cross-chat callbacks must be rejected")
	}
	tg := NewTelegram("tok", 123)
	if !tg.ownsChat(123) || !tg.ownsChat(0) || tg.ownsChat(999) {
		t.Fatal("callback chat filter must accept the owned chat and unknown ids, reject others")
	}
}

// --- /use flow ---

func TestUseKeypadFullFlow(t *testing.T) {
	a, rec, _ := keypadTestApp(t)
	ctx := context.Background()

	a.HandleTelegram(ctx, 7, "/use") // bare: selector, not usage text
	menus := rec.menus()
	if len(menus) != 1 || menus[0]["Use: implement"] == "" {
		t.Fatalf("bare /use must render the phase menu, got %v", rec.menus())
	}
	clickMenu(t, a, rec, 7, "Use: implement")
	menu := lastMenu(t, rec)
	if menu["2. coder"] == "" {
		t.Fatalf("model menu must list allowed models, got %v", menuKeys(menu))
	}
	clickMenu(t, a, rec, 7, "2. coder")
	clickMenu(t, a, rec, 7, "✔ Confirm /use")
	snap := a.snapshot()
	if snap.RoleModels["implement"] != "coder" {
		t.Fatalf("confirmed flow must apply the override through /use, got %v", snap.RoleModels)
	}
}

func TestUseKeypadRejectsUnavailableAndUnauthorized(t *testing.T) {
	a, rec, sink := keypadTestApp(t)
	ctx := context.Background()

	// The operator opens the selector; a DIFFERENT user's callbacks are
	// refused at every step and nothing is applied.
	a.HandleTelegram(ctx, 7, "/use")
	clickMenu(t, a, rec, 7, "Use: implement")
	clickMenu(t, a, rec, 8, "2. coder") // cross-user callback
	if got := a.snapshot().RoleModels; len(got) != 0 {
		t.Fatalf("cross-user callbacks must not mutate, got %v", got)
	}
	drainNotifications(t)
	denied := false
	for _, m := range sink.capture() {
		if strings.Contains(m, "Access denied") {
			denied = true
		}
	}
	if !denied {
		t.Fatal("cross-user callback must be denied")
	}

	// No models allowed: the flow is not advertised at all (usage text stays).
	plain := newTestRunner(t, t.TempDir(), "beta", "owner/beta")
	plain.cfg.AuthorizedUserID = 7
	plain.cfg.AllowedModels = nil
	plain.telegram = NewTelegram("TEST-TOKEN-XYZ", 123)
	plain.HandleTelegram(ctx, 7, "/use")
	drainNotifications(t)
	if texts := sink.capture(); len(texts) == 0 || !strings.Contains(texts[len(texts)-1], "Usage: /use") {
		t.Fatal("without models the textual usage must stay (no menu)")
	}
}

func TestUseKeypadDuplicateConfirmAppliesOnce(t *testing.T) {
	a, rec, sink := keypadTestApp(t)
	ctx := context.Background()

	a.HandleTelegram(ctx, 7, "/use")
	clickMenu(t, a, rec, 7, "Use: chat")
	clickMenu(t, a, rec, 7, "1. planner")
	clickMenu(t, a, rec, 7, "✔ Confirm /use")
	if a.snapshot().RoleModels["chat"] != "planner" {
		t.Fatal("first confirm must apply")
	}
	// Replay the SAME callback token (duplicate tap / redelivery): the store
	// refuses the second execution.
	menu := rec.menus()
	var confirmData string
	for _, m := range menu {
		if d, ok := m["✔ Confirm /use"]; ok {
			confirmData = d
		}
	}
	if confirmData == "" {
		t.Fatal("confirm button not found")
	}
	a.HandleTelegramCallback(ctx, 7, confirmData)
	drainNotifications(t)
	msgs := sink.capture()
	found := false
	for _, m := range msgs {
		if strings.Contains(m, "already applied") {
			found = true
		}
	}
	if !found {
		t.Fatalf("duplicate confirm must be refused, got %v", msgs)
	}
}

func TestUseKeypadCancelAndExpiredMenu(t *testing.T) {
	a, rec, _ := keypadTestApp(t)
	ctx := context.Background()

	a.HandleTelegram(ctx, 7, "/use")
	clickMenu(t, a, rec, 7, "✕ Cancel")
	if got := a.snapshot().RoleModels; len(got) != 0 {
		t.Fatalf("cancel must not mutate, got %v", got)
	}

	// A rendered button whose interaction has expired must offer a fresh menu,
	// never execute.
	a.HandleTelegram(ctx, 7, "/use")
	clickMenu(t, a, rec, 7, "Use: review")
	menu := lastMenu(t, rec)
	data := menu["2. coder"]
	oldNow := appKeypads.now
	appKeypads.now = func() time.Time { return time.Now().Add(keypadTTL + time.Minute) }
	a.HandleTelegramCallback(ctx, 7, data)
	appKeypads.now = oldNow
	if got := a.snapshot().RoleModels; len(got) != 0 {
		t.Fatalf("expired selection must never execute, got %v", got)
	}
	msgs := lastMenu(t, rec) // stale path notifies; ensure nothing executed
	_ = msgs
}

func TestKeypadRestartStaleButtons(t *testing.T) {
	a, rec, _ := keypadTestApp(t)
	ctx := context.Background()
	a.HandleTelegram(ctx, 7, "/use")
	clickMenu(t, a, rec, 7, "Use: plan")
	menu := lastMenu(t, rec)
	stale := menu["1. planner"]
	// Simulate a restart: the interaction store is process memory, so old
	// buttons must fail closed.
	restore := resetKeypadsForTest()
	defer restore()
	a.HandleTelegramCallback(ctx, 7, stale)
	if got := a.snapshot().RoleModels; len(got) != 0 {
		t.Fatalf("post-restart button must not execute, got %v", got)
	}
}

// --- /fix free-text prompt ---

func TestFixKeypadPromptFlow(t *testing.T) {
	a, _, sink := keypadTestApp(t)
	ctx := context.Background()
	if err := a.update(func(s *State) {
		s.Phase = "blocked"
		s.BlockedPhase = "implement"
	}); err != nil {
		t.Fatal(err)
	}

	a.HandleTelegram(ctx, 7, "/fix") // bare: prompt for the instruction
	a.HandleTelegram(ctx, 7, "rewrite the parser with tests")
	snap := a.snapshot()
	if snap.RecoveryPrompt != "rewrite the parser with tests" || snap.Phase != "implement" || snap.BlockedPhase != "" {
		t.Fatalf("the prompted message must run exactly /fix <instruction>, got %+v", snap)
	}
	// The prompt is single-use: an unrelated message afterwards is NOT eaten.
	a.HandleTelegram(ctx, 7, "an unrelated plain message")
	if snap2 := a.snapshot(); snap2.RecoveryPrompt != "rewrite the parser with tests" {
		t.Fatalf("prompt must not be reusable, got %q", snap2.RecoveryPrompt)
	}
	_ = sink
}

func TestFixKeypadPromptCancel(t *testing.T) {
	a, _, _ := keypadTestApp(t)
	ctx := context.Background()
	if err := a.update(func(s *State) {
		s.Phase = "blocked"
		s.BlockedPhase = "implement"
	}); err != nil {
		t.Fatal(err)
	}
	a.HandleTelegram(ctx, 7, "/fix")
	a.HandleTelegram(ctx, 7, "/cancel")
	a.mu.Lock()
	pending := a.keypadPrompt
	a.mu.Unlock()
	if pending != nil {
		t.Fatal("/cancel must abort the pending prompt")
	}
}

func TestFixKeypadUnavailableOutsideBlocked(t *testing.T) {
	a, _, sink := keypadTestApp(t)
	// Not blocked: no prompt, textual usage stays.
	a.HandleTelegram(context.Background(), 7, "/fix")
	msgs := sink.waitForExact(1, 2*time.Second)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "Usage: /fix") {
		t.Fatalf("outside blocked phase the textual usage must stay, got %v", msgs)
	}
}

// --- supervisor-level flows ---

func supervisorKeypadFixture(t *testing.T) (*Supervisor, *keypadRecorder, *captureSink) {
	t.Helper()
	rec := withKeypadAPI(t)
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.AuthorizedUserID = 7
	cfg.TelegramChatID = 123
	ra := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	rb := newTestRunner(t, t.TempDir(), "beta", "owner/beta")
	ra.cfg.AuthorizedUserID = 7
	rb.cfg.AuthorizedUserID = 7
	s := &Supervisor{
		cfg:           cfg,
		runners:       []*App{ra, rb},
		runnerIDs:     map[string]int{"alpha": 0, "beta": 1},
		telegram:      NewTelegram("TEST-TOKEN-XYZ", 123),
		runnerHandles: map[string]*runnerHandle{},
	}
	sink := newCaptureSink()
	withCapturedTelegram(t, sink)
	t.Cleanup(func() { resetKeypadsForTest()() })
	return s, rec, sink
}

func TestSupervisorPauseKeypadFlow(t *testing.T) {
	s, rec, _ := supervisorKeypadFixture(t)
	ctx := context.Background()

	// Bare /pause with 2+ projects: selector instead of falling through.
	if !s.routeRegistryCommand(ctx, 7, "/pause") {
		t.Fatal("bare /pause with multiple projects must be handled by the keypad menu")
	}
	menu := lastMenu(t, rec)
	if menu["alpha"] == "" || menu["beta"] == "" {
		t.Fatalf("menu must list the authorized projects, got %v", menuKeys(menu))
	}
	clickSup(t, s, rec, 7, "alpha")
	clickSup(t, s, rec, 7, "✔ Confirm")
	pausedA, pausedB := s.runners[0].snapshot().Paused, s.runners[1].snapshot().Paused
	if !pausedA || pausedB {
		t.Fatalf("confirmed selection must pause ONLY the chosen project (alpha=%v beta=%v)", pausedA, pausedB)
	}
}

func TestSupervisorKeypadDuplicateConfirmAppliesOnce(t *testing.T) {
	s, rec, sink := supervisorKeypadFixture(t)
	ctx := context.Background()
	s.routeRegistryCommand(ctx, 7, "/pause")
	clickSup(t, s, rec, 7, "beta")
	// capture the confirm button data, then tap it twice.
	var confirmData string
	for _, m := range rec.menus() {
		if d, ok := m["✔ Confirm"]; ok {
			confirmData = d
		}
	}
	if confirmData == "" {
		t.Fatal("confirm button missing")
	}
	s.handleSupervisorKeypad(ctx, 7, 123, confirmData)
	first := s.runners[1].snapshot().Paused
	if !first {
		t.Fatal("first confirm must pause beta")
	}
	// Un-pause, then replay the OLD confirm token: it must be refused and the
	// project must stay un-paused (no re-execution of the stale mutation).
	s.runners[1].update(func(st *State) { st.Paused = false })
	s.handleSupervisorKeypad(ctx, 7, 123, confirmData)
	if s.runners[1].snapshot().Paused {
		t.Fatal("duplicate confirm must not re-execute the mutation")
	}
	drainNotifications(t)
	msgs := sink.capture()
	found := false
	for _, m := range msgs {
		if strings.Contains(m, "already applied") {
			found = true
		}
	}
	if !found {
		t.Fatalf("duplicate confirm must report refusal, got %v", msgs)
	}
}

func TestSupervisorKeypadUnauthorizedAndCrossChat(t *testing.T) {
	s, rec, _ := supervisorKeypadFixture(t)
	ctx := context.Background()
	s.routeRegistryCommand(ctx, 7, "/scheduler")
	menu := lastMenu(t, rec)
	data := menu["priority_drain"]
	// Cross-user callback: refused, mode untouched.
	s.handleSupervisorKeypad(ctx, 8, 123, data)
	if s.registrySchedulerModeLocked() != "parallel" {
		t.Fatal("cross-user callback must not switch the scheduler mode")
	}
	// Cross-chat is filtered at the poll boundary (ownsChat) AND the binding
	// check: even a injected call with the wrong chat is refused.
	s.handleSupervisorKeypad(ctx, 7, 999, data)
	if s.registrySchedulerModeLocked() != "parallel" {
		t.Fatal("cross-chat callback must not switch the scheduler mode")
	}
}

func TestSupervisorKeypadRemovedProjectFailsClosed(t *testing.T) {
	s, rec, _ := supervisorKeypadFixture(t)
	ctx := context.Background()
	s.routeRegistryCommand(ctx, 7, "/pause")
	clickSup(t, s, rec, 7, "beta")
	// The project disappears from the registry before the confirm tap.
	s.mu.Lock()
	delete(s.runnerIDs, "beta")
	s.mu.Unlock()
	var confirmData string
	for _, m := range rec.menus() {
		if d, ok := m["✔ Confirm"]; ok {
			confirmData = d
		}
	}
	s.handleSupervisorKeypad(ctx, 7, 123, confirmData)
	// The synthesized "/pause beta" goes through the normal route, which
	// refuses unknown projects — the menu never bypasses validation.
	betaPaused := s.runners[1].snapshot().Paused
	if betaPaused {
		t.Fatal("removed project must not be pausable via a stale menu")
	}
}

func clickSup(t *testing.T, s *Supervisor, rec *keypadRecorder, userID int64, label string) {
	t.Helper()
	menu := lastMenu(t, rec)
	data, ok := menu[label]
	if !ok {
		t.Fatalf("menu has no button %q (have %v)", label, menuKeys(menu))
	}
	s.routeCallback(context.Background(), userID, data)
}

func TestSupervisorSingleProjectKeepsTextualPause(t *testing.T) {
	s, _, _ := supervisorKeypadFixture(t)
	// One project: bare /pause stays unambiguous — no menu, legacy routing.
	s.mu.Lock()
	s.runners = s.runners[:1]
	s.runnerIDs = map[string]int{"alpha": 0}
	s.mu.Unlock()
	if s.routeRegistryCommand(context.Background(), 7, "/pause") {
		t.Fatal("single-project bare /pause must keep the legacy fall-through")
	}
}

func TestKeypadFeatureFlagOptOut(t *testing.T) {
	a, _, sink := keypadTestApp(t)
	a.cfg.TelegramCommandsDisabled = true
	a.HandleTelegram(context.Background(), 7, "/use")
	msgs := sink.waitForExact(1, 2*time.Second)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "Usage: /use") {
		t.Fatalf("telegram_commands_disabled must keep textual behavior, got %v", msgs)
	}
}

func TestLegacyCallbacksUnaffected(t *testing.T) {
	a, _, sink := keypadTestApp(t)
	// Non-"k:" callback data keeps the ALREADY_DONE routing: unknown buttons
	// get the legacy refusal ("Unknown button."), never the keypad stale line.
	a.HandleTelegramCallback(context.Background(), 7, "definitely-not-a-keypad-token")
	msgs := sink.waitForExact(1, 2*time.Second)
	if len(msgs) != 1 || !strings.Contains(msgs[0], "Unknown button.") {
		t.Fatalf("legacy callback routing must be untouched, got %v", msgs)
	}
	if got := a.snapshot().RoleModels; len(got) != 0 {
		t.Fatal("legacy callback must not touch state")
	}
}
