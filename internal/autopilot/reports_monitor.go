package autopilot

// Reporting monitor and operator controls (issue #114): the opt-in daily
// summary, deduplicated budget alerts, the usage report assembly and the
// /cloud privacy override. All payloads contain identities, counts and
// money — never credentials or source code.

import (
	"context"
	"fmt"
	"log"
	"time"
)

// reportsMonitor ticks once a minute: delivers the daily summary when due
// (durable per-date dedup survives restarts) and fires deduplicated
// threshold/exhaustion alerts for capped cloud providers. Failures are
// logged, never fatal; offline Telegram simply drops the message (the date
// key is marked delivered — documented limitation, no delivery guarantee).
func (a *App) reportsMonitor(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.checkDailySummary()
			a.checkBudgetAlerts()
		}
	}
}

func (a *App) checkDailySummary() {
	s := a.snapshot()
	key, due := DailySummaryDue(s, a.cfg, time.Now().UTC())
	if !due {
		return
	}
	a.notify(a.USAGEReportForScope(s, "daily summary"))
	_ = a.update(func(st *State) { st.LastDailySummary = key })
}

func (a *App) checkBudgetAlerts() {
	rows := BuildBudgetReport(a.cfg)
	if len(rows) == 0 {
		return
	}
	loc, err := a.cfg.Inference.Ledger.ledgerLocation()
	if err != nil {
		return
	}
	month := periodKey(loc, time.Now().In(loc))
	var alerts map[string]bool
	a.update(func(st *State) {
		if st.BudgetAlerts == nil {
			st.BudgetAlerts = map[string]bool{}
		}
		alerts = st.BudgetAlerts
	})
	for _, r := range rows {
		if r.LedgerErr || r.LimitUSD <= 0 {
			continue
		}
		key, msg, fire := BudgetAlertDecision(r.Provider, month, int64(r.CommittedUSD*1e6), int64(r.LimitUSD*1e6), alerts)
		if !fire {
			continue
		}
		a.notify(msg)
		a.update(func(st *State) { st.BudgetAlerts[key] = true })
	}
}

// USAGEReport builds the /usage payload for the runner's scope.
func (a *App) USAGEReport() string {
	s := a.snapshot()
	scope := a.cfg.SelectedProjectID
	if scope == "" {
		scope = a.cfg.Repo
	}
	return a.USAGEReportForScope(s, scope)
}

// USAGEReportForScope assembles the report: usage-log aggregates, ledger
// budget positions and the merge-cost line. Never contains credentials or
// source code.
func (a *App) USAGEReportForScope(s State, scope string) string {
	records, err := LoadUsage(UsageLogPath(a.cfg))
	if err != nil {
		log.Printf("reports: usage log unreadable: %v", err)
	}
	rows := BuildUsageRows(records, a.cfg.SelectedProjectID)
	budgets := BuildBudgetReport(a.cfg)
	return FormatUsageReport(scope, rows, budgets, s.MergedCount)
}

// handleCloudCommand is the authorized project-scoped cloud privacy
// override (/cloud on|off). It can only NARROW access: turning cloud off
// refuses every paid request at routing AND at the request-boundary
// admission; turning it back on restores exactly the CONFIGURED scope — no
// command can bypass hard budgets or privacy policy (the configured gates
// still decide). The toggle is auditable (durable timestamp + note).
func (a *App) handleCloudCommand(rest string, reply func(string)) {
	switch rest {
	case "off":
		if !a.snapshot().CloudDisabled {
			a.setCloudDisabled(true)
		}
		reply("Cloud inference is DISABLED for this project: paid requests are refused at routing and at the request boundary. Local-only inference keeps running. (Audited.)")
	case "on":
		if !a.snapshot().CloudDisabled {
			reply("Cloud is already enabled within the configured scope.")
			return
		}
		a.setCloudDisabled(false)
		reply("Cloud override cleared: cloud inference resumes only within the configured gates (global gate, project consent, budgets, tariffs). (Audited.)")
	default:
		reply("Usage: /cloud on|off — project-scoped cloud privacy override (issue #114).")
	}
}

func (a *App) setCloudDisabled(v bool) {
	now := time.Now().UTC()
	_ = a.update(func(st *State) {
		st.CloudDisabled = v
		st.CloudToggledAt = now
		st.CloudToggleNote = fmt.Sprintf("operator /cloud %s", map[bool]string{true: "off", false: "on"}[v])
	})
	log.Printf("cloud override changed: disabled=%v at %s (audited)", v, now.Format(time.RFC3339))
}

// sessionCloudOverride returns the per-session config copy carrying the
// durable project override into routing and the request boundary.
func (a *App) sessionConfigFor(s State) Config {
	cfg := a.cfg
	cfg.CloudDisabled = s.CloudDisabled
	cfg.IssueNumber = s.Issue.Number
	return cfg
}
