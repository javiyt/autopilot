package autopilot

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// /chat <question> (follow-up to #214, observed on javiyt/blockgrid-rivals
// #20): the inline question must reach the chat model immediately instead of
// being silently dropped by the mode toggle. The operator asked
// "/chat the local verify step failed can you check why?" and only received
// the mode-enable message — the question never ran a session.

// chatHarness captures what the chat session seam receives: the prompt and
// the readOnly flag (issue #218: agent mode flips it to false).
type chatHarness struct {
	app     *App
	prompts chan string
	roles   chan bool
}

func chatInlineApp(t *testing.T) *chatHarness {
	t.Helper()
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	a.state.Issue = Issue{Number: 20, Title: "t", URL: "https://github.com/owner/repo/issues/20"}
	a.state.Phase = "blocked"
	a.state.BlockedPhase = "local_verify"
	a.state.LastError = "local checks failed after the configured correction limit"
	h := &chatHarness{app: a, prompts: make(chan string, 4), roles: make(chan bool, 4)}
	a.chatSession = func(_ context.Context, prompt string, readOnly bool) (string, error) {
		h.prompts <- prompt
		h.roles <- readOnly
		return "1. CLASSIFICATION: CODE\n2. EXPLANATION: the validator rejects the fixture.\n3. NEXT STEPS: rework the change, then /retry.\n4. MISSING EVIDENCE: none.", nil
	}
	return h
}

// TestChatInlineQuestionIsAnswered: "/chat <question>" enables the diagnostic
// chat AND answers the question through the chat session, recording it in the
// chat history for follow-up questions.
func TestChatInlineQuestionIsAnswered(t *testing.T) {
	h := chatInlineApp(t)
	a := h.app
	a.HandleTelegram(context.Background(), 1, "/chat the local verify step failed can you check why?")
	if s := a.snapshot(); !s.ChatMode || !s.Paused {
		t.Fatalf("/chat <question> must enable the diagnostic chat: %+v", s)
	}
	waitChatIdle(t, a)
	select {
	case prompt := <-h.prompts:
		if !strings.Contains(prompt, "the local verify step failed can you check why?") {
			t.Fatalf("the inline question must reach the session; got:\n%s", prompt)
		}
		if readOnly := <-h.roles; readOnly != true {
			t.Fatalf("default mode must stay read-only")
		}
	default:
		t.Fatal("the inline question never reached the chat session")
	}
	s := a.snapshot()
	if len(s.ChatHistory) == 0 || s.ChatHistory[0] != "User: the local verify step failed can you check why?" {
		t.Fatalf("the question must be recorded in the chat history, got %v", s.ChatHistory)
	}
	if !strings.Contains(s.ChatHistory[1], "CLASSIFICATION") {
		t.Fatalf("the answer must be recorded too, got %v", s.ChatHistory)
	}
}

// TestChatBareKeepsLegacyToggle: bare "/chat" only toggles the mode; no
// session runs and no history entry is written.
func TestChatBareKeepsLegacyToggle(t *testing.T) {
	h := chatInlineApp(t)
	a := h.app
	a.HandleTelegram(context.Background(), 1, "/chat")
	waitChatIdle(t, a)
	select {
	case p := <-h.prompts:
		t.Fatalf("bare /chat must not run a session; got %q", p)
	default:
	}
	s := a.snapshot()
	if !s.ChatMode || !s.Paused {
		t.Fatalf("bare /chat must enable the diagnostic chat: %+v", s)
	}
	if len(s.ChatHistory) != 0 {
		t.Fatalf("bare /chat must not write history: %v", s.ChatHistory)
	}
}

// TestChatAgentModeOptIn (issue #218): with chat_agent.enabled the interactive
// chat session runs write-capable (readOnly=false) and carries the agent
// contract — reproduce before fixing, never mutate git/GitHub, never bypass
// gates. With the opt-in off (default) the session and prompt stay byte-
// identical to the read-only recovery assistant.
func TestChatAgentModeOptIn(t *testing.T) {
	h := chatInlineApp(t)
	h.app.cfg.ChatAgent.Enabled = true
	h.app.HandleTelegram(context.Background(), 1, "/chat the local verify step failed can you check why?")
	waitChatIdle(t, h.app)
	select {
	case prompt := <-h.prompts:
		if readOnly := <-h.roles; readOnly != false {
			t.Fatalf("agent mode must run the session write-capable")
		}
		for _, want := range []string{
			"per-issue worktree",
			"Reproduce the failure",
			"Never commit, push, merge, publish",
			"Never weaken, skip or bypass deterministic gates",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("agent prompt must carry %q; got:\n%s", want, prompt)
			}
		}
		if strings.Contains(prompt, "READ-ONLY recovery assistant") {
			t.Fatalf("agent mode must not keep the read-only preamble:\n%s", prompt)
		}
	default:
		t.Fatal("the inline question never reached the chat session")
	}
}
