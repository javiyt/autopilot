// attribution.go — prompt-composition and token attribution by source
// (issue #136). Opt-in via `token_attribution: true`; default OFF preserves
// existing behavior byte-for-byte.
//
// What is measured, and WHERE the verified boundary is:
//
//   - The stage prompt autopilot itself serializes (bytes measured here, in
//     RunPi before the session starts).
//   - Tool output bytes and read counts observed at the trusted process
//     boundary of the managed Pi stream (tool_execution_end events — the
//     same events that already feed loop detection). Content is COUNTED,
//     never stored.
//   - Assistant conversation bytes accumulated across the session.
//   - Provider-reported per-request input/cached/output usage (reused from
//     the #108 pipeline — no parallel capture path).
//
// What is NOT visible at this boundary: Pi's internal system prompt, tool
// schema serialization and request assembly (--no-session, no gateway hook
// exists in the managed setup). Those bytes land in the explicit
// UNCLASSIFIED residual: reported input minus the classified estimate,
// recorded separately — never silently folded into an estimate.
//
// Estimation is character-based (BytesPerToken ratio, tokenizer label
// "char-estimate/v1") and ALWAYS reconciled against provider-reported
// totals: EstimateErrorTokens is the explicit error term. Unknown usage is
// recorded as unknown, never as zero. Telemetry stores sizes, counts,
// fingerprints and roles — never prompts, tool contents or credentials.
package autopilot

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// AttributionSource names one measured content source.
const (
	attrSourcePrompt       = "stage_prompt"
	attrSourceToolOutputs  = "tool_outputs"
	attrSourceConversation = "conversation"
	attrSourceUnclassified = "unclassified"
)

// attributionTokenizer labels the estimation method (model-aware
// tokenization is not available at this boundary; the label and ratio are
// recorded with every record so estimates are never mistaken for counts).
const attributionTokenizer = "char-estimate/v1"

// attributionBytesPerToken is the character-ratio estimate: ~4 characters
// per token for the Go/English corpus this project sends. It is a declared
// ESTIMATE, reconciled per request against reported usage.
const attributionBytesPerToken = 4.0

// AttributionRecord is ONE counted provider request with per-source
// attribution (issue #136). EventKey matches the UsageRecord it explains.
type AttributionRecord struct {
	EventKey    string    `json:"event_key"`
	Project     string    `json:"project,omitempty"`
	IssueNumber int       `json:"issue_number,omitempty"`
	Role        string    `json:"role"`
	Session     string    `json:"session,omitempty"`
	Provider    string    `json:"provider"`
	Model       string    `json:"model"`
	Timestamp   time.Time `json:"timestamp"`

	// Measured byte sizes of the serialized content sources (sizes only —
	// never content).
	PromptBytes       int64 `json:"prompt_bytes"`
	ToolOutputBytes   int64 `json:"tool_output_bytes"`
	ConversationBytes int64 `json:"conversation_bytes"`
	// ToolReads is the number of tool invocations observed so far.
	ToolReads int `json:"tool_reads"`

	// Reported provider usage for this request (reconciled against).
	ReportedInput  int64 `json:"reported_input"`
	ReportedCached int64 `json:"reported_cached_read"`
	ReportedOutput int64 `json:"reported_output"`
	UsageKnown     bool  `json:"usage_known"`

	// EstimatedInputTokens is the char-estimate of the request's input.
	EstimatedInputTokens int64 `json:"estimated_input_tokens"`
	// UnclassifiedInputTokens is the EXPLICIT residual: reported input
	// minus the classified estimate (negative is kept as-is — it means the
	// estimate over-shoots). Never silently clamped or folded.
	UnclassifiedInputTokens int64 `json:"unclassified_input_tokens"`
	// EstimateErrorTokens = |estimated - reported| for this request
	// (0 when usage is unknown).
	EstimateErrorTokens int64 `json:"estimate_error_tokens"`
	// UniqueContentTokens / RetransmittedInputTokens split the estimate:
	// unique content vs bytes re-sent on this request because the session
	// replays its whole context (--no-session: every request re-transmits).
	UniqueContentTokens int64 `json:"unique_content_tokens"`
	RetransmittedTokens int64 `json:"retransmitted_tokens"`

	BytesPerToken float64 `json:"bytes_per_token"`
	Tokenizer     string  `json:"tokenizer"`

	// Compactions/retries observed for the session so far (bounded facts,
	// no content).
	Compactions int `json:"compactions"`
	Retries     int `json:"retries"`

	Failed  bool `json:"failed,omitempty"`
	Partial bool `json:"partial,omitempty"`
}

// attributionCollector mirrors usageCollector: it captures per-message
// attribution snapshots on every exit path and finalizes with one explicit
// UNKNOWN record when the provider reported nothing.
type attributionCollector struct {
	cfg       Config
	role      string
	provider  string
	model     string
	session   string
	project   string
	prompt    int64 // serialized stage prompt bytes (constant per session)
	mu        sync.Mutex
	records   []AttributionRecord
	seenIDs   map[string]bool
	orderKeys []string

	toolBytes   int64 // cumulative tool output bytes
	toolReads   int
	convoBytes  int64 // cumulative assistant text bytes
	compactions int
	retries     int
	messages    int // assistant requests observed
}

func newAttributionCollector(cfg Config, role, provider, model, session string, promptBytes int64) *attributionCollector {
	project := cfg.SelectedProjectID
	if project == "" {
		project = cfg.Repo
	}
	return &attributionCollector{
		cfg: cfg, role: role, provider: provider, model: model,
		session: session, project: project, prompt: promptBytes,
		seenIDs: map[string]bool{},
	}
}

// addNote records a non-usage session fact (tool output bytes, compaction,
// retry). Sizes and counts only.
func (c *attributionCollector) addNote(kind string, n int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch kind {
	case "tool":
		c.toolBytes += int64(n)
		c.toolReads++
	case "conversation":
		c.convoBytes += int64(n)
	case "compaction":
		c.compactions++
	case "retry":
		c.retries++
	}
}

// add ingests one assistant message_end usage block with the session
// snapshot: the same dedupe semantics as usageCollector (message ID wins;
// duplicates dropped), so EventKeys line up with the usage ledger.
func (c *attributionCollector) add(msgID string, u *piUsage) {
	if c == nil || u == nil {
		return
	}
	c.mu.Lock()
	if msgID != "" {
		if c.seenIDs[msgID] {
			c.mu.Unlock()
			return
		}
		c.seenIDs[msgID] = true
	}
	c.messages++
	prompt, toolBytes, convoBytes := c.prompt, c.toolBytes, c.convoBytes
	reads, compactions, retries := c.toolReads, c.compactions, c.retries
	seq := c.messages
	c.mu.Unlock()

	t := usageEventToTokens(u)
	est := estimateTokens(prompt+toolBytes) + estimateTokens(convoBytes)
	// Unique content: prompt + tool outputs + conversation seen ONCE.
	// Retransmitted: the same content replayed by (seq-1) earlier requests'
	// context replay — an explicit estimate, reconciled by the error term.
	retx := int64(0)
	if seq > 1 {
		retx = estimateTokens((prompt + toolBytes) * int64(seq-1))
		if retx > est {
			retx = est
		}
	}
	rec := AttributionRecord{
		Project:           c.project,
		IssueNumber:       c.cfg.IssueNumber,
		Role:              c.role,
		Session:           c.session,
		Provider:          c.provider,
		Model:             c.model,
		Timestamp:         time.Now().UTC(),
		PromptBytes:       prompt,
		ToolOutputBytes:   toolBytes,
		ConversationBytes: convoBytes,
		ToolReads:         reads,
		ReportedInput:     t.Input, ReportedCached: t.CachedInputRead, ReportedOutput: t.Output,
		UsageKnown:              true,
		EstimatedInputTokens:    est,
		UnclassifiedInputTokens: t.Input - est,
		EstimateErrorTokens:     abs64(t.Input - est),
		UniqueContentTokens:     est - retx,
		RetransmittedTokens:     retx,
		BytesPerToken:           attributionBytesPerToken,
		Tokenizer:               attributionTokenizer,
		Compactions:             compactions,
		Retries:                 retries,
	}
	if msgID != "" {
		rec.EventKey = msgID
	} else {
		rec.EventKey = attributionFingerprint(rec)
	}
	c.mu.Lock()
	c.records = append(c.records, rec)
	c.mu.Unlock()
}

// finalize mirrors usageCollector.finalize: known records, or ONE explicit
// unknown record when the provider reported no usage at all (never zero).
func (c *attributionCollector) finalize(failed, partial bool) []AttributionRecord {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.records) > 0 {
		last := &c.records[len(c.records)-1]
		last.Failed = failed || last.Failed
		if partial {
			last.Partial = true
		}
		return c.records
	}
	rec := AttributionRecord{
		IssueNumber: c.cfg.IssueNumber,
		Project:     c.project,
		Role:        c.role,
		Session:     c.session,
		Provider:    c.provider,
		Model:       c.model,
		Timestamp:   time.Now().UTC(),
		PromptBytes: c.prompt,
		// The measured sources are still recorded — they are facts about
		// what was SENT, independent of what the provider reported.
		ToolOutputBytes: c.toolBytes,
		ToolReads:       c.toolReads,
		UsageKnown:      false, // explicit unknown: never zero
		Failed:          failed,
		Partial:         partial,
		BytesPerToken:   attributionBytesPerToken,
		Tokenizer:       attributionTokenizer,
		Compactions:     c.compactions,
		Retries:         c.retries,
	}
	rec.EventKey = attributionFingerprint(rec)
	return []AttributionRecord{rec}
}

func estimateTokens(bytes int64) int64 {
	if bytes <= 0 {
		return 0
	}
	return (bytes + int64(attributionBytesPerToken) - 1) / int64(attributionBytesPerToken)
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func attributionFingerprint(r AttributionRecord) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%d|%d|%d|%s|%t",
		r.Provider, r.Model, r.Role, r.Session,
		r.PromptBytes, r.ToolOutputBytes, r.EstimatedInputTokens,
		r.Timestamp.UTC().Format(time.RFC3339Nano), r.Failed)
	return hex.EncodeToString(h.Sum(nil))
}

// AttributionLogPath is the per-state attribution ledger path.
func AttributionLogPath(cfg Config) string {
	if cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(cfg.StateDir, "attribution.jsonl")
}

// RecordAttribution appends finalized attribution records to
// <state>/attribution.jsonl, deduplicating by EventKey. It NEVER fails a
// stage: capture problems are logged, matching the usage-ledger contract.
func RecordAttribution(cfg Config, records []AttributionRecord) int {
	if !cfg.TokenAttribution || len(records) == 0 {
		return 0
	}
	path := AttributionLogPath(cfg)
	if path == "" {
		return 0
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		log.Printf("attribution: cannot create state dir: %v", err)
		return 0
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("attribution: cannot open %s: %v", path, err)
		return 0
	}
	defer f.Close()
	seen := map[string]bool{}
	if existing, err := LoadAttribution(path); err == nil {
		for _, rec := range existing {
			seen[rec.EventKey] = true
		}
	}
	n := 0
	enc := json.NewEncoder(f)
	for _, rec := range records {
		if rec.EventKey == "" || seen[rec.EventKey] {
			continue
		}
		seen[rec.EventKey] = true
		if enc.Encode(rec) != nil {
			log.Printf("attribution: append failed (recording degraded)")
			break
		}
		n++
	}
	return n
}

// LoadAttribution reads the attribution ledger; missing file = empty.
func LoadAttribution(path string) ([]AttributionRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []AttributionRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec AttributionRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue // malformed lines are skipped, never fatal
		}
		out = append(out, rec)
	}
	return out, nil
}

// ---------- attribution report ----------

// AttributionGroup aggregates records for one dimension value (role or
// project) — the AC-3 hotspot ranking.
type AttributionGroup struct {
	Key                  string `json:"key"`
	Records              int    `json:"records"`
	UnknownUsageRecords  int    `json:"unknown_usage_records"`
	PromptBytes          int64  `json:"prompt_bytes"`
	ToolOutputBytes      int64  `json:"tool_output_bytes"`
	EstimatedInputTokens int64  `json:"estimated_input_tokens"`
	ReportedInputTokens  int64  `json:"reported_input_tokens"`
	UnclassifiedTokens   int64  `json:"unclassified_tokens"`
	RetransmittedTokens  int64  `json:"retransmitted_tokens"`
	ReportedCachedReads  int64  `json:"reported_cached_reads"`
	EstimateErrorTokens  int64  `json:"estimate_error_tokens"`
	ToolReads            int    `json:"tool_reads"`
	Compactions          int    `json:"compactions"`
	Retries              int    `json:"retries"`
}

// AttributionReport is the aggregated attribution export.
type AttributionReport struct {
	Records   int                `json:"records"`
	ByRole    []AttributionGroup `json:"by_role"`
	ByProject []AttributionGroup `json:"by_project"`
}

// BuildAttributionReport aggregates records by role and project, both ranked
// by estimated input tokens (descending, ties alphabetical — deterministic).
// Missing usage is reported as unknown count, NEVER as zero tokens.
func BuildAttributionReport(records []AttributionRecord) *AttributionReport {
	rep := &AttributionReport{Records: len(records)}
	group := func(key string, agg map[string]*AttributionGroup) *AttributionGroup {
		g := agg[key]
		if g == nil {
			g = &AttributionGroup{Key: key}
			agg[key] = g
		}
		return g
	}
	byRole, byProject := map[string]*AttributionGroup{}, map[string]*AttributionGroup{}
	for _, r := range records {
		for _, g := range []*AttributionGroup{group(r.Role, byRole), group(orAttrProject(r.Project), byProject)} {
			g.Records++
			if !r.UsageKnown {
				g.UnknownUsageRecords++
			}
			g.PromptBytes += r.PromptBytes
			g.ToolOutputBytes += r.ToolOutputBytes
			g.EstimatedInputTokens += r.EstimatedInputTokens
			g.UnclassifiedTokens += r.UnclassifiedInputTokens
			g.RetransmittedTokens += r.RetransmittedTokens
			g.EstimateErrorTokens += r.EstimateErrorTokens
			g.ToolReads += r.ToolReads
			g.Compactions += r.Compactions
			g.Retries += r.Retries
			if r.UsageKnown {
				g.ReportedInputTokens += r.ReportedInput
				g.ReportedCachedReads += r.ReportedCached
			}
		}
	}
	dump := func(m map[string]*AttributionGroup) []AttributionGroup {
		out := make([]AttributionGroup, 0, len(m))
		for _, g := range m {
			out = append(out, *g)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].EstimatedInputTokens != out[j].EstimatedInputTokens {
				return out[i].EstimatedInputTokens > out[j].EstimatedInputTokens
			}
			return out[i].Key < out[j].Key
		})
		return out
	}
	rep.ByRole = dump(byRole)
	rep.ByProject = dump(byProject)
	return rep
}

func orAttrProject(p string) string {
	if p == "" {
		return "(unattributed)"
	}
	return p
}

// FormatAttributionReport renders the deterministic text report: unique vs
// retransmitted content and cached vs uncached billed tokens distinguished;
// unknown usage counted, never zeroed.
func FormatAttributionReport(rep *AttributionReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Token attribution report (issue #136)\nrecords: %d (tokenizer: %s, ratio %.1f chars/token — estimates reconciled per request)\n",
		rep.Records, attributionTokenizer, attributionBytesPerToken)
	dump := func(title string, groups []AttributionGroup) {
		fmt.Fprintf(&b, "\n%s (ranked by estimated input):\n", title)
		if len(groups) == 0 {
			b.WriteString("  (no records)\n")
			return
		}
		for _, g := range groups {
			fmt.Fprintf(&b, "  %-24s n=%-4d est-in=%-9d reported-in=%-9d unclassified=%-9d retransmitted=%-9d cached-reads=%-9d est-err=%-7d reads=%-4d unknown-usage=%d\n",
				g.Key, g.Records, g.EstimatedInputTokens, g.ReportedInputTokens, g.UnclassifiedTokens,
				g.RetransmittedTokens, g.ReportedCachedReads, g.EstimateErrorTokens, g.ToolReads, g.UnknownUsageRecords)
		}
	}
	dump("by role", rep.ByRole)
	dump("by project", rep.ByProject)
	b.WriteString("\nunclassified = reported input minus classified estimate (Pi-internal system\n")
	b.WriteString("prompt + tool schemas are not visible at this boundary); unknown-usage records\n")
	b.WriteString("are counted, never reported as zero. No prompts, tool contents or credentials\n")
	b.WriteString("are stored — sizes, counts and fingerprints only.\n")
	return b.String()
}
