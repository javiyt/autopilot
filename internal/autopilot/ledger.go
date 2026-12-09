package autopilot

// Durable, concurrency-safe shared inference cost ledger (issue #109).
//
// One durable source of truth for cloud spending across all managed
// repositories and concurrent workers on the Raspberry Pi. The ledger is
// the existing persistence approach taken to its transactional conclusion:
//
//   - a single JSON document (<state_dir>/ledger/cost-ledger.json) mutated
//     strictly under an exclusive flock on <state_dir>/ledger/ledger.lock —
//     the same lock primitive the supervisor already uses;
//   - every mutation is a full read-modify-write of the document, persisted
//     atomically (temp file + fsync + rename), so a crash leaves either the
//     old or the new document — never a torn one;
//   - crash recovery is the document itself: OUTSTANDING RESERVATIONS
//     survive a restart (they are never silently dropped), duplicate
//     settlements are rejected by request-key deduplication, and monthly
//     period totals are running totals that pruning never touches;
//   - reservation/settlement/release are atomic primitives; settlement is
//     idempotent per request key.
//
// GUARANTEE / SINGLE-CONTROLLER REQUIREMENT: the flock coordinates every
// process that shares the SAME ledger directory on the SAME host. Multiple
// hosts sharing one cloud budget are NOT enforced by independent local
// ledgers — a shared transactional coordinator or exclusive ledger ownership
// on one host is required for multi-host budgets. This package never claims
// otherwise (docs/hybrid-inference.md).
//
// Redaction: the ledger stores only accounting metadata (IDs, provider/
// model/role/project/issue labels, token counts, money). Prompts, code,
// authorization headers and secrets are never written here — the upstream
// usage capture (#108) already excludes them.
//
// Budget enforcement: a paid cloud request is blocked while the provider's
// current-period spend (settled + outstanding reservations — conservative)
// reaches its Budget.MaxUSDPerMonth, and a ledger that cannot be read or
// written BLOCKS new paid work. Local-only inference never touches the
// ledger and remains available.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// LedgerConfig configures the shared cost ledger (inference.ledger).
type LedgerConfig struct {
	// Timezone is the IANA zone the billing periods (day/month keys) are
	// computed in. REQUIRED to be explicit: "" defaults to UTC and is
	// recorded, never guessed silently.
	Timezone string `yaml:"timezone"`
	// RetentionDays bounds how long DETAIL records (reservations,
	// settlements) are kept. Period TOTALS are preserved when detail is
	// pruned. 0 (default) = keep forever.
	RetentionDays int `yaml:"retention_days"`
}

// ledgerLocation resolves the configured billing timezone.
func (lc LedgerConfig) ledgerLocation() (*time.Location, error) {
	if strings.TrimSpace(lc.Timezone) == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(lc.Timezone)
}

// Reservation is a conservative spend hold taken before a paid request.
type Reservation struct {
	ID            string    `json:"id"`
	Project       string    `json:"project,omitempty"`
	Issue         string    `json:"issue,omitempty"`
	Provider      string    `json:"provider"`
	Model         string    `json:"model"`
	Role          string    `json:"role,omitempty"`
	Currency      string    `json:"currency"`
	EstimateMicro int64     `json:"estimate_micro"`
	ReservedAt    time.Time `json:"reserved_at"`
	Settled       bool      `json:"settled"`
}

// Settlement is one counted spend. RequestKey deduplicates: settling the
// same request twice is a no-op, never a double charge.
type Settlement struct {
	RequestKey     string `json:"request_key"`
	ReservationID  string `json:"reservation_id,omitempty"`
	Project        string `json:"project,omitempty"`
	Issue          string `json:"issue,omitempty"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	Role           string `json:"role,omitempty"`
	Currency       string `json:"currency"`
	ReportedMicro  int64  `json:"reported_micro,omitempty"`
	EstimatedMicro int64  `json:"estimate_micro"`
	// Uncertain marks a charge that was estimated (e.g. a failed session
	// whose provider usage was never reported). Uncertain charges count
	// toward spend conservatively and stay visible via UncertainMicro.
	Uncertain bool      `json:"uncertain,omitempty"`
	SettledAt time.Time `json:"settled_at"`
}

// ledgerDoc is the whole transactional document.
type ledgerDoc struct {
	Version int `json:"version"`
	// PeriodTotals are running per-provider per-period settled totals
	// (periodKey -> micro). PRUNING DETAIL NEVER TOUCHES THESE — budget
	// period totals survive retention pruning and restarts.
	PeriodTotals map[string]map[string]int64 `json:"period_totals"`
	Reservations []Reservation               `json:"reservations"`
	Settlements  []Settlement                `json:"settlements"`
	UpdatedAt    time.Time                   `json:"updated_at"`
}

func newLedgerDoc() *ledgerDoc {
	return &ledgerDoc{Version: 1, PeriodTotals: map[string]map[string]int64{}, UpdatedAt: time.Now().UTC()}
}

// CostLedger is the process-shared cost ledger handle. Every operation
// re-opens the lock, mutates and atomically persists — safe across
// goroutines and OS processes sharing the ledger directory.
type CostLedger struct {
	dir string
}

// OpenCostLedger returns the ledger for the config's state dir. A nil-safe
// ledger is NOT provided: callers that may run local-only must not call
// ledger methods (the paid gate does exactly that check).
func OpenCostLedger(cfg Config) (*CostLedger, error) {
	if cfg.StateDir == "" {
		return nil, fmt.Errorf("cost ledger requires state_dir")
	}
	dir := filepath.Join(cfg.StateDir, "ledger")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &CostLedger{dir: dir}, nil
}

// LedgerPaths exposes the document/lock paths (tests, ops, backup tooling).
func (l *CostLedger) LedgerPaths() (docPath, lockPath string) {
	return filepath.Join(l.dir, "cost-ledger.json"), filepath.Join(l.dir, "ledger.lock")
}

// withLock runs fn under the exclusive ledger lock (blocking), then
// persists the (possibly unchanged) document atomically. The document is
// re-read INSIDE the lock: the lock, not the read, orders concurrent
// mutations from other processes.
func (l *CostLedger) withLock(fn func(doc *ledgerDoc) error) error {
	docPath, lockPath := l.LedgerPaths()
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	doc := newLedgerDoc()
	if data, err := os.ReadFile(docPath); err == nil {
		if err := json.Unmarshal(data, doc); err != nil {
			// A torn document is impossible with atomic renames; a corrupt
			// one must surface, not silently reset spending.
			return fmt.Errorf("cost ledger corrupt (%s): %w", docPath, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if doc.PeriodTotals == nil {
		doc.PeriodTotals = map[string]map[string]int64{}
	}
	doc.UpdatedAt = time.Now().UTC()
	if err := fn(doc); err != nil {
		return err
	}
	tmp := docPath + ".tmp"
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if f, err := os.OpenFile(tmp, os.O_RDWR, 0600); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
	return os.Rename(tmp, docPath)
}

func (l *CostLedger) read() (*ledgerDoc, error) {
	docPath, _ := l.LedgerPaths()
	doc := newLedgerDoc()
	data, err := os.ReadFile(docPath)
	if err != nil {
		if os.IsNotExist(err) {
			return doc, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, doc); err != nil {
		return nil, fmt.Errorf("cost ledger corrupt (%s): %w", docPath, err)
	}
	return doc, nil
}

// periodKey is the monthly billing period key ("2006-01") in the ledger's
// explicit timezone; dayKey the daily key ("2006-01-02").
func periodKey(loc *time.Location, ts time.Time) string { return ts.In(loc).Format("2006-01") }
func dayKey(loc *time.Location, ts time.Time) string    { return ts.In(loc).Format("2006-01-02") }

// Reserve atomically places a conservative spend hold. Returns the stored
// reservation. estimateMicro 0 is allowed (unknown bounds record the
// attempt; settlement carries the real number).
func (l *CostLedger) Reserve(res Reservation) (Reservation, error) {
	var out Reservation
	err := l.withLock(func(doc *ledgerDoc) error {
		if res.ID == "" {
			res.ID = newReservationID(res)
		}
		res.ReservedAt = time.Now().UTC()
		res.Settled = false
		doc.Reservations = append(doc.Reservations, res)
		out = res
		return nil
	})
	return out, err
}

func newReservationID(r Reservation) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s|%d|%d", r.Provider, r.Model, r.Role, r.Project, r.Issue, r.EstimateMicro, time.Now().UnixNano())
	return "res-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// Settle atomically books one spend. It is IDEMPOTENT per RequestKey: a
// duplicate settlement (retry, replayed event, second controller) is a
// no-op returning newSettled=false — never a double charge. When the
// settlement references a reservation, that reservation is marked settled
// in the same transaction.
func (l *CostLedger) Settle(s Settlement, loc *time.Location) (newSettled bool, err error) {
	err = l.withLock(func(doc *ledgerDoc) error {
		if s.RequestKey == "" {
			return fmt.Errorf("settlement requires a request key (dedupe)")
		}
		for _, existing := range doc.Settlements {
			if existing.RequestKey == s.RequestKey {
				newSettled = false
				return nil // duplicate: counted once
			}
		}
		s.SettledAt = time.Now().UTC()
		for i := range doc.Reservations {
			if s.ReservationID != "" && doc.Reservations[i].ID == s.ReservationID {
				doc.Reservations[i].Settled = true
			}
		}
		doc.Settlements = append(doc.Settlements, s)
		pk := periodKey(loc, s.SettledAt)
		if doc.PeriodTotals[s.Provider] == nil {
			doc.PeriodTotals[s.Provider] = map[string]int64{}
		}
		doc.PeriodTotals[s.Provider][pk] += s.EstimatedMicro
		newSettled = true
		return nil
	})
	return
}

// Release atomically drops an outstanding reservation without settling
// (e.g. the request never started). Releasing a settled or unknown
// reservation is a no-op.
func (l *CostLedger) Release(reservationID string) error {
	return l.withLock(func(doc *ledgerDoc) error {
		for i := range doc.Reservations {
			if doc.Reservations[i].ID == reservationID && !doc.Reservations[i].Settled {
				doc.Reservations = append(doc.Reservations[:i], doc.Reservations[i+1:]...)
				break
			}
		}
		return nil
	})
}

// Spend is the conservative spend for one provider in the current billing
// period: settled totals + ALL outstanding reservations (a hold taken
// earlier still blocks new paid work). budgetUSD <= 0 means unlimited.
func (l *CostLedger) Spend(provider string, loc *time.Location) (settledMicro, outstandingMicro, budgetMicro int64, budgetSet bool, err error) {
	doc, err := l.read()
	if err != nil {
		return 0, 0, 0, false, err
	}
	pk := periodKey(loc, time.Now())
	if totals, ok := doc.PeriodTotals[provider]; ok {
		settledMicro = totals[pk]
	}
	for _, r := range doc.Reservations {
		if r.Provider == provider && !r.Settled {
			outstandingMicro += r.EstimateMicro
		}
	}
	return settledMicro, outstandingMicro, 0, false, nil
}

// Outstanding lists unsettled reservations (crash recovery inspection,
// reconciliation tooling).
func (l *CostLedger) Outstanding() ([]Reservation, error) {
	doc, err := l.read()
	if err != nil {
		return nil, err
	}
	var out []Reservation
	for _, r := range doc.Reservations {
		if !r.Settled {
			out = append(out, r)
		}
	}
	return out, nil
}

// LedgerUsageGroup is one aggregation cell: totals with explicit currency
// and timezone-stamped period keys.
type LedgerUsageGroup struct {
	Provider       string
	Model          string
	Project        string
	Issue          string
	Day            string
	Period         string
	Currency       string
	Requests       int
	ReportedMicro  int64
	EstimatedMicro int64
	UncertainMicro int64
}

// Aggregate groups settlements by day/period/project/issue/provider/model
// in the ledger's explicit timezone. Only settlement detail is aggregated;
// pruning removes detail but PeriodTotals (via Spend) remain authoritative
// for budget enforcement.
func (l *CostLedger) Aggregate(loc *time.Location) []LedgerUsageGroup {
	doc, err := l.read()
	if err != nil {
		return nil
	}
	cells := map[string]*LedgerUsageGroup{}
	for _, s := range doc.Settlements {
		key := strings.Join([]string{s.Provider, s.Model, s.Project, s.Issue, dayKey(loc, s.SettledAt), s.Currency}, "|")
		c, ok := cells[key]
		if !ok {
			c = &LedgerUsageGroup{Provider: s.Provider, Model: s.Model, Project: s.Project, Issue: s.Issue, Day: dayKey(loc, s.SettledAt), Period: periodKey(loc, s.SettledAt), Currency: s.Currency}
			cells[key] = c
		}
		c.Requests++
		c.ReportedMicro += s.ReportedMicro
		c.EstimatedMicro += s.EstimatedMicro
		if s.Uncertain {
			c.UncertainMicro += s.EstimatedMicro
		}
	}
	out := make([]LedgerUsageGroup, 0, len(cells))
	for _, c := range cells {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day < out[j].Day
		}
		return out[i].Provider+out[i].Model < out[j].Provider+out[j].Model
	})
	return out
}

// Prune removes settlement/reservation detail older than retention, while
// PRESERVING the budget-period totals (PeriodTotals is never touched).
// Settled reservations are detail too; outstanding ones are NEVER pruned
// (they still block spend). retentionDays <= 0 disables pruning.
func (l *CostLedger) Prune(retentionDays int, now time.Time) (removedSettlements, removedReservations int, err error) {
	if retentionDays <= 0 {
		return 0, 0, nil
	}
	cutoff := now.AddDate(0, 0, -retentionDays)
	err = l.withLock(func(doc *ledgerDoc) error {
		var settlements []Settlement
		for _, s := range doc.Settlements {
			if s.SettledAt.Before(cutoff) {
				removedSettlements++
				continue
			}
			settlements = append(settlements, s)
		}
		doc.Settlements = settlements
		var reservations []Reservation
		for _, r := range doc.Reservations {
			if !r.Settled {
				reservations = append(reservations, r) // outstanding survives: still blocks spend
				continue
			}
			if r.ReservedAt.Before(cutoff) {
				removedReservations++
				continue
			}
			reservations = append(reservations, r)
		}
		doc.Reservations = reservations
		return nil
	})
	return
}

// cloudPaidGate is the full gate in front of a PAID cloud request:
// tariff known (#108) AND ledger healthy AND provider budget headroom
// remaining. A ledger that cannot be read BLOCKS new paid work; local-only
// inference never reaches this gate and stays available.
func cloudPaidGate(cfg Config, provider, model string) error {
	if err := cloudTariffGate(cfg, provider, model); err != nil {
		return err
	}
	prov, ok := providerByName(cfg.Inference.Providers, provider)
	if !ok || prov.Kind != "cloud" {
		return nil
	}
	budgetUSD := prov.Budget.MaxUSDPerMonth
	l, err := OpenCostLedger(cfg)
	if err != nil {
		return fmt.Errorf("cost ledger unavailable — paid requests are blocked while local-only inference remains available: %w", err)
	}
	loc, err := cfg.Inference.Ledger.ledgerLocation()
	if err != nil {
		return fmt.Errorf("inference.ledger.timezone %q is not a valid IANA zone: %w", cfg.Inference.Ledger.Timezone, err)
	}
	settledMicro, outstanding, _, _, err := l.Spend(provider, loc)
	if err != nil {
		return fmt.Errorf("cost ledger unreadable — paid requests are blocked while local-only inference remains available: %w", err)
	}
	if budgetUSD > 0 {
		budgetMicro := int64(budgetUSD * 1_000_000)
		if settledMicro+outstanding >= budgetMicro {
			return fmt.Errorf("cloud provider %q reached its monthly budget (%.2f USD spent/reserved of %.2f): paid requests are blocked until the next billing period or a budget raise", provider, float64(settledMicro+outstanding)/1e6, budgetUSD)
		}
	}
	return nil
}

// reserveForCloud books a conservative pre-request reservation for a paid
// cloud request: the tariff-bounded worst case for one request (context
// window input + max output tokens output). Tariff/model metadata gaps
// yield a 0-estimate reservation that still records the attempt; the
// settlement carries the real number.
func reserveForCloud(l *CostLedger, cfg Config, provider, model, role string) (Reservation, error) {
	est := int64(0)
	if prov, ok := providerByName(cfg.Inference.Providers, provider); ok {
		for _, m := range prov.Models {
			if m.ID != model {
				continue
			}
			if _, tm, found := FindTariff(cfg.Inference.Tariffs, provider, model); found {
				in, _, _, out, _ := tm.pricing(int64(m.ContextWindow))
				if m.ContextWindow > 0 && in > 0 {
					est += (int64(m.ContextWindow)*in + 999_999) / 1_000_000
				}
				if m.MaxOutputTokens > 0 && out > 0 {
					est += (int64(m.MaxOutputTokens)*out + 999_999) / 1_000_000
				}
			}
		}
	}
	project := cfg.SelectedProjectID
	if project == "" {
		project = cfg.Repo
	}
	currency := "USD"
	if t, _, found := FindTariff(cfg.Inference.Tariffs, provider, model); found {
		currency = t.Currency
	}
	return l.Reserve(Reservation{Project: project, Provider: provider, Model: model, Role: role, Currency: currency, EstimateMicro: est})
}

// settleSession books the session's accounted spend and resolves the
// reservation in the SAME logical step (settlement is transactional and
// idempotent per request key). failed sessions with unknown usage settle
// their reservation estimate as an UNCERTAIN charge: conservative, visible,
// never lost.
func settleSession(l *CostLedger, cfg Config, reservation Reservation, records []UsageRecord, failed bool) error {
	loc, err := cfg.Inference.Ledger.ledgerLocation()
	if err != nil {
		loc = time.UTC
	}
	if len(records) == 0 {
		if !failed {
			return l.Release(reservation.ID)
		}
		// Failed with zero reported usage: book the hold as uncertain.
		_, err := l.Settle(Settlement{
			RequestKey:     reservation.ID,
			ReservationID:  reservation.ID,
			Project:        reservation.Project,
			Provider:       reservation.Provider,
			Model:          reservation.Model,
			Role:           reservation.Role,
			Currency:       reservation.Currency,
			EstimatedMicro: reservation.EstimateMicro,
			Uncertain:      true,
		}, loc)
		return err
	}
	estMicro := int64(0)
	reportedMicro := int64(0)
	keys := make([]string, 0, len(records))
	for _, r := range records {
		estMicro += (r.EstimatedCostNanos + 999) / 1000 // nano -> micro, ceil
		reportedMicro += r.ReportedCostMicro
		keys = append(keys, r.EventKey)
	}
	sort.Strings(keys)
	_, err = l.Settle(Settlement{
		RequestKey:     strings.Join(keys, ","),
		ReservationID:  reservation.ID,
		Project:        reservation.Project,
		Provider:       reservation.Provider,
		Model:          reservation.Model,
		Role:           reservation.Role,
		Currency:       reservation.Currency,
		ReportedMicro:  reportedMicro,
		EstimatedMicro: estMicro,
	}, loc)
	return err
}
