package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// A rootless Podman Quadlet deployment runs the controller container under the
// systemd *user* manager (no sudo): the unit file lives at
// ~/.config/containers/systemd/autopilot.container and the Podman generator
// derives the systemd unit `autopilot.service` from it. This mirrors the
// existing `service` subcommand architecture (pure render functions + a daemon
// exec seam + fail-closed pre-gates + dry-run) so the whole feature is
// unit-testable without a live rootless Podman or systemd user session.
//
// Takeover lock (issue #15, AC-4): the container's state dir is a bind mount
// of the same host directory the native supervisor uses, so the existing
// flock on <state_dir>/supervisor.lock is automatically shared between a native
// and a containerized supervisor — two supervisors can never both hold the
// state dir. `container install` additionally refuses when the native
// pi-autopilot.service unit is present/enabled (and `service install` on Linux
// refuses when the Quadlet unit is present), so a mis-configuration that would
// point two deployments at the same state dir is caught at install time.
//
// Secrets: the container entrypoint (issue #14) sources the owner-only
// 0600 <state_dir>/service-secrets.env (set -a / set +a export). The Quadlet
// unit carries NO EnvironmentFile= and NO secret values: a missing secret file
// must not hard-fail systemd before first-run; the supervisor's own `run`
// fatals on a missing token (fail-closed either way, one source of truth).
//
// Networking: the supervisor is outbound-only (GitHub API, remote inference
// endpoint, Telegram Bot API polling). The unit uses the default per-container
// bridge network — no Network=host, no port bindings, no Privileged.

const (
	// quadletUnitName is the Quadlet file name (minus the .container suffix);
	// the Podman generator derives the systemd unit name from it, so the
	// generated service is `autopilot.service` (deliberately distinct from the
	// native `pi-autopilot.service` so the two deployments never share a unit
	// name, and the takeover gate checks for the *other* deployment's unit).
	quadletUnitName = "autopilot"
	// quadletUnitFile is the Quadlet file name (with suffix).
	quadletUnitFile = quadletUnitName + ".container"
	// quadletServiceUnit is the systemd unit name the Podman generator derives
	// from quadletUnitFile (base name + .service).
	quadletServiceUnit = quadletUnitName + ".service"
	// containerImageRecord is the state-dir file that tracks the current and
	// previous container image refs for update/rollback.
	containerImageRecord = "container-image.json"
)

// containerExec is the daemon-command seam (mirrors serviceExec): production
// runs the real command(), tests swap in a recorder so no smoke test ever
// needs a live rootless Podman or systemd user session. Every
// systemctl/podman/loginctl call in this file goes through it.
var containerExec = command

// containerPreCheck is the pre-enable gate for `container install`: the full
// doctor (git/gh/pi presence, gh auth, managed Pi + models, key sources,
// remote endpoints). Fail-closed: any error aborts the install before a
// single byte is written and before any daemon call (mirrors servicePreCheck).
var containerPreCheck = Doctor

// containerImageState tracks the current and previous container image refs
// so `container rollback` can restore the previous one. Stored under the
// state dir (container-image.json); absence means no update has happened yet.
type containerImageState struct {
	Current  string `json:"current"`
	Previous string `json:"previous,omitempty"`
}

// quadletInstallPlan is the pure rendering of everything `container install`
// would touch: the Quadlet unit path and body, and the volume dispositions.
// One source of truth for both the real install and the dry-run report.
type quadletInstallPlan struct {
	platform string // "<os>/<arch>" host label
	cfgPath  string // absolute host path to config.yaml (read-only mount)
	stateDir string // absolute host state dir (read-write mount)
	homeDir  string // absolute host home dir (read-write mount)
	imageRef string // container image reference
	unitPath string // ~/.config/containers/systemd/autopilot.container
	unitBody string // rendered Quadlet unit text
}

// planContainerInstall renders the install plan without touching the
// filesystem. The goos parameter means the template can be planned from any
// host, which keeps the tests platform-independent. Only Linux is supported
// (rootless Podman + systemd user manager); unsupported GOOS fails with a
// specific error.
func planContainerInstall(cfg Config, imageRef string, goos string) (quadletInstallPlan, error) {
	var p quadletInstallPlan
	if goos != "linux" {
		return p, fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	if strings.TrimSpace(imageRef) == "" {
		return p, fmt.Errorf("container image ref is required (e.g. pi-autopilot:ci)")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p, err
	}
	cfgPath, err := filepath.Abs(cfg.Path)
	if err != nil {
		return p, err
	}
	p.platform = platformLabel()
	p.cfgPath = cfgPath
	p.stateDir = cfg.StateDir
	p.homeDir = home
	p.imageRef = imageRef
	p.unitPath = filepath.Join(home, ".config", "containers", "systemd", quadletUnitFile)
	p.unitBody = renderQuadletUnit(cfgPath, cfg.StateDir, home, imageRef)
	return p, nil
}

// renderQuadletUnit is the pure Quadlet unit template. It renders exactly the
// directives needed for a secure, always-on, rootless container deployment:
//
//   - [Unit]: After/Wants network-online.target; StartLimit* for bounded
//     restarts (a lock-losing container restarts at a bounded rate instead of
//     hammering).
//   - [Container]: ContainerName, Image, ContainerUser=1000:1000 (unprivileged),
//     RootFileSystem=ro (read-only rootfs; /tmp writable via
//     ContainerReadWritePaths), ContainerCapDrop=ALL (no capabilities),
//     ContainerFile for the read-only config mount, ContainerVolume for state
//     and home (read-write), Environment for the state-dir override.
//     NO Network= line (default per-container bridge, outbound-only), NO
//     Privileged= line.
//   - [Service]: Restart=always, RestartSec=10, TimeoutStopSec=60 (graceful
//     SIGTERM → supervisor persists state + signals children).
//   - [Install]: WantedBy=default.target (survives reboot with linger).
//
// The three host paths (config, state, home) are resolved at install time from
// the config and the host user's home; the container paths are fixed by the
// image layout (/autopilot/{config,state,home}).
func renderQuadletUnit(cfgPath, stateDir, homeDir, imageRef string) string {
	return fmt.Sprintf(`[Unit]
Description=Pi Autopilot controller container (rootless Podman Quadlet)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=60
StartLimitBurst=5

[Container]
ContainerName=pi-autopilot
Image=%s
ContainerUser=1000:1000
RootFileSystem=ro
ContainerReadWritePaths=/tmp
ContainerCapDrop=ALL
ContainerFile=%s:/autopilot/config/config.yaml:ro
ContainerVolume=%s:/autopilot/state
ContainerVolume=%s:/autopilot/home
Environment=PI_AUTOPILOT_STATE_DIR=/autopilot/state

[Service]
Restart=always
RestartSec=10
TimeoutStopSec=60

[Install]
WantedBy=default.target
`, imageRef, cfgPath, stateDir, homeDir)
}

// quadletInstalledMessage renders the post-install summary.
func quadletInstalledMessage(p quadletInstallPlan, note string) string {
	var b strings.Builder
	b.WriteString("platform: " + p.platform + "\n")
	b.WriteString("image: " + p.imageRef + "\n")
	b.WriteString("quadlet unit installed at " + p.unitPath + "; systemd unit: " + quadletServiceUnit)
	b.WriteString(". Config (ro): " + p.cfgPath + ". State (rw): " + p.stateDir + ". Home (rw): " + p.homeDir)
	b.WriteString(". Remove it with: pi-autopilot container uninstall")
	if note != "" {
		b.WriteString(note)
	}
	return b.String()
}

// nativeUnitPath is the native systemd user unit that `service install` writes
// (Linux). The takeover gate checks for its presence.
func nativeUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", serviceUnit)
}

// quadletUnitPathFor is the Quadlet unit path under a given home (Linux). The
// takeover gate checks for its presence.
func quadletUnitPathFor(home string) string {
	return filepath.Join(home, ".config", "containers", "systemd", quadletUnitFile)
}

// checkTakeoverGate verifies that the other deployment type is not installed:
// `container install` refuses when the native pi-autopilot.service is present,
// and `service install` (Linux) refuses when the Quadlet unit is present.
// This is the install-time takeover gate (AC-4): a mis-configuration that
// would point two deployments at the same state dir is caught before any byte
// is written. The runtime flock remains the authoritative guard.
func checkTakeoverGate(goos string, isContainerInstall bool) error {
	if goos != "linux" {
		return nil // the gate only applies on Linux (both deployment types exist there)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if isContainerInstall {
		// container install: refuse if the native unit is present
		if _, err := os.Stat(nativeUnitPath(home)); err == nil {
			return fmt.Errorf("native systemd user unit %s is present; uninstall it first (pi-autopilot service uninstall) before installing the container deployment — only one supervisor may run over a given state dir", nativeUnitPath(home))
		}
	} else {
		// service install (linux): refuse if the Quadlet unit is present
		if _, err := os.Stat(quadletUnitPathFor(home)); err == nil {
			return fmt.Errorf("container Quadlet unit %s is present; uninstall it first (pi-autopilot container uninstall) before installing the native service deployment — only one supervisor may run over a given state dir", quadletUnitPathFor(home))
		}
	}
	return nil
}

// installContainerFiles writes the Quadlet unit, records the initial image ref,
// and starts the container via the systemd user manager. It is a filesystem +
// daemon seam (no goos check, no precheck, no takeover gate) so the tests can
// force the target goos on any host. Returns the install message.
func installContainerFiles(cfg Config, imageRef string, goos string) (string, error) {
	plan, err := planContainerInstall(cfg, imageRef, goos)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(plan.unitPath), 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(plan.unitPath, []byte(plan.unitBody), 0600); err != nil {
		return "", fmt.Errorf("write Quadlet unit: %w", err)
	}
	// Record the initial image ref (no previous yet).
	if cfg.StateDir != "" {
		if err := writeImageRecord(cfg.StateDir, imageRef, ""); err != nil {
			return "", err
		}
	}
	note, err := startQuadletUnit()
	if err != nil {
		return "", err
	}
	return quadletInstalledMessage(plan, note), nil
}

// ContainerInstall runs the pre-enable doctor gate (fail-closed: no write and
// no daemon call when it fails), checks the takeover gate (refuses if the
// native service unit is present), writes the Quadlet unit, then enables and
// starts the container via the systemd user manager. The image must already be
// loaded locally (podman image load -i ... or a local build); there is no
// registry push (issue #14 decision).
func ContainerInstall(cfg Config, imageRef string) (string, error) {
	goos := runtime.GOOS
	if goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	// Pre-enable gate: runs before any filesystem write and any daemon call.
	if _, err := containerPreCheck(context.Background(), cfg); err != nil {
		return "", fmt.Errorf("pre-enable checks failed (fix the cause and re-run container install): %w", err)
	}
	// Takeover gate: refuse if the native service unit is present.
	if err := checkTakeoverGate(goos, true); err != nil {
		return "", err
	}
	return installContainerFiles(cfg, imageRef, goos)
}

// ContainerInstallDryRun runs the pre-enable gate, checks the takeover gate,
// and renders the Quadlet unit together with the daemon actions that would
// run. It writes nothing.
func ContainerInstallDryRun(cfg Config, imageRef string) (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	if _, err := containerPreCheck(context.Background(), cfg); err != nil {
		return "", fmt.Errorf("pre-enable checks failed (fix the cause and re-run container install): %w", err)
	}
	if err := checkTakeoverGate(runtime.GOOS, true); err != nil {
		return "", err
	}
	p, err := planContainerInstall(cfg, imageRef, runtime.GOOS)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("DRY RUN: no files are written and no daemon is touched.\n")
	b.WriteString("platform: " + p.platform + "\n")
	b.WriteString("image: " + p.imageRef + "\n")
	fmt.Fprintf(&b, "quadlet unit: %s (mode 0600)\n", p.unitPath)
	b.WriteString("--- Quadlet unit ---\n" + p.unitBody)
	b.WriteString("daemon actions that would run:\n  systemctl --user daemon-reload\n  systemctl --user enable " + quadletServiceUnit + "\n  systemctl --user restart " + quadletServiceUnit + "\n")
	return b.String(), nil
}

// startQuadletUnit reloads, enables and unconditionally restarts the Quadlet-
// generated unit, so a fresh install starts it and an upgrade picks up the new
// image immediately. Returns an optional note (e.g. linger advice).
func startQuadletUnit() (string, error) {
	ctx := context.Background()
	if _, err := containerExec(ctx, "", "systemctl", "--user", "daemon-reload"); err != nil {
		return "", fmt.Errorf("systemd daemon-reload: %w", err)
	}
	if out, err := containerExec(ctx, "", "systemctl", "--user", "enable", quadletServiceUnit); err != nil {
		return "", fmt.Errorf("systemd enable: %v (out: %s)", err, out)
	}
	if out, err := containerExec(ctx, "", "systemctl", "--user", "restart", quadletServiceUnit); err != nil {
		return "", fmt.Errorf("systemd restart: %v (out: %s)", err, out)
	}
	note := ""
	if u, err := user.Current(); err == nil {
		if linger, _ := containerExec(ctx, "", "loginctl", "show-user", u.Username, "-p", "Linger"); strings.TrimSpace(linger) != "Linger=yes" {
			note = "\nNote: the unit runs while you are logged in; run 'loginctl enable-linger' for boot start without a login session."
		}
	}
	return note, nil
}

// uninstallContainerFiles removes the Quadlet unit, disables the container via
// the systemd user manager, and removes the image record. It is idempotent
// (absence is fine). It is a filesystem + daemon seam (no goos check) so the
// tests can force the target goos on any host.
func uninstallContainerFiles(cfg Config) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	unitPath := quadletUnitPathFor(home)
	ctx := context.Background()
	_, _ = containerExec(ctx, "", "systemctl", "--user", "disable", "--now", quadletServiceUnit)
	_, _ = containerExec(ctx, "", "systemctl", "--user", "daemon-reload")
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	msg := "Quadlet unit removed from " + unitPath
	if cfg.StateDir != "" {
		// Remove the image record (best-effort: absence is fine).
		recordPath := filepath.Join(cfg.StateDir, containerImageRecord)
		if err := os.Remove(recordPath); err != nil && !os.IsNotExist(err) {
			return "", err
		}
		msg += "; removed " + containerImageRecord + " from " + cfg.StateDir
	}
	return msg, nil
}

// ContainerUninstall removes the Quadlet unit and disables the container via
// the systemd user manager. It is idempotent (absence is fine). cfg may be a
// zero value: with an empty StateDir only the fixed-path unit is removed.
func ContainerUninstall(cfg Config) (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	return uninstallContainerFiles(cfg)
}

// ContainerUninstallDryRun reports what exists and what uninstall would remove.
func ContainerUninstallDryRun(cfg Config) (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("DRY RUN: no files are removed and no daemon is touched.\n")
	b.WriteString("platform: " + platformLabel() + "\n")
	unitPath := quadletUnitPathFor(home)
	if _, err := os.Stat(unitPath); err == nil {
		fmt.Fprintf(&b, "Quadlet unit %s: present — would be removed\n", unitPath)
	} else {
		fmt.Fprintf(&b, "Quadlet unit %s: absent (nothing to remove)\n", unitPath)
	}
	b.WriteString("daemon actions that would run:\n  systemctl --user disable --now " + quadletServiceUnit + "\n  systemctl --user daemon-reload\n")
	if cfg.StateDir != "" {
		recordPath := filepath.Join(cfg.StateDir, containerImageRecord)
		if _, err := os.Stat(recordPath); err == nil {
			fmt.Fprintf(&b, "%s: present — would be removed\n", recordPath)
		} else {
			fmt.Fprintf(&b, "%s: absent\n", recordPath)
		}
	}
	return b.String(), nil
}

// ContainerStart starts the container via the systemd user manager.
func ContainerStart() (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	ctx := context.Background()
	if _, err := containerExec(ctx, "", "systemctl", "--user", "start", quadletServiceUnit); err != nil {
		return "", fmt.Errorf("systemctl --user start: %w (installed? pi-autopilot container install)", err)
	}
	return "container started", nil
}

// ContainerStop stops the container via the systemd user manager.
func ContainerStop() (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	ctx := context.Background()
	if _, err := containerExec(ctx, "", "systemctl", "--user", "stop", quadletServiceUnit); err != nil {
		return "", fmt.Errorf("systemctl --user stop: %w (installed? pi-autopilot container install)", err)
	}
	return "container stopped", nil
}

// ContainerRestart restarts the container via the systemd user manager.
func ContainerRestart() (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	ctx := context.Background()
	if _, err := containerExec(ctx, "", "systemctl", "--user", "restart", quadletServiceUnit); err != nil {
		return "", fmt.Errorf("systemctl --user restart: %w (installed? pi-autopilot container install)", err)
	}
	return "container restarted", nil
}

// ContainerStatus reports the systemd unit state and probes the takeover lock
// (non-blocking flock on <state_dir>/supervisor.lock) to show whether the lock
// is held (a supervisor is running) or free.
func ContainerStatus(cfg Config) (string, error) {
	// Container state_dir resolution/guard (issue #150): the lock probe
	// targets the effective (resolved) state dir. Identity for native configs.
	resolved, err := ResolveStateDir(cfg)
	if err != nil {
		return "", err
	}
	cfg.StateDir = resolved
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	ctx := context.Background()
	out, err := containerExec(ctx, "", "systemctl", "--user", "show", "-p", "ActiveState,SubState", quadletServiceUnit)
	if err != nil {
		return "", fmt.Errorf("systemctl --user show: %w (installed? pi-autopilot container install)", err)
	}
	var b strings.Builder
	b.WriteString("systemd unit " + quadletServiceUnit + ":\n" + out + "\n")
	// Lock probe: attempt a non-blocking flock on the supervisor lock file.
	if cfg.StateDir != "" {
		lockPath := filepath.Join(cfg.StateDir, "supervisor.lock")
		lockState := probeLock(lockPath)
		b.WriteString("lock: " + lockState + "\n")
	}
	return b.String(), nil
}

// probeLock attempts a non-blocking flock on the supervisor lock file and
// reports "held" or "free". A missing lock file is created (the probe opens
// with O_CREATE) and reported "free" (no supervisor holds it).
func probeLock(lockPath string) string {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return "held"
	}
	// Lock acquired: release it and report free.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return "free"
}

// writeImageRecord writes the container-image.json record under stateDir.
// previous is empty when there is no previous ref (first install).
func writeImageRecord(stateDir, current, previous string) error {
	rec := containerImageState{Current: current}
	if previous != "" {
		rec.Previous = previous
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, containerImageRecord), data, 0600)
}

// readImageRecord reads the container-image.json record from stateDir.
func readImageRecord(stateDir string) (containerImageState, error) {
	var rec containerImageState
	data, err := os.ReadFile(filepath.Join(stateDir, containerImageRecord))
	if err != nil {
		return rec, fmt.Errorf("no previous image ref recorded (%w); run container update first", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, fmt.Errorf("corrupt %s: %w", containerImageRecord, err)
	}
	return rec, nil
}

// updateContainerFiles re-renders the Quadlet unit with a new image ref,
// reloads and restarts the unit, and records the previous ref for rollback.
// It is a filesystem + daemon seam (no goos check) so the tests can force the
// target goos on any host. The new image must already be loaded locally
// (podman image load -i ... or a local build); there is no registry push
// (issue #14 decision).
func updateContainerFiles(cfg Config, newImageRef string) (string, error) {
	if strings.TrimSpace(newImageRef) == "" {
		return "", fmt.Errorf("container image ref is required (e.g. pi-autopilot:ci)")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	unitPath := quadletUnitPathFor(home)
	// The unit must be installed.
	if _, err := os.Stat(unitPath); err != nil {
		return "", fmt.Errorf("Quadlet unit %s is not installed; run container install first", unitPath)
	}
	// Read the current image ref from the record (for rollback tracking).
	var previousRef string
	if cfg.StateDir != "" {
		if rec, err := readImageRecord(cfg.StateDir); err == nil {
			previousRef = rec.Current
		}
	}
	// Re-render and write the unit with the new image ref.
	cfgPath := cfg.Path
	if cfgPath == "" {
		return "", fmt.Errorf("config path is required (pass -config)")
	}
	absCfgPath, err := filepath.Abs(cfgPath)
	if err != nil {
		return "", err
	}
	body := renderQuadletUnit(absCfgPath, cfg.StateDir, home, newImageRef)
	if err := os.WriteFile(unitPath, []byte(body), 0600); err != nil {
		return "", fmt.Errorf("write Quadlet unit: %w", err)
	}
	// Record the new current ref + the previous ref for rollback.
	if cfg.StateDir != "" {
		if err := writeImageRecord(cfg.StateDir, newImageRef, previousRef); err != nil {
			return "", err
		}
	}
	// Reload and restart.
	ctx := context.Background()
	if _, err := containerExec(ctx, "", "systemctl", "--user", "daemon-reload"); err != nil {
		return "", fmt.Errorf("systemd daemon-reload: %w", err)
	}
	if out, err := containerExec(ctx, "", "systemctl", "--user", "restart", quadletServiceUnit); err != nil {
		return "", fmt.Errorf("systemd restart: %v (out: %s)", err, out)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "container image updated to %s\n", newImageRef)
	if previousRef != "" {
		fmt.Fprintf(&b, "previous image: %s (rollback with: pi-autopilot container rollback)\n", previousRef)
	}
	return b.String(), nil
}

// ContainerUpdate re-renders the Quadlet unit with a new image ref, reloads
// and restarts the unit, and records the previous ref for rollback.
func ContainerUpdate(cfg Config, newImageRef string) (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	return updateContainerFiles(cfg, newImageRef)
}

// rollbackContainerFiles restores the previous image ref from the record,
// re-renders the Quadlet unit, reloads and restarts. The state volume is
// untouched (stateless-image design from issue #14). It is a filesystem +
// daemon seam (no goos check) so the tests can force the target goos on any
// host.
func rollbackContainerFiles(cfg Config) (string, error) {
	if cfg.StateDir == "" {
		return "", fmt.Errorf("state dir is required for rollback (pass -config)")
	}
	rec, err := readImageRecord(cfg.StateDir)
	if err != nil {
		return "", err
	}
	if rec.Previous == "" {
		return "", fmt.Errorf("no previous image ref recorded; nothing to roll back to")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	unitPath := quadletUnitPathFor(home)
	if _, err := os.Stat(unitPath); err != nil {
		return "", fmt.Errorf("Quadlet unit %s is not installed", unitPath)
	}
	cfgPath := cfg.Path
	if cfgPath == "" {
		return "", fmt.Errorf("config path is required (pass -config)")
	}
	absCfgPath, err := filepath.Abs(cfgPath)
	if err != nil {
		return "", err
	}
	body := renderQuadletUnit(absCfgPath, cfg.StateDir, home, rec.Previous)
	if err := os.WriteFile(unitPath, []byte(body), 0600); err != nil {
		return "", fmt.Errorf("write Quadlet unit: %w", err)
	}
	// Swap the record: the rolled-back ref becomes current; the old current
	// becomes the new previous (so a forward-update is possible again).
	if err := writeImageRecord(cfg.StateDir, rec.Previous, rec.Current); err != nil {
		return "", err
	}
	ctx := context.Background()
	if _, err := containerExec(ctx, "", "systemctl", "--user", "daemon-reload"); err != nil {
		return "", fmt.Errorf("systemd daemon-reload: %w", err)
	}
	if out, err := containerExec(ctx, "", "systemctl", "--user", "restart", quadletServiceUnit); err != nil {
		return "", fmt.Errorf("systemd restart: %v (out: %s)", err, out)
	}
	return fmt.Sprintf("container image rolled back to %s (previous: %s)\n", rec.Previous, rec.Current), nil
}

// ContainerRollback restores the previous image ref from the record,
// re-renders the Quadlet unit, reloads and restarts. The state volume is
// untouched (stateless-image design from issue #14).
func ContainerRollback(cfg Config) (string, error) {
	if goos := runtime.GOOS; goos != "linux" {
		return "", fmt.Errorf("container deployment requires Linux (rootless Podman + systemd user manager), not %s", goos)
	}
	return rollbackContainerFiles(cfg)
}

// quadletDirectivesAllowlist is the set of Quadlet/systemd directives that are
// permitted in the rendered unit. The lint test parses the reference file and
// rejects any directive outside this set, which prevents drift from
// introducing unexpected security-relevant directives.
var quadletDirectivesAllowlist = map[string]bool{
	// [Unit]
	"Description":           true,
	"After":                 true,
	"Wants":                 true,
	"StartLimitIntervalSec": true,
	"StartLimitBurst":       true,
	// [Container]
	"ContainerName":           true,
	"Image":                   true,
	"ContainerUser":           true,
	"RootFileSystem":          true,
	"ContainerReadWritePaths": true,
	"ContainerCapDrop":        true,
	"ContainerFile":           true,
	"ContainerVolume":         true,
	"Environment":             true,
	// [Service]
	"Restart":        true,
	"RestartSec":     true,
	"TimeoutStopSec": true,
	// [Install]
	"WantedBy": true,
}

// lintQuadletUnit parses a Quadlet unit body and verifies every directive is in
// the allowlist. It returns an error naming the first non-allowlisted
// directive. This is the deterministic CI-layer lint for AC-3 (secure mounts,
// no privileged/host-net).
func lintQuadletUnit(body string) error {
	lines := strings.Split(body, "\n")
	var currentSection string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			currentSection = strings.Trim(line, "[]")
			continue
		}
		eq := strings.Index(line, "=")
		if eq < 0 {
			return fmt.Errorf("malformed line (no '='): %q (section %s)", line, currentSection)
		}
		directive := strings.TrimSpace(line[:eq])
		if !quadletDirectivesAllowlist[directive] {
			return fmt.Errorf("directive %q in section [%s] is not in the allowlist", directive, currentSection)
		}
	}
	return nil
}

// validateQuadletSecurityPosture asserts the security-critical properties of a
// rendered Quadlet unit: no Privileged=, no Network=host, RootFileSystem=ro
// present, ContainerUser=1000:1000 present, config mount is :ro. This is the
// AC-3 assertion used by the render test.
func validateQuadletSecurityPosture(body string) error {
	lines := strings.Split(body, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Privileged") {
			return fmt.Errorf("Privileged= must not be present in the Quadlet unit")
		}
		if strings.HasPrefix(trimmed, "Network=") && strings.Contains(trimmed, "host") {
			return fmt.Errorf("Network=host must not be present in the Quadlet unit")
		}
	}
	hasRootFSRO := false
	hasContainerUser := false
	hasConfigRO := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "RootFileSystem=ro" {
			hasRootFSRO = true
		}
		if trimmed == "ContainerUser=1000:1000" {
			hasContainerUser = true
		}
		if strings.HasPrefix(trimmed, "ContainerFile=") && strings.HasSuffix(trimmed, ":ro") {
			hasConfigRO = true
		}
	}
	if !hasRootFSRO {
		return fmt.Errorf("RootFileSystem=ro must be present in the Quadlet unit")
	}
	if !hasContainerUser {
		return fmt.Errorf("ContainerUser=1000:1000 must be present in the Quadlet unit")
	}
	if !hasConfigRO {
		return fmt.Errorf("the config ContainerFile= mount must be :ro")
	}
	return nil
}
