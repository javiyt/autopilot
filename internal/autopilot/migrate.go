package autopilot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// legacyEntries are the durable per-project tree entries that, in a pre-#18
// single-project deployment, live at the state_dir root. After migration they
// live under <state_dir>/<project id>/. supervisor.lock is deliberately NOT in
// this list: the registry lock stays at the root (the Supervisor holds it to
// serialize migration), so it never collides with a per-project lock.
var legacyEntries = []string{"state.json", "artifacts", "worktrees", "sessions", "pi", "config-manual-reset.json"}

// migrateLegacy moves a pre-#18 root state tree into the single enabled
// project's directory (issue #19, AC-4). It is called by the Supervisor under
// the registry lock, after MkdirAll of the root. Rules:
//
//   - Legacy mode (no projects) is a no-op: the layout is unchanged (AC-9).
//   - No state.json at the root: nothing to migrate (no-op).
//   - Legacy state.json present and exactly one enabled project: back up
//     state.json byte-for-byte at the root, then move the legacy tree entries
//     into <root>/<id>/. Idempotent: once state.json has left the root the
//     next start finds nothing to move.
//   - Legacy state.json present but unparseable: explicit diagnostic, the file
//     is left in place, nothing is moved (AC-4b).
//   - Legacy state.json present with more than one enabled project: ownership
//     is ambiguous; refuse explicitly rather than guess (AC-4: explicit,
//     recoverable). Nothing is moved.
func migrateLegacy(cfg Config) error {
	if len(cfg.Projects) == 0 {
		return nil // legacy single-project: layout unchanged (AC-9)
	}
	root := cfg.StateDir
	legacyState := filepath.Join(root, "state.json")
	data, err := os.ReadFile(legacyState)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no legacy state at the root: nothing to migrate
		}
		return fmt.Errorf("cannot read legacy state.json at %s: %w", legacyState, err)
	}
	// Validate parseability before moving anything (AC-4b): a corrupt file is
	// left in place with an explicit diagnostic, never half-moved.
	var probe State
	if err := json.Unmarshal(data, &probe); err != nil {
		return fmt.Errorf("legacy state.json at %s is unreadable (%v); fix or remove it before multi-project migration; the file was left in place", legacyState, err)
	}
	enabled := enabledProjectIDs(cfg)
	if len(enabled) != 1 {
		return fmt.Errorf("legacy state.json at %s is ambiguous with %d enabled projects (%s); move it into the owning project's state dir by hand before starting the multi-project supervisor",
			legacyState, len(enabled), strings.Join(enabled, ", "))
	}
	id := enabled[0]
	target := filepath.Join(root, id)
	if err := os.MkdirAll(target, 0700); err != nil {
		return err
	}
	// Byte-for-byte backup at the root before any move (AC-4: recoverable).
	backup := filepath.Join(root, "state.json.bak-"+time.Now().UTC().Format("20060102T150405"))
	if err := atomicBytes(backup, data); err != nil {
		return fmt.Errorf("cannot back up legacy state.json to %s: %w", backup, err)
	}
	// Move each durable entry that exists at the root into the project dir.
	// A collision at the destination means the migration is not idempotent-safe
	// (a partially migrated or foreign tree): refuse, nothing else is moved.
	for _, name := range legacyEntries {
		src := filepath.Join(root, name)
		if _, err := os.Stat(src); os.IsNotExist(err) {
			continue
		}
		dst := filepath.Join(target, name)
		if _, err := os.Stat(dst); err == nil {
			return fmt.Errorf("cannot migrate %s: destination %s already exists", name, dst)
		}
		if err := os.Rename(src, dst); err != nil {
			return fmt.Errorf("cannot migrate %s to %s: %w", src, dst, err)
		}
	}
	// Manual-mode backup strays (backup-*.json) at the root belong to the
	// owning project too; move them as well (best-effort, non-fatal).
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasPrefix(name, "backup-") {
				continue
			}
			src := filepath.Join(root, name)
			dst := filepath.Join(target, name)
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			_ = os.Rename(src, dst)
		}
	}
	return nil
}
