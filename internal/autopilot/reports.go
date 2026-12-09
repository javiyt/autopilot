package autopilot

// Usage, provider-health and spend reporting (issue #114, extending #22):
// "what did Autopilot do overnight, what did it spend, did local recover?"
//
// Pure builders + formatters over the durable sources (usage log #108,
// cost ledger #109, circuit breakers #111) so the aggregates are
// fixture-testable. Report payloads NEVER contain credentials or source
// code — only identities, counts, tokens and money.

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// usageRow is one provider/model aggregate from the usage log.
type usageRow struct {
	Provider       string
	Model          string
	Requests       int
	FailedReqs     int
	UnknownUsage   int
	InTokens       int64
	CachedTokens   int64
	OutputTokens   int64
	ReasonTokens   int64
	ReportedNanos  int64
	EstimatedNanos int64
	Currency       string
}

// BuildUsageRows aggregates the usage log records for one scope (empty
// project = global). Unknown-usage requests are counted EXPLICITLY — never
// folded into reported cost, never assumed free.
func BuildUsageRows(records []UsageRecord, project string) []usageRow {
	cells := map[string]*usageRow{}
	for _, r := range records {
		if project != "" && r.Project != project {
			continue
		}
		key := r.Provider + "|" + r.Model
		c, ok := cells[key]
		if !ok {
			c = &usageRow{Provider: r.Provider, Model: r.Model, Currency: "USD"}
			cells[key] = c
		}
		c.Requests++
		if r.Failed {
			c.FailedReqs++
		}
		if !r.UsageKnown {
			c.UnknownUsage++
		}
		c.InTokens += r.Tokens.Input
		c.CachedTokens += r.Tokens.CachedInputRead
		c.OutputTokens += r.Tokens.Output
		c.ReasonTokens += r.Tokens.Reasoning
		c.ReportedNanos += r.ReportedCostMicro * 1000
		c.EstimatedNanos += r.EstimatedCostNanos
		if r.Currency != "" {
			c.Currency = r.Currency
		}
	}
	rows := make([]usageRow, 0, len(cells))
	for _, c := range cells {
		rows = append(rows, *c)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Provider != rows[j].Provider {
			return rows[i].Provider < rows[j].Provider
		}
		return rows[i].Model < rows[j].Model
	})
	return rows
}

// BudgetRow is one provider's budget position for the /budget report.
type BudgetRow struct {
	Provider       string
	LimitUSD       float64
	CommittedUSD   float64
	OutstandingUSD float64
	RemainingUSD   float64
	Exhausted      bool
	LedgerErr      bool
}

// BuildBudgetReport reads the ledger under the lock for every cloud
// provider with a configured cap. Unreadable ledger rows are marked
// LedgerErr (fail closed in admission; visible here).
func BuildBudgetReport(cfg Config) []BudgetRow {
	rows := []BudgetRow{}
	if len(cfg.Inference.Providers) == 0 {
		return rows
	}
	var l *CostLedger
	loc, locErr := cfg.Inference.Ledger.ledgerLocation()
	if cfg.StateDir != "" && locErr == nil {
		l, _ = OpenCostLedger(cfg)
	}
	for _, p := range cfg.Inference.Providers {
		if p.Kind != "cloud" || p.Budget.MaxUSDPerMonth <= 0 {
			continue
		}
		row := BudgetRow{Provider: p.Name, LimitUSD: p.Budget.MaxUSDPerMonth}
		if l == nil {
			row.LedgerErr = true
			rows = append(rows, row)
			continue
		}
		snap := l.TotalsSnapshot(p.Name, loc)
		if snap.Err != nil {
			row.LedgerErr = true
			rows = append(rows, row)
			continue
		}
		row.OutstandingUSD = float64(snap.OutstandingMicro) / 1e6
		row.CommittedUSD = float64(snap.SettledMicro+snap.OutstandingMicro) / 1e6
		row.RemainingUSD = row.LimitUSD - row.CommittedUSD
		if row.RemainingUSD < 0 {
			row.RemainingUSD = 0
		}
		row.Exhausted = snap.SettledMicro+snap.OutstandingMicro >= int64(p.Budget.MaxUSDPerMonth*1_000_000)
		rows = append(rows, row)
	}
	return rows
}

// HealthRow is one remote endpoint's breaker position for /providers.
type HealthRow struct {
	Endpoint    string
	State       string
	LastClass   string
	Consecutive int
}

// BuildHealthReport snapshots every tracked circuit (issue #111).
func BuildHealthReport(b *CircuitBreakers) []HealthRow {
	if b == nil {
		return nil
	}
	snap := b.SnapshotDetail()
	rows := make([]HealthRow, 0, len(snap))
	for _, c := range snap {
		rows = append(rows, HealthRow{Endpoint: c.Key, State: string(c.State), LastClass: string(c.LastClass), Consecutive: c.Consecutive})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Endpoint < rows[j].Endpoint })
	return rows
}

// FormatUSD renders fixed-point nano currency units for humans.
func FormatUSD(nanos int64) string {
	whole := nanos / 1_000_000_000
	frac := (nanos % 1_000_000_000) / 10_000_000 // 2 decimals
	sign := ""
	if nanos < 0 {
		sign = "-"
		nanos = -nanos
		whole = nanos / 1_000_000_000
		frac = (nanos % 1_000_000_000) / 10_000_000
	}
	return fmt.Sprintf("%s%.2f USD", sign, float64(whole)+float64(frac)/100)
}

// CostPerSuccessfulMerge never divides by zero: with no confirmed merges
// it reports the aggregate and states that no merge has completed yet.
// Spend from failed attempts is NEVER attributed only to successful
// requests — it stays in the total, disclosed as such.
func CostPerSuccessfulMerge(totalNanos int64, merges int) string {
	if merges <= 0 {
		return fmt.Sprintf("Cost per successful merge: n/a (no confirmed merges yet; total spend so far %s)", FormatUSD(totalNanos))
	}
	return fmt.Sprintf("Cost per successful merge: %s (%d confirmed merges)", FormatUSD(totalNanos/int64(merges)), merges)
}

// FormatUsageReport renders the /usage payload: scope, per provider/model
// token and cost aggregates, uncertain disclosures, daily/monthly ledger
// totals, outstanding reservations and budget remaining. No secrets, no
// source code — identities and money only.
func FormatUsageReport(scope string, rows []usageRow, budgets []BudgetRow, merges int) string {
	var b strings.Builder
	title := "global"
	if scope != "" {
		title = scope
	}
	fmt.Fprintf(&b, "Usage report (%s)\n", title)
	if len(rows) == 0 {
		b.WriteString("No usage records yet.\n")
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "- %s/%s: %d requests (%d failed, %d unknown-usage); in %d (cached %d) / out %d / reasoning %d tokens; reported %s, estimated %s\n",
			r.Provider, r.Model, r.Requests, r.FailedReqs, r.UnknownUsage,
			r.InTokens, r.CachedTokens, r.OutputTokens, r.ReasonTokens,
			FormatUSD(r.ReportedNanos), FormatUSD(r.EstimatedNanos))
	}
	var outstanding int64
	for _, br := range budgets {
		outstanding += int64(br.OutstandingUSD * 1e9)
	}
	if outstanding > 0 {
		fmt.Fprintf(&b, "Outstanding reservations: %s (conservative hold, reconciled on settle)\n", FormatUSD(outstanding))
	}
	for _, br := range budgets {
		status := "ok"
		if br.Exhausted {
			status = "EXHAUSTED"
		}
		if br.LedgerErr {
			status = "ledger unavailable"
		}
		fmt.Fprintf(&b, "Budget %s: %s of %.2f USD committed, %.2f USD remaining (%s)\n",
			br.Provider, FormatUSD(int64(br.CommittedUSD*1e9)), br.LimitUSD, br.RemainingUSD, status)
	}
	var total int64
	for _, r := range rows {
		total += r.EstimatedNanos
	}
	b.WriteString(CostPerSuccessfulMerge(total, merges))
	return b.String()
}

// FormatBudgetReport renders the /budget payload.
func FormatBudgetReport(rows []BudgetRow) string {
	var b strings.Builder
	b.WriteString("Cloud budget report\n")
	if len(rows) == 0 {
		b.WriteString("No cloud providers with caps configured (cloud disabled by default).\n")
		return b.String()
	}
	for _, r := range rows {
		if r.LedgerErr {
			fmt.Fprintf(&b, "- %s: cap %.2f USD, ledger UNAVAILABLE (paid requests blocked)\n", r.Provider, r.LimitUSD)
			continue
		}
		fmt.Fprintf(&b, "- %s: %.4f of %.2f USD committed, %.4f USD remaining\n", r.Provider, r.CommittedUSD, r.LimitUSD, r.RemainingUSD)
	}
	return b.String()
}

// FormatHealthReport renders the /providers payload (endpoint identities
// only — never URLs with credentials).
func FormatHealthReport(rows []HealthRow) string {
	var b strings.Builder
	b.WriteString("Inference provider health\n")
	if len(rows) == 0 {
		b.WriteString("No tracked endpoints (no failures recorded; all circuits closed).\n")
		return b.String()
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "- %s: %s (last class %q, consecutive %d)\n", r.Endpoint, r.State, r.LastClass, r.Consecutive)
	}
	return b.String()
}

// DailySummaryDue reports whether the daily summary for NOW is due and not
// yet delivered: restart-safe because the delivered date key is durable
// state. tz resolution failures mean "never due" (config error surfaces at
// load-time validation instead).
func DailySummaryDue(s State, cfg Config, now time.Time) (dateKey string, due bool) {
	ds := cfg.Reports.DailySummary
	if !ds.Enabled {
		return "", false
	}
	loc, err := time.LoadLocation(ds.Timezone)
	if err != nil {
		return "", false
	}
	schedule, err := time.Parse("15:04", ds.Time)
	if err != nil {
		return "", false
	}
	local := now.In(loc)
	key := local.Format("2006-01-02")
	if s.LastDailySummary == key {
		return key, false // delivered today already (restart-safe dedup)
	}
	today := time.Date(local.Year(), local.Month(), local.Day(), schedule.Hour(), schedule.Minute(), 0, 0, loc)
	if now.Before(today) {
		return key, false // scheduled time not reached yet
	}
	return key, true
}

// BudgetAlertDecision decides a deduplicated threshold/exhaustion alert for
// one provider position. Dedup key: "<provider>:<period-key>:<level>" —
// each level fires ONCE per period per provider (no notification storms).
func BudgetAlertDecision(provider, periodKey string, committedMicro, limitMicro int64, alert map[string]bool) (key string, message string, fire bool) {
	if limitMicro <= 0 || alert == nil {
		return "", "", false
	}
	pct := float64(committedMicro) / float64(limitMicro)
	level := ""
	switch {
	case pct >= 1.0:
		level = "exhausted"
	case pct >= 0.8:
		level = "threshold-80"
	default:
		return "", "", false
	}
	key = provider + ":" + periodKey + ":" + level
	if alert[key] {
		return key, "", false // already notified this episode
	}
	return key, fmt.Sprintf("Cloud budget alert [%s]: %s reached %.0f%% of the %.2f USD monthly cap for %s.",
		level, FormatUSD(committedMicro*1000), pct*100, float64(limitMicro)/1e6, provider), true
}
