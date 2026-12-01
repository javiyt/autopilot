package main

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

// TestVersionReport asserts the exact three-line format of the `version`
// subcommand output with default (un-injected) build values: version `dev`,
// commit `unknown`, and the host GOOS/GOARCH. issue #13, AC-2.
func TestVersionReport(t *testing.T) {
	want := fmt.Sprintf("pi-autopilot %s\ncommit=%s\nGOOS=%s GOARCH=%s\n",
		"dev", "unknown", runtime.GOOS, runtime.GOARCH)
	got := versionReport()
	if got != want {
		t.Fatalf("versionReport() = %q, want %q", got, want)
	}
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("versionReport() produced %d lines, want 3: %q", len(lines), got)
	}
	if !strings.HasPrefix(lines[0], "pi-autopilot dev") {
		t.Fatalf("line 1 = %q, want prefix %q", lines[0], "pi-autopilot dev")
	}
	if lines[1] != "commit=unknown" {
		t.Fatalf("line 2 = %q, want %q", lines[1], "commit=unknown")
	}
	if !strings.HasPrefix(lines[2], "GOOS="+runtime.GOOS+" GOARCH="+runtime.GOARCH) {
		t.Fatalf("line 3 = %q, want GOOS=%s GOARCH=%s", lines[2], runtime.GOOS, runtime.GOARCH)
	}
}

// TestRunModeRouting (AC-9 / issue #19): legacy configs (no projects:) always
// run a single App; multi-project configs run the whole registry under one
// Supervisor only when -project is absent, and narrow to a single App when a
// project is selected.
func TestRunModeRouting(t *testing.T) {
	legacy := autopilot.Config{}
	if got := runMode(legacy, ""); got != "single" {
		t.Fatalf("legacy config must run a single App, got %q", got)
	}
	multi := autopilot.Config{Projects: []autopilot.Project{{ID: "alpha", Repo: "owner/a"}, {ID: "beta", Repo: "owner/b"}}}
	if got := runMode(multi, ""); got != "supervisor" {
		t.Fatalf("multi config without -project must run the Supervisor, got %q", got)
	}
	if got := runMode(multi, "alpha"); got != "single" {
		t.Fatalf("multi config with -project must narrow to a single App, got %q", got)
	}
	// A legacy config with a stray -project is still single (SelectProject is identity).
	if got := runMode(legacy, "anything"); got != "single" {
		t.Fatalf("legacy config must stay single regardless of -project, got %q", got)
	}
}
