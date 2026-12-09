package autopilot

// Ledger tests (issue #109): concurrent and multiprocess mutation safety,
// duplicate-settlement idempotency, crash/restart durability, and the
// "ledger failure blocks paid work, local stays available" contract.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func ledgerFor(t *testing.T) *CostLedger {
	t.Helper()
	l, err := OpenCostLedger(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLedgerConcurrentReserveSettle(t *testing.T) {
	l := ledgerFor(t)
	loc := time.UTC
	const workers, ops = 16, 40
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < ops; i++ {
				res, err := l.Reserve(Reservation{Provider: "qwencloud", Model: "qwen3.8-flash", EstimateMicro: 1000, Currency: "USD"})
				if err != nil {
					t.Errorf("reserve: %v", err)
					return
				}
				// Each request settles under a unique key — concurrent
				// updates must never lose or duplicate settlements.
				if _, err := l.Settle(Settlement{RequestKey: fmt.Sprintf("req-%d-%d", w, i), ReservationID: res.ID, Provider: "qwencloud", Model: "qwen3.8-flash", EstimatedMicro: 700, Currency: "USD"}, loc); err != nil {
					t.Errorf("settle: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	doc, err := l.read()
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Settlements) != workers*ops {
		t.Fatalf("lost updates: %d settlements, want %d", len(doc.Settlements), workers*ops)
	}
	total := int64(0)
	for _, s := range doc.Settlements {
		total += s.EstimatedMicro
	}
	if total != workers*ops*700 {
		t.Errorf("totals wrong: %d", total)
	}
	// No outstanding reservations remain (all settled).
	out, _ := l.Outstanding()
	if len(out) != 0 {
		t.Errorf("expected no outstanding reservations, got %d", len(out))
	}
}

func TestLedgerDuplicateSettlementIsSafe(t *testing.T) {
	l := ledgerFor(t)
	loc := time.UTC
	key := "req-dup"
	for i := 0; i < 5; i++ {
		res, _ := l.Reserve(Reservation{Provider: "p", Model: "m", EstimateMicro: 500})
		newSettled, err := l.Settle(Settlement{RequestKey: key, ReservationID: res.ID, Provider: "p", Model: "m", EstimatedMicro: 300}, loc)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && !newSettled {
			t.Fatal("first settlement must count")
		}
		if i > 0 && newSettled {
			t.Fatal("duplicate settlement counted twice")
		}
	}
	doc, _ := l.read()
	if len(doc.Settlements) != 1 {
		t.Fatalf("duplicate settlements stored: %d", len(doc.Settlements))
	}
	// Settling without a key is rejected (dedupe contract).
	if _, err := l.Settle(Settlement{Provider: "p"}, loc); err == nil {
		t.Error("keyless settlement must be rejected")
	}
}

func TestLedgerRestartKeepsReservationsAndTotals(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{StateDir: dir}
	loc := time.UTC
	l1, _ := OpenCostLedger(cfg)
	res, err := l1.Reserve(Reservation{Provider: "qwencloud", Model: "m", EstimateMicro: 2_000_000, Currency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l1.Settle(Settlement{RequestKey: "r1", ReservationID: res.ID, Provider: "qwencloud", Model: "m", EstimatedMicro: 1_500_000, Currency: "USD"}, loc); err != nil {
		t.Fatal(err)
	}
	// "Crash": reopen from scratch (new handle, same dir — exactly what a
	// restart does).
	l2, err := OpenCostLedger(cfg)
	if err != nil {
		t.Fatal(err)
	}
	settled, outstanding, _, _, err := l2.Spend("qwencloud", loc)
	if err != nil {
		t.Fatal(err)
	}
	if settled != 1_500_000 {
		t.Errorf("monthly spend lost on restart: %d", settled)
	}
	// A still-outstanding reservation survives restart and keeps blocking.
	res2, _ := l2.Reserve(Reservation{Provider: "qwencloud", Model: "m", EstimateMicro: 800_000, Currency: "USD"})
	l3, _ := OpenCostLedger(cfg) // crash again BEFORE settling res2
	out, _ := l3.Outstanding()
	if len(out) != 1 || out[0].ID != res2.ID {
		t.Fatalf("reservation lost on restart: %+v", out)
	}
	settled, outstanding, _, _, _ = l3.Spend("qwencloud", loc)
	if outstanding != 800_000 || settled != 1_500_000 {
		t.Errorf("spend accounting after restart wrong: settled=%d outstanding=%d", settled, outstanding)
	}
	// Repeated settlement after restart is still a no-op.
	newSettled, _ := l3.Settle(Settlement{RequestKey: "r1", Provider: "qwencloud", Model: "m", EstimatedMicro: 1_500_000}, loc)
	if newSettled {
		t.Error("duplicate settlement after restart double-charged")
	}
}

func TestLedgerPruneKeepsPeriodTotals(t *testing.T) {
	l := ledgerFor(t)
	loc := time.UTC
	old := time.Now().AddDate(0, 0, -90).UTC()
	_, err := l.Settle(Settlement{RequestKey: "old", Provider: "qwencloud", Model: "m", EstimatedMicro: 500_000}, loc)
	if err != nil {
		t.Fatal(err)
	}
	// Age the stored settlement manually (retention boundary).
	doc, _ := l.read()
	doc.Settlements[0].SettledAt = old
	writeDocForTest(t, l, doc)
	if _, err := l.Reserve(Reservation{Provider: "qwencloud", Model: "m", EstimateMicro: 900_000}); err != nil {
		t.Fatal(err)
	}
	// Remove detail older than 30 days: old settlement goes; the OUTSTANDING
	// reservation survives (it still blocks spend).
	removedS, removedR, err := l.Prune(30, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if removedS != 1 || removedR != 0 {
		t.Errorf("prune removed %d settlements, %d reservations; want 1/0", removedS, removedR)
	}
	settled, outstanding, _, _, err := l.Spend("qwencloud", loc)
	if err != nil {
		t.Fatal(err)
	}
	// Budget-period totals survived pruning: the settled total is untouched
	// even though the detail line is gone.
	if settled != 500_000 || outstanding != 900_000 {
		t.Errorf("period totals did not survive pruning: settled=%d outstanding=%d", settled, outstanding)
	}
	// retention 0 = keep forever.
	l2 := ledgerFor(t)
	if s, r, err := l2.Prune(0, time.Now()); s != 0 || r != 0 || err != nil {
		t.Errorf("Prune(0) must be a no-op: %v %v %v", s, r, err)
	}
}

func TestLedgerAggregation(t *testing.T) {
	l := ledgerFor(t)
	loc := time.FixedZone("CET", 3600)
	now := time.Now().UTC()
	for _, s := range []Settlement{
		{RequestKey: "a", Provider: "qwencloud", Model: "flash", Project: "p1", Issue: "1", Currency: "USD", ReportedMicro: 100, EstimatedMicro: 120},
		{RequestKey: "b", Provider: "qwencloud", Model: "flash", Project: "p1", Issue: "2", Currency: "USD", EstimatedMicro: 300, Uncertain: true},
		{RequestKey: "c", Provider: "qwencloud", Model: "max", Project: "p2", Currency: "EUR", EstimatedMicro: 900},
	} {
		s.SettledAt = now
		if _, err := l.Settle(s, loc); err != nil {
			t.Fatal(err)
		}
	}
	groups := l.Aggregate(loc)
	if len(groups) != 3 {
		t.Fatalf("expected 3 cells, got %d: %+v", len(groups), groups)
	}
	var uncertain int64
	for _, g := range groups {
		if g.Provider != "qwencloud" || g.Currency == "" || g.Day != now.In(loc).Format("2006-01-02") {
			t.Errorf("cell metadata wrong: %+v", g)
		}
		uncertain += g.UncertainMicro
	}
	if uncertain != 300 {
		t.Errorf("uncertain total wrong: %d", uncertain)
	}
}

func TestCloudPaidGate(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		StateDir: dir,
		Repo:     "o/r",
		Inference: Inference{
			Providers: []InferenceProvider{{
				Name: "qwencloud", Kind: "cloud", Protocol: "openai-compatible",
				Budget: ProviderBudget{MaxUSDPerMonth: 1.0},
			}},
			Tariffs: testTariff(),
		},
	}
	loc := time.UTC
	// Under budget: allowed.
	if err := cloudPaidGate(cfg, "qwencloud", "qwen3.8-flash"); err != nil {
		t.Fatalf("gate must allow under budget: %v", err)
	}
	// Settled spend reaching the budget blocks the next paid request.
	l, _ := OpenCostLedger(cfg)
	if _, err := l.Settle(Settlement{RequestKey: "big", Provider: "qwencloud", Currency: "USD", EstimatedMicro: 1_000_000}, loc); err != nil {
		t.Fatal(err)
	}
	err := cloudPaidGate(cfg, "qwencloud", "qwen3.8-flash")
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("gate must block at budget, got %v", err)
	}
	// Outstanding reservations count conservatively.
	cfg2 := cfg
	l2, _ := OpenCostLedger(cfg2)
	if _, err := l2.Reserve(Reservation{Provider: "qwencloud", Currency: "USD", EstimateMicro: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	if err := cloudPaidGate(cfg2, "qwencloud", "qwen3.8-flash"); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("outstanding reservations must block, got %v", err)
	}
	// Unknown tariff still blocks BEFORE the ledger is consulted.
	bad := cfg
	bad.Inference.Tariffs = nil
	if err := cloudPaidGate(bad, "qwencloud", "qwen3.8-flash"); err == nil || !strings.Contains(err.Error(), "tariff") {
		t.Fatalf("tariff gate must run first, got %v", err)
	}
	// Local providers never touch the gate.
	local := cfg
	local.Inference.Providers = append(local.Inference.Providers, InferenceProvider{Name: "loc", Kind: "local", Protocol: "ollama"})
	if err := cloudPaidGate(local, "loc", "m"); err != nil {
		t.Errorf("local providers must pass: %v", err)
	}
}

func TestCloudPaidGateBlocksOnUnreadableLedger(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{StateDir: dir, Inference: Inference{
		Providers: []InferenceProvider{{Name: "qwencloud", Kind: "cloud", Protocol: "openai-compatible"}},
		Tariffs:   testTariff(),
	}}
	// Corrupt the ledger document: the gate must FAIL CLOSED (block paid
	// work) rather than treating unreadable spend as zero.
	l, _ := OpenCostLedger(cfg)
	docPath, _ := l.LedgerPaths()
	if err := os.MkdirAll(filepath.Dir(docPath), 0700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(docPath, []byte("{corrupt"), 0600)
	err := cloudPaidGate(cfg, "qwencloud", "qwen3.8-flash")
	if err == nil || !strings.Contains(err.Error(), "ledger") {
		t.Fatalf("corrupt ledger must block paid work, got %v", err)
	}
}

// --- multiprocess: two separate OS processes mutating the same ledger ---

func TestLedgerMultiprocess(t *testing.T) {
	if os.Getenv("AUTOPILOT_LEDGER_CHILD") != "" {
		childLedgerWorker(t)
		return
	}
	dir := t.TempDir()
	const procs, opsPerProc = 3, 25
	var cmdErrs []error
	var wg sync.WaitGroup
	for p := 0; p < procs; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=TestLedgerMultiprocess")
			cmd.Env = append(os.Environ(),
				"AUTOPILOT_LEDGER_CHILD=1",
				"AUTOPILOT_LEDGER_DIR="+dir,
				fmt.Sprintf("AUTOPILOT_LEDGER_CHILD_ID=%d", p),
				fmt.Sprintf("AUTOPILOT_LEDGER_CHILD_OPS=%d", opsPerProc),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				cmdErrs = append(cmdErrs, fmt.Errorf("child %d: %v: %s", p, err, out))
			}
		}(p)
	}
	wg.Wait()
	for _, err := range cmdErrs {
		t.Error(err)
	}
	l, _ := OpenCostLedger(Config{StateDir: dir})
	doc, err := l.read()
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Settlements) != procs*opsPerProc {
		t.Fatalf("multiprocess lost updates: %d settlements, want %d", len(doc.Settlements), procs*opsPerProc)
	}
	// Duplicate settlements across processes are rejected: re-run child 0
	// (its keys are id-scoped, so the replay re-uses the SAME keys) — the
	// ledger must not grow.
	for p := 0; p < 1; p++ {
		cmd := exec.Command(os.Args[0], "-test.run=TestLedgerMultiprocess")
		cmd.Env = append(os.Environ(),
			"AUTOPILOT_LEDGER_CHILD=1", "AUTOPILOT_LEDGER_DIR="+dir,
			"AUTOPILOT_LEDGER_CHILD_ID=0", fmt.Sprintf("AUTOPILOT_LEDGER_CHILD_OPS=%d", opsPerProc),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("replay child failed: %v: %s", err, out)
		}
	}
	doc, _ = l.read()
	if len(doc.Settlements) != procs*opsPerProc {
		t.Fatalf("cross-process duplicate settlement double-charged: %d", len(doc.Settlements))
	}
}

// childLedgerWorker settles unique-key settlements (child id-scoped, so a
// replay with the same id re-uses the same keys and must dedupe).
func childLedgerWorker(t *testing.T) {
	t.Helper()
	dir := os.Getenv("AUTOPILOT_LEDGER_DIR")
	id := os.Getenv("AUTOPILOT_LEDGER_CHILD_ID")
	ops := 1
	fmt.Sscanf(os.Getenv("AUTOPILOT_LEDGER_CHILD_OPS"), "%d", &ops)
	l, err := OpenCostLedger(Config{StateDir: dir})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for i := 0; i < ops; i++ {
		key := fmt.Sprintf("child-%s-req-%d", id, i)
		if _, err := l.Settle(Settlement{RequestKey: key, Provider: "qwencloud", Model: "m", EstimatedMicro: 10, Currency: "USD"}, time.UTC); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(0)
}

// writeDocForTest overwrites the ledger document (test-only surgery).
func writeDocForTest(t *testing.T, l *CostLedger, doc *ledgerDoc) {
	t.Helper()
	docPath, _ := l.LedgerPaths()
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, data, 0600); err != nil {
		t.Fatal(err)
	}
}
