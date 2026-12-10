package autopilot

// Issue #144: repository knowledge caching. Reuse VERIFIED repository
// knowledge across requests and phases without serving stale or
// unauthorized content. Bounded per-project metadata (module layout,
// build/test commands, symbol digests, conventions, evidence references)
// with provenance and revision/content hashes.
//
// Hard contracts:
//   - generated summaries are NEVER authoritative source code: the store
//     keeps digests and path references only — no raw source content — and
//     reads resolve content from the worktree at request time;
//   - repeated unchanged reads return a compact reference ONLY when the
//     current session can actually resolve the earlier content (entry
//     fresh against HEAD + file digest + config digest); stale or
//     cross-session lookups always return full current content;
//   - invalidation on worktree edits, base updates, instruction changes
//     and command/environment changes; old verification is NEVER proof
//     for a new diff;
//   - bounded retention and size, explicit refresh, project isolation,
//     no cross-repository sharing, no mandatory LLM refresh.
//
// Opt-in via knowledge_cache; default off keeps today's behaviour.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// KnowledgeCacheVersion pins the store schema. Unsupported versions are
// rejected, never guessed.
const KnowledgeCacheVersion = 1

// KnowledgeCacheConfig is the opt-in configuration (zero value = off).
type KnowledgeCacheConfig struct {
	Enabled bool `yaml:"enabled"`
	// Version pins the store schema (currently 1).
	Version int `yaml:"version"`
	// MaxEntries bounds stored entries (0 = 512).
	MaxEntries int `yaml:"max_entries"`
	// MaxBytes bounds the serialized store (0 = 2 MiB).
	MaxBytes int64 `yaml:"max_bytes"`
}

const (
	knowledgeCacheDefaultMaxEntries = 512
	knowledgeCacheDefaultMaxBytes   = 2 << 20
)

// ValidateKnowledgeCache rejects unsupported schemas.
func ValidateKnowledgeCache(cfg KnowledgeCacheConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.Version != KnowledgeCacheVersion {
		return fmt.Errorf("knowledge_cache: unsupported version %d (supported: %d)", cfg.Version, KnowledgeCacheVersion)
	}
	if cfg.MaxEntries < 0 {
		return fmt.Errorf("knowledge_cache: max_entries must not be negative")
	}
	if cfg.MaxBytes < 0 {
		return fmt.Errorf("knowledge_cache: max_bytes must not be negative")
	}
	return nil
}

// KnowledgeKind classifies an entry. Verification entries are explicitly
// non-portable: they are never proof for a different diff.
type KnowledgeKind string

const (
	KnowledgeLayout       KnowledgeKind = "module-layout"
	KnowledgeBuildCmd     KnowledgeKind = "build-command"
	KnowledgeTestCmd      KnowledgeKind = "test-command"
	KnowledgeSymbols      KnowledgeKind = "symbols"
	KnowledgeConventions  KnowledgeKind = "conventions"
	KnowledgeEvidenceRef  KnowledgeKind = "evidence-ref"
	KnowledgeVerification KnowledgeKind = "verification"
)

// KnowledgeEntry is bounded per-project metadata with provenance. Content
// fields hold DIGESTS and references only — never raw source text.
type KnowledgeEntry struct {
	// Key is stable per knowledge unit, e.g. "build:make check" or
	// "file:internal/autopilot/app.go".
	Key string `json:"key"`
	// Kind classifies the entry.
	Kind KnowledgeKind `json:"kind"`
	// Provenance is how the entry was produced: "repo-index", "command",
	// "manual", "config". Generated provenance is advisory, never
	// authoritative source code.
	Provenance string `json:"provenance"`
	// Revision is the HEAD SHA when the entry was recorded.
	Revision string `json:"revision"`
	// ContentDigest hashes the observed content (file bytes, command
	// output or command string).
	ContentDigest string `json:"content_digest"`
	// DiffDigest pins verification entries to the exact diff they verified.
	DiffDigest string `json:"diff_digest,omitempty"`
	// Ref points at the resolution source (worktree path, artifact path).
	Ref string `json:"ref,omitempty"`
	// ConfigDigest mixes in the relevant configuration so instruction or
	// environment changes invalidate dependent entries.
	ConfigDigest string `json:"config_digest"`
	// Session is the recording session; compact references are only
	// honored within the same session.
	Session string `json:"session"`
	// RecordedAt timestamps the entry (RFC3339).
	RecordedAt string `json:"recorded_at"`
	// Bytes is the payload size the entry replaces when a compact
	// reference is served (measurement only).
	Bytes int64 `json:"bytes"`
}

// KnowledgeStore is the persisted, bounded, project-scoped store.
type KnowledgeStore struct {
	Version int              `json:"version"`
	Entries []KnowledgeEntry `json:"entries"`
}

// KnowledgeStorePath is the per-project store file under the state dir
// (project isolation: never shared across repositories/projects).
func KnowledgeStorePath(cfg Config) string {
	return filepath.Join(cfg.StateDir, "knowledge.json")
}

func knowledgeDigest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// KnowledgeConfigDigest derives the configuration/instruction digest mixed
// into every entry: changes to prompts, tools or models invalidate.
func KnowledgeConfigDigest(cfg Config) string {
	return knowledgeDigest(
		fmt.Sprintf("%+v", cfg.Models),
		fmt.Sprintf("%+v", cfg.AllowedModels),
		fmt.Sprintf("%+v", cfg.CheckCommands),
		fmt.Sprintf("%+v", cfg.PromptOptimization),
		fmt.Sprintf("%+v", cfg.RepoIndex),
	)
}

// LoadKnowledgeStore reads the store; missing/corrupt = empty (never an
// implicit error path that blocks a stage — knowledge is advisory).
func LoadKnowledgeStore(cfg Config) KnowledgeStore {
	store := KnowledgeStore{Version: KnowledgeCacheVersion}
	data, err := os.ReadFile(KnowledgeStorePath(cfg))
	if err != nil {
		return store
	}
	if err := json.Unmarshal(data, &store); err != nil {
		return KnowledgeStore{Version: KnowledgeCacheVersion}
	}
	if store.Version != KnowledgeCacheVersion {
		return KnowledgeStore{Version: KnowledgeCacheVersion}
	}
	return store
}

// SaveKnowledgeStore atomically persists the bounded store.
func SaveKnowledgeStore(cfg Config, store KnowledgeStore) error {
	maxEntries := cfg.KnowledgeCache.MaxEntries
	if maxEntries <= 0 {
		maxEntries = knowledgeCacheDefaultMaxEntries
	}
	maxBytes := cfg.KnowledgeCache.MaxBytes
	if maxBytes <= 0 {
		maxBytes = knowledgeCacheDefaultMaxBytes
	}
	// Deterministic order + retention: newest recorded_at wins.
	entries := append([]KnowledgeEntry(nil), store.Entries...)
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].RecordedAt > entries[j].RecordedAt
	})
	if len(entries) > maxEntries {
		entries = entries[:maxEntries]
	}
	for len(entries) > 0 {
		data, err := json.Marshal(KnowledgeStore{Version: KnowledgeCacheVersion, Entries: entries})
		if err != nil {
			return err
		}
		if int64(len(data)) <= maxBytes || len(entries) <= 1 {
			if err := atomicBytes(KnowledgeStorePath(cfg), data); err != nil {
				return err
			}
			return nil
		}
		entries = entries[:len(entries)-1]
	}
	return atomicBytes(KnowledgeStorePath(cfg),
		[]byte(`{"version":1,"entries":[]}`))
}

// RecordKnowledge upserts one entry by key and persists the store.
func RecordKnowledge(cfg Config, entry KnowledgeEntry) error {
	if !cfg.KnowledgeCache.Enabled {
		return nil
	}
	entry.RecordedAt = nowPrefixCacheTime().Format(time.RFC3339)
	store := LoadKnowledgeStore(cfg)
	kept := store.Entries[:0]
	for _, e := range store.Entries {
		if e.Key != entry.Key {
			kept = append(kept, e)
		}
	}
	kept = append(kept, entry)
	return SaveKnowledgeStore(cfg, KnowledgeStore{Entries: kept})
}

// KnowledgeReadDecision is the outcome of a repeated-read check.
type KnowledgeReadDecision struct {
	// Compact=true means the payload may be replaced by Reference.
	Compact bool
	// Reference is the compact reference to serve (Compact only).
	Reference string
	// BytesSaved is the payload size the reference replaces.
	BytesSaved int64
	// Reason explains a non-compact decision (freshness/isolation rules).
	Reason string
}

// KnowledgeReadOrRecord implements the repeated-read contract:
//   - same session + entry fresh (HEAD, content digest, config digest all
//     match) + non-verification kind => serve a compact reference;
//   - anything else (new session, changed file, changed base, changed
//     config, verification entries) => full current content, and the entry
//     is refreshed so later same-session reads can reference it.
//
// Freshness inputs are supplied by the caller from the live worktree;
// this function never reads source content itself (no authority over code).
func KnowledgeReadOrRecord(cfg Config, session string, kind KnowledgeKind, key, revision, contentDigest, configDigest, ref string, payloadBytes int64) (KnowledgeReadDecision, KnowledgeEntry) {
	entry := KnowledgeEntry{
		Key: key, Kind: kind, Provenance: "command",
		Revision: revision, ContentDigest: contentDigest,
		ConfigDigest: configDigest, Ref: ref, Session: session,
		Bytes: payloadBytes,
	}
	if !cfg.KnowledgeCache.Enabled {
		return KnowledgeReadDecision{Reason: "disabled"}, entry
	}
	store := LoadKnowledgeStore(cfg)
	for _, prev := range store.Entries {
		if prev.Key != key {
			continue
		}
		switch {
		case prev.Revision != revision:
			// Base updated (HEAD moved): stale, full content.
		case prev.ContentDigest != contentDigest:
			// Worktree edited/renamed content: stale, full content.
		case prev.ConfigDigest != configDigest:
			// Instruction/command/config change: stale, full content.
		case prev.Session != session:
			// Fresh session: must retrieve necessary content itself
			// (AC: fresh review sessions inspect real code independently).
		case kind == KnowledgeVerification || prev.Kind == KnowledgeVerification:
			// Verification is never compacted into a reference; it is
			// diff-bound proof, resolved explicitly.
		default:
			return KnowledgeReadDecision{
				Compact:    true,
				Reference:  fmt.Sprintf("knowledge://%s@%.8s", key, contentDigest),
				BytesSaved: payloadBytes,
			}, entry
		}
		break
	}
	// No compact reference: record the fresh observation.
	_ = RecordKnowledge(cfg, entry)
	return KnowledgeReadDecision{Reason: "full-content"}, entry
}

// KnowledgeVerificationFresh reports whether a verification entry still
// proves anything for the current diff. Old verification is NEVER proof
// for a new diff: a mismatched DiffDigest invalidates unconditionally.
func KnowledgeVerificationFresh(entry KnowledgeEntry, currentDiffDigest string) bool {
	if entry.Kind != KnowledgeVerification {
		return false
	}
	return entry.DiffDigest != "" && entry.DiffDigest == currentDiffDigest
}

// KnowledgeCacheRefresh drops every entry that no longer matches the live
// digests (explicit refresh path; diagnostics count the drops).
func KnowledgeCacheRefresh(cfg Config, live map[string][3]string) (kept, dropped int) {
	store := LoadKnowledgeStore(cfg)
	var keptEntries []KnowledgeEntry
	for _, e := range store.Entries {
		liveSig, ok := live[e.Key]
		if !ok || liveSig[0] != e.Revision || liveSig[1] != e.ContentDigest || liveSig[2] != e.ConfigDigest {
			dropped++
			continue
		}
		keptEntries = append(keptEntries, e)
		kept++
	}
	if dropped > 0 {
		_ = SaveKnowledgeStore(cfg, KnowledgeStore{Entries: keptEntries})
	}
	return kept, dropped
}

// KnowledgeCacheDiagnostics renders doctor lines for the feature.
func KnowledgeCacheDiagnostics(cfg Config) []string {
	if !cfg.KnowledgeCache.Enabled {
		return []string{"knowledge-cache: disabled (default: no cross-phase read reuse)"}
	}
	store := LoadKnowledgeStore(cfg)
	maxEntries := cfg.KnowledgeCache.MaxEntries
	if maxEntries <= 0 {
		maxEntries = knowledgeCacheDefaultMaxEntries
	}
	return []string{fmt.Sprintf("knowledge-cache: enabled (schema v%d, entries %d/%d)",
		KnowledgeCacheVersion, len(store.Entries), maxEntries)}
}

// FormatKnowledgeCacheBenchmark renders the deterministic report: repeated
// unchanged reads vs full re-reads, with the invalidation matrix.
func FormatKnowledgeCacheBenchmark(session string) string {
	var b strings.Builder
	b.WriteString("Knowledge cache benchmark (issue #144)\n")
	payload := 4096 // bytes per re-read payload
	reads := []struct {
		label   string
		digest  string
		session string
	}{
		{"r1 initial read", "d1", session},
		{"r2 repeat unchanged (same session)", "d1", session},
		{"r3 repeat after worktree edit", "d2", session},
		{"r4 re-read after edit settled", "d2", session},
		{"r5 fresh review session", "d2", "review-session-2"},
	}
	benchCfg := testCfgForBenchmark()
	defer os.RemoveAll(benchCfg.StateDir)
	served, saved := 0, int64(0)
	for _, r := range reads {
		dec, _ := KnowledgeReadOrRecord(benchCfg, r.session, KnowledgeLayout,
			"file:demo.go", "rev-1", r.digest, "cfg-1", "demo.go", int64(payload))
		if dec.Compact {
			served++
			saved += dec.BytesSaved
			fmt.Fprintf(&b, "%-38s compact reference %s\n", r.label, dec.Reference)
		} else {
			fmt.Fprintf(&b, "%-38s full content (%s)\n", r.label, dec.Reason)
		}
	}
	fmt.Fprintf(&b, "compact references served: %d/%d; payload saved: %d bytes\n", served, len(reads), saved)
	b.WriteString("fresh sessions always resolve real content; verification entries stay diff-bound\n")
	return b.String()
}

// testCfgForBenchmark builds the in-memory config the benchmark runs
// against (a temp state dir keeps it hermetic and deterministic).
func testCfgForBenchmark() Config {
	dir, err := os.MkdirTemp("", "knowledge-bench")
	if err != nil {
		return Config{}
	}
	cfg := Config{StateDir: dir, KnowledgeCache: KnowledgeCacheConfig{Enabled: true, Version: KnowledgeCacheVersion}}
	return cfg
}
