// Package endtoend — issue #150 container state_dir fixtures.
//
// These fixtures drive the real exported seam (autopilot.NewSupervisor) over a
// container layout (config at/under the container root) with the stub pi/gh
// binaries, and prove the issue #150 contract at the supervisor startup path:
//
//   - the portable relative default resolves to the persistent state mount,
//     and every startup artifact lands only there — never under the read-only
//     config mount (AC-3/AC-4);
//   - a mis-configured relative state_dir fails BEFORE any state mutation or
//     lock acquisition, with the actionable diagnostic (AC-1/AC-5).
//
// The true read-only filesystem and the non-root (1000:1000) container user
// are exercised by the image CI steps (docker run with the read-only config
// mount) and the Quadlet host smoke; the Go-level guard makes the failure
// deterministic without needing a read-only mount or root.
package endtoend

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

// containerLayout builds a container-root temp layout:
//
//	<root>/config/config.yaml   (the read-only config mount in the image)
//	<root>/state                (the persistent state volume target)
//
// and points the documented test seam (PI_AUTOPILOT_CONTAINER_ROOT) at <root>.
// It returns the root, the config path, and the expected persistent state dir.
func containerLayout(t *testing.T, configBody string) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("PI_AUTOPILOT_CONTAINER_ROOT", root)
	t.Setenv("PI_AUTOPILOT_STATE_DIR", "")
	cfgDir := filepath.Join(root, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(configBody), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, cfgPath, filepath.Join(root, "state")
}

// assertConfigMountUntouched fails when the config mount holds anything but
// config.yaml — the whole point of the issue #150 guard is that no state
// artifact ever lands on the read-only config mount.
func assertConfigMountUntouched(t *testing.T, cfgDir string) {
	t.Helper()
	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "config.yaml" {
			t.Fatalf("config mount holds an unexpected entry %q (state leaked onto the config mount)", e.Name())
		}
	}
}

// TestE2EContainerPortableStateDir (issue #150, AC-3/AC-4): a supervisor
// started from the container layout with the portable relative default
// state_dir (env var unset) resolves to the persistent state mount and creates
// every startup artifact only there.
func TestE2EContainerPortableStateDir(t *testing.T) {
	env := installStubs(t)
	makeBareOrigin(t)
	root, cfgPath, stateDir := containerLayout(t,
		"repo: fixture/repo-a\nstate_dir: \"${PI_AUTOPILOT_STATE_DIR:-./autopilot-state}\"\n")
	_ = root

	cfg := baseCfg(stateDir, projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil))
	cfg.Path = cfgPath
	// The value the portable config resolves to with the env var unset — the
	// supervisor's resolver must map it to the persistent state mount.
	cfg.StateDir = "./autopilot-state"

	sup := startSupervisor(t, cfg)

	// Startup artifacts land under the persistent state mount only.
	mustExist(t, filepath.Join(stateDir, "supervisor.lock"))
	mustExist(t, filepath.Join(stateDir, "alpha"))
	// The managed Pi tree (synced during runner construction) is under the
	// persistent mount too.
	mustExist(t, filepath.Join(stateDir, "pi", "agent", "models.json"))
	assertConfigMountUntouched(t, filepath.Dir(cfgPath))

	// The supervisor is live over the resolved state dir.
	if status := sup.Status(); !strings.Contains(status, "alpha") {
		t.Errorf("supervisor status missing the project: %s", status)
	}
	_ = env
}

// TestE2EContainerBadStateDirFailsBeforeMutation (issue #150, AC-1/AC-5): the
// original regression. A relative (non-portable) state_dir under a container
// config resolves under the read-only config mount; NewSupervisor must fail
// before mkdir/lock/migration with the actionable diagnostic and leave every
// mount untouched (no partial state, no lock).
func TestE2EContainerBadStateDirFailsBeforeMutation(t *testing.T) {
	installStubs(t)
	_, cfgPath, stateDir := containerLayout(t, "state_dir: ./bad-state\n")

	cfg := baseCfg(stateDir, projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil))
	cfg.Path = cfgPath
	cfg.StateDir = "./bad-state" // relative, non-portable -> under the ro config mount

	_, err := autopilot.NewSupervisor(cfg, "")
	if err == nil || !strings.Contains(err.Error(), "read-only config mount") {
		t.Fatalf("got %v, want the actionable config-mount error before mutation", err)
	}
	// No mutation happened anywhere: the config mount is untouched and no
	// lock/state tree was created under the persistent mount.
	assertConfigMountUntouched(t, filepath.Dir(cfgPath))
	mustNotExist(t, filepath.Join(stateDir, "supervisor.lock"))
	mustNotExist(t, filepath.Join(stateDir, "alpha"))
}
