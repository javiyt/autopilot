package autopilot

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeState writes bytes to path, creating parent dirs.
func writeState(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// TestMigrateLegacySingleProject (AC-4a): a pre-#18 root state tree with exactly
// one enabled project is backed up byte-for-byte and moved into the project's
// dir; a second run is a no-op.
func TestMigrateLegacySingleProject(t *testing.T) {
	root := t.TempDir()
	original := []byte(`{"phase":"implement","issue":{"number":1}}`)
	writeState(t, filepath.Join(root, "state.json"), original)
	writeState(t, filepath.Join(root, "artifacts", "1", "plan.md"), []byte("plan body"))
	writeState(t, filepath.Join(root, "worktrees", "issue-1", "f.txt"), []byte("worktree file"))

	cfg := Config{StateDir: root, Projects: []Project{{ID: "alpha", Repo: "owner/repo"}}}
	if err := migrateLegacy(cfg); err != nil {
		t.Fatalf("migrateLegacy: %v", err)
	}

	// Root state.json must be gone; the project dir must hold it byte-for-byte.
	if _, err := os.Stat(filepath.Join(root, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("root state.json must be moved away, stat err=%v", err)
	}
	moved, err := os.ReadFile(filepath.Join(root, "alpha", "state.json"))
	if err != nil {
		t.Fatalf("alpha/state.json missing after migration: %v", err)
	}
	if !bytes.Equal(moved, original) {
		t.Fatalf("migrated state.json not byte-identical: %q vs %q", moved, original)
	}
	// A byte-for-byte backup must exist at the root (recoverable, AC-4).
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var backup []byte
	foundBackup := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "state.json.bak-") {
			b, err := os.ReadFile(filepath.Join(root, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(b, original) {
				t.Fatalf("backup %q not byte-identical to original", e.Name())
			}
			foundBackup = true
			backup = b
		}
	}
	if !foundBackup {
		t.Fatalf("no state.json.bak-* backup at root after migration")
	}
	_ = backup
	// The durable tree entries moved too.
	if _, err := os.Stat(filepath.Join(root, "alpha", "artifacts", "1", "plan.md")); err != nil {
		t.Fatalf("artifacts not migrated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "alpha", "worktrees", "issue-1", "f.txt")); err != nil {
		t.Fatalf("worktrees not migrated: %v", err)
	}

	// Idempotent: a second run finds nothing to move and is a no-op.
	if err := migrateLegacy(cfg); err != nil {
		t.Fatalf("second migrateLegacy must be a no-op, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "alpha", "state.json")); err != nil {
		t.Fatalf("alpha/state.json must survive the second run: %v", err)
	}
}

// TestMigrateLegacyCorrupt (AC-4b): an unparseable root state.json is left in
// place with an explicit diagnostic; nothing is moved and no backup is written.
func TestMigrateLegacyCorrupt(t *testing.T) {
	root := t.TempDir()
	writeState(t, filepath.Join(root, "state.json"), []byte(`{"phase":"implement",`)) // invalid JSON

	cfg := Config{StateDir: root, Projects: []Project{{ID: "alpha", Repo: "owner/repo"}}}
	err := migrateLegacy(cfg)
	if err == nil {
		t.Fatal("corrupt legacy state.json must produce an explicit diagnostic")
	}
	if !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("diagnostic must name the unreadable state: %v", err)
	}
	// File left in place, nothing moved.
	if data, rerr := os.ReadFile(filepath.Join(root, "state.json")); rerr != nil || string(data) != `{"phase":"implement",` {
		t.Fatalf("corrupt state.json must be left in place unread, err=%v", rerr)
	}
	if _, err := os.Stat(filepath.Join(root, "alpha", "state.json")); !os.IsNotExist(err) {
		t.Fatalf("nothing may be moved on corrupt state, alpha/state.json stat err=%v", err)
	}
}

// TestMigrateLegacyAmbiguous (AC-4): legacy root state with more than one
// enabled project is refused explicitly; nothing is moved.
func TestMigrateLegacyAmbiguous(t *testing.T) {
	root := t.TempDir()
	writeState(t, filepath.Join(root, "state.json"), []byte(`{"phase":"idle"}`))

	cfg := Config{StateDir: root, Projects: []Project{
		{ID: "alpha", Repo: "owner/a"},
		{ID: "beta", Repo: "owner/b"},
	}}
	err := migrateLegacy(cfg)
	if err == nil {
		t.Fatal("ambiguous legacy state with two enabled projects must be refused")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("diagnostic must name the ambiguity: %v", err)
	}
	// The file is untouched and neither project dir received it.
	if _, rerr := os.Stat(filepath.Join(root, "state.json")); rerr != nil {
		t.Fatalf("ambiguous state.json must stay at root: %v", rerr)
	}
	if _, rerr := os.Stat(filepath.Join(root, "alpha", "state.json")); !os.IsNotExist(rerr) {
		t.Fatalf("alpha must not receive ambiguous state")
	}
	if _, rerr := os.Stat(filepath.Join(root, "beta", "state.json")); !os.IsNotExist(rerr) {
		t.Fatalf("beta must not receive ambiguous state")
	}
}

// TestMigrateLegacyNoProjects (AC-4c / AC-9): legacy single-project mode (no
// projects:) never migrates, even when a root state.json exists — the layout is
// byte-identical to pre-#19 behavior.
func TestMigrateLegacyNoProjects(t *testing.T) {
	root := t.TempDir()
	original := []byte(`{"phase":"implement"}`)
	writeState(t, filepath.Join(root, "state.json"), original)

	cfg := Config{StateDir: root} // no projects: legacy
	if err := migrateLegacy(cfg); err != nil {
		t.Fatalf("legacy mode must not migrate: %v", err)
	}
	// state.json stays at the root, unchanged.
	if data, err := os.ReadFile(filepath.Join(root, "state.json")); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("legacy state.json must remain at root unchanged: %v", err)
	}
	// No project subdirs, no backups.
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() || strings.Contains(e.Name(), "bak") {
			t.Fatalf("legacy mode must not create project dirs or backups: %q", e.Name())
		}
	}
}
