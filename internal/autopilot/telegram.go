package autopilot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type Telegram struct {
	token  string
	chatID int64
	client *http.Client
}

func NewTelegram(token string, chatID int64) *Telegram {
	return &Telegram{token: token, chatID: chatID, client: &http.Client{
		Timeout:       50 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (t *Telegram) Redact(s string) string { return strings.ReplaceAll(s, t.token, "[token hidden]") }

// telegramAPIBase is the default Telegram Bot API root. It is a package-level
// seam (like telegramSend) so tests can point Poll at a local fake API.
var telegramAPIBase = "https://api.telegram.org"

func (t *Telegram) request(ctx context.Context, method string, payload any, dest any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := telegramAPIBase + "/bot" + t.token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("telegram request: %s", t.Redact(err.Error()))
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("telegram transport: %s", t.Redact(err.Error()))
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram HTTP %d: %s", response.StatusCode, truncate(string(body), 500))
	}
	var envelope struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return err
	}
	if !envelope.OK {
		return fmt.Errorf("telegram error: %s", envelope.Description)
	}
	if dest != nil {
		return json.Unmarshal(envelope.Result, dest)
	}
	return nil
}

// telegramSend is the single send seam for every outgoing Telegram message
// (runner notifications and Supervisor registry notifications alike).
// Production calls Telegram.Send; tests swap in a capture sink. It is stored
// in an atomic.Value and read through sendTelegram: notify() delivers from a
// goroutine, and a goroutine spawned by one test may still be reading the
// seam when the next test swaps (or restores) it, so the seam must be atomic.
var telegramSend atomic.Value // func(*Telegram, context.Context, string) error

// pendingNotifies counts notification deliveries from spawn to completion
// (App.notify and Supervisor.notify each spawn a goroutine). Test boundaries
// drain it so a delivery started by one test never lands in the send seam a
// later test swapped in (observed flake under CI load: a late supervisor
// notification shifted a capture sink's message indices).
var pendingNotifies atomic.Int64

func init() {
	telegramSend.Store(func(t *Telegram, ctx context.Context, message string) error {
		return t.Send(ctx, message)
	})
	initKeyboardSeam()
}

// sendTelegram invokes the current send implementation (atomic read).
func sendTelegram(t *Telegram, ctx context.Context, message string) error {
	fn, _ := telegramSend.Load().(func(*Telegram, context.Context, string) error)
	if fn == nil {
		return t.Send(ctx, message)
	}
	return fn(t, ctx, message)
}

// swapTelegramSend atomically replaces the current send implementation and
// returns the previous one (test teardown restores it).
func swapTelegramSend(fn func(*Telegram, context.Context, string) error) func(*Telegram, context.Context, string) error {
	prev, _ := telegramSend.Load().(func(*Telegram, context.Context, string) error)
	telegramSend.Store(fn)
	return prev
}

// InlineButton is one cell of a Telegram inline keyboard (reply_markup).
type InlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

// telegramSendKeyboard mirrors telegramSend for messages that carry an inline
// keyboard (the ALREADY_DONE decision, issue #104 follow-up): production calls
// Telegram.SendKeyboard, tests swap in a capture sink so no HTTP is attempted.
var telegramSendKeyboard atomic.Value // func(*Telegram, context.Context, string, [][]InlineButton) error

func initKeyboardSeam() {
	telegramSendKeyboard.Store(func(t *Telegram, ctx context.Context, message string, rows [][]InlineButton) error {
		return t.SendKeyboard(ctx, message, rows)
	})
}

func sendTelegramKeyboard(t *Telegram, ctx context.Context, message string, rows [][]InlineButton) error {
	fn, _ := telegramSendKeyboard.Load().(func(*Telegram, context.Context, string, [][]InlineButton) error)
	if fn == nil {
		return t.SendKeyboard(ctx, message, rows)
	}
	return fn(t, ctx, message, rows)
}

func swapTelegramSendKeyboard(fn func(*Telegram, context.Context, string, [][]InlineButton) error) func(*Telegram, context.Context, string, [][]InlineButton) error {
	prev, _ := telegramSendKeyboard.Load().(func(*Telegram, context.Context, string, [][]InlineButton) error)
	telegramSendKeyboard.Store(fn)
	return prev
}

func (t *Telegram) Send(ctx context.Context, message string) error {
	for len(message) > 0 {
		chunk := message
		if len(chunk) > 3500 {
			chunk = chunk[:3500]
			for !utf8.ValidString(chunk) && len(chunk) > 0 {
				chunk = chunk[:len(chunk)-1]
			}
		}
		if err := t.request(ctx, "sendMessage", map[string]any{"chat_id": t.chatID, "text": chunk, "disable_web_page_preview": true}, nil); err != nil {
			return err
		}
		message = message[len(chunk):]
	}
	return nil
}

// SendKeyboard sends a message with an inline keyboard (rows of buttons).
// Long messages are chunked like Send; the keyboard attaches to the FINAL
// chunk so the buttons always accompany the tail of the text.
func (t *Telegram) SendKeyboard(ctx context.Context, message string, rows [][]InlineButton) error {
	if strings.TrimSpace(message) == "" && rows != nil {
		message = "Choose an option:"
	}
	for {
		chunk := message
		last := false
		if len(chunk) > 3500 {
			chunk = chunk[:3500]
			for !utf8.ValidString(chunk) && len(chunk) > 0 {
				chunk = chunk[:len(chunk)-1]
			}
		} else {
			last = true
		}
		payload := map[string]any{"chat_id": t.chatID, "text": chunk, "disable_web_page_preview": true}
		if last && rows != nil {
			payload["reply_markup"] = map[string]any{"inline_keyboard": rows}
		}
		if err := t.request(ctx, "sendMessage", payload, nil); err != nil {
			return err
		}
		message = message[len(chunk):]
		if last {
			return nil
		}
	}
}

// AnswerCallback clears the loading spinner on a pressed inline button.
// Telegram requires an answer for every callback query; failing to send one
// leaves the client spinning, so callers fire it even on refusal paths.
func (t *Telegram) AnswerCallback(ctx context.Context, callbackQueryID string) error {
	return t.request(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": callbackQueryID}, nil)
}

type telegramUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  struct {
		From struct {
			UserID int64 `json:"id"`
			IsBot  bool  `json:"is_bot"`
		} `json:"from"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		Text string `json:"text"`
	} `json:"message"`
	// CallbackQuery is set when the user presses an inline-keyboard button
	// (the ALREADY_DONE decision). Data is the button's callback_data, at
	// most 64 bytes: the App embeds "<action>" or "<project id>|<action>".
	CallbackQuery struct {
		ID   string `json:"id"`
		From struct {
			UserID int64 `json:"id"`
			IsBot  bool  `json:"is_bot"`
		} `json:"from"`
		Data string `json:"data"`
	} `json:"callback_query"`
}

func (t *Telegram) Poll(ctx context.Context, app *App) {
	for ctx.Err() == nil {
		// Coordination (issue #24 AC-1): only the lease holder may call
		// getUpdates for this bot token. A non-holder — or a store that is
		// unreachable (fail closed) — waits locally with bounded cadence and
		// NEVER polls: two pollers on one token would consume each other's
		// updates and double-process them.
		if !app.pollLeaseOK(ctx) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(app.coordWaitInterval()):
			}
			continue
		}
		offset := app.snapshot().TelegramOffset
		pollCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		var updates []telegramUpdate
		err := t.request(pollCtx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 30, "allowed_updates": []string{"message", "callback_query"},
		}, &updates)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("Telegram polling: %s", t.Redact(err.Error()))
			_ = wait(ctx, 5*time.Second)
			continue
		}
		for _, u := range updates {
			if u.UpdateID < offset {
				continue
			}
			// Consume even unauthorized messages, but NEVER execute or reply to them.
			if u.Message.Chat.ID == t.chatID && !u.Message.From.IsBot && strings.TrimSpace(u.Message.Text) != "" {
				app.HandleTelegram(ctx, u.Message.From.UserID, u.Message.Text)
			}
			// Inline-keyboard callbacks (ALREADY_DONE decision buttons): dispatch
			// like a command, then answer the callback so the client's loading
			// spinner clears even when the handler refused (access denied,
			// stale button).
			if u.CallbackQuery.ID != "" && u.CallbackQuery.From.UserID != 0 {
				app.HandleTelegramCallback(ctx, u.CallbackQuery.From.UserID, u.CallbackQuery.Data)
				acCtx, acCancel := context.WithTimeout(ctx, 10*time.Second)
				_ = t.AnswerCallback(acCtx, u.CallbackQuery.ID)
				acCancel()
			}
			if err := app.update(func(s *State) { s.TelegramOffset = u.UpdateID + 1 }); err != nil {
				log.Printf("Unable to persist Telegram offset: %v", err)
				break
			}
			offset = u.UpdateID + 1
		}
	}
}

func (t *Telegram) DiscoverChatIDs(ctx context.Context) ([]int64, error) {
	var updates []telegramUpdate
	if err := t.request(ctx, "getUpdates", map[string]any{"timeout": 0, "allowed_updates": []string{"message"}}, &updates); err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, u := range updates {
		id := u.Message.Chat.ID
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func (a *App) HandleTelegram(ctx context.Context, userID int64, incoming string) {
	text := strings.TrimSpace(incoming)
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return
	}

	// Check if user is authorized
	if a.cfg.AuthorizedUserID > 0 && userID != a.cfg.AuthorizedUserID {
		_ = sendTelegram(a.telegram, ctx, "Access denied. Only authorized users can control this bot.")
		return
	}

	cmd := strings.SplitN(parts[0], "@", 2)[0]
	rest := strings.TrimSpace(strings.TrimPrefix(text, parts[0]))

	// Multi-project fail-close (issue #22): registry-level commands belong to
	// the Supervisor, not to one runner. A runner reached directly with them
	// (a future call path, or a test harness) refuses instead of guessing a
	// scope; the normal Supervisor route intercepts them before delegation.
	// Issue #23 adds the runtime registry ops (/add, /stop, /start <id>,
	// /remove, /inspect) to the same gate. Note: a bare /start is NOT gated
	// here — on a single-runner registry it is the legacy /begin alias
	// (beginAllowed); /start <id> is handled registry-level by the Supervisor.
	if a.multiMode && (cmd == "/projects" || cmd == "/select" ||
		cmd == "/add" || cmd == "/stop" || cmd == "/remove" || cmd == "/inspect" ||
		(cmd == "/start" && rest != "") ||
		(cmd == "/status" && rest == "all") ||
		(cmd == "/pause" && rest == "all") ||
		(cmd == "/resume" && rest == "all")) {
		a.notify("This command is registry-wide; run it from the supervisor — send it without a trailing project id.")
		return
	}

	reply := func(s string) { a.notify(s) }
	switch cmd {
	case "/begin", "/start":
		if len(parts) < 2 {
			reply("Usage: /begin <repo> [milestone]")
			return
		}
		repo := parts[1]
		milestone := ""
		if len(parts) >= 3 {
			milestone = parts[2]
		}
		if err := a.startManualIssue(ctx, repo, milestone); err != nil {
			reply(err.Error())
			return
		}
		reply(fmt.Sprintf("Starting manual work on repo=%s, milestone=%s. The next issue(s) with label=%q will be processed.", repo, milestone, a.cfg.Label))
	case "/help":
		help := "Commands:\n/begin <repo> [milestone]: start manual work on specific repo/milestone\n/status: current issue\n/mainhealth: post-merge CI watchdog status (issue #75); /mainhealth resume overrides an incident (recorded)\n/models: available models\n/use <investigate|plan|verify|implement|review|chat|triage> <number>: change model\n/chat: pause and enter read-only diagnostic chat (subsequent text is a question)\n/ask <question>: one read-only answer\n/exit: exit chat mode\n/fix <prompt>: send recovery instruction and retry blocked issue\n/retry: retry blocked phase\n/close: close the current issue with an investigation comment (only after an investigation reports the work is ALREADY DONE)\n/reinvestigate [model number]: investigate an already-done issue again (bare: same model; <number>: a different model)\n/pause, /resume: pause/resume between stages\n/skip: skip current blocked issue\n/usage, /budget, /providers: usage, cloud budget and inference health reports (issue #114)\n/metrics [issue number|all]: read-only complexity/risk outcome metrics per issue (issue #127)\n/cloud on|off: allow/deny cloud inference for this project (privacy override; never widens configured scope)"
		if a.multiMode {
			help += "\nMulti-project: append the project id as the last word (e.g. /pause alpha). Registry commands: /projects, /status all, /select <id>, /pause all, /resume all, /add <alias> <owner/repo>, /stop <id>, /start <id>, /remove <id> [purge], /inspect <id>."
		}
		reply(help)
	case "/status":
		reply(a.Status())
	case "/mainhealth":
		if !a.mainHealthEnabled() {
			reply("Main-health watchdog is disabled for this project (main_health.enabled). Configure it in config.yaml; a green PR alone is not proof that main is healthy.")
			return
		}
		switch strings.ToLower(strings.TrimSpace(rest)) {
		case "":
			reply(a.mainHealthStatusLine())
		case "resume":
			if err := a.mainHealthOperatorResume(); err != nil {
				reply(err.Error())
				return
			}
		default:
			reply("Usage: /mainhealth (status) or /mainhealth resume (operator override; recorded as intervention)")
		}
	case "/models":
		lines := []string{"Available models (use /use implement 2 or /use chat 3):"}
		for i, model := range a.cfg.AllowedModels {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, model))
		}
		reply(strings.Join(lines, "\n"))
	case "/use":
		if len(parts) < 3 {
			reply("Usage: /use <investigate|plan|implement|review|chat> <model number>")
			return
		}
		role := parts[1]
		if role != "investigate" && role != "plan" && role != "verify" && role != "implement" && role != "review" && role != "chat" && role != "triage" {
			reply("Unknown model role. Use investigate, plan, verify, implement, review, chat or triage. Non-LLM stages do not select a model.")
			return
		}
		index, err := strconv.Atoi(parts[2])
		if err != nil || index < 1 || index > len(a.cfg.AllowedModels) {
			reply("Invalid model number. Use /models.")
			return
		}
		model := a.cfg.AllowedModels[index-1]
		if err := a.update(func(s *State) { s.RoleModels[role] = model }); err != nil {
			reply(err.Error())
			return
		}
		reply(fmt.Sprintf("Model for %s set to %s. Applies to the next Pi session.", role, model))
	case "/pause":
		_ = a.update(func(s *State) { s.Paused = true })
		reply("Paused between stages. If Pi is currently running, it can finish its current stage.")
	case "/resume":
		_ = a.update(func(s *State) { s.Paused, s.ChatMode = false, false })
		reply("Resumed. A blocked phase still needs /retry or /fix.")
	case "/chat":
		_ = a.update(func(s *State) { s.Paused, s.ChatMode = true, true })
		reply("Diagnostic chat enabled. Once the current Pi stage has finished, send plain text to discuss the failure with your chosen chat model. Use /use chat <number>, /fix <prompt>, or /exit.")
	case "/exit":
		_ = a.update(func(s *State) { s.ChatMode = false })
		reply("Exited diagnostic chat. Use /resume to restart the workflow, or /fix if blocked.")
	case "/ask":
		if rest == "" {
			reply("Usage: /ask <question>")
			return
		}
		a.ask(ctx, rest)
	case "/retry":
		s := a.snapshot()
		if s.Phase != "blocked" {
			reply("No blocked stage to retry.")
			return
		}
		if err := a.update(func(s *State) {
			reblocked := s.BlockedPhase
			s.Phase = reblocked
			s.BlockedPhase = ""
			s.Attempts[reblocked] = 0
			s.OOMCount = 0
			s.Paused = false
			s.ChatMode = false
		}); err != nil {
			reply(err.Error())
			return
		}
		if s.PendingClose {
			reply("Retrying the blocked phase (same model). For an already-done issue you can also send /close (close with an investigation comment) or /reinvestigate [model number] (a different model).")
			return
		}
		reply("Retrying the blocked phase. If it needs a model, a fresh Pi session will be launched; deterministic gates remain enforced.")
	case "/fix":
		if rest == "" {
			reply("Usage: /fix <your recovery instruction>")
			return
		}
		s := a.snapshot()
		if s.Phase != "blocked" {
			reply("Recovery prompts can be applied after the workflow is blocked. Use /pause and /chat to discuss while running.")
			return
		}
		switch s.BlockedPhase {
		case "repository_setup", "local_verify", "publish", "ci", "merge", "report":
			reply("This stage runs without an LLM. A prompt cannot override Git, tests, CI, merge authority or protection gates. Use /chat for diagnosis, correct the underlying issue or YAML, then /retry. For a code fix, return to implementation only through a verified workflow rework transition.")
			return
		}
		if err := a.update(func(s *State) {
			reblocked := s.BlockedPhase
			s.RecoveryPrompt = truncate(rest, 3800)
			s.Phase = reblocked
			s.BlockedPhase = ""
			s.Attempts[reblocked] = 0
			s.OOMCount = 0
			s.Paused, s.ChatMode = false, false
		}); err != nil {
			reply(err.Error())
			return
		}
		reply("Recovery instruction accepted. Restarting stage using the chosen model and existing files.")
	case "/skip":
		s := a.snapshot()
		if s.Phase != "blocked" || s.Issue.Number == 0 {
			reply("For safety, /skip is only available on a blocked issue.")
			return
		}
		if a.stageRunning.Load() {
			reply("Wait for the diagnostic chat to finish before skipping.")
			return
		}
		if err := a.skipIssue(s.Issue.Number); err != nil {
			reply(err.Error())
			return
		}
		// Coordination (issue #24): the skipped issue's lease must not outlive
		// its state reset; the next eligible issue re-acquires via the gate.
		a.releaseIssueLease(s.Repo, s.Issue.Number)
		if err := a.update(func(s *State) {
			roleModels, offset := s.RoleModels, s.TelegramOffset
			// Like complete(), the triage baseline outlives the skipped issue.
			triagedRepo, triagedSeen, triagedOrder := s.TriagedRepo, s.TriagedSeen, s.TriagedOrder
			*s = DefaultState(a.cfg)
			s.RoleModels, s.TelegramOffset = roleModels, offset
			s.TriagedRepo, s.TriagedSeen, s.TriagedOrder = triagedRepo, triagedSeen, triagedOrder
		}); err != nil {
			reply(err.Error())
			return
		}
		reply(fmt.Sprintf("Issue #%d skipped. Changes remain saved in the local checkout and logs.", s.Issue.Number))
	case "/close":
		a.performCloseDecision(ctx, reply)
	case "/reinvestigate":
		model := ""
		if rest != "" {
			index, err := strconv.Atoi(rest)
			if err != nil || index < 1 || index > len(a.cfg.AllowedModels) {
				reply("Invalid model number. Bare /reinvestigate re-runs the investigation with the SAME model; /reinvestigate <number> picks a DIFFERENT one (see /models).")
				return
			}
			model = a.cfg.AllowedModels[index-1]
		}
		a.performReinvestigateDecision(ctx, model, reply)
	case "/reset":
		if err := a.resetManualConfig(); err != nil {
			reply(err.Error())
			return
		}
		reply(fmt.Sprintf("Manual config cleared. The app will resume auto-discover mode and look for issues with label=%q.", a.cfg.Label))
	case "/usage":
		// Usage/budget/health reports (issue #114): identities, tokens and
		// money only — payloads never contain credentials or source code.
		reply(a.USAGEReport())
	case "/metrics":
		// Complexity outcome metrics (issue #127): read-only inspection
		// under the same Telegram authorization as every other command.
		// /metrics = current issue, /metrics <n> = one issue, /metrics all =
		// every issue with durable records. Ratings/models/counts only.
		issue := a.snapshot().Issue.Number
		switch strings.TrimSpace(rest) {
		case "":
			if issue == 0 {
				reply("No issue is in flight. Use /metrics <issue number> or /metrics all.")
				return
			}
		case "all":
		default:
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			if err != nil || n <= 0 {
				reply("Usage: /metrics [issue number | all]")
				return
			}
			issue = n
		}
		st := a.snapshot()
		issues := []int{issue}
		if strings.TrimSpace(rest) == "all" {
			issues = ListMetricIssues(a.cfg)
			if len(issues) == 0 {
				reply("No issue records found yet.")
				return
			}
		}
		var out strings.Builder
		for _, n := range issues {
			m, err := BuildIssueMetrics(a.cfg, st, n)
			if err != nil {
				reply(fmt.Sprintf("metrics unavailable for #%d: %v", n, err))
				return
			}
			out.WriteString(FormatIssueMetrics(m) + "\n\n")
		}
		reply(strings.TrimRight(out.String(), "\n"))
	case "/budget":
		reply(FormatBudgetReport(BuildBudgetReport(a.cfg)))
	case "/providers":
		reply(FormatHealthReport(BuildHealthReport(a.breakers)))
	case "/cloud":
		a.handleCloudCommand(rest, reply)
	default:
		if strings.HasPrefix(cmd, "/") {
			reply("Unknown command. Use /help.")
			return
		}
		if a.snapshot().ChatMode {
			a.ask(ctx, text)
			return
		}
		reply("Use /chat to ask diagnostic questions, or /fix <prompt> to recover a blocked issue.")
	}
}

func (a *App) ask(ctx context.Context, question string) {
	s := a.snapshot()
	if a.stageRunning.Load() {
		a.notify("The current Pi session is still running. Please wait for it to finish before starting a diagnostic chat.")
		return
	}
	if !s.Paused && s.Phase != "blocked" {
		a.notify("Pause the workflow first (/pause or /chat) to avoid two local models competing for memory.")
		return
	}
	if s.Issue.Number == 0 {
		a.notify("No active issue to discuss.")
		return
	}
	if len(question) > 3000 {
		a.notify("Question too long (max 3000 characters).")
		return
	}
	if !a.chatMu.TryLock() {
		a.notify("Still working on the previous question. Please wait.")
		return
	}
	a.notify("Thinking with " + a.chatModel(s) + " ...")
	go func() {
		defer a.chatMu.Unlock()
		chatCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
		s.RoleModels["chat"] = a.chatModel(s)
		summary := a.readArtifact(s.Issue.Number, "plan.md")
		history := strings.Join(s.ChatHistory, "\n")
		prompt := "You are a READ-ONLY recovery assistant for a software engineering task. Do not edit or execute code. You may read files in the checkout to give accurate answers. Discuss diagnosis and suggest a concise recovery prompt for /fix if useful. Issue: " + s.Issue.URL + "\nPhase: " + s.Phase + "\nLast error: " + s.LastError + "\nPlan: " + truncate(summary, 6000) + "\nPrevious diagnostic chat:\n" + truncate(history, 6000) + "\nUser: " + question
		answer, err := a.runStage(chatCtx, s, "chat", prompt, true)
		if err != nil {
			a.notify("Diagnostic chat failed: " + truncate(err.Error(), 600))
			return
		}
		_ = a.update(func(st *State) {
			st.ChatHistory = append(st.ChatHistory, "User: "+question, "Assistant: "+truncate(answer, 1500))
			if len(st.ChatHistory) > 10 {
				st.ChatHistory = st.ChatHistory[len(st.ChatHistory)-10:]
			}
		})
		a.notify("💬 " + truncate(answer, 3400))
	}()
}

// reinvestigatePrompt is appended (via RecoveryPrompt) to the fresh
// investigate session after /reinvestigate: it must find concrete remaining
// work or report ALREADY_DONE again — it may not invent missing work.
const reinvestigatePrompt = "A previous investigation of this issue concluded it is already complete (STATUS: ALREADY_DONE). The operator asked you to investigate again and find what may be missing. Read the previous report at the context.md artifact and the raw evidence files, then re-verify EVERY acceptance criterion against the current base branch and repository source: look for unimplemented parts, absent or failing tests, partial implementations, and work that only appears complete. Report STATUS: READY with the remaining concrete work when something is genuinely missing; STATUS: ALREADY_DONE again when the work is truly complete; STATUS: BLOCKED only when acceptance criteria cannot be derived from the evidence."

// performCloseDecision executes the /close action for a parked ALREADY_DONE
// decision (issue #104 follow-up): reachable from the /close command AND the
// inline "Close issue" button alike, so both surface identical behavior and
// replies. A stale decision (PendingClose set but the issue zeroed by a
// /reset that raced the stage) is cleared, never acted on.
func (a *App) performCloseDecision(ctx context.Context, reply func(string)) {
	s := a.snapshot()
	if s.PendingClose && s.Issue.Number == 0 {
		_ = a.update(func(st *State) { st.PendingClose = false })
		reply("The pending close decision is stale (the state was reset after the report was written). Send /begin <issue> or /skip to pick an issue; the next investigation report offers the decision again.")
		return
	}
	if s.Phase != "blocked" || s.BlockedPhase != "investigate" || !s.PendingClose || s.Issue.Number == 0 {
		reply("Nothing to close: /close is only available after an investigation reports the issue's work is ALREADY DONE and the decision is pending.")
		return
	}
	if a.stageRunning.Load() {
		reply("Wait for the running Pi session to finish before closing.")
		return
	}
	if err := a.closeCompletedIssue(ctx, s); err != nil {
		reply(err.Error())
	}
}

// performReinvestigateDecision executes the /reinvestigate action (bare: same
// model; model != "": one-shot override for a different model). Shared by the
// /reinvestigate command and the inline "Re-investigate" buttons.
func (a *App) performReinvestigateDecision(ctx context.Context, model string, reply func(string)) {
	s := a.snapshot()
	if s.PendingClose && s.Issue.Number == 0 {
		_ = a.update(func(st *State) { st.PendingClose = false })
		reply("The pending close decision is stale (the state was reset after the report was written). Send /begin <issue> or /skip to pick an issue; the next investigation report offers the decision again.")
		return
	}
	if s.Phase != "blocked" || s.BlockedPhase != "investigate" || !s.PendingClose || s.Issue.Number == 0 {
		reply("Nothing to re-investigate: /reinvestigate is only available after an investigation reports the issue's work is ALREADY DONE and the decision is pending. Use /retry for a plain retry.")
		return
	}
	if a.stageRunning.Load() {
		reply("Wait for the running Pi session to finish before re-investigating.")
		return
	}
	if err := a.update(func(st *State) {
		if model != "" {
			// One-shot override: consumed by the next investigate session.
			st.RoleModels["investigate"] = model
		}
		st.Phase, st.BlockedPhase = "investigate", ""
		st.PendingClose = false
		st.Attempts["investigate"] = 0
		st.OOMCount = 0
		st.Paused, st.ChatMode = false, false
		st.LastError = ""
		st.RecoveryPrompt = reinvestigatePrompt
	}); err != nil {
		reply(err.Error())
		return
	}
	if model != "" {
		reply(fmt.Sprintf("Re-investigating issue #%d with %s (one-shot). The new session must find concrete remaining work or report ALREADY_DONE again.", s.Issue.Number, model))
	} else {
		reply(fmt.Sprintf("Re-investigating issue #%d with the same model. The new session must find concrete remaining work or report ALREADY_DONE again.", s.Issue.Number))
	}
}

// callbackData encodes one decision button's callback payload (Telegram caps
// callback_data at 64 bytes). Multi-project runners embed their project id so
// the Supervisor can route the callback back to this runner without relying on
// free text; legacy single-project runners emit the bare action.
func (a *App) callbackData(action string) string {
	if a.multiMode && a.ctx.ID != "" {
		return a.ctx.ID + "|" + action
	}
	return action
}

// HandleTelegramCallback dispatches one inline-keyboard callback (the
// ALREADY_DONE decision buttons). In multi-project mode the Supervisor strips
// the "<project id>|" prefix before delegating, so the App always sees the
// bare action. The authorization check mirrors HandleTelegram: a callback from
// an unauthorized user is answered (the poll answers it) but never executed.
func (a *App) HandleTelegramCallback(ctx context.Context, userID int64, data string) {
	if a.cfg.AuthorizedUserID > 0 && userID != a.cfg.AuthorizedUserID {
		a.notify("Access denied. Only authorized users can control this bot.")
		return
	}
	reply := func(s string) { a.notify(s) }
	switch {
	case data == "close":
		a.performCloseDecision(ctx, reply)
	case data == "ri:same":
		a.performReinvestigateDecision(ctx, "", reply)
	case strings.HasPrefix(data, "ri:"):
		index, err := strconv.Atoi(strings.TrimPrefix(data, "ri:"))
		if err != nil || index < 1 || index > len(a.cfg.AllowedModels) {
			reply("Invalid model number. Bare /reinvestigate re-runs the investigation with the SAME model; /reinvestigate <number> picks a DIFFERENT one (see /models).")
			return
		}
		a.performReinvestigateDecision(ctx, a.cfg.AllowedModels[index-1], reply)
	default:
		reply("Unknown button. Send /help for the command list.")
	}
}
