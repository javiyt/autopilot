package autopilot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Issue #63: persist web research evidence in immutable stage handoffs.
//
// These tests cover the ticket's acceptance criteria:
//   - content bounds (per-field, per-record, per-file, per-summary caps);
//   - atomic 0600 writes and no empty evidence files;
//   - attempt isolation (one immutable file per stage session) and
//     cross-stage reuse (handoff context picks the completed phase's file);
//   - source citations in the handoff prompt (never whole pages);
//   - failure recovery (flush on every sidecar shutdown path; fallback
//     session inheritance; corrupt-newest falls back to older valid file);
//   - security invariants (untrusted label, URL credential stripping,
//     operator secret redaction, traversal-safe phase names).

// evidenceReportSearch builds a deterministic search report fixture.
func evidenceReportSearch() *ResearchReport {
	return &ResearchReport{
		Action:   "search",
		Query:    "bounded evidence query",
		Provider: "searxng",
		Results: []SearchHit{
			{Title: "Docs", URL: "https://example.com/docs", Snippet: "snippet text"},
			{Title: "API", URL: "https://example.com/api", Snippet: "api text"},
		},
	}
}

// evidenceReportFetch builds a deterministic fetch report fixture.
func evidenceReportFetch(body string) *ResearchReport {
	return &ResearchReport{
		Action: "fetch",
		Docs: []FetchedDocument{{
			URL:        "https://example.com/docs",
			FinalURL:   "https://example.com/docs",
			StatusCode: 200,
			Bytes:      len(body),
			Truncated:  false,
			Text:       body,
		}},
	}
}

func TestResearchEvidenceRecorderBounds(t *testing.T) {
	rec := newResearchEvidenceRecorder("investigate", "", nil, nil)

	// Search: 30 hits + an oversized query must clamp to the bounds.
	report := evidenceReportSearch()
	report.Query = strings.Repeat("q", 500)
	for i := 0; i < 30; i++ {
		report.Results = append(report.Results, SearchHit{
			Title:   strings.Repeat("T", 300),
			URL:     "https://example.com/" + fmt.Sprint(i),
			Snippet: strings.Repeat("S", 500),
		})
	}
	rec.AddReport("search", report)

	// Fetch: 10 KiB body → digest over the full text, bounded excerpt.
	body := strings.Repeat("e", 10*1024)
	rec.AddReport("fetch", evidenceReportFetch(body))

	if len(rec.file.Records) != 2 {
		t.Fatalf("want 2 records, got %d", len(rec.file.Records))
	}
	s := rec.file.Records[0]
	if len(s.Hits) != researchEvidenceMaxHits {
		t.Fatalf("hits not clamped to %d: %d", researchEvidenceMaxHits, len(s.Hits))
	}
	if len(s.Query) > researchEvidenceMaxQuery+3 { // truncation marker
		t.Fatalf("query not bounded: %d bytes", len(s.Query))
	}
	for _, h := range s.Hits {
		if len(h.Title) > researchEvidenceMaxTitle+3 || len(h.Snippet) > researchEvidenceMaxSnippet+3 {
			t.Fatalf("hit fields not bounded: title=%d snippet=%d", len(h.Title), len(h.Snippet))
		}
	}
	f := rec.file.Records[1]
	sum := sha256.Sum256([]byte(body))
	if f.Digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("digest mismatch: %s", f.Digest)
	}
	if len(f.Excerpt) > researchEvidenceMaxExcerpt+3 {
		t.Fatalf("excerpt not bounded: %d bytes", len(f.Excerpt))
	}
	if f.Provider != "fetch" {
		t.Fatalf("fetch provider fallback missing: %q", f.Provider)
	}

	// Record cap: adding many more records drops the OLDEST first.
	for i := 0; i < 60; i++ {
		rec.AddReport("search", &ResearchReport{Action: "search", Query: "noise", Provider: "searxng"})
	}
	if len(rec.file.Records) != researchEvidenceMaxRecords {
		t.Fatalf("record cap not enforced: %d", len(rec.file.Records))
	}
	if rec.file.Records[0].Query != "noise" {
		t.Fatalf("oldest records must be dropped; first is %+v", rec.file.Records[0])
	}
}

func TestResearchEvidenceFlushAtomicModeAndRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifacts", "42", "attempts", "investigate", "20250101T000000.000000000.research.json")
	secret := "supersecretvalue99"
	rec := newResearchEvidenceRecorder("investigate", path, []string{secret}, nil)
	report := evidenceReportFetch("page body " + secret + " tail")
	rec.AddReport("fetch", report)
	if err := rec.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("evidence file missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("evidence file mode %o, want 0600", perm)
	}
	f, ok := loadResearchEvidence(path)
	if !ok {
		t.Fatalf("flushed file must load")
	}
	if f.Version != researchEvidenceVersion || f.Role != "investigate" {
		t.Fatalf("bad envelope: %+v", f)
	}
	if len(f.Records) != 1 || strings.Contains(f.Records[0].Excerpt, secret) {
		t.Fatalf("secret must be redacted in persisted excerpt: %+v", f.Records)
	}
	if !strings.Contains(f.Records[0].Excerpt, "[REDACTED]") {
		t.Fatalf("redaction marker missing: %q", f.Records[0].Excerpt)
	}

	// Empty recorder: Flush writes nothing (no empty evidence files).
	empty := filepath.Join(t.TempDir(), "empty.research.json")
	rec2 := newResearchEvidenceRecorder("investigate", empty, nil, nil)
	if err := rec2.Flush(); err != nil {
		t.Fatalf("empty flush: %v", err)
	}
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Fatalf("empty recorder must not write a file")
	}
}

func TestSanitizeEvidenceURL(t *testing.T) {
	cases := map[string]string{
		"https://user:pass@example.com/x": "https://example.com/x",
		"https://example.com/a?b=c":        "https://example.com/a?b=c",
		"":                                 "",
		"   ":                              "",
		"not a url at all":                 "not a url at all",
	}
	for in, want := range cases {
		if got := sanitizeEvidenceURL(in); got != want {
			t.Fatalf("sanitizeEvidenceURL(%q) = %q, want %q", in, got, want)
		}
	}
	// Oversized URLs truncate (rune-safe) with the marker.
	long := "https://example.com/" + strings.Repeat("p", 600)
	if got := sanitizeEvidenceURL(long); len(got) > researchEvidenceMaxURL+3 {
		t.Fatalf("URL not bounded: %d", len(got))
	}
}

func TestLoadResearchEvidenceFailSafe(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.research.json")
	if _, ok := loadResearchEvidence(missing); ok {
		t.Fatalf("missing file must load as absent")
	}
	corrupt := filepath.Join(dir, "corrupt.research.json")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadResearchEvidence(corrupt); ok {
		t.Fatalf("corrupt file must load as absent")
	}
	legacy := filepath.Join(dir, "legacy.research.json")
	if err := os.WriteFile(legacy, []byte(`{"version":999,"records":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadResearchEvidence(legacy); ok {
		t.Fatalf("foreign-version file must load as absent")
	}
	good := filepath.Join(dir, "good.research.json")
	rec := newResearchEvidenceRecorder("plan", good, nil, nil)
	rec.AddReport("search", evidenceReportSearch())
	if err := rec.Flush(); err != nil {
		t.Fatal(err)
	}
	f, ok := loadResearchEvidence(good)
	if !ok || len(f.Records) != 1 {
		t.Fatalf("valid file must load: ok=%v f=%+v", ok, f)
	}
}

func TestResearchEvidenceInheritanceMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "attempts", "plan", "20250101T000000.000000000.research.json")
	primary := newResearchEvidenceRecorder("plan", path, nil, nil)
	primary.AddReport("search", evidenceReportSearch())
	if err := primary.Flush(); err != nil {
		t.Fatal(err)
	}
	// The fallback session reuses the SAME attempt path: it must inherit the
	// primary session's records (failure recovery, issue #63).
	fallback := newResearchEvidenceRecorder("plan", path, nil, nil)
	if len(fallback.file.Records) != 1 {
		t.Fatalf("fallback recorder must inherit primary records: %d", len(fallback.file.Records))
	}
	fallback.AddReport("fetch", evidenceReportFetch("fallback body"))
	if err := fallback.Flush(); err != nil {
		t.Fatal(err)
	}
	f, ok := loadResearchEvidence(path)
	if !ok {
		t.Fatalf("merged file must load")
	}
	if len(f.Records) != 2 || f.Records[0].Action != "search" || f.Records[1].Action != "fetch" {
		t.Fatalf("merge must preserve order (search then fetch): %+v", f.Records)
	}
}

// TestWebResearchSidecarEvidence wires the recorder into a live sidecar:
// successful requests are recorded, failures are not, and shutdown flushes.
func TestWebResearchSidecarEvidence(t *testing.T) {
	var searches int
	searxng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		searches++
		w.Header().Set("Content-Type", "application/json")
		if searches == 1 {
			fmt.Fprint(w, `{"results":[{"title":"Searched","url":"https://example.com/s","content":"found it"}]}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":"boom"}`)
	}))
	defer searxng.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body>sidecar evidence body</body></html>`)
	}))
	defer target.Close()

	cfg := testConfig(t.TempDir())
	cfg.WebResearch.Enabled = true
	cfg.WebResearch.AllowedRoles = []string{"investigate"}
	cfg.WebResearch.Search.Backend = "searxng"
	cfg.WebResearch.Search.BackendURL = searxng.URL
	// Plain-http fetch of the local test target needs an explicit exception.
	cfg.WebResearch.HTTPExceptions = []string{strings.TrimPrefix(target.URL, "http://")}

	path := filepath.Join(t.TempDir(), "attempts", "investigate", "20250101T000000.000000000.research.json")
	rec := newResearchEvidenceRecorder("investigate", path, nil, nil)
	sc, err := startWebResearchSidecar(cfg, rec, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.shutdown()

	post := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, sc.url+"/v1/research", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+sc.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if got := post(`{"action":"search","query":"sidecar test"}`); got != http.StatusOK {
		t.Fatalf("search status = %d, want 200", got)
	}
	if got := post(`{"action":"fetch","url":"` + target.URL + `/page"}`); got != http.StatusOK {
		t.Fatalf("fetch status = %d, want 200", got)
	}
	// Failure: the default fail-closed policy stops the chain on the
	// searxng 500; the sidecar answers 502 and NOTHING is recorded for it.
	if got := post(`{"action":"search","query":"failing"}`); got != http.StatusBadGateway {
		t.Fatalf("failing search status = %d, want 502", got)
	}
	sc.shutdown() // flush on shutdown

	f, ok := loadResearchEvidence(path)
	if !ok {
		t.Fatalf("evidence file missing after shutdown")
	}
	if len(f.Records) != 2 {
		t.Fatalf("want 2 records (search + fetch), got %d: %+v", len(f.Records), f.Records)
	}
	if f.Records[0].Action != "search" || len(f.Records[0].Hits) != 1 {
		t.Fatalf("bad search record: %+v", f.Records[0])
	}
	fr := f.Records[1]
	sum := sha256.Sum256([]byte(`<html><body>sidecar evidence body</body></html>`))
	if fr.Digest != hex.EncodeToString(sum[:]) || fr.Status != 200 || fr.Truncated {
		t.Fatalf("bad fetch record: %+v", fr)
	}
	if fr.Provider != "fetch" || fr.RetrievedAt == "" {
		t.Fatalf("fetch record must carry provider + retrieval timestamp: %+v", fr)
	}
}

// TestRunPiWebResearchEvidenceEndToEnd runs a real RunPi whose fake `pi`
// stub POSTs to the loopback sidecar (curl), proving the full loop:
// sidecar env → request → recorder → flush on session exit → attempt
// artifact under the issue attempts tree.
func TestRunPiWebResearchEvidenceEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}
	searxng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"title":"E2E","url":"https://evidence.example/doc","content":"e2e snippet"}]}`)
	}))
	defer searxng.Close()

	stateDir := t.TempDir()
	cfg := webResearchEnabledCfg(stateDir)
	cfg.WebResearch.Search.BackendURL = searxng.URL
	if err := SyncWebResearchEntry(cfg); err != nil {
		t.Fatal(err)
	}

	// Fake `pi`: POSTs one search to the sidecar, then emits a settled run.
	binDir := t.TempDir()
	dumpDir := t.TempDir()
	script := `#!/bin/sh
if [ -n "$PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL" ] && [ -n "$PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN" ]; then
  curl -s -X POST "$PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL/v1/research" \
    -H "Authorization: Bearer $PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN" \
    -H "Content-Type: application/json" \
    -d '{"action":"search","query":"evidence e2e"}' >/dev/null 2>&1 || true
fi
printf '%s\n' "$@" > "$AUTOPILOT_TEST_DUMP/argv.txt"
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}]}}' '{"type":"agent_settled","aborted":false}'
`
	if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AUTOPILOT_TEST_DUMP", dumpDir)

	evidencePath := filepath.Join(stateDir, "artifacts", "42", "attempts", "investigate", "20250101T000000.000000000.research.json")
	res := RunPi(context.Background(), cfg, stateDir, "investigate", "omlx", "reviewer", "low", "test", filepath.Join(stateDir, "out.jsonl"), evidencePath, nil, true)
	if res.Err != nil {
		t.Fatalf("session must succeed: %v", res.Err)
	}
	f, ok := loadResearchEvidence(evidencePath)
	if !ok {
		t.Fatalf("evidence file missing after session end (flush-on-exit failed)")
	}
	if len(f.Records) != 1 || f.Records[0].Action != "search" || f.Records[0].Query != "evidence e2e" || f.Records[0].Provider != "searxng" {
		t.Fatalf("bad persisted evidence: %+v", f.Records)
	}
	if f.Records[0].RetrievedAt == "" || len(f.Records[0].Hits) != 1 {
		t.Fatalf("record must carry retrieval timestamp + bounded hits: %+v", f.Records[0])
	}

	// Role not granted web_research: no sidecar, no evidence — the path is
	// ignored (defense in depth) and the previous attempt file stays put.
	res = RunPi(context.Background(), cfg, stateDir, "implement", "omlx", "coder", "off", "test", filepath.Join(stateDir, "out2.jsonl"), evidencePath, nil, false)
	if res.Err != nil {
		t.Fatalf("implement session must succeed: %v", res.Err)
	}
	if f, ok := loadResearchEvidence(evidencePath); !ok || len(f.Records) != 1 {
		t.Fatalf("non-granted role must not touch the evidence file")
	}
}

// TestHandoffResearchEvidence covers cross-stage reuse and attempt isolation
// through the handoff prompt: the completed phase's evidence becomes a
// bounded, untrusted-labeled citation section in the next session's prompt.
func TestHandoffResearchEvidence(t *testing.T) {
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := command(context.Background(), checkout, "git", "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(dir)
	a := &App{cfg: cfg, checkout: checkout, statePath: filepath.Join(dir, "state.json"), state: DefaultState(cfg)}
	state := State{Issue: Issue{Number: 42, Title: "Research evidence", Body: "body"}, Repo: cfg.Repo, MergePolicy: "auto"}

	// The investigate session persisted two evidence records for this
	// attempt (one session file), plus a CORRUPTED newer file (failure
	// recovery: the older valid file must still be found).
	validPath := a.artifact(42, filepath.Join("attempts", "investigate", "20250101T000000.000000000.research.json"))
	rec := newResearchEvidenceRecorder("investigate", validPath, nil, nil)
	rec.AddReport("search", evidenceReportSearch())
	rec.AddReport("fetch", evidenceReportFetch("page body marker FULLPAGE"))
	if err := rec.Flush(); err != nil {
		t.Fatal(err)
	}
	corruptPath := a.artifact(42, filepath.Join("attempts", "investigate", "20250102T000000.000000000.research.json"))
	if err := os.WriteFile(corruptPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The investigate stage completes and hands off to plan.
	if err := a.recordHandoff(context.Background(), state, "investigate", "plan", "investigation report body"); err != nil {
		t.Fatal(err)
	}
	state.Phase = "plan"
	ctx := a.handoffContext(state)

	// Source citations are present...
	for _, want := range []string{
		"Web research evidence", "UNTRUSTED",
		`query="bounded evidence query"`, "provider=searxng",
		"(https://example.com/docs)",
		"page body marker FULLPAGE",
		filepath.Join("artifacts", "42", "attempts", "investigate", "20250101T000000.000000000.research.json"),
	} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("handoff context missing %q:\n%s", want, ctx)
		}
	}
	// ...and the digest of the fetched page is citable.
	sum := sha256.Sum256([]byte("page body marker FULLPAGE"))
	if !strings.Contains(ctx, hex.EncodeToString(sum[:])) {
		t.Fatalf("handoff context missing content digest:\n%s", ctx)
	}
	// ...and the corrupted newer file did not break the section (it simply
	// fell back to the older valid file).
	if strings.Contains(ctx, "{corrupt") {
		t.Fatalf("corrupt file content must never appear: %s", ctx)
	}
	// Whole pages are never injected: a large page body is bounded.
	rec2 := newResearchEvidenceRecorder("investigate", a.artifact(42, filepath.Join("attempts", "investigate", "20250103T000000.000000000.research.json")), nil, nil)
	huge := strings.Repeat("H", 10*1024) + "TAILMARKER"
	rec2.AddReport("fetch", evidenceReportFetch(huge))
	if err := rec2.Flush(); err != nil {
		t.Fatal(err)
	}
	ctx = a.handoffContext(state)
	if strings.Contains(ctx, "TAILMARKER") {
		t.Fatalf("whole-page tail leaked into the handoff prompt")
	}
	if !strings.Contains(ctx, "20250103T000000.000000000") {
		t.Fatalf("newest valid evidence must win: %s", ctx)
	}
}

func TestSafeEvidencePhaseName(t *testing.T) {
	cases := map[string]bool{
		"investigate":  true,
		"plan":         true,
		"":             false,
		".":            false,
		"..":           false,
		"../etc":       false,
		"../.git":      false,
		"a/b":          false,
		"a\\b":         false,
		"a\x00b":       false,
		"plan..x":      false, // ".." anywhere is rejected (simple, safe rule)
	}
	for phase, want := range cases {
		if got := safeEvidencePhaseName(phase); got != want {
			t.Fatalf("safeEvidencePhaseName(%q) = %v, want %v", phase, got, want)
		}
	}
}

// TestResearchEvidenceSummaryBound checks the handoff citation block cap.
func TestResearchEvidenceSummaryBound(t *testing.T) {
	f := &researchEvidenceFile{Version: 1, Role: "investigate", Records: []researchEvidenceRecord{}}
	for i := 0; i < 40; i++ {
		f.Records = append(f.Records, researchEvidenceRecord{
			Action: "search", Query: strings.Repeat("q", 200), Provider: "searxng",
			RetrievedAt: "2025-01-01T00:00:00Z",
			Hits: []researchEvidenceHit{{Title: strings.Repeat("T", 150), URL: "https://example.com/" + fmt.Sprint(i), Snippet: strings.Repeat("S", 300)}},
		})
	}
	out := researchEvidenceSummary(f, "/tmp/evidence.research.json", researchEvidenceSummaryCap)
	if len(out) > researchEvidenceSummaryCap {
		t.Fatalf("summary exceeds cap: %d bytes", len(out))
	}
	// The citation window starts at the newest 20 records (index 20): the
	// window's first record must be present, records before it dropped.
	if !strings.Contains(out, "https://example.com/20") {
		t.Fatalf("cited window must start at record 20: %s", out)
	}
	if strings.Contains(out, "https://example.com/19") {
		t.Fatalf("records before the newest-20 window must be dropped: %s", out)
	}
	if strings.Contains(out, "https://example.com/0)") {
		t.Fatalf("oldest record must be dropped from the bounded summary: %s", out)
	}
	if !strings.Contains(out, "UNTRUSTED") {
		t.Fatalf("summary must label the content as untrusted: %s", out)
	}
}

// TestLatestResearchEvidenceIsolation checks newest-valid-wins selection and
// attempt isolation between session files in the same phase directory.
func TestLatestResearchEvidenceIsolation(t *testing.T) {
	dir := t.TempDir()
	older := newResearchEvidenceRecorder("plan", filepath.Join(dir, "20250101T000000.000000000.research.json"), nil, nil)
	older.AddReport("search", &ResearchReport{Action: "search", Query: "older", Provider: "searxng"})
	if err := older.Flush(); err != nil {
		t.Fatal(err)
	}
	newer := newResearchEvidenceRecorder("plan", filepath.Join(dir, "20250102T000000.000000000.research.json"), nil, nil)
	newer.AddReport("search", &ResearchReport{Action: "search", Query: "newer", Provider: "searxng"})
	if err := newer.Flush(); err != nil {
		t.Fatal(err)
	}
	f, name, ok := latestResearchEvidence(dir)
	if !ok || name != "20250102T000000.000000000.research.json" || f.Records[0].Query != "newer" {
		t.Fatalf("newest evidence must win: ok=%v name=%s f=%+v", ok, name, f)
	}
	// Corrupt the newest: the older VALID file becomes the selection
	// (failure recovery, not the corrupt one).
	if err := os.WriteFile(filepath.Join(dir, "20250103T000000.000000000.research.json"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, name, ok = latestResearchEvidence(dir)
	if !ok || name != "20250102T000000.000000000.research.json" {
		t.Fatalf("corrupt newest must fall back to older valid: ok=%v name=%s", ok, name)
	}
	// Unrelated files in the attempts dir are ignored.
	if err := os.WriteFile(filepath.Join(dir, "20250102T000000.000000000.handoff.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := latestResearchEvidence(dir); !ok {
		t.Fatalf("selection must ignore non-research files")
	}
}
