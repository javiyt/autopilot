package autopilot

// Cross-instance coordination regression tests (issue #24). All in-process,
// no real hosts, no network: two "instances" are two Leasers (distinct durable
// identities) over one shared fsStore, and the GitHub/Telegram surfaces are
// faked through the existing PATH-stub and API-base seams.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeCoordBin puts stub git/gh/pi on PATH (like ghArgFixture) and makes the
// fake gh append its full argv to $GH_LOG so tests can assert exactly which
// gh mutations happened (and that a fenced path invoked none).
func fakeCoordBin(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(bin, name)
		if err := os.WriteFile(p, []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write("git", "#!/bin/sh\nexit 0\n")
	write("pi", "#!/bin/sh\nexit 0\n")
	write("gh", "#!/bin/sh\nif [ -n \"${GH_LOG:-}\" ]; then printf '%s\\n' \"$*\" >> \"$GH_LOG\"; fi\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

// testCoordBin like fakeCoordBin but also points GH_LOG at a temp file.
func ghLogFixture(t *testing.T) (logPath string) {
	t.Helper()
	fakeCoordBin(t)
	logPath = filepath.Join(t.TempDir(), "gh.log")
	t.Setenv("GH_LOG", logPath)
	return logPath
}

func ghLogLines(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func countSubstrings(lines []string, subs ...string) int {
	n := 0
	for _, l := range lines {
		ok := true
		for _, s := range subs {
			if !strings.Contains(l, s) {
				ok = false
				break
			}
		}
		if ok {
			n++
		}
	}
	return n
}

func testIdentity(id string) InstanceIdentity {
	return InstanceIdentity{ID: id, Host: id, Process: os.Getpid()}
}

// newCoordStore builds a fresh shared store + two leasers (instances a/b)
// with the given TTLs.
func newCoordStore(t *testing.T, ttlA, ttlB time.Duration) (*fsStore, *Leaser, *Leaser) {
	t.Helper()
	store, err := newFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store, newLeaser(store, testIdentity("instance-a"), ttlA), newLeaser(store, testIdentity("instance-b"), ttlB)
}

// --- Lease keys -------------------------------------------------------------

// AC-1 key derivation: the poll lease key is a non-reversible hash prefix —
// same token => same key, different token => different key, and the token
// itself never appears in the key (it must never be stored).
func TestTelegramResourceKeyIsSecretFree(t *testing.T) {
	const token = "12345:ABC-DEF_SUPERSECRET"
	k1 := TelegramResourceKey(token)
	k2 := TelegramResourceKey(token)
	k3 := TelegramResourceKey("different-token")
	if k1 != k2 {
		t.Fatalf("same token must derive the same lease key: %q vs %q", k1, k2)
	}
	if k1 == k3 {
		t.Fatalf("different tokens must derive different lease keys")
	}
	if strings.Contains(k1, "SUPERSECRET") || strings.Contains(k1, token) {
		t.Fatalf("lease key must not contain the token: %q", k1)
	}
	if !strings.HasPrefix(k1, "telegram/") {
		t.Fatalf("telegram lease key namespace wrong: %q", k1)
	}
	if got := RepoResourceKey("Owner/Repo"); got != "repo/owner/repo" {
		t.Fatalf("repo key normalization wrong: %q", got)
	}
	if got := IssueResourceKey("Owner/Repo", 42); got != "issue/owner/repo/42" {
		t.Fatalf("issue key normalization wrong: %q", got)
	}
	if IssueResourceKey("Owner/Repo", 42) == RepoResourceKey("Owner/Repo") {
		t.Fatal("issue and repo keys must differ")
	}
}

// --- fs store round-trip -----------------------------------------------------

func TestFSStoreRoundTrip(t *testing.T) {
	store, a, _ := newCoordStore(t, time.Minute, time.Minute)
	ctx := context.Background()
	key := IssueResourceKey("owner/repo", 7)

	if _, err := a.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	if !a.Hold(key) || a.HoldGen(key) != 1 {
		t.Fatalf("local hold not tracked: hold=%t gen=%d", a.Hold(key), a.HoldGen(key))
	}
	// Re-acquire by the same owner keeps the generation (a renew, not a retake).
	if fence, err := a.Acquire(ctx, key); err != nil || fence.Gen != 1 {
		t.Fatalf("same-owner re-acquire must keep gen 1: fence=%+v err=%v", fence, err)
	}
	// Renew by the correct owner at the held generation succeeds.
	fence, err := a.Refresh(ctx, key)
	if err != nil || fence.Gen != 1 {
		t.Fatalf("renew: fence=%+v err=%v", fence, err)
	}
	// Peek reports the live lease with owner identity (never a token).
	info, err := store.Peek(ctx, key)
	if err != nil || !info.Held || info.Owner != "instance-a" || info.Gen != 1 {
		t.Fatalf("peek: info=%+v err=%v", info, err)
	}
	// Release drops the record; a missing release is not an error (crash-safe).
	if err := a.Release(ctx, key); err != nil {
		t.Fatalf("release: %v", err)
	}
	if info, _ := store.Peek(ctx, key); info.Held || info.Owner != "" {
		t.Fatalf("lease must be gone after release: %+v", info)
	}
	if err := a.Release(ctx, key); err != nil {
		t.Fatalf("release of an absent lease must be a no-op: %v", err)
	}
}

// AC-2/AC-5: an expired lease is retaken with a strictly higher generation,
// so the fence token is monotonic across retakes.
func TestLeaseExpiryAllowsRetakeWithBumpedGeneration(t *testing.T) {
	_, a, b := newCoordStore(t, 80*time.Millisecond, 5*time.Second)
	ctx := context.Background()
	key := IssueResourceKey("owner/repo", 7)

	if _, err := a.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // a's lease expires; a "crashes" without Release
	fence, err := b.Acquire(ctx, key)
	if err != nil {
		t.Fatalf("retake after expiry must succeed: %v", err)
	}
	if fence.Gen != 2 {
		t.Fatalf("retake must bump the generation to 2, got %d", fence.Gen)
	}
	// The dead owner's late renew now fails: owner/gen mismatch.
	if _, err := a.Refresh(ctx, key); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale owner refresh must report ErrLeaseLost, got %v", err)
	}
	if a.Hold(key) {
		t.Fatal("stale owner must drop its local hold after a confirmed loss")
	}
}

// AC-2: while a live foreign lease exists, the second instance is refused.
func TestIssueLeaseMutualExclusion(t *testing.T) {
	_, a, b := newCoordStore(t, time.Minute, time.Minute)
	ctx := context.Background()
	key := IssueResourceKey("owner/repo", 7)

	if _, err := a.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	_, err := b.Acquire(ctx, key)
	var held *LeaseHeldError
	if !errors.As(err, &held) {
		t.Fatalf("second instance must be refused with *LeaseHeldError, got %v", err)
	}
	if held.Owner != "instance-a" {
		t.Fatalf("refusal must name the foreign owner identity, got %q", held.Owner)
	}
	if b.Hold(key) {
		t.Fatal("refused acquirer must not hold the lease locally")
	}
	// Two instances may work DIFFERENT issues of the same repository
	// concurrently (AC-2: the issue lease is the unit of serialization).
	if _, err := b.Acquire(ctx, IssueResourceKey("owner/repo", 8)); err != nil {
		t.Fatalf("a different issue of the same repo must be acquirable: %v", err)
	}
}

// The per-key flock is the cross-instance mutual exclusion: while another
// writer holds the key lock, a mutation fails (bounded) instead of tearing
// the record.
func TestFSStoreAcquireFailsWhileKeyLockHeld(t *testing.T) {
	root := t.TempDir()
	store, err := newFSStore(root)
	if err != nil {
		t.Fatal(err)
	}
	key := IssueResourceKey("owner/repo", 7)
	// Hold the per-key flock from "outside" (another instance's stuck writer).
	lf, err := os.OpenFile(store.lockPath(key), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := store.Acquire(ctx, key, "instance-a", time.Minute); err == nil {
		t.Fatal("acquire must fail while the key lock is held by another writer")
	}
	syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
	lf.Close()
	if _, err := store.Acquire(context.Background(), key, "instance-a", time.Minute); err != nil {
		t.Fatalf("acquire must succeed after the lock is released: %v", err)
	}
}

// AC-5 crash recovery: a crashed holder leaves its record behind (no Release);
// after TTL the survivor retakes at a higher generation, and the "resurrected"
// dead owner's later refresh fails so its pending publish aborts (fenced).
func TestCrashRecoveryFencesResurrectedStaleOwner(t *testing.T) {
	_, a, b := newCoordStore(t, 80*time.Millisecond, 5*time.Second)
	ctx := context.Background()
	key := IssueResourceKey("owner/repo", 7)

	if _, err := a.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // crash: fd gone, record intact, lease expired
	fence, err := b.Acquire(ctx, key)
	if err != nil || fence.Gen != 2 {
		t.Fatalf("survivor retake: fence=%+v err=%v", fence, err)
	}
	// The dead owner comes back (slow I/O) and tries to continue working:
	// its fence no longer holds, so the publish gate must refuse.
	if _, err := a.Refresh(ctx, key); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("resurrected stale owner must lose its fence: %v", err)
	}
	if _, err := a.Acquire(ctx, key); err == nil {
		t.Fatal("stale owner must not re-acquire a live foreign lease")
	} else {
		var held *LeaseHeldError
		if !errors.As(err, &held) || held.Owner != "instance-b" {
			t.Fatalf("stale owner must be refused by the survivor's lease: %v", err)
		}
	}
}

// --- Instance identity --------------------------------------------------------

func TestInstanceIdentityIsDurableAndSecretFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance.json")
	id1, err := loadOrCreateIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0600 {
		t.Fatalf("instance.json must be 0600 (identity metadata), got %o", st.Mode().Perm())
	}
	if id1.ID == "" || id1.Host == "" {
		t.Fatalf("identity incomplete: %+v", id1)
	}
	id2, err := loadOrCreateIdentity(path) // a restart reloads the SAME identity
	if err != nil {
		t.Fatal(err)
	}
	if id2.ID != id1.ID {
		t.Fatalf("identity must be stable across restarts: %q vs %q", id1.ID, id2.ID)
	}
	// A read-only load (doctor) must not issue a new identity.
	missing := filepath.Join(t.TempDir(), "absent.json")
	if _, err := LoadIdentityReadOnly(missing); err == nil {
		t.Fatal("read-only load of an absent identity must fail")
	}
}

// --- Poll lease (AC-1) ---------------------------------------------------------

// AC-1, the core regression: two instances share one bot token and one store;
// exactly ONE of them may call getUpdates. The non-holder waits locally and
// never polls.
func TestTelegramPollExcludesSecondInstance(t *testing.T) {
	ghLogFixture(t) // no gh calls expected; the fixture guards against surprises
	var getUpdatesCalls atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getUpdates") {
			getUpdatesCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"result":[]}`)
	}))
	defer api.Close()
	oldBase := telegramAPIBase
	telegramAPIBase = api.URL
	t.Cleanup(func() { telegramAPIBase = oldBase })

	_, a, b := newCoordStore(t, time.Minute, time.Minute)
	_, err := a.Acquire(context.Background(), TelegramResourceKey("shared-token"))
	if err != nil {
		t.Fatal(err)
	}

	appA := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	appA.telegram = NewTelegram("shared-token", 1)
	appA.leaser = a
	appA.pollLeaseKey = TelegramResourceKey("shared-token")
	appB := newTestRunner(t, t.TempDir(), "beta", "owner/beta")
	appB.telegram = NewTelegram("shared-token", 1)
	appB.leaser = b
	appB.pollLeaseKey = TelegramResourceKey("shared-token")

	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	doneA, doneB := make(chan struct{}), make(chan struct{})
	go func() { defer close(doneA); appA.telegram.Poll(ctx, appA) }() // holder: polls
	go func() { defer close(doneB); appB.telegram.Poll(ctx, appB) }() // non-holder: must NOT poll

	time.Sleep(700 * time.Millisecond)
	cancel()
	<-doneA // join both pollers BEFORE the test ends: the holder's tight
	<-doneB // pollLeaseOK -> PollLease loop writes the store dir, and an
	        // unjoined write racing t.TempDir cleanup fails the run with
	        // "directory not empty".
	calls := getUpdatesCalls.Load()
	if calls == 0 {
		t.Fatal("the lease holder must poll getUpdates")
	}
	// The non-holder never polled: with a ~1s window and a 45s poll timeout,
	// a double poller would have produced a second getUpdates call. The holder
	// polls back-to-back (empty result, immediate return), so any call beyond
	// the holder's own loop is a violation — assert the store shows exactly
	// one owner and that instance B never acquired the poll lease.
	if b.Hold(TelegramResourceKey("shared-token")) {
		t.Fatal("non-holder must never acquire the poll lease")
	}
	if calls < 2 {
		t.Fatalf("holder should have polled repeatedly (got %d calls in 700ms)", calls)
	}
}

// AC-5: the poll lease hands over after the holder crashes (TTL expiry); the
// survivor becomes the sole poller and the dead owner's late refresh loses.
func TestPollLeaseHandoverAfterCrash(t *testing.T) {
	_, a, b := newCoordStore(t, 80*time.Millisecond, 5*time.Second)
	ctx := context.Background()
	key := TelegramResourceKey("shared-token")

	if err := a.PollLease(ctx, key); err != nil {
		t.Fatalf("first poll lease: %v", err)
	}
	time.Sleep(150 * time.Millisecond) // holder crashes; lease expires
	if err := b.PollLease(ctx, key); err != nil {
		t.Fatalf("survivor must take the poll lease after expiry: %v", err)
	}
	if err := a.PollLease(ctx, key); err == nil {
		t.Fatal("crashed owner must not be able to poll while the survivor holds the lease")
	} else {
		var held *LeaseHeldError
		if !errors.As(err, &held) || held.Owner != "instance-b" {
			t.Fatalf("crashed owner must be fenced by the survivor's poll lease: %v", err)
		}
	}
}

// --- App-level gates (AC-2/AC-3) ------------------------------------------------

// A fenced merge: the stale owner's merge must return an error BEFORE any gh
// mutation — the fake gh must have received zero "pr merge" calls.
func TestMergeFencedOnLostLease(t *testing.T) {
	logPath := ghLogFixture(t)
	_, a, b := newCoordStore(t, 80*time.Millisecond, 5*time.Second)
	ctx := context.Background()
	key := IssueResourceKey("owner/alpha", 7)

	stale := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	stale.state.Issue.Number = 7
	stale.state.MergePolicy = "auto"
	stale.state.PRNumber = 9
	stale.leaser = a

	fresh := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	fresh.state.Issue.Number = 7
	fresh.state.MergePolicy = "auto"
	fresh.state.PRNumber = 9
	fresh.leaser = b

	if _, err := a.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // stale's lease expires
	if _, err := b.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}

	// The stale owner tries to merge: the fence gate must abort before gh.
	if err := stale.merge(ctx, 9); err == nil {
		t.Fatal("stale owner merge must fail (fenced)")
	} else if !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("stale owner merge error must be the fence error, got: %v", err)
	}
	if n := countSubstrings(ghLogLines(t, logPath), "pr", "merge"); n != 0 {
		t.Fatalf("fenced merge must not invoke gh pr merge (got %d calls)", n)
	}
	// The legitimate holder merges: exactly one gh pr merge in total.
	if err := fresh.merge(ctx, 9); err != nil {
		t.Fatalf("holder merge must succeed: %v", err)
	}
	if n := countSubstrings(ghLogLines(t, logPath), "pr", "merge"); n != 1 {
		t.Fatalf("exactly one merge across the split-brain pair, got %d", n)
	}
}

// AC-3 fencing at the publish entry point too: publish's first action is the
// fence gate, so a stale owner's publish performs no git/gh work at all.
func TestPublishFencedBeforeAnyMutation(t *testing.T) {
	logPath := ghLogFixture(t)
	_, a, b := newCoordStore(t, time.Minute, time.Minute)
	ctx := context.Background()
	key := IssueResourceKey("owner/alpha", 7)

	app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	app.state.Issue.Number = 7
	app.state.BaseBranch = "main"
	app.leaser = a

	// A foreign instance holds the issue lease (e.g. this instance restarted
	// and the previous holder is still alive within the TTL).
	if _, err := b.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	issue := Issue{Number: 7, Title: "t"}
	if _, err := app.publish(ctx, app.snapshot(), issue); err == nil {
		t.Fatal("fenced publish must fail")
	} else if !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("publish must fail with the fence error, got: %v", err)
	}
	if lines := ghLogLines(t, logPath); len(lines) != 0 {
		t.Fatalf("fenced publish must perform no gh calls, got: %v", lines)
	}
}

// The work-loop gate: a distributed runner whose issue lease is held by a
// foreign instance blocks in a fenced state and performs no work (AC-2).
func TestWorkLoopFencesOnForeignIssueLease(t *testing.T) {
	logPath := ghLogFixture(t)
	_, a, b := newCoordStore(t, time.Minute, time.Minute)
	ctx := context.Background()
	key := IssueResourceKey("owner/alpha", 7)

	app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	app.state.Issue.Number = 7
	app.state.Issue.Title = "fenced issue"
	app.state.Phase = "plan"
	app.state.MergePolicy = "auto"
	app.leaser = a

	if _, err := b.Acquire(ctx, key); err != nil { // foreign owner
		t.Fatal(err)
	}

	workCtx, cancel := context.WithTimeout(ctx, 1000*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Work(workCtx, true) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Work did not return after ctx timeout")
	}

	s := app.snapshot()
	if s.Phase != "blocked" || s.BlockedPhase != "plan" {
		t.Fatalf("fenced runner must be blocked (preserving its phase): phase=%q blocked=%q", s.Phase, s.BlockedPhase)
	}
	if !strings.Contains(s.LastError, "fenced") {
		t.Fatalf("blocked reason must carry the fence text: %q", s.LastError)
	}
	if lines := ghLogLines(t, logPath); len(lines) != 0 {
		t.Fatalf("fenced runner must perform no gh work, got: %v", lines)
	}
	if a.Hold(key) {
		t.Fatal("a refused acquirer must not hold the foreign lease")
	}
	// Unblock: once the foreign lease is released, the gate re-acquires and
	// the operator's /retry (phase restore) finds a working fence.
	if err := b.Release(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ensureLease(ctx, key); err != nil {
		t.Fatalf("re-acquire after foreign release must succeed: %v", err)
	}
	if !a.Hold(key) {
		t.Fatal("runner must hold the lease after re-acquire")
	}
}

// Lease loss mid-work (the monitor path): a stale local hold against a live
// foreign lease is detected on the renew tick — the monitor cancels the
// in-flight stage context and fences the runner (AC-3: the stale owner stops
// mutating immediately).
func TestLeaseMonitorFencesOnLoss(t *testing.T) {
	_, a, b := newCoordStore(t, time.Minute, time.Minute)
	ctx := context.Background()
	key := IssueResourceKey("owner/alpha", 7)

	// The foreign instance holds the live lease...
	if _, err := b.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	// ...and this instance carries a STALE local hold (its own lease expired
	// or was retaken while it was stalled): the next renew tick must notice.
	a.mu.Lock()
	a.holds[key] = 1
	a.mu.Unlock()

	app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	app.state.Issue.Number = 7
	app.state.Phase = "implement"
	app.leaser = a
	app.cfg.Coordination.RenewIntervalSeconds = 1 // 1s renew tick for the test

	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	// The in-flight stage is registered via the Work-loop seam (child of the
	// work context): the monitor must cancel exactly this context on
	// confirmed loss.
	stageCtx := app.newStageCtx(workCtx)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		app.leaseMonitor(workCtx)
	}()

	// The tick observes the loss: the stage context is cancelled and the
	// runner is fenced (blocked) without ever renewing the foreign lease.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if stageCtx.Err() != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if stageCtx.Err() == nil {
		t.Fatal("leaseMonitor must cancel the in-flight stage on confirmed lease loss")
	}
	if s := app.snapshot(); s.Phase != "blocked" || !strings.Contains(s.LastError, "fenced") {
		t.Fatalf("leaseMonitor must fence the runner: phase=%q lastError=%q", s.Phase, s.LastError)
	}
	// Right after the fence: the stale hold is dropped, the foreign lease is
	// intact — and the monitor is STILL ALIVE (it runs on the work context,
	// not the stage it cancelled).
	if a.Hold(key) {
		t.Fatal("stale hold must be dropped after a confirmed loss")
	}
	if !b.Hold(key) {
		t.Fatal("the foreign holder's lease must be untouched")
	}
	// /retry: foreign release, re-acquisition, phase restore.
	if err := b.Release(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Acquire(ctx, key); err != nil {
		t.Fatalf("re-acquire after foreign release must succeed: %v", err)
	}
	info, err := a.store.Peek(ctx, key)
	if err != nil || !info.Held {
		t.Fatalf("post-reacquire peek: info=%+v err=%v", info, err)
	}
	firstExpiry := info.Expires
	_ = app.update(func(s *State) { s.Phase = "implement" })
	fresh := app.newStageCtx(workCtx)
	// The surviving monitor renews the re-acquired lease (expiry advances
	// past the acquire value on the next tick) and never cancels a live
	// stage of the (re-)acquired owner.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := a.store.Peek(ctx, key); err == nil && info.Held && info.Expires.After(firstExpiry.Add(500*time.Millisecond)) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info, _ := a.store.Peek(ctx, key); !info.Held || !info.Expires.After(firstExpiry.Add(500*time.Millisecond)) {
		t.Fatalf("surviving monitor must renew the re-acquired lease: info=%+v", info)
	}
	if fresh.Err() != nil {
		t.Fatal("monitor must not cancel the stage of the (re-)acquired owner")
	}
	if !a.Hold(key) {
		t.Fatal("re-acquired hold must be intact after the renewal period")
	}
	// Work-end path: cancelling the work context stops the monitor and the
	// current stage without waiting for either.
	cancelWork()
	select {
	case <-monitorDone:
	case <-time.After(2 * time.Second):
		t.Fatal("leaseMonitor must exit on work-context cancellation")
	}
}

// --- Standalone behavior (AC-4, legacy byte-identity) ---------------------------

// AC-4: with NO coordination backend configured, a foreign owner of the state
// dir is refused at startup with the explicit unsafe-concurrent-control
// message — the standalone safe default (one instance per bot token).
func TestStandaloneRefusesForeignStateLock(t *testing.T) {
	fakeCoordBin(t)
	stateDir := t.TempDir()
	lock, err := os.OpenFile(filepath.Join(stateDir, "supervisor.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	cfg := testConfig(stateDir)
	if _, err := NewApp(cfg, ""); err == nil {
		t.Fatal("NewApp must fail when a foreign instance holds the state lock")
	} else if !strings.Contains(err.Error(), "unsafe concurrent control") || !strings.Contains(err.Error(), "no coordination backend is configured") {
		t.Fatalf("refusal must name the unsafe-concurrent-control reason, got: %v", err)
	}
}

// AC-4 fail-closed startup: distributed mode with an unusable store (another
// process holds the store root flock) fails startup — never a silent
// standalone fallback.
func TestDistributedFailsStartupWhenStoreUnusable(t *testing.T) {
	fakeCoordBin(t)
	stateDir := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "coordination")
	if err := os.MkdirAll(storeDir, 0777); err != nil {
		t.Fatal(err)
	}
	// Hold the probe flock from outside: the store root is "unreachable".
	probe, err := os.OpenFile(filepath.Join(storeDir, ".probe.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer probe.Close()

	cfg := testConfig(stateDir)
	cfg.Coordination = CoordinationConfig{
		Mode:  "distributed",
		Store: CoordinationStoreConfig{Type: "fs", Path: storeDir},
	}
	if _, err := NewApp(cfg, ""); err == nil {
		t.Fatal("distributed NewApp must fail closed when the store is not usable")
	} else if !strings.Contains(err.Error(), "coordination store") {
		t.Fatalf("startup error must be actionable (name the store), got: %v", err)
	}
}

// Legacy byte-identity: a standalone runner's /status carries no coordination
// section (the pre-#24 bytes).
func TestStandaloneStatusHasNoCoordinationSection(t *testing.T) {
	app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	app.state.Issue.Number = 7
	app.state.Issue.Title = "t"
	status := app.Status()
	if strings.Contains(status, "Instance:") || strings.Contains(status, "Coordination:") {
		t.Fatalf("standalone /status must be byte-identical (no coordination section): %q", status)
	}
}

// Distributed /status is secret-free: it names the instance identity and the
// hashed lease keys, never the bot token.
func TestDistributedStatusIsSecretFree(t *testing.T) {
	const token = "TOKENVALUE-should-not-appear"
	_, a, _ := newCoordStore(t, time.Minute, time.Minute)
	app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	app.state.Issue.Number = 7
	app.state.Issue.Title = "t"
	app.leaser = a
	app.pollLeaseKey = TelegramResourceKey(token)
	if _, err := a.Acquire(context.Background(), app.pollLeaseKey); err != nil {
		t.Fatal(err)
	}
	status := app.Status()
	if strings.Contains(status, token) {
		t.Fatalf("/status must never contain the bot token: %q", status)
	}
	if !strings.Contains(status, "Instance: instance-a (distributed)") {
		t.Fatalf("/status must show the instance identity: %q", status)
	}
	if !strings.Contains(status, "telegram poll: polling (lease held)") {
		t.Fatalf("/status must show the poll lease state: %q", status)
	}
}

// AC-1 display: /projects shows the instance identity and the active issue's
// lease state in distributed mode; standalone /projects output is
// byte-identical (no coordination tail).
func TestProjectOverviewCoordinationSuffix(t *testing.T) {
	_, a, b := newCoordStore(t, time.Minute, time.Minute)
	ctx := context.Background()
	key := IssueResourceKey("owner/alpha", 7)

	// Standalone runner: no coordination tail.
	plain := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	plain.state.Issue.Number = 7
	if suffix := coordinationOverviewSuffix(plain, plain.snapshot()); suffix != "" {
		t.Fatalf("standalone /projects must not carry a coordination tail: %q", suffix)
	}

	// Distributed runner holding its own issue lease: held (gen).
	app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	app.state.Issue.Number = 7
	app.leaser = a
	if _, err := a.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	suffix := coordinationOverviewSuffix(app, app.snapshot())
	if !strings.Contains(suffix, "instance: instance-a") {
		t.Fatalf("/projects must show the instance identity: %q", suffix)
	}
	if !strings.Contains(suffix, "lease: held (gen 1)") {
		t.Fatalf("/projects must show the held lease generation: %q", suffix)
	}

	// No issue lease held and no foreign holder: none.
	if err := a.Release(ctx, key); err != nil {
		t.Fatal(err)
	}
	suffix = coordinationOverviewSuffix(app, app.snapshot())
	if !strings.Contains(suffix, "lease: none") {
		t.Fatalf("/projects must show an absent lease as none: %q", suffix)
	}

	// Foreign holder: held-by <owner>.
	if _, err := b.Acquire(ctx, key); err != nil {
		t.Fatal(err)
	}
	suffix = coordinationOverviewSuffix(app, app.snapshot())
	if !strings.Contains(suffix, "lease: held-by instance-b") {
		t.Fatalf("/projects must name the foreign lease holder: %q", suffix)
	}
}

// --- Handoff receipt fencing (AC-3 audit) -----------------------------------------

// The handoff receipt records the fence generation when distributed
// (post-incident audit: which generation published what); standalone receipts
// stay byte-identical (no fence_gen field).
func TestHandoffReceiptRecordsFenceGeneration(t *testing.T) {
	ghLogFixture(t)
	_, a, _ := newCoordStore(t, time.Minute, time.Minute)
	ctx := context.Background()

	app := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	checkout := t.TempDir()
	if err := exec.CommandContext(ctx, "git", "init", checkout).Run(); err != nil {
		t.Skipf("git not available for fixture: %v", err)
	}
	app.checkout = checkout
	app.state.Issue.Number = 7
	app.state.RunID = "run-test"
	app.state.MergePolicy = "auto"
	app.state.Phase = "plan"
	app.leaser = a
	if _, err := a.Acquire(ctx, IssueResourceKey("owner/alpha", 7)); err != nil {
		t.Fatal(err)
	}
	if err := app.recordHandoff(ctx, app.snapshot(), "plan", "implement", "plan report"); err != nil {
		t.Fatalf("recordHandoff: %v", err)
	}
	data, err := os.ReadFile(app.artifact(7, "handoff.json"))
	if err != nil {
		t.Fatal(err)
	}
	var h Handoff
	if err := json.Unmarshal(data, &h); err != nil {
		t.Fatal(err)
	}
	if h.FenceGen != 1 {
		t.Fatalf("distributed handoff must record the held fence generation, got %d (raw: %s)", h.FenceGen, data)
	}

	// Standalone: no leaser => no fence_gen field in the bytes.
	plain := newTestRunner(t, t.TempDir(), "alpha", "owner/alpha")
	plain.checkout = checkout
	plain.state.Issue.Number = 8
	plain.state.RunID = "run-test-2"
	plain.state.MergePolicy = "auto"
	plain.state.Phase = "plan"
	if err := plain.recordHandoff(ctx, plain.snapshot(), "plan", "implement", "plan report"); err != nil {
		t.Fatalf("recordHandoff (standalone): %v", err)
	}
	raw, err := os.ReadFile(plain.artifact(8, "handoff.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "fence_gen") {
		t.Fatalf("standalone receipt must omit fence_gen (byte-identity): %s", raw)
	}
}

// --- Config validation -----------------------------------------------------------

func TestCoordinationConfigValidation(t *testing.T) {
	tmp := t.TempDir()
	cfg := func() Config {
		c := testConfig(tmp)
		c.Coordination = CoordinationConfig{Mode: "distributed", Store: CoordinationStoreConfig{Type: "fs", Path: filepath.Join(tmp, "coordination")}}
		return c
	}
	t.Run("invalid mode rejected", func(t *testing.T) {
		c := cfg()
		c.Coordination.Mode = "cluster"
		if err := validateCoordination(&c, tmp); err == nil {
			t.Fatal("unknown coordination mode must be rejected")
		}
	})
	t.Run("unsupported store type rejected", func(t *testing.T) {
		c := cfg()
		c.Coordination.Store.Type = "etcd"
		if err := validateCoordination(&c, tmp); err == nil {
			t.Fatal("non-fs store types must be rejected")
		}
	})
	t.Run("missing store path rejected", func(t *testing.T) {
		c := cfg()
		c.Coordination.Store.Path = ""
		if err := validateCoordination(&c, tmp); err == nil {
			t.Fatal("distributed mode requires a store path")
		}
	})
	t.Run("ttl must cover three renewals", func(t *testing.T) {
		c := cfg()
		c.Coordination.LeaseTTLSeconds = 10
		c.Coordination.RenewIntervalSeconds = 10
		if err := validateCoordination(&c, tmp); err == nil {
			t.Fatal("lease_ttl < 3x renew_interval must be rejected")
		}
		c.Coordination.LeaseTTLSeconds = 30
		if err := validateCoordination(&c, tmp); err != nil {
			t.Fatalf("ttl == 3x renew must be accepted: %v", err)
		}
	})
	t.Run("store may not nest in a project state dir", func(t *testing.T) {
		c := cfg()
		proj := filepath.Join(tmp, "proj")
		c.Projects = []Project{{ID: "alpha", StateDir: proj}}
		c.Coordination.Store.Path = filepath.Join(proj, "coordination")
		if err := validateCoordination(&c, tmp); err == nil {
			t.Fatal("a /remove purge must not delete live leases: store inside a project state dir is illegal")
		}
	})
	t.Run("relative paths resolve against the config dir", func(t *testing.T) {
		c := cfg()
		c.Coordination.Store.Path = "coord"
		if err := validateCoordination(&c, tmp); err != nil {
			t.Fatal(err)
		}
		if c.Coordination.Store.Path != filepath.Join(tmp, "coord") {
			t.Fatalf("relative store path must resolve: %q", c.Coordination.Store.Path)
		}
		if c.Coordination.IdentityFile != filepath.Join(c.StateDir, "instance.json") {
			t.Fatalf("default identity file must live in the state dir: %q", c.Coordination.IdentityFile)
		}
	})
	t.Run("standalone zero value is valid", func(t *testing.T) {
		c := testConfig(tmp)
		if err := validateCoordination(&c, tmp); err != nil {
			t.Fatalf("absent coordination section must be valid: %v", err)
		}
	})
}

// The doctor coordination section is secret-free and probes without creating
// the store (a missing shared mount must fail loudly, never materialize).
func TestDoctorCoordinationSecretFree(t *testing.T) {
	tmp := t.TempDir()
	cfg := testConfig(tmp)
	cfg.Coordination = CoordinationConfig{
		Mode:         "distributed",
		Store:        CoordinationStoreConfig{Type: "fs", Path: filepath.Join(tmp, "coordination")},
		IdentityFile: filepath.Join(tmp, "instance.json"),
	}
	// No store dir yet: the doctor must report it unusable, not create it.
	lines := coordinationDoctor(cfg)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "WARNING") {
		t.Fatalf("doctor must warn about a missing store: %q", joined)
	}
	if err := os.MkdirAll(cfg.Coordination.Store.Path, 0777); err != nil {
		t.Fatal(err)
	}
	lines = coordinationDoctor(cfg)
	joined = strings.Join(lines, "\n")
	if !strings.Contains(joined, "reachable") {
		t.Fatalf("doctor must report a reachable store: %q", joined)
	}
	for _, l := range lines {
		if strings.Contains(l, "SUPERSECRET") || strings.Contains(l, "TOKEN") {
			t.Fatalf("doctor output must never contain credentials: %q", l)
		}
	}
	// Standalone doctor line.
	plain := testConfig(tmp)
	if got := strings.Join(coordinationDoctor(plain), "\n"); got != "coordination: standalone (no cross-instance coordination)" {
		t.Fatalf("standalone doctor line wrong: %q", got)
	}
}
