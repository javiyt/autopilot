package autopilot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests cover the issue #150 state_dir resolution contract (AC-2, AC-5):
// native configs keep the historical ReadConfig resolution byte-for-byte, and
// container configs (config at/under the container root) apply the
// portable-default rule, the container-root guard, the read-only config-mount
// rejection, and the early writable validation.
//
// PI_AUTOPILOT_CONTAINER_ROOT is the documented test seam: each test points it
// at its own t.TempDir() layout, so no production path (image, Quadlet unit)
// ever sets it.

func clearContainerEnv(t *testing.T) {
	t.Helper()
	t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", "")
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
}

// TestResolveStateDirNativePreserved (AC-2): native configs (no container
// root, or a config outside it) keep today's exact behavior — required,
// relative values join against the config dir, then Abs-normalized.
func TestResolveStateDirNativePreserved(t *testing.T) {
	clearContainerEnv(t)

	t.Run("empty state_dir is rejected", func(t *testing.T) {
		_, err := ResolveStateDir(Config{Path: "/host/config/config.yaml"})
		if err == nil || err.Error() != "state_dir is required" {
			t.Fatalf("got %v, want 'state_dir is required'", err)
		}
	})

	t.Run("relative joins against the config dir", func(t *testing.T) {
		got, err := ResolveStateDir(Config{Path: "/host/proj/config.yaml", StateDir: "./autopilot-state"})
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join("/host/proj", "autopilot-state")
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("absolute is identity-normalized", func(t *testing.T) {
		got, err := ResolveStateDir(Config{Path: "/host/config.yaml", StateDir: "/srv/state/"})
		if err != nil {
			t.Fatal(err)
		}
		if got != "/srv/state" {
			t.Fatalf("got %s, want /srv/state", got)
		}
	})

	t.Run("config outside the container root stays native", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", root)
		got, err := ResolveStateDir(Config{Path: "/host/proj/config.yaml", StateDir: "./autopilot-state"})
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join("/host/proj", "autopilot-state")
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})
}

// TestResolveStateDirContainer (AC-2): the container resolution matrix —
// omitted, portable default, explicit absolute (inside/outside root),
// absolute under the read-only config mount, and other relative values.
func TestResolveStateDirContainer(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", root)
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
	cfgPath := filepath.Join(root, "config", "config.yaml")
	state := filepath.Join(root, "state")
	custom := filepath.Join(root, "custom")

	cases := []struct {
		name     string
		stateDir string
		envState string
		want     string
		wantErr  string
	}{
		{"omitted, env unset", "", "", state, ""},
		{"omitted, env set", "", custom, custom, ""},
		{"portable default, env unset", "./autopilot-state", "", state, ""},
		{"portable default, env set", "./autopilot-state", custom, custom, ""},
		{"explicit absolute inside root", filepath.Join(root, "data"), "", filepath.Join(root, "data"), ""},
		{"absolute outside root", "/nonexistent/state", "", "", "outside the container root"},
		{"absolute under config mount", filepath.Join(root, "config", "autopilot-state"), "", "", "read-only config mount"},
		{"relative other than portable", "./bad-state", "", "", "read-only config mount"},
		{"relative escaping the config dir", "../state", "", state, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envState != "" {
				t.Setenv("PI_AUTOPILOT_STATE_DIR", tc.envState)
			}
			got, err := ResolveStateDir(Config{Path: cfgPath, StateDir: tc.stateDir})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// TestResolveStateDirContainerUnwritableFailsEarly (AC-5): a container state
// target that cannot be created fails with the actionable "not usable"
// message (the read-only root/config cause, plus the operator fix), before
// any state mutation.
func TestResolveStateDirContainerUnwritableFailsEarly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: mode bits do not block writes")
	}
	root := t.TempDir()
	t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", root)
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
	cfgPath := filepath.Join(root, "config", "config.yaml")
	// The container root is read-only: MkdirAll(<root>/state) must fail with
	// the read-only cause, wrapped in the actionable fix.
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })

	_, err := ResolveStateDir(Config{Path: cfgPath, StateDir: "./autopilot-state"})
	if err == nil {
		t.Fatal("expected a failure for an uncreatable container state dir")
	}
	msg := err.Error()
	if !strings.Contains(msg, "not usable") || !strings.Contains(msg, root) {
		t.Fatalf("error must name the path and the not-usable cause: %q", msg)
	}
	if !strings.Contains(msg, containerStateEnvVar) {
		t.Fatalf("error must point at the fix (%s): %q", containerStateEnvVar, msg)
	}
	// No state dir was left behind.
	if _, statErr := os.Stat(filepath.Join(root, "state")); !os.IsNotExist(statErr) {
		t.Fatalf("state dir must not exist after the early failure: %v", statErr)
	}
}

// TestResolveStateDirContainerProbeCatchesReadOnlyDir (AC-5): an existing but
// non-writable state dir is caught by the create-and-remove probe (mkdir alone
// would pass on a pre-existing directory).
func TestResolveStateDirContainerProbeCatchesReadOnlyDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: mode bits do not block writes")
	}
	root := t.TempDir()
	t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", root)
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(state, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(state, 0o755) })

	_, err := ResolveStateDir(Config{Path: filepath.Join(root, "config", "config.yaml"), StateDir: state})
	if err == nil {
		t.Fatal("expected a failure for a non-writable existing state dir")
	}
	if !strings.Contains(err.Error(), "not writable") {
		t.Fatalf("error must report the probe cause: %q", err.Error())
	}
	// The probe file is never left behind.
	if _, statErr := os.Stat(filepath.Join(state, containerProbeName)); !os.IsNotExist(statErr) {
		t.Fatalf("probe file must not remain: %v", statErr)
	}
}

// TestReadConfigContainerPortableDefault (AC-2): the portable one-file config
// resolves through ReadConfig (env expansion + the container resolver) — with
// PI_AUTOPILOT_STATE_DIR unset the effective state dir is the persistent
// state mount, and with it set the env value wins.
func TestReadConfigContainerPortableDefault(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", root)
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
	cfgPath := filepath.Join(root, "config", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	source := "repo: owner/repo\n" +
		"state_dir: \"${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}\"\n" +
		"allowed_models: [m]\n" +
		"telegram_chat_id: 123\n" +
		"authorized_user_id: 987654321\n" +
		"models:\n" +
		"  investigate: {provider: ollama, id: m, thinking: low}\n" +
		"  plan: {provider: ollama, id: m, thinking: medium}\n" +
		"  implement: {provider: ollama, id: m, thinking: \"off\"}\n" +
		"  review: {provider: ollama, id: m, thinking: low}\n" +
		"  chat: {provider: ollama, id: m, thinking: low}\n"
	if err := os.WriteFile(cfgPath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}

	// Env unset: portable default -> persistent state mount.
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "state")
	if cfg.StateDir != want {
		t.Fatalf("env unset: got %s, want %s", cfg.StateDir, want)
	}
	if cfg.Path != cfgPath {
		t.Fatalf("cfg.Path not set by ReadConfig: %q", cfg.Path)
	}

	// Env set: the reference expands to the env value.
	t.Setenv("PI_AUTOPILOT_STATE_DIR", filepath.Join(root, "custom"))
	cfg, err = ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	want = filepath.Join(root, "custom")
	if cfg.StateDir != want {
		t.Fatalf("env set: got %s, want %s", cfg.StateDir, want)
	}

	// The ${VAR:-} empty-default form expands to "" with the env var unset,
	// which takes the omitted-state_dir branch (persistent state mount).
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
	sourceEmpty := strings.Replace(source, "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}", "${PI_AUTOPILOT_STATE_DIR:-}", 1)
	if err := os.WriteFile(cfgPath, []byte(sourceEmpty), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	want = filepath.Join(root, "state")
	if cfg.StateDir != want {
		t.Fatalf("empty-default form: got %s, want %s", cfg.StateDir, want)
	}
}

// TestReadConfigNativeRelativeUnchanged (AC-2): outside the container root the
// historical relative-to-config-dir resolution is preserved byte-for-byte.
func TestReadConfigNativeRelativeUnchanged(t *testing.T) {
	clearContainerEnv(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	source := "repo: owner/repo\nstate_dir: ./work\nallowed_models: [m]\n" +
		"telegram_chat_id: 123\n" +
		"authorized_user_id: 987654321\n" +
		"models:\n" +
		"  investigate: {provider: ollama, id: m, thinking: low}\n" +
		"  plan: {provider: ollama, id: m, thinking: medium}\n" +
		"  implement: {provider: ollama, id: m, thinking: \"off\"}\n" +
		"  review: {provider: ollama, id: m, thinking: low}\n" +
		"  chat: {provider: ollama, id: m, thinking: low}\n"
	if err := os.WriteFile(cfgPath, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "work")
	if cfg.StateDir != want {
		t.Fatalf("got %s, want %s", cfg.StateDir, want)
	}
}

// TestNewSupervisorContainerStateDirFailsBeforeMutation (AC-1/AC-5): the
// original regression — a relative (non-portable) state_dir under a container
// config resolves under the read-only config mount; the supervisor must fail
// BEFORE mkdir/lock/migration with the actionable message and leave the
// config mount untouched (no partial state).
func TestNewSupervisorContainerStateDirFailsBeforeMutation(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", root)
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
	cfgDir := filepath.Join(root, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("state_dir: ./bad-state\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Path:     cfgPath,
		StateDir: "./bad-state", // relative, non-portable -> under the ro config mount
		Projects: []Project{{ID: "alpha", Repo: "owner/repo"}},
	}
	_, err := NewSupervisor(cfg, "")
	if err == nil || !strings.Contains(err.Error(), "read-only config mount") {
		t.Fatalf("got %v, want the actionable config-mount error", err)
	}

	// The config mount is untouched: only the config file, no state dir, no
	// lock, no artifacts.
	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "config.yaml" {
			t.Fatalf("config mount mutated before the early failure: unexpected %s", e.Name())
		}
	}
	if _, statErr := os.Stat(filepath.Join(root, "state", "supervisor.lock")); !os.IsNotExist(statErr) {
		t.Fatalf("supervisor.lock must not exist before the early failure: %v", statErr)
	}
}
