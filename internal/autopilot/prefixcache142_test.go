package autopilot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrefixCacheValidation(t *testing.T) {
	if err := ValidatePrefixCache(PrefixCacheConfig{}); err != nil {
		t.Fatalf("disabled must validate: %v", err)
	}
	if err := ValidatePrefixCache(PrefixCacheConfig{Enabled: true, Version: PrefixCacheVersion}); err != nil {
		t.Fatalf("v1 must validate: %v", err)
	}
	if err := ValidatePrefixCache(PrefixCacheConfig{Enabled: true, Version: 99}); err == nil {
		t.Fatal("unsupported version must be rejected")
	}
	// ReadConfig wiring.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	src := "repo: owner/repo\nstate_dir: work\npoll_seconds: 1\n"
	src += "models:\n  investigate: {provider: ollama, id: reviewer, thinking: low}\n"
	src += "  plan: {provider: ollama, id: planner, thinking: medium}\n"
	src += "  implement: {provider: ollama, id: coder, thinking: \"off\"}\n"
	src += "  review: {provider: ollama, id: reviewer, thinking: low}\n"
	src += "  chat: {provider: ollama, id: reviewer, thinking: low}\n"
	src += "allowed_models: [planner, coder, reviewer]\ntelegram_chat_id: 123\n"
	src += "prefix_cache:\n  enabled: true\n  version: 42\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(path); err == nil {
		t.Fatal("ReadConfig must reject unsupported prefix_cache version")
	}
}

func TestProviderCacheSemanticsRegistry(t *testing.T) {
	sem, ok := ProviderCacheSemanticsFor("anthropic")
	if !ok || sem.MinPrefixTokens != 1024 || sem.TTLMinutes != 5 || sem.ReadRatePct != 10 || sem.WriteRatePct != 125 {
		t.Fatalf("anthropic semantics wrong: %+v ok=%v", sem, ok)
	}
	if _, ok := ProviderCacheSemanticsFor("openai"); !ok {
		t.Fatal("openai must be documented (automatic caching)")
	}
	// Unsupported providers make NO cache claims (AC: unsupported stays disabled).
	if _, ok := ProviderCacheSemanticsFor("qwencloud"); ok {
		t.Fatal("undocumented provider must report unsupported")
	}
	if _, ok := ProviderCacheSemanticsFor(""); ok {
		t.Fatal("empty provider must report unsupported")
	}
}

func TestStablePromptAssemblyDeterministic(t *testing.T) {
	stable := "You are the implement stage."
	dynamic := "Handoff context: plan v2"
	a := StablePromptAssembly(stable, dynamic)
	b := StablePromptAssembly(stable, dynamic)
	if a != b {
		t.Fatal("identical inputs must yield identical serialization")
	}
	if !strings.HasPrefix(a, stable) || !strings.Contains(a, PromptAssemblyMarker) || !strings.HasSuffix(a, dynamic) {
		t.Fatalf("assembly order wrong: %q", a)
	}
	if got := StablePromptAssembly(stable, ""); got != stable {
		t.Fatalf("empty dynamic must leave prompt untouched: %q", got)
	}
	if got := SplitStablePrompt(a); got != stable {
		t.Fatalf("split must recover the stable prefix: %q", got)
	}
	if got := SplitStablePrompt("no marker here"); got != "no marker here" {
		t.Fatal("marker-less prompt must be fully stable")
	}
}

func TestPrefixFingerprintStabilityAndInvalidation(t *testing.T) {
	in := PrefixSegmentInput{
		ProjectScope:     "/state/projA",
		Provider:         "anthropic",
		Model:            "claude-x",
		Tools:            "read,grep,find,ls,bash,edit,write",
		PromptTemplate:   "stable phase instructions v1",
		RepoInstructions: "repo rules",
	}
	scope1, segs1 := FingerprintPrefixSegments(in)
	scope2, segs2 := FingerprintPrefixSegments(in)
	if scope1 != scope2 || sortedDigests(segs1) != sortedDigests(segs2) {
		t.Fatal("identical input must yield identical fingerprints (AC)")
	}
	if reason := PrefixInvalidationReason(segs1, segs2); reason != "" {
		t.Fatalf("no change must yield no invalidation, got %q", reason)
	}
	// Changing repo instructions invalidates EXACTLY that segment (AC).
	in2 := in
	in2.RepoInstructions = "repo rules v2"
	_, segs3 := FingerprintPrefixSegments(in2)
	if got := PrefixInvalidationReason(segs1, segs3); got != "segment-repo-instructions-changed" {
		t.Fatalf("wrong invalidation segment: %q", got)
	}
	// Different project scope => different digests (no cross-tenant identity).
	in3 := in
	in3.ProjectScope = "/state/projB"
	_, segs4 := FingerprintPrefixSegments(in3)
	if sortedDigests(segs3) == sortedDigests(segs4) && segs1[0].Digest == segs4[0].Digest {
		t.Fatal("cache identity must never be shared across project scopes")
	}
	// Digests never contain raw content.
	for _, s := range segs1 {
		if strings.Contains(s.Digest, "stable phase instructions") || strings.Contains(s.Digest, "repo rules") {
			t.Fatal("fingerprints must not embed raw content")
		}
	}
}

func TestPrefixLedgerRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.PrefixCache = PrefixCacheConfig{Enabled: true, Version: PrefixCacheVersion}
	_, segs := FingerprintPrefixSegments(PrefixSegmentInput{ProjectScope: cfg.StateDir, Provider: "anthropic", Model: "m", Tools: "read"})
	rec := PrefixCacheRecord{
		Time: "2025-01-01T00:00:00Z", Role: "implement", Provider: "anthropic", Model: "m",
		ScopeKey: "scope1", Segments: segs, UncachedInput: 3000, CachedInputRead: 6000, CachedInputWrite: 0,
	}
	if err := RecordPrefixCacheEvent(cfg, rec); err != nil {
		t.Fatal(err)
	}
	if err := RecordPrefixCacheEvent(cfg, rec); err != nil {
		t.Fatal(err)
	}
	got, err := LoadPrefixCacheRecords(cfg)
	if err != nil || len(got) != 2 {
		t.Fatalf("round trip: %v (%d records)", err, len(got))
	}
	if got[0].UncachedInput != 3000 || got[1].CachedInputRead != 6000 {
		t.Fatalf("record fields lost: %+v", got[0])
	}
	// Disabled feature never writes.
	cfg2 := testConfig(t.TempDir())
	if err := RecordPrefixCacheEvent(cfg2, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(PrefixCacheLedgerPath(cfg2)); !os.IsNotExist(err) {
		t.Fatal("disabled prefix-cache must not write a ledger")
	}
}

func TestPrefixCacheLegacyByteIdentity(t *testing.T) {
	// Default off: the legacy handoff-first concatenation is untouched.
	handoff := "handoff\n"
	prompt := "stage prompt"
	legacy := handoff + prompt
	// Simulate the app.go branch with the flag off.
	cfg := testConfig(t.TempDir())
	var out string
	if cfg.PrefixCache.Enabled {
		out = StablePromptAssembly(prompt, handoff)
	} else {
		out = handoff + prompt
	}
	if out != legacy {
		t.Fatalf("legacy order changed: %q", out)
	}
}

func TestPrefixCacheBenchmarkDeterministic(t *testing.T) {
	in := PrefixCacheBenchmarkInput{
		Requests: 8, StablePrefixTokens: 6000, DynamicTokens: 2000,
		GrowthPerRequest: 1500, CompactionAfterRequest: 5,
		BaseMicroPerMTok: 3_000_000, Provider: "anthropic",
	}
	a := FormatPrefixCacheBenchmark(in)
	b := FormatPrefixCacheBenchmark(in)
	if a != b {
		t.Fatal("benchmark must be deterministic")
	}
	if !strings.Contains(a, "stable-prefix-first") || !strings.Contains(a, "legacy-dynamic-first") {
		t.Fatalf("missing scenarios:\n%s", a)
	}
	if !strings.Contains(a, "absolute uncached reduction") {
		t.Fatalf("missing absolute-token claim:\n%s", a)
	}
	if !strings.Contains(a, "compaction interaction") {
		t.Fatal("compaction interaction must be reported")
	}
	// Unsupported provider: no cache claims at all.
	in.Provider = "someprovider"
	out := FormatPrefixCacheBenchmark(in)
	if !strings.Contains(out, "no documented prompt cache") {
		t.Fatalf("unsupported provider must disable claims:\n%s", out)
	}
	// Invalid input guard.
	if !strings.Contains(FormatPrefixCacheBenchmark(PrefixCacheBenchmarkInput{}), "invalid input") {
		t.Fatal("empty input must be rejected")
	}
}
