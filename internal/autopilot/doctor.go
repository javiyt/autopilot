package autopilot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

func Doctor(parent context.Context, cfg Config) (string, error) {
	// Container state_dir resolution/guard (issue #150): the diagnostics
	// report the effective (resolved) state dir and fail early when the
	// container state target is unusable. Identity for native configs.
	resolved, err := ResolveStateDir(cfg)
	if err != nil {
		return "", err
	}
	cfg.StateDir = resolved
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	var lines []string
	lines = append(lines, "platform: "+platformLabel())
	for _, tool := range []string{"git", "gh", "pi"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			return "", err
		}
		lines = append(lines, tool+": "+path)
	}
	out, err := command(ctx, "", "gh", "auth", "status")
	if err != nil {
		return "", fmt.Errorf("gh authentication: %w", err)
	}
	lines = append(lines, "GitHub: authenticated")
	_ = out
	lines = append(lines, coordinationDoctor(cfg)...)
	// Free hybrid-inference diagnostics (issue #115): no paid requests, no
	// secrets — the cloud capability probes stay zero-token catalog checks.
	lines = append(lines, hybridDoctor(cfg)...)
	// Effective context profiles (issue #137): offline diagnostics of the
	// resolved budgets per role; a one-line notice when the feature is off.
	lines = append(lines, ContextProfilesDiagnostics(cfg)...)
	lines = append(lines, CompactionPolicyDiagnostics(cfg)...)
	lines = append(lines, PrefixCacheDiagnostics(cfg)...)
	if cfg.RepoIndex.Enabled {
		lines = append(lines, fmt.Sprintf("repo-index: enabled (schema v%d, max-files %d, skip-dirs %v)",
			cfg.RepoIndex.Version, cfg.RepoIndex.MaxFiles, cfg.RepoIndex.SkipDirs))
	} else {
		lines = append(lines, "repo-index: disabled (default: unbounded search surface)")
	}
	lines = append(lines, KnowledgeCacheDiagnostics(cfg)...)
	lines = append(lines, DeterministicCallsDiagnostics(cfg)...)
	lines = append(lines, DeliveryBenchDiagnostics(cfg)...)
	managed, err := ManagedDoctor(ctx, cfg)
	if err != nil {
		return "", err
	}
	lines = append(lines, strings.Split(managed, "\n")...)
	// Web provider diagnostics (issue #62): an OPTIONAL section — rendered
	// only when web_research.enabled (ManagedDoctor above already reports
	// "web research: disabled" for the default-off feature). Unavailable
	// components are a hard doctor failure like remote endpoints (the
	// single configured backend being unreachable makes every research
	// stage fail); degraded components print bounded WARNING lines with
	// actionable remediation. doctor --brief (DoctorBrief) never runs this.
	webReport, err := WebDoctor(ctx, cfg)
	if err != nil {
		return "", err
	}
	if webReport.Enabled {
		for _, c := range webReport.Checks {
			if c.Status == WebDoctorUnavailable {
				return "", fmt.Errorf("web %s: unavailable: %s (fix: %s)", c.Component, c.Detail, c.Remediation)
			}
		}
		lines = append(lines, webDoctorLines(webReport)...)
	}
	return strings.Join(lines, "\n"), nil
}

// DoctorBrief is the PATH-only diagnosis (issue #9, AC-1): it reports the
// platform ("<os>/<arch>") and the presence of git/gh/pi on PATH without
// probing gh auth, manager sync, Pi model inventory, or remote endpoints, and
// without a configured model. It performs no network calls and never requires
// credentials, so a `linux/arm64` build starts and self-diagnoses on a bare
// host. A missing tool is reported as a line, not an error: brief doctor is a
// launch smoke, and the full `doctor` remains the authoritative gate.
func DoctorBrief(ctx context.Context, cfg Config) string {
	var lines []string
	lines = append(lines, "platform: "+platformLabel())
	for _, tool := range []string{"git", "gh", "pi"} {
		if path, err := exec.LookPath(tool); err == nil {
			lines = append(lines, tool+": "+path)
		} else {
			lines = append(lines, tool+": not-found")
		}
	}
	return strings.Join(lines, "\n")
}

// coordinationDoctor renders the secret-free coordination diagnostics
// (issue #24, AC-1/AC-5): mode, store reachability (probe only — never
// creates the store, so a missing shared mount fails loudly instead of being
// materialized on local disk), instance identity and lease timing. It never
// prints a token: identities are host-derived metadata and lease keys are
// SHA-256 hashes.
func coordinationDoctor(cfg Config) []string {
	c := cfg.Coordination
	if !c.Enabled() {
		return []string{"coordination: standalone (no cross-instance coordination)"}
	}
	lines := []string{
		"coordination: distributed",
		"coordination store: " + c.Store.Path,
	}
	if err := probeCoordinationStore(c.Store.Path); err != nil {
		lines = append(lines, "WARNING: coordination store not usable: "+err.Error())
	} else {
		lines = append(lines, "coordination store: reachable (flock ok)")
	}
	lines = append(lines, fmt.Sprintf("coordination lease: ttl=%ds renew=%ds", c.LeaseTTLSeconds, c.RenewIntervalSeconds))
	if id, err := LoadIdentityReadOnly(c.IdentityFile); err == nil {
		lines = append(lines, "coordination instance: "+id.ID)
	} else {
		lines = append(lines, "coordination instance: not issued yet (created at first start)")
	}
	return lines
}

// ManagedDoctor validates the isolated Pi installation: it syncs the managed
// agent directory from config.yaml, then runs `pi --list-models` with the
// managed environment and verifies every role model resolves. It prints key
// *sources* only — never key values (AC-3).
func ManagedDoctor(parent context.Context, cfg Config) (string, error) {
	// Container state_dir resolution/guard (issue #150): the managed Pi
	// install lives under the effective state dir; validate before syncing.
	resolved, err := ResolveStateDir(cfg)
	if err != nil {
		return "", err
	}
	cfg.StateDir = resolved
	if err := SyncManagedPi(cfg); err != nil {
		return "", fmt.Errorf("managed Pi sync: %w", err)
	}
	agentDir, sessionDir := ManagedPiDirs(cfg)
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	lines := []string{
		"managed agent dir: " + agentDir,
		"managed session dir: " + sessionDir,
	}
	models, err := commandWithEnv(ctx, "", piChildEnv(cfg), "pi", "--list-models")
	if err != nil {
		return "", fmt.Errorf("Pi model inventory (managed dir): %w", err)
	}
	for _, role := range []string{"investigate", "plan", "verify", "implement", "review", "chat", "triage"} {
		id := cfg.Models[role].ID
		if id == "" && (role == "triage" || role == "verify") {
			id = cfg.Models["plan"].ID
		}
		if id == "" {
			continue
		}
		if !strings.Contains(models, id) {
			lines = append(lines, "WARNING: model "+id+" not found in pi --list-models under the managed agent dir (verify the exact ID; older Pi builds may ignore PI_CODING_AGENT_DIR).")
		} else {
			lines = append(lines, role+" model: "+id+" (registered)")
		}
	}
	creds, err := resolvePiCredentials(cfg)
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(creds))
	for key := range creds {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	// Key sources only: the key value itself must never be printed here.
	for _, key := range keys {
		lines = append(lines, "provider "+key+" key source: "+creds[key].Source)
	}
	// Web-search extension state (issue #7): SyncManagedPi above already
	// synced the managed install; report the pinned source, the verified
	// hash state and the key *source* only — never the key value (AC-3).
	ws := cfg.WebSearch
	if !ws.Enabled {
		lines = append(lines, "web search: disabled")
	} else {
		manifestPath, entryDir := webSearchPaths(cfg)
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			return "", fmt.Errorf("web search extension manifest missing (%s): re-run setup with the pinned source and sha256", manifestPath)
		}
		var m webSearchManifest
		if err := json.Unmarshal(data, &m); err != nil || m.Source != ws.Extension || m.SHA256 != ws.SHA256 {
			return "", fmt.Errorf("web search extension manifest is stale or unreadable: re-run setup with the pinned source and sha256")
		}
		h, err := hashDir(entryDir)
		if err != nil || h != ws.SHA256 {
			return "", fmt.Errorf("web search extension content no longer matches the configured sha256: re-run setup")
		}
		lines = append(lines, "web search: enabled (source: "+ws.Extension+")")
		lines = append(lines, "web search extension: verified (sha256 "+h[:12]+"...)")
		lines = append(lines, "web search key source: "+webSearchKeySource(cfg))
	}
	// Native web research state (issue #49): report the generated entry,
	// the verified hash state and the key *source* only — never the key
	// value. SyncManagedPi above already synced the managed install.
	wr := cfg.WebResearch
	if !wr.Enabled {
		lines = append(lines, "web research: disabled")
	} else {
		wrManifest, wrEntry := webResearchPaths(cfg)
		data, err := os.ReadFile(wrManifest)
		if err != nil {
			return "", fmt.Errorf("web research manifest missing (%s): re-run setup", wrManifest)
		}
		var wm webResearchManifest
		expected := webResearchEntryHash()
		if err := json.Unmarshal(data, &wm); err != nil || wm.Source != webResearchBuiltinSource || wm.SHA256 != expected {
			return "", fmt.Errorf("web research manifest is stale or unreadable: re-run setup")
		}
		wh, err := hashDir(wrEntry)
		if err != nil || wh != expected {
			return "", fmt.Errorf("web research entry content no longer matches the pinned hash: re-run setup")
		}
		lines = append(lines, "web research: enabled (roles: "+strings.Join(wr.AllowedRoles, ", ")+")")
		lines = append(lines, "web research entry: verified (sha256 "+wh[:12]+"...)")
		lines = append(lines, "web research backend: "+wr.Search.Backend+" ("+wr.Search.BackendURL+")")
		lines = append(lines, "web research key source: "+webResearchKeySource(cfg))
		// JSON API adapters (issue #66): identity, declared capabilities and
		// credential *sources* only — never key values.
		for _, ad := range wr.Adapters {
			lines = append(lines, "web research adapter: "+ad.Name+" ("+strings.Join(ad.Capabilities, ", ")+") "+ad.BaseURL)
			lines = append(lines, "web research adapter "+ad.Name+" key source: "+webResearchAdapterKeySource(ad))
		}
	}
	// Live remote endpoint/model check (issue #5): unreachable or
	// auth-failed remote endpoints are a hard doctor failure so the operator
	// gets a fix before a stage burns an attempt; a model missing from an
	// otherwise-reachable catalog is only a WARNING.
	for _, res := range CheckRemoteEndpoints(ctx, nil, cfg) {
		roles := strings.Join(res.Roles, "/")
		switch res.Status {
		case StatusOK:
			lines = append(lines, roles+" endpoint: "+res.Message)
		case StatusModelNotFound:
			lines = append(lines, "WARNING: "+roles+" endpoint: "+res.Message)
		default: // StatusUnreachable, StatusAuthFailed
			return "", fmt.Errorf("%s endpoint: %s", roles, res.Message)
		}
	}
	// Cloud provider checks (issue #107): catalog cloud providers referenced
	// by authorized routes are probed with typed, actionable errors. Every
	// class but a model-catalog miss is a hard doctor failure (fail closed,
	// same severity as unreachable remote endpoints); a routed model missing
	// from an otherwise healthy catalog degrades to a WARNING.
	for _, res := range CheckCloudProviders(ctx, nil, cfg) {
		roles := strings.Join(res.Roles, "/")
		if res.Err == nil {
			lines = append(lines, "cloud provider "+res.Provider+" endpoint: reachable ("+roles+")")
			continue
		}
		if res.Err.Kind == CloudErrModel {
			lines = append(lines, "WARNING: cloud provider "+res.Provider+" ("+roles+"): "+res.Err.Error())
			continue
		}
		return "", fmt.Errorf("cloud provider %s (%s): %s", res.Provider, roles, res.Err.Error())
	}
	return strings.Join(lines, "\n"), nil
}

// hybridDoctor renders the FREE hybrid-inference diagnostics (issue #115):
// ledger usability and current position, budget caps, cloud gate state,
// tariff validity, failback/candidate policy, health policy and the
// concurrency ceiling. It NEVER makes paid generation requests — the cloud
// capability probes in ManagedDoctor are zero-token catalog checks only —
// and it never prints secrets: key *sources* only, cap numbers, identities.
func hybridDoctor(cfg Config) []string {
	if len(cfg.Inference.Providers) == 0 {
		return []string{"inference: legacy single-backend mode (no hybrid catalog)"}
	}
	lines := []string{"inference: hybrid catalog (" + strconv.Itoa(len(cfg.Inference.Providers)) + " providers)"}
	cloud := cfg.Inference.Cloud
	if !cloud.Enabled {
		lines = append(lines, "cloud gate: disabled (local-only by default; paid requests stay refused)")
	} else {
		lines = append(lines, fmt.Sprintf("cloud gate: enabled (monthly cap %.2f USD, daily cap %.2f USD)",
			cloud.Budget.MonthlyUSD, cloud.Budget.DailyUSD))
	}
	// Tariffs: validate the configured pricing table (free, offline).
	provByName := map[string]InferenceProvider{}
	for _, prov := range cfg.Inference.Providers {
		provByName[prov.Name] = prov
	}
	if err := validateTariffs(cfg, provByName); err != nil {
		lines = append(lines, "WARNING: tariffs: "+err.Error())
	} else {
		lines = append(lines, fmt.Sprintf("tariffs: %d provider(s) priced (versioned)", len(cfg.Inference.Tariffs)))
	}
	// Ledger: free open + read-only position check under the lock; a
	// permission problem is a WARNING here (admission fails closed anyway)
	// but a hard signal for the operator on a fresh Pi deployment.
	if cfg.StateDir != "" {
		l, err := OpenCostLedger(cfg)
		if err != nil {
			lines = append(lines, "WARNING: cost ledger: "+err.Error()+" (paid requests blocked; local inference unaffected)")
		} else {
			loc, _ := cfg.Inference.Ledger.ledgerLocation()
			snap := l.TotalsSnapshot("", loc)
			if snap.Err != nil {
				lines = append(lines, "WARNING: cost ledger unreadable: "+errText(snap.Err)+" (paid requests blocked)")
			} else {
				lines = append(lines, fmt.Sprintf("cost ledger: usable (timezone %q), %d outstanding reservation(s) [settled total %s]",
					ledgerTZLabel(cfg), snap.Reservations, FormatUSD(totalMicro(snap)*1000)))
			}
		}
	}
	// Per-provider positions: cap + committed (numbers only, no secrets).
	for _, p := range cfg.Inference.Providers {
		kind := p.Kind
		extra := ""
		if p.Kind == "cloud" {
			if p.Budget.MaxUSDPerMonth > 0 {
				extra = fmt.Sprintf(", cap %.2f USD/month", p.Budget.MaxUSDPerMonth)
			} else {
				extra = ", NO cap (cloud admissions would be refused by the budget gate)"
			}
		}
		lines = append(lines, fmt.Sprintf("provider %s: %s%s", p.Name, kind, extra))
	}
	// Failback / candidate policy summary (free, static).
	candidates := 0
	for _, m := range cfg.Models {
		if len(m.Candidates) > 0 {
			candidates++
		}
	}
	lines = append(lines, fmt.Sprintf("routing: %d role(s) with ordered candidates (local-first failback)", candidates))
	// Health policy: circuit breakers are configured per provider.
	policy := 0
	for _, p := range cfg.Inference.Providers {
		if p.Health.MaxFailures > 0 || p.Health.SaturationFailoverSeconds > 0 {
			policy++
		}
	}
	lines = append(lines, fmt.Sprintf("health: %d provider(s) with explicit circuit/failback policy", policy))
	// Concurrency policy (issue #20): the ceiling that composes with the
	// per-backend session caps.
	w := cfg.Workers
	if w.MaxInference > 0 || w.MaxParallel > 0 || w.MaxLocalJobs > 0 {
		lines = append(lines, fmt.Sprintf("concurrency: max_parallel=%d max_inference=%d max_local_jobs=%d (0=unlimited)",
			w.MaxParallel, w.MaxInference, w.MaxLocalJobs))
	} else {
		lines = append(lines, "concurrency: unlimited (defaults)")
	}
	lines = append(lines, "cloud probes: zero-token capability checks only; doctor NEVER issues paid generation requests")
	return lines
}

func errText(err error) string { return err.Error() }

func totalMicro(snap LedgerTotalsSnapshot) int64 {
	total := int64(0)
	for _, m := range snap.PeriodTotals {
		for _, v := range m {
			total += v
		}
	}
	return total
}

func ledgerTZLabel(cfg Config) string {
	if cfg.Inference.Ledger.Timezone == "" {
		return "UTC (default)"
	}
	return cfg.Inference.Ledger.Timezone
}
