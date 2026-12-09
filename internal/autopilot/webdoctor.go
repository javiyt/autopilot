package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Web provider diagnostics (issue #62).
//
// The web doctor probes the CONFIGURED web research provider stack (the
// single active search backend, the fetch path and the supervisor-generated
// Pi entry) and renders a bounded, REDACTED report: status per component
// (healthy / degraded / unavailable), measured latency for the connectivity
// probe, and actionable remediation. It distinguishes three failure kinds:
//
//   - auth: the provider ANSWERED and rejected the credential (401/403) —
//     the service is up, the fix is local (config.yaml / env key);
//   - network: the provider could not be reached at all (dial failure,
//     DNS, timeout, cancellation) — the fix is infrastructure;
//   - config/schema: the provider answered but the request was misconfigured
//     (invalid backend_url) or the response violated the documented JSON
//     contract (non-JSON, parse failure, wrong success marker) — the fix is
//     the instance/contract, not the network.
//
// Auth and config/schema failures are DEGRADED: the operator can fix them
// locally and the provider is otherwise up. Network failures are
// UNAVAILABLE: no operator action on this host can reach the provider.
//
// Redaction (mirrors ManagedDoctor AC-3): only key SOURCES are ever printed
// (webResearchKeySource), never key values; details are the providers'
// bounded failure messages, which never embed credentials.
//
// `doctor --brief` (DoctorBrief) is untouched and remains fully offline:
// only the FULL doctor runs the web provider probes.

// WebDoctorStatus is one component's outcome of the web doctor.
type WebDoctorStatus string

const (
	// WebDoctorHealthy: the component verified (probe succeeded, envelope
	// valid, entry registered).
	WebDoctorHealthy WebDoctorStatus = "healthy"
	// WebDoctorDegraded: reachable but wrong — rejected credential
	// (401/403), contract/schema mismatch, invalid local config, or an
	// unregistered/tampered Pi entry. Locally fixable.
	WebDoctorDegraded WebDoctorStatus = "degraded"
	// WebDoctorUnavailable: the component's provider could not be reached
	// (network failure, timeout, cancellation).
	WebDoctorUnavailable WebDoctorStatus = "unavailable"
)

const (
	// webDoctorProbeTimeout bounds one live provider probe. The operator's
	// shorter configured timeout_seconds wins when set (a provider that
	// cannot answer a tiny probe in 5s is not healthy for doctor either).
	webDoctorProbeTimeout = 10 * time.Second
	// webDoctorProbeQuery is the fixed, neutral probe search query.
	webDoctorProbeQuery = "pi-autopilot doctor probe"
)

// WebDoctorCheck is one bounded, content-free diagnostic component.
type WebDoctorCheck struct {
	// Component names the diagnostic: "search", "fetch", "registration".
	Component string `json:"component"`
	// Status is the component outcome.
	Status WebDoctorStatus `json:"status"`
	// LatencyMS is the measured probe round-trip (0 = no live probe).
	LatencyMS int `json:"latency_ms,omitempty"`
	// Detail is the bounded outcome detail (never a credential value).
	Detail string `json:"detail,omitempty"`
	// Remediation is the actionable fix; empty when healthy.
	Remediation string `json:"remediation,omitempty"`
}

// WebDoctorReport is the bounded web doctor output. Report lines are
// rendered doctor-style (webDoctorLines): redacted, one line per component.
type WebDoctorReport struct {
	// Enabled mirrors web_research.enabled; a disabled feature reports
	// healthy with no checks (nothing to probe) and Doctor() prints no
	// web doctor section (ManagedDoctor already reports "disabled").
	Enabled bool `json:"enabled"`
	// Backend names the active search backend ("" when disabled).
	Backend string `json:"backend,omitempty"`
	// Status is the worst component status (healthy with no checks).
	Status WebDoctorStatus `json:"status"`
	// Checks holds the per-component diagnostics in fixed order.
	Checks []WebDoctorCheck `json:"checks,omitempty"`
}

// webDoctorWorst returns the more severe of two statuses.
func webDoctorWorst(a, b WebDoctorStatus) WebDoctorStatus {
	severity := map[WebDoctorStatus]int{
		WebDoctorHealthy:     0,
		WebDoctorDegraded:    1,
		WebDoctorUnavailable: 2,
	}
	if severity[a] >= severity[b] {
		return a
	}
	return b
}

// WebDoctor runs the web provider diagnostics (issue #62). It performs at
// most ONE live probe search on the configured backend (bounded by the
// shorter of webDoctorProbeTimeout and the configured timeout_seconds), one
// local fetch-envelope validation, and one local Pi-entry verification —
// no other network I/O. For the camofox backend the fetch path IS the
// control endpoint, so its check inherits the search probe outcome instead
// of probing twice.
func WebDoctor(ctx context.Context, cfg Config) (*WebDoctorReport, error) {
	report := &WebDoctorReport{Status: WebDoctorHealthy}
	wr := cfg.WebResearch
	if !wr.Enabled {
		return report, nil
	}
	report.Enabled = true
	report.Backend = wr.Search.Backend

	search := webDoctorSearchCheck(ctx, cfg)
	report.Checks = append(report.Checks, search)

	var fetch WebDoctorCheck
	if wr.Search.Backend == "camofox" {
		// The camofox fetch path is the same control endpoint the search
		// probe already exercised: inherit its outcome (no second probe).
		fetch = WebDoctorCheck{
			Component:   "fetch",
			Status:      search.Status,
			LatencyMS:   0,
			Detail:      "served by the camofox control endpoint (covered by the search check)",
			Remediation: search.Remediation,
		}
	} else {
		// No network: validate the secure fetch envelope locally (issue
		// #52 guarantees are config-derived — https-only, SSRF gate,
		// redirect budget, body cap).
		policy := cfg.webResearchPolicy()
		fetch = WebDoctorCheck{
			Component: "fetch",
			Status:    WebDoctorHealthy,
			Detail: fmt.Sprintf(
				"secure fetch envelope ok (https-only, SSRF gate, %d KiB body cap, %ds timeout)",
				policy.MaxBytes/1024, int(policy.Timeout.Seconds())),
		}
	}
	report.Checks = append(report.Checks, fetch)

	report.Checks = append(report.Checks, webDoctorRegistrationCheck(cfg))

	for _, c := range report.Checks {
		report.Status = webDoctorWorst(report.Status, c.Status)
	}
	return report, nil
}

// webDoctorSearchCheck probes the configured search backend once and maps
// the outcome to a bounded, redacted check.
func webDoctorSearchCheck(ctx context.Context, cfg Config) WebDoctorCheck {
	wr := cfg.WebResearch
	backend := wr.Search.Backend
	timeout := webDoctorProbeTimeout
	if t := cfg.WebResearchTimeout(); t < timeout {
		timeout = t
	}

	var provider SearchProvider
	var buildErr error
	switch backend {
	case "searxng":
		provider, buildErr = NewSearXNGProvider(wr.Search.BackendURL, wr.Search.APIKey, timeout)
	case "4get":
		provider, buildErr = New4getProvider(wr.Search.BackendURL, wr.Search.APIKey, timeout)
	case "camofox":
		provider, buildErr = NewCamofoxProvider(wr.Search.BackendURL, wr.Search.APIKey, timeout)
	default:
		buildErr = fmt.Errorf("backend %q not recognized", backend)
	}
	if buildErr != nil {
		// Local configuration failure: no network involved, the fix is
		// in config.yaml. Degraded, not unavailable (nothing to reach).
		return WebDoctorCheck{
			Component:   "search",
			Status:      WebDoctorDegraded,
			Detail:      "config: " + boundedError(buildErr),
			Remediation: "fix web_research.search.backend_url in config.yaml (absolute http(s) URL)",
		}
	}

	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	hits, err := provider.Search(pctx, SearchQuery{Query: webDoctorProbeQuery, MaxResults: 1})
	latency := int(time.Since(start).Milliseconds())
	if err == nil {
		return WebDoctorCheck{
			Component: "search",
			Status:    WebDoctorHealthy,
			LatencyMS: latency,
			Detail:    fmt.Sprintf("probe search ok (%d result(s))", len(hits)),
		}
	}
	status, detail := webDoctorClassifySearchError(err)
	return WebDoctorCheck{
		Component:   "search",
		Status:      status,
		LatencyMS:   latency,
		Detail:      detail,
		Remediation: webDoctorSearchRemediation(cfg, status, err),
	}
}

// webDoctorClassifySearchError maps a probe failure to the web doctor
// status: 401/403 is an AUTH failure (degraded), network failures are
// UNAVAILABLE, and response-contract (schema) failures are degraded.
func webDoctorClassifySearchError(err error) (WebDoctorStatus, string) {
	cls := failureClassOf(err)
	msg := boundedError(err)
	switch cls {
	case FailureSearchAuth:
		// The provider answered and rejected the credential: distinct
		// from both network and configuration failures (issue #62).
		return WebDoctorDegraded, msg
	case FailureSearchTimeout, FailureSearchCanceled:
		return WebDoctorUnavailable, msg
	case FailureSearchUnavailable:
		// The providers report dial/DNS/route failures as "<backend>
		// unreachable: ..."; every other search-unavailable message means
		// the server answered (HTTP non-2xx, non-JSON, parse/schema
		// failure, oversized body, TLS verification) — reachable, wrong.
		if strings.Contains(msg, "unreachable") {
			return WebDoctorUnavailable, msg
		}
		return WebDoctorDegraded, msg
	default:
		// provider-error (redirect budget on the search backend, etc.):
		// reachable but misbehaving.
		return WebDoctorDegraded, msg
	}
}

// webDoctorSearchRemediation renders the actionable fix for a non-healthy
// search probe. It prints key SOURCES only, never key values (AC-3).
func webDoctorSearchRemediation(cfg Config, status WebDoctorStatus, err error) string {
	backend := cfg.WebResearch.Search.Backend
	if status == WebDoctorUnavailable {
		return "check network reachability to the backend URL (service up, route, firewall, DNS)"
	}
	if failureClassOf(err) == FailureSearchAuth {
		src := webResearchKeySource(cfg)
		switch backend {
		case "searxng":
			return "verify web_research.search.api_key (key source: " + src + ") against the SearXNG instance"
		case "4get":
			return "set or refresh the 4get pass token in web_research.search.api_key (key source: " + src + ")"
		case "camofox":
			return "set or refresh CAMOFOX_ACCESS_KEY in web_research.search.api_key (key source: " + src + ")"
		}
	}
	// Degraded non-auth: invalid local config or response-contract
	// (schema) mismatch with the documented backend API.
	return "verify the backend serves the documented " + backend + " JSON contract and web_research.search config (see README backend contract)"
}

// webDoctorRegistrationCheck verifies the supervisor-generated Pi entry
// locally (manifest + content hash; no network): an allowlisted role runs
// with the verified entry or fails closed, so an unregistered or tampered
// entry is a degraded diagnostic with a concrete fix (re-run setup).
func webDoctorRegistrationCheck(cfg Config) WebDoctorCheck {
	component := "registration"
	manifestPath, entryDir := webResearchPaths(cfg)
	expected := webResearchEntryHash()
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return WebDoctorCheck{
			Component:   component,
			Status:      WebDoctorDegraded,
			Detail:      "web research entry manifest missing (" + manifestPath + ")",
			Remediation: "re-run pi-autopilot setup to (re)install the generated entry",
		}
	}
	var m webResearchManifest
	if err := json.Unmarshal(data, &m); err != nil || m.Source != webResearchBuiltinSource || m.SHA256 != expected {
		return WebDoctorCheck{
			Component:   component,
			Status:      WebDoctorDegraded,
			Detail:      "web research entry manifest is stale or unreadable (" + manifestPath + ")",
			Remediation: "re-run pi-autopilot setup to (re)install the generated entry",
		}
	}
	h, err := hashDir(entryDir)
	if err != nil || h != expected {
		return WebDoctorCheck{
			Component:   component,
			Status:      WebDoctorDegraded,
			Detail:      "web research entry content no longer matches the pinned hash (lost or tampered)",
			Remediation: "re-run pi-autopilot setup to regenerate the entry",
		}
	}
	return WebDoctorCheck{
		Component: component,
		Status:    WebDoctorHealthy,
		Detail:    "entry verified (sha256 " + h[:12] + "...)",
	}
}

// webDoctorLines renders the report as doctor lines: a summary line plus
// one line per component. Degraded components carry a WARNING prefix; the
// caller (Doctor) hard-fails the full doctor on any unavailable component.
// Redacted: the inputs are bounded provider messages and key sources only.
func webDoctorLines(r *WebDoctorReport) []string {
	if !r.Enabled {
		return nil
	}
	lines := []string{"web doctor: " + string(r.Status) + " (backend: " + r.Backend + ")"}
	for _, c := range r.Checks {
		line := "web " + c.Component + ": " + string(c.Status)
		if c.LatencyMS > 0 {
			line += fmt.Sprintf(" (latency %dms)", c.LatencyMS)
		}
		if c.Detail != "" {
			line += ", detail: " + c.Detail
		}
		if c.Status != WebDoctorHealthy && c.Remediation != "" {
			line += ", fix: " + c.Remediation
		}
		if c.Status == WebDoctorDegraded {
			line = "WARNING: " + line
		}
		lines = append(lines, line)
	}
	return lines
}
