// contextaudit.go — Pi context-growth and token-consumption audit (issue #135).
//
// This analyzer establishes a REPRODUCIBLE, OFFLINE baseline of where input
// tokens go: it reads the durable telemetry the autopilot already produces —
//
//   - <state>/usage.jsonl: one UsageRecord per provider request (issue #108;
//     provider-reported usage, explicit unknown when the provider reported
//     nothing — never counted as free), and
//   - the raw per-session Pi JSONL event logs under <state>/sessions/ and
//     <state>/artifacts/<issue>/sessions/: per-request usage blocks (context
//     growth curve) and tool-call turns (repeated reads / re-read churn).
//
// It never calls a model, never spends inference, and never exports prompt
// text, tool arguments or repository content: reports carry only counts,
// roles, models and file names. Provider-reported usage and "unknown usage"
// records are kept distinct — estimates are never presented as measured.
package autopilot

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// auditRoleStats aggregates usage.jsonl records for one role (stage).
type auditRoleStats struct {
	Role             string `json:"role"`
	Requests         int    `json:"requests"`
	Input            int64  `json:"input"`
	Output           int64  `json:"output"`
	Reasoning        int64  `json:"reasoning"`
	CachedInputRead  int64  `json:"cached_input_read"`
	CachedInputWrite int64  `json:"cached_input_write"`
	UnknownRequests  int    `json:"unknown_requests"`
	FailedRequests   int    `json:"failed_requests"`
	// InputSharePct is this role's share of the total MEASURED input tokens.
	InputSharePct float64 `json:"input_share_pct"`
	// CacheHitPct is cached_input_read / input over measured records.
	CacheHitPct float64 `json:"cache_hit_pct"`
}

// auditSessionStats describes one session log (one Pi stage run).
type auditSessionStats struct {
	Role     string `json:"role"`
	Path     string `json:"path"`
	Issue    int    `json:"issue,omitempty"`
	Requests int    `json:"requests"`
	// TotalInput is the cumulative measured input across the session's
	// requests (the sort key for the top-sessions ranking).
	TotalInput int64 `json:"total_input"`
	// FirstInput/LastInput are the first and last per-request input counts:
	// LastInput-FirstInput approximates the context growth across the run
	// (provider-reported values; the system prompt + tool schemas are the
	// floor of the first request).
	FirstInput int64 `json:"first_input"`
	LastInput  int64 `json:"last_input"`
	// GrowthPerRequest is the average input growth between consecutive
	// requests (0 when the session has a single request).
	GrowthPerRequest int64 `json:"growth_per_request"`
	// RepeatedToolCalls counts tool invocations whose (name+arguments) pair
	// repeats within the session: the strongest "repeated reads / churn"
	// signal. Only COUNTS are exported — never arguments or content.
	RepeatedToolCalls int            `json:"repeated_tool_calls"`
	ToolCallsByType   map[string]int `json:"tool_calls_by_type"`
	// UsageMissingRequests: assistant messages that carried no usage block.
	UsageMissingRequests int `json:"usage_missing_requests"`
}

// ContextAuditReport is the full offline audit result.
type ContextAuditReport struct {
	// Source describes what was read (counts only).
	UsageFile          string `json:"usage_file"`
	UsageRecords       int    `json:"usage_records"`
	SessionLogs        int    `json:"session_logs"`
	SessionsWithGrowth int    `json:"sessions_with_growth"`
	// Totals across MEASURED (usage-known) records.
	TotalInput   int64 `json:"total_input"`
	TotalOutput  int64 `json:"total_output"`
	TotalUnknown int   `json:"total_unknown_requests"`
	// Roles ranked by measured input share (hotspot ranking).
	Roles []auditRoleStats `json:"roles"`
	// TopSessions are the sessions with the highest cumulative measured
	// input, descending (bounded, deterministic).
	TopSessions []auditSessionStats `json:"top_sessions"`
	// RepeatedReadSessions count sessions with repeated tool invocations.
	RepeatedReadSessions int `json:"repeated_read_sessions"`
	// TotalsRepeatedToolCalls sums the repeated-invocation counts.
	TotalsRepeatedToolCalls int `json:"totals_repeated_tool_calls"`
}

// auditPiLine is the slice of the raw Pi JSONL event stream the audit reads.
type auditPiLine struct {
	Type    string `json:"type"`
	Message struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Content []struct {
			Type      string          `json:"type"`
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"content"`
		Usage *piUsage `json:"usage"`
	} `json:"message"`
}

// auditUsagePath resolves usage.jsonl for a state directory.
func auditUsagePath(stateDir string) string { return filepath.Join(stateDir, "usage.jsonl") }

// AuditContextGrowth runs the offline context-growth audit over a state
// directory. Missing inputs are fine (empty report sections); malformed lines
// are skipped, never fatal — the audit must work on partially rotated state.
func AuditContextGrowth(stateDir string) (*ContextAuditReport, error) {
	report := &ContextAuditReport{UsageFile: auditUsagePath(stateDir)}

	// 1) usage.jsonl: authoritative per-request accounting (issue #108).
	type roleAgg struct{ s auditRoleStats }
	roleOrder := []string{}
	byRole := map[string]*roleAgg{}
	if f, err := os.Open(report.UsageFile); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var r UsageRecord
			if json.Unmarshal([]byte(line), &r) != nil || r.Role == "" {
				continue
			}
			a := byRole[r.Role]
			if a == nil {
				a = &roleAgg{}
				a.s.Role = r.Role
				byRole[r.Role] = a
				roleOrder = append(roleOrder, r.Role)
			}
			a.s.Requests++
			a.s.Input += r.Tokens.Input
			a.s.Output += r.Tokens.Output
			a.s.Reasoning += r.Tokens.Reasoning
			a.s.CachedInputRead += r.Tokens.CachedInputRead
			a.s.CachedInputWrite += r.Tokens.CachedInputWrite
			if !r.UsageKnown {
				a.s.UnknownRequests++
				report.TotalUnknown++
			}
			if r.Failed {
				a.s.FailedRequests++
			}
			report.UsageRecords++
			report.TotalInput += r.Tokens.Input
			report.TotalOutput += r.Tokens.Output
		}
		f.Close()
	}
	for _, role := range roleOrder {
		a := byRole[role].s
		if report.TotalInput > 0 {
			a.InputSharePct = round1(100 * float64(a.Input) / float64(report.TotalInput))
		}
		if a.Input > 0 {
			a.CacheHitPct = round1(100 * float64(a.CachedInputRead) / float64(a.Input))
		}
		report.Roles = append(report.Roles, a)
	}
	// Hotspot ranking: measured input share, descending; ties by role name
	// for deterministic output.
	sort.SliceStable(report.Roles, func(i, j int) bool {
		if report.Roles[i].Input != report.Roles[j].Input {
			return report.Roles[i].Input > report.Roles[j].Input
		}
		return report.Roles[i].Role < report.Roles[j].Role
	})

	// 2) Session logs: context growth curve + repeated tool-call churn.
	sessions := []auditSessionStats{}
	scan := func(dir string, issue int) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			if s, ok := auditSessionLog(filepath.Join(dir, e.Name()), issue); ok {
				sessions = append(sessions, s)
			}
		}
	}
	scan(filepath.Join(stateDir, "sessions"), 0)
	if arts, err := os.ReadDir(filepath.Join(stateDir, "artifacts")); err == nil {
		for _, a := range arts {
			if !a.IsDir() {
				continue
			}
			if n, cerr := strconv.Atoi(a.Name()); cerr == nil {
				scan(filepath.Join(stateDir, "artifacts", a.Name(), "sessions"), n)
			}
		}
	}
	// Sessions rank by cumulative measured input; the session log's message
	// usage blocks are the per-request view.
	sort.SliceStable(sessions, func(i, j int) bool {
		if sessions[i].TotalInput != sessions[j].TotalInput {
			return sessions[i].TotalInput > sessions[j].TotalInput
		}
		return sessions[i].Path < sessions[j].Path
	})
	report.SessionLogs = len(sessions)
	const maxSessions = 20
	for i, s := range sessions {
		if i >= maxSessions {
			break
		}
		report.TopSessions = append(report.TopSessions, s)
		if s.LastInput > s.FirstInput {
			report.SessionsWithGrowth++
		}
		if s.RepeatedToolCalls > 0 {
			report.RepeatedReadSessions++
			report.TotalsRepeatedToolCalls += s.RepeatedToolCalls
		}
	}
	return report, nil
}

// auditSessionLog parses one raw Pi session JSONL into growth + tool stats.
func auditSessionLog(path string, issue int) (auditSessionStats, bool) {
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	role := name
	if i := strings.Index(name, "-"); i > 0 {
		role = name[:i]
	}
	f, err := os.Open(path)
	if err != nil {
		return auditSessionStats{}, false
	}
	defer f.Close()
	s := auditSessionStats{Role: role, Path: path, Issue: issue, ToolCallsByType: map[string]int{}}
	callCounts := map[string]int{}
	var prevInput int64
	havePrev := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	growths := []int64{}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev auditPiLine
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Type != "message_end" || ev.Message.Role != "assistant" {
			continue
		}
		s.Requests++
		for _, b := range ev.Message.Content {
			if b.Type != "toolCall" {
				continue
			}
			s.ToolCallsByType[b.Name]++
			// (name+arguments) identity: the churn key. Arguments are
			// counted, never stored or exported.
			callCounts[b.Name+" "+string(b.Arguments)]++
		}
		if ev.Message.Usage == nil {
			s.UsageMissingRequests++
			continue
		}
		t := usageEventToTokens(ev.Message.Usage)
		s.TotalInput += t.Input
		if !havePrev {
			s.FirstInput = t.Input
			havePrev = true
		} else {
			growths = append(growths, t.Input-prevInput)
		}
		prevInput = t.Input
	}
	s.LastInput = prevInput
	for _, g := range growths {
		if g > 0 {
			s.GrowthPerRequest += g
		}
	}
	if len(growths) > 0 {
		s.GrowthPerRequest /= int64(len(growths))
	}
	for _, c := range callCounts {
		if c > 1 {
			s.RepeatedToolCalls += c - 1
		}
	}
	return s, s.Requests > 0
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

// FormatContextAudit renders a deterministic text report. Counts only: no
// prompts, no tool arguments, no repository content (issue #135 privacy
// contract).
func FormatContextAudit(r *ContextAuditReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Pi context-growth audit (issue #135)\n")
	fmt.Fprintf(&b, "sources: %s (%d records), %d session log(s)\n", r.UsageFile, r.UsageRecords, r.SessionLogs)
	fmt.Fprintf(&b, "measured totals: input=%d output=%d unknown-usage requests=%d\n", r.TotalInput, r.TotalOutput, r.TotalUnknown)
	fmt.Fprintf(&b, "\nrole hotspots (ranked by measured input share):\n")
	if len(r.Roles) == 0 {
		b.WriteString("  (no usage records)\n")
	}
	for _, ro := range r.Roles {
		fmt.Fprintf(&b, "  %-10s requests=%-4d input=%-9d output=%-8d share=%.1f%% cache-hit=%.1f%% unknown=%d failed=%d\n",
			ro.Role, ro.Requests, ro.Input, ro.Output, ro.InputSharePct, ro.CacheHitPct, ro.UnknownRequests, ro.FailedRequests)
	}
	fmt.Fprintf(&b, "\ncontext growth (top sessions by input volume):\n")
	if len(r.TopSessions) == 0 {
		b.WriteString("  (no session logs)\n")
	}
	for _, s := range r.TopSessions {
		fmt.Fprintf(&b, "  %-9s issue=%-4d requests=%-3d input=%-8d first=%-7d last=%-7d growth/req=%-6d repeated-calls=%d usage-missing=%d\n",
			s.Role, s.Issue, s.Requests, s.TotalInput, s.FirstInput, s.LastInput, s.GrowthPerRequest, s.RepeatedToolCalls, s.UsageMissingRequests)
	}
	fmt.Fprintf(&b, "\nrepeated tool invocations: %d across %d session(s) (churn signal; arguments never exported)\n",
		r.TotalsRepeatedToolCalls, r.RepeatedReadSessions)
	b.WriteString("\nmethodology: provider-reported usage from usage.jsonl; growth from per-message\n")
	b.WriteString("usage blocks in raw session logs. Unknown-usage requests are counted, never\n")
	b.WriteString("estimated. Aggregate oMLX history is NOT per-stage evidence and is not used here.\n")
	return b.String()
}
