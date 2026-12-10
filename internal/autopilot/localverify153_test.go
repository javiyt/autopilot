package autopilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func validLocalVerify() LocalVerifyBlock {
	return LocalVerifyBlock{
		Executor:              "native",
		UntrustedSetupAllowed: true,
		Setup:                 []LocalVerifySetupStep{{Run: "mkdir -p \"$VERIFY_ENV_DIR/toolchain\"", OncePerCacheKey: true}},
		Env:                   map[string]string{"JAVA_HOME": "/toolchains/java"},
		Checks:                []string{"./gradlew test"},
		CacheKeyFiles:         []string{"gradle/libs.versions.toml"},
		EnvironmentDir:        "toolchains/java-service",
	}
}

func setupInput(t *testing.T) SetupInput {
	t.Helper()
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	checkout := filepath.Join(dir, "checkout")
	for _, d := range []string{stateDir, checkout} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(checkout, "gradle"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "gradle", "libs.versions.toml"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	return SetupInput{ProjectID: "java-service", StateDir: stateDir, Checkout: checkout, Block: validLocalVerify()}
}

func TestLocalVerifyValidation(t *testing.T) {
	if err := ValidateLocalVerify("p", nil, "/s"); err != nil {
		t.Fatalf("nil block must validate: %v", err)
	}
	mutators := map[string]func(*LocalVerifyBlock){
		"act-executor":        func(b *LocalVerifyBlock) { b.Executor = "act" },
		"abs-envdir":          func(b *LocalVerifyBlock) { b.EnvironmentDir = "/etc/passwd" },
		"parent-envdir":       func(b *LocalVerifyBlock) { b.EnvironmentDir = "../escape" },
		"setup-without-optin": func(b *LocalVerifyBlock) { b.UntrustedSetupAllowed = false },
		"empty-setup-run":     func(b *LocalVerifyBlock) { b.Setup[0].Run = "  " },
		"empty-check":         func(b *LocalVerifyBlock) { b.Checks = []string{""} },
		"bad-env-key":         func(b *LocalVerifyBlock) { b.Env = map[string]string{"bad key": "x"} },
		"lower-env-key":       func(b *LocalVerifyBlock) { b.Env = map[string]string{"Bad_Key": "x"} },
		"unsafe-keyfile":      func(b *LocalVerifyBlock) { b.CacheKeyFiles = []string{"../../secret"} },
	}
	for name, mutate := range mutators {
		b := validLocalVerify()
		mutate(&b)
		if err := ValidateLocalVerify("p", &b, "/s"); err == nil {
			t.Fatalf("%s: invalid block accepted", name)
		}
	}
	ok := validLocalVerify()
	ok.Setup = nil
	ok.UntrustedSetupAllowed = false // no setup => no opt-in needed
	if err := ValidateLocalVerify("p", &ok, "/s"); err != nil {
		t.Fatalf("setup-free block rejected: %v", err)
	}
}

func TestLocalVerifySetupSuccessCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()
	in := setupInput(t)
	var logs []string
	in.LogWriter = func(name, content string) error { logs = append(logs, name); return nil }

	out, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out.Performed {
		t.Fatalf("setup failed: %v performed=%v", err, out.Performed)
	}
	if len(out.Record.Steps) != 1 || out.Record.Steps[0].ExitCode != 0 {
		t.Fatalf("bad step record: %+v", out.Record.Steps)
	}
	if len(logs) != 1 {
		t.Fatalf("setup log not persisted")
	}

	// Repeat: cache reuse, no re-execution.
	out2, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out2.Reused {
		t.Fatalf("expected reuse: %v reused=%v", err, out2.Reused)
	}

	// Recipe change invalidates.
	in.Block.Setup[0].Run = "echo changed"
	out3, err := RunLocalVerifySetup(ctx, in)
	if err != nil || !out3.Performed || out3.Fingerprint == out.Fingerprint {
		t.Fatalf("recipe change must re-run setup: %v", err)
	}

	// cache_key_files content change invalidates.
	out4, _ := RunLocalVerifySetup(ctx, in)
	if !out4.Reused {
		t.Fatal("expected reuse after re-run")
	}
	if err := os.WriteFile(filepath.Join(in.Checkout, "gradle", "libs.versions.toml"), []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	out5, _ := RunLocalVerifySetup(ctx, in)
	if out5.Reused {
		t.Fatal("lockfile change must invalidate the setup cache")
	}

	// env change invalidates.
	out6, _ := RunLocalVerifySetup(ctx, in)
	if !out6.Reused {
		t.Fatal("expected reuse")
	}
	in.Block.Env["JAVA_HOME"] = "/toolchains/java17"
	out7, _ := RunLocalVerifySetup(ctx, in)
	if out7.Reused {
		t.Fatal("env change must invalidate the setup cache")
	}

	// Force refresh re-runs even when the fingerprint matches.
	in.Block.ForceRefresh = true
	out8, _ := RunLocalVerifySetup(ctx, in)
	if !out8.Performed {
		t.Fatal("force_refresh must re-run setup")
	}
}

func TestLocalVerifySetupFailureBlocks(t *testing.T) {
	in := setupInput(t)
	in.Block.Setup = []LocalVerifySetupStep{{Run: "echo boom >&2; exit 3"}}
	var logWritten string
	in.LogWriter = func(name, content string) error { logWritten = content; return nil }
	_, err := RunLocalVerifySetup(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "BLOCKED") {
		t.Fatalf("setup failure must block with diagnostics: %v", err)
	}
	if logWritten == "" {
		t.Fatal("failure diagnostics must still persist the redacted log")
	}
	// The cache must NOT record a failed setup.
	if _, statErr := os.Stat(filepath.Join(in.StateDir, "localverify.json")); statErr == nil {
		t.Fatal("failed setup must not write a cache record")
	}
}

func TestLocalVerifySecretRedaction(t *testing.T) {
	in := setupInput(t)
	in.Block.Setup = []LocalVerifySetupStep{{Run: "echo fake-marker-value secret=token-abc123XYZ"}}
	in.Secrets = []string{"fake-marker-value", "token-abc123XYZ"}
	var log string
	in.LogWriter = func(name, content string) error { log = content; return nil }
	_, err := RunLocalVerifySetup(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log, "fake-marker-value") {
		t.Fatal("setup output must be redacted before persistence")
	}
}

func TestLocalVerifyEnvironmentIsolation(t *testing.T) {
	// The isolated environment never inherits the controller process env.
	os.Setenv("PI_LOCALVERIFY_LEAK", "leaked-value")
	defer os.Unsetenv("PI_LOCALVERIFY_LEAK")
	in := setupInput(t)
	in.Block.Setup = []LocalVerifySetupStep{{Run: "env"}}
	res := runCheckEnv(context.Background(), in.Checkout, in.Block.Setup[0].Run, time.Minute, VerifyEnvironment(in.StateDir, in.Block))
	if strings.Contains(res.Output, "PI_LOCALVERIFY_LEAK") || strings.Contains(res.Output, "leaked-value") {
		t.Fatal("controller credentials must not reach the setup environment")
	}
	envDir := EnvironmentDir(in.StateDir, in.Block)
	env := VerifyEnvironment(in.StateDir, in.Block)
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, filepath.Join(envDir, "bin")) {
		t.Fatal("toolchain bin must be on PATH")
	}
	if !strings.Contains(joined, "JAVA_HOME=/toolchains/java") {
		t.Fatal("block env must be applied")
	}
	// Projects never share environments: distinct state dirs + ids.
	other := validLocalVerify()
	other.Env = map[string]string{"JAVA_HOME": "/toolchains/other"}
	otherEnv := VerifyEnvironment("/state/rust-svc", other)
	if strings.Join(otherEnv, "\n") == joined {
		t.Fatal("projects must not share toolchain environments")
	}
}

func TestLocalVerifyNoSetupNoop(t *testing.T) {
	in := setupInput(t)
	in.Block.Setup = nil
	out, err := RunLocalVerifySetup(context.Background(), in)
	if err != nil || out.Performed || out.Reused {
		t.Fatalf("setup-free block must be a no-op: %v %+v", err, out)
	}
	if len(out.Env) == 0 {
		t.Fatal("checks still get the isolated environment")
	}
}

func TestLocalVerifyStaleLockStolen(t *testing.T) {
	in := setupInput(t)
	lock := filepath.Join(in.StateDir, "localverify.lock")
	if err := os.MkdirAll(in.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-20 * time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	out, err := RunLocalVerifySetup(context.Background(), in)
	if err != nil || !out.Performed {
		t.Fatalf("stale lock must not deadlock setup: %v", err)
	}
}

func TestLocalVerifyCorruptCacheReruns(t *testing.T) {
	in := setupInput(t)
	if _, err := RunLocalVerifySetup(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(in.StateDir, "localverify.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := RunLocalVerifySetup(context.Background(), in)
	if err != nil || !out.Performed {
		t.Fatalf("corrupt cache must degrade to a re-run: %v", err)
	}
}

func TestLocalVerifyYAMLSchema(t *testing.T) {
	var cfg Config
	yamlSrc := `
projects:
  - id: java-service
    repo: example/java-service
    local_verify:
      executor: native
      environment_dir: ./toolchains/java-service
      untrusted_setup_allowed: true
      setup:
        - run: ./tools/install-jdk.sh "$VERIFY_HOME"
          once_per_cache_key: true
      env:
        JAVA_HOME: "${VERIFY_ENV_DIR}/jdk"
      checks:
        - ./gradlew --no-daemon test
      cache_key_files:
        - gradle/wrapper/gradle-wrapper.properties
  - id: rust-service
    repo: example/rust-service
    local_verify:
      executor: native
      untrusted_setup_allowed: true
      setup:
        - run: ./tools/install-rust-toolchain.sh "$VERIFY_HOME"
      checks:
        - cargo test --locked
`
	if err := yaml.Unmarshal([]byte(yamlSrc), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Projects) != 2 || cfg.Projects[0].LocalVerify == nil {
		t.Fatal("yaml schema mismatch")
	}
	b := cfg.Projects[0].LocalVerify
	if b.Executor != "native" || !b.UntrustedSetupAllowed || len(b.Setup) != 1 || !b.Setup[0].OncePerCacheKey {
		t.Fatalf("yaml decode mismatch: %+v", b)
	}
	if b.Env["JAVA_HOME"] != "${VERIFY_ENV_DIR}/jdk" || len(b.CacheKeyFiles) != 1 || len(b.Checks) != 1 {
		t.Fatalf("yaml decode mismatch: %+v", b)
	}
	// Both example projects from issue #153 validate against the state dirs.
	if err := ValidateLocalVerify(cfg.Projects[0].ID, cfg.Projects[0].LocalVerify, "/state/java"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLocalVerify(cfg.Projects[1].ID, cfg.Projects[1].LocalVerify, "/state/rust"); err != nil {
		t.Fatal(err)
	}
}

func TestLocalVerifySelectProjectMerge(t *testing.T) {
	dir := t.TempDir()
	base := Config{StateDir: filepath.Join(dir, "state"), Models: map[string]ModelProfile{}, AllowedModels: []string{"m"}}
	for _, role := range []string{"investigate", "plan", "implement", "review", "chat"} {
		base.Models[role] = ModelProfile{ID: "m"}
	}
	global := validLocalVerify()
	base.LocalVerify = &global
	pa := validLocalVerify()
	pa.Checks = []string{"cargo test --locked"}
	enabled := true
	base.Projects = []Project{
		{ID: "java", Repo: "o/java", LocalVerify: &pa, Enabled: &enabled},
	}
	base.Path = filepath.Join(dir, "config.yaml")
	eff, err := base.SelectProject("java")
	if err != nil {
		t.Fatal(err)
	}
	if eff.LocalVerify == nil || len(eff.LocalVerify.Checks) != 1 || eff.CheckCommands[0] != "cargo test --locked" {
		t.Fatalf("project local_verify must override the global block and checks: %+v", eff.LocalVerify)
	}
	// A project without its own block inherits the global block verbatim.
	base.Projects[0].LocalVerify = nil
	eff2, err := base.SelectProject("java")
	if err != nil {
		t.Fatal(err)
	}
	if eff2.LocalVerify != base.LocalVerify {
		t.Fatal("nil project block must inherit the global block")
	}
}

func TestLocalVerifyFingerprintStabilityAndIsolation(t *testing.T) {
	in := setupInput(t)
	fp1, err := LocalVerifySetupFingerprint(in)
	if err != nil {
		t.Fatal(err)
	}
	fp2, _ := LocalVerifySetupFingerprint(in)
	if fp1 != fp2 {
		t.Fatal("fingerprint must be deterministic")
	}
	other := in
	other.ProjectID = "rust-service"
	fp3, _ := LocalVerifySetupFingerprint(other)
	if fp1 == fp3 {
		t.Fatal("different projects must not share a cache identity")
	}
	// Missing lockfile degrades to a stable "missing" entry, never an error.
	in.Block.CacheKeyFiles = []string{"does-not-exist.toml"}
	if _, err := LocalVerifySetupFingerprint(in); err != nil {
		t.Fatalf("missing cache key file must not error: %v", err)
	}
}
