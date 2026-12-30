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

func chatInlineApp(t *testing.T) (*App, *chan string) {
	t.Helper()
	dir := t.TempDir()
	cfg := testConfig(dir)
	a := &App{cfg: cfg, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	a.state.Issue = Issue{Number: 20, Title: "t", URL: "https://github.com/owner/repo/issues/20"}
	a.state.Phase = "blocked"
	a.state.BlockedPhase = "local_verify"
	a.state.LastError = "local checks failed after the configured correction limit"
	promptCh := make(chan string, 4)
	a.chatSession = func(_ context.Context, prompt string) (string, error) {
		promptCh <- prompt
		return "1. CLASSIFICATION: CODE\n2. EXPLANATION: the validator rejects the fixture.\n3. NEXT STEPS: rework the change, then /retry.\n4. MISSING EVIDENCE: none.", nil
	}
	return a, &promptCh
}

// TestChatInlineQuestionIsAnswered: "/chat <question>" enables the diagnostic
// chat AND answers the question through the chat session, recording it in the
// chat history for follow-up questions.
func TestChatInlineQuestionIsAnswered(t *testing.T) {
	a, promptCh := chatInlineApp(t)
	a.HandleTelegram(context.Background(), 1, "/chat the local verify step failed can you check why?")
	if s := a.snapshot(); !s.ChatMode || !s.Paused {
		t.Fatalf("/chat <question> must enable the diagnostic chat: %+v", s)
	}
	waitChatIdle(t, a)
	select {
	case prompt := <-*promptCh:
		if !strings.Contains(prompt, "the local verify step failed can you check why?") {
			t.Fatalf("the inline question must reach the session; got:\n%s", prompt)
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
	a, promptCh := chatInlineApp(t)
	a.HandleTelegram(context.Background(), 1, "/chat")
	waitChatIdle(t, a)
	select {
	case p := <-*promptCh:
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
