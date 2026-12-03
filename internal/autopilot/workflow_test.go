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
