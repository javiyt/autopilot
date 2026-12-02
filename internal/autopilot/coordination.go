package autopilot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Cross-instance coordination (issue #24).
//
// Standalone (the default, absent coordination: section) is the explicit
// safe default: one host, one bot token, one process, byte-identical
// behavior to before #24, no cross-instance coordination.
//
// Distributed mode is explicit opt-in (mode: distributed): independent
// hosts coordinate over a shared POSIX filesystem (local disk or NFS) using
// advisory flock for mutual exclusion and durable JSON lease records.
// Invariants:
//   - AC-1: for one bot token exactly ONE instance polls getUpdates; the
//     poll lease key is a SHA-256 hash prefix of the token, so the token
//     itself is never stored, logged or written to a lease record.
//   - AC-2: one repository/issue is processed by at most one instance at a
//     time; the issue lease is the unit of work serialization (two instances
//     may work on different issues of the same repo concurrently).
//   - AC-3: fencing — every lease retake after expiry bumps the generation;
//     publish/merge/dispatch operations re-verify the lease fence immediately
//     before the GitHub-mutating call and abort before touching GitHub when
//     the fence no longer holds.
//   - AC-4: without a coordination backend a foreign owner is refused
//     (standalone supervisors fail startup on a held local state lock, and a
//     distributed runner never silently degrades to standalone).
//   - No service token is ever stored in the coordination state.

// CoordinationStoreConfig selects the lease backend type and location.
type CoordinationStoreConfig struct {
	Type string `yaml:"type"` // "fs" (only supported backend)
	Path string `yaml:"path"` // shared store root (absolute, or relative to the config file)
}

// CoordinationConfig is the optional coordination: section (issue #24).
// The zero value is standalone: no cross-instance coordination, byte-
// identical runtime behavior. mode: distributed opts into lease
// coordination over a shared filesystem store.
type CoordinationConfig struct {
	Mode                 string                  `yaml:"mode"` // "" (standalone) or "distributed"
	Store                CoordinationStoreConfig `yaml:"store"`
	LeaseTTLSeconds      int                     `yaml:"lease_ttl_seconds"`      // default 30
	RenewIntervalSeconds int                     `yaml:"renew_interval_seconds"` // default 10
	// IdentityFile is the per-host durable instance identity (metadata only,
	// never a token). It must live on a HOST-LOCAL path: each instance keeps
	// its own identity. Default: <state_dir>/instance.json.
	IdentityFile string `yaml:"identity_file"`
}

// Enabled reports whether distributed coordination is active.
func (c CoordinationConfig) Enabled() bool { return c.Mode == "distributed" }

// leaseTTL is the effective lease lifetime (default 30s).
func (c CoordinationConfig) leaseTTL() time.Duration {
	if c.LeaseTTLSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.LeaseTTLSeconds) * time.Second
}

// renewInterval is the effective lease renewal cadence (default 10s).
func (c CoordinationConfig) renewInterval() time.Duration {
	if c.RenewIntervalSeconds <= 0 {
		return 10 * time.Second
	}
	return time.Duration(c.RenewIntervalSeconds) * time.Second
}

// resolveProjectStateDirs mirrors the per-project state dir resolution of
// validateProjects: empty => <global state_dir>/<id>, relative => config dir.
// It exists so validateCoordination can enforce the no-nesting rule without
// duplicating the multi-mode machinery.
func resolveProjectStateDirs(cfg Config, configDir string) []string {
	dirs := make([]string, 0, len(cfg.Projects))
	for _, p := range cfg.Projects {
		if p.StateDir != "" {
			var abs string
			if filepath.IsAbs(p.StateDir) {
				abs = p.StateDir
			} else {
				abs = filepath.Join(configDir, p.StateDir)
			}
			dirs = append(dirs, filepath.Clean(abs))
		} else {
			dirs = append(dirs, filepath.Join(cfg.StateDir, p.ID))
		}
	}
	return dirs
}

// validateCoordination enforces the issue #24 config invariants at load time:
// the mode enum, the fs store path (resolvable, not nested inside any
// per-project state dir — a /remove purge must not delete other instances'
// live leases), and the TTL/renew margin (lease_ttl >= 3x renew_interval) so
// a stalled renewal loop cannot lose its lease before the holder notices.
// Relative paths are resolved against the config file and written back.
// An absent section is standalone and always valid.
func validateCoordination(cfg *Config, configDir string) error {
	c := &cfg.Coordination
	if c.Mode != "" && c.Mode != "distributed" {
		return fmt.Errorf("coordination.mode must be \"distributed\" (or absent for standalone), got %q", c.Mode)
	}
	if !c.Enabled() {
		return nil
	}
	if c.Store.Type != "fs" {
		return fmt.Errorf("coordination.store.type: only \"fs\" is supported, got %q", c.Store.Type)
	}
	if strings.TrimSpace(c.Store.Path) == "" {
		return errors.New("coordination.store.path is required when coordination.mode is distributed")
	}
	if !filepath.IsAbs(c.Store.Path) {
		c.Store.Path = filepath.Join(configDir, c.Store.Path)
	}
	c.Store.Path = filepath.Clean(c.Store.Path)
	if c.IdentityFile == "" {
		c.IdentityFile = filepath.Join(cfg.StateDir, "instance.json")
	} else if !filepath.IsAbs(c.IdentityFile) {
		c.IdentityFile = filepath.Join(configDir, c.IdentityFile)
	}
	c.IdentityFile = filepath.Clean(c.IdentityFile)
	if c.LeaseTTLSeconds <= 0 {
		c.LeaseTTLSeconds = 30
	}
	if c.RenewIntervalSeconds <= 0 {
		c.RenewIntervalSeconds = 10
	}
	if c.LeaseTTLSeconds < 3*c.RenewIntervalSeconds {
		return fmt.Errorf("coordination.lease_ttl_seconds (%d) must be >= 3x renew_interval_seconds (%d): the holder must be able to notice a lost lease before it expires", c.LeaseTTLSeconds, c.RenewIntervalSeconds)
	}
	for _, dir := range resolveProjectStateDirs(*cfg, configDir) {
		rel, err := filepath.Rel(dir, c.Store.Path)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "..") {
			return fmt.Errorf("coordination.store.path %s must not be inside project state dir %s (a /remove purge would delete live leases)", c.Store.Path, dir)
		}
	}
	return nil
}

// --- Lease keys -------------------------------------------------------------

// TelegramResourceKey derives the poll lease key from the bot token's
// SHA-256 (AC-1): two instances configured with the same token converge on
// the same key, so exactly one of them may poll getUpdates. The key is a
// non-reversible hash prefix — the token itself is never stored.
func TelegramResourceKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "telegram/" + hex.EncodeToString(sum[:])[:16]
}

// RepoResourceKey is the lease key for repo-level operations (issue setup):
// owner/name, already constrained by repoPattern.
func RepoResourceKey(repo string) string {
	return "repo/" + strings.ToLower(strings.TrimSpace(repo))
}

// IssueResourceKey is the lease key for one issue run (AC-2): two instances
// may work different issues of the same repository concurrently; the same
// issue serializes to one owner at a time.
func IssueResourceKey(repo string, issue int) string {
	return "issue/" + strings.ToLower(strings.TrimSpace(repo)) + "/" + strconv.Itoa(issue)
}

// --- Lease records and the store interface ----------------------------------

// leaseRecord is the durable state of one lease: JSON at
// <store root>/<sanitized key>.json, every mutation under the sibling
// per-key flock. It never contains a service token: Owner is an instance
// identity and the Telegram key is a token hash.
type leaseRecord struct {
	Owner      string    `json:"owner"`
	Gen        uint64    `json:"gen"`
	Expires    time.Time `json:"expires"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// LeaseInfo is the read-only view of one lease (Peek).
type LeaseInfo struct {
	Owner   string
	Gen     uint64
	Expires time.Time
	// Held reports whether the lease is active (not expired) right now.
	Held bool
}

// LeaseHeldError reports that the lease is actively held by another instance.
// Callers surface the owner identity (never a token) in status/doctor/log.
type LeaseHeldError struct {
	Key     string
	Owner   string
	Gen     uint64
	Expires time.Time
}

func (e *LeaseHeldError) Error() string {
	return fmt.Sprintf("lease %s is held by another instance (owner=%s gen=%d until %s)", e.Key, e.Owner, e.Gen, e.Expires.UTC().Format(time.RFC3339))
}

// ErrLeaseLost signals that this instance no longer holds a lease it believed
// it held (expired, or taken by another instance). The work loop fences the
// runner; the publish gate aborts before any GitHub mutation (AC-3).
var ErrLeaseLost = errors.New("lease lost (fenced)")

// LeaseStore is the backend seam for cross-instance leases (issue #24).
type LeaseStore interface {
	// Acquire takes the lease for key when it is free, expired, or already
	// held by owner (re-acquire keeps the generation). It returns the lease
	// generation: a monotonic fence token that strictly increases on every
	// retake after expiry. A live foreign holder is refused with *LeaseHeldError.
	Acquire(ctx context.Context, key, owner string, ttl time.Duration) (uint64, error)
	// Renew extends owner's lease for key only when owner currently holds it
	// at generation gen. ok=false (nil error) means the lease is gone.
	Renew(ctx context.Context, key, owner string, gen uint64, ttl time.Duration) (bool, error)
	// Release drops owner's lease for key. Best-effort by contract: a missing
	// or foreign record is not an error (crash recovery must not wedge).
	Release(ctx context.Context, key, owner string) error
	// Peek reports the current lease without mutating it.
	Peek(ctx context.Context, key string) (LeaseInfo, error)
}

// leaseLockWait bounds how long a store mutation waits for the per-key flock:
// a healthy shared mount releases within milliseconds; a long wait means the
// mount is unreachable or another writer is stuck, and failing fast keeps the
// startup gate and publish gate bounded.
const leaseLockWait = 5 * time.Second

// leaseKeyFileSafe strips filesystem metacharacters from lease keys: keys are
// constructed from validated owner/repo strings and integers, but the record
// file name must never depend on that invariant.
var leaseKeyFileSafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func leaseSafeName(key string) string { return leaseKeyFileSafe.ReplaceAllString(key, "_") }

// fsStore implements LeaseStore over a shared POSIX filesystem (local disk or
// NFS): advisory flock for mutual exclusion, atomic rename for record
// publication. The same flock primitive already guards supervisor.lock on
// local disk; on a shared NFS mount it serializes independent hosts, which
// is exactly the cross-machine guarantee a local-only lock cannot provide.
type fsStore struct {
	root string
}

func newFSStore(root string) (*fsStore, error) {
	// 0777: the root must be co-writable by every instance account on the
	// shared mount (rename replaces records, which needs write permission on
	// the directory, not the file). Record/lock files are 0644.
	if err := os.MkdirAll(root, 0777); err != nil {
		return nil, fmt.Errorf("coordination store %s: %w", root, err)
	}
	return &fsStore{root: root}, nil
}

func (s *fsStore) recordPath(key string) string {
	return filepath.Join(s.root, leaseSafeName(key)+".json")
}
func (s *fsStore) lockPath(key string) string {
	return filepath.Join(s.root, leaseSafeName(key)+".lock")
}

// lock takes the per-key flock with a bounded wait. Every mutation runs
// under it: the JSON record read-modify-write is atomic across instances.
func (s *fsStore) lock(ctx context.Context, key string) (*os.File, error) {
	f, err := os.OpenFile(s.lockPath(key), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("coordination store %s: lease %s lock: %w", s.root, key, err)
	}
	deadline := time.Now().Add(leaseLockWait)
	for {
		// LOCK_NB is essential: a blocking flock would ignore both the
		// deadline and the context on a stalled shared mount (a stuck NFS
		// writer must bound retries, never wedge the work loop).
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return f, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("coordination store %s: lease %s: lock busy for %s (shared mount unreachable or a writer is stuck)", s.root, key, leaseLockWait)
		}
		if err := wait(ctx, 50*time.Millisecond); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
}

func releaseLock(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// readLeaseRecord returns (record, exists, error). A corrupt record is
// treated as absent: the previous holder's renew then fails on the owner/gen
// mismatch, so fencing still holds — but a key whose record cannot be read
// at all fails loudly instead of silently freeing the lease.
func (s *fsStore) readLeaseRecord(key string) (leaseRecord, bool, error) {
	data, err := os.ReadFile(s.recordPath(key))
	if errors.Is(err, os.ErrNotExist) {
		return leaseRecord{}, false, nil
	}
	if err != nil {
		return leaseRecord{}, false, fmt.Errorf("coordination store %s: lease %s: %w", s.root, key, err)
	}
	var rec leaseRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		log.Printf("coordination store %s: lease %s: corrupt record treated as free (holder will fail on renew): %v", s.root, key, err)
		return leaseRecord{}, false, nil
	}
	return rec, true, nil
}

func writeLeaseRecord(path string, rec leaseRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".lease-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (s *fsStore) Acquire(ctx context.Context, key, owner string, ttl time.Duration) (uint64, error) {
	l, err := s.lock(ctx, key)
	if err != nil {
		return 0, err
	}
	defer releaseLock(l)
	now := time.Now().UTC()
	rec, exists, err := s.readLeaseRecord(key)
	if err != nil {
		return 0, err
	}
	if exists && rec.Owner != "" && rec.Owner != owner && rec.Expires.After(now) {
		return 0, &LeaseHeldError{Key: key, Owner: rec.Owner, Gen: rec.Gen, Expires: rec.Expires}
	}
	if exists && rec.Owner == owner {
		// Re-acquire by the same owner is a renew: same generation.
	} else if exists {
		rec.Gen++ // expired record: strictly higher fence
	} else {
		rec.Gen = 1
	}
	rec.Owner = owner
	rec.Expires = now.Add(ttl)
	rec.AcquiredAt = now
	if err := writeLeaseRecord(s.recordPath(key), rec); err != nil {
		return 0, fmt.Errorf("coordination store %s: lease %s: %w", s.root, key, err)
	}
	return rec.Gen, nil
}

func (s *fsStore) Renew(ctx context.Context, key, owner string, gen uint64, ttl time.Duration) (bool, error) {
	l, err := s.lock(ctx, key)
	if err != nil {
		return false, err
	}
	defer releaseLock(l)
	now := time.Now().UTC()
	rec, exists, err := s.readLeaseRecord(key)
	if err != nil {
		return false, err
	}
	if !exists || rec.Owner != owner || rec.Gen != gen || !rec.Expires.After(now) {
		return false, nil
	}
	rec.Expires = now.Add(ttl)
	if err := writeLeaseRecord(s.recordPath(key), rec); err != nil {
		return false, fmt.Errorf("coordination store %s: lease %s: %w", s.root, key, err)
	}
	return true, nil
}

func (s *fsStore) Release(ctx context.Context, key, owner string) error {
	l, err := s.lock(ctx, key)
	if err != nil {
		return err
	}
	defer releaseLock(l)
	rec, exists, err := s.readLeaseRecord(key)
	if err != nil {
		return err
	}
	if exists && rec.Owner == owner {
		if err := os.Remove(s.recordPath(key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("coordination store %s: lease %s: %w", s.root, key, err)
		}
	}
	return nil
}

func (s *fsStore) Peek(ctx context.Context, key string) (LeaseInfo, error) {
	rec, exists, err := s.readLeaseRecord(key)
	if err != nil {
		return LeaseInfo{}, err
	}
	if !exists || rec.Owner == "" {
		return LeaseInfo{}, nil
	}
	return LeaseInfo{Owner: rec.Owner, Gen: rec.Gen, Expires: rec.Expires, Held: rec.Expires.After(time.Now().UTC())}, nil
}

// probeCoordinationStore checks that an existing store root is usable
// WITHOUT creating it: the root must exist and hold a flock. Doctor uses
// this so a missing shared mount fails loudly instead of being silently
// materialized on the local disk.
func probeCoordinationStore(root string) error {
	st, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("store root missing: %w", err)
	}
	if !st.IsDir() {
		return errors.New("store path is not a directory")
	}
	f, err := os.OpenFile(filepath.Join(root, ".probe.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("store lock busy: %w", err)
	}
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// openCoordinationStore resolves and probes the configured store at startup:
// the root is created when absent and must then hold a flock. A distributed
// runner fails startup on any error — never a silent standalone fallback,
// which for two hosts with one token would mean double-polling (AC-4).
func openCoordinationStore(root string) (*fsStore, error) {
	store, err := newFSStore(root)
	if err != nil {
		return nil, err
	}
	if err := probeCoordinationStore(root); err != nil {
		return nil, fmt.Errorf("coordination store %s not usable (%v): it must be on a shared POSIX filesystem (e.g. NFS) visible to every instance", root, err)
	}
	return store, nil
}

// --- Instance identity -------------------------------------------------------

// InstanceIdentity is the durable per-instance coordination identity
// (issue #24). Metadata only — never a token or key — persisted 0600 at
// IdentityFile. The ID is stable across restarts of the same state dir;
// lease records name owners by this ID, so status/doctor output can identify
// lease owners without ever printing a secret.
type InstanceIdentity struct {
	ID      string    `json:"id"` // "<host>-<8 hex>" — stable across restarts
	Host    string    `json:"host"`
	Process int       `json:"process"` // launch pid (diagnostic only, refreshed on load)
	Issued  time.Time `json:"issued"`
}

// loadOrCreateIdentity reads the durable identity when present and valid;
// otherwise issues a new one and persists it 0600 atomically.
func loadOrCreateIdentity(path string) (InstanceIdentity, error) {
	if data, err := os.ReadFile(path); err == nil {
		var id InstanceIdentity
		if json.Unmarshal(data, &id) == nil && id.ID != "" && id.Host != "" {
			id.Process = os.Getpid()
			return id, nil
		}
	}
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "unknown-host"
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return InstanceIdentity{}, fmt.Errorf("issue instance identity: %w", err)
	}
	id := InstanceIdentity{
		ID:      host + "-" + hex.EncodeToString(suffix),
		Host:    host,
		Process: os.Getpid(),
		Issued:  time.Now().UTC(),
	}
	if err := atomicJSON(path, id); err != nil {
		return InstanceIdentity{}, fmt.Errorf("issue instance identity %s: %w", path, err)
	}
	return id, nil
}

// LoadIdentityReadOnly reads an existing identity without issuing one
// (doctor: a pre-startup check must not mutate coordination state).
func LoadIdentityReadOnly(path string) (InstanceIdentity, error) {
	var id InstanceIdentity
	data, err := os.ReadFile(path)
	if err != nil {
		return id, err
	}
	if err := json.Unmarshal(data, &id); err != nil {
		return id, err
	}
	return id, nil
}

// --- The leaser: store bound to one instance ---------------------------------

// Fence is the proof that owner holds the lease for key at generation gen.
// The publish gate re-verifies the fence immediately before every
// GitHub-mutating call (AC-3).
type Fence struct {
	Key   string
	Owner string
	Gen   uint64
}

// Leaser binds a LeaseStore to one instance identity and tracks the leases
// this instance holds so the work loop and lease monitor can drive renewals.
type Leaser struct {
	store LeaseStore
	id    InstanceIdentity
	ttl   time.Duration
	mu    sync.Mutex
	holds map[string]uint64 // key -> generation
}

func newLeaser(store LeaseStore, id InstanceIdentity, ttl time.Duration) *Leaser {
	return &Leaser{store: store, id: id, ttl: ttl, holds: map[string]uint64{}}
}

// Identity returns the instance identity this leaser acts as.
func (l *Leaser) Identity() InstanceIdentity { return l.id }

// Hold reports whether this instance holds the lease for key.
func (l *Leaser) Hold(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.holds[key]
	return ok
}

// HoldGen reports the generation this instance holds key at (0 = not held).
func (l *Leaser) HoldGen(key string) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.holds[key]
}

// Acquire takes the lease for key and registers it for renewal.
func (l *Leaser) Acquire(ctx context.Context, key string) (Fence, error) {
	gen, err := l.store.Acquire(ctx, key, l.id.ID, l.ttl)
	if err != nil {
		return Fence{}, err
	}
	l.mu.Lock()
	l.holds[key] = gen
	l.mu.Unlock()
	return Fence{Key: key, Owner: l.id.ID, Gen: gen}, nil
}

// Refresh renews the lease for key. Outcomes:
//   - (fence, nil): renewed.
//   - (zero, ErrLeaseLost): the lease is gone (expired or taken); the local
//     hold is dropped and ownership can no longer be assumed.
//   - (zero, err): the store is unreachable; the local hold is PRESERVED so a
//     transient error never masquerades as a loss (the publish gate still
//     aborts on the error — fail closed, never assume).
func (l *Leaser) Refresh(ctx context.Context, key string) (Fence, error) {
	l.mu.Lock()
	gen, ok := l.holds[key]
	l.mu.Unlock()
	if !ok {
		return Fence{}, ErrLeaseLost
	}
	ok, err := l.store.Renew(ctx, key, l.id.ID, gen, l.ttl)
	if err != nil {
		return Fence{}, err
	}
	if !ok {
		l.mu.Lock()
		delete(l.holds, key)
		l.mu.Unlock()
		return Fence{}, ErrLeaseLost
	}
	return Fence{Key: key, Owner: l.id.ID, Gen: gen}, nil
}

// Release drops the local hold and, best-effort, the remote record.
func (l *Leaser) Release(ctx context.Context, key string) error {
	l.mu.Lock()
	_, ok := l.holds[key]
	delete(l.holds, key)
	l.mu.Unlock()
	if !ok {
		return nil
	}
	return l.store.Release(ctx, key, l.id.ID)
}

// ReleaseAll drops every held lease (bounded shutdown path).
func (l *Leaser) ReleaseAll(ctx context.Context) {
	l.mu.Lock()
	keys := make([]string, 0, len(l.holds))
	for k := range l.holds {
		keys = append(keys, k)
	}
	l.holds = map[string]uint64{}
	l.mu.Unlock()
	for _, k := range keys {
		_ = l.store.Release(ctx, k, l.id.ID)
	}
}

// PollLease acquires or refreshes this instance's Telegram poll lease (AC-1).
// nil means this instance may call getUpdates this round; *LeaseHeldError
// means another instance owns the poll (the callee waits locally, never
// polls); any other error means the store is unreachable (fail closed).
func (l *Leaser) PollLease(ctx context.Context, key string) error {
	if l.Hold(key) {
		if _, err := l.Refresh(ctx, key); err == nil {
			return nil
		} else if !errors.Is(err, ErrLeaseLost) {
			return err // store unreachable: fail closed, keep the hold
		}
		// Lost: fall through to a clean (re-)acquire below.
	}
	if _, err := l.Acquire(ctx, key); err != nil {
		return err
	}
	return nil
}
