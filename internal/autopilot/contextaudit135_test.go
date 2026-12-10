// contextaudit135_test.go — offline tests for the issue #135 context-growth
// audit. Everything runs against the sanitized fixture corpus in
// testdata/contextaudit: no model calls, no network, no git, no inference
// spend. Fixtures are versioned with the source and fully reproducible.
package autopilot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// contextAuditCorpus copies the fixture corpus into a temp state dir.
func contextAuditCorpus(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := "testdata/contextaudit"
	data, err := os.ReadFile(filepath.Join(src, "usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usage.jsonl"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := os.ReadDir(filepath.Join(src, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, e := range sess {
		data, err := os.ReadFile(filepath.Join(src, "sessions", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sessions", e.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestContextAuditCorpus is the offline BASELINE of the audit itself (issue
// #135): it pins the measured totals, the hotspot ranking and the growth /
// repeated-read signals of the fixture corpus, so any regression in the
// measurement pipeline fails loudly and the documented baseline stays honest.
func TestContextAuditCorpus(t *testing.T) {
	dir := contextAuditCorpus(t)
	r, err := AuditContextGrowth(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Corpus totals (usage.jsonl): triage 3000, investigate 16500 (one
	// request has NO usage and is counted as unknown, never estimated),
	// plan 12200, code 23300, review 9600 → measured 64600 input.
	if r.UsageRecords != 15 {
		t.Fatalf("usage records = %d, want 15", r.UsageRecords)
	}
	if r.TotalInput != 64600 {
		t.Fatalf("total input = %d, want 64600", r.TotalInput)
	}
	if r.TotalOutput != 3350 {
		t.Fatalf("total output = %d, want 3350", r.TotalOutput)
	}
	if r.TotalUnknown != 1 {
		t.Fatalf("unknown-usage requests = %d, want exactly 1", r.TotalUnknown)
	}
	if r.SessionLogs != 4 {
		t.Fatalf("session logs = %d, want 4", r.SessionLogs)
	}
	// Hotspot ranking: code is the measured input hotspot (23300 > 16500 >
	// 12200 > 9600 > 3000); triage is the smallest.
	if len(r.Roles) != 5 || r.Roles[0].Role != "code" || r.Roles[0].Input != 23300 {
		t.Fatalf("hotspot ranking wrong: %+v", r.Roles)
	}
	if last := r.Roles[len(r.Roles)-1]; last.Role != "triage" || last.Input != 3000 {
		t.Fatalf("least role wrong: %+v", last)
	}
	// investigate carries the explicit unknown record.
	for _, ro := range r.Roles {
		if ro.Role == "investigate" && ro.UnknownRequests != 1 {
			t.Fatalf("investigate unknown = %d, want 1", ro.UnknownRequests)
		}
	}
	// Growth: the code session grows 4000 → 5600 across 5 requests
	// (positive per-request growth); the plan session is a single request
	// (the system-prompt + tool-schema floor, no growth).
	// investigate's second message carries NO usage block, so its measurable
	// growth is zero (8000 → 8000): the missing usage is counted, never
	// estimated. Only code and review show measurable growth.
	if r.SessionsWithGrowth != 2 {
		t.Fatalf("sessions with growth = %d, want 2 (code, review)", r.SessionsWithGrowth)
	}
	byRole := map[string]auditSessionStats{}
	for _, s := range r.TopSessions {
		byRole[s.Role] = s
	}
	if c := byRole["code"]; c.FirstInput != 4000 || c.LastInput != 5600 || c.GrowthPerRequest != 400 {
		t.Fatalf("code growth wrong: %+v", c)
	}
	if p := byRole["plan"]; p.Requests != 1 || p.GrowthPerRequest != 0 || p.FirstInput != 6000 {
		t.Fatalf("single-request plan session wrong: %+v", p)
	}
	// Repeated reads: app.go read 4x → 3 repeated calls beyond the first.
	if c := byRole["code"]; c.RepeatedToolCalls != 3 {
		t.Fatalf("code repeated calls = %d, want 3", c.RepeatedToolCalls)
	}
	if rv := byRole["review"]; rv.RepeatedToolCalls != 0 {
		t.Fatalf("review repeated calls = %d, want 0", rv.RepeatedToolCalls)
	}
	if r.TotalsRepeatedToolCalls != 3 || r.RepeatedReadSessions != 1 {
		t.Fatalf("repeated totals = %d/%d, want 3/1", r.TotalsRepeatedToolCalls, r.RepeatedReadSessions)
	}
	// Usage-missing tracking: the investigate session's second message has
	// no usage block.
	if inv := byRole["investigate"]; inv.UsageMissingRequests != 1 || inv.Requests != 2 {
		t.Fatalf("investigate usage-missing wrong: %+v", inv)
	}
	// Top-session ranking is input-volume ordered: code first.
	if r.TopSessions[0].Role != "code" {
		t.Fatalf("top session = %q, want code", r.TopSessions[0].Role)
	}

	// Privacy: the fixture embeds a marker inside tool ARGUMENTS; the
	// exported report must never carry it (counts only).
	out := FormatContextAudit(r)
	if strings.Contains(out, "PI_AUDIT_FAKE_TOKEN_MARK") || strings.Contains(out, "app.go") {
		t.Fatalf("report leaks tool arguments/paths:\n%s", out)
	}
	// Determinism: the same state produces byte-identical reports.
	r2, err := AuditContextGrowth(dir)
	if err != nil {
		t.Fatal(err)
	}
	if FormatContextAudit(r2) != out {
		t.Fatal("audit report is not deterministic")
	}
	// The report must state its methodology boundary.
	for _, want := range []string{"provider-reported", "usage.jsonl", "NOT per-stage evidence"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing methodology note %q:\n%s", want, out)
		}
	}
}

// TestContextAuditEmptyState: a missing usage file and session dir yield an
// empty, well-formed report — the audit is read-only and never fails on
// partially rotated state.
func TestContextAuditEmptyState(t *testing.T) {
	dir := t.TempDir()
	r, err := AuditContextGrowth(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.UsageRecords != 0 || len(r.Roles) != 0 || len(r.TopSessions) != 0 {
		t.Fatalf("empty state must produce an empty report: %+v", r)
	}
	if out := FormatContextAudit(r); !strings.Contains(out, "no usage records") {
		t.Fatalf("empty report text wrong:\n%s", out)
	}
}

// TestContextAuditSkipsMalformedLines: broken JSONL lines are skipped, not
// fatal; a usage record without a role is ignored.
func TestContextAuditSkipsMalformedLines(t *testing.T) {
	dir := t.TempDir()
	bad := `{"event_key":"x","role":` + "\n" +
		`not json at all` + "\n" +
		`{"event_key":"ok","role":"code","tokens":{"input":10,"output":2},"usage_known":true}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "usage.jsonl"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := AuditContextGrowth(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.UsageRecords != 1 || r.TotalInput != 10 {
		t.Fatalf("malformed lines must be skipped: %+v", r)
	}
}

// TestReadAuditStateDir: the audit CLI needs ONLY state_dir — a partial
// config with no models/Telegram section must still resolve it, with the
// same env expansion the runtime applies (issue #135).
func TestReadAuditStateDir(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("repo: owner/repo\nstate_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAuditStateDir(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != dir {
		t.Fatalf("state_dir = %q, want %q", got, dir)
	}
	// Env expansion: ${PI_AUTOPILOT_STATE_DIR:-fallback}.
	t.Setenv("PI_AUTOPILOT_STATE_DIR", dir)
	if err := os.WriteFile(cfgPath, []byte("state_dir: \"${PI_AUTOPILOT_STATE_DIR:-/fallback}\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAuditStateDir(cfgPath); err != nil || got != dir {
		t.Fatalf("expanded = %q err=%v, want %q", got, err, dir)
	}
	// Missing state_dir and malformed YAML both fail closed.
	if err := os.WriteFile(cfgPath, []byte("repo: owner/repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAuditStateDir(cfgPath); err == nil {
		t.Fatal("missing state_dir must fail")
	}
	if err := os.WriteFile(cfgPath, []byte("state_dir: [unclosed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAuditStateDir(cfgPath); err == nil {
		t.Fatal("malformed YAML must fail")
	}
}
