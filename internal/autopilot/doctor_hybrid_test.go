package autopilot

// Hybrid-inference doctor tests (issue #115): the free diagnostics are
// fully offline, secret-free and never issue paid requests. The managed
// cloud probes remain zero-token capability checks (tested in
// cloudprovider_test.go); this file covers the static/operator-position
// section rendered by hybridDoctor.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hybridDoctorOutput(t *testing.T) (string, Config) {
	t.Helper()
	cfg, _ := loadRouterConfig(t)
	lines := hybridDoctor(cfg)
	return strings.Join(lines, "\n"), cfg
}

// localOnlyDoctorOutput loads the catalog WITHOUT the global cloud gate
// (the local-only default installations ship with).
func localOnlyDoctorOutput(t *testing.T) string {
	t.Helper()
	os.Setenv("HYBRID_TEST_CLOUD_KEY", "sk-test-not-real")
	t.Cleanup(func() { os.Unsetenv("HYBRID_TEST_CLOUD_KEY") })
	path := writeHybridConfig(t, "    candidates:\n      - provider: mac-studio\n        model: qwen2.5:7b\n", false)
	cfg, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(hybridDoctor(cfg), "\n")
}

// Local-only default: the gate reports disabled, providers with identities
// only, and NO secrets (env-backed key values never appear).
func TestHybridDoctorLocalOnlyDefault(t *testing.T) {
	out := localOnlyDoctorOutput(t)
	if !strings.Contains(out, "cloud gate: disabled") {
		t.Errorf("local-only default must be visible: %q", out)
	}
	if !strings.Contains(out, "provider mac-studio: local") || !strings.Contains(out, "provider qwencloud: cloud") {
		t.Errorf("provider identities missing: %q", out)
	}
	for _, bad := range []string{"sk-test-not-real", "HYBRID_TEST_CLOUD_KEY", "api_key:"} {
		if strings.Contains(out, bad) {
			t.Fatalf("doctor output leaked %q: %q", bad, out)
		}
	}
	if !strings.Contains(out, "doctor NEVER issues paid generation requests") {
		t.Errorf("the no-paid-probes guarantee must be explicit: %q", out)
	}
	// Tariffs must be priced in the hybrid fixture.
	if !strings.Contains(out, "tariffs:") {
		t.Errorf("tariff summary missing: %q", out)
	}
}

// A provider without a monthly cap must be flagged: admissions against it
// would be refused by the budget gate.
func TestHybridDoctorUncappedCloudFlagged(t *testing.T) {
	out, _ := hybridDoctorOutput(t)
	if !strings.Contains(out, "backup-cloud: cloud, NO cap") {
		t.Fatalf("uncapped cloud provider must be flagged: %q", out)
	}
	if !strings.Contains(out, "qwencloud: cloud, cap 25.00 USD/month") {
		t.Fatalf("capped cloud provider position missing: %q", out)
	}
}

// Ledger position: usable ledger reports the outstanding count; a
// permission problem degrades to a WARNING that still keeps local
// inference available.
func TestHybridDoctorLedgerWarning(t *testing.T) {
	out, _ := hybridDoctorOutput(t)
	if !strings.Contains(out, "cost ledger: usable") {
		t.Fatalf("healthy ledger must report usable: %q", out)
	}

	cfg, _ := loadRouterConfig(t)
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.StateDir = blocker
	out = strings.Join(hybridDoctor(cfg), "\n")
	if !strings.Contains(out, "WARNING: cost ledger:") || !strings.Contains(out, "local inference unaffected") {
		t.Fatalf("ledger permission failure must degrade to an explicit WARNING: %q", out)
	}
}

// Concurrency policy and candidate routing summary are rendered; unlimited
// defaults are disclosed rather than hidden.
func TestHybridDoctorPolicySummary(t *testing.T) {
	out, _ := hybridDoctorOutput(t)
	if !strings.Contains(out, "concurrency:") {
		t.Fatalf("concurrency policy missing: %q", out)
	}
	if !strings.Contains(out, "routing:") || !strings.Contains(out, "ordered candidates") {
		t.Fatalf("candidate routing summary missing: %q", out)
	}
	cfg, _ := loadRouterConfig(t)
	cfg.Workers.MaxInference = 2
	out = strings.Join(hybridDoctor(cfg), "\n")
	if !strings.Contains(out, "max_inference=2") {
		t.Fatalf("configured concurrency ceiling missing: %q", out)
	}
}

// Legacy single-backend installations stay untouched: no hybrid section,
// no cloud anything.
func TestHybridDoctorLegacyNoCatalog(t *testing.T) {
	out := strings.Join(hybridDoctor(Config{}), "\n")
	if !strings.Contains(out, "legacy single-backend mode") {
		t.Fatalf("legacy mode must render the legacy line: %q", out)
	}
	if strings.Contains(out, "cloud") {
		t.Fatalf("legacy doctor must not mention cloud: %q", out)
	}
}
