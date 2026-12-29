package autopilot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func command(ctx context.Context, dir, name string, args ...string) (string, error) {
	out, _, err := commandCapped(ctx, dir, name, 2<<20, args...)
	return out, err
}

// commandWithEnv runs a command with an explicit environment (managed Pi
// variables) instead of the inherited one.
func commandWithEnv(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		c.Dir = dir
	}
	if env != nil {
		c.Env = env
	}
	stdout, stderr := &limitedBuffer{limit: 2 << 20}, &limitedBuffer{limit: 2 << 20}
	c.Stdout = stdout
	c.Stderr = stderr
	if err := c.Run(); err != nil {
		return stdout.String(), commandErrorText(name, args, err, stderr.String())
	}
	return stdout.String(), nil
}

// commandCapped runs a command and captures stdout up to limit bytes. The
// returned truncated flag lets callers distinguish complete output from a
// capped capture instead of silently reviewing partial data.
func commandCapped(ctx context.Context, dir, name string, limit int, args ...string) (string, bool, error) {
	c := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		c.Dir = dir
	}
	stdout, stderr := &limitedBuffer{limit: limit}, &limitedBuffer{limit: 2 << 20}
	c.Stdout = stdout
	c.Stderr = stderr
	runErr := c.Run()
	if runErr != nil {
		return stdout.String(), stdout.hit, commandErrorText(name, args, runErr, stderr.String())
	}
	return stdout.String(), stdout.hit, nil
}

// commandFull captures the complete stdout of a command (bounded at 64 MiB)
// for callers whose output legitimately exceeds the 2 MiB cap of command,
// such as a git diff over a multi-megabyte generated file. A hit limit is
// reported as truncation so the caller fails loudly.
func commandFull(ctx context.Context, dir, name string, args ...string) (string, bool, error) {
	return commandCapped(ctx, dir, name, 64<<20, args...)
}

// Prevent a noisy test command from exhausting the controller's own memory.
type limitedBuffer struct {
	data  bytes.Buffer
	limit int
	hit   bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.data.Len() < b.limit {
		keep := b.limit - b.data.Len()
		if len(p) < keep {
			keep = len(p)
		}
		_, _ = b.data.Write(p[:keep])
	} else {
		b.hit = true
	}
	return n, nil
}

func (b *limitedBuffer) String() string { return b.data.String() }

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "... [truncated]"
}

// maxArgInlineBytes is the per-argument threshold above which the failure
// formatter elides the argument instead of inlining it (issue #205): the
// publish stage passes multi-kilobyte model-generated bodies as single argv
// elements, and inlining them buried the actionable stderr of the failure.
const maxArgInlineBytes = 256

// maxErrorStderrBytes caps the stderr carried in a failed-command error.
// The old 1200-byte cap existed to protect against stdout floods, not
// stderr; issue #205 raised it so a real tool diagnosis (gh GraphQL errors,
// git fatal messages) survives into last_error, service logs and Telegram.
const maxErrorStderrBytes = 8192

// elideCommand renders a command line for error messages: any argument
// longer than maxArgInlineBytes is replaced with an "<arg: N bytes>"
// summary so huge payloads (PR bodies, file contents) never dominate the
// recorded error.
func elideCommand(name string, args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		if len(a) > maxArgInlineBytes {
			parts[i] = "<arg: " + strconv.Itoa(len(a)) + " bytes>"
		} else {
			parts[i] = a
		}
	}
	return name + " " + strings.Join(parts, " ")
}

// commandErrorText formats a failed command error with the tool's stderr
// FIRST and the elided command line last (issue #205). The supervisor
// truncates last_error to ~1.8KB, so the old ordering (full argv, then
// stderr) cut the only actionable part — the tool's stderr — before it was
// ever stored. Shape: "name: exit status N: <stderr> | cmd: name <elided args>".
func commandErrorText(name string, args []string, runErr error, stderr string) error {
	return fmt.Errorf("%s: %w: %s | cmd: %s", name, runErr, truncate(stderr, maxErrorStderrBytes), elideCommand(name, args))
}

var memoryErrors = regexp.MustCompile(`(?i)(out.of.memory|\boom\b|memory pressure|memory.guard|prefill.would|prefill.limit|cannot allocate memory|metal allocation|kv.cache|context.length|context.window|context.size|too.many.tokens|maximum.context|token.limit|failed.to.compact|compaction.failed|prefill.guard|exceeds.*context|length.*exceeded)`)

// ClassifyFailure inspects failure text and returns a failure kind. This
// regex is the seam to extend when a new Pi/provider error signature for a
// real connection or memory failure appears: unknown text classifies as
// "execution", which keeps today's retry→block behavior (a stage can fail
// but cannot stall forever).
func ClassifyFailure(s string) string {
	if memoryErrors.MatchString(s) {
		return "memory/context"
	}
	if strings.Contains(strings.ToLower(s), "signal: killed") {
		return "process-killed (possible OOM)"
	}
	transient := regexp.MustCompile(`(?i)(timeout|timed.out|fetch.failed|ECONNREFUSED|EHOSTUNREACH|ECONNRESET|connection.reset|connection.refused|503|502|504|429|overloaded|socket.hang.up)`)
	if transient.MatchString(s) {
		return "connection/transient"
	}
	return "execution"
}

type messageBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// loopTurnKey is the loop-detection key of one assistant turn: its text plus
// the name and arguments of every tool call. A repeating preamble over
// different reads produces different keys (progress); a turn is part of a
// loop when turnCycle finds its fixed sequence repeating. A text-less,
// call-less turn has an empty key and never counts.
func loopTurnKey(text string, blocks []messageBlock) string {
	key := text
	for _, b := range blocks {
		if b.Type == "toolCall" {
			key += "\x00" + b.Name + " " + string(b.Arguments)
		}
	}
	if key == "" {
		return ""
	}
	return key
}

// turnCycle reports a fixed repetition inside the recent turn keys: the
// smallest period p (1..4) for which the last max(8, 3*p) keys all repeat
// with period p. p=1 is the identical action repeated 8 consecutive times;
// p=2..4 catches cycles such as three different greps repeating in order,
// which a consecutive-identical counter keeps resetting on. A window shorter
// than the requirement yields no match, so a short session never trips the
// detector.
func turnCycle(recent []string) (period, window int) {
	for p := 1; p <= 4; p++ {
		w := 8
		if 3*p > w {
			w = 3 * p
		}
		if len(recent) < w {
			continue
		}
		start := len(recent) - w
		cycle := true
		for i := start + p; i < len(recent); i++ {
			if recent[i] != recent[i-p] {
				cycle = false
				break
			}
		}
		if cycle {
			return p, w
		}
	}
	return 0, 0
}

type piEvent struct {
	Type         string          `json:"type"`
	Aborted      bool            `json:"aborted"`
	ErrorMessage string          `json:"errorMessage"`
	FinalError   string          `json:"finalError"`
	Success      *bool           `json:"success"`
	ToolName     string          `json:"toolName"`
	Args         json.RawMessage `json:"args"`
	Result       struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Message struct {
		Role       string         `json:"role"`
		StopReason string         `json:"stopReason"`
		Error      string         `json:"errorMessage"`
		Content    []messageBlock `json:"content"`
		// Usage is the provider token-usage block (issue #108). Nil = the
		// provider reported no usage: captured as explicit unknown.
		Usage *piUsage `json:"usage"`
		// ID identifies the message; used to deduplicate repeated usage
		// reports of the same request.
		ID string `json:"id"`
	} `json:"message"`
}

type PiResult struct {
	// Text is the last assistant message: the stage's answer.
	Text string
	// FullText is every assistant text block of the session in order:
	// the complete record a stage produced across its tool turns.
	FullText    string
	Err         error
	FailureKind string
	LogPath     string
}

// RunPi consumes JSONL continuously, including during large tool outputs. A run is
// successful only after agent_settled, not merely agent_end (which can retry).
// evidencePath (issue #63): when non-empty AND the role is granted
// web_research, the per-session sidecar persists bounded research evidence
// to this attempt artifact (the supervisor computes it under
// attempts/<phase>/); "" disables persistence (pre-#63 behavior).
// alerts (issue #64): the per-session provider-failure alert notifier wired
// into the research sidecar (episode-deduplicated Telegram alerts); nil
// disables alerts (pre-#64 behavior).
func RunPi(parent context.Context, cfg Config, cwd, role, provider, model, thinking, prompt, logPath, evidencePath string, alerts *researchFailureAlerts, readOnly bool) PiResult {
	result := PiResult{LogPath: logPath}
	// Budget admission (issues #108-#110): known tariff AND healthy ledger
	// AND every applicable cap, atomically — a denied admission is NEVER
	// transmitted. A ledger failure blocks new paid work; local-only
	// inference never reaches this path.
	cloudReservation, admitErr := cloudAdmit(cfg, provider, model, role, cfg.IssueNumber)
	if admitErr != nil {
		result.Err = admitErr
		result.FailureKind = "execution"
		return result
	}
	// Context profile admission (issue #137, opt-in): the char-estimated
	// prompt plus the output/reasoning reserves must fit the resolved hard
	// limit, or the request is refused BEFORE any process is spawned —
	// oversized input is never transmitted and required quality is never
	// silently lowered. The target is an optimization goal: exceeding it
	// logs a warning, never fails the stage. Disabled = zero cost here.
	if cfg.ContextProfiles.Enabled {
		budget, _, profileErr := ResolveContextProfile(cfg, ContextClassForProvider(cfg, provider), "", "")
		if profileErr != nil {
			result.Err = fmt.Errorf("context profile error: %w", profileErr)
			result.FailureKind = "execution"
			return result
		}
		est := estimateTokens(int64(len(prompt)))
		if err := AdmitContextBudget(budget, est); err != nil {
			result.Err = fmt.Errorf("context profile refused the %s request: %w", role, err)
			result.FailureKind = "execution"
			return result
		}
		if budget.TargetInputTokens > 0 && est > budget.TargetInputTokens {
			log.Printf("[pi %s] context profile target exceeded: estimated input %d > target %d (optimization goal, not a limit)", role, est, budget.TargetInputTokens)
		}
	}
	// Adaptive compaction policy (issue #141, opt-in): evaluate the policy
	// at the request boundary and record EVERY decision in the compaction
	// ledger (failures included — #108/#110 accounting discipline). With
	// --no-session ephemeral runs Pi's in-run overflow recovery stays the
	// only in-flight fallback; the ledger makes compaction cost bounded,
	// observable and storm-free. Disabled = zero cost here.
	if cfg.CompactionPolicy.Enabled {
		budget, _, profileErr := ResolveContextProfile(cfg, ContextClassForProvider(cfg, provider), "", "")
		if profileErr == nil {
			est := estimateTokens(int64(len(prompt)))
			dec := EvaluateCompactionPolicy(CompactionEvaluationInput{
				Role: role, Provider: provider, Class: ContextClassForProvider(cfg, provider),
				Budget: budget, EstInputTokens: est, Now: time.Now().UTC(),
				Config: cfg.CompactionPolicy,
			})
			_ = RecordCompactionEvent(cfg, CompactionLedgerRecord{
				Timestamp: time.Now().UTC(), Role: role, Provider: provider,
				Class: ContextClassForProvider(cfg, provider), Action: string(dec.Action),
				Rationale: dec.Rationale, Attempted: dec.Action == CompactionCompactNow,
				EstInput: dec.EstInputTokens, HardLimit: dec.HardLimitTokens, UsageKnown: false,
			})
		}
	}
	var cloudLedger *CostLedger
	if cloudReservation.ID != "" {
		if l, err := OpenCostLedger(cfg); err == nil {
			cloudLedger = l
		} else {
			log.Printf("ledger: cannot open (%v); paid accounting degraded", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		result.Err = err
		return result
	}
	sess, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		result.Err = err
		return result
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(parent, time.Duration(cfg.StageTimeoutMinutes)*time.Minute)
	defer cancel()
	// Disable globally installed extensions/MCP to avoid plan-mode state bleed and
	// unexpected write-capable tools in the read-only reviewer/chat sessions.
	// --no-approve: never honor trust-gated project-local config from an
	// untrusted worktree (defense in depth for every session).
	args := []string{"--mode", "json", "--no-session", "--no-extensions", "--no-mcp", "--no-skills", "--no-prompt-templates", "--no-approve", "--provider", provider, "--model", model, "--thinking", thinking}
	// Tool allowlist: builtins only, plus exactly one extension tool for
	// allowlisted web-search roles (issue #7). A plain --tools list replaces
	// the whole selection, so extra tools a loaded extension registers are
	// never declared to the model.
	tools := "read,grep,find,ls"
	if !readOnly {
		tools = "read,grep,find,ls,bash,edit,write"
	}
	// Phase tool policy (issue #138, opt-in): intersect the caller's
	// allowlist with the declarative phase tool set — safe by construction:
	// a read-only caller is never widened, a known role keeps its current
	// effective set, unknown roles keep the legacy list. Default off:
	// untouched.
	if cfg.PromptOptimization.Enabled {
		tools = ResolvePhaseTools(role, tools)
	}
	// Extension entries and data-only directives for roles granted an
	// extension tool (issue #7 web_search, issue #49 web_research). A plain
	// --tools list replaces the whole selection, so extra tools a loaded
	// extension registers are never declared to the model.
	var extEntries []string
	var untrustedDirectives []string
	var researchSidecar *webResearchSidecar
	if cfg.WebSearchRoleAllowed(role) {
		// Fail closed: the pinned extension must be installed and hash-
		// verified before the session starts (runStageIn pre-flight re-syncs
		// it). Never silently degrade an allowlisted role to extension-free.
		entry, err := webSearchEntry(cfg)
		if err != nil {
			result.Err = fmt.Errorf("web search extension unavailable for role %s: %w", role, err)
			result.FailureKind = "execution"
			return result
		}
		tools += "," + webSearchToolName
		extEntries = append(extEntries, entry)
		untrustedDirectives = append(untrustedDirectives, webSearchUntrustedDirective)
	}
	if cfg.WebResearchRoleAllowed(role) {
		// Fail closed (issue #49, AC-3): the supervisor-generated entry must
		// exist and hash-verify; the loopback-only sidecar must be up before
		// the session starts (runStageIn pre-flight re-syncs the entry).
		entry, err := webResearchEntry(cfg)
		if err != nil {
			result.Err = fmt.Errorf("web research extension unavailable for role %s: %w", role, err)
			result.FailureKind = "execution"
			return result
		}
		// Evidence persistence (issue #63): the recorder collects bounded
		// source records in memory and flushes on sidecar shutdown (every
		// exit path); operator secret values are redacted before the write.
		var evidence *researchEvidenceRecorder
		if evidencePath != "" {
			secrets := collectCheckSecrets(cfg, os.Getenv("TELEGRAM_BOT_TOKEN"))
			evidence = newResearchEvidenceRecorder(role, evidencePath, secrets, nil)
		}
		sc, err := startWebResearchSidecar(cfg, evidence, alerts)
		if err != nil {
			result.Err = fmt.Errorf("web research sidecar unavailable for role %s: %w", role, err)
			result.FailureKind = "execution"
			return result
		}
		researchSidecar = sc
		defer sc.shutdown()
		tools += ",web_research"
		extEntries = append(extEntries, entry)
		untrustedDirectives = append(untrustedDirectives, webResearchUntrustedDirective)
	}
	for _, entry := range extEntries {
		args = append(args, "-e", entry)
	}
	if len(untrustedDirectives) > 0 {
		args = append(args, "--append-system-prompt", strings.Join(untrustedDirectives, "\n"))
	}
	args = append(args, "--tools", tools)
	args = append(args, "--", prompt)
	log.Printf("Pi session starting: role=%s provider=%s model=%s thinking=%s (log: %s)", role, provider, model, thinking, logPath)
	c := exec.CommandContext(ctx, "pi", args...)
	c.Dir = cwd
	// Run against the managed agent/session directories from config.yaml; the
	// user's global ~/.pi/agent is never touched. Managed variables win over
	// inherited environment values.
	c.Env = piChildEnv(cfg)
	// Native web research (issue #49): the generated entry reaches the
	// supervisor sidecar through per-session loopback env vars only — a
	// fresh random bearer token per session, never argv, disk, or logs.
	if researchSidecar != nil {
		c.Env = append(c.Env,
			"PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL="+researchSidecar.url,
			"PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN="+researchSidecar.token,
		)
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		result.Err = err
		return result
	}
	stderr, err := c.StderrPipe()
	if err != nil {
		result.Err = err
		return result
	}
	if err := c.Start(); err != nil {
		result.Err = err
		return result
	}
	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	// Usage accounting (issue #108): capture the per-request usage blocks the
	// stream reports and persist them at session end (every exit path, dedup
	// by message ID or record fingerprint; failures are still counted).
	usage := newUsageCollector(cfg, role, provider, model, strings.TrimSuffix(filepath.Base(logPath), ".log"))
	// Source attribution (issue #136, opt-in): measures the serialized stage
	// prompt, tool-output bytes/reads and conversation growth at this trusted
	// boundary and reconciles them against the provider-reported usage the
	// SAME stream reports. Default off: the collector is nil and every hook
	// below is a no-op — behavior is byte-identical without the flag.
	attribution := newAttributionCollector(cfg, role, provider, model,
		strings.TrimSuffix(filepath.Base(logPath), ".log"), int64(len(prompt)))
	var mu sync.Mutex
	var stderrBuf bytes.Buffer
	var fullText strings.Builder
	var finalError string
	var stopReason string
	var sawSettled bool
	var wasAborted bool
	var readErr error
	var loopDetected atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		reader := bufio.NewReader(stdout)
		var recentTurns []string
		abortLoop := func(desc string) {
			if !loopDetected.Load() {
				loopDetected.Store(true)
				log.Printf("[pi %s] repetition loop detected (%s); aborting session", role, desc)
				cancel()
			}
		}
		for {
			line, e := reader.ReadBytes('\n')
			if len(line) > 0 {
				lastProgress.Store(time.Now().UnixNano())
				_, _ = sess.Write(line)
				var event piEvent
				if json.Unmarshal(bytes.TrimSpace(line), &event) == nil {
					switch event.Type {
					case "tool_execution_start":
						log.Printf("[pi %s] -> tool %s %s", role, event.ToolName, truncate(strings.ReplaceAll(string(event.Args), "\n", " "), 140))
					case "tool_execution_end":
						n := 0
						for _, block := range event.Result.Content {
							n += len(block.Text)
						}
						attribution.addNote("tool", n) // counts bytes, never stores them
						log.Printf("[pi %s] <- tool %s finished (%d bytes)", role, event.ToolName, n)
					case "message_end":
						if event.Message.Role == "assistant" {
							if event.Message.Usage != nil {
								usage.add(event.Message.ID, event.Message.Usage)
							}
							attribution.add(event.Message.ID, event.Message.Usage)
							stopReason = event.Message.StopReason
							if event.Message.Error != "" {
								finalError = event.Message.Error
							}
							for _, block := range event.Message.Content {
								if block.Type == "text" && block.Text != "" {
									result.Text = block.Text
									fullText.WriteString(block.Text)
									fullText.WriteString("\n")
									attribution.addNote("conversation", len(block.Text)+1)
								}
							}
							if result.Text != "" {
								log.Printf("[pi %s] assistant: %s", role, truncate(strings.ReplaceAll(result.Text, "\n", " "), 160))
							}
							// A loop is a repeated ACTION SEQUENCE: the same text plus the
							// same tool calls, repeated one by one (identical turns) or as
							// a fixed cycle of up to 4 turns (different reads repeating in
							// order). Repeating a preamble sentence across different reads
							// is normal batching, not a loop; a bare thinking-only turn
							// carries no key and never counts.
							action := loopTurnKey(result.Text, event.Message.Content)
							if action != "" {
								recentTurns = append(recentTurns, action)
								if len(recentTurns) > 12 {
									recentTurns = recentTurns[len(recentTurns)-12:]
								}
								if p, w := turnCycle(recentTurns); p != 0 {
									abortLoop(fmt.Sprintf("%d assistant turns repeating with period %d", w, p))
								}
							}
						}
					case "compaction_end":
						attribution.addNote("compaction", 0)
						if event.ErrorMessage != "" {
							finalError = event.ErrorMessage
						}
					case "auto_retry_end":
						attribution.addNote("retry", 0)
						if event.Success != nil && !*event.Success {
							finalError = event.FinalError
						}
					case "agent_settled":
						sawSettled, wasAborted = true, event.Aborted
					}
				}
			}
			if e != nil {
				// file already closed is expected when process exits cleanly after emitting events;
				// io.EOF is the normal stream end once the child closes the write side of the pipe.
				if errors.Is(e, io.EOF) || strings.Contains(e.Error(), "file already closed") {
					return
				}
				readErr = e
				return
			}
		}
	}()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		r := bufio.NewReader(stderr)
		for {
			line, e := r.ReadBytes('\n')
			if len(line) > 0 {
				lastProgress.Store(time.Now().UnixNano())
				mu.Lock()
				if stderrBuf.Len() < 16000 {
					stderrBuf.Write(line)
				}
				mu.Unlock()
			}
			if e != nil {
				return
			}
		}
	}()
	idleExceeded := false
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, lastProgress.Load())) > time.Duration(cfg.IdleTimeoutMinutes)*time.Minute {
					idleExceeded = true
					cancel()
					return
				}
			}
		}
	}()
	// Drain the pipes BEFORE Wait: os/exec's Wait closes the parent ends of
	// StdoutPipe/StderrPipe as soon as the child exits, discarding stream data
	// the reader goroutines have not consumed yet. Under CI load that lost the
	// agent_settled event ("Pi ended without a successful agent_settled event")
	// and stderr text (failures misclassified as "execution"). A pipe only
	// returns EOF after the child exits and its write ends close, so draining
	// to EOF guarantees a complete stream. If the context is already done
	// (timeout, cancel, loop abort) the session is failing anyway: Wait below
	// returns and its pipe close unblocks the readers.
	if ctx.Err() == nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	if ctx.Err() == nil {
		select {
		case <-stderrDone:
		case <-ctx.Done():
		}
	}
	waitErr := c.Wait()
	<-done
	<-stderrDone
	<-monitorDone
	result.FullText = fullText.String()
	mu.Lock()
	stderrText := stderrBuf.String()
	mu.Unlock()
	if loopDetected.Load() {
		result.Err = fmt.Errorf("repetition loop detected: the assistant repeated a fixed sequence of turns; session aborted (log: %s)", logPath)
	} else if idleExceeded {
		result.Err = errors.New("Pi did not emit output within the idle timeout")
	} else if ctx.Err() != nil {
		result.Err = fmt.Errorf("Pi stopped: %w", ctx.Err())
	} else if waitErr != nil {
		result.Err = fmt.Errorf("Pi process failed: %w", waitErr)
	} else if readErr != nil {
		result.Err = fmt.Errorf("Pi JSON stream failed: %w", readErr)
	} else if !sawSettled || wasAborted {
		result.Err = errors.New("Pi ended without a successful agent_settled event")
	} else if stopReason == "error" || stopReason == "aborted" {
		result.Err = errors.New("Pi final assistant message reported a failure")
	} else if stopReason == "length" {
		// A final message cut off at the output token limit is incomplete
		// stage output; accepting it would let a truncated report or a
		// missing required marker pass as a finished stage.
		// Deterministic execution kind (issue #22): truncation is not an OOM
		// signal. Assigning the kind here stops the post-chain
		// ClassifyFailure from running on this message: the memory/context
		// regex matches "output token limit" and would misroute the stage to
		// the OOM counter (which only a manual /retry resets).
		result.FailureKind = "execution"
		result.Err = errors.New("Pi final assistant message was cut off at the output token limit (stopReason=length); the stage output is incomplete")
	} else if strings.TrimSpace(result.Text) == "" {
		result.Err = errors.New("Pi returned no final assistant text")
	}
	if result.Err != nil {
		kind := result.FailureKind
		if kind == "" {
			kind = ClassifyFailure(result.Err.Error() + " " + stderrText + " " + finalError)
		}
		result.FailureKind = kind
		result.Err = fmt.Errorf("%w (%s): %s", result.Err, result.FailureKind, truncate(stderrText+" "+finalError, 1300))
	}
	// Usage accounting (issue #108): persist the counted requests on every
	// exit path — successful, failed and cancelled. A session that spent
	// tokens without reporting usage records explicit unknown usage, never
	// zero-free. Accounting failures never destabilize the stage.
	usageRecords := usage.finalize(result.Err != nil, result.Err != nil && result.FullText != "")
	RecordAll(cfg, usageRecords)
	// Attribution persistence (issue #136): same every-exit-path contract as
	// usage accounting — failed and cancelled sessions get explicit records
	// (unknown usage stays unknown, never zero). No-op when the flag is off.
	RecordAttribution(cfg, attribution.finalize(result.Err != nil, result.Err != nil && result.FullText != ""))
	// Prefix-cache fingerprinting (issue #142): digest-only prefix segments
	// plus cached/uncached token counts from the usage ledger, on every exit
	// path. Never raw prompt content; no-op when the flag is off.
	if cfg.PrefixCache.Enabled {
		_, segs := FingerprintPrefixSegments(PrefixSegmentInput{
			ProjectScope:   cfg.StateDir,
			Provider:       provider,
			Model:          model,
			Tools:          tools,
			PromptTemplate: SplitStablePrompt(prompt),
		})
		var uncached, read, write int64
		for _, r := range usageRecords {
			if !r.UsageKnown {
				continue // unknown usage stays unknown, never fabricated
			}
			uncached += r.Tokens.Input
			read += r.Tokens.CachedInputRead
			write += r.Tokens.CachedInputWrite
		}
		reason := ""
		if prior, err := LoadPrefixCacheRecords(cfg); err == nil {
			for i := len(prior) - 1; i >= 0; i-- {
				if prior[i].ScopeKey == scopeKeyForPrefixCache(cfg, provider, model) {
					reason = PrefixInvalidationReason(prior[i].Segments, segs)
					break
				}
			}
		}
		RecordPrefixCacheEvent(cfg, PrefixCacheRecord{
			Time:             nowPrefixCacheTime().Format(time.RFC3339),
			Role:             role,
			Provider:         provider,
			Model:            model,
			ScopeKey:         scopeKeyForPrefixCache(cfg, provider, model),
			Invalidation:     reason,
			Segments:         segs,
			UncachedInput:    uncached,
			CachedInputRead:  read,
			CachedInputWrite: write,
		})
	}
	// Ledger settlement (issue #109): book the session's spend against the
	// pre-flight reservation on every exit path. Failed sessions with no
	// reported usage settle their hold as an uncertain (conservative) charge.
	if cloudLedger != nil {
		if err := settleSession(cloudLedger, cfg, cloudReservation, usageRecords, result.Err != nil); err != nil {
			log.Printf("ledger: settlement failed (%v) — the request stays reserved (outstanding) until reconciled", err)
		}
	}
	return result
}
