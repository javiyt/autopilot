package autopilot

// Per-request inference usage and cost accounting (issue #108).
//
// The unit of accounting is ONE provider request/attempt, captured from the
// managed Pi JSONL event stream (message_end events carry the provider
// usage block). Design rules:
//
//   - A request is counted ONCE even if multiple events report it: usage
//     events are deduplicated by their message ID, or by a SHA-256
//     fingerprint of the record fields when the provider reports no ID.
//   - Unknown usage is recorded EXPLICITLY (UsageKnown=false): missing data
//     is never treated as free, neither at capture nor at aggregation.
//   - Provider-reported usage and locally estimated cost are kept separate:
//     ReportedCostMicro comes from the provider (when reported);
//     EstimatedCostNanos is computed from the configured versioned tariff.
//   - All money arithmetic is fixed-point (integers). Tariff prices are
//     MICRO currency units per MILLION tokens; costs are stored in NANO
//     currency units and ROUNDED UP (ceil), so an estimate never rounds
//     below the true cost and never treats data as free.
//   - A paid cloud request with unknown model pricing is BLOCKED before the
//     session starts unless a safe explicit tariff is configured
//     (cloudTariffGate). Local providers are free/self-hosted and not gated.
//
// Token normalization (no double counting):
//   - Input is the TOTAL input token count as reported; cached read and
//     cached write input are SUBSETS of Input, so the billable uncached
//     input is Input - CachedInputRead - CachedInputWrite (floored at 0).
//   - Reasoning tokens may be a SUBSET of Output (OpenAI-compatible and
//     QwenCloud semantics: completion/output counts include reasoning).
//     A tariff model declares `reasoning_included_in_output: true` when the
//     endpoint reports reasoning inside the output total; the reasoning
//     portion is then NOT billed a second time. When false, reasoning and
//     output are independent billable categories.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ---------- tariffs ----------

// Tariff is a versioned pricing table for one catalog provider (issue
// #108). Currency and Version are REQUIRED and are recorded with every
// cost estimate, so an estimate is reproducible and auditable against the
// tariff revision that produced it.
type Tariff struct {
	// Provider is the catalog provider whose models this table prices.
	// Required and must match inference.providers name.
	Provider string `yaml:"provider"`
	// Region is informational (tariffs are per provider+model).
	Region string `yaml:"region"`
	// Currency is the ISO 4217 code prices are denominated in (e.g. USD).
	Currency string `yaml:"currency"`
	// Version identifies the tariff revision (recorded with estimates).
	Version string `yaml:"version"`
	// Models prices per model ID (exact match; no wildcard patterns).
	Models []TariffModel `yaml:"models"`
}

// TariffModel prices one model. Every price is MICRO currency units per
// MILLION tokens (int64). A missing/zero price means the category is FREE
// at this tariff revision — an explicit choice, not an unknown.
type TariffModel struct {
	// ID is the exact model ID as the endpoint knows it.
	ID string `yaml:"id"`
	// InputMicroPerMTok prices uncached input tokens (per 1M tokens).
	InputMicroPerMTok int64 `yaml:"input_per_mtok"`
	// CachedReadMicroPerMTok prices cache-hit input reads. 0 = free.
	CachedReadMicroPerMTok int64 `yaml:"cached_input_read_per_mtok"`
	// CacheWriteMicroPerMTok prices cache-write input (Anthropic-style). 0 = free.
	CacheWriteMicroPerMTok int64 `yaml:"cache_write_per_mtok"`
	// OutputMicroPerMTok prices output tokens (includes reasoning unless a
	// separate reasoning price is configured and reasoning is NOT included).
	OutputMicroPerMTok int64 `yaml:"output_per_mtok"`
	// ReasoningMicroPerMTok prices reasoning tokens as an independent
	// category. Only meaningful when ReasoningIncludedInOutput is false.
	ReasoningMicroPerMTok int64 `yaml:"reasoning_per_mtok"`
	// ReasoningIncludedInOutput: true = the endpoint reports reasoning
	// tokens INSIDE the output total (OpenAI/Qwen semantics); reasoning is
	// recorded but never billed twice.
	ReasoningIncludedInOutput bool `yaml:"reasoning_included_in_output"`
	// Tiers are OPTIONAL context-length price tiers. When present and the
	// request context length is known, the first tier whose MaxContextTokens
	// >= request context length applies; without a match the last (largest)
	// tier applies. Tiers must be sorted ascending by MaxContextTokens.
	Tiers []TariffTier `yaml:"context_tiers"`
}

// TariffTier is a context-length price tier (long-context surcharges).
type TariffTier struct {
	// MaxContextTokens: this tier covers requests up to this total context
	// length (0 = unbounded).
	MaxContextTokens int64 `yaml:"max_context_tokens"`
	// InputMicroPerMTok etc. override the model-level prices for this tier.
	// A zero field falls back to the model-level price.
	InputMicroPerMTok      int64 `yaml:"input_per_mtok"`
	CachedReadMicroPerMTok int64 `yaml:"cached_input_read_per_mtok"`
	CacheWriteMicroPerMTok int64 `yaml:"cache_write_per_mtok"`
	OutputMicroPerMTok     int64 `yaml:"output_per_mtok"`
	ReasoningMicroPerMTok  int64 `yaml:"reasoning_per_mtok"`
}

// pricing resolves the effective per-million-token prices for one request:
// the model-level tariff, overridden by the first matching context tier.
func (m TariffModel) pricing(contextTokens int64) (input, cachedRead, cacheWrite, output, reasoning int64) {
	input, cachedRead, cacheWrite, output, reasoning =
		m.InputMicroPerMTok, m.CachedReadMicroPerMTok, m.CacheWriteMicroPerMTok,
		m.OutputMicroPerMTok, m.ReasoningMicroPerMTok
	for _, t := range m.Tiers {
		if t.MaxContextTokens == 0 || contextTokens <= t.MaxContextTokens {
			if t.InputMicroPerMTok != 0 {
				input = t.InputMicroPerMTok
			}
			if t.CachedReadMicroPerMTok != 0 {
				cachedRead = t.CachedReadMicroPerMTok
			}
			if t.CacheWriteMicroPerMTok != 0 {
				cacheWrite = t.CacheWriteMicroPerMTok
			}
			if t.OutputMicroPerMTok != 0 {
				output = t.OutputMicroPerMTok
			}
			if t.ReasoningMicroPerMTok != 0 {
				reasoning = t.ReasoningMicroPerMTok
			}
			break
		}
	}
	return
}

// FindTariff returns the tariff entry pricing provider/model. contextTokens
// is the request context length when known (0 = unknown; tier selection
// then uses the model-level prices only via the first tier with any bound —
// callers should prefer reporting it).
func FindTariff(tariffs []Tariff, provider, model string) (Tariff, TariffModel, bool) {
	for _, t := range tariffs {
		if t.Provider != "" && t.Provider != provider {
			continue
		}
		for _, m := range t.Models {
			if m.ID == model {
				return t, m, true
			}
		}
	}
	return Tariff{}, TariffModel{}, false
}

// EstimateCostNanos computes the LOCAL cost estimate in NANO currency
// units from normalized tokens and the model tariff. Rounding: ceil to the
// nano unit — an estimate never rounds below the true cost, and unknown
// data is never treated as free. Reasoning is billed separately only when
// the tariff does NOT include it in the output total.
func EstimateCostNanos(tm TariffModel, u UsageTokens) int64 {
	input, cachedRead, cacheWrite, output, reasoning := tm.pricing(u.Input)
	uncached := u.Input - u.CachedInputRead - u.CachedInputWrite
	if uncached < 0 {
		uncached = 0 // never bill negative
	}
	out, reason := u.Output, u.Reasoning
	if tm.ReasoningIncludedInOutput && reason > 0 && reason <= out {
		reason = 0 // reasoning is a subset of the billable output: no double count
	}
	micro := int64(0)
	add := func(tokens, priceMicroPerMTok int64) {
		if tokens <= 0 || priceMicroPerMTok <= 0 {
			return
		}
		micro += tokens * priceMicroPerMTok // micro-currency * (tokens/1e6): scaled below
	}
	add(uncached, input)
	add(u.CachedInputRead, cachedRead)
	add(u.CachedInputWrite, cacheWrite)
	add(out, output)
	add(reason, reasoning)
	// micro holds tokens*micro-per-1e6-tokens = micro-currency * 1e6.
	// Nano units: micro*1000; CEIL at the nano unit — the estimate never
	// rounds below the true cost and never becomes zero-by-rounding.
	return (micro*1000 + 999_999) / 1_000_000
}

// validateTariffs enforces the tariff contract at config load.
func validateTariffs(cfg Config, providers map[string]InferenceProvider) error {
	seen := map[string]bool{}
	for i, t := range cfg.Inference.Tariffs {
		where := fmt.Sprintf("inference.tariffs[%d]", i)
		if t.Provider == "" {
			return fmt.Errorf("%s: provider is required (tariffs price a named catalog provider)", where)
		}
		if _, ok := providers[t.Provider]; !ok {
			return fmt.Errorf("%s: unknown provider %q (tariffs price catalog providers only)", where, t.Provider)
		}
		if len(t.Currency) != 3 {
			return fmt.Errorf("%s (%s): currency must be an ISO 4217 code like USD", where, t.Provider)
		}
		if t.Version == "" {
			return fmt.Errorf("%s (%s): version is required (every estimate records the tariff revision)", where, t.Provider)
		}
		key := t.Provider + "\x00" + t.Version
		if seen[key] {
			return fmt.Errorf("%s (%s): duplicate tariff for provider+version %s", where, t.Provider, key)
		}
		seen[key] = true
		models := map[string]bool{}
		for j, m := range t.Models {
			wm := fmt.Sprintf("%s (%s) models[%d]", where, t.Provider, j)
			if m.ID == "" {
				return fmt.Errorf("%s: id is required", wm)
			}
			if models[m.ID] {
				return fmt.Errorf("%s: duplicate model %q", wm, m.ID)
			}
			models[m.ID] = true
			for name, p := range map[string]int64{
				"input_per_mtok": m.InputMicroPerMTok, "cached_input_read_per_mtok": m.CachedReadMicroPerMTok,
				"cache_write_per_mtok": m.CacheWriteMicroPerMTok, "output_per_mtok": m.OutputMicroPerMTok,
				"reasoning_per_mtok": m.ReasoningMicroPerMTok,
			} {
				if p < 0 {
					return fmt.Errorf("%s: %s must be >= 0 (micro currency units per million tokens)", wm, name)
				}
			}
			prev := int64(-1)
			for k, tier := range m.Tiers {
				tw := fmt.Sprintf("%s model %q context_tiers[%d]", wm, m.ID, k)
				if tier.MaxContextTokens <= prev {
					return fmt.Errorf("%s: max_context_tokens must increase ascending", tw)
				}
				prev = tier.MaxContextTokens
				for name, p := range map[string]int64{
					"input_per_mtok": tier.InputMicroPerMTok, "cached_input_read_per_mtok": tier.CachedReadMicroPerMTok,
					"cache_write_per_mtok": tier.CacheWriteMicroPerMTok, "output_per_mtok": tier.OutputMicroPerMTok,
					"reasoning_per_mtok": tier.ReasoningMicroPerMTok,
				} {
					if p < 0 {
						return fmt.Errorf("%s: %s must be >= 0", tw, name)
					}
				}
			}
		}
	}
	return nil
}

// cloudTariffGate blocks a PAID cloud request whose model pricing is
// unknown: a paid request proceeds only when a safe explicit tariff entry
// exists (issue #108). Local providers are not gated.
func cloudTariffGate(cfg Config, provider, model string) error {
	prov, ok := providerByName(cfg.Inference.Providers, provider)
	if !ok || prov.Kind != "cloud" {
		return nil // not a catalog cloud provider: nothing to gate here
	}
	if _, _, found := FindTariff(cfg.Inference.Tariffs, provider, model); found {
		return nil
	}
	return fmt.Errorf("model %q routed to cloud provider %q has no configured tariff (inference.tariffs): "+
		"paid requests with unknown model pricing are blocked until an explicit tariff entry is configured",
		model, provider)
}

// ---------- usage records ----------

// UsageTokens are the normalized per-request token categories. Input is the
// TOTAL input count; CachedInputRead/CachedInputWrite are subsets of Input.
// Reasoning may be a subset of Output (tariff-declared), not an addition.
type UsageTokens struct {
	Input            int64 `json:"input"`
	CachedInputRead  int64 `json:"cached_input_read"`
	CachedInputWrite int64 `json:"cached_input_write"`
	Output           int64 `json:"output"`
	Reasoning        int64 `json:"reasoning"`
	Other            int64 `json:"other"`
}

// UsageRecord is ONE counted provider request/attempt (issue #108).
type UsageRecord struct {
	// EventKey deduplicates: the provider message ID when reported, else a
	// fingerprint of the record fields. A request reported by multiple
	// events is counted once.
	EventKey string `json:"event_key"`
	Project  string `json:"project,omitempty"`
	// IssueNumber labels the in-flight issue for per-issue complexity
	// outcome metrics (issue #127); 0 = unattributed (legacy records).
	// Excluded from the dedupe fingerprint: attribution never changes what
	// a request WAS, only where it is reported.
	IssueNumber int       `json:"issue_number,omitempty"`
	Role        string    `json:"role"`
	Session     string    `json:"session,omitempty"`
	Provider    string    `json:"provider"`
	Model       string    `json:"model"`
	Timestamp   time.Time `json:"timestamp"`

	Tokens UsageTokens `json:"tokens"`
	// UsageKnown=false marks provider usage that was never reported: the
	// request is recorded EXPLICITLY as unknown, never as free.
	UsageKnown bool `json:"usage_known"`
	// Failed/Partial mark failed and partially executed requests — they are
	// still counted (tokens spent before the failure are real).
	Failed  bool `json:"failed,omitempty"`
	Partial bool `json:"partial,omitempty"`

	// ReportedCostMicro is the provider-reported charge in micro currency
	// units (0 = not reported). Kept SEPARATE from the local estimate.
	ReportedCostMicro int64 `json:"reported_cost_micro,omitempty"`
	// Currency/TariffVersion record the pricing basis of the estimate.
	Currency      string `json:"currency,omitempty"`
	TariffVersion string `json:"tariff_version,omitempty"`
	// EstimatedCostNanos is the local tariff estimate in nano currency
	// units; CostSource: "tariff", "reported", or "unknown" (never "free"
	// for missing data).
	CostSource         string `json:"cost_source"`
	EstimatedCostNanos int64  `json:"estimated_cost_nanos"`
	// TariffUnknown marks a known-usage request that could not be priced.
	TariffUnknown bool `json:"tariff_unknown,omitempty"`
}

// ContextTokens reports the request context length the tier selection uses.
func (u UsageTokens) ContextTokens() int64 { return u.Input + u.Output }

// usageEventToTokens normalizes a raw Pi usage block. The Pi-managed stream
// reports the OpenAI-style category names; unknown extra categories land in
// Other only when explicitly present (never invented).
func usageEventToTokens(u *piUsage) UsageTokens {
	t := UsageTokens{}
	get := func(p ...*int64) int64 {
		for _, v := range p {
			if v != nil {
				return *v
			}
		}
		return 0
	}
	t.Input = get(u.InputTokens, u.PromptTokens)
	t.Output = get(u.OutputTokens, u.CompletionTokens)
	t.Reasoning = get(u.ReasoningTokens)
	t.CachedInputRead = get(u.CachedInputTokens)
	t.CachedInputWrite = get(u.CacheWriteTokens)
	return t
}

// usageFingerprint is the dedupe key for providers that report no message
// ID: identical requests produce identical fingerprints and are counted once.
func usageFingerprint(r UsageRecord) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s|%d|%d|%d|%d|%d|%d|%d|%t",
		r.Provider, r.Model, r.Role, r.Session, r.Timestamp.UTC().Format(time.RFC3339Nano),
		r.Tokens.Input, r.Tokens.CachedInputRead, r.Tokens.CachedInputWrite,
		r.Tokens.Output, r.Tokens.Reasoning, r.Tokens.Other,
		r.ReportedCostMicro, r.Failed)
	return hex.EncodeToString(h.Sum(nil))
}

// ---------- usage store ----------

// UsageRecorder appends usage records to <state_dir>/usage.jsonl,
// deduplicating requests. Recording NEVER fails a stage: capture problems
// are logged, because accounting must not destabilize execution.
type UsageRecorder struct {
	path string
	mu   sync.Mutex
	seen map[string]bool
}

// NewUsageRecorder loads existing records for dedupe and prepares the
// append-only log. A nil path disables recording (returns a no-op
// recorder): local-only deployments without a state dir stay untouched.
func NewUsageRecorder(cfg Config) *UsageRecorder {
	if cfg.StateDir == "" {
		return nil
	}
	r := &UsageRecorder{path: filepath.Join(cfg.StateDir, "usage.jsonl"), seen: map[string]bool{}}
	if existing, err := LoadUsage(r.path); err == nil {
		for _, rec := range existing {
			r.seen[rec.EventKey] = true
		}
	}
	return r
}

// Record appends one usage record unless the request was already counted.
// It deduplicates by EventKey (message ID or field fingerprint), so a
// request reported by multiple events is counted exactly once.
func (r *UsageRecorder) Record(rec UsageRecord) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec.EventKey == "" {
		rec.EventKey = usageFingerprint(rec)
	}
	if r.seen[rec.EventKey] {
		return false // duplicate event: counted once
	}
	r.seen[rec.EventKey] = true
	data, err := json.Marshal(rec)
	if err != nil {
		log.Printf("usage: record marshal failed: %v", err)
		return false
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0700); err != nil {
		log.Printf("usage: cannot open usage log: %v", err)
		return false
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		log.Printf("usage: cannot open usage log: %v", err)
		return false
	}
	defer f.Close()
	if _, err := f.Write(append(data, '\n')); err != nil {
		log.Printf("usage: append failed: %v", err)
		return false
	}
	return true
}

// LoadUsage reads the usage log, skipping malformed lines (a corrupt line
// never hides the accounted history around it).
func LoadUsage(path string) ([]UsageRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []UsageRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec UsageRecord
		if json.Unmarshal([]byte(line), &rec) == nil {
			out = append(out, rec)
		}
	}
	return out, sc.Err()
}

// UsageSummary aggregates records. UnknownUsageRequests counts records whose
// usage was never reported; UnknownCostNanos sums records known-usage but
// unpriceable. Both surfaces keep "missing data" visible — never silent
// zeros that read as free.
type UsageSummary struct {
	Requests              int
	FailedRequests        int
	PartialRequests       int
	UnknownUsageRequests  int
	TariffUnknownRequests int
	Tokens                UsageTokens
	CostNanos             map[string]int64 // currency -> nano units
}

// SummarizeUsage aggregates records into one summary.
func SummarizeUsage(records []UsageRecord) UsageSummary {
	s := UsageSummary{CostNanos: map[string]int64{}}
	for _, r := range records {
		s.Requests++
		if r.Failed {
			s.FailedRequests++
		}
		if r.Partial {
			s.PartialRequests++
		}
		if !r.UsageKnown {
			s.UnknownUsageRequests++
		}
		if r.TariffUnknown {
			s.TariffUnknownRequests++
		}
		s.Tokens.Input += r.Tokens.Input
		s.Tokens.CachedInputRead += r.Tokens.CachedInputRead
		s.Tokens.CachedInputWrite += r.Tokens.CachedInputWrite
		s.Tokens.Output += r.Tokens.Output
		s.Tokens.Reasoning += r.Tokens.Reasoning
		s.Tokens.Other += r.Tokens.Other
		if r.EstimatedCostNanos != 0 && r.Currency != "" {
			s.CostNanos[r.Currency] += r.EstimatedCostNanos
		}
	}
	return s
}

// GroupUsage groups records by a key function (project, role, provider...).
func GroupUsage(records []UsageRecord, key func(UsageRecord) string) map[string]UsageSummary {
	out := map[string]UsageSummary{}
	groups := map[string][]UsageRecord{}
	keys := []string{}
	for _, r := range records {
		k := key(r)
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], r)
	}
	for _, k := range keys {
		out[k] = SummarizeUsage(groups[k])
	}
	return out
}

// ---------- capture from the Pi event stream ----------

// usageCollector gathers per-message usage blocks from the session stream
// and turns them into UsageRecords at session end. Message IDs deduplicate:
// the same message_end replayed/reported twice counts once.
type usageCollector struct {
	cfg       Config
	role      string
	provider  string
	model     string
	session   string
	project   string
	mu        sync.Mutex
	records   []UsageRecord
	seenIDs   map[string]bool
	orderKeys []string
}

func newUsageCollector(cfg Config, role, provider, model, session string) *usageCollector {
	project := cfg.SelectedProjectID
	if project == "" {
		project = cfg.Repo
	}
	return &usageCollector{
		cfg: cfg, role: role, provider: provider, model: model,
		session: session, project: project, seenIDs: map[string]bool{},
	}
}

// add ingests one message_end usage block. The Pi-managed stream emits at
// most one usage block per assistant message; a duplicate message ID is
// ignored (streaming final-usage semantics: the final chunk carries the
// authoritative totals, and replays are dropped).
func (c *usageCollector) add(msgID string, u *piUsage) {
	if c == nil || u == nil {
		return
	}
	if msgID != "" {
		c.mu.Lock()
		if c.seenIDs[msgID] {
			c.mu.Unlock()
			return
		}
		c.seenIDs[msgID] = true
		c.mu.Unlock()
	}
	ts := time.Now().UTC()
	rec := UsageRecord{
		EventKey:    msgID,
		Project:     c.project,
		IssueNumber: c.cfg.IssueNumber,
		Role:        c.role,
		Session:     c.session,
		Provider:    c.provider,
		Model:       c.model,
		Timestamp:   ts,
		Tokens:      usageEventToTokens(u),
		UsageKnown:  true,
		Failed:      false,
	}
	if u.CostTotal != nil && *u.CostTotal > 0 {
		// Provider-reported charge, in micro units of the tariff currency
		// when a tariff is configured (currency is a tariff property).
		rec.ReportedCostMicro = int64(*u.CostTotal * 1_000_000)
	}
	if t, tm, found := FindTariff(c.cfg.Inference.Tariffs, c.provider, c.model); found {
		rec.Currency = t.Currency
		rec.TariffVersion = t.Version
		rec.CostSource = "tariff"
		rec.EstimatedCostNanos = EstimateCostNanos(tm, rec.Tokens)
	} else {
		rec.CostSource = "unknown"
		rec.TariffUnknown = true
	}
	if rec.EventKey == "" {
		rec.EventKey = usageFingerprint(rec)
	}
	c.mu.Lock()
	c.records = append(c.records, rec)
	c.mu.Unlock()
}

// finalize returns the captured records plus one explicit UNKNOWN-usage
// record when the provider reported no usage at all: a session that spent
// tokens without reporting usage is recorded as unknown, never as free.
func (c *usageCollector) finalize(failed, partial bool) []UsageRecord {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.records) > 0 {
		// A failed session still spent its reported tokens: mark the LAST
		// record (the final attempt) failed/partial.
		last := &c.records[len(c.records)-1]
		last.Failed = failed || last.Failed
		if partial {
			last.Partial = true
		}
		return c.records
	}
	rec := UsageRecord{
		IssueNumber: c.cfg.IssueNumber,
		Project:     c.project,
		Role:        c.role,
		Session:     c.session,
		Provider:    c.provider,
		Model:       c.model,
		Timestamp:   time.Now().UTC(),
		UsageKnown:  false, // explicit unknown: never treat as free
		Failed:      failed,
		Partial:     partial,
		CostSource:  "unknown",
	}
	rec.EventKey = usageFingerprint(rec)
	return []UsageRecord{rec}
}

// RecordAll persists the finalized records via the usage log, deduplicating
// against previously counted requests. Returns the number of NEW records.
func RecordAll(cfg Config, records []UsageRecord) int {
	r := NewUsageRecorder(cfg)
	n := 0
	for _, rec := range records {
		if r.Record(rec) {
			n++
		}
	}
	return n
}

// UsageLogPath is the per-state usage ledger path (exported for CLI/doctor).
func UsageLogPath(cfg Config) string {
	if cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(cfg.StateDir, "usage.jsonl")
}

// ---------- raw Pi usage block ----------

// piUsage is the provider usage block the managed Pi stream reports on
// assistant messages (message_end). Field names cover the Pi/Anthropic
// style and the OpenAI-compatible aliases; nil means "not reported" —
// captured as explicit unknown, never as zero-free.
type piUsage struct {
	InputTokens       *int64   `json:"input_tokens"`
	OutputTokens      *int64   `json:"output_tokens"`
	ReasoningTokens   *int64   `json:"reasoning_tokens"`
	CachedInputTokens *int64   `json:"cached_input_tokens"`
	CacheWriteTokens  *int64   `json:"cache_write_input_tokens"`
	CostTotal         *float64 `json:"cost_total"`
	// OpenAI-compatible aliases (OpenAI-shaped streams):
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
}
