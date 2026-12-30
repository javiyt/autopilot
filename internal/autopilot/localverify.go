package autopilot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Per-project local verification setup (issue #153): operator-declared
// bootstrap/install commands that provision an isolated toolchain under the
// project's persistent state directory BEFORE the configured local checks
// run — without changing the controller image and without `act`.
//
// Design rules:
//   - Setup commands are explicit operator YAML; they execute repository code
//     (scripts), so a non-empty setup list requires the explicit
//     `untrusted_setup_allowed: true` opt-in on the same block.
//   - Check and setup environments never inherit the controller's process
//     environment: credentials (Telegram/GitHub/model keys) cannot leak into
//     a toolchain script or a check command. The environment is built from a
//     minimal base (PATH/HOME/TMPDIR) plus the block's own env map.
//   - A content-addressed fingerprint (recipe + env map + runtime arch/OS +
//     cache_key_files digests) decides whether a previously verified setup is
//     reused; any change re-runs setup.
//   - Setup failure is a hard, diagnostic BLOCK — checks never run and the
//     CI gate is never green on an unprovisioned toolchain.
//   - Native mode is NOT a security sandbox (documented); isolation comes
//     from per-project state dirs, isolated envs and the unprivileged
//     container user — never from root/sudo/apt inside Autopilot's container.

// LocalVerifyVersion tags the cache record format.
const LocalVerifyVersion = 1

// LocalVerifySetupStep is one explicit operator-approved setup command.
type LocalVerifySetupStep struct {
	// Run is the shell command (executed via `sh -c` in the checkout).
	Run string `yaml:"run"`
	// OncePerCacheKey: informational marker — the whole setup phase is
	// already cached per fingerprint; the field exists so operators can flag
	// steps whose cost only applies once per cache key.
	OncePerCacheKey bool `yaml:"once_per_cache_key"`
	// AlwaysRun marks the step as a liveness/bootstrap step (issue #220): it
	// runs on EVERY attempt even when the cached setup record is reused, so
	// an idempotent environment bootstrap (boot the Android emulator when no
	// device is connected, `docker compose up -d`, wait-for-device) keeps the
	// checks healthy across host reboots. One-shot installs stay cached per
	// fingerprint. The flag participates in the fingerprint, and a failing
	// liveness step blocks with the #153 semantics.
	AlwaysRun bool `yaml:"always"`
}

// LocalVerifyBlock is the per-project (or global default) local_verify section.
type LocalVerifyBlock struct {
	// Executor selects how checks run. Only "native" is supported; empty
	// means native. "act" and any other value are rejected at load (issue
	// #153 explicitly does not use act).
	Executor string `yaml:"executor"`
	// EnvironmentDir is the persistent toolchain location, RELATIVE to the
	// project state dir (absolute paths are rejected: they would let a config
	// write outside the operator's persistent volume). Empty =>
	// <state_dir>/toolchains.
	EnvironmentDir string `yaml:"environment_dir"`
	// Setup lists bootstrap/install commands, run in order before the checks.
	Setup []LocalVerifySetupStep `yaml:"setup"`
	// UntrustedSetupAllowed is the explicit operator opt-in required when
	// Setup is non-empty (setup scripts are repository code).
	UntrustedSetupAllowed bool `yaml:"untrusted_setup_allowed"`
	// Env is merged into the isolated check environment (already env-expanded
	// at load). Values are visible to setup and checks; never inherits the
	// controller process env.
	Env map[string]string `yaml:"env"`
	// Checks are the project's local verification commands. When non-empty
	// they override the project's effective check commands.
	Checks []string `yaml:"checks"`
	// CacheKeyFiles are repo-relative files whose content digests are mixed
	// into the setup fingerprint (lockfiles, wrapper versions...).
	CacheKeyFiles []string `yaml:"cache_key_files"`
	// ForceRefresh opts a project out of setup caching for this run.
	ForceRefresh bool `yaml:"force_refresh"`
}

// ValidateLocalVerify runs the load-time rules for one block. stateDir is the
// resolved project state dir (used to resolve EnvironmentDir); projectID is
// only for error messages.
func ValidateLocalVerify(projectID string, blk *LocalVerifyBlock, stateDir string) error {
	if blk == nil {
		return nil
	}
	prefix := fmt.Sprintf("local_verify for project %q", projectID)
	if projectID == "" {
		prefix = "local_verify"
	}
	switch blk.Executor {
	case "", "native":
	default:
		return fmt.Errorf("%s: executor %q is not supported (only \"native\"; act is explicitly not used)", prefix, blk.Executor)
	}
	if env := blk.EnvironmentDir; env != "" {
		if filepath.IsAbs(env) {
			return fmt.Errorf("%s: environment_dir must be relative to the project state dir, got %q", prefix, env)
		}
		for _, part := range strings.Split(filepath.ToSlash(env), "/") {
			if part == ".." || part == "" {
				return fmt.Errorf("%s: unsafe environment_dir %q", prefix, env)
			}
		}
	}
	if len(blk.Setup) > 0 && !blk.UntrustedSetupAllowed {
		return fmt.Errorf("%s: setup commands execute repository code; set untrusted_setup_allowed: true to opt in explicitly", prefix)
	}
	for i, step := range blk.Setup {
		if strings.TrimSpace(step.Run) == "" {
			return fmt.Errorf("%s: setup[%d]: run is required", prefix, i)
		}
	}
	for _, cmd := range blk.Checks {
		if strings.TrimSpace(cmd) == "" {
			return fmt.Errorf("%s: checks: command must not be empty", prefix)
		}
	}
	for _, key := range sortedMapKeys(blk.Env) {
		if !localVerifyEnvKeyRe(key) {
			return fmt.Errorf("%s: env: invalid variable name %q", prefix, key)
		}
	}
	for _, rel := range blk.CacheKeyFiles {
		for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
			if part == ".." || part == "" {
				return fmt.Errorf("%s: unsafe cache_key_files entry %q", prefix, rel)
			}
		}
	}
	_ = stateDir
	return nil
}

func localVerifyEnvKeyRe(key string) bool {
	if key == "" {
		return false
	}
	for i, c := range key {
		ok := c == '_' || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func sortedMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// expandLocalVerifyBlock env-expands every operator string in one block
// (called from the ReadConfig expansion pass; blocks are copied before
// mutation so the shared config is never touched in place).
func expandLocalVerifyBlock(b *LocalVerifyBlock) {
	b.Executor = expandEnv(b.Executor)
	b.EnvironmentDir = expandEnv(b.EnvironmentDir)
	for i := range b.Setup {
		b.Setup[i].Run = expandEnv(b.Setup[i].Run)
	}
	for i, cmd := range b.Checks {
		b.Checks[i] = expandEnv(cmd)
	}
	for i, rel := range b.CacheKeyFiles {
		b.CacheKeyFiles[i] = expandEnv(rel)
	}
	for k, v := range b.Env {
		b.Env[k] = expandEnv(v)
	}
}

// LocalVerifySetupStepRecord is the persisted record of one executed step.
type LocalVerifySetupStepRecord struct {
	Run        string `json:"run"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	// OutputDigest is the sha256 of the REDACTED captured output. The full
	// redacted log lives in the project's external artifacts, never in the
	// repo checkout.
	OutputDigest string `json:"output_digest"`
}

// LocalVerifySetupRecord is the cached setup result (<state>/localverify.json).
type LocalVerifySetupRecord struct {
	Version     int                          `json:"version"`
	Fingerprint string                       `json:"fingerprint"`
	Steps       []LocalVerifySetupStepRecord `json:"steps"`
	EnvKeys     []string                     `json:"env_keys"`
	GOOS        string                       `json:"goos"`
	GOARCH      string                       `json:"goarch"`
	StartedAt   string                       `json:"started_at"`
	CompletedAt string                       `json:"completed_at"`
}

// SetupInput is everything RunLocalVerifySetup needs (unit-testable without
// a full App).
type SetupInput struct {
	ProjectID string
	StateDir  string
	Checkout  string
	Block     LocalVerifyBlock
	// Secrets are redacted from every captured output before persistence.
	Secrets []string
	// LogWriter receives the redacted setup log (artifact store hook); may
	// be nil in tests.
	LogWriter func(name, content string) error
}

// SetupOutcome reports what the setup phase did.
type SetupOutcome struct {
	Performed bool
	Reused    bool
	// AlwaysRan reports the issue #220 liveness re-run: the cached one-shot
	// setup record was reused while the always steps executed again.
	AlwaysRan   bool
	Fingerprint string
	Record      LocalVerifySetupRecord
	Env         []string
	LogPath     string
}

// EnvironmentDir resolves the isolated toolchain root for the block under
// stateDir: <stateDir>/<environment_dir> or <stateDir>/toolchains.
func EnvironmentDir(stateDir string, blk LocalVerifyBlock) string {
	if blk.EnvironmentDir != "" {
		return filepath.Join(stateDir, blk.EnvironmentDir)
	}
	return filepath.Join(stateDir, "toolchains")
}

// LocalVerifySetupFingerprint is the content-addressed cache key: setup
// recipe + env map + runtime arch/OS + cache_key_files digests, versioned.
func LocalVerifySetupFingerprint(in SetupInput) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "v%d|id=%s|exec=%s\n", LocalVerifyVersion, in.ProjectID, in.Block.Executor)
	for _, step := range in.Block.Setup {
		fmt.Fprintf(h, "setup|once=%t|always=%t|%s\n", step.OncePerCacheKey, step.AlwaysRun, step.Run)
	}
	for _, key := range sortedMapKeys(in.Block.Env) {
		fmt.Fprintf(h, "env|%s=%s\n", key, in.Block.Env[key])
	}
	fmt.Fprintf(h, "runtime|%s/%s\n", runtime.GOOS, runtime.GOARCH)
	for _, rel := range in.Block.CacheKeyFiles {
		data, err := os.ReadFile(filepath.Join(in.Checkout, filepath.FromSlash(rel)))
		if err != nil {
			if os.IsNotExist(err) {
				fmt.Fprintf(h, "keyfile|missing|%s\n", rel)
				continue
			}
			return "", fmt.Errorf("cache_key_files: %s: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(h, "keyfile|%s|%x\n", rel, sum)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// VerifyEnvironment builds the isolated environment for setup and checks. It
// intentionally does NOT inherit the controller process environment: no
// Telegram/GitHub/model credentials can reach toolchain scripts. The toolchain
// root's bin directory is prepended to PATH; HOME and TMPDIR live under the
// persistent state dir so installs survive restarts and the rootfs stays
// read-only elsewhere.
func VerifyEnvironment(stateDir string, blk LocalVerifyBlock) []string {
	envDir := EnvironmentDir(stateDir, blk)
	env := []string{
		"PATH=" + filepath.Join(envDir, "bin") + ":/usr/local/bin:/usr/bin:/bin",
		"HOME=" + filepath.Join(stateDir, "verify-home"),
		"TMPDIR=" + filepath.Join(stateDir, "verify-tmp"),
		"LANG=C.UTF-8",
		// Issue #153 convention: installers reference the toolchain root via
		// $VERIFY_ENV_DIR (matches the proposed YAML in the ticket).
		"VERIFY_ENV_DIR=" + envDir,
	}
	for _, key := range sortedMapKeys(blk.Env) {
		env = append(env, key+"="+blk.Env[key])
	}
	return env
}

var _ = localVerifyEnvKeyReUnusedGuard

var localVerifyEnvKeyReUnusedGuard func(string) bool = localVerifyEnvKeyRe

// RunLocalVerifySetup executes (or reuses) the deterministic setup phase for
// one project. On any step failure it returns an error whose message starts
// with "local_verify setup BLOCKED" — the caller must fail the workflow; the
// checks never run and nothing is silently skipped.
func RunLocalVerifySetup(ctx context.Context, in SetupInput) (SetupOutcome, error) {
	var out SetupOutcome
	if in.Block.Setup == nil || len(in.Block.Setup) == 0 {
		out.Env = VerifyEnvironment(in.StateDir, in.Block)
		return out, nil
	}
	fp, err := LocalVerifySetupFingerprint(in)
	if err != nil {
		return out, fmt.Errorf("local_verify setup: %w", err)
	}
	out.Fingerprint = fp

	// Prepare the isolated, persistent environment roots.
	envDir := EnvironmentDir(in.StateDir, in.Block)
	for _, dir := range []string{envDir, filepath.Join(envDir, "bin"),
		filepath.Join(in.StateDir, "verify-home"), filepath.Join(in.StateDir, "verify-tmp")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return out, fmt.Errorf("local_verify setup: cannot create %s: %w", dir, err)
		}
	}
	out.Env = VerifyEnvironment(in.StateDir, in.Block)

	recordPath := filepath.Join(in.StateDir, "localverify.json")
	always, alwaysNum := alwaysSetupSteps(in.Block.Setup)
	// Issue #220: with liveness steps the fast path is skipped so the liveness
	// re-run happens under the per-project lock (a cached record alone is not
	// enough: the environment may be dead after a host reboot).
	if !in.Block.ForceRefresh && len(always) == 0 {
		if rec, err := loadLocalVerifyRecord(recordPath); err == nil && rec.Version == LocalVerifyVersion && rec.Fingerprint == fp {
			out.Reused = true
			out.Record = rec
			out.LogPath = "localverify-setup.log"
			return out, nil
		}
	}

	// Per-project cache lock: concurrent runs for the same project serialize
	// on the lock; a stale lock (>10 min) is stolen (crashed holder).
	release, err := acquireLocalVerifyLock(in.StateDir)
	if err != nil {
		return out, err
	}
	defer release()
	// Re-check the cache under the lock (another runner may have finished).
	// force_refresh bypasses reuse in BOTH checks above.
	if !in.Block.ForceRefresh {
		if rec, err := loadLocalVerifyRecord(recordPath); err == nil && rec.Version == LocalVerifyVersion && rec.Fingerprint == fp {
			if len(always) > 0 {
				return runAlwaysSetupSteps(ctx, in, always, alwaysNum, fp, rec, out)
			}
			out.Reused = true
			out.Record = rec
			out.LogPath = "localverify-setup.log"
			return out, nil
		}
	}

	rec := LocalVerifySetupRecord{
		Version:     LocalVerifyVersion,
		Fingerprint: fp,
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
		EnvKeys:     sortedMapKeys(in.Block.Env),
	}
	var log strings.Builder
	log.WriteString("# local_verify setup (issue #153)\n")
	fmt.Fprintf(&log, "fingerprint: %s\nruntime: %s/%s\nenv_dir: %s\n\n", fp, runtime.GOOS, runtime.GOARCH, envDir)

	fullNum := setupNumbering(len(in.Block.Setup))
	steps, err := runSetupSteps(ctx, in, in.Block.Setup, fullNum, &log, out.Env)
	if err != nil {
		return out, err
	}
	rec.Steps = steps

	rec.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	if err := saveLocalVerifyRecord(recordPath, rec); err != nil {
		return out, fmt.Errorf("local_verify setup: %w", err)
	}
	if in.LogWriter != nil {
		out.LogPath = "localverify-setup.log"
		if err := in.LogWriter(out.LogPath, redactSecrets(log.String(), in.Secrets)); err != nil {
			return out, fmt.Errorf("local_verify setup: %w", err)
		}
	}
	out.Performed = true
	out.Record = rec
	return out, nil
}

// alwaysSetupSteps returns the always (liveness) steps of a setup recipe
// together with their original 1-based positions, so the liveness log and the
// BLOCK message keep pointing at the recipe slot the operator wrote (issue
// #220).
func alwaysSetupSteps(steps []LocalVerifySetupStep) ([]LocalVerifySetupStep, []int) {
	var picked []LocalVerifySetupStep
	var numbering []int
	for i, s := range steps {
		if s.AlwaysRun {
			picked = append(picked, s)
			numbering = append(numbering, i+1)
		}
	}
	return picked, numbering
}

// setupNumbering builds the 1-based positions of a full setup recipe.
func setupNumbering(n int) []int {
	nums := make([]int, n)
	for i := range nums {
		nums[i] = i + 1
	}
	return nums
}

// runSetupSteps executes setup steps in order in the isolated environment,
// appending one redacted log section per step (numbering carries the original
// 1-based positions for the log and the BLOCK message). On the first failure
// it persists the log artifact and returns the #153 BLOCK error; writing the
// cache record stays the caller's responsibility.
func runSetupSteps(ctx context.Context, in SetupInput, steps []LocalVerifySetupStep, numbering []int, log *strings.Builder, env []string) ([]LocalVerifySetupStepRecord, error) {
	var recs []LocalVerifySetupStepRecord
	for i, step := range steps {
		started := time.Now().UTC()
		res := runCheckEnv(ctx, in.Checkout, step.Run, 30*time.Minute, env)
		redacted := redactSecrets(res.Output, in.Secrets)
		stepRec := LocalVerifySetupStepRecord{
			Run:          step.Run,
			ExitCode:     res.ExitCode,
			DurationMS:   time.Since(started).Milliseconds(),
			OutputDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(redacted))),
		}
		recs = append(recs, stepRec)
		fmt.Fprintf(log, "## setup[%d] `%s`\nexit=%d duration=%dms output_sha256=%s\n%s\n\n",
			numbering[i], step.Run, stepRec.ExitCode, stepRec.DurationMS, stepRec.OutputDigest, redacted)
		if stepRec.ExitCode != 0 {
			cause := "command failed"
			if res.TimedOut {
				cause = "timed out after 30m"
			}
			// Persist the diagnostics before failing: the artifact trail
			// explains the BLOCK without exposing secrets.
			if in.LogWriter != nil {
				_ = in.LogWriter("localverify-setup.log", redactSecrets(log.String(), in.Secrets))
			}
			return recs, fmt.Errorf("local_verify setup BLOCKED: step %d (`%s`) %s (exit %d); toolchain unavailable or installer failed — checks are blocked until setup succeeds",
				numbering[i], step.Run, cause, stepRec.ExitCode)
		}
	}
	return recs, nil
}

// runAlwaysSetupSteps re-runs the always (liveness) steps against a cached
// setup record (issue #220). The record is not modified — the one-shot
// installs stay cached — and only the redacted liveness log is persisted. A
// failing liveness step blocks with the #153 semantics: the checks never run
// against a dead environment.
func runAlwaysSetupSteps(ctx context.Context, in SetupInput, steps []LocalVerifySetupStep, numbering []int, fp string, rec LocalVerifySetupRecord, out SetupOutcome) (SetupOutcome, error) {
	var log strings.Builder
	log.WriteString("# local_verify setup liveness re-run (issue #220)\n")
	fmt.Fprintf(&log, "fingerprint: %s\n\n", fp)
	if _, err := runSetupSteps(ctx, in, steps, numbering, &log, out.Env); err != nil {
		return out, err
	}
	out.Reused = true
	out.AlwaysRan = true
	out.Record = rec
	out.LogPath = "localverify-setup.log"
	if in.LogWriter != nil {
		if err := in.LogWriter(out.LogPath, redactSecrets(log.String(), in.Secrets)); err != nil {
			return out, fmt.Errorf("local_verify setup: %w", err)
		}
	}
	return out, nil
}

func loadLocalVerifyRecord(path string) (LocalVerifySetupRecord, error) {
	var rec LocalVerifySetupRecord
	data, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		// A corrupt cache degrades to a re-run, never a block.
		return LocalVerifySetupRecord{}, err
	}
	return rec, nil
}

func saveLocalVerifyRecord(path string, rec LocalVerifySetupRecord) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// acquireLocalVerifyLock serializes setup per project (issue #153 scope:
// per-project cache locks). Stale locks older than 10 minutes are stolen.
func acquireLocalVerifyLock(stateDir string) (func(), error) {
	path := filepath.Join(stateDir, "localverify.lock")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("local_verify setup: %w", err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if !os.IsNotExist(err) {
			if st, serr := os.Stat(path); serr == nil && time.Since(st.ModTime()) > 10*time.Minute {
				_ = os.Remove(path)
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("local_verify setup: timed out waiting for the per-project setup lock (%s)", path)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// EnsureLocalVerify is the App-level hook: runs the setup phase for the
// effective (already project-selected) config before local checks execute.
// Projects without a local_verify block are a no-op (legacy behavior).
func (a *App) EnsureLocalVerify(ctx context.Context, issueNumber int) error {
	if a.cfg.LocalVerify == nil || len(a.cfg.LocalVerify.Setup) == 0 {
		return nil
	}
	secrets := collectCheckSecrets(a.cfg, telegramTokenOf(a))
	out, err := RunLocalVerifySetup(ctx, SetupInput{
		ProjectID: a.cfg.SelectedProjectID,
		StateDir:  a.cfg.StateDir,
		Checkout:  a.checkout,
		Block:     *a.cfg.LocalVerify,
		Secrets:   secrets,
		LogWriter: func(name, content string) error { return a.storeArtifact(issueNumber, name, content) },
	})
	if err != nil {
		return err
	}
	if out.Performed {
		log.Printf("local_verify setup completed for project %s (fingerprint %s)", a.cfg.SelectedProjectID, out.Fingerprint[:12])
	} else if out.AlwaysRan {
		log.Printf("local_verify liveness steps re-run on cached setup for project %s (fingerprint %s)", a.cfg.SelectedProjectID, out.Fingerprint[:12])
	} else if out.Reused {
		log.Printf("local_verify setup reused from cache for project %s (fingerprint %s)", a.cfg.SelectedProjectID, out.Fingerprint[:12])
	}
	return nil
}

// VerifyEnv returns the isolated environment for this project's local checks,
// or nil when no local_verify block applies (runCheck then uses the process
// environment — byte-identical legacy behavior).
func (a *App) VerifyEnv() []string {
	if a.cfg.LocalVerify == nil {
		return nil
	}
	return VerifyEnvironment(a.cfg.StateDir, *a.cfg.LocalVerify)
}
