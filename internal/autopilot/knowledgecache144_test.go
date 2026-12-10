package autopilot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func enabledKnowledgeConfig(dir string) Config {
	cfg := testConfig(dir)
	cfg.KnowledgeCache = KnowledgeCacheConfig{Enabled: true, Version: KnowledgeCacheVersion}
	return cfg
}

func TestKnowledgeCacheRepeatedReadContract(t *testing.T) {
	cfg := enabledKnowledgeConfig(t.TempDir())
	const session = "s1"
	// First read: full content recorded.
	dec, entry := KnowledgeReadOrRecord(cfg, session, KnowledgeLayout, "file:demo.go",
		"rev-1", "digest-1", "cfg-1", "demo.go", 4096)
	if dec.Compact {
		t.Fatal("first read must return full content")
	}
	if entry.Revision != "rev-1" || entry.ContentDigest != "digest-1" {
		t.Fatalf("entry provenance wrong: %+v", entry)
	}
	// Repeated unchanged read in the SAME session: compact reference.
	dec, _ = KnowledgeReadOrRecord(cfg, session, KnowledgeLayout, "file:demo.go",
		"rev-1", "digest-1", "cfg-1", "demo.go", 4096)
	if !dec.Compact || !strings.Contains(dec.Reference, "knowledge://file:demo.go@") {
		t.Fatalf("repeat read must be compact: %+v", dec)
	}
	if dec.BytesSaved != 4096 {
		t.Fatalf("bytes accounting wrong: %+v", dec)
	}
	// Changed content: full content again (changed file => current content).
	dec, _ = KnowledgeReadOrRecord(cfg, session, KnowledgeLayout, "file:demo.go",
		"rev-1", "digest-2", "cfg-1", "demo.go", 4096)
	if dec.Compact {
		t.Fatal("changed content must not be compacted")
	}
}

func TestKnowledgeCacheInvalidationMatrix(t *testing.T) {
	cfg := enabledKnowledgeConfig(t.TempDir())
	const session = "s1"
	seed := func(rev, digest, config string) {
		t.Helper()
		KnowledgeReadOrRecord(cfg, session, KnowledgeLayout, "file:x.go", rev, digest, config, "x.go", 100)
	}
	read := func(rev, digest, config, sess string) KnowledgeReadDecision {
		dec, _ := KnowledgeReadOrRecord(cfg, sess, KnowledgeLayout, "file:x.go", rev, digest, config, "x.go", 100)
		return dec
	}
	seed("rev-1", "d1", "cfg-1")
	if dec := read("rev-1", "d1", "cfg-1", session); !dec.Compact {
		t.Fatal("baseline repeat must be compact")
	}
	// Base update (HEAD moved).
	if dec := read("rev-2", "d1", "cfg-1", session); dec.Compact {
		t.Fatal("revision change must invalidate")
	}
	seed("rev-2", "d1", "cfg-1")
	// Worktree edit.
	if dec := read("rev-2", "d2", "cfg-1", session); dec.Compact {
		t.Fatal("content change must invalidate")
	}
	seed("rev-2", "d2", "cfg-1")
	// Instruction/config change.
	if dec := read("rev-2", "d2", "cfg-2", session); dec.Compact {
		t.Fatal("config change must invalidate")
	}
	seed("rev-2", "d2", "cfg-2")
	// Fresh session must resolve real content itself.
	if dec := read("rev-2", "d2", "cfg-2", "review-2"); dec.Compact {
		t.Fatal("fresh session must never reuse a compact reference")
	}
}

func TestKnowledgeCacheVerificationNeverPortable(t *testing.T) {
	cfg := enabledKnowledgeConfig(t.TempDir())
	entry := KnowledgeEntry{
		Key: "verify:ci", Kind: KnowledgeVerification, Revision: "rev-1",
		ContentDigest: "d1", ConfigDigest: "cfg-1", Session: "s1", DiffDigest: "diff-A",
	}
	if KnowledgeVerificationFresh(entry, "diff-A") != true {
		t.Fatal("matching diff must verify")
	}
	if KnowledgeVerificationFresh(entry, "diff-B") {
		t.Fatal("old verification must NEVER prove a new diff")
	}
	// Verification entries are never compacted into references.
	KnowledgeReadOrRecord(cfg, "s1", KnowledgeVerification, "verify:x", "rev-1", "d1", "cfg-1", "", 10)
	dec, _ := KnowledgeReadOrRecord(cfg, "s1", KnowledgeVerification, "verify:x", "rev-1", "d1", "cfg-1", "", 10)
	if dec.Compact {
		t.Fatal("verification must never be a compact reference")
	}
}

func TestKnowledgeCacheRestartAndIsolation(t *testing.T) {
	dir := t.TempDir()
	cfg := enabledKnowledgeConfig(dir)
	KnowledgeReadOrRecord(cfg, "s1", KnowledgeLayout, "file:a.go", "rev-1", "d1", "cfg-1", "a.go", 100)
	// Restart: reload the persisted store; same session repeat stays compact.
	reloaded := LoadKnowledgeStore(cfg)
	if len(reloaded.Entries) != 1 {
		t.Fatalf("store must persist across restarts: %+v", reloaded)
	}
	dec, _ := KnowledgeReadOrRecord(cfg, "s1", KnowledgeLayout, "file:a.go", "rev-1", "d1", "cfg-1", "a.go", 100)
	if !dec.Compact {
		t.Fatal("post-restart same-session repeat must be compact")
	}
	// Project isolation: a different state dir sees an empty store.
	other := enabledKnowledgeConfig(t.TempDir())
	if store := LoadKnowledgeStore(other); len(store.Entries) != 0 {
		t.Fatal("no cross-project knowledge sharing")
	}
	// The store never contains raw source content: only digests/refs.
	data, _ := os.ReadFile(KnowledgeStorePath(cfg))
	if strings.Contains(string(data), "package ") || strings.Contains(string(data), "func ") {
		t.Fatal("knowledge store must never hold raw source content")
	}
	var check map[string]any
	if err := json.Unmarshal(data, &check); err != nil {
		t.Fatal(err)
	}
}

func TestKnowledgeCacheBoundedStorage(t *testing.T) {
	cfg := enabledKnowledgeConfig(t.TempDir())
	cfg.KnowledgeCache.MaxEntries = 3
	for i := 0; i < 6; i++ {
		KnowledgeReadOrRecord(cfg, "s1", KnowledgeLayout, "file:"+string(rune('a'+i))+".go",
			"rev-1", "d", "cfg-1", "", 10)
	}
	store := LoadKnowledgeStore(cfg)
	if len(store.Entries) != 3 {
		t.Fatalf("max_entries bound violated: %d", len(store.Entries))
	}
	// Corrupt store degrades to empty, never blocks.
	if err := os.WriteFile(KnowledgeStorePath(cfg), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if store := LoadKnowledgeStore(cfg); len(store.Entries) != 0 {
		t.Fatal("corrupt store must degrade to empty")
	}
	// Unsupported version degrades to empty.
	cfg.KnowledgeCache.Version = 99
	if err := ValidateKnowledgeCache(cfg.KnowledgeCache); err == nil {
		t.Fatal("unsupported version must be rejected")
	}
}

func TestKnowledgeCacheRefreshAndDiagnostics(t *testing.T) {
	cfg := enabledKnowledgeConfig(t.TempDir())
	KnowledgeReadOrRecord(cfg, "s1", KnowledgeLayout, "file:a.go", "rev-1", "d1", "cfg-1", "a.go", 100)
	KnowledgeReadOrRecord(cfg, "s1", KnowledgeLayout, "file:b.go", "rev-1", "d1", "cfg-1", "b.go", 100)
	kept, dropped := KnowledgeCacheRefresh(cfg, map[string][3]string{
		"file:a.go": {"rev-1", "d1", "cfg-1"}, // live
		// file:b.go missing => dropped
	})
	if kept != 1 || dropped != 1 {
		t.Fatalf("refresh wrong: kept=%d dropped=%d", kept, dropped)
	}
	lines := KnowledgeCacheDiagnostics(cfg)
	if len(lines) == 0 || !strings.Contains(lines[0], "enabled") {
		t.Fatalf("diagnostics wrong: %v", lines)
	}
	off := testConfig(t.TempDir())
	if !strings.Contains(KnowledgeCacheDiagnostics(off)[0], "disabled") {
		t.Fatal("disabled diagnostics wrong")
	}
}

func TestKnowledgeCacheBenchmarkDeterministic(t *testing.T) {
	a := FormatKnowledgeCacheBenchmark("bench")
	b := FormatKnowledgeCacheBenchmark("bench")
	if a != b {
		t.Fatal("benchmark must be deterministic")
	}
	if !strings.Contains(a, "compact reference") || !strings.Contains(a, "full content") {
		t.Fatalf("benchmark must show both paths:\n%s", a)
	}
	if !strings.Contains(a, "fresh sessions always resolve real content") {
		t.Fatal("benchmark must state the fresh-session contract")
	}
}

func TestKnowledgeCacheDisabledNoWrites(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir) // disabled
	KnowledgeReadOrRecord(cfg, "s1", KnowledgeLayout, "file:a.go", "rev-1", "d1", "cfg-1", "a.go", 100)
	if _, err := os.Stat(filepath.Join(dir, "state", "knowledge.json")); !os.IsNotExist(err) {
		if _, err := os.Stat(KnowledgeStorePath(cfg)); !os.IsNotExist(err) {
			t.Fatal("disabled knowledge cache must not write a store")
		}
	}
}
