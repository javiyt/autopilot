package main

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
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
