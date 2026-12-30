package autopilot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type ModelProfile struct {
	Provider string `yaml:"provider"`
	ID       string `yaml:"id"`
	Thinking string `yaml:"thinking"`
	// MaxTokens is the optional per-model output-token cap (issue #22).
	// When set it is emitted into the managed Pi registry, overriding Pi's
	// 16384 default so stages with long thinking turns are not cut off at
	// stopReason=length. Zero (absent) keeps the default.
	MaxTokens int `yaml:"max_tokens"`
	// ContextWindow is the operator-declared model context window (issue
	// #137): METADATA for the context-profile cross-check only — it is not
	// emitted into the managed Pi registry and never changes request
	// behavior. When declared, the effective profile hard limit must fit
	// inside it. Zero (absent) = undeclared: diagnostics flag the gap,
	// nothing is guessed.
	ContextWindow int `yaml:"context_window,omitempty"`
	// Backend references a named inference backend from inference.backends.
	// When set, provider/base_url/api_key are filled from the backend entry.
	// A profile cannot mix backend with an explicit provider or base_url.
	Backend string `yaml:"backend"`
	// For external providers
	BaseURL string `yaml:"base_url"` // Compatible endpoint URL (Ollama, OpenAI, Anthropic-compatible)
	APIKey  string `yaml:"api_key"`  // API key if authentication required
	// rawAPIKey preserves the pre-expansion YAML value so the managed Pi
	// registry can tell ${VAR} references (kept as env references) from
	// literal keys (moved to child env). Set by ReadConfig before expansion;
	// no YAML/JSON tags on purpose.
	rawAPIKey string
	// Fallback is the optional explicit fallback profile (issue #21, AC-3).
	// Its presence is the opt-in: a stage whose primary session fails with a
	// connection/transient classification (or whose pre-flight probe is
	// unreachable) runs exactly one bounded fallback session with this profile.
	// Absent/nil = no fallback (byte-identical to today, AC-8).
	Fallback *ModelProfile `yaml:"fallback"`
	// Escalation is the optional bounded model escalation chain (issue
	// #113): stronger models promoted after validated quality failures.
	// Empty/absent = disabled (local-only, inexpensive default).
	Escalation *ModelEscalation `yaml:"escalation"`
	// Candidates is the optional ordered routing preference list for this
	// phase (issue #106). Entries reference the inference.providers catalog
	// by provider name + catalog model id; candidates[0] must match this
	// profile's ID (the primary). Cloud candidates require the global and
	// (per project) cloud gates. Empty = legacy single-model routing.
	Candidates []ModelCandidate `yaml:"candidates"`
	// Tiers is the optional adaptive complexity/risk tier routing (issue
	// #126): opt-in per-phase tiers (economy/standard/strong) selected from
	// the validated complexity assessments. Absent/disabled = legacy routing.
	Tiers *ModelTiersConfig `yaml:"tiers"`
}

// WebSearch configures the optional pinned web-search extension (issue #7).
// Default-off: an absent or disabled block keeps every Pi session exactly as
// before (no -e anywhere, no web_search environment entries). When enabled,
// only the allowlisted read-only roles run with the pinned extension loaded
// via one explicit -e path and its tool in the --tools allowlist; every
// session keeps --no-extensions so no other extension can load.
type WebSearch struct {
	Enabled        bool     `yaml:"enabled"`
	Extension      string   `yaml:"extension"` // pinned source: npm:<pkg>@<x.y.z> or git:<repo>@<40-char commit>
	SHA256         string   `yaml:"sha256"`    // 64-char lowercase hex of the installed entry content
	AllowedRoles   []string `yaml:"allowed_roles"`
	Backend        string   `yaml:"backend"`
	BackendURL     string   `yaml:"backend_url"`
	APIKey         string   `yaml:"api_key"` // ${VAR} env reference (preferred) or literal (child env only)
	TimeoutSeconds int      `yaml:"timeout_seconds"`
	// rawAPIKey preserves the pre-expansion YAML value so webSearchEnv can
	// tell ${VAR} references (inherited env, never injected) from literal
	// keys (moved to child env). Set by ReadConfig before expansion; no
	// YAML/JSON tags on purpose (mirrors ModelProfile.rawAPIKey).
	rawAPIKey string
}

type Config struct {
	Repo      string `yaml:"repo"`
	Milestone string `yaml:"milestone"`
	Label     string `yaml:"label"`
	StateDir  string `yaml:"state_dir"`
	// SchemaVersion is the YAML schema version. Absent (0) = 1 (legacy).
	// Only 1 is currently supported.
	SchemaVersion int `yaml:"version"`
	// Projects is the multi-project registry (issue #18). Empty/absent =
	// legacy single-project mode. Non-empty = multi mode (top-level repo
	// must be empty, manual_repo/manual_milestone rejected).
	Projects []Project `yaml:"projects"`
	// Inference holds named backends referenced by project model profiles,
	// the provider catalog and the global cloud gate (issue #106).
	Inference Inference `yaml:"inference"`
	// CloudEnabled records whether the effective config may use cloud
	// providers (issue #106): the global inference.cloud gate AND — in
	// multi-project mode — the selected project's cloud.enabled. Set by
	// ReadConfig (legacy) / SelectProject (multi). Not a YAML field.
	CloudEnabled bool
	// CloudProviders is the selected project's cloud allowlist (issue #106);
	// empty = every cloud provider the gates allow. Not a YAML field.
	CloudProviders []string
	// Workers holds worker/resource policies. Validated and stored, but NOT
	// enforced (no scheduling yet).
	Workers Workers `yaml:"workers"`
	// Scheduler is the opt-in repository scheduling policy (issue #117):
	// absent = legacy parallel scheduling, byte-identical behavior.
	Scheduler SchedulerConfig `yaml:"scheduler"`
	// SelectedProjectID is set by SelectProject to the id of the selected
	// project in multi mode. Empty in legacy mode. Not a YAML field.
	SelectedProjectID string
	// IssueNumber labels the in-flight ticket for per-issue cost accounting
	// (issues #110). Runtime-only: callers pass a per-session copy so it is
	// never mutated on the shared config. 0 = no issue label.
	IssueNumber int
	// CloudDisabled is the runtime project-scoped operator override set by
	// the authorized /cloud off command (issue #114): cloud inference is
	// refused at routing AND at the request-boundary admission. It can only
	// NARROW access (privacy): no override ever widens it beyond the
	// configured gates. Runtime-only; never mutated on the shared config.
	CloudDisabled bool
	// Reports configures the opt-in usage/budget reporting (issue #114).
	Reports ReportsConfig `yaml:"reports"`
	// PiAgentDir locates the managed Pi agent directory (models.json); when
	// set relative it resolves under StateDir. Default: <state_dir>/pi/agent.
	PiAgentDir string `yaml:"pi_agent_dir"`
	// Path is set by ReadConfig to the absolute configuration file location.
	Path                string
	PollSeconds         int      `yaml:"poll_seconds"`
	IdleTimeoutMinutes  int      `yaml:"idle_timeout_minutes"`
	StageTimeoutMinutes int      `yaml:"stage_timeout_minutes"`
	MaxStageRetries     int      `yaml:"max_stage_retries"`
	MaxReviewRounds     int      `yaml:"max_review_rounds"`
	MaxCIFixes          int      `yaml:"max_ci_fixes"`
	MaxLocalFixes       int      `yaml:"max_local_fixes"`
	MaxBaseSyncRounds   int      `yaml:"max_base_sync_rounds"`
	CIWaitMinutes       int      `yaml:"ci_wait_minutes"`
	// CIPolicy governs PRs with zero reported checks (issue #207):
	// "require" (default) keeps today's strict wait/remediation/fail, while
	// "skip_if_none" proceeds when the repo defines no PR-triggered workflow.
	CIPolicy            string   `yaml:"ci_policy"`
	AutoMerge           bool     `yaml:"auto_merge"`
	CheckCommand        string   `yaml:"check_command"`
	CheckCommands       []string `yaml:"check_commands"`
	// CheckArch is an optional parallel list to CheckCommands: element i is
	// the architecture constraint ("any"/"amd64"/"arm64") of CheckCommands[i].
	// Absent or shorter than CheckCommands means "any" for the rest, so an
	// existing config with only check_commands parses unchanged. Each value is
	// enum-validated at load time (safeTargetName-style guard): a bad value
	// rejects the whole config rather than becoming a silent skip.
	CheckArch []string `yaml:"check_arch"`
	// LocalVerify is the GLOBAL default local_verify block (issue #153):
	// per-project bootstrap/setup of isolated toolchains under the project's
	// persistent state dir, with cached fingerprints and isolated envs.
	// Absent = legacy behavior (byte-identical). A project's own local_verify
	// block overrides the global block wholesale.
	LocalVerify       *LocalVerifyBlock       `yaml:"local_verify,omitempty"`
	// BlockDiagnosis opts IN to the automatic LLM diagnosis of blocked
	// stages: when a stage exhausts max_stage_retries, a read-only chat
	// model session analyzes the durable failure evidence (canonical report,
	// setup logs, CI reports) and sends the operator a plain-language
	// explanation — CODE bug vs INFRASTRUCTURE vs CONFIGURATION — with
	// concrete next steps; the diagnostic chat is then left open for
	// follow-up questions. Default off: the blocked notification is
	// byte-identical to the legacy behavior.
	BlockDiagnosis BlockDiagnosisConfig `yaml:"block_diagnosis,omitempty"`
	// ChatAgent opts the interactive Telegram chat sessions into agent mode
	// (issue #218): the chat-role session runs write-capable inside the
	// per-issue worktree instead of read-only, so the operator can resolve a
	// block from anywhere through the chat. Default off: the chat session,
	// prompts and state stay byte-identical to the read-only behavior. The
	// automatic blocked-stage diagnosis stays read-only regardless.
	ChatAgent      ChatAgentConfig      `yaml:"chat_agent,omitempty"`
	RemoteChecks   RemoteChecks         `yaml:"remote_checks"`
	CIRerunPatterns   []string                `yaml:"ci_rerun_patterns"`
	ProjectNumber     int                     `yaml:"project_number"`
	ProjectOwner      string                  `yaml:"project_owner"`
	ProjectInProgress string                  `yaml:"project_in_progress"`
	Models            map[string]ModelProfile `yaml:"models"`
	WebSearch         WebSearch               `yaml:"web_search"`
	// WebResearch is the native supervisor-owned web research feature
	// (issue #49): a supervisor-generated Pi extension (no npm) registers a
	// `web_research` tool whose calls are marshaled to a loopback-only Go
	// sidecar that performs search/fetch with bounded, classified failures.
	// Default-off (enabled: false; zero value => byte-identical sessions).
	// Only read-only roles may be granted (validateWebResearch rejects
	// write-capable roles — same set as web_search).
	WebResearch      WebResearch `yaml:"web_research"`
	AllowedModels    []string    `yaml:"allowed_models"`
	TelegramChatID   int64       `yaml:"telegram_chat_id"`
	AuthorizedUserID int64       `yaml:"authorized_user_id,omitempty"`
	// TelegramCommandsDisabled opts OUT of native command-menu
	// synchronization (issue #128): with setMyCommands disabled the bot
	// works exactly as before — textual commands only, no menu registration.
	TelegramCommandsDisabled bool `yaml:"telegram_commands_disabled,omitempty"`
	// TelegramCommandsLanguage sets the optional BCP 47 language code for
	// command registration (empty = Telegram default).
	TelegramCommandsLanguage string `yaml:"telegram_commands_language,omitempty"`
	// TokenAttribution opts IN to per-request prompt-composition and token
	// attribution (issue #136): sizes/counts/reconciliation records in
	// <state>/attribution.jsonl. Default OFF — behavior is byte-identical
	// without it; no prompts, tool contents or credentials are stored.
	TokenAttribution bool `yaml:"token_attribution,omitempty"`
	// ContextProfiles is the opt-in provider-aware context optimization
	// profile configuration (issue #137): versioned, validated budgets per
	// provider class/phase/tier with an admission boundary that refuses
	// oversized requests instead of transmitting them. Default off:
	// legacy behavior is byte-identical (no budget, no validation).
	ContextProfiles ContextProfilesConfig `yaml:"context_profiles,omitempty"`
	// PromptOptimization opts IN to the versioned phase-specific prompt
	// templates and declarative phase tool sets (issue #138). Default
	// off: today's prompts and tool allowlists are byte-identical, and the
	// legacy templates stay available for rollback.
	PromptOptimization PromptOptimizationConfig `yaml:"prompt_optimization,omitempty"`
	// CompactionPolicy opts IN to adaptive Pi context compaction policies
	// (issue #141): deterministic evaluate-then-act decisions around Pi's
	// built-in overflow recovery, with storm guards, economic tradeoff and
	// a full compaction ledger. Default off: byte-identical behavior.
	CompactionPolicy CompactionPolicyConfig `yaml:"compaction_policy,omitempty"`
	// PrefixCache opts IN to prefix-cache stability (issue #142): stable
	// prompt parts first, dynamic content appended after a canonical marker,
	// plus digest-only prefix fingerprinting and a prefcache ledger. No
	// warm-up requests are ever sent. Default off: legacy handoff-first
	// prompt order, byte-identical.
	PrefixCache PrefixCacheConfig `yaml:"prefix_cache,omitempty"`
	// RepoIndex opts IN to the deterministic repository index (issue
	// #143): git-tracked paths, Go AST symbols/imports and bounded ranked
	// search with explicit ranged expansion. No embeddings, no LLM calls.
	// Default off: existing tools keep the full search surface.
	RepoIndex RepoIndexConfig `yaml:"repo_index,omitempty"`
	// KnowledgeCache opts IN to bounded per-project repository knowledge
	// caching (issue #144): digests and references only (never raw source),
	// session-scoped compact references for repeated unchanged reads, and
	// strict invalidation on revision/content/config changes. Verification
	// entries stay diff-bound. Default off: no cross-phase read reuse.
	KnowledgeCache KnowledgeCacheConfig `yaml:"knowledge_cache,omitempty"`
	// DeterministicCalls opts IN to zero-inference transitions where a
	// deterministic operation already exists (issue #145): status polls,
	// git/GitHub bookkeeping, dependency checks, verification selection,
	// duplicate events and validated-evidence reuse. Required review and
	// security judgment are never skipped. Default off.
	DeterministicCalls DeterministicCallsConfig `yaml:"deterministic_calls,omitempty"`
	// DeliveryBench opts IN to paired baseline/optimized delivery
	// benchmarks (issue #146): replay-only deterministic projections by
	// default; real-inference trials require allow_real_trials and stay
	// budgeted. Regressions and failures are always reported. Default off.
	DeliveryBench DeliveryBenchConfig `yaml:"delivery_bench,omitempty"`
	// ContextArtifacts opts IN to structured context artifacts (issue
	// #140): versioned, schema-validated, deterministic handoff context for
	// fresh Pi sessions — bounded summaries plus retrievable evidence
	// references replace concatenated transcripts. Default off: the legacy
	// concatenated handoff context stays byte-identical.
	ContextArtifacts ContextArtifactsConfig `yaml:"context_artifacts,omitempty"`
	// ToolOutputBounds opts IN to bounded tool-output summaries with
	// on-demand artifact retrieval (issue #139): prompt-embedded command
	// outputs become deterministic bounded summaries (exit codes, failure
	// lines, digests and omission notices preserved) while the FULL
	// redacted output persists in scoped artifacts. Default off:
	// byte-identical behavior.
	ToolOutputBounds ToolOutputBoundsConfig `yaml:"tool_output_bounds,omitempty"`
	ManualRepo       string                 `yaml:"manual_repo,omitempty"`
	ManualMilestone  string                 `yaml:"manual_milestone,omitempty"`
	// RequiredCheckGraceMinutes bounds how long unreported required checks
	// (issue #42) may be tolerated after CI start before remediation acts.
	RequiredCheckGraceMinutes int `yaml:"required_check_grace_minutes"`
	// RequiredCheckAutoFix opts OUT of the automatic remediation of
	// unreported required checks (one-shot workflow dispatch and one-shot
	// ruleset rewrite, issue #42). Unset (nil) means enabled.
	RequiredCheckAutoFix *bool `yaml:"required_check_auto_fix"`
	// Coordination is the optional cross-instance coordination section
	// (issue #24). Absent (zero value) = standalone: one host, one bot token,
	// one process, byte-identical behavior to pre-#24, no cross-instance
	// coordination. mode: distributed opts into lease coordination over a
	// shared filesystem store.
	Coordination CoordinationConfig `yaml:"coordination"`
	// MainHealth is the optional post-merge CI watchdog (issue #75).
	// Default off (enabled: false; zero value = feature absent, behavior
	// byte-identical to pre-#75): a green PR is not proof that main is
	// healthy, so confirmed merges register their merge commit SHA for
	// asynchronous background monitoring of push-triggered workflows.
	MainHealth MainHealth `yaml:"main_health"`
}

// MainHealth configures the durable, asynchronous post-merge CI watchdog
// (issue #75). All fields have documented defaults applied at load time when
// the feature is enabled; a disabled block is always valid.
type MainHealth struct {
	Enabled bool `yaml:"enabled"`
	// PollSeconds bounds the background monitoring interval (default 30).
	PollSeconds int `yaml:"poll_seconds"`
	// DiscoveryGraceSeconds is how long a monitored merge SHA may have zero
	// relevant runs before the run is classified missing (never healthy)
	// (default 180). Delayed workflow creation lands inside the grace.
	DiscoveryGraceSeconds int `yaml:"discovery_grace_seconds"`
	// TimeoutSeconds bounds the total monitoring window per merge SHA
	// (default 3600): a watch that is not demonstrably healthy by then is
	// classified failed (cause=timeout or missing).
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// MaxRepairAttempts bounds repair issues per incident (default 3).
	MaxRepairAttempts int `yaml:"max_repair_attempts"`
	// Workflows selects the relevant push-triggered workflows by workflow
	// name or file name (e.g. "CI" or "ci.yml"). Empty means every
	// push-triggered run on the merge SHA is relevant. Skipped/cancelled
	// runs of a selected workflow never count as healthy: only success does.
	Workflows []string `yaml:"workflows"`
}

// mainHealthDefaults are the documented defaults applied when the feature is
// enabled and a value is unset (issue #75).
const (
	defaultMainHealthPollSeconds      = 30
	defaultMainHealthGraceSeconds     = 180
	defaultMainHealthTimeoutSeconds   = 3600
	defaultMainHealthMaxRepairAttempt = 3
)

// validateMainHealth enforces the issue #75 configuration contract: a disabled
// block is always valid (zero value = feature off); an enabled one gets
// documented defaults for unset values and strict validation of explicit ones.
// Workflow selectors are conservative file/workflow names (letter/digit/._-/),
// so a bad value rejects the whole config instead of silently skipping.
func (c *Config) validateMainHealth() error {
	mh := c.MainHealth
	if !mh.Enabled {
		return nil
	}
	selector := regexp.MustCompile(`^[A-Za-z0-9._-]+(\.[A-Za-z0-9._-]+)?$`)
	for _, wf := range mh.Workflows {
		if wf == "" || !selector.MatchString(wf) {
			return fmt.Errorf("main_health.workflows entries must be non-empty workflow names or file names (got %q)", wf)
		}
	}
	if mh.PollSeconds == 0 {
		mh.PollSeconds = defaultMainHealthPollSeconds
	} else if mh.PollSeconds <= 0 {
		return errors.New("main_health.poll_seconds must be positive")
	}
	if mh.DiscoveryGraceSeconds == 0 {
		mh.DiscoveryGraceSeconds = defaultMainHealthGraceSeconds
	} else if mh.DiscoveryGraceSeconds <= 0 {
		return errors.New("main_health.discovery_grace_seconds must be positive")
	}
	if mh.TimeoutSeconds == 0 {
		mh.TimeoutSeconds = defaultMainHealthTimeoutSeconds
	} else if mh.TimeoutSeconds <= 0 {
		return errors.New("main_health.timeout_seconds must be positive")
	}
	if mh.TimeoutSeconds < mh.DiscoveryGraceSeconds {
		return errors.New("main_health.timeout_seconds must be >= discovery_grace_seconds")
	}
	if mh.MaxRepairAttempts == 0 {
		mh.MaxRepairAttempts = defaultMainHealthMaxRepairAttempt
	} else if mh.MaxRepairAttempts <= 0 {
		return errors.New("main_health.max_repair_attempts must be positive")
	}
	c.MainHealth = mh
	return nil
}

// requiredCheckAutoFixEnabled reports whether issue #42 remediation (dispatch
// and ruleset rewrite) is enabled: the config key opts out, unset means on.
func (c Config) requiredCheckAutoFixEnabled() bool {
	return c.RequiredCheckAutoFix == nil || *c.RequiredCheckAutoFix
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// RemoteChecks declares the optional explicit remote-check runner (issue #9,
// AC-6). When empty (the zero value), the feature is off and existing
// deployments are unaffected (KnownFields(true) still rejects typos, and a
// zero-value struct is simply absent from old configs). The runner dispatches
// a same-repo GitHub Actions workflow pinned to the exact HEAD SHA via
// `gh run create`, then polls it under a bounded timeout and accepts its
// result only when the remote run's headSha equals local HEAD.
type RemoteChecks struct {
	// Workflow is the operator-named workflow file (e.g. "arm64-ci.yml") in
	// the same repository that executes the architecture-specific checks. It
	// must be a safe relative filename (no path separators, no metacharacters)
	// because it is interpolated into a `gh run create` argument.
	Workflow string `yaml:"workflow"`
	// Ref is optional: when set it must be a full 40-hex SHA; when empty the
	// runner dispatches the current HEAD. A non-SHA ref is rejected at load
	// time (never a branch/tag that could point at different content).
	Ref string `yaml:"ref"`
	// TimeoutSeconds bounds how long local_verify waits for the remote run to
	// finish; 0 means the default remoteCheckTimeout. Any other outcome (still
	// running at the deadline, a non-success conclusion, a headSha mismatch)
	// is a distinct block reason, never a vacuous pass.
	TimeoutSeconds int `yaml:"timeout_seconds"`
}

var safeWorkflowName = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.ya?ml$`)
var fullSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// validateRemoteChecks enforces the AC-6 invariants at config load: the
// workflow name is a safe relative filename, an explicit ref is a full 40-hex
// SHA, and the timeout is non-negative. Empty workflow means the feature is
// off and is always valid.
func validateRemoteChecks(rc RemoteChecks) error {
	if strings.TrimSpace(rc.Workflow) == "" {
		// No runner configured: feature off, always valid.
		return nil
	}
	if !safeWorkflowName.MatchString(rc.Workflow) {
		return fmt.Errorf("remote_checks.workflow must be a relative .yml/.yaml filename (no path separators or metacharacters), got %q", rc.Workflow)
	}
	if rc.Ref != "" && !fullSHAPattern.MatchString(rc.Ref) {
		return fmt.Errorf("remote_checks.ref must be a full 40-hex commit SHA (never a branch or tag), got %q", rc.Ref)
	}
	if rc.TimeoutSeconds < 0 {
		return fmt.Errorf("remote_checks.timeout_seconds must be >= 0, got %d", rc.TimeoutSeconds)
	}
	return nil
}

// validateCheckArch enforces the enum on the optional per-check arch list:
// every present value must be in the closed set, and the list must not be
// longer than CheckCommands (an orphan arch with no command is a config bug).
func validateCheckArch(checks, arch []string) error {
	if len(arch) > len(checks) {
		return fmt.Errorf("check_arch has %d entries but check_commands has %d: every arch must map to a command", len(arch), len(checks))
	}
	for i, a := range arch {
		if !validArch(a) {
			return fmt.Errorf("check_arch[%d] must be one of any/amd64/arm64 (or empty), got %q", i, a)
		}
	}
	return nil
}

func ReadConfig(path string) (Config, error) {
	var cfg Config
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml") {
		return cfg, errors.New("configuration must be a .yaml or .yml file")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err = decoder.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("invalid config: %w", err)
	}

	// Preserve the pre-expansion api_key so the managed Pi registry can keep
	// ${VAR} references as env references instead of inlined values.
	// Fallback profiles get the same treatment (issue #21).
	for role, profile := range cfg.Models {
		profile.rawAPIKey = profile.APIKey
		if profile.Fallback != nil {
			profile.Fallback.rawAPIKey = profile.Fallback.APIKey
		}
		cfg.Models[role] = profile
	}
	cfg.WebSearch.rawAPIKey = cfg.WebSearch.APIKey
	// Credential for the native web research backend (issue #49): same
	// ${VAR} raw-capture pattern as web_search.api_key.
	cfg.WebResearch.Search.rawAPIKey = cfg.WebResearch.Search.APIKey
	// Credentials for the JSON API adapters (issue #66): same ${VAR}
	// raw-capture pattern as the research backend key (source reported,
	// value never logged).
	for i := range cfg.WebResearch.Adapters {
		cfg.WebResearch.Adapters[i].rawAPIKey = cfg.WebResearch.Adapters[i].APIKey
	}
	// Capture raw api_key for project model profiles and inference backends
	for i, p := range cfg.Projects {
		for role, profile := range p.Models {
			profile.rawAPIKey = profile.APIKey
			if profile.Fallback != nil {
				profile.Fallback.rawAPIKey = profile.Fallback.APIKey
			}
			p.Models[role] = profile
		}
		// Per-project web research credential (issue #65): same ${VAR}
		// raw-capture pattern as the global web_research key.
		if p.WebResearch != nil {
			wr := *p.WebResearch
			wr.Search.rawAPIKey = wr.Search.APIKey
			p.WebResearch = &wr
		}
		cfg.Projects[i] = p
	}
	for i, b := range cfg.Inference.Backends {
		b.rawAPIKey = b.APIKey
		cfg.Inference.Backends[i] = b
	}
	// Provider catalog credentials (issue #106): same raw-capture pattern so
	// validation can tell ${VAR} references from literal keys on cloud
	// providers.
	for i, p := range cfg.Inference.Providers {
		p.rawAPIKey = p.APIKey
		cfg.Inference.Providers[i] = p
	}

	// Expand environment variables before validation
	cfg = cfg.ExpandEnvironmentVariables()

	// An empty repo is valid: the supervisor parks until /begin provides one.
	if cfg.Repo != "" && !repoPattern.MatchString(cfg.Repo) {
		return cfg, errors.New("repo must be owner/repo")
	}
	// Resolve the effective state dir (issue #150): native configs keep the
	// historical config-dir-relative + Abs normalization byte-for-byte (an
	// empty state_dir is rejected with "state_dir is required"); configs
	// loaded from the container layout apply the portable-default rule and
	// the container write-target guard (see statedir.go). cfg.Path is set
	// first because container mode is detected from the config path.
	cfg.Path = path
	cfg.StateDir, err = resolveStateDirForLoad(path, cfg.StateDir)
	if err != nil {
		return cfg, err
	}
	if cfg.PollSeconds <= 0 {
		cfg.PollSeconds = 60
	}
	if cfg.IdleTimeoutMinutes <= 0 {
		cfg.IdleTimeoutMinutes = 20
	}
	if cfg.StageTimeoutMinutes <= 0 {
		cfg.StageTimeoutMinutes = 180
	}
	if cfg.MaxStageRetries <= 0 {
		cfg.MaxStageRetries = 3
	}
	if cfg.MaxReviewRounds <= 0 {
		cfg.MaxReviewRounds = 3
	}
	if cfg.MaxCIFixes <= 0 {
		cfg.MaxCIFixes = 2
	}
	if cfg.MaxLocalFixes <= 0 {
		cfg.MaxLocalFixes = 3
	}
	if cfg.MaxBaseSyncRounds <= 0 {
		cfg.MaxBaseSyncRounds = 3
	}
	if cfg.CIWaitMinutes <= 0 {
		cfg.CIWaitMinutes = 30
	}
	switch cfg.CIPolicy {
	case "", "require":
		cfg.CIPolicy = "require"
	case "skip_if_none":
	default:
		return cfg, fmt.Errorf("ci_policy must be require or skip_if_none")
	}
	if cfg.RequiredCheckGraceMinutes <= 0 {
		cfg.RequiredCheckGraceMinutes = 5
	}
	if len(cfg.CheckCommands) == 0 && strings.TrimSpace(cfg.CheckCommand) != "" {
		cfg.CheckCommands = []string{cfg.CheckCommand}
	}
	// An empty check_commands list is valid: for a repository chosen at runtime
	// via /begin the checks come from the plan phase instead. local_verify
	// still blocks when neither source yields a check, so nothing fakes success.
	for _, check := range cfg.CheckCommands {
		if strings.TrimSpace(check) == "" {
			return cfg, errors.New("check_commands must not contain empty entries")
		}
	}
	// Per-check arch constraints (issue #9, AC-3/AC-6): every present value is
	// enum-validated and the list must not outgrow check_commands. A bad value
	// rejects the config rather than becoming a silent skip.
	if err := validateCheckArch(cfg.CheckCommands, cfg.CheckArch); err != nil {
		return cfg, err
	}
	// Remote-check runner (issue #9, AC-6): workflow name and ref are
	// validated; empty means the feature is off.
	if err := ValidateContextProfiles(cfg); err != nil {
		return cfg, err
	}
	if err := ValidatePromptOptimization(cfg); err != nil {
		return cfg, err
	}
	if err := ValidateToolOutputBounds(cfg); err != nil {
		return cfg, err
	}
	if err := ValidateContextArtifacts(cfg); err != nil {
		return cfg, err
	}
	if err := ValidateCompactionPolicy(cfg); err != nil {
		return cfg, err
	}
	if err := ValidatePrefixCache(cfg.PrefixCache); err != nil {
		return cfg, err
	}
	if err := ValidateRepoIndex(cfg.RepoIndex); err != nil {
		return cfg, err
	}
	if err := ValidateKnowledgeCache(cfg.KnowledgeCache); err != nil {
		return cfg, err
	}
	if err := ValidateDeterministicCalls(cfg.DeterministicCalls); err != nil {
		return cfg, err
	}
	if err := ValidateDeliveryBench(cfg.DeliveryBench); err != nil {
		return cfg, err
	}
	if err := validateRemoteChecks(cfg.RemoteChecks); err != nil {
		return cfg, err
	}
	// Normalize check_arch values to lowercase so a case-variant config
	// (e.g. ARM64) stores the canonical form (arm64) that the evidence labels
	// and the arch comparison both use. validateCheckArch already rejected any
	// value outside {any, amd64, arm64}, so lowercasing here is safe.
	for i, v := range cfg.CheckArch {
		cfg.CheckArch[i] = strings.ToLower(v)
	}
	if cfg.Models == nil {
		cfg.Models = map[string]ModelProfile{}
	}
	for _, role := range []string{"investigate", "plan", "implement", "review", "chat"} {
		profile := cfg.Models[role]
		if strings.TrimSpace(profile.ID) == "" {
			return cfg, fmt.Errorf("models.%s.id is required", role)
		}
		if profile.Provider == "" {
			// Auto-detect appropriate provider for the platform
			profile.Provider, _, _ = cfg.DetectProvider(role)
		}
		if profile.Thinking == "" {
			profile.Thinking = "off"
		}
		switch profile.Thinking {
		case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return cfg, fmt.Errorf("models.%s.thinking is invalid: %q", role, profile.Thinking)
		}
		if profile.MaxTokens < 0 {
			return cfg, fmt.Errorf("models.%s.max_tokens must not be negative", role)
		}
		// Fallback validation (issue #21, AC-2).
		if profile.Fallback != nil {
			if err := finalizeFallbackProfile(&profile, role, &cfg); err != nil {
				return cfg, err
			}
		}
		cfg.Models[role] = profile
	}
	// recover is optional (issue #75): the dedicated main-health recovery
	// model. An absent entry inherits the plan profile so existing
	// configurations keep loading unchanged; an explicit one is validated
	// with the same thinking/provider rules as triage.
	if profile, ok := cfg.Models["recover"]; !ok || strings.TrimSpace(profile.ID) == "" {
		cfg.Models["recover"] = cfg.Models["plan"]
	} else {
		if profile.Provider == "" {
			profile.Provider, _, _ = cfg.DetectProvider("recover")
		}
		if profile.Thinking == "" {
			profile.Thinking = "off"
		}
		switch profile.Thinking {
		case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return cfg, fmt.Errorf("models.recover.thinking is invalid: %q", profile.Thinking)
		}
		if profile.MaxTokens < 0 {
			return cfg, fmt.Errorf("models.recover.max_tokens must not be negative")
		}
		if profile.Fallback != nil {
			if err := finalizeFallbackProfile(&profile, "recover", &cfg); err != nil {
				return cfg, err
			}
		}
		cfg.Models["recover"] = profile
	}
	// triage is optional: an absent entry inherits the plan profile so that
	// existing configurations keep loading unchanged.
	if profile, ok := cfg.Models["triage"]; !ok || strings.TrimSpace(profile.ID) == "" {
		cfg.Models["triage"] = cfg.Models["plan"]
	} else {
		if profile.Provider == "" {
			profile.Provider, _, _ = cfg.DetectProvider("triage")
		}
		if profile.Thinking == "" {
			profile.Thinking = "off"
		}
		switch profile.Thinking {
		case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return cfg, fmt.Errorf("models.triage.thinking is invalid: %q", profile.Thinking)
		}
		if profile.Fallback != nil {
			if err := finalizeFallbackProfile(&profile, "triage", &cfg); err != nil {
				return cfg, err
			}
		}
		cfg.Models["triage"] = profile
	}
	// Platform guard (issue #5): omlx without base_url is a macOS built-in.
	// On any other host it would silently target a local runtime that does not
	// exist (e.g. a Raspberry Pi quietly hitting Ollama with MLX model IDs).
	// Fail at config load instead: the fix is a base_url or another provider.
	if err := validateModelsForPlatform(cfg.Models, detectPlatform()); err != nil {
		return cfg, err
	}
	// Web-search policy (issue #7): a disabled block is always valid; an
	// enabled one must carry a pinned source, a content hash and a non-empty
	// allowlist restricted to read-only roles. A default timeout applies
	// when unset.
	if err := validateWebSearch(cfg.WebSearch); err != nil {
		return cfg, err
	}
	if cfg.WebSearch.Enabled && cfg.WebSearch.TimeoutSeconds == 0 {
		cfg.WebSearch.TimeoutSeconds = defaultWebSearchTimeout
	}
	// Native web research policy (issue #49): a disabled block is always
	// valid (byte-identity); an enabled one must carry a read-only role
	// grant and a valid phase-1 backend. Defaults apply when unset.
	if err := validateWebResearch(cfg.WebResearch); err != nil {
		return cfg, err
	}
	applyWebResearchDefaults(&cfg)
	if len(cfg.AllowedModels) == 0 {
		return cfg, errors.New("allowed_models must have at least one model")
	}
	for _, role := range []string{"investigate", "plan", "implement", "review", "chat", "triage"} {
		if !cfg.ModelAllowed(cfg.Models[role].ID) {
			return cfg, fmt.Errorf("model %q is not in allowed_models", cfg.Models[role].ID)
		}
		// Fallback model must also be in allowed_models (issue #21, AC-2).
		if cfg.Models[role].Fallback != nil {
			fb := *cfg.Models[role].Fallback
			if !cfg.ModelAllowed(fb.ID) {
				return cfg, fmt.Errorf("models.%s fallback model %q is not in allowed_models", role, fb.ID)
			}
		}
	}
	if cfg.TelegramChatID <= 0 {
		return cfg, errors.New("telegram_chat_id must be a positive authorized chat ID")
	}
	// authorized_user_id is optional: 0 means no access control (auto-discover mode allowed)
	if cfg.AuthorizedUserID < 0 {
		return cfg, errors.New("authorized_user_id must be 0 or a positive value for access control")
	}
	if cfg.ManualRepo != "" && cfg.Repo != "" {
		return cfg, errors.New("cannot set both repo and manual_repo")
	}
	if cfg.ManualMilestone != "" && cfg.Milestone != "" {
		return cfg, errors.New("cannot set both milestone and manual_milestone")
	}
	// Coordination (issue #24): mode enum, store path resolution (relative
	// to the config file), TTL/renew margin, and the no-nesting rule against
	// per-project state dirs. An absent section is standalone (no error).
	if err := validateCoordination(&cfg, filepath.Dir(path)); err != nil {
		return cfg, err
	}
	// Main-health watchdog (issue #75): default-off block; an enabled one
	// gets documented defaults and strict selector validation. The explicit
	// recover model must also be in allowed_models.
	if err := cfg.validateMainHealth(); err != nil {
		return cfg, err
	}
	if cfg.MainHealth.Enabled && !cfg.ModelAllowed(cfg.Models["recover"].ID) {
		return cfg, fmt.Errorf("model %q (models.recover) is not in allowed_models", cfg.Models["recover"].ID)
	}
	// Multi-project validation (issue #18): schema version, duplicate ids,
	// duplicate repos, state dir safety, backend references, workers policy.
	if err := validateProjects(cfg); err != nil {
		return cfg, err
	}
	// Legacy-mode cloud authorization state (issue #106): with no project
	// registry the global gate alone decides. Multi-project configs get this
	// per selected project in SelectProject.
	cfg.CloudEnabled = cfg.Inference.Cloud.Enabled
	cfg.CloudProviders = nil
	return cfg, nil
}

func (c Config) ModelAllowed(model string) bool {
	for _, allowed := range c.AllowedModels {
		if model == allowed {
			return true
		}
	}
	return false
}

// ExpandEnvironmentVariables expands ${VAR_NAME} and ${VAR_NAME:-default} patterns in the config.
// Returns a copy with all environment variables resolved.
func (c Config) ExpandEnvironmentVariables() Config {
	cfg := c
	cfg.Repo = expandEnv(cfg.Repo)
	cfg.Milestone = expandEnv(cfg.Milestone)
	cfg.Label = expandEnv(cfg.Label)
	cfg.StateDir = expandEnv(cfg.StateDir)
	cfg.PollSeconds = parseEnvInt(fmt.Sprintf("%d", cfg.PollSeconds), cfg.PollSeconds)
	cfg.IdleTimeoutMinutes = parseEnvInt(fmt.Sprintf("%d", cfg.IdleTimeoutMinutes), cfg.IdleTimeoutMinutes)
	cfg.StageTimeoutMinutes = parseEnvInt(fmt.Sprintf("%d", cfg.StageTimeoutMinutes), cfg.StageTimeoutMinutes)
	cfg.MaxStageRetries = parseEnvInt(fmt.Sprintf("%d", cfg.MaxStageRetries), cfg.MaxStageRetries)
	cfg.MaxReviewRounds = parseEnvInt(fmt.Sprintf("%d", cfg.MaxReviewRounds), cfg.MaxReviewRounds)
	cfg.MaxCIFixes = parseEnvInt(fmt.Sprintf("%d", cfg.MaxCIFixes), cfg.MaxCIFixes)
	cfg.MaxLocalFixes = parseEnvInt(fmt.Sprintf("%d", cfg.MaxLocalFixes), cfg.MaxLocalFixes)
	cfg.MaxBaseSyncRounds = parseEnvInt(fmt.Sprintf("%d", cfg.MaxBaseSyncRounds), cfg.MaxBaseSyncRounds)
	cfg.CIWaitMinutes = parseEnvInt(fmt.Sprintf("%d", cfg.CIWaitMinutes), cfg.CIWaitMinutes)
	cfg.AutoMerge = parseEnvBool(fmt.Sprintf("%t", cfg.AutoMerge), cfg.AutoMerge)
	cfg.CheckCommand = expandEnv(cfg.CheckCommand)
	for i := range cfg.CheckArch {
		cfg.CheckArch[i] = expandEnv(cfg.CheckArch[i])
	}
	rc := cfg.RemoteChecks
	rc.Workflow = expandEnv(rc.Workflow)
	rc.Ref = expandEnv(rc.Ref)
	rc.TimeoutSeconds = parseEnvInt(fmt.Sprintf("%d", rc.TimeoutSeconds), rc.TimeoutSeconds)
	cfg.RemoteChecks = rc
	cfg.ManualRepo = expandEnv(cfg.ManualRepo)
	cfg.ManualMilestone = expandEnv(cfg.ManualMilestone)

	for role, profile := range cfg.Models {
		newProfile := profile
		newProfile.Provider = expandEnv(profile.Provider)
		newProfile.ID = expandEnv(profile.ID)
		newProfile.Thinking = expandEnv(profile.Thinking)
		newProfile.BaseURL = expandEnv(profile.BaseURL)
		newProfile.APIKey = expandEnv(profile.APIKey)
		if profile.Fallback != nil {
			fb := *profile.Fallback
			fb.Provider = expandEnv(fb.Provider)
			fb.ID = expandEnv(fb.ID)
			fb.Thinking = expandEnv(fb.Thinking)
			fb.BaseURL = expandEnv(fb.BaseURL)
			fb.APIKey = expandEnv(fb.APIKey)
			newProfile.Fallback = &fb
		}
		cfg.Models[role] = newProfile
	}

	ws := cfg.WebSearch
	ws.Extension = expandEnv(ws.Extension)
	ws.SHA256 = expandEnv(ws.SHA256)
	ws.Backend = expandEnv(ws.Backend)
	ws.BackendURL = expandEnv(ws.BackendURL)
	ws.APIKey = expandEnv(ws.APIKey)
	cfg.WebSearch = ws

	wb := cfg.WebResearch
	wb.Search.Backend = expandEnv(wb.Search.Backend)
	wb.Search.BackendURL = expandEnv(wb.Search.BackendURL)
	wb.Search.APIKey = expandEnv(wb.Search.APIKey)
	for i := range wb.Adapters {
		wb.Adapters[i].BaseURL = expandEnv(wb.Adapters[i].BaseURL)
		wb.Adapters[i].APIKey = expandEnv(wb.Adapters[i].APIKey)
	}
	for i := range wb.HTTPExceptions {
		wb.HTTPExceptions[i] = expandEnv(wb.HTTPExceptions[i])
	}
	cfg.WebResearch = wb

	// Global local_verify block (issue #153): same expansion pass.
	if cfg.LocalVerify != nil {
		gv := *cfg.LocalVerify
		expandLocalVerifyBlock(&gv)
		cfg.LocalVerify = &gv
	}

	// Expand project fields (issue #18)
	for i, p := range cfg.Projects {
		p.ID = expandEnv(p.ID)
		p.Repo = expandEnv(p.Repo)
		p.Milestone = expandEnv(p.Milestone)
		p.Label = expandEnv(p.Label)
		p.StateDir = expandEnv(p.StateDir)
		for j, cmd := range p.CheckCommands {
			p.CheckCommands[j] = expandEnv(cmd)
		}
		for role, profile := range p.Models {
			profile.Provider = expandEnv(profile.Provider)
			profile.ID = expandEnv(profile.ID)
			profile.Thinking = expandEnv(profile.Thinking)
			profile.Backend = expandEnv(profile.Backend)
			profile.BaseURL = expandEnv(profile.BaseURL)
			profile.APIKey = expandEnv(profile.APIKey)
			if profile.Fallback != nil {
				fb := *profile.Fallback
				fb.Provider = expandEnv(fb.Provider)
				fb.ID = expandEnv(fb.ID)
				fb.Thinking = expandEnv(fb.Thinking)
				fb.BaseURL = expandEnv(fb.BaseURL)
				fb.APIKey = expandEnv(fb.APIKey)
				profile.Fallback = &fb
			}
			p.Models[role] = profile
		}
		// Per-project local_verify expansion (issue #153): every operator
		// string is env-expanded like the rest of the config.
		if p.LocalVerify != nil {
			lv := *p.LocalVerify
			expandLocalVerifyBlock(&lv)
			p.LocalVerify = &lv
		}
		// Per-project web_research override (issue #65): same expansion as
		// the global block (rawAPIKey is preserved for webResearchEnv).
		if p.WebResearch != nil {
			wr := *p.WebResearch
			wr.Search.Backend = expandEnv(wr.Search.Backend)
			wr.Search.BackendURL = expandEnv(wr.Search.BackendURL)
			wr.Search.APIKey = expandEnv(wr.Search.APIKey)
			for j := range wr.HTTPExceptions {
				wr.HTTPExceptions[j] = expandEnv(wr.HTTPExceptions[j])
			}
			p.WebResearch = &wr
		}
		cfg.Projects[i] = p
	}

	// Expand coordination paths (issue #24)
	coord := cfg.Coordination
	coord.Store.Path = expandEnv(coord.Store.Path)
	coord.IdentityFile = expandEnv(coord.IdentityFile)
	coord.LeaseTTLSeconds = parseEnvInt(fmt.Sprintf("%d", coord.LeaseTTLSeconds), coord.LeaseTTLSeconds)
	coord.RenewIntervalSeconds = parseEnvInt(fmt.Sprintf("%d", coord.RenewIntervalSeconds), coord.RenewIntervalSeconds)
	cfg.Coordination = coord

	// Expand inference backends (issue #18)
	for i, b := range cfg.Inference.Backends {
		b.Name = expandEnv(b.Name)
		b.Provider = expandEnv(b.Provider)
		b.BaseURL = expandEnv(b.BaseURL)
		b.APIKey = expandEnv(b.APIKey)
		cfg.Inference.Backends[i] = b
	}

	// Expand inference provider catalog (issue #106)
	for i, p := range cfg.Inference.Providers {
		p.Name = expandEnv(p.Name)
		p.BaseURL = expandEnv(p.BaseURL)
		p.Region = expandEnv(p.Region)
		p.APIKey = expandEnv(p.APIKey)
		p.TariffReference = expandEnv(p.TariffReference)
		for j, m := range p.Models {
			m.ID = expandEnv(m.ID)
			m.TariffReference = expandEnv(m.TariffReference)
			p.Models[j] = m
		}
		cfg.Inference.Providers[i] = p
	}

	return cfg
}

// expandEnv replaces ${VAR_NAME} and ${VAR_NAME:-default} patterns with environment values.
func expandEnv(s string) string {
	if s == "" {
		return s
	}

	result := s
	for {
		varName, defaultValue, found := parseEnvPattern(result)
		if !found {
			break
		}
		value := os.Getenv(varName)
		if value == "" && defaultValue != "" {
			value = defaultValue
		}
		result = strings.ReplaceAll(result, "${"+varName+"}", value)
		result = strings.ReplaceAll(result, "${"+varName+":-"+defaultValue+"}", value)
	}
	return result
}

// parseEnvPattern extracts variable name and optional default from ${...} pattern.
func parseEnvPattern(s string) (string, string, bool) {
	// Match ${VAR_NAME} or ${VAR_NAME:-default}
	if len(s) < 3 || s[0] != '$' || s[1] != '{' || s[len(s)-1] != '}' {
		return "", "", false
	}

	inner := s[2 : len(s)-1]

	// Check for default value pattern: VAR_NAME:-default
	if idx := strings.Index(inner, ":-"); idx != -1 {
		return inner[:idx], inner[idx+2:], true
	}

	// No default, just variable name
	return inner, "", true
}

// parseEnvInt parses an environment variable string as an integer.
// If os.Getenv("PI_AUTOPILOT_" + key) exists and is a valid integer, returns that value.
// Otherwise returns defaultValue.
func parseEnvInt(s string, defaultValue int) int {
	varName := "PI_AUTOPILOT_" + strings.ToUpper(strings.ReplaceAll(s, ".", "_"))
	envVal := os.Getenv(varName)
	if envVal == "" {
		return defaultValue
	}

	num, err := strconv.Atoi(strings.TrimSpace(envVal))
	if err != nil {
		return defaultValue
	}
	return num
}

// parseEnvBool parses an environment variable as boolean.
// If os.Getenv("PI_AUTOPILOT_" + key) equals "true" (case-insensitive), returns true.
// Otherwise returns defaultValue.
func parseEnvBool(s string, defaultValue bool) bool {
	varName := "PI_AUTOPILOT_" + strings.ToUpper(strings.ReplaceAll(s, ".", "_"))
	envVal := os.Getenv(varName)
	if envVal == "" {
		return defaultValue
	}

	if strings.ToLower(strings.TrimSpace(envVal)) == "true" {
		return true
	}
	return false
}

// applyManualConfig applies manual repo/milestone from config to state.
// It sets phase to waiting_for_start and marks the app to expect a /start command.
func (c Config) applyManualConfig(s *State) error {
	// Save backup of current state before clearing
	if s.Issue.Number != 0 {
		backupPath := filepath.Join(c.StateDir, "backup-state-"+strconv.Itoa(s.Issue.Number)+".json")
		data, err := os.ReadFile(filepath.Join(c.StateDir, "state.json"))
		if err == nil {
			if err := atomicBytes(backupPath, data); err != nil {
				return fmt.Errorf("backup failed: %w", err)
			}
		}
	}

	// Clear state issue and set to waiting
	s.Issue = Issue{}
	s.Phase = "waiting_for_start"
	s.Paused = false
	s.BlockedPhase = ""
	s.LastError = "Waiting for /begin <repo> [milestone] command"
	s.RecoveryPrompt = ""
	s.Attempts = map[string]int{}
	s.StageRuns = map[string]int{}
	s.CIReruns = map[string]int{}

	return nil
}

// validateModelsForPlatform rejects profiles that silently target a runtime
// absent on the running host. omlx without base_url is only meaningful on
// macOS (built-in MLX); elsewhere it must carry an explicit base_url.
// It takes the platform string (from detectPlatformFrom) so tests can
// exercise every host without depending on the build system.
func validateModelsForPlatform(models map[string]ModelProfile, platform string) error {
	if platform == "macos-arm64" || platform == "macos-amd64" {
		return nil
	}
	roles := make([]string, 0, len(models))
	for role := range models {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		p := models[role]
		if p.Provider == "omlx" && p.BaseURL == "" {
			return fmt.Errorf("models.%s: provider omlx without base_url is macOS-only; on this host set base_url to your remote OpenAI-compatible endpoint (e.g. your Mac Studio) or choose another provider", role)
		}
		// Fallback platform guard (issue #21, AC-2).
		if p.Fallback != nil {
			fb := *p.Fallback
			if fb.Provider == "omlx" && fb.BaseURL == "" {
				return fmt.Errorf("models.%s.fallback: provider omlx without base_url is macOS-only; on this host set base_url to your remote OpenAI-compatible endpoint or choose another provider", role)
			}
		}
	}
	return nil
}

// detectPlatform returns the detected platform based on the binary's target.
func detectPlatform() string {
	return detectPlatformFrom(runtime.GOOS, runtime.GOARCH)
}

// detectPlatformFrom is a pure helper that maps a GOOS/GOARCH pair to a
// platform string. It exists so tests can exercise every branch without
// depending on the host system.
func detectPlatformFrom(goos, goarch string) string {
	lower := strings.ToLower(goos)
	if strings.Contains(lower, "darwin") {
		arch := strings.ToLower(goarch)
		if strings.Contains(arch, "arm64") || strings.Contains(arch, "aarch64") {
			return "macos-arm64"
		}
		return "macos-amd64"
	}
	if strings.Contains(lower, "linux") {
		return "linux"
	}
	return "unknown"
}

// detectProvider detects and configures the provider based on platform and custom configuration.
func (c Config) DetectProvider(role string) (string, string, string) {
	// Provider always configurable by user, regardless of platform
	provider := c.Models[role].Provider
	if provider == "" {
		// Basic auto-detection if not specified
		p := detectPlatform()
		switch p {
		case "macos-arm64", "macos-amd64":
			provider = "omlx"
		default:
			provider = "ollama"
		}
	}

	// Base URL configurable
	baseURL := c.Models[role].BaseURL
	if baseURL == "" {
		// Default URL based on provider
		switch provider {
		case "omlx":
			baseURL = ""
		case "ollama":
			baseURL = "http://localhost:11434"
		case "openai", "openai-compatible":
			baseURL = "https://api.openai.com/v1"
		case "anthropic", "anthropic-compatible":
			baseURL = "https://api.anthropic.com/v1"
		default:
			baseURL = ""
		}
	}

	// API Key
	apiKey := c.Models[role].APIKey
	if apiKey == "" {
		// Try to get from environment variables
		switch provider {
		case "openai", "openai-compatible":
			apiKey = os.Getenv("OPENAI_API_KEY")
		case "anthropic", "anthropic-compatible":
			apiKey = os.Getenv("ANTHROPIC_API_KEY")
		}
	}

	return provider, baseURL, apiKey
}

type Issue struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	URL       string `json:"url"`
	State     string `json:"state"`
	Milestone struct {
		Title string `json:"title"`
	} `json:"milestone"`
}

type State struct {
	Issue Issue  `json:"issue"`
	Phase string `json:"phase"`
	// RunID is the durable, per-attempt run identifier set at beginIssue
	// (issue #19): recorded in handoff manifests so repeated attempts on the
	// same issue number are distinguishable in durable artifacts.
	RunID string `json:"run_id,omitempty"`
	// Repo and Milestone persist the target of a /begin so a supervisor
	// restarted with an empty configured repo resumes the same repository.
	Repo           string `json:"repo,omitempty"`
	Milestone      string `json:"milestone,omitempty"`
	Queue          []int  `json:"queue,omitempty"`
	NoWorkNotified bool   `json:"no_work_notified,omitempty"`
	BlockedPhase   string `json:"blocked_phase,omitempty"`
	// PendingClose is true when the investigation reported the issue's work
	// as already complete (STATUS: ALREADY_DONE) and the operator decision is
	// pending: /close (close the issue with an investigation comment) or
	// /reinvestigate [model number] (re-run the investigation, same or a
	// different model). It is additive: old state files load false.
	PendingClose   bool              `json:"pending_close,omitempty"`
	Attempts       map[string]int    `json:"attempts"`
	RoleModels     map[string]string `json:"role_models"`
	OverridesV2    bool              `json:"model_overrides_v2"`
	RecoveryPrompt string            `json:"recovery_prompt,omitempty"`
	LastError      string            `json:"last_error,omitempty"`
	PRNumber       int               `json:"pr_number,omitempty"`
	MergeRequested bool              `json:"merge_requested"`
	MergePolicy    string            `json:"merge_policy,omitempty"`
	ReviewRounds   int               `json:"review_rounds"`
	CIFixes        int               `json:"ci_fixes"`
	LocalFixes     int               `json:"local_fixes"`
	BaseSyncRounds int               `json:"base_sync_rounds"`
	// TriagedRepo names the repository the triage baseline was planned for;
	// a baseline from another repository is stale, because issue numbers are
	// per repository.
	TriagedRepo string `json:"triaged_repo,omitempty"`
	// TriagedSeen holds the open issue numbers the last full triage planned,
	// and TriagedOrder the order that covered them. The work loop re-runs the
	// LLM ordering only when the open set grows or the baseline is missing.
	TriagedSeen  []int `json:"triaged_seen,omitempty"`
	TriagedOrder []int `json:"triaged_order,omitempty"`
	// TriagedComplexity holds the validated PRELIMINARY per-issue
	// complexity/risk assessments from the latest triage (issue #124),
	// emitted by the same triage LLM call. Informational only: it never
	// gates ordering, skipping or closing, and the final implementation
	// assessment is recorded separately at planning (issue #125). Additive:
	// old state files load without the field.
	TriagedComplexity    map[int]ComplexityAssessment `json:"triaged_complexity,omitempty"`
	BaseBranch           string                       `json:"base_branch,omitempty"`
	ReviewedFingerprint  string                       `json:"reviewed_fingerprint,omitempty"`
	// ReviewedBaseSHA and ReviewedContentFingerprint decompose the reviewed
	// fingerprint (issue #206): the origin/<base> SHA and the content-only
	// hash the reviewed fingerprint was computed over. publish uses them to
	// tell a base-only move (a supported re-verification round) from real
	// content drift (a blocking gate). Additive: old state files load without
	// the fields and degrade to the pre-#206 gate behavior.
	ReviewedBaseSHA             string   `json:"reviewed_base_sha,omitempty"`
	ReviewedContentFingerprint  string   `json:"reviewed_content_fingerprint,omitempty"`
	// ReviewedPaths is the changed path set the reviewed fingerprint covers;
	// publish re-hashes exactly these paths against a moved base (issue #206).
	ReviewedPaths               []string `json:"reviewed_paths,omitempty"`
	// BranchBaseSHA is the origin/<base> SHA the issue branch was created
	// from (the fork point). After an upstream history rewrite the branch
	// shares no history with origin/<base>; the recorded fork lets the
	// supervisor replay only the issue's own commits onto the rewritten base
	// (git rebase --onto). Additive field.
	BranchBaseSHA         string `json:"branch_base_sha,omitempty"`
	PublishedFingerprint  string                       `json:"published_fingerprint,omitempty"`
	PublishedSHA         string                       `json:"published_sha,omitempty"`
	CIStartedAt          time.Time                    `json:"ci_started_at,omitempty"`
	StageRuns            map[string]int               `json:"stage_runs,omitempty"`
	CIReruns             map[string]int               `json:"ci_reruns,omitempty"`
	CIRerunAt            time.Time                    `json:"ci_rerun_at,omitempty"`
	// CIRunResetSHA is the published head for which the stuck-run replay
	// (cancel + rerun of a check IN_PROGRESS beyond the wait window) already
	// happened: one replay per head, then the wait window blocks again.
	CIRunResetSHA string `json:"ci_run_reset_sha,omitempty"`
	// RequiredCheckDispatches records the required-check contexts already
	// dispatched this issue run (issue #42: one dispatch per context).
	RequiredCheckDispatches map[string]time.Time `json:"required_check_dispatches,omitempty"`
	// RequiredCheckHealedForSHA records the PR head SHA for which the base
	// ruleset rewrite already happened (issue #42: one rewrite per head).
	RequiredCheckHealedForSHA string `json:"required_check_healed_for_sha,omitempty"`
	Paused                    bool   `json:"paused"`
	// Remote outage tracking (issue #6): persisted waiting state so a
	// supervisor restart keeps the outage episode (original start, backoff
	// schedule, notification dedup) alive across process restarts.
	// Additive fields: old state files load with zero values, no migration.
	RemoteOutageSince  time.Time `json:"remote_outage_since,omitempty"`
	RemoteHost         string    `json:"remote_host,omitempty"` // host:port only — never a key
	RemoteProbeCount   int       `json:"remote_probe_count,omitempty"`
	RemoteBackoffUntil time.Time `json:"remote_backoff_until,omitempty"`
	RemoteNotified     bool      `json:"remote_notified,omitempty"` // offline-transition dedup flag
	RemoteReminderAt   time.Time `json:"remote_reminder_at,omitempty"`
	// OOMCount is the separate bounded counter for provider OOM/context
	// failures (issue #6): distinct from Attempts, which counts code-fix retries.
	OOMCount int `json:"oom_count,omitempty"`
	// Escalations holds the durable per-role escalation records (issue
	// #113): attempts, current escalated model, last reason and recorded
	// incremental spend. Additive omitempty: old state files load nil.
	Escalations map[string]*EscalationRecord `json:"escalations,omitempty"`
	// Reporting state (issue #114), all additive omitempty: old state files
	// load zero values with no migration.
	// LastDailySummary is the yyyy-mm-dd key (in the configured timezone)
	// of the daily summary already delivered — restart-safe dedup.
	LastDailySummary string `json:"last_daily_summary,omitempty"`
	// MergedCount is the lifetime count of confirmed squash merges for
	// cost-per-successful-merge reporting (never reset).
	MergedCount int `json:"merge_count,omitempty"`
	// BudgetAlerts dedupes threshold/exhaustion alerts per
	// "<provider>:<period-key>:<cap>" episode.
	BudgetAlerts map[string]bool `json:"budget_alerts,omitempty"`
	// CloudDisabled is the durable project-scoped /cloud off override
	// (issue #114); CloudToggledAt audits when it last changed.
	CloudDisabled   bool      `json:"cloud_disabled,omitempty"`
	CloudToggledAt  time.Time `json:"cloud_toggled_at,omitempty"`
	CloudToggleNote string    `json:"cloud_toggle_note,omitempty"`
	// LastRoutedProvider dedupes provider-switch notifications (issue #114):
	// one notification per actual routing transition.
	LastRoutedProvider string `json:"last_routed_provider,omitempty"`
	// ResearchRequired is true when the investigation reported
	// STATUS: RESEARCH_REQUIRED (issue #64): the task depends on external
	// contracts that must be verified through native web research. The
	// publish gate blocks publication while the run has no loadable
	// research evidence. Additive omitempty: old state files load false.
	ResearchRequired bool `json:"research_required,omitempty"`
	// ResearchDegraded is true while an optional-research provider failure
	// episode is in effect (issue #64): handoffs record the explicit
	// "degraded" research status. Reset on the recovery transition.
	ResearchDegraded bool `json:"research_degraded,omitempty"`
	// ResearchAlertNotified/ResearchAlertSince persist the provider-failure
	// alert episode dedup (issue #64): one Telegram failure message per
	// episode, reset on recovery, restart-safe like the remote-outage flags.
	ResearchAlertNotified bool      `json:"research_alert_notified,omitempty"`
	ResearchAlertSince    time.Time `json:"research_alert_since,omitempty"`
	ChatMode              bool      `json:"chat_mode"`
	ChatHistory           []string  `json:"chat_history,omitempty"`
	TelegramOffset        int64     `json:"telegram_offset"`
	UpdatedAt             time.Time `json:"updated_at"`
}

func DefaultState(cfg Config) State {
	return State{Phase: "idle", Attempts: map[string]int{}, StageRuns: map[string]int{}, CIReruns: map[string]int{}, RequiredCheckDispatches: map[string]time.Time{}, RoleModels: map[string]string{}, OverridesV2: true}
}

func LoadState(path string, cfg Config) (State, error) {
	s := DefaultState(cfg)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err = json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	if s.Attempts == nil {
		s.Attempts = map[string]int{}
	}
	if s.RoleModels == nil {
		s.RoleModels = map[string]string{}
	}
	if s.StageRuns == nil {
		s.StageRuns = map[string]int{}
	}
	if s.CIReruns == nil {
		s.CIReruns = map[string]int{}
	}
	if s.RequiredCheckDispatches == nil {
		s.RequiredCheckDispatches = map[string]time.Time{}
	}
	if s.Issue.Number > 0 && s.MergePolicy != "auto" && s.MergePolicy != "manual" {
		return s, errors.New("saved run lacks an explicit immutable merge_policy; refuse to infer merge authority during upgrade")
	}
	if !s.OverridesV2 {
		// v1 stored defaults as if they were overrides. Release those pinned
		// values so the YAML becomes authoritative after migration.
		s.RoleModels = map[string]string{}
		s.OverridesV2 = true
	}
	for role, model := range s.RoleModels {
		if _, exists := cfg.Models[role]; !exists {
			return s, fmt.Errorf("saved override for unknown role %q", role)
		}
		if !cfg.ModelAllowed(model) {
			return s, fmt.Errorf("saved model %q is no longer allowed", model)
		}
	}
	return s, nil
}

// atomicJSON prevents partial state files if the process is interrupted during writes.
func atomicJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return atomicBytes(path, data)
}

func atomicBytes(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ModelEscalation configures the bounded escalation chain for a role
// (issue #113). Presence of a non-empty Chain is the opt-in; everything
// else disables escalation.
type ModelEscalation struct {
	// Chain is the ordered list of stronger model ids to promote to.
	// Entry N applies to escalation attempt N (clamped to the last entry).
	// Legacy roles: every entry must be in allowed_models. Roles with a
	// candidate list: entries must appear among the candidates.
	Chain []string `yaml:"chain"`
	// MaxAttempts bounds escalated sessions per issue per role (0 = 2).
	MaxAttempts int `yaml:"max_attempts"`
	// MaxIncrementalUSD caps the recorded incremental spend of escalated
	// sessions (0 = no USD cap; the attempt bound still applies).
	MaxIncrementalUSD float64 `yaml:"max_incremental_usd"`
	// MinFailures is the deterministic trigger threshold for repeated
	// failures/review rounds (0 = 2). Context exhaustion always triggers
	// after one episode.
	MinFailures int `yaml:"min_failures"`
}

// BlockDiagnosisConfig is the opt-in automatic block diagnosis: a blocked
// stage is handed to the chat model, which classifies the failure
// (code/infrastructure/configuration/unknown), explains it to the operator
// and opens the diagnostic chat for follow-up. Disabled by default: zero
// value => byte-identical blocked notifications.
type BlockDiagnosisConfig struct {
	// Enabled turns the feature on.
	Enabled bool `yaml:"enabled"`
	// Stages restricts the diagnosis to these pipeline phases (for example
	// [local_verify, ci]). Empty = every stage that can block. An unknown
	// stage name rejects the whole config at load time, so a typo can never
	// silently disable the diagnosis.
	Stages []string `yaml:"stages"`
}

// ChatAgentConfig is the opt-in for the agent chat mode (issue #218).
type ChatAgentConfig struct {
	// Enabled turns the feature on.
	Enabled bool `yaml:"enabled"`
}

// validateBlockDiagnosis enforces the load-time rules for the block
// diagnosis opt-in: every configured stage must be a real pipeline stage
// (triage included). Validated even when the feature is disabled so a typo
// can never silently disable the diagnosis when it is switched on.
func validateBlockDiagnosis(cfg Config) error {
	known := map[string]bool{"triage": true}
	for _, stage := range deliveryStages {
		known[stage] = true
	}
	for _, stage := range cfg.BlockDiagnosis.Stages {
		if !known[stage] {
			return fmt.Errorf("block_diagnosis.stages: unknown stage %q (valid: triage, %s)", stage, strings.Join(deliveryStages, ", "))
		}
	}
	return nil
}

// ReportsConfig configures the opt-in reporting features (issue #114).
type ReportsConfig struct {
	// DailySummary is the opt-in daily usage/budget summary.
	DailySummary DailySummaryConfig `yaml:"daily_summary"`
}

// DailySummaryConfig is one scheduled daily summary. Disabled by default:
// local-only operation never sends scheduled messages.
type DailySummaryConfig struct {
	Enabled bool `yaml:"enabled"`
	// Time is the local HH:MM delivery time in Timezone (24h).
	Time string `yaml:"time"`
	// Timezone is an IANA zone (e.g. Europe/Madrid); DST transitions are
	// handled by the zone database. Empty with Enabled=false is fine.
	Timezone string `yaml:"timezone"`
}
