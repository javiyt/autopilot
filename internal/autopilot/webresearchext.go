package autopilot

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Supervisor-generated web_research entry (issue #49, AC-2/AC-3).
//
// Unlike the web_search extension (#7) — which is a JS package npm-installed
// into the agent directory — the web_research entry is generated IN-TREE by
// the supervisor: the JS source is embedded in the Go binary (go:embed),
// there is no npm fetch, no network, and no global ~/.pi access. The entry
// lands under the SAME managed agent directory as web_search, with a
// hash-pinned manifest (webresearch.json), tamper detection (purge + fail
// closed), and byte-identical regeneration.

//go:embed embedded/webresearch.js
var webResearchEntryJS []byte

const (
	webResearchExtDirName    = "pi-webresearch"
	webResearchManifestName  = "webresearch.json"
	webResearchBuiltinSource = "builtin-v1"
)

// webResearchManifest pins the generated entry tree.
type webResearchManifest struct {
	Source      string `json:"source"`
	SHA256      string `json:"sha256"`
	Entry       string `json:"entry"`
	InstalledAt string `json:"installed_at"`
}

// webResearchPaths returns the manifest and entry locations inside the
// managed agent directory (same root as the web_search extension, distinct
// entry so the two features coexist without cross-interference).
func webResearchPaths(cfg Config) (manifestPath, entryDir string) {
	agentDir, _ := ManagedPiDirs(cfg)
	manifestPath = filepath.Join(agentDir, webResearchManifestName)
	entryDir = filepath.Join(agentDir, "extensions", webResearchExtDirName)
	return manifestPath, entryDir
}

// webResearchEntryHash is the deterministic hash of the generated entry tree
// (the single index.js file), computed from the embedded source with the
// SAME algorithm as hashDir.
func webResearchEntryHash() string {
	fileHash := sha256.Sum256(webResearchEntryJS)
	entries := []string{"index.js\x00file\x00" + hex.EncodeToString(fileHash[:])}
	sort.Strings(entries)
	sum := sha256.New()
	for _, e := range entries {
		sum.Write([]byte(e))
		sum.Write([]byte("\n"))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// purgeWebResearch removes the generated entry directory and manifest (and
// any .bak) so a disabled or failed sync leaves no extension code in the
// managed agent dir (mirrors purgeWebSearch).
func purgeWebResearch(manifestPath, entryDir string) {
	_ = os.RemoveAll(entryDir)
	_ = os.Remove(manifestPath)
	_ = os.Remove(manifestPath + ".bak")
}

// webResearchEntry verifies the generated entry and returns its path. It
// fails closed (AC-3): a missing, mismatched, or tampered entry never falls
// back to a global or npm path — the stage errors instead.
func webResearchEntry(cfg Config) (string, error) {
	manifestPath, entryDir := webResearchPaths(cfg)
	expected := webResearchEntryHash()

	var manifest webResearchManifest
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", fmt.Errorf("web research manifest missing (%s): run ./pi-autopilot setup", manifestPath)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", fmt.Errorf("web research manifest unreadable (%s): run ./pi-autopilot setup", manifestPath)
	}
	if manifest.Source != webResearchBuiltinSource || manifest.SHA256 != expected {
		return "", fmt.Errorf("web research manifest mismatch (source=%s): run ./pi-autopilot setup", manifest.Source)
	}
	h, err := hashDir(entryDir)
	if err != nil {
		purgeWebResearch(manifestPath, entryDir)
		return "", fmt.Errorf("web research entry tampered — purged (re-run ./pi-autopilot setup)")
	}
	if h != expected {
		purgeWebResearch(manifestPath, entryDir)
		return "", fmt.Errorf("web research entry tampered — purged (re-run ./pi-autopilot setup)")
	}
	return entryDir, nil
}

// SyncWebResearchEntry writes (or purges) the generated entry under the
// managed agent directory. Pure local file operations: no npm, no network.
// Idempotent: a verified entry is left byte-identical (no writes).
//   - disabled: purges a stale entry + manifest;
//   - enabled + manifest matches + on-disk hash verifies: no-op;
//   - enabled + matching manifest but tampered/missing content: purge + error
//     (fail closed, no silent fallback);
//   - enabled + missing/stale manifest: regenerate from the embedded source,
//     verify the hash (mismatch ⇒ purge + error), write the manifest.
func SyncWebResearchEntry(cfg Config) error {
	manifestPath, entryDir := webResearchPaths(cfg)
	if !cfg.WebResearch.Enabled {
		purgeWebResearch(manifestPath, entryDir)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(entryDir), 0700); err != nil {
		return err
	}
	expected := webResearchEntryHash()

	var manifest webResearchManifest
	if data, err := os.ReadFile(manifestPath); err == nil {
		_ = json.Unmarshal(data, &manifest)
	}
	if manifest.Source == webResearchBuiltinSource && manifest.SHA256 == expected {
		if h, err := hashDir(entryDir); err == nil && h == expected {
			return nil // verified idempotent path: nothing written
		}
		// The manifest claims a verified install but the content no longer
		// matches (tamper or loss): fail closed and purge.
		purgeWebResearch(manifestPath, entryDir)
		return errors.New("web research entry integrity check failed: generated content no longer matches the pinned hash; purged — re-run ./pi-autopilot setup")
	}

	// Regenerate from the embedded source.
	purgeWebResearch(manifestPath, entryDir)
	if err := os.MkdirAll(entryDir, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(entryDir, "index.js"), webResearchEntryJS, 0o600); err != nil {
		purgeWebResearch(manifestPath, entryDir)
		return err
	}
	h, err := hashDir(entryDir)
	if err != nil || h != expected {
		purgeWebResearch(manifestPath, entryDir)
		return fmt.Errorf("web research entry hash mismatch after write (%v)", err)
	}
	m := webResearchManifest{
		Source:      webResearchBuiltinSource,
		SHA256:      h,
		Entry:       entryDir,
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if existing, err := os.ReadFile(manifestPath); err == nil && len(existing) > 0 {
		if err := atomicBytes(manifestPath+".bak", existing); err != nil {
			return fmt.Errorf("backup previous %s: %w", webResearchManifestName, err)
		}
	}
	if err := atomicBytes(manifestPath, data); err != nil {
		return fmt.Errorf("write %s: %w", webResearchManifestName, err)
	}
	return nil
}
