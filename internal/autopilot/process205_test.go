package autopilot

import (
	"context"
	"strings"
	"testing"
)

// Issue #205: a failing gh mutation with a multi-kilobyte --body must record
// the tool's stderr verbatim (stderr FIRST, elided argv last) so the failure
// is diagnosable from logs, state.json last_error and Telegram.

// TestCommandErrorStderrSurvivesHugeArg runs a command that writes a
// distinctive stderr and exits non-zero while carrying a 5 KB argv payload,
// then asserts the recorded error keeps the stderr before any command-line
// material and elides the payload.
func TestCommandErrorStderrSurvivesHugeArg(t *testing.T) {
	big := strings.Repeat("x", 5000)
	ctx := context.Background()
	_, err := command(ctx, "", "sh", "-c", "echo 'GraphQL: branch has no history in common with main' >&2; exit 1", "--body", big)
	if err == nil {
		t.Fatal("command must fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, "GraphQL: branch has no history in common with main") {
		t.Fatalf("stderr must survive verbatim: %s", msg)
	}
	if !strings.Contains(msg, "<arg: 5000 bytes>") {
		t.Fatalf("huge argv must be elided with a byte count: %s", msg)
	}
	if strings.Contains(msg, big) {
		t.Fatal("the raw 5 KB payload must never appear inline in the error")
	}
	// Stderr must precede the command-line summary so it survives the
	// supervisor's ~1.8 KB last_error truncation.
	stderrIdx := strings.Index(msg, "GraphQL:")
	cmdIdx := strings.Index(msg, "| cmd: ")
	if stderrIdx == -1 || cmdIdx == -1 || stderrIdx > cmdIdx {
		t.Fatalf("stderr must precede the cmd summary: %s", msg)
	}
	if !strings.Contains(truncate(msg, 1800), "GraphQL:") {
		t.Fatal("stderr must still be present after the 1800-byte last_error truncation")
	}
}

// TestCommandErrorStderrCapRaised asserts the stderr cap no longer cuts at
// 1200 bytes: a 3 KB stderr (well under the new 8 KiB cap) is carried in
// full, tail marker included.
func TestCommandErrorStderrCapRaised(t *testing.T) {
	ctx := context.Background()
	script := "i=0; while [ $i -lt 300 ]; do printf '0123456789' >&2; i=$((i+1)); done; echo 'STDERR-TAIL-MARKER' >&2; exit 1"
	_, err := command(ctx, "", "sh", "-c", script)
	if err == nil {
		t.Fatal("command must fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, "STDERR-TAIL-MARKER") {
		t.Fatalf("the tail of a 3 KB stderr must survive (old cap was 1200): %s", msg)
	}
}

// TestCommandErrorSmallArgsInline asserts ordinary arguments stay inline in
// the cmd summary (elision is reserved for oversized payloads).
func TestCommandErrorSmallArgsInline(t *testing.T) {
	ctx := context.Background()
	_, err := command(ctx, "", "sh", "-c", "echo boom >&2; exit 2", "pr", "create", "--base", "main")
	if err == nil {
		t.Fatal("command must fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, "| cmd: sh -c") || !strings.Contains(msg, "pr create --base main") {
		t.Fatalf("short args must stay inline: %s", msg)
	}
	if !strings.Contains(msg, "boom") {
		t.Fatalf("stderr must survive: %s", msg)
	}
}

// TestCommandWithEnvErrorUsesSameFormat asserts the env-carrying wrapper
// (managed Pi variables) shares the stderr-first, elided-argv format.
func TestCommandWithEnvErrorUsesSameFormat(t *testing.T) {
	big := strings.Repeat("y", 4000)
	ctx := context.Background()
	_, err := commandWithEnv(ctx, "", []string{"FOO=bar"}, "sh", "-c", "echo envfail >&2; exit 1", "--body", big)
	if err == nil {
		t.Fatal("command must fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, "envfail") || !strings.Contains(msg, "<arg: 4000 bytes>") || strings.Contains(msg, big) {
		t.Fatalf("commandWithEnv must use the stderr-first elided format: %s", msg)
	}
}

// TestElideCommandBoundary pins the elision threshold: an argument of exactly
// maxArgInlineBytes stays inline, one byte over is elided.
func TestElideCommandBoundary(t *testing.T) {
	at := strings.Repeat("z", maxArgInlineBytes)
	over := strings.Repeat("z", maxArgInlineBytes+1)
	if got := elideCommand("gh", []string{"pr", at}); !strings.Contains(got, at) {
		t.Fatalf("argument at the threshold must stay inline: %s", got)
	}
	if got := elideCommand("gh", []string{"pr", over}); strings.Contains(got, over) || !strings.Contains(got, "<arg: 257 bytes>") {
		t.Fatalf("argument over the threshold must be elided with its size: %s", got)
	}
}