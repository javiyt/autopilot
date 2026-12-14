package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// The deterministic verification core (issue #8). Every function here is pure
// or depends only on the checkout on disk, so the whole path that replaces an
// LLM call for a resolvable repository is unit-testable without a model.

// checkResult is the result of executing a single verification check. Output is
// captured (bounded) and is what gets stored in the evidence log; the caller
// redacts secrets before storing. ExitCode is 0 on success; a non-zero code
// marks a real failure. TimedOut records whether the bounded context expired
// (the process was killed), which is recorded distinctly from an exit-code
// failure so the evidence never conflates the two.
//
// Blocked records the architecture-mismatch case (issue #9, AC-3): a check
// constrained to an arch the host cannot run natively is never executed. It is
// recorded as a non-zero, cause-labeled BLOCKED outcome so a missing/silent
// skip is indistinguishable from failure — the gate fails unless a remote
// runner satisfies the same check for the exact commit. Blocked checks carry
// ExitCode 125 (the same non-zero sentinel as a launch failure) and a bounded
// cause string, never an empty pass.
type checkResult struct {
	Output   string
	ExitCode int
	TimedOut bool
	// Blocked is true when the check was constrained to an arch the host
	// cannot run natively and was therefore not executed. Cause holds the
	// reason ("arch-mismatch").
	Blocked bool
	Cause   string
}

// archBlockedCheck records a check the host could not run natively because of
// an architecture constraint: the command and its declared arch. It is the unit
// of remote-check satisfaction (issue #9, AC-2/AC-3/AC-6).
type archBlockedCheck struct {
	Cmd  string
	Arch string
}

// archBlockedResult builds the deterministic, non-zero BLOCKED outcome for a
// check whose architecture constraint the host cannot satisfy natively (issue
// #9, AC-3). It is never executed: the outcome carries a bounded cause and the
// non-zero sentinel 125 so the gate fails loudly. The evidence text is
// self-contained (no external state) and names the required vs. host arch.
func archBlockedResult(hostArch, want string) checkResult {
	return checkResult{
		Output:   fmt.Sprintf("BLOCKED: check requires architecture %q but this host is %q; not executed natively. Satisfy it with a remote-check runner on the required arch (or remove the constraint) — a silent skip is indistinguishable from failure.\n", want, hostArch),
		ExitCode: 125,
		Blocked:  true,
		Cause:    "arch-mismatch",
	}
}

// shouldBlockArch reports whether a check with the given arch constraint must
// be blocked (not executed) on the running host: the constraint is concrete
// (not "any") and does not match the host architecture.
func shouldBlockArch(want string) bool {
	return !platformAllows(runtime.GOARCH, want)
}

// raceDetectorAvailable reports whether `go test -race` can run on this host:
// the race detector requires CGO, which requires a C toolchain (the slim
// runtime container ships none, so CGO defaults to disabled). The probe asks
// the go toolchain for its CGO default and falls back to a compiler-presence
// check; the result is cached because host tooling does not change mid-run.
// A missing go toolchain answers false only for the -race question — Go checks
// still run (and still fail visibly) when go itself is absent.
var (
	raceDetectorAvailableOnce sync.Once
	raceDetectorAvailableVal  bool
)

// raceDetectorAvailable returns the cached host probe described above.
func raceDetectorAvailable() bool {
	raceDetectorAvailableOnce.Do(func() {
		if _, err := exec.LookPath("go"); err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "go", "env", "CGO_ENABLED").Output(); err == nil &&
			strings.TrimSpace(string(out)) == "1" {
			raceDetectorAvailableVal = true
			return
		}
		if _, err := exec.LookPath("gcc"); err == nil {
			raceDetectorAvailableVal = true
			return
		}
		if _, err := exec.LookPath("cc"); err == nil {
			raceDetectorAvailableVal = true
		}
	})
	return raceDetectorAvailableVal
}

// runCheck executes one check under a bounded timeout and returns the full
// captured output, the child exit code (0 on success) and whether the timeout
// expired. The bounded timeout is the gate's own bound: a hung entrypoint can
// at worst spend the budget, it cannot stall the phase forever.
// checkEvidence builds the immutable evidence block for one executed (or
// blocked) check (issue #9, AC-2): command, source, arch, the exact HEAD SHA,
// started/ended timestamps, exit code, and a bounded cause line. Every executed
// check's evidence records the commit SHA so a native or remote result stays
// bound to the exact commit. cause is "timeout", "arch-mismatch", or omitted
// for a clean pass/fail. It is deterministic given its inputs.
func checkEvidence(cmd, source, arch, commit, started, ended string, exitCode int, timedOut, blocked bool, cause string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "command: %s\n", cmd)
	fmt.Fprintf(&b, "source: %s\n", source)
	fmt.Fprintf(&b, "arch: %s\n", arch)
	fmt.Fprintf(&b, "commit: %s\n", commit)
	fmt.Fprintf(&b, "started: %s\n", started)
	fmt.Fprintf(&b, "ended: %s\n", ended)
	fmt.Fprintf(&b, "exit code: %d\n", exitCode)
	if blocked {
		fmt.Fprintf(&b, "cause: %s\n", cause)
	} else if timedOut {
		fmt.Fprintf(&b, "cause: timeout\n")
	}
	return b.String()
}

func runCheck(ctx context.Context, dir, cmd string, timeout time.Duration) checkResult {
	return runCheckEnv(ctx, dir, cmd, timeout, nil)
}

// runCheckEnv runs one check like runCheck; when env is non-nil the child
// process gets EXACTLY that environment (issue #153 isolated toolchains: no
// controller credentials leak into toolchain scripts or check commands).
func runCheckEnv(ctx context.Context, dir, cmd string, timeout time.Duration, env []string) checkResult {
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(checkCtx, "sh", "-c", cmd)
	c.Dir = dir
	if env != nil {
		c.Env = env
	}
	stdout, stderr := &limitedBuffer{limit: 2 << 20}, &limitedBuffer{limit: 2 << 20}
	c.Stdout = stdout
	c.Stderr = stderr
	err := c.Run()
	timedOut := errors.Is(checkCtx.Err(), context.DeadlineExceeded)
	code := 0
	if err != nil {
		if timedOut {
			code = 124
		} else if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			// A launch/kill error (e.g. the binary is missing) is not a clean
			// exit code: report a non-zero sentinel so the caller marks FAIL.
			code = 125
		}
	}
	return checkResult{
		Output:   stdout.String() + stderr.String(),
		ExitCode: code,
		TimedOut: timedOut,
	}
}

// resolveDeterministicChecks inspects the checkout and returns a list of local
// shell commands that reproduce the repository's CI, plus whether anything
// resolvable was found. The detection rules, in order of precedence:
//
//  1. .github/workflows/*.yml — for a Go job, collect the `run:` steps that
//     use canonical Go entrypoints; for a Node job, the `run:` steps that use
//     canonical npm/pnpm/yarn entrypoints.
//  2. Makefile — top-level targets named check|test|verify|build|lint become
//     `make <target>`.
//  3. package.json — `scripts` keys test|lint|build|check become
//     `npm run <script>`.
//  4. go.mod — the canonical Go triad: `go build ./...`, `go vet ./...`,
//     `go test -race ./...` (mirrors the reference CI style).
//
// ok=false when nothing is detected: the caller then falls back to the verify
// model, i.e. today's behavior. Every returned command is passed through
// filterToAllowedRoots before use, and deduped/stable across the rules. The
// list is capped at 12 commands.
func resolveDeterministicChecks(checkout string) ([]string, bool) {
	var raw []string

	// Rule 1: GitHub Actions workflow run: steps.
	if wf, ok := workflowChecks(checkout); ok {
		raw = append(raw, wf...)
	}

	// Rule 2: Makefile targets.
	if mk, ok := makefileChecks(checkout); ok {
		raw = append(raw, mk...)
	}

	// Rule 3: package.json scripts.
	if pk, ok := packageChecks(checkout); ok {
		raw = append(raw, pk...)
	}

	// Rule 4: go.mod canonical triad.
	if gomod, err := os.Stat(filepath.Join(checkout, "go.mod")); err == nil && gomod.Mode().IsRegular() {
		raw = append(raw, "go build ./...", "go vet ./...", "go test -race ./...")
	}

	if len(raw) == 0 {
		return nil, false
	}

	// Filter to canonical entrypoint roots (defense in depth: the structural
	// parsing above already only emits canonical roots, but a hostile
	// package.json/Makefile could smuggle an exotic name that survives the
	// structural parse; the root filter is the shared trust boundary).
	allowed := filterToAllowedRoots(raw, verifyCmdRoots)

	// Dedup + stable order, capped at 12.
	seen := map[string]bool{}
	var out []string
	for _, cmd := range allowed {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" || seen[cmd] {
			continue
		}
		seen[cmd] = true
		out = append(out, cmd)
		if len(out) >= 12 {
			break
		}
	}
	return out, len(out) > 0
}

// safeTargetName is the guard for structural names (Makefile targets,
// package.json script keys): only characters that cannot introduce a shell
// metacharacter. A hostile manifest can at worst name its entrypoint anything
// this regex allows; combined with the allowlisted root filter a script name
// like `curl x|sh` cannot survive because the value is not a root candidate.
var safeTargetName = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)

// workflowChecks extracts local commands from GitHub Actions workflow
// `run:` steps. It keeps the parser deliberately minimal (top-level
// jobs.*.steps[*].run) and returns ok=true only when at least one workflow
// file with a Go or Node job is found. The steps are filtered to those whose
// text starts with a canonical Go/Node entrypoint so a `gh auth login` step or
// an arbitrary echo never becomes a gate check.
func workflowChecks(checkout string) ([]string, bool) {
	dir := filepath.Join(checkout, ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	if len(files) == 0 {
		return nil, false
	}

	nodeRoots := []string{"npm ", "pnpm ", "yarn ", "bun ", "npx "}
	var cmds []string
	sawGo := false
	sawNode := false

	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		runs, isGo, isNode := extractRunSteps(string(data))
		if isGo {
			sawGo = true
			cmds = append(cmds, filterGoChecks(runs)...)
		}
		if isNode {
			sawNode = true
			cmds = append(cmds, filterByRoots(runs, nodeRoots)...)
		}
	}
	if !sawGo && !sawNode {
		return nil, false
	}
	return cmds, true
}

// extractRunSteps performs a minimal, indentation-aware scan of a workflow YAML
// document for `run:` step bodies. It is deliberately NOT a full YAML parser:
// it finds any `run:` key (list item or mapping form) and captures either the
// inline scalar or the following more-indented block-scalar lines. It also
// detects whether the document configures a Go toolchain (setup-go / go-version)
// or a Node toolchain (setup-node / node-version). The captured `run:` text is
// then filtered by the caller to canonical entrypoint roots, so a `gh auth login`
// step or an arbitrary echo never becomes a gate check.
func extractRunSteps(doc string) (runs []string, isGo, isNode bool) {
	for _, hint := range []string{"setup-go", "go-version:"} {
		if strings.Contains(doc, hint) {
			isGo = true
		}
	}
	for _, hint := range []string{"setup-node", "node-version:"} {
		if strings.Contains(doc, hint) {
			isNode = true
		}
	}

	lines := strings.Split(doc, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		m := runKeyRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		runIndent := len(line) - len(strings.TrimLeft(line, " "))
		val := strings.TrimSpace(m[1])
		if val == "" || val == "|" || val == ">" || val == "|-" || val == ">-" {
			// Block scalar: read the following lines indented deeper than the
			// run key, stopping at the first line that is not deeper.
			var block []string
			for j := i + 1; j < len(lines); j++ {
				nl := lines[j]
				if strings.TrimSpace(nl) == "" {
					block = append(block, "")
					continue
				}
				nindent := len(nl) - len(strings.TrimLeft(nl, " "))
				if nindent <= runIndent {
					break
				}
				block = append(block, strings.TrimLeft(nl, " "))
			}
			// Join shell line continuations within this block so a multi-line
			// recipe (`go build -trimpath \` + `-ldflags …`) becomes one
			// command instead of a truncated fragment plus an orphan flag
			// line. Joining is scoped to the block: a backslash left at the
			// end of a previous step never merges into this step's first line.
			var blockCmds []string
			for _, b := range block {
				b = strings.TrimSpace(b)
				if b == "" || strings.HasPrefix(b, "#") {
					continue
				}
				if n := len(blockCmds); n > 0 && strings.HasSuffix(blockCmds[n-1], "\\") {
					blockCmds[n-1] = strings.TrimRight(strings.TrimSuffix(blockCmds[n-1], "\\"), " \t") + " " + b
					continue
				}
				blockCmds = append(blockCmds, b)
			}
			runs = append(runs, blockCmds...)
		} else if !strings.HasPrefix(val, "#") {
			runs = append(runs, val)
		}
	}
	return runs, isGo, isNode
}

var runKeyRe = regexp.MustCompile(`^\s*-?\s*run:\s*(.*)$`)

// filterGoChecks accepts only canonical Go verification commands from CI run
// steps: `go vet …`, `go test …`, and a plain `go build ./...` package
// compile with no output flag. Artifact builds (`go build -o …`, release
// recipes), tool invocations (`go run …`, `go vuln …`) and shell fragments
// (`set`, `if`, `echo`, `file`, `qemu-…`) are never gate checks: an artifact
// build whose -o target is inside the checkout dirties the worktree and
// fails the dirty-checkout guard, and a conditional-branch fallback line is
// not a standalone CI gate.
func filterGoChecks(lines []string) []string {
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "go vet ") || strings.HasPrefix(l, "go test ") || l == "go build ./..." {
			out = append(out, l)
		}
	}
	return out
}

// filterByRoots keeps only the lines that start with one of the given roots.
func filterByRoots(lines []string, roots []string) []string {
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		for _, r := range roots {
			if strings.HasPrefix(l, r) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// makefileChecks parses top-level Makefile targets named check|test|verify|build|lint
// and returns `make <target>` for each safe name, plus whether a Makefile
// exists with at least one matching target.
func makefileChecks(checkout string) ([]string, bool) {
	path := filepath.Join(checkout, "Makefile")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	want := map[string]bool{"check": true, "test": true, "verify": true, "build": true, "lint": true}
	wantLower := map[string]bool{}
	for k := range want {
		wantLower[strings.ToLower(k)] = true
	}
	var cmds []string
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		// A top-level target starts at column 0 and ends with ':' (or has a
		// prerequisite list after the colon). Prune recipes and comments.
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "\t") || strings.HasPrefix(line, " ") {
			continue
		}
		if idx := strings.Index(trimmed, ":"); idx > 0 {
			name := strings.TrimSpace(trimmed[:idx])
			// Keep it simple: single-token target names only.
			if !strings.ContainsAny(name, " \t\\|&;$@") && safeTargetName.MatchString(name) && wantLower[strings.ToLower(name)] {
				cmds = append(cmds, "make "+name)
			}
		}
	}
	if len(cmds) == 0 {
		return nil, false
	}
	return cmds, true
}

// packageChecks parses package.json scripts named test|lint|build|check and
// returns `npm run <script>` for each safe name, plus whether a package.json
// exists with at least one matching script.
func packageChecks(checkout string) ([]string, bool) {
	path := filepath.Join(checkout, "package.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var manifest struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, false
	}
	want := map[string]bool{"test": true, "lint": true, "build": true, "check": true}
	var cmds []string
	for name := range manifest.Scripts {
		if want[name] && safeTargetName.MatchString(name) {
			cmds = append(cmds, "npm run "+name)
		}
	}
	if len(cmds) == 0 {
		return nil, false
	}
	// Deterministic ordering: sort the matched script names.
	sort.Slice(cmds, func(i, j int) bool { return cmds[i] < cmds[j] })
	return cmds, true
}

// filterToAllowedRoots keeps only the commands whose root is in the given
// allowlist. It is the shared trust boundary for every source of a check list
// (model output, plan checks, and the resolver): a command from untrusted task
// data or model output only executes if its root is an operator-approved
// build/test entrypoint.
func filterToAllowedRoots(cmds []string, roots []string) []string {
	var out []string
	for _, cmd := range cmds {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			continue
		}
		allowed := false
		for _, root := range roots {
			if strings.HasPrefix(cmd, root) {
				allowed = true
				break
			}
		}
		if allowed {
			out = append(out, cmd)
		}
	}
	return out
}

// redactSecrets replaces each non-empty secret value (length >= 8) with the
// literal marker [REDACTED]. The caller supplies the secret *values* it already
// holds (the PI_AUTOPILOT_KEY_* values from the managed registry env, the
// Telegram token, and GITHUB_TOKEN/GH_TOKEN env values). Output that contains
// none of the values is returned byte-for-byte.
func redactSecrets(s string, secrets []string) string {
	for _, secret := range secrets {
		if len(secret) < 8 {
			continue
		}
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	return s
}

// collectCheckSecrets gathers the secret values the supervisor itself injects
// into the check environment, so a `go test` or build step that echoes the
// environment cannot leak them into the checks/*.log artifacts. It returns the
// PI_AUTOPILOT_KEY_* values (from the managed Pi process env), the Telegram
// token, and the GITHUB_TOKEN/GH_TOKEN env values. It never logs a credential.
func collectCheckSecrets(cfg Config, telegramToken string) []string {
	var secrets []string
	for _, kv := range PiProcessEnv(cfg) {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name, value := kv[:i], kv[i+1:]
			if strings.HasPrefix(name, "PI_AUTOPILOT_KEY_") && value != "" {
				secrets = append(secrets, value)
			}
			if strings.HasPrefix(name, "PI_AUTOPILOT_WEBSEARCH_KEY_") && value != "" {
				secrets = append(secrets, value)
			}
		}
	}
	if telegramToken != "" {
		secrets = append(secrets, telegramToken)
	}
	if v := os.Getenv("GITHUB_TOKEN"); v != "" {
		secrets = append(secrets, v)
	}
	if v := os.Getenv("GH_TOKEN"); v != "" {
		secrets = append(secrets, v)
	}
	return secrets
}
