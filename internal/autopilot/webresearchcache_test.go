package autopilot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cacheBase is a fixed fake-clock origin for the cache tests (issue #61).
var cacheBase = time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

// cacheForTest builds a cache on the given fake clock with the given bounds
// and project id; stateDir "" = in-memory only, otherwise the durable file
// sits at <stateDir>/webresearch/cache/cache.json (the router layout).
func cacheForTest(t *testing.T, clock *fakeClock, projectID string, ttl, maxEntries, maxBytes int, stateDir string) (*ResearchResultCache, string) {
	t.Helper()
	statePath := ""
	if stateDir != "" {
		if err := os.MkdirAll(filepath.Join(stateDir, "webresearch", "cache"), 0o700); err != nil {
			t.Fatal(err)
		}
		statePath = webResearchCacheStatePath(stateDir)
	}
	c := NewResearchResultCache(WebResearchCache{TTLSeconds: ttl, MaxEntries: maxEntries, MaxBytes: maxBytes}, projectID, statePath, clock)
	return c, statePath
}

func hitSlice(h SearchHit) []SearchHit { return []SearchHit{h} }

// TestCacheKeyNormalization pins the AC-12 normalization: queries are
// lowercased/trimmed; URLs are reduced to scheme://host/path with sorted
// params and no fragment; scheme/host case-insensitive; action, provider
// and project scope are all part of the key.
func TestCacheKeyNormalization(t *testing.T) {
	clock := newFakeClock(cacheBase)
	c := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", "", clock)

	key := func(a researchCacheAction, p, v string) string { return c.key(a, p, v) }

	if key(researchCacheSearch, "searxng", "  Hello World  ") != key(researchCacheSearch, "searxng", "hello world") {
		t.Error("search keys must be lowercase/trimmed")
	}
	if key(researchCacheFetch, "fetch", "https://e.example/p?a=1#frag") != key(researchCacheFetch, "fetch", "https://e.example/p?a=1") {
		t.Error("fragment must not change the fetch key")
	}
	if key(researchCacheFetch, "fetch", "https://e.example/p?b=2&a=1") != key(researchCacheFetch, "fetch", "https://e.example/p?a=1&b=2") {
		t.Error("query param ORDER must not change the fetch key")
	}
	if key(researchCacheFetch, "fetch", "HTTPS://E.example/P") != key(researchCacheFetch, "fetch", "https://e.example/P") {
		t.Error("scheme/host case must not change the fetch key")
	}
	// Meaningful distinctions must survive normalization.
	if key(researchCacheSearch, "searxng", "Hello") == key(researchCacheSearch, "searxng", "World") {
		t.Error("different queries must have different keys")
	}
	if key(researchCacheSearch, "searxng", "q") == key(researchCacheSearch, "4get", "q") {
		t.Error("provider must be part of the key")
	}
	if key(researchCacheSearch, "searxng", "x") == key(researchCacheFetch, "fetch", "x") {
		t.Error("action must be part of the key")
	}
	// Project scope: the same request under different project ids must hash apart.
	other := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "other-proj", "", clock)
	if c.key(researchCacheSearch, "searxng", "q") == other.key(researchCacheSearch, "searxng", "q") {
		t.Error("project scope must be part of the key")
	}
}

// TestCacheTTLExpiry pins AC-1: entries live until the TTL elapses on the
// clock, exactly at the boundary included (>= semantics).
func TestCacheTTLExpiry(t *testing.T) {
	clock := newFakeClock(cacheBase)
	c, _ := cacheForTest(t, clock, "proj", 300, 10, 1<<20, "")
	hits := hitSlice(SearchHit{URL: "https://hit.example"})
	if !c.StoreSearch("searxng", "q", hits) {
		t.Fatal("store must succeed")
	}
	if _, ok := c.GetSearch([]string{"searxng"}, "q"); !ok {
		t.Fatal("entry must be live immediately")
	}
	clock.Advance(299 * time.Second)
	if _, ok := c.GetSearch([]string{"searxng"}, "q"); !ok {
		t.Fatal("entry must be live just before the TTL")
	}
	clock.Advance(2 * time.Second) // 301s > 300s TTL
	if _, ok := c.GetSearch([]string{"searxng"}, "q"); ok {
		t.Fatal("entry must be expired after the TTL")
	}
	// Boundary: exactly TTL elapsed = expired (>=).
	clk2 := newFakeClock(cacheBase)
	c2 := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", "", clk2)
	c2.StoreSearch("searxng", "q", hits)
	clk2.Advance(300 * time.Second)
	if _, ok := c2.GetSearch([]string{"searxng"}, "q"); ok {
		t.Fatal("entry must be expired at exactly the TTL boundary")
	}
}

// TestCacheMaxEntriesEviction pins AC-3 (count bound): overflow evicts the
// least-recently-used entry; ties break by key sort (smallest key loses).
func TestCacheMaxEntriesEviction(t *testing.T) {
	clk := newFakeClock(cacheBase)
	c, _ := cacheForTest(t, clk, "proj", 3600, 3, 1<<20, "")
	hits := hitSlice(SearchHit{URL: "https://a.example"})
	if !c.StoreSearch("searxng", "alpha", hits) {
		t.Fatal("store 1")
	}
	clk.Advance(10 * time.Second)
	if !c.StoreSearch("searxng", "beta", hits) {
		t.Fatal("store 2")
	}
	clk.Advance(10 * time.Second)
	if !c.StoreSearch("searxng", "gamma", hits) {
		t.Fatal("store 3")
	}
	// Touch alpha (most recent now): the next store must evict beta (the
	// oldest last-access).
	clk.Advance(10 * time.Second)
	if _, ok := c.GetSearch([]string{"searxng"}, "alpha"); !ok {
		t.Fatal("alpha must be live before the 4th store")
	}
	clk.Advance(10 * time.Second)
	if !c.StoreSearch("searxng", "delta", hits) {
		t.Fatal("store 4")
	}
	if _, ok := c.GetSearch([]string{"searxng"}, "beta"); ok {
		t.Error("beta must have been evicted (LRU)")
	}
	for _, q := range []string{"alpha", "gamma", "delta"} {
		if _, ok := c.GetSearch([]string{"searxng"}, q); !ok {
			t.Errorf("%s must still be cached", q)
		}
	}

	// Tie-break: two entries with identical last-access — the smallest
	// digest key is evicted first.
	clk2 := newFakeClock(cacheBase)
	c2, _ := cacheForTest(t, clk2, "proj", 3600, 1, 1<<20, "")
	c2.StoreSearch("searxng", "alpha", hits)
	c2.StoreSearch("searxng", "beta", hits) // same clock: tied last-access
	ka := c2.key(researchCacheSearch, "searxng", "alpha")
	kb := c2.key(researchCacheSearch, "searxng", "beta")
	if ka == kb {
		t.Fatal("digest keys must differ")
	}
	c2.mu.RLock()
	_, aOk := c2.entries[ka]
	_, bOk := c2.entries[kb]
	c2.mu.RUnlock()
	if ka < kb {
		if aOk {
			t.Error("tie eviction must drop the smallest key")
		}
		if !bOk {
			t.Error("the larger key must survive the tie")
		}
	} else {
		if bOk {
			t.Error("tie eviction must drop the smallest key")
		}
		if !aOk {
			t.Error("the larger key must survive the tie")
		}
	}
}

// TestCacheMaxBytesEviction pins AC-3 (byte bound): total payload (plus the
// per-entry metadata allowance) is bounded by max_bytes, and a single
// oversized entry is rejected at store time.
func TestCacheMaxBytesEviction(t *testing.T) {
	clk := newFakeClock(cacheBase)
	hits := hitSlice(SearchHit{URL: "https://a.example", Title: strings.Repeat("x", 500)})
	pl, err := json.Marshal(researchCacheData{Hits: hits})
	if err != nil {
		t.Fatal(err)
	}
	entrySize := len(pl) + researchCacheEntryOverhead
	// max_bytes fits exactly 3 entries of this size.
	c, _ := cacheForTest(t, clk, "proj", 3600, 1000, 3*entrySize, "")
	if !c.StoreSearch("searxng", "alpha", hits) {
		t.Fatal("store 1")
	}
	clk.Advance(time.Second)
	if !c.StoreSearch("searxng", "beta", hits) {
		t.Fatal("store 2")
	}
	clk.Advance(time.Second)
	if !c.StoreSearch("searxng", "gamma", hits) {
		t.Fatal("store 3")
	}
	clk.Advance(time.Second)
	if !c.StoreSearch("searxng", "delta", hits) {
		t.Fatal("store 4 — eviction must make room")
	}
	c.mu.RLock()
	total := c.totalBytes
	count := len(c.entries)
	c.mu.RUnlock()
	if count > 3 || total > 3*entrySize {
		t.Errorf("byte bound violated: entries=%d total=%d (limit %d)", count, total, 3*entrySize)
	}
	if _, ok := c.GetSearch([]string{"searxng"}, "alpha"); ok {
		t.Error("oldest entry must be evicted under the byte bound")
	}
	if _, ok := c.GetSearch([]string{"searxng"}, "delta"); !ok {
		t.Error("newest entry must be present")
	}

	// Oversized single entry: rejected, never cached.
	clk2 := newFakeClock(cacheBase)
	c2, _ := cacheForTest(t, clk2, "proj", 3600, 100, 1024, "") // 1 KiB bound
	big := hitSlice(SearchHit{URL: "https://big.example", Snippet: strings.Repeat("y", 4096)})
	if c2.StoreSearch("searxng", "huge", big) {
		t.Error("an entry larger than max_bytes must be rejected")
	}
	if _, ok := c2.GetSearch([]string{"searxng"}, "huge"); ok {
		t.Error("oversized entry must not be cached")
	}
}

// TestCacheNeverStoresNon2xx pins AC-2: fetch entries are stored ONLY for
// 2xx documents — auth failures (401/403) and other non-2xx responses are
// rejected at the store API (defense in depth), while empty-but-successful
// search results ARE cached (issue #53).
func TestCacheNeverStoresNon2xx(t *testing.T) {
	clk := newFakeClock(cacheBase)
	c, _ := cacheForTest(t, clk, "proj", 300, 10, 1<<20, "")
	mkDoc := func(code int) *FetchedDocument {
		return &FetchedDocument{URL: "https://d.example", Text: "body", StatusCode: code}
	}
	if c.StoreFetch("https://d.example", mkDoc(500)) {
		t.Error("500 must never be cached")
	}
	if c.StoreFetch("https://d.example", mkDoc(401)) {
		t.Error("401 (auth failure) must never be cached")
	}
	if c.StoreFetch("https://d.example", mkDoc(403)) {
		t.Error("403 (auth failure) must never be cached")
	}
	if c.StoreFetch("https://d.example", mkDoc(0)) {
		t.Error("network-failure shape (no status) must never be cached")
	}
	if c.StoreFetch("https://d.example", nil) {
		t.Error("nil doc must never be cached")
	}
	for _, code := range []int{200, 204, 299} {
		if !c.StoreFetch("https://d.example", mkDoc(code)) {
			t.Errorf("%d must be cached", code)
		}
	}
	if !c.StoreSearch("searxng", "q", nil) { // empty hits = success (issue #53)
		t.Error("an empty (but successful) hit list must be cached")
	}
}

// TestCachePersistenceAcrossInvocations pins AC-1/AC-4: the durable file
// survives between independent cache instances (invocations), preserves
// stored_at provenance, drops already-expired entries at load, and a
// missing file loads as an empty cache.
func TestCachePersistenceAcrossInvocations(t *testing.T) {
	dir := t.TempDir()
	statePath := webResearchCacheStatePath(dir)

	clk1 := newFakeClock(cacheBase)
	c1, _ := cacheForTest(t, clk1, "proj", 300, 10, 1<<20, dir)
	hits := hitSlice(SearchHit{URL: "https://persist.example", Title: "p"})
	if !c1.StoreSearch("searxng", "persist me", hits) {
		t.Fatal("store must succeed")
	}
	if !c1.StoreFetch("https://p.example?b=2&a=1", &FetchedDocument{URL: "https://p.example", Text: "doc", StatusCode: 200}) {
		t.Fatal("fetch store must succeed")
	}

	// Second invocation: within the TTL — both entries must be live and the
	// original stored_at must be preserved (cache-hit provenance).
	clk2 := newFakeClock(cacheBase.Add(60 * time.Second))
	c2 := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", statePath, clk2)
	e, ok := c2.GetSearch([]string{"searxng"}, "persist me")
	if !ok {
		t.Fatal("search entry must survive across invocations")
	}
	if !e.StoredAt.Equal(cacheBase) {
		t.Errorf("stored_at must be preserved across invocations: %v", e.StoredAt)
	}
	var data researchCacheData
	if err := json.Unmarshal(e.Data, &data); err != nil || len(data.Hits) != 1 || data.Hits[0].URL != "https://persist.example" {
		t.Fatalf("payload must survive intact: %+v err=%v", data, err)
	}
	// URL normalization: the stored key was normalized (params sorted), so
	// an equivalent URL must hit.
	if _, ok := c2.GetFetch("https://p.example?a=1&b=2#frag"); !ok {
		t.Fatal("fetch entry must be retrievable via a normalized-equivalent URL")
	}

	// Third invocation: past the TTL — entries expired at load.
	clk3 := newFakeClock(cacheBase.Add(400 * time.Second))
	c3 := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", statePath, clk3)
	if _, ok := c3.GetSearch([]string{"searxng"}, "persist me"); ok {
		t.Error("expired entries must not load")
	}
	if _, ok := c3.GetFetch("https://p.example"); ok {
		t.Error("expired fetch entries must not load")
	}

	// Missing file: empty cache, no error.
	clk4 := newFakeClock(cacheBase)
	c4 := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", filepath.Join(t.TempDir(), "webresearch", "cache", "cache.json"), clk4)
	if _, ok := c4.GetSearch([]string{"searxng"}, "anything"); ok {
		t.Error("missing state file must load as an empty cache")
	}
}

// TestCacheCorruptStateFile pins AC-7: a corrupt, version-mismatched or
// foreign-project cache file loads as an empty cache (fail-safe — never an
// error, never a crash), and the next store rewrites a valid file.
func TestCacheCorruptStateFile(t *testing.T) {
	for name, content := range map[string]string{
		"garbage":         "not json at all",
		"wrong version":   `{"version": 99, "project_id": "proj", "entries": {}}`,
		"foreign project": `{"version": 1, "project_id": "other", "entries": {}}`,
		"null entries":    `{"version": 1, "project_id": "proj", "entries": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			statePath := webResearchCacheStatePath(dir)
			if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(statePath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			c := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", statePath, newFakeClock(cacheBase))
			if _, ok := c.GetSearch([]string{"searxng"}, "q"); ok {
				t.Fatalf("%s: must load as an empty cache", name)
			}
			// Store rewrites a valid, loadable file.
			if !c.StoreSearch("searxng", "q", hitSlice(SearchHit{URL: "https://x.example"})) {
				t.Fatal("store after corrupt load")
			}
			c2 := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", statePath, newFakeClock(cacheBase.Add(time.Second)))
			if _, ok := c2.GetSearch([]string{"searxng"}, "q"); !ok {
				t.Fatal("valid file must load")
			}
		})
	}
}

// TestCacheFileMode pins AC-2: the durable file is 0600.
func TestCacheFileMode(t *testing.T) {
	dir := t.TempDir()
	statePath := webResearchCacheStatePath(dir)
	clk := newFakeClock(cacheBase)
	c := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", statePath, clk)
	if !c.StoreSearch("searxng", "q", hitSlice(SearchHit{URL: "https://m.example"})) {
		t.Fatal("store")
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("cache file must be 0600, got %o", perm)
	}
}

// TestCacheNoQueryTextInState pins AC-2: the durable file carries only the
// bounded result data and content-free digest keys — never the query text.
func TestCacheNoQueryTextInState(t *testing.T) {
	dir := t.TempDir()
	statePath := webResearchCacheStatePath(dir)
	clk := newFakeClock(cacheBase)
	c := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "proj", statePath, clk)
	if !c.StoreSearch("searxng", "SENTINEL-QUERY-61-secret", hitSlice(SearchHit{URL: "https://hit.example"})) {
		t.Fatal("store")
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "SENTINEL-QUERY-61") {
		t.Error("query text must never appear in the durable cache file")
	}
	if !c.StoreFetch("https://d.example", &FetchedDocument{URL: "https://d.example", Text: "report text is bounded data", StatusCode: 200}) {
		t.Fatal("fetch store")
	}
	raw2, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw2), "SENTINEL-QUERY-61") {
		t.Error("query text must never appear in the durable cache file (after fetch store)")
	}
}

// TestCacheIsolation pins AC-5: two projects never share entries or files —
// the durable files are separate (per-project state dir) and a foreign-
// project file loads empty.
func TestCacheIsolation(t *testing.T) {
	clk := newFakeClock(cacheBase)
	hits := hitSlice(SearchHit{URL: "https://iso.example"})

	dirA, dirB := t.TempDir(), t.TempDir()
	cA, _ := cacheForTest(t, clk, "A", 300, 10, 1<<20, dirA)
	cB, _ := cacheForTest(t, clk, "B", 300, 10, 1<<20, dirB)
	if !cA.StoreSearch("searxng", "shared query", hits) {
		t.Fatal("store A")
	}
	if _, ok := cB.GetSearch([]string{"searxng"}, "shared query"); ok {
		t.Error("project B must not see project A's cache entries")
	}
	if _, err := os.Stat(webResearchCacheStatePath(dirB)); !os.IsNotExist(err) {
		t.Error("project B must not have a cache file before any store")
	}

	// Shared file (defense in depth): a foreign-project file loads empty.
	statePath := webResearchCacheStatePath(dirA)
	cAother := NewResearchResultCache(WebResearchCache{TTLSeconds: 300}, "A-other", statePath, newFakeClock(cacheBase))
	if _, ok := cAother.GetSearch([]string{"searxng"}, "shared query"); ok {
		t.Error("a foreign project id must not load another project's file")
	}
}

// TestCacheConcurrentAccess pins AC-4: mixed concurrent search/fetch
// get/store with persistence never corrupts the in-memory or durable state
// (run under -race).
func TestCacheConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	statePath := webResearchCacheStatePath(dir)
	clk := newFakeClock(cacheBase)
	c := NewResearchResultCache(WebResearchCache{TTLSeconds: 3600, MaxEntries: 50, MaxBytes: 4 << 20}, "proj", statePath, clk)
	var calls int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				q := "query" + strconv.Itoa(i)
				if i%2 == 0 {
					q = "shared" // hot key: concurrent read/write on one entry
				}
				switch i % 4 {
				case 0:
					c.StoreSearch("searxng", q, hitSlice(SearchHit{URL: "https://c.example", Title: "x"}))
				case 1:
					c.GetSearch([]string{"searxng"}, q)
				case 2:
					c.StoreFetch("https://f.example?x="+string(rune('a'+i%26)), &FetchedDocument{URL: "https://f.example", Text: "t", StatusCode: 200})
				case 3:
					c.GetFetch("https://f.example?x=a")
				}
				atomic.AddInt64(&calls, 1)
			}
		}()
	}
	wg.Wait()
	if calls != 8*50 {
		t.Errorf("expected 400 ops, got %d", calls)
	}
	// Durable file must parse after the storm.
	clk2 := newFakeClock(cacheBase.Add(time.Second))
	c2 := NewResearchResultCache(WebResearchCache{TTLSeconds: 3600, MaxEntries: 50, MaxBytes: 4 << 20}, "proj", statePath, clk2)
	c2.mu.RLock()
	n := len(c2.entries)
	c2.mu.RUnlock()
	if n == 0 {
		t.Error("entries must survive the concurrent storm in the durable file")
	}
}

// TestCacheConcurrentWriters pins AC-4 (documented last-writer-wins): two
// instances persisting to the SAME file must never leave a torn document —
// a final reader sees a complete, parseable cache file.
func TestCacheConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	statePath := webResearchCacheStatePath(dir)
	mk := func() *ResearchResultCache {
		return NewResearchResultCache(WebResearchCache{TTLSeconds: 3600, MaxEntries: 100, MaxBytes: 8 << 20}, "proj", statePath, newFakeClock(cacheBase))
	}
	w1, w2 := mk(), mk()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			w1.StoreSearch("searxng", "w1-"+strconv.Itoa(i), hitSlice(SearchHit{URL: "https://w1.example"}))
		}(i)
		go func(i int) {
			defer wg.Done()
			w2.StoreSearch("searxng", "w2-"+strconv.Itoa(i), hitSlice(SearchHit{URL: "https://w2.example"}))
		}(i)
	}
	wg.Wait()
	// Final load: the file must be a complete, valid document (atomic
	// rename — no torn reads), whatever the interleaving did.
	final := NewResearchResultCache(WebResearchCache{TTLSeconds: 3600, MaxEntries: 100, MaxBytes: 8 << 20}, "proj", statePath, newFakeClock(cacheBase.Add(time.Second)))
	final.mu.RLock()
	n := len(final.entries)
	final.mu.RUnlock()
	if n == 0 {
		t.Fatal("final load must contain entries")
	}
}

// TestCacheLoadTrimsToBounds pins AC-3 strictness: a durable file written
// under larger bounds is trimmed to the current bounds at load.
func TestCacheLoadTrimsToBounds(t *testing.T) {
	dir := t.TempDir()
	statePath := webResearchCacheStatePath(dir)
	big := NewResearchResultCache(WebResearchCache{TTLSeconds: 3600, MaxEntries: 100, MaxBytes: 8 << 20}, "proj", statePath, newFakeClock(cacheBase))
	for i := 0; i < 10; i++ {
		big.StoreSearch("searxng", "q"+strconv.Itoa(i), hitSlice(SearchHit{URL: "https://t.example"}))
	}
	small := NewResearchResultCache(WebResearchCache{TTLSeconds: 3600, MaxEntries: 4, MaxBytes: 8 << 20}, "proj", statePath, newFakeClock(cacheBase.Add(time.Second)))
	small.mu.RLock()
	n := len(small.entries)
	small.mu.RUnlock()
	if n > 4 {
		t.Errorf("load must trim to max_entries: got %d", n)
	}
}

// TestWebResearchCacheConfigValidation pins AC-8 (config surface): all-zero
// cache = disabled; valid defaults apply; out-of-range fields are rejected
// at load, exactly like every other web_research field.
func TestWebResearchCacheConfigValidation(t *testing.T) {
	validCache := WebResearchCache{TTLSeconds: 300, MaxEntries: 200, MaxBytes: 5 << 20}
	base := WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"investigate"},
		Search:       WebResearchSearch{Backend: "searxng", BackendURL: "http://127.0.0.1:8080"},
	}
	withCache := func(c WebResearchCache) WebResearch {
		b := base
		b.Cache = c
		return b
	}
	cases := []struct {
		name        string
		wr          WebResearch
		wantErr     bool
		wantEnabled bool
	}{
		{"feature off: no error, cache disabled regardless of fields", WebResearch{Enabled: false, Cache: validCache}, false, false},
		{"all-zero cache stays disabled", base, false, false},
		{"ttl-only activates the cache", withCache(WebResearchCache{TTLSeconds: 60}), false, true},
		{"max-bytes-only activates the cache", withCache(WebResearchCache{MaxBytes: 1 << 20}), false, true},
		{"full valid block", withCache(validCache), false, true},
		{"boundary ttl 86400 valid", withCache(WebResearchCache{TTLSeconds: 86400}), false, true},
		{"boundary entries 10000 valid", withCache(WebResearchCache{MaxEntries: 10000}), false, true},
		{"boundary bytes 50MiB valid", withCache(WebResearchCache{MaxBytes: 50 << 20}), false, true},
		{"boundary bytes 1KiB valid", withCache(WebResearchCache{MaxBytes: 1 << 10}), false, true},
		{"ttl 86401 rejected", withCache(WebResearchCache{TTLSeconds: 86401}), true, false},
		{"ttl -1 rejected", withCache(WebResearchCache{TTLSeconds: -1}), true, false},
		{"entries 10001 rejected", withCache(WebResearchCache{MaxEntries: 10001}), true, false},
		{"bytes below 1KiB rejected", withCache(WebResearchCache{MaxBytes: 1023}), true, false},
		{"bytes above 50MiB rejected", withCache(WebResearchCache{MaxBytes: 50<<20 + 1}), true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWebResearch(tc.wr)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
			if got := webResearchCacheEnabled(tc.wr); got != tc.wantEnabled {
				t.Errorf("cache enabled = %v, want %v", got, tc.wantEnabled)
			}
		})
	}
}

// TestResolveWebResearchCacheDefaults pins the documented defaults: every
// zero sub-field takes its default when the cache is enabled.
func TestResolveWebResearchCacheDefaults(t *testing.T) {
	res := resolveWebResearchCache(WebResearchCache{})
	if res.TTL != 300*time.Second || res.MaxEntries != 200 || res.MaxBytes != 5<<20 {
		t.Errorf("defaults wrong: %+v", res)
	}
	res = resolveWebResearchCache(WebResearchCache{TTLSeconds: 60, MaxBytes: 1 << 20})
	if res.TTL != 60*time.Second || res.MaxEntries != 200 || res.MaxBytes != 1<<20 {
		t.Errorf("partial config wrong: %+v", res)
	}
}
