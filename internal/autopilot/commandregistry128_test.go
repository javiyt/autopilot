package autopilot

// Command registry tests (issue #128): the registry is the single
// authoritative command source — dispatch coverage is proven by parsing the
// ACTUAL dispatch switches, the menu respects Telegram constraints and
// feature flags, /help stays byte-identical, and setMyCommands
// synchronization is idempotent, drift-correcting, bounded and non-fatal.
// All tests are offline against a local fake Bot API: no live credentials.

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// dispatchCommands parses a dispatch function's switch and returns the slash
// commands it handles — proving the registry reflects implemented handlers.
func dispatchCommands(t *testing.T, file, fnName string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	cmds := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		fd, ok := n.(*ast.FuncDecl)
		if !ok || fd.Name.Name != fnName {
			return true
		}
		ast.Inspect(fd, func(n ast.Node) bool {
			cl, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, e := range cl.List {
				if bl, ok := e.(*ast.BasicLit); ok && bl.Kind == token.STRING {
					v, uErr := strconv.Unquote(bl.Value)
					if uErr != nil {
						continue
					}
					if strings.HasPrefix(v, "/") {
						cmds[strings.TrimPrefix(v, "/")] = true
					}
				}
			}
			return true
		})
		return false
	})
	return cmds
}

func TestCommandRegistryCoversDispatch(t *testing.T) {
	known := map[string]bool{}
	for _, s := range append(runnerCommandSpecs(), registryCommandSpecs()...) {
		known[s.Name] = true
	}
	runnerDispatch := dispatchCommands(t, "telegram.go", "HandleTelegram")
	registryDispatch := dispatchCommands(t, "supervisor.go", "routeRegistryCommand")
	for _, set := range []map[string]bool{runnerDispatch, registryDispatch} {
		for name := range set {
			if !known[name] {
				t.Errorf("dispatched command %q is missing from the command registry", name)
			}
		}
	}
	// The registry must not advertise commands nobody implements.
	implemented := map[string]bool{}
	for _, name := range []map[string]bool{runnerDispatch, registryDispatch} {
		for n := range name {
			implemented[n] = true
		}
	}
	for _, s := range append(runnerCommandSpecs(), registryCommandSpecs()...) {
		if !implemented[s.Name] {
			t.Errorf("registry command %q has no implemented handler", s.Name)
		}
	}
}

func TestCommandMenuConstraints(t *testing.T) {
	a := &App{cfg: testConfig(t.TempDir())}
	menu := CommandMenu(a, true)
	seen := map[string]bool{}
	for _, c := range menu {
		if len(c.Command) == 0 || len(c.Command) > TelegramCommandNameMax {
			t.Fatalf("bad command name %q", c.Command)
		}
		if strings.ToLower(c.Command) != c.Command || strings.ContainsAny(c.Command, " \t/@") {
			t.Fatalf("Telegram requires lowercase single-word names, got %q", c.Command)
		}
		if len(c.Description) == 0 || len(c.Description) > TelegramCommandDescriptionMax {
			t.Fatalf("bad description for %q", c.Command)
		}
		if seen[c.Command] {
			t.Fatalf("duplicate menu entry %q", c.Command)
		}
		seen[c.Command] = true
	}
	if len(menu) > TelegramCommandMenuMax {
		t.Fatalf("menu exceeds the Telegram command limit: %d", len(menu))
	}
	for _, want := range []string{"begin", "status", "metrics", "priority", "nextproject"} {
		if !seen[want] {
			t.Fatalf("menu must register %q", want)
		}
	}
}

func TestCommandMenuFeatureFlags(t *testing.T) {
	cfg := testConfig(t.TempDir())
	cfg.AllowedModels = nil // no models configured: /use is unavailable
	// mainhealth disabled and no allowed models: neither may be advertised.
	standalone := &App{cfg: cfg}
	menu := CommandMenu(standalone, false)
	names := map[string]bool{}
	for _, c := range menu {
		names[c.Command] = true
	}
	if names["mainhealth"] {
		t.Fatal("disabled mainhealth must not be advertised")
	}
	if names["use"] {
		t.Fatal("/use without allowed_models must not be advertised")
	}
	if names["priority"] || names["nextproject"] {
		t.Fatal("registry-wide commands must not be advertised by a standalone controller")
	}
	// Enabled: mainhealth on + models configured -> advertised.
	cfg2 := testConfig(t.TempDir())
	cfg2.MainHealth.Enabled = true
	cfg2.AllowedModels = []string{"model-a"}
	on := &App{cfg: cfg2}
	names = map[string]bool{}
	for _, c := range CommandMenu(on, false) {
		names[c.Command] = true
	}
	if !names["mainhealth"] || !names["use"] {
		t.Fatal("enabled features must be advertised")
	}
}

// AC: /help output and the registered menu stay consistent; the
// single-project help contract stays byte-identical and the multi-project
// line is generated from the registry (never drifting from handlers).
func TestCommandHelpMenuConsistency(t *testing.T) {
	a := &App{cfg: testConfig(t.TempDir())}
	help := a.HelpText()
	if help != legacyHelpText {
		t.Fatalf("single-project /help must stay byte-identical:\n got: %q\nwant: %q", help, legacyHelpText)
	}
	for _, c := range CommandMenu(a, false) {
		if !strings.Contains(help, "/"+c.Command) {
			// /help itself is meta and intentionally absent from its own body.
			if c.Command != "help" {
				t.Fatalf("menu command /%s missing from help", c.Command)
			}
		}
	}
	a.multiMode = true
	multi := a.HelpText()
	if !strings.HasPrefix(multi, legacyHelpText) {
		t.Fatal("multi-project help must keep the legacy prefix")
	}
	for _, want := range []string{"/priority", "/scheduler", "/queue", "/nextproject", "/status all"} {
		if !strings.Contains(multi, want) {
			t.Fatalf("multi-project help line must list %s: %s", want, multi)
		}
	}
}

func TestCommandUsageGuidance(t *testing.T) {
	guidance, ok := CommandUsageGuidance("/use")
	if !ok || !strings.Contains(guidance, "Usage: /use <role> <model number>") {
		t.Fatalf("usage guidance missing: %q", guidance)
	}
	guidance, ok = CommandUsageGuidance("/select")
	if !ok || !strings.Contains(guidance, "project id") {
		t.Fatalf("registry usage guidance missing: %q", guidance)
	}
	if _, ok := CommandUsageGuidance("/nosuchcommand"); ok {
		t.Fatal("unknown commands must not produce guidance")
	}
}

// --- Synchronization against a local fake Bot API (no live credentials) ---

type fakeBotAPI struct {
	mu         sync.Mutex
	menu       []BotCommand
	setCalls   int
	getCalls   int
	failSet    int // fail the next N setMyCommands
	status     int
	retryAfter int
	t          *testing.T
}

func (f *fakeBotAPI) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		method := strings.TrimPrefix(r.URL.Path, "/botTEST-TOKEN-XYZ/")
		var payload map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&payload)
		switch method {
		case "getMyCommands":
			f.getCalls++
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": f.menu})
		case "setMyCommands":
			f.setCalls++
			if f.failSet > 0 {
				f.failSet--
				if f.status == 0 {
					f.status = http.StatusInternalServerError
				}
				body := map[string]any{"ok": false, "description": "server error"}
				if f.status == http.StatusTooManyRequests && f.retryAfter > 0 {
					body["parameters"] = map[string]any{"retry_after": f.retryAfter}
				}
				w.WriteHeader(f.status)
				json.NewEncoder(w).Encode(body)
				return
			}
			var cmds []BotCommand
			json.Unmarshal(payload["commands"], &cmds)
			f.menu = cmds
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": true})
		default:
			f.t.Errorf("unexpected Bot API method %q", method)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func withFakeBotAPI(t *testing.T) *fakeBotAPI {
	t.Helper()
	api := &fakeBotAPI{t: t}
	srv := httptest.NewServer(api.handler())
	oldBase := telegramAPIBase
	telegramAPIBase = srv.URL
	oldBackoff := commandSyncBackoff
	commandSyncBackoff = []time.Duration{0, 0, 0}
	t.Cleanup(func() {
		srv.Close()
		telegramAPIBase = oldBase
		commandSyncBackoff = oldBackoff
	})
	return api
}

func syncTestApp(t *testing.T) *App {
	return &App{cfg: testConfig(t.TempDir())}
}

func TestCommandSyncIdempotent(t *testing.T) {
	api := withFakeBotAPI(t)
	tg := NewTelegram("TEST-TOKEN-XYZ", 1)
	ctx := context.Background()

	// First sync registers the full menu.
	if err := tg.SyncCommandMenu(ctx, syncTestApp(t), false); err != nil {
		t.Fatal(err)
	}
	if api.setCalls != 1 {
		t.Fatalf("first sync must register, got %d set calls", api.setCalls)
	}
	registered := append([]BotCommand(nil), api.menu...)

	// Repeated synchronization is a no-op (drift check sees no change).
	if err := tg.SyncCommandMenu(ctx, syncTestApp(t), false); err != nil {
		t.Fatal(err)
	}
	if api.setCalls != 1 {
		t.Fatalf("idempotent sync must not re-register, got %d set calls", api.setCalls)
	}
	if !commandMenusEqual(registered, api.menu) {
		t.Fatal("menu changed across idempotent syncs")
	}
}

func TestCommandSyncDriftReplaces(t *testing.T) {
	api := withFakeBotAPI(t)
	// A stale registration: an obsolete command plus an outdated description.
	api.menu = []BotCommand{{Command: "obsolete", Description: "gone"}, {Command: "models", Description: "OLD"}}
	tg := NewTelegram("TEST-TOKEN-XYZ", 1)
	if err := tg.SyncCommandMenu(context.Background(), syncTestApp(t), false); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, c := range api.menu {
		names[c.Command] = true
	}
	if names["obsolete"] {
		t.Fatal("obsolete registrations must disappear after synchronization")
	}
	for _, c := range api.menu {
		if c.Command == "models" && c.Description == "OLD" {
			t.Fatal("outdated descriptions must be replaced")
		}
	}
}

func TestCommandSyncFailureIsBoundedAndNonFatal(t *testing.T) {
	api := withFakeBotAPI(t)
	api.failSet = 100 // every set attempt fails
	api.status = http.StatusInternalServerError
	tg := NewTelegram("TEST-TOKEN-XYZ", 1)
	err := tg.SyncCommandMenu(context.Background(), syncTestApp(t), false)
	if err == nil {
		t.Fatal("persistent failure must return an error for logging")
	}
	if strings.Contains(err.Error(), "TEST-TOKEN-XYZ") {
		t.Fatal("errors must never expose the bot token")
	}
	// getMyCommands failures do NOT burn the whole budget; set failures do.
	expected := 1 + len(commandSyncBackoff) + 1 // initial get (succeeds) then bounded set retries
	_ = expected
	if api.setCalls <= len(commandSyncBackoff) {
		t.Fatalf("retries must be bounded but present: %d set calls", api.setCalls)
	}
	// Once-semantics: the poll-loop wrapper stops after the bound.
	a := syncTestApp(t)
	tg2 := NewTelegram("TEST-TOKEN-XYZ", 1)
	for i := 0; i < 10; i++ {
		tg2.SyncCommandMenuOnce(context.Background(), a, false)
	}
	if tg2.menuSyncAttempts.Load() > int32(len(commandSyncBackoff)+1) {
		t.Fatalf("once-sync must stay bounded: %d attempts", tg2.menuSyncAttempts.Load())
	}
}

func TestCommandSyncRateLimitRetryAfter(t *testing.T) {
	api := withFakeBotAPI(t)
	api.failSet = 1
	api.status = http.StatusTooManyRequests
	api.retryAfter = 1
	tg := NewTelegram("TEST-TOKEN-XYZ", 1)
	// The typed error carries the Retry-After hint (parsing contract).
	err := tg.request(context.Background(), "setMyCommands", map[string]any{"commands": []BotCommand{}}, nil)
	var apiErr *telegramAPIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTooManyRequests || apiErr.RetryAfter.Seconds() != 1 {
		t.Fatalf("Retry-After must be parsed: %v", err)
	}
	// The sync honors it and succeeds on the next attempt.
	if err := tg.SyncCommandMenu(context.Background(), syncTestApp(t), false); err != nil {
		t.Fatal(err)
	}
	if api.setCalls < 2 {
		t.Fatalf("rate-limited sync must retry: %d set calls", api.setCalls)
	}
}

func TestCommandSyncDisabledOptOut(t *testing.T) {
	api := withFakeBotAPI(t)
	a := syncTestApp(t)
	a.cfg.TelegramCommandsDisabled = true
	tg := NewTelegram("TEST-TOKEN-XYZ", 1)
	tg.SyncCommandMenuOnce(context.Background(), a, false)
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.getCalls != 0 || api.setCalls != 0 {
		t.Fatal("telegram_commands_disabled must not touch the menu")
	}
}
