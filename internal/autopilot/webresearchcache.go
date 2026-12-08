package autopilot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Bounded web research result cache (issue #61 — phase 2: providers and
// reliability).
//
// The cache deduplicates repeated research requests inside a TTL window at
// the ResearchRouter boundary (webrouting.go): a search result set or a
// fetched document that a provider produced SUCCESSFULLY is stored under a
// content-free SHA256 key (normalized query/URL + provider + project
// scope), and an identical request inside the TTL window is served from
// the cache WITHOUT a provider call — zero budget, zero guard resources.
//
// Security (AC-2):
//   - only successful results are stored: the router stores on provider
//     success only, and StoreFetch additionally rejects non-2xx documents
//     (defense in depth). Auth failures (search-auth), 4xx/5xx responses
//     and error states have no store API at all — they are never cached;
//   - no credentials: the payload is the bounded report data only
//     (SearchHit / FetchedDocument JSON — exactly what the report would
//     return); keys are SHA256 digests, so query text never appears as a
//     file name or key;
//   - per-project isolation (AC-5): the key mixes in the project id ("" in
//     legacy mode) and the state file lives under the per-project state
//     dir, so two projects never share entries or files; a state file
//     written by another project id loads as an empty cache (fail-safe);
//   - the durable file is 0600 and written atomically (temp + fsync +
//     rename via atomicBytes); a missing/corrupt/version-mismatched file
//     loads as an empty cache (fail-safe, mirroring the reliability
//     guard's providers.json convention — never an error, never a crash,
//     AC-7).
//
// Bounds (AC-3): max_entries (count) and max_bytes (payload bytes plus a
// bounded per-entry metadata allowance) are enforced on store and on load;
// overflow evicts the least-recently-used entry, deterministically (oldest
// last-access first, ties broken by key sort). A single entry larger than
// the byte bound is rejected at store time (never cached).
//
// Expiry (AC-1): entries expire after TTL against the Clock seam
// (deterministic in tests via fakeClock); expiry is evaluated on read and
// at load — no background goroutine, no retained timer.
//
// Concurrency (AC-4): the in-memory view is protected by a sync.RWMutex
// (consult under the read lock, store/access under the write lock); file
// writes are atomic, so concurrent writers cannot leave a torn document
// (last-writer-wins across processes is acceptable — the in-memory view is
// authoritative within a process, the file is a cross-invocation snapshot).

// researchCacheAction is the cached operation kind.
type researchCacheAction string

const (
	researchCacheSearch researchCacheAction = "search"
	researchCacheFetch  researchCacheAction = "fetch"
)

// fetchCacheProvider is the provider identity cached under for fetch
// results (the secure fetcher / camofox fetcher has no per-provider
// name — "fetch" is the router's fetch key).
const fetchCacheProvider = "fetch"

// researchCacheData is the bounded, storable payload: exactly the result
// JSON the report returns (the winning provider's search hits, or the
// fetched document). No credentials, no query text, no error states.
type researchCacheData struct {
	Hits []SearchHit      `json:"hits,omitempty"`
	Doc  *FetchedDocument `json:"doc,omitempty"`
}

// cacheEntry is one durable cache entry. Key is the content-free SHA256
// digest (never query text, URL or credential).
type cacheEntry struct {
	Key        string              `json:"key"`
	Action     researchCacheAction `json:"action"` // "search" | "fetch"
	Provider   string              `json:"provider"`
	Data       json.RawMessage     `json:"data"` // bounded serialized results/docs
	StoredAt   time.Time           `json:"stored_at"`
	LastAccess time.Time           `json:"last_access"`
	Size       int                 `json:"size"` // payload bytes + metadata allowance
}

// researchCacheVersion is the durable document schema version (only 1 is
// supported; any other version loads as a fresh empty cache).
const researchCacheVersion = 1

// researchCacheFile is the durable cache document (single file, 0600,
// atomic writes — the providers.json single-file convention). Entries are
// keyed by the content-free "<action>:<sha256-hex>" digest.
type researchCacheFile struct {
	Version   int                   `json:"version"`
	ProjectID string                `json:"project_id"`
	Entries   map[string]cacheEntry `json:"entries"`
}

// researchCacheEntryOverhead is the per-entry metadata allowance (digest
// key stored twice, action, provider, RFC3339 timestamps, JSON framing)
// counted into Size so the persisted file stays bounded by max_bytes plus
// a small constant.
const researchCacheEntryOverhead = 256

// ResearchResultCache is the bounded TTL result cache for one project's web
// research (issue #61). The router holds one; a nil *ResearchResultCache is
// the disabled state (pass-through, byte-identical pre-#61 behavior).
type ResearchResultCache struct {
	mu         sync.RWMutex
	entries    map[string]*cacheEntry
	totalBytes int
	ttl        time.Duration
	maxEntries int
	maxBytes   int
	projectID  string // isolation key ("" in legacy mode)
	statePath  string // "" = in-memory only (no persistence)
	clock      Clock  // test seam (nil = realClock)
}

// NewResearchResultCache builds the cache from the (validated) cache config
// (the WebResearchCache config struct) with the documented defaults applied
// (resolveWebResearchCache). The caller must check webResearchCacheEnabled
// first (all-zero config = disabled — the router keeps a nil cache).
// statePath "" disables persistence (in-memory only); clock nil = realClock.
func NewResearchResultCache(cfg WebResearchCache, projectID, statePath string, clock Clock) *ResearchResultCache {
	res := resolveWebResearchCache(cfg)
	if clock == nil {
		clock = realClock{}
	}
	c := &ResearchResultCache{
		entries:    map[string]*cacheEntry{},
		ttl:        res.TTL,
		maxEntries: res.MaxEntries,
		maxBytes:   res.MaxBytes,
		projectID:  projectID,
		statePath:  statePath,
		clock:      clock,
	}
	if statePath != "" {
		c.loadState()
	}
	return c
}

// key derives the content-free cache key for one request:
// "<action>:" + hex(sha256(projectID + "|" + provider + "|" + normalized)).
// The digest is stable, carries no query text or URL, and is the durable
// map key (AC-5: the project id in the hash input keeps projects apart
// even if two instances ever shared a file).
func (c *ResearchResultCache) key(action researchCacheAction, provider, value string) string {
	sum := sha256.Sum256([]byte(c.projectID + "|" + provider + "|" + normalizeResearchCacheValue(string(action), value)))
	return string(action) + ":" + hex.EncodeToString(sum[:])
}

// normalizeResearchCacheValue normalizes the request input for keying
// (AC-12):
//
//   - search: lowercased, surrounding whitespace stripped;
//   - fetch:  the URL reduced to scheme://host/path?sorted-params —
//     fragment dropped, query params sorted (order never changes the key),
//     scheme and host lowercased. Param values keep their case (they are
//     meaningful). An unparseable or non-absolute URL falls back to the
//     trimmed lowercase raw string (the router validates URLs before the
//     cache is ever consulted — defense in depth).
func normalizeResearchCacheValue(action, value string) string {
	value = strings.TrimSpace(value)
	if action == string(researchCacheSearch) {
		return strings.ToLower(value)
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.ToLower(value)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	u.RawQuery = u.Query().Encode() // sorted, escaped
	return u.String()
}

// expired reports whether the entry's TTL has elapsed on the clock
// (AC-1: expiry is computed on read, never by a timer).
func (c *ResearchResultCache) expired(e *cacheEntry) bool {
	return !e.StoredAt.IsZero() && c.clock.Now().Sub(e.StoredAt) >= c.ttl
}

// GetSearch returns the live cached entry for a search request, trying
// each chain provider name in order (the key mixes in the producing
// provider; the first live hit wins). (nil, false) on miss or expiry. A
// hit bumps last-access and persists (best effort).
func (c *ResearchResultCache) GetSearch(providerNames []string, query string) (*cacheEntry, bool) {
	for _, name := range providerNames {
		if e, ok := c.get(researchCacheSearch, name, query); ok {
			return e, true
		}
	}
	return nil, false
}

// GetFetch returns the live cached entry for a fetch request (nil, false)
// on miss or expiry. A hit bumps last-access and persists (best effort).
func (c *ResearchResultCache) GetFetch(rawURL string) (*cacheEntry, bool) {
	return c.get(researchCacheFetch, fetchCacheProvider, rawURL)
}

// get is the shared lookup: read-lock fast path for the miss, write lock
// (re-check) for the hit, which updates LastAccess and persists.
func (c *ResearchResultCache) get(action researchCacheAction, provider, value string) (*cacheEntry, bool) {
	key := c.key(action, provider, value)
	c.mu.RLock()
	e, ok := c.entries[key]
	live := ok && !c.expired(e)
	c.mu.RUnlock()
	if !live {
		return nil, false
	}
	c.mu.Lock()
	e, ok = c.entries[key]
	if !ok {
		c.mu.Unlock()
		return nil, false
	}
	if c.expired(e) {
		// Lazily drop the expired entry (evict accounting included).
		c.totalBytes -= e.Size
		delete(c.entries, key)
		c.mu.Unlock()
		c.persist()
		return nil, false
	}
	e.LastAccess = c.clock.Now().UTC()
	snap := *e
	c.mu.Unlock()
	c.persist()
	return &snap, true
}

// StoreSearch caches a SUCCESSFUL search result set (the router calls this
// only on provider success — including an empty hit list, which is a
// success, issue #53). Returns false when the entry was rejected
// (oversized); the cache never fails a research call.
func (c *ResearchResultCache) StoreSearch(provider, query string, hits []SearchHit) bool {
	return c.store(researchCacheSearch, provider, query, &researchCacheData{Hits: hits})
}

// StoreFetch caches a fetched document ONLY when it carries a 2xx status
// (AC-2: non-2xx responses are never cached — defense in depth over the
// router's success-only store). Returns false when rejected (nil doc,
// non-2xx, oversized).
func (c *ResearchResultCache) StoreFetch(rawURL string, doc *FetchedDocument) bool {
	if doc == nil || doc.StatusCode < 200 || doc.StatusCode > 299 {
		return false
	}
	return c.store(researchCacheFetch, fetchCacheProvider, rawURL, &researchCacheData{Doc: doc})
}

// store inserts or replaces one entry under both bounds, evicting the
// least-recently-used entries on overflow (AC-3). The entry size is the
// payload bytes plus the bounded per-entry metadata allowance; a single
// entry larger than max_bytes is rejected (never cached).
func (c *ResearchResultCache) store(action researchCacheAction, provider, value string, data *researchCacheData) bool {
	payload, err := json.Marshal(data)
	if err != nil {
		return false
	}
	size := len(payload) + researchCacheEntryOverhead
	if size > c.maxBytes {
		return false
	}
	key := c.key(action, provider, value)
	now := c.clock.Now().UTC()
	e := &cacheEntry{
		Key:        key,
		Action:     action,
		Provider:   provider,
		Data:       payload,
		StoredAt:   now,
		LastAccess: now,
		Size:       size,
	}
	c.mu.Lock()
	if old, ok := c.entries[key]; ok {
		c.totalBytes -= old.Size // replacement: uncount the old entry
	}
	c.entries[key] = e
	c.totalBytes += size
	for len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes {
		if c.evictVictimLocked() == "" {
			break // defensive: nothing left to evict
		}
	}
	c.mu.Unlock()
	c.persist()
	return true
}

// evictVictimLocked evicts the least-recently-used entry deterministically
// (AC-3: oldest last-access first, ties broken by key sort — the smallest
// key loses first) and returns its key ("" when the cache is empty).
// Caller holds c.mu.
func (c *ResearchResultCache) evictVictimLocked() string {
	var victim string
	var victimLast time.Time
	first := true
	for k, e := range c.entries {
		if first || e.LastAccess.Before(victimLast) || (e.LastAccess.Equal(victimLast) && k < victim) {
			victim = k
			victimLast = e.LastAccess
			first = false
		}
	}
	if first {
		return ""
	}
	c.totalBytes -= c.entries[victim].Size
	delete(c.entries, victim)
	return victim
}

// loadState rehydrates the cache from the durable document. A missing,
// corrupt, version-mismatched or foreign-project file loads as an empty
// cache (fail-safe — never an error, never a crash, AC-7). Already-expired
// entries are dropped, and the loaded set is trimmed to the current bounds
// (the operator may have lowered them since the file was written).
func (c *ResearchResultCache) loadState() {
	data, err := os.ReadFile(c.statePath)
	if err != nil {
		return
	}
	var f researchCacheFile
	if err := json.Unmarshal(data, &f); err != nil ||
		f.Version != researchCacheVersion ||
		f.ProjectID != c.projectID ||
		f.Entries == nil {
		return
	}
	now := c.clock.Now()
	total := 0
	for k, e := range f.Entries {
		if e.StoredAt.IsZero() || e.Size <= 0 || len(e.Data) == 0 {
			continue // malformed entry: skip
		}
		stored := e.StoredAt.UTC()
		if now.Sub(stored) >= c.ttl {
			continue // already expired
		}
		e.Key = k
		c.entries[k] = &e
		total += e.Size
	}
	c.totalBytes = total
	for len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes {
		if c.evictVictimLocked() == "" {
			break
		}
	}
}

// persist snapshots the in-memory entries to the durable document.
// Best-effort: a failed persist never fails a research call (the in-memory
// state stays authoritative within this invocation, mirroring the guard).
func (c *ResearchResultCache) persist() {
	if c.statePath == "" {
		return
	}
	c.mu.Lock()
	f := researchCacheFile{Version: researchCacheVersion, ProjectID: c.projectID, Entries: make(map[string]cacheEntry, len(c.entries))}
	for k, e := range c.entries {
		f.Entries[k] = *e
	}
	c.mu.Unlock()
	data, err := json.Marshal(f)
	if err != nil {
		return
	}
	_ = atomicBytes(c.statePath, data)
}
