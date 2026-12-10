package autopilot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Container state_dir resolution (issue #150).
//
// The portable one-file config ships:
//
//	state_dir: "${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}"
//
// In the container the config is mounted READ-ONLY at
// /autopilot/config/config.yaml. If PI_AUTOPILOT_STATE_DIR is unset (or the
// env expansion does not happen) the relative default resolves against the
// read-only config dir, and the supervisor's first state mutation fails
// mid-startup with a raw "read-only file system". This file is the single
// choke point through which every state_dir-consuming path resolves and
// validates the EFFECTIVE state dir before it mutates state.
//
// Native behavior is preserved exactly: an empty state_dir is still rejected
// ("state_dir is required") and relative values still resolve against the
// config directory (filepath.Abs semantics — against the working directory
// when the config has no Path, as before).
//
// Container mode is detected by the config path being at or under the
// container root (/autopilot in the image; PI_AUTOPILOT_CONTAINER_ROOT is a
// TEST SEAM ONLY and is never set in the image or by the Quadlet unit):
//   - an omitted state_dir, or the portable default ./autopilot-state (as
//     written, or as the expansion of ${PI_AUTOPILOT_STATE_DIR:-...} when the
//     env var is unset), resolves to PI_AUTOPILOT_STATE_DIR when set, else to
//     the persistent state mount /autopilot/state;
//   - an explicit absolute path is honored but must stay under the container
//     root and must never be under the read-only config mount /autopilot/config;
//   - any other relative value resolves against the config directory and is
//     then rejected when it lands on the read-only config mount;
//   - the resolved path is validated (mkdir + probe file) before any state
//     mutation, so a mis-configured container fails early with an actionable
//     message that names the path, the cause, and the fix — never a raw OS
//     error mid-run, and never credential material.
const (
	// containerRootDefault is the production container root (Containerfile).
	containerRootDefault = "/autopilot"
	// containerRootEnv is a TEST SEAM ONLY (the container integration test
	// sets it to a temp layout); it is never set in the image or by the
	// Quadlet unit, so production behavior is unaffected.
	containerRootEnv = "PI_AUTOPILOT_CONTAINER_ROOT"
	// containerStateEnvVar is the env reference used by the portable config.
	containerStateEnvVar = "PI_AUTOPILOT_STATE_DIR"
	// portableStateDefault is the portable one-file config's default after
	// the env reference is expanded with the env var unset.
	portableStateDefault = "./autopilot-state"
	// containerProbeName is the writable-probe file name (dot-prefixed,
	// created and removed during validation; never left behind).
	containerProbeName = ".autopilot-state-probe"
)

// ContainerRoot returns the container root: PI_AUTOPILOT_CONTAINER_ROOT
// (test seam) when set and non-empty, else /autopilot.
func ContainerRoot() (string, error) {
	if v := os.Getenv(containerRootEnv); v != "" {
		abs, err := filepath.Abs(v)
		if err != nil {
			return "", fmt.Errorf("%s %q: %w", containerRootEnv, v, err)
		}
		return abs, nil
	}
	return containerRootDefault, nil
}

// ContainerDefaultStateDir returns the persistent container state mount
// (<container root>/state, i.e. /autopilot/state in the image).
func ContainerDefaultStateDir() (string, error) {
	root, err := ContainerRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "state"), nil
}

// containerMode reports whether the loaded config lives at or under the
// container root. Native configs (path outside the root, or no path at all)
// keep today's behavior exactly.
func containerMode(configPath string) bool {
	if configPath == "" {
		return false
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return false
	}
	root, err := ContainerRoot()
	if err != nil {
		return false
	}
	if abs == root {
		return true
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	return rel != ".." && !hasParentRef(rel)
}

// hasParentRef reports whether a relative path contains a ".." element
// (a prefix string check alone would also match e.g. "..foo").
func hasParentRef(rel string) bool {
	rel = filepath.ToSlash(rel)
	if rel == ".." {
		return true
	}
	return len(rel) > 2 && rel[:2] == ".." && rel[2] == '/'
}

// resolveStateDirForLoad resolves the state_dir read from disk, keyed by the
// config path (which must already be set on cfg). This is the ReadConfig
// choke point: every config load passes through it.
func resolveStateDirForLoad(configPath, raw string) (string, error) {
	if containerMode(configPath) {
		return resolveContainerStateDir(configPath, raw)
	}
	// Native: today's exact behavior — required, relative values join
	// against the config directory, then Abs-normalized.
	if raw == "" {
		return "", errors.New("state_dir is required")
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(filepath.Dir(configPath), raw)
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	return abs, nil
}

// resolveContainerStateDir resolves the container-effective state dir per
// the issue #150 contract (see package comment). The value is expected
// already env-expanded (ReadConfig expands it before the resolve) and the
// returned path is always absolute and writable-validated.
func resolveContainerStateDir(configPath, raw string) (string, error) {
	root, err := ContainerRoot()
	if err != nil {
		return "", err
	}
	configDir := filepath.Dir(configPath)

	// Case 1: omitted, or the portable default (as written, or after the env
	// reference is expanded with the env var unset). Resolves to
	// PI_AUTOPILOT_STATE_DIR when set, else the persistent state mount.
	if raw == "" || raw == portableStateDefault {
		if env := os.Getenv(containerStateEnvVar); env != "" {
			abs, err := filepath.Abs(env)
			if err != nil {
				return "", fmt.Errorf("%s %q: %w", containerStateEnvVar, env, err)
			}
			if err := validateContainerStatePath(abs, root); err != nil {
				return "", err
			}
			return abs, nil
		}
		def, err := ContainerDefaultStateDir()
		if err != nil {
			return "", err
		}
		return def, nil
	}

	// Case 2: an explicit absolute path (or an env expansion to one) is
	// honored but must stay under the container root, off the config mount.
	if filepath.IsAbs(raw) {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", fmt.Errorf("container state_dir %q: %w", raw, err)
		}
		if err := validateContainerStatePath(abs, root); err != nil {
			return "", err
		}
		return abs, nil
	}

	// Case 3: any other relative value resolves against the config directory
	// (as a native relative value would) and then hits the guard: it is
	// rejected when it lands on the read-only config mount.
	abs, err := filepath.Abs(filepath.Join(configDir, raw))
	if err != nil {
		return "", fmt.Errorf("container state_dir %q: %w", raw, err)
	}
	if err := validateContainerStatePath(abs, root); err != nil {
		return "", err
	}
	return abs, nil
}

// validateContainerStatePath enforces the container layout invariants on a
// resolved absolute state path: it must stay under the container root and
// must never be the read-only config mount or a path beneath it.
func validateContainerStatePath(abs, root string) error {
	if abs != root {
		if rel, err := filepath.Rel(root, abs); err != nil || rel == ".." || hasParentRef(rel) {
			return fmt.Errorf(
				"container state_dir %s is outside the container root %s; point state_dir at the persistent state volume (e.g. /autopilot/state)",
				abs, root)
		}
	}
	configMount := filepath.Join(root, "config")
	if abs == configMount || isUnder(abs, configMount) {
		return fmt.Errorf(
			"container state_dir %s is under the read-only config mount %s; set state_dir to an absolute path under %s (e.g. %s) or export %s, and bind-mount a read-write state volume",
			abs, configMount, root, filepath.Join(root, "state"), containerStateEnvVar)
	}
	return nil
}

// isUnder reports whether p is a path strictly beneath dir (abs paths).
func isUnder(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !hasParentRef(rel)
}

// ResolveStateDir resolves and validates cfg.StateDir for the deployment
// the config belongs to (container mode by config path, native otherwise).
// It is the startup/CLI choke point: every entry point that creates, opens,
// locks or reports state MUST call it before its first state mutation or
// lock acquisition, and use the returned path. Native configs are identity
// (relative paths keep working-directory semantics). The returned error is
// fail-fast and actionable: it names the offending path, the cause, and the
// operator fix, and it never contains credential material.
func ResolveStateDir(cfg Config) (string, error) {
	dir, err := resolveStateDirForLoad(cfg.Path, cfg.StateDir)
	if err != nil {
		return "", err
	}
	if containerMode(cfg.Path) {
		if err := ensureStateDirWritable(dir); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// ensureStateDirWritable validates that dir exists (creating it) and is
// writable via a create-and-remove probe file. It is called only in
// container mode, BEFORE any state mutation, so a mis-configured container
// fails at startup with the OS cause wrapped in the actionable fix.
func ensureStateDirWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf(
			"container state_dir %s is not usable: %w — set state_dir to an absolute path under /autopilot (e.g. /autopilot/state) or export %s, and bind-mount a read-write state volume to /autopilot/state",
			dir, err, containerStateEnvVar)
	}
	probe := filepath.Join(dir, containerProbeName)
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf(
			"container state_dir %s is not writable: %w — set state_dir to an absolute path under /autopilot (e.g. /autopilot/state) or export %s, and bind-mount a read-write state volume to /autopilot/state",
			dir, err, containerStateEnvVar)
	}
	_ = f.Close()
	if err := os.Remove(probe); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("container state_dir %s is not writable: removing probe %s: %w", dir, probe, err)
	}
	return nil
}

// ReadAuditStateDir extracts ONLY state_dir from a config YAML (issue #135).
// The context-growth audit is read-only telemetry analysis and must remain
// runnable with a partially configured or deliberately incomplete config:
// it reads the file without full runtime validation (models, Telegram,
// allowed_models are irrelevant to an audit). Env references get the same
// minimal ${VAR:-default}/${VAR} expansion the runtime applies. Never writes.
func ReadAuditStateDir(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var probe struct {
		StateDir string `yaml:"state_dir"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	dir := expandEnv(strings.TrimSpace(probe.StateDir))
	if dir == "" {
		return "", fmt.Errorf("%s: state_dir is required for context-audit", path)
	}
	return dir, nil
}
