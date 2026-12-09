package autopilot

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"
)

// Per-session research sidecar (issue #49, AC-2/AC-6).
//
// The sidecar is started by RunPi ONLY for roles granted web_research: a Go
// HTTP server bound to 127.0.0.1:<ephemeral> with a random per-session
// bearer token. The generated extension's only implementation is a POST to
// /v1/research with that token. Log hygiene (AC-6): every log line carries
// URL, status, size, and class only — NEVER fetched/searched content.

const (
	webResearchSidecarPath     = "/v1/research"
	webResearchSidecarMaxBody  = 1 << 20 // 1 MiB JSON request cap
	webResearchSidecarMaxToken = 64      // hex chars (32 bytes)
)

// webResearchSidecar is the loopback-only research endpoint for one pi
// session.
type webResearchSidecar struct {
	url        string
	token      string
	timeout    time.Duration
	maxResults int
	srv        *http.Server
	router     *ResearchRouter
	logf       func(format string, args ...any)
	// evidence collects the bounded source records of every successful
	// request (issue #63); nil = no persistence (pre-#63 behavior).
	// Flushed on shutdown, which runs on every RunPi exit path.
	evidence *researchEvidenceRecorder
	// alerts reports provider failures to the operator with episode
	// dedup (issue #64); nil = no alerts (pre-#64 behavior).
	alerts *researchFailureAlerts
}

// startWebResearchSidecar binds the sidecar to 127.0.0.1 with a fresh
// random token and serves until shutdown. It never listens on a non-loopback
// interface (loopback-only by construction). A misconfigured research stack
// fails the start (RunPi fails the session — fail closed). evidence nil =
// no evidence persistence for this session.
func startWebResearchSidecar(cfg Config, evidence *researchEvidenceRecorder, alerts *researchFailureAlerts) (*webResearchSidecar, error) {
	router, err := NewResearchRouter(cfg)
	if err != nil {
		return nil, fmt.Errorf("web research: %w", err)
	}
	var tok [webResearchSidecarMaxToken / 2]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return nil, fmt.Errorf("web research: generating sidecar token: %w", err)
	}
	sc := &webResearchSidecar{
		token:      hex.EncodeToString(tok[:]),
		logf:       log.Printf,
		router:     router,
		timeout:    cfg.WebResearchTimeout(),
		maxResults: clampResearchLimit(0, cfg.WebResearch.MaxResults),
		evidence:   evidence,
		alerts:     alerts,
	}
	mux := http.NewServeMux()
	mux.HandleFunc(webResearchSidecarPath, sc.handleResearch)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("web research: sidecar loopback listen: %w", err)
	}
	sc.url = "http://" + ln.Addr().String()
	sc.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := sc.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			sc.logf("web research sidecar serve stopped: %v", err)
		}
	}()
	return sc, nil
}

// shutdown stops the sidecar immediately (session end). The evidence
// recorder flushes FIRST, best effort: a dead stage session still persists
// the bounded source records it collected (issue #63, failure recovery).
func (sc *webResearchSidecar) shutdown() {
	if sc.evidence != nil {
		if err := sc.evidence.Flush(); err != nil {
			sc.logf("web research evidence flush failed: %s", boundedError(err))
		}
	}
	if sc.srv != nil {
		sc.srv.Close()
	}
}

func writeJSONBody(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// handleResearch authenticates (constant-time bearer compare), decodes a
// bounded JSON body, dispatches to the router under a per-request timeout,
// and logs ONLY url/status/size/class (AC-6). The bounded ResearchReport is
// the response body on both success and classified failure (HTTP 200 carries
// report.failures; 502 marks a request that failed outright).
func (sc *webResearchSidecar) handleResearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONBody(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed (POST only)"})
		return
	}
	expected := "Bearer " + sc.token
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(expected)) != 1 {
		sc.logf("web research sidecar: unauthorized request from %s", r.RemoteAddr)
		writeJSONBody(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, webResearchSidecarMaxBody)
	var req webResearchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sc.logf("web research sidecar: malformed request body: %s", boundedError(err))
		writeJSONBody(w, http.StatusBadRequest, map[string]string{"error": "invalid request: " + boundedError(err)})
		return
	}
	action, err := normalizeWebResearchAction(req.Action)
	if err != nil {
		writeJSONBody(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), sc.timeout)
	defer cancel()

	var (
		report *ResearchReport
		rerr   error
	)
	switch action {
	case "search":
		report, rerr = sc.router.Search(ctx, SearchQuery{Query: req.Query, MaxResults: clampResearchLimit(req.MaxResults, sc.maxResults)})
	case "fetch":
		report, rerr = sc.router.Fetch(ctx, req.URL)
	}
	// Provider-failure alerts (issue #64): a failed request (router error, or
	// a report whose every attempt failed) notifies the operator once per
	// episode with redacted actionable diagnostics; a success during a
	// failure episode is the recovery transition. Both are nil-safe.
	if researchRequestFailed(report, rerr) {
		sc.alerts.ReportFailure(action, report, rerr)
	} else {
		sc.alerts.ReportSuccess()
	}
	if report == nil {
		report = &ResearchReport{}
	}
	report.Action = action

	if rerr != nil {
		class := failureClassOf(rerr)
		sc.logf("web research sidecar: %s failed url=%s query=%q class=%s failures=%d attempts=%d", action, req.URL, req.Query, class, len(report.Failures), len(report.Attempts))
		writeJSONBody(w, http.StatusBadGateway, report)
		return
	}
	// Evidence (issue #63): successful requests only — the bounded source
	// record (query/URL, provider, retrieval timestamp, digest, extracts)
	// is collected in memory and flushed on sidecar shutdown.
	if sc.evidence != nil {
		sc.evidence.AddReport(action, report)
	}
	switch action {
	case "fetch":
		if len(report.Docs) == 1 {
			d := report.Docs[0]
			sc.logf("web research sidecar: fetch ok url=%s status=%d size=%d truncated=%v extracted=%d class=none", d.FinalURL, d.StatusCode, d.Bytes, d.Truncated, len(d.ExtractedText))
		}
	default:
		sc.logf("web research sidecar: search ok query=%q results=%d failures=%d class=none", req.Query, len(report.Results), len(report.Failures))
	}
	writeJSONBody(w, http.StatusOK, report)
}
