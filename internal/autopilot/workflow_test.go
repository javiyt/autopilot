package autopilot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testGitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func testWriteFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestDirContentPlainDirectoryIsStable(t *testing.T) {
	root := t.TempDir()
	testWriteFile(t, filepath.Join(root, "a.txt"), "alpha")
	testWriteFile(t, filepath.Join(root, "sub", "b.txt"), "beta")

	first, err := dirContent(context.Background(), root)
	if err != nil {
		t.Fatalf("dirContent: %v", err)
	}
	again, err := dirContent(context.Background(), root)
	if err != nil {
		t.Fatalf("dirContent again: %v", err)
	}
	if string(first) != string(again) {
		t.Fatalf("fingerprint must be stable for unchanged content")
	}

	testWriteFile(t, filepath.Join(root, "sub", "b.txt"), "BETA")
	changed, err := dirContent(context.Background(), root)
	if err != nil {
		t.Fatalf("dirContent after change: %v", err)
	}
	if string(first) == string(changed) {
		t.Fatal("fingerprint must change when a file changes")
	}
}

func TestDirContentEmbeddedGitRepo(t *testing.T) {
	root := t.TempDir()
	testGitRun(t, root, "init", "-q", "-b", "main")
	testWriteFile(t, filepath.Join(root, "main.go"), "package main")
	testGitRun(t, root, "add", "-A")
	testGitRun(t, root, "commit", "-q", "-m", "seed")

	clean, err := dirContent(context.Background(), root)
	if err != nil {
		t.Fatalf("dirContent embedded: %v", err)
	}
	if !strings.Contains(string(clean), "embedded-git") {
		t.Fatalf("embedded repository must be fingerprinted as embedded-git: %q", clean)
	}

	// Dirty state of the embedded repository changes the fingerprint.
	testWriteFile(t, filepath.Join(root, "main.go"), "package main // touched")
	dirty, err := dirContent(context.Background(), root)
	if err != nil {
		t.Fatalf("dirContent dirty: %v", err)
	}
	if string(clean) == string(dirty) {
		t.Fatal("fingerprint must change when the embedded repository goes dirty")
	}

	// Untracked content of the embedded repository changes the fingerprint.
	testWriteFile(t, filepath.Join(root, "extra.txt"), "new")
	untracked, err := dirContent(context.Background(), root)
	if err != nil {
		t.Fatalf("dirContent untracked: %v", err)
	}
	if string(dirty) == string(untracked) {
		t.Fatal("fingerprint must change when the embedded repository gains untracked files")
	}
}

func TestDirContentUnbornEmbeddedRepo(t *testing.T) {
	root := t.TempDir()
	testGitRun(t, root, "init", "-q")
	content, err := dirContent(context.Background(), root)
	if err != nil {
		t.Fatalf("dirContent unborn embedded repo must not fail: %v", err)
	}
	if !strings.Contains(string(content), "<unborn>") {
		t.Fatalf("unborn HEAD must be recorded deterministically: %q", content)
	}
}

// TestPrepareRepositoryDirtyTree distinguishes the supervisor's own
// interrupted work (dirty tree on the issue's own branch in the dedicated
// per-issue worktree: a crash or /begin reset orphaned a stage that finished
// writing but never reached publish) from user work on any other branch.
// The former is committed and preserved so the next round can re-verify and
// republish it; the latter still refuses the stage untouched.
func TestPrepareRepositoryDirtyTree(t *testing.T) {
	newSetup := func(t *testing.T) (cfg Config, clone string) {
		t.Helper()
		dir := t.TempDir()
		bare := filepath.Join(dir, "origin", "owner", "repo")
		testGitRun(t, "", "init", "--bare", bare)
		clone = filepath.Join(dir, "clone")
		testGitRun(t, "", "clone", "--quiet", bare, clone)
		testWriteFile(t, filepath.Join(clone, "main.txt"), "base")
		testGitRun(t, clone, "add", "--all")
		testGitRun(t, clone, "commit", "-q", "-m", "base")
		testGitRun(t, clone, "push", "-q", "--set-upstream", "origin", "HEAD:main")
		// gh stub: repository identity view only.
		bin := filepath.Join(dir, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		gh := "#!/bin/sh\nprintf '{\"nameWithOwner\":\"owner/repo\",\"defaultBranchRef\":{\"name\":\"main\"}}'\n"
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		return testConfig(dir), clone
	}
	newApp := func(t *testing.T, cfg Config, checkout string, issue int) *App {
		t.Helper()
		a := &App{cfg: cfg, checkout: checkout, statePath: filepath.Join(t.TempDir(), "state.json")}
		a.state = State{
			Issue:       Issue{Number: issue},
			Phase:       "repository_setup",
			MergePolicy: "manual",
			Attempts:    map[string]int{},
			StageRuns:   map[string]int{},
		}
		return a
	}

	// Dirty work on the issue's own branch: committed, preserved, setup proceeds.
	cfg, clone := newSetup(t)
	testGitRun(t, clone, "switch", "-q", "-c", branchFor(7))
	testWriteFile(t, filepath.Join(clone, "work.txt"), "interrupted work")
	a := newApp(t, cfg, clone, 7)
	base, report, err := a.prepareRepository(context.Background())
	if err != nil {
		t.Fatalf("interrupted issue work must not block setup: %v", err)
	}
	if base != "main" {
		t.Fatalf("base = %q, want main", base)
	}
	if !strings.Contains(report, "Preserved interrupted work: committed interrupted work on "+branchFor(7)) {
		t.Fatalf("report must record the preservation: %s", report)
	}
	out, err := exec.Command("git", "-C", clone, "show", branchFor(7)+":work.txt").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "interrupted work" {
		t.Fatalf("work must be committed on the issue branch: %q (%v)", out, err)
	}
	status, _ := exec.Command("git", "-C", clone, "status", "--porcelain").CombinedOutput()
	if strings.TrimSpace(string(status)) != "" {
		t.Fatalf("worktree must be clean after preservation: %q", status)
	}

	// Dirty work on a foreign branch (main): still refused, file untouched.
	cfg2, clone2 := newSetup(t)
	testWriteFile(t, filepath.Join(clone2, "user.txt"), "user work")
	a2 := newApp(t, cfg2, clone2, 8)
	if _, _, err := a2.prepareRepository(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "refused a dirty checkout") {
		t.Fatalf("foreign-branch dirty tree must still refuse: %v", err)
	}
	if data, readErr := os.ReadFile(filepath.Join(clone2, "user.txt")); readErr != nil || string(data) != "user work" {
		t.Fatalf("user work must be preserved untouched: %q (%v)", data, readErr)
	}
}
