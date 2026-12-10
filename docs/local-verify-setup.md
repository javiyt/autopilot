# Per-project local_verify setup (issue #153)

Projects that need SDKs the controller image intentionally does not carry
(Java, Android, Rust, ...) can declare **per-project bootstrap/setup
commands** in the multi-project YAML. Autopilot provisions an isolated
toolchain under the project's persistent state directory and runs the
configured checks in that environment — without changing the controller
image and **without `act`**.

## Configuration

```yaml
projects:
  - id: java-service
    repo: example/java-service
    local_verify:
      executor: native
      environment_dir: ./toolchains/java-service
      untrusted_setup_allowed: true
      setup:
        - run: ./tools/install-jdk.sh "$VERIFY_ENV_DIR"
          once_per_cache_key: true
      env:
        JAVA_HOME: "${VERIFY_ENV_DIR}/jdk"
      checks:
        - ./gradlew --no-daemon test
      cache_key_files:
        - gradle/wrapper/gradle-wrapper.properties
        - gradle/libs.versions.toml

  - id: rust-service
    repo: example/rust-service
    local_verify:
      executor: native
      environment_dir: ./toolchains/rust-service
      untrusted_setup_allowed: true
      setup:
        - run: ./tools/install-rust-toolchain.sh "$VERIFY_ENV_DIR"
      checks:
        - cargo test --locked
        - cargo clippy --locked -- -D warnings
      cache_key_files:
        - rust-toolchain.toml
        - Cargo.lock
```

A global `local_verify:` block (same schema) provides the default for every
project; a project's own block overrides the global block wholesale, and its
`checks:` list becomes the project's effective check commands. Projects
without the section keep their existing behavior byte-for-byte.

Schema rules (enforced at config load):

- `executor`: only `native` (or absent). Any other value — including `act`,
  which this feature explicitly does not use — rejects the config.
- `environment_dir`: relative to the project state dir; absolute paths and
  `..` segments are rejected. Default `<state_dir>/toolchains`.
- `setup` non-empty requires the explicit opt-in
  `untrusted_setup_allowed: true` — setup scripts are repository code.
- `env` keys must be valid environment variable names; values are
  `${ENV}`-expanded at load like the rest of the config.
- `cache_key_files` entries are repo-relative with no `..` segments.

## Execution model

1. **Setup phase** runs BEFORE the baseline and local_verify phases. Each
   `setup[].run` executes via `sh -c` in the checkout with the isolated
   environment below. Any non-zero exit or timeout **blocks the whole phase
   with diagnostics** (`local_verify setup BLOCKED: step N ...`) — checks
   never run on an unprovisioned toolchain, and nothing is silently skipped
   or green.
2. **Checks** then run in the SAME environment (cwd, PATH, JAVA_HOME,
   CARGO_HOME, ANDROID_SDK_ROOT — whatever `env` declares), so the toolchain
   setup and the checks it provisioned are tested together.
3. Everything lives under the project's state dir (`localverify.json`,
   `localverify.lock`, the toolchain root, `verify-home/`, `verify-tmp/`),
   so it survives restarts and works on read-only-rootfs rootless Podman
   with a persistent mounted state directory. Nothing is installed into the
   controller image or globally on the host; no root/sudo/apt.

### Isolated environment (no credential leaks)

Setup and checks get a constructed environment, NOT the controller's
process environment: Telegram, GitHub and model credentials cannot reach a
toolchain installer or a check command. The environment is:

- `PATH` = `<toolchain>/bin:/usr/local/bin:/usr/bin:/bin`
- `HOME`, `TMPDIR` under the project state dir
- `VERIFY_ENV_DIR` = the toolchain root (what installers should target)
- the block's own `env:` map (per-project; never shared across projects)

## Caching and invalidation

A content-addressed fingerprint (versioned) mixes: the setup recipe, the
`env` map, the runtime GOOS/GOARCH, and the sha256 of each
`cache_key_files` entry. The verified setup result is cached in
`<state>/localverify.json`:

- identical fingerprint → setup is reused (skipped, logged as reuse);
- recipe / env / lockfile change → setup re-runs;
- `force_refresh: true` → opt out of caching for a run;
- a failed setup never writes a cache record; a corrupt record degrades to
  a re-run, never a block;
- concurrent runs for one project serialize on `localverify.lock` (locks
  older than 10 minutes are stolen after a crash).

Setup evidence is persisted to the project's external artifacts: exact
commands, exit codes, per-step duration, digests, timings, cache key and
runtime architecture, with stdout/stderr **redacted** against the configured
secret set before storage.

## Security posture

- Setup commands may execute untrusted repository code (that is the point:
  the repo ships its own installers). Hence the explicit per-block opt-in.
- **`native` mode is NOT a security sandbox.** Isolation comes from
  per-project state dirs, the constructed (credential-free) environment and
  the unprivileged container user — not from the shell. A hostile setup
  script can still damage the state volume; only grant this feature to
  repositories whose tooling you trust.
- ARM64 limitations (notably Android SDK components without arm64
  builds) surface as setup failures → BLOCKED with the installer's output,
  never a silent pass. For nonportable checks, use the SHA-pinned GitHub
  Actions remote fallback (`remote_checks`, issue #9) instead.

## Investigating a failure

- `local_verify setup BLOCKED` → read the `localverify-setup.log` artifact
  (redacted output of every step) and the fingerprint/arch line it records.
- Installer unavailable for this CPU/OS → the message names the failing
  step; fix the installer, or route via remote checks.
- Stale toolchain after a lockfile bump → automatic: `cache_key_files`
  digest change invalidates the cache. Force with `force_refresh: true`.
- Suspect environment bleed → remember the environment is constructed, not
  inherited; add missing variables via the block's `env:` map.