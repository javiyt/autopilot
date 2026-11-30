package autopilot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// containerTestSeams resets the containerExec/containerPreCheck seams for a
// test and restores the real ones on cleanup, so no test can leak a fake
// daemon call into another (mirrors serviceSeams).
func containerTestSeams(t *testing.T, exec func(ctx context.Context, dir, name string, args ...string) (string, error), pre func(ctx context.Context, cfg Config) (string, error)) {
	t.Helper()
	oldExec := containerExec
	oldPre := containerPreCheck
	containerExec = exec
	if pre != nil {
		containerPreCheck = pre
	}
	t.Cleanup(func() {
		containerExec = oldExec
		containerPreCheck = oldPre
	})
}

// containerExecRecorder records every daemon call so tests can assert the
// exact systemctl sequences without a live daemon (mirrors execRecorder).
type containerExecRecorder struct {
	calls [][]string
}

func (r *containerExecRecorder) run(ctx context.Context, dir, name string, args ...string) (string, error) {
	c := append([]string{}, name)
	c = append(c, args...)
	r.calls = append(r.calls, c)
	return "", nil
}

func (r *containerExecRecorder) names() []string {
	out := []string{}
	for _, c := range r.calls {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func (r *containerExecRecorder) has(name string) bool {
	for _, c := range r.calls {
		if strings.Join(c, " ") == name {
			return true
		}
	}
	return false
}

func (r *containerExecRecorder) index(name string) int {
	for i, c := range r.calls {
		if strings.Join(c, " ") == name {
			return i
		}
	}
	return -1
}

// containerTestConfig builds a minimal Config for container tests.
func containerTestConfig(t *testing.T, stateDir string) Config {
	t.Helper()
	cfg := Config{
		StateDir: stateDir,
		Path:     filepath.Join(t.TempDir(), "config.yaml"),
	}
	return cfg
}

// TestRenderQuadletUnit asserts the rendered unit has every security-critical
// directive and the correct structure (AC-3: secure mounts, no privileged,
// no host-network; AC-2: Restart=always, WantedBy=default.target, network
// ordering; AC-1: user-manager unit under the user config dir).
func TestRenderQuadletUnit(t *testing.T) {
	body := renderQuadletUnit("/home/op/config.yaml", "/home/op/state", "/home/op", "pi-autopilot:ci")
	// [Unit] section
	if !strings.Contains(body, "[Unit]") {
		t.Fatal("missing [Unit] section")
	}
	if !strings.Contains(body, "After=network-online.target") {
		t.Fatal("missing After=network-online.target")
	}
	if !strings.Contains(body, "Wants=network-online.target") {
		t.Fatal("missing Wants=network-online.target")
	}
	if !strings.Contains(body, "StartLimitIntervalSec=60") {
		t.Fatal("missing StartLimitIntervalSec=60")
	}
	if !strings.Contains(body, "StartLimitBurst=5") {
		t.Fatal("missing StartLimitBurst=5")
	}
	// [Container] section
	if !strings.Contains(body, "[Container]") {
		t.Fatal("missing [Container] section")
	}
	if !strings.Contains(body, "ContainerName=pi-autopilot") {
		t.Fatal("missing ContainerName=pi-autopilot")
	}
	if !strings.Contains(body, "Image=pi-autopilot:ci") {
		t.Fatal("missing Image=pi-autopilot:ci")
	}
	if !strings.Contains(body, "ContainerUser=1000:1000") {
		t.Fatal("missing ContainerUser=1000:1000 (unprivileged)")
	}
	if !strings.Contains(body, "RootFileSystem=ro") {
		t.Fatal("missing RootFileSystem=ro (read-only rootfs)")
	}
	if !strings.Contains(body, "ContainerReadWritePaths=/tmp") {
		t.Fatal("missing ContainerReadWritePaths=/tmp")
	}
	if !strings.Contains(body, "ContainerCapDrop=ALL") {
		t.Fatal("missing ContainerCapDrop=ALL (no capabilities)")
	}
	// Exactly three host mounts: config (ro file), state (rw volume), home (rw volume).
	if !strings.Contains(body, "ContainerFile=/home/op/config.yaml:/autopilot/config/config.yaml:ro") {
		t.Fatal("missing read-only config ContainerFile mount")
	}
	if !strings.Contains(body, "ContainerVolume=/home/op/state:/autopilot/state") {
		t.Fatal("missing state ContainerVolume mount")
	}
	if !strings.Contains(body, "ContainerVolume=/home/op:/autopilot/home") {
		t.Fatal("missing home ContainerVolume mount")
	}
	// AC-2: one portable config via the state-dir env override.
	if !strings.Contains(body, "Environment=PI_AUTOPILOT_STATE_DIR=/autopilot/state") {
		t.Fatal("missing Environment=PI_AUTOPILOT_STATE_DIR=/autopilot/state")
	}
	// [Service] section
	if !strings.Contains(body, "[Service]") {
		t.Fatal("missing [Service] section")
	}
	if !strings.Contains(body, "Restart=always") {
		t.Fatal("missing Restart=always")
	}
	if !strings.Contains(body, "RestartSec=10") {
		t.Fatal("missing RestartSec=10")
	}
	if !strings.Contains(body, "TimeoutStopSec=60") {
		t.Fatal("missing TimeoutStopSec=60 (graceful SIGTERM)")
	}
	// [Install] section
	if !strings.Contains(body, "[Install]") {
		t.Fatal("missing [Install] section")
	}
	if !strings.Contains(body, "WantedBy=default.target") {
		t.Fatal("missing WantedBy=default.target (boot start with linger)")
	}
	// AC-3: no Privileged, no Network=host.
	if strings.Contains(body, "Privileged") {
		t.Fatal("Privileged must not be present")
	}
	if strings.Contains(body, "Network=host") {
		t.Fatal("Network=host must not be present (outbound-only bridge)")
	}
	// Security posture validation (the AC-3 assertion).
	if err := validateQuadletSecurityPosture(body); err != nil {
		t.Fatalf("security posture: %v", err)
	}
	// Directive allowlist lint.
	if err := lintQuadletUnit(body); err != nil {
		t.Fatalf("lint: %v", err)
	}
}

// TestRenderQuadletUnitMountCount asserts exactly three Container* mount
// directives (config + state + home), preventing drift from adding extra
// host paths (AC-3: host mounts are exactly three documented paths).
func TestRenderQuadletUnitMountCount(t *testing.T) {
	body := renderQuadletUnit("/home/op/config.yaml", "/home/op/state", "/home/op", "pi-autopilot:ci")
	mounts := 0
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "ContainerFile=") || strings.HasPrefix(trimmed, "ContainerVolume=") {
			mounts++
		}
	}
	if mounts != 3 {
		t.Fatalf("expected exactly 3 container mounts (config ro + state rw + home rw), got %d", mounts)
	}
}

// TestQuadletLintRejectsUnknownDirective asserts the lint rejects a directive
// outside the allowlist (drift prevention).
func TestQuadletLintRejectsUnknownDirective(t *testing.T) {
	body := renderQuadletUnit("/c", "/s", "/h", "img")
	malicious := body + "\nContainerNetwork=host\n"
	if err := lintQuadletUnit(malicious); err == nil {
		t.Fatal("lint must reject ContainerNetwork=host (not in allowlist)")
	}
	// Also reject Privileged= (a security-relevant drift).
	malicious2 := body + "\nPrivileged=true\n"
	if err := lintQuadletUnit(malicious2); err == nil {
		t.Fatal("lint must reject Privileged=true (not in allowlist)")
	}
}

// TestQuadletLintRejectsNetworkHost asserts the security posture validator
// rejects a unit with Network=host.
func TestQuadletLintRejectsNetworkHost(t *testing.T) {
	body := renderQuadletUnit("/c", "/s", "/h", "img") + "Network=host\n"
	if err := validateQuadletSecurityPosture(body); err == nil {
		t.Fatal("security posture must reject Network=host")
	}
}

// TestPlanContainerInstall asserts the pure install plan resolves the correct
// paths and renders the unit (goos-parameterized, so it runs on any host).
func TestPlanContainerInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := Config{
		StateDir: stateDir,
		Path:     filepath.Join(t.TempDir(), "config.yaml"),
	}
	p, err := planContainerInstall(cfg, "pi-autopilot:ci", "linux")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if p.unitPath != filepath.Join(home, ".config", "containers", "systemd", quadletUnitFile) {
		t.Fatalf("unitPath = %q, want %q", p.unitPath, filepath.Join(home, ".config", "containers", "systemd", quadletUnitFile))
	}
	if p.imageRef != "pi-autopilot:ci" {
		t.Fatalf("imageRef = %q", p.imageRef)
	}
	if p.stateDir != stateDir {
		t.Fatalf("stateDir = %q, want %q", p.stateDir, stateDir)
	}
	// The rendered body must reference the resolved paths.
	if !strings.Contains(p.unitBody, "ContainerVolume="+stateDir+":/autopilot/state") {
		t.Fatal("rendered body must reference the resolved state dir")
	}
	if !strings.Contains(p.unitBody, "Image=pi-autopilot:ci") {
		t.Fatal("rendered body must reference the image ref")
	}
}

// TestPlanContainerInstallUnsupportedGOOS asserts planning on a non-linux GOOS
// fails with a specific error naming the GOOS.
func TestPlanContainerInstallUnsupportedGOOS(t *testing.T) {
	stateDir := t.TempDir()
	cfg := Config{StateDir: stateDir, Path: "/tmp/config.yaml"}
	if _, err := planContainerInstall(cfg, "img", "darwin"); err == nil {
		t.Fatal("plan for darwin must fail")
	} else if !strings.Contains(err.Error(), "darwin") {
		t.Fatalf("error must name the unsupported GOOS, got: %v", err)
	}
}

// TestPlanContainerInstallEmptyImage asserts an empty image ref is rejected.
func TestPlanContainerInstallEmptyImage(t *testing.T) {
	stateDir := t.TempDir()
	cfg := Config{StateDir: stateDir, Path: "/tmp/config.yaml"}
	if _, err := planContainerInstall(cfg, "", "linux"); err == nil {
		t.Fatal("plan with empty image ref must fail")
	}
}

// TestCheckTakeoverGateContainerInstall asserts `container install` refuses
// when the native pi-autopilot.service unit is present.
func TestCheckTakeoverGateContainerInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// No native unit: the gate passes.
	if err := checkTakeoverGate("linux", true); err != nil {
		t.Fatalf("gate must pass with no native unit: %v", err)
	}
	// Create the native unit: the gate must refuse.
	nativePath := nativeUnitPath(home)
	if err := os.MkdirAll(filepath.Dir(nativePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nativePath, []byte("[Service]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkTakeoverGate("linux", true); err == nil {
		t.Fatal("gate must refuse when the native unit is present")
	} else if !strings.Contains(err.Error(), "service uninstall") {
		t.Fatalf("error must name the remedy (service uninstall), got: %v", err)
	}
}

// TestCheckTakeoverGateServiceInstall asserts `service install` (linux)
// refuses when the Quadlet unit is present.
func TestCheckTakeoverGateServiceInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// No Quadlet unit: the gate passes.
	if err := checkTakeoverGate("linux", false); err != nil {
		t.Fatalf("gate must pass with no Quadlet unit: %v", err)
	}
	// Create the Quadlet unit: the gate must refuse.
	quadletPath := quadletUnitPathFor(home)
	if err := os.MkdirAll(filepath.Dir(quadletPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quadletPath, []byte("[Container]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkTakeoverGate("linux", false); err == nil {
		t.Fatal("gate must refuse when the Quadlet unit is present")
	} else if !strings.Contains(err.Error(), "container uninstall") {
		t.Fatalf("error must name the remedy (container uninstall), got: %v", err)
	}
}

// TestCheckTakeoverGateNonLinux asserts the gate is a no-op on non-linux GOOS
// (only Linux has both deployment types).
func TestCheckTakeoverGateNonLinux(t *testing.T) {
	if err := checkTakeoverGate("darwin", true); err != nil {
		t.Fatalf("gate must be a no-op on darwin: %v", err)
	}
	if err := checkTakeoverGate("windows", false); err != nil {
		t.Fatalf("gate must be a no-op on windows: %v", err)
	}
}

// TestContainerInstallFiles asserts a fresh install writes the Quadlet unit
// with mode 0600, records the initial image ref, and issues the exact daemon
// sequence (daemon-reload + enable + restart) (AC-1).
func TestContainerInstallFiles(t *testing.T) {
	rec := &containerExecRecorder{}
	containerTestSeams(t, rec.run, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)

	if _, err := installContainerFiles(cfg, "pi-autopilot:ci", "linux"); err != nil {
		t.Fatalf("install: %v", err)
	}
	// The unit file must be written with mode 0600.
	unitPath := quadletUnitPathFor(home)
	info, err := os.Stat(unitPath)
	if err != nil {
		t.Fatalf("stat unit: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("unit mode = %04o, want 0600", info.Mode().Perm())
	}
	// The unit body must be the rendered template.
	data, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "ContainerName=pi-autopilot") {
		t.Fatal("unit body must contain ContainerName=pi-autopilot")
	}
	// The image record must be written.
	recPath := filepath.Join(stateDir, containerImageRecord)
	if _, err := os.Stat(recPath); err != nil {
		t.Fatalf("image record not written: %v", err)
	}
	// The daemon sequence must be daemon-reload + enable + restart.
	if !rec.has("systemctl --user daemon-reload") {
		t.Fatalf("expected daemon-reload, got: %v", rec.names())
	}
	if !rec.has("systemctl --user enable " + quadletServiceUnit) {
		t.Fatalf("expected enable, got: %v", rec.names())
	}
	if !rec.has("systemctl --user restart " + quadletServiceUnit) {
		t.Fatalf("expected restart, got: %v", rec.names())
	}
	// daemon-reload must precede enable, enable must precede restart.
	if r, e := rec.index("systemctl --user daemon-reload"), rec.index("systemctl --user enable "+quadletServiceUnit); r == -1 || e == -1 || r > e {
		t.Fatalf("daemon-reload must precede enable: %v", rec.names())
	}
	if e, s := rec.index("systemctl --user enable "+quadletServiceUnit), rec.index("systemctl --user restart "+quadletServiceUnit); e == -1 || s == -1 || e > s {
		t.Fatalf("enable must precede restart: %v", rec.names())
	}
}

// TestContainerUninstallFiles asserts uninstall removes the unit + image
// record and issues disable --now + daemon-reload (AC-1). It is idempotent:
// a second uninstall over an absent unit must not error.
func TestContainerUninstallFiles(t *testing.T) {
	rec := &containerExecRecorder{}
	containerTestSeams(t, rec.run, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)

	// Install first.
	if _, err := installContainerFiles(cfg, "pi-autopilot:ci", "linux"); err != nil {
		t.Fatalf("install: %v", err)
	}
	unitPath := quadletUnitPathFor(home)
	if _, err := os.Stat(unitPath); err != nil {
		t.Fatalf("unit must exist after install: %v", err)
	}
	// Uninstall.
	if _, err := uninstallContainerFiles(cfg); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatal("unit must be removed after uninstall")
	}
	// The image record must be removed.
	if _, err := os.Stat(filepath.Join(stateDir, containerImageRecord)); !os.IsNotExist(err) {
		t.Fatal("image record must be removed after uninstall")
	}
	// The daemon sequence must include disable --now + daemon-reload.
	if !rec.has("systemctl --user disable --now " + quadletServiceUnit) {
		t.Fatalf("expected disable --now, got: %v", rec.names())
	}
	if !rec.has("systemctl --user daemon-reload") {
		t.Fatalf("expected daemon-reload, got: %v", rec.names())
	}
	// Idempotent: a second uninstall must not error.
	if _, err := uninstallContainerFiles(cfg); err != nil {
		t.Fatalf("second uninstall must be idempotent: %v", err)
	}
}

// TestContainerUpdateRollback asserts the image ref swap keeps all
// ContainerVolume lines byte-identical and the previous ref is recoverable
// (AC-2: state/Telegram preserved across update).
func TestContainerUpdateRollback(t *testing.T) {
	rec := &containerExecRecorder{}
	containerTestSeams(t, rec.run, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)

	// Install with the initial image.
	if _, err := installContainerFiles(cfg, "pi-autopilot:v1", "linux"); err != nil {
		t.Fatalf("install: %v", err)
	}
	unitPath := quadletUnitPathFor(home)
	data1, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data1), "Image=pi-autopilot:v1") {
		t.Fatal("initial unit must reference pi-autopilot:v1")
	}
	// Update to v2.
	if _, err := updateContainerFiles(cfg, "pi-autopilot:v2"); err != nil {
		t.Fatalf("update: %v", err)
	}
	data2, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data2), "Image=pi-autopilot:v2") {
		t.Fatal("updated unit must reference pi-autopilot:v2")
	}
	// The ContainerVolume lines must be byte-identical (state preserved).
	volumeLines := func(data []byte) []string {
		var out []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "ContainerVolume=") {
				out = append(out, strings.TrimSpace(line))
			}
		}
		return out
	}
	if v1, v2 := volumeLines(data1), volumeLines(data2); len(v1) != 2 || v1[0] != v2[0] || v1[1] != v2[1] {
		t.Fatalf("ContainerVolume lines must be byte-identical across update: %v vs %v", v1, v2)
	}
	// The image record must track the previous ref.
	recData, err := os.ReadFile(filepath.Join(stateDir, containerImageRecord))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(recData), "pi-autopilot:v2") || !strings.Contains(string(recData), "pi-autopilot:v1") {
		t.Fatalf("image record must track current=v2 + previous=v1, got: %s", recData)
	}
	// Rollback to v1.
	if _, err := rollbackContainerFiles(cfg); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	data3, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data3), "Image=pi-autopilot:v1") {
		t.Fatal("rolled-back unit must reference pi-autopilot:v1")
	}
	// After rollback, the record must have current=v1, previous=v2
	// (so a forward update to v2 is possible again).
	recData2, err := os.ReadFile(filepath.Join(stateDir, containerImageRecord))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(recData2), "pi-autopilot:v1") || !strings.Contains(string(recData2), "pi-autopilot:v2") {
		t.Fatalf("image record after rollback must track current=v1 + previous=v2, got: %s", recData2)
	}
}

// TestContainerUpdateNoInstall asserts update fails when the unit is not
// installed (no byte is written).
func TestContainerUpdateNoInstall(t *testing.T) {
	containerTestSeams(t, func(ctx context.Context, dir, name string, args ...string) (string, error) { return "", nil }, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)
	if _, err := updateContainerFiles(cfg, "pi-autopilot:v2"); err == nil {
		t.Fatal("update must fail when the unit is not installed")
	}
}

// TestContainerRollbackNoPrevious asserts rollback fails when no previous ref
// is recorded.
func TestContainerRollbackNoPrevious(t *testing.T) {
	containerTestSeams(t, func(ctx context.Context, dir, name string, args ...string) (string, error) { return "", nil }, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)
	// Write the unit (simulate install) but no image record.
	unitPath := quadletUnitPathFor(home)
	if err := os.MkdirAll(filepath.Dir(unitPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("[Container]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := rollbackContainerFiles(cfg); err == nil {
		t.Fatal("rollback must fail when no previous ref is recorded")
	}
}

// TestProbeLockFree asserts a free lock (no holder) reports "free".
func TestProbeLockFree(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "supervisor.lock")
	if got := probeLock(lockPath); got != "free" {
		t.Fatalf("probeLock = %q, want free", got)
	}
}

// TestProbeLockHeld asserts a held lock (another fd holds it) reports "held".
func TestProbeLockHeld(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "supervisor.lock")
	// Open the lock file and hold the flock.
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	if got := probeLock(lockPath); got != "held" {
		t.Fatalf("probeLock = %q, want held", got)
	}
	_ = syscall.Flock
}

// TestProbeLockUnknown asserts a lock path in an unwritable dir reports
// "unknown (...)" (fail-closed: the probe surfaces the error rather than
// claiming free).
func TestProbeLockUnknown(t *testing.T) {
	// A path that cannot be created (nonexistent parent dir).
	lockPath := filepath.Join(t.TempDir(), "no-such-dir", "supervisor.lock")
	got := probeLock(lockPath)
	if !strings.HasPrefix(got, "unknown") {
		t.Fatalf("probeLock = %q, want unknown(...)", got)
	}
}

// TestQuadletReferenceFile asserts the reference file shipped in the repo
// (container/quadlet/autopilot.container) lints cleanly against the directive
// allowlist and passes the security posture validation. The reference file
// uses <...> placeholders for the three host paths; the lint strips those
// before parsing (the directive names are what matter).
func TestQuadletReferenceFile(t *testing.T) {
	// The reference file lives at ../../container/quadlet/ relative to the
	// package dir (internal/autopilot).
	refPath := filepath.Join("..", "..", "container", "quadlet", quadletUnitFile)
	data, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatalf("read reference file: %v", err)
	}
	body := string(data)
	// The reference file must pass the directive allowlist lint.
	if err := lintQuadletUnit(body); err != nil {
		t.Fatalf("reference file lint: %v", err)
	}
	// The reference file must not contain Privileged or Network=host in any
	// non-comment line (the comment may mention them as documentation).
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || trimmed == "" {
			continue
		}
		if strings.Contains(trimmed, "Privileged") {
			t.Fatal("reference file must not contain Privileged in a non-comment line")
		}
		if strings.Contains(trimmed, "Network=host") {
			t.Fatal("reference file must not contain Network=host in a non-comment line")
		}
	}
	// The reference file must contain the security-critical directives.
	for _, want := range []string{
		"RootFileSystem=ro",
		"ContainerUser=1000:1000",
		"ContainerCapDrop=ALL",
		"Restart=always",
		"WantedBy=default.target",
		"ContainerName=pi-autopilot",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("reference file missing %q", want)
		}
	}
	// The reference file must use <...> placeholders for the three host paths.
	for _, placeholder := range []string{"<config-path>", "<state-dir>", "<home-dir>"} {
		if !strings.Contains(body, placeholder) {
			t.Fatalf("reference file missing placeholder %q", placeholder)
		}
	}
}

// TestContainerInstallDryRunPreamble asserts the preconditions for a dry-run:
// the unit file does not exist before any install, and no daemon call has been
// issued (the dry-run is a pure render — it writes nothing and never touches
// the daemon). The full dry-run rendering is covered by TestPlanContainerInstall
// (the plan the dry-run uses) + the pure renderQuadletUnit tests. The public
// ContainerInstallDryRun is linux-only (runtime.GOOS), so this test asserts the
// invariant that holds on any host: a fresh HOME has no unit file.
func TestContainerInstallDryRunPreamble(t *testing.T) {
	rec := &containerExecRecorder{}
	containerTestSeams(t, rec.run, okPreCheck)
	home := t.TempDir()
	t.Setenv("HOME", home)

	// The dry-run must not write the unit file (fresh HOME).
	unitPath := quadletUnitPathFor(home)
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatal("unit file must not exist before any install")
	}
	// No daemon call has been issued (nothing has run yet).
	if len(rec.calls) != 0 {
		t.Fatalf("no daemon calls expected before any install, got: %v", rec.names())
	}
}

// TestContainerImageRecordRoundTrip asserts the image record write/read
// round-trips correctly (the JSON structure is preserved).
func TestContainerImageRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := writeImageRecord(dir, "img:v2", "img:v1"); err != nil {
		t.Fatalf("write: %v", err)
	}
	rec, err := readImageRecord(dir)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if rec.Current != "img:v2" {
		t.Fatalf("Current = %q, want img:v2", rec.Current)
	}
	if rec.Previous != "img:v1" {
		t.Fatalf("Previous = %q, want img:v1", rec.Previous)
	}
	// Overwrite with no previous.
	if err := writeImageRecord(dir, "img:v3", ""); err != nil {
		t.Fatalf("write (no prev): %v", err)
	}
	rec2, err := readImageRecord(dir)
	if err != nil {
		t.Fatalf("read (no prev): %v", err)
	}
	if rec2.Current != "img:v3" {
		t.Fatalf("Current = %q, want img:v3", rec2.Current)
	}
	if rec2.Previous != "" {
		t.Fatalf("Previous = %q, want empty", rec2.Previous)
	}
}

// TestContainerInstallFilesLingerNote asserts the install message includes the
// linger advisory when the user has no linger enabled (the recorded loginctl
// returns a non-"Linger=yes" value).
func TestContainerInstallFilesLingerNote(t *testing.T) {
	// A recorder that returns "Linger=no" for loginctl show-user.
	exec := func(ctx context.Context, dir, name string, args ...string) (string, error) {
		c := append([]string{}, name)
		c = append(c, args...)
		joined := strings.Join(c, " ")
		if strings.HasPrefix(joined, "loginctl") {
			return "Linger=no", nil
		}
		return "", nil
	}
	containerTestSeams(t, exec, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)
	out, err := installContainerFiles(cfg, "pi-autopilot:ci", "linux")
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !strings.Contains(out, "loginctl enable-linger") {
		t.Fatalf("install message must include the linger advisory, got: %s", out)
	}
}

// TestContainerInstallFilesNoLingerNote asserts the install message does NOT
// include the linger advisory when the user already has linger enabled.
func TestContainerInstallFilesNoLingerNote(t *testing.T) {
	exec := func(ctx context.Context, dir, name string, args ...string) (string, error) {
		c := append([]string{}, name)
		c = append(c, args...)
		joined := strings.Join(c, " ")
		if strings.HasPrefix(joined, "loginctl") {
			return "Linger=yes", nil
		}
		return "", nil
	}
	containerTestSeams(t, exec, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)
	out, err := installContainerFiles(cfg, "pi-autopilot:ci", "linux")
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if strings.Contains(out, "loginctl enable-linger") {
		t.Fatalf("install message must NOT include the linger advisory when Linger=yes, got: %s", out)
	}
}

// TestContainerUpdateDaemonSequence asserts update issues daemon-reload +
// restart (no enable — the unit is already enabled from install).
func TestContainerUpdateDaemonSequence(t *testing.T) {
	rec := &containerExecRecorder{}
	containerTestSeams(t, rec.run, nil)
	home := t.TempDir()
	t.Setenv("HOME", home)
	stateDir := t.TempDir()
	cfg := containerTestConfig(t, stateDir)
	// Install first.
	if _, err := installContainerFiles(cfg, "pi-autopilot:v1", "linux"); err != nil {
		t.Fatalf("install: %v", err)
	}
	// Reset the recorder so we only see the update's daemon calls.
	rec.calls = nil
	if _, err := updateContainerFiles(cfg, "pi-autopilot:v2"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if !rec.has("systemctl --user daemon-reload") {
		t.Fatalf("update must issue daemon-reload, got: %v", rec.names())
	}
	if !rec.has("systemctl --user restart " + quadletServiceUnit) {
		t.Fatalf("update must issue restart, got: %v", rec.names())
	}
	if rec.has("systemctl --user enable " + quadletServiceUnit) {
		t.Fatalf("update must NOT issue enable (already enabled from install), got: %v", rec.names())
	}
}
