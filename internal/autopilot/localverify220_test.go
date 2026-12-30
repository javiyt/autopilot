package autopilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Issue #220: always (liveness) setup steps re-run on EVERY attempt even when
// the cached one-shot setup record is reused, so an idempotent environment
// bootstrap (boot the Android emulator when no device is connected, docker
// compose up) survives host reboots. One-shot installs stay cached, and a
// failing liveness step blocks with the #153 semantics.

func setupAlwaysInput(t *testing.T, installMarker, bootMarker string) SetupInput {
	t.Helper()
	in := setupInput(t)
	in.Block.Setup = []LocalVerifySetupStep{
		{Run: "echo install >> " + installMarker},
		{Run: "echo boot >> " + bootMarker, AlwaysRun: true},
	}
	return in
}

func readMarker(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read marker %s: %v", path, err)
	}
	return string(data)
}

// TestLocalVerifySetupAlwaysRerunsOnCacheReuse: the cached record is reused
// (one-shot install NOT re-run) while the liveness step executes again.
func TestLocalVerifySetupAlwaysRerunsOnCacheReuse(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	installMarker := filepath.Join(dir, "install.log")
	bootMarker := filepath.Join(dir, "boot.log")
	in := setupAlwaysInput(t, installMarker, bootMarker)

	out, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out.Performed {
		t.Fatalf("first setup failed: %v performed=%v", err, out.Performed)
	}
	if got := strings.Count(readMarker(t, bootMarker), "boot"); got != 1 {
		t.Fatalf("liveness step must run once on the first setup, got %d", got)
	}

	out2, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out2.Reused || !out2.AlwaysRan {
		t.Fatalf("cache reuse must re-run liveness steps: %v reused=%v always=%v", err, out2.Reused, out2.AlwaysRan)
	}
	if got := strings.Count(readMarker(t, bootMarker), "boot"); got != 2 {
		t.Fatalf("liveness step must re-run on cache reuse, got %d runs", got)
	}
	if got := strings.Count(readMarker(t, installMarker), "install"); got != 1 {
		t.Fatalf("one-shot install must stay cached, got %d runs", got)
	}
	if len(out2.Record.Steps) != len(out.Record.Steps) {
		t.Fatalf("liveness re-run must not rewrite the cached record: %+v", out2.Record.Steps)
	}
}

// TestLocalVerifySetupAlwaysFailureBlocksOnReuse: a liveness step that fails
// on a later attempt (environment died) blocks with the #153 semantics and
// persists the redacted liveness log.
func TestLocalVerifySetupAlwaysFailureBlocksOnReuse(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	flag := filepath.Join(dir, "dead.env")
	in := setupInput(t)
	in.Block.Setup = []LocalVerifySetupStep{
		{Run: "echo install"},
		{Run: "if [ -f " + flag + " ]; then echo 'device gone' >&2; exit 4; else echo alive; fi", AlwaysRun: true},
	}
	var logWritten string
	in.LogWriter = func(name, content string) error { logWritten = content; return nil }
	out, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out.Performed {
		t.Fatalf("first setup failed: %v", err)
	}
	if err := os.WriteFile(flag, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = RunLocalVerifySetup(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "BLOCKED") || !strings.Contains(err.Error(), "step 2") {
		t.Fatalf("liveness failure on reuse must block pointing at the recipe slot: %v", err)
	}
	if !strings.Contains(logWritten, "liveness re-run") {
		t.Fatalf("failure diagnostics must persist the liveness log: %q", logWritten)
	}
}

// TestLocalVerifySetupAlwaysParticipatesInFingerprint: toggling the flag
// invalidates the cache once, like any recipe change.
func TestLocalVerifySetupAlwaysParticipatesInFingerprint(t *testing.T) {
	in := setupInput(t)
	in.Block.Setup = []LocalVerifySetupStep{{Run: "echo x"}}
	fp1, err := LocalVerifySetupFingerprint(in)
	if err != nil {
		t.Fatal(err)
	}
	in.Block.Setup[0].AlwaysRun = true
	fp2, err := LocalVerifySetupFingerprint(in)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp2 {
		t.Fatal("always flag must participate in the setup fingerprint")
	}
}

// TestLocalVerifySetupWithoutAlwaysIsByteIdentical: no liveness steps means
// the legacy cache-reuse fast path (no lock, no re-execution).
func TestLocalVerifySetupWithoutAlwaysIsByteIdentical(t *testing.T) {
	ctx := context.Background()
	in := setupInput(t)
	out, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out.Performed || out.AlwaysRan {
		t.Fatalf("first setup: %v performed=%v always=%v", err, out.Performed, out.AlwaysRan)
	}
	out2, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out2.Reused || out2.AlwaysRan {
		t.Fatalf("legacy reuse must stay untouched: %v reused=%v always=%v", err, out2.Reused, out2.AlwaysRan)
	}
}
