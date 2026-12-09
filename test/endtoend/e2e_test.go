// Package endtoend holds deterministic, in-process end-to-end fixtures for
// the multi-project supervisor (issue #25). The fixtures drive the real
// exported seams — autopilot.NewSupervisor, Supervisor.Work,
// Supervisor.Status, the per-project state/artifacts/worktrees layout, the
// durable handoff contract (reconcileHandoff), BackendPool capacities from
// config, and the fs coordination store — with no production code stubbed.
//
// Hermeticity contract:
//   - t.TempDir() roots only: state trees, bare git origins, lease stores.
//   - No network, no inference servers, no Telegram token: `pi` and `gh` are
//     stub shell scripts placed at the front of PATH; `git` is real and is
//     pointed at a temporary bare origin. Remote-endpoint preflight is
//     exercised with local httptest loopback stubs only
//     (TestE2ETwoBackendsConcurrent).
//   - No wall-clock sleeps for correctness: every wait is a bounded
//     waitUntil poll over durable state files, the shared lease store, or
//     live-session markers that the stub `pi` creates at start (named after
//     --model) and removes at exit.
//
// The dedicated CI gate is `go test -race ./test/endtoend/ -count=1`; the
// package is also picked up by `go test ./...` because it lives inside the
// module and must stay importable from internal/autopilot.
package endtoend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

const (
	stubModelAlpha = "stub-model-alpha"
	stubModelBeta  = "stub-model-beta"
	stubFailModel  = "stub-fail"
)

var allRoles = []string{
	"repository_setup", "investigate", "plan", "implement",
	"local_verify", "review", "ci_fix", "local_fix", "triage", "chat",
}

// --- Stub binaries ----------------------------------------------------------

const stubPiScript = `#!/bin/sh
# Deterministic stub for the pi CLI (issue #25 E2E). Emits the JSONL stream
# RunPi consumes: one assistant message (text echoes --model, which is how
# per-project artifacts prove isolation), then agent_settled.
#
# Environment controls:
#   PI_STUB_LIVE      dir; a file named after --model is created at start and
#                     removed at exit (live-session marker).
#   PI_STUB_HOLD_DIR  when set, the FIRST session of each model blocks until
#                     $dir/release-<model> appears, then writes
#                     $dir/done-<model> so later sessions of that model
#                     complete immediately.
#   --model stub-fail exits 1 with a deterministic stderr message.
#   PI_STUB_RECORD_DIR (issue #49) when set, each session appends one line to
#                     $PI_STUB_RECORD_DIR/sessions.log describing --tools, -e
#                     presence, and the web-research sidecar env vars.
#   PI_STUB_RESEARCH (issue #67) when set AND the per-session sidecar env is
#                     present, the session plays the research tool: one POST
#                     to the sidecar /v1/research (search); the HTTP status is
#                     appended to $PI_STUB_RECORD_DIR/research.log.
model=""
prev=""
prompt=""
after_dd=0
for a in "$@"; do
  if [ "$prev" = "--model" ]; then model="$a"; fi
  if [ "$a" = "--" ]; then after_dd=1; continue; fi
  if [ "$after_dd" = "1" ]; then prompt="$a"; break; fi
  prev="$a"
done
if [ -z "$model" ]; then model="unknown"; fi
record="${PI_STUB_RECORD_DIR:-}"
if [ -n "$record" ]; then
  mkdir -p "$record" 2>/dev/null
  tools=""
  eflag=0
  prev=""
  for a in "$@"; do
    if [ "$prev" = "--tools" ]; then tools="$a"; fi
    if [ "$prev" = "-e" ]; then eflag=1; fi
    prev="$a"
  done
  renv=0
  rtok=0
  [ -n "${PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL:-}" ] && renv=1
  [ -n "${PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN:-}" ] && rtok=1
  echo "model=$model tools=$tools ext_entry=$eflag research_url=$renv research_token=$rtok" >> "$record/sessions.log"
fi
# Research-tool playback (issue #67): only research-capable sessions carry the
# sidecar env, so this runs exactly where the generated pi-webresearch entry
# would run. Loopback-only — the sidecar binds 127.0.0.1; no external network.
if [ -n "${PI_STUB_RESEARCH:-}" ] && [ -n "${PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL:-}" ]; then
  rdir="${PI_STUB_RECORD_DIR:-.}"
  mkdir -p "$rdir" 2>/dev/null
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
    -H "Authorization: Bearer ${PI_AUTOPILOT_WEBRESEARCH_SIDECAR_TOKEN}" \
    -H 'Content-Type: application/json' \
    -d '{"action":"search","query":"e2e sidecar probe"}' \
    "${PI_AUTOPILOT_WEBRESEARCH_SIDECAR_URL}/v1/research" 2>/dev/null || echo 000)
  echo "model=$model sidecar_status=$code" >> "$rdir/research.log"
fi
live="${PI_STUB_LIVE:-}"
if [ -n "$live" ]; then
  mkdir -p "$live" 2>/dev/null
  : > "$live/$model" 2>/dev/null
fi
if [ "$model" = "stub-fail" ]; then
  if [ -n "$live" ]; then rm -f "$live/$model" 2>/dev/null; fi
  echo "simulated provider failure" >&2
  exit 1
fi
hold="${PI_STUB_HOLD_DIR:-}"
if [ -n "$hold" ] && [ -d "$hold" ] && [ ! -e "$hold/done-$model" ]; then
  while [ ! -e "$hold/release-$model" ]; do sleep 0.1; done
  : > "$hold/done-$model"
fi
# Conflict-resolution behavior (issue #44): when PI_STUB_RESOLVE_CONFLICT is
# set and the session prompt asks to resolve a rebase conflict, the stub
# plays the implementation LLM: it writes the merged file, stages it, and
# continues the rebase (the working directory is the checkout).
if [ -n "${PI_STUB_RESOLVE_CONFLICT:-}" ] && printf '%s' "$prompt" | grep -q 'resolve the rebase conflict'; then
  printf 'one\nfeature two\nmain two\nthree\nfour\nfive\nsix\n' > file.txt
  git add file.txt
  GIT_EDITOR=true git -c user.name=e2e -c user.email=e2e@example.invalid rebase --continue
fi
printf '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok from %s"}]}}\n' "$model"
printf '{"type":"agent_settled","aborted":false}\n'
if [ -n "$live" ]; then rm -f "$live/$model" 2>/dev/null; fi
exit 0
`

const stubGhScript = `#!/bin/sh
# Deterministic stub for the gh CLI (issue #25 E2E).
#   repo view --json ... --repo R  -> echoes R as nameWithOwner (the issue
#                                     branch flow requires an exact match)
#                                     with default branch main.
#   repo clone R DIR               -> clones $PI_STUB_ORIGIN into DIR.
# Everything else fails loudly so pipelines stop at a deterministic block
# instead of pretending GitHub succeeded.
case "$1 $2" in
  "repo view")
    repo=""
    prev=""
    for a in "$@"; do
      if [ "$prev" = "--repo" ]; then repo="$a"; fi
      prev="$a"
    done
    printf '{"nameWithOwner":"%s","defaultBranchRef":{"name":"main"}}\n' "$repo"
    exit 0
    ;;
  "repo clone")
    if [ -z "${PI_STUB_ORIGIN:-}" ]; then
      echo "gh stub: PI_STUB_ORIGIN not set" >&2
      exit 1
    fi
    # Invocation: gh repo clone <repo> <dir> [-- extra flags]; take the two
    # non-flag positional args.
    shift 2
    repo=""
    dir=""
    for a in "$@"; do
      case "$a" in
        --*|-*) continue ;;
        *) if [ -z "$repo" ]; then repo="$a"; elif [ -z "$dir" ]; then dir="$a"; fi ;;
      esac
    done
    if [ -z "$dir" ]; then dir="$repo"; fi
    git clone -q "${PI_STUB_ORIGIN}" "$dir"
    exit $?
    ;;
  "pr view")
    # Fixed OPEN, non-draft PR on base main whose head is PI_STUB_PR_HEAD and
    # whose body standalone-closes PI_STUB_PR_CLOSES (issue #44 merge fixture).
    head="${PI_STUB_PR_HEAD:-}"
    if [ -z "$head" ]; then
      echo "gh stub: PI_STUB_PR_HEAD not set" >&2
      exit 1
    fi
    printf '{"state":"OPEN","isDraft":false,"headRefOid":"%s","baseRefName":"main","body":"Title\\n\\nCloses #%s\\n","reviewDecision":"","mergeStateStatus":"DIRTY","mergedAt":null,"mergeCommit":null}\n' "$head" "${PI_STUB_PR_CLOSES:-0}"
    exit 0
    ;;
esac
echo "gh stub: unhandled: gh $*" >&2
exit 1
`

type stubEnv struct {
	liveDir string
	holdDir string
}

// installStubs puts deterministic pi/gh stubs at the front of PATH and
// exposes the live/hold control dirs to the stubs via the environment.
func installStubs(t *testing.T) *stubEnv {
	t.Helper()
	base := t.TempDir()
	stubDir := filepath.Join(base, "bin")
	live := filepath.Join(base, "live")
	hold := filepath.Join(base, "hold")
	for _, d := range []string{stubDir, live, hold} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	writeFile(t, filepath.Join(stubDir, "pi"), stubPiScript, 0o755)
	writeFile(t, filepath.Join(stubDir, "gh"), stubGhScript, 0o755)
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PI_STUB_LIVE", live)
	t.Setenv("PI_STUB_HOLD_DIR", hold)
	return &stubEnv{liveDir: live, holdDir: hold}
}

func (e *stubEnv) release(t *testing.T, model string) {
	t.Helper()
	writeFile(t, filepath.Join(e.holdDir, "release-"+model), "", 0o644)
}

func (e *stubEnv) releaseAll(t *testing.T) {
	t.Helper()
	e.release(t, stubModelAlpha)
	e.release(t, stubModelBeta)
}

// --- Git fixtures -----------------------------------------------------------

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.invalid",
		"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.invalid",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// makeBareOrigin creates a temporary bare origin whose main branch holds a
// trivial Go module (so resolved deterministic local_verify checks pass
// quickly in checkouts that reach that stage). It also points the gh stub at
// it via PI_STUB_ORIGIN.
func makeBareOrigin(t *testing.T) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatalf("mkdir bare: %v", err)
	}
	gitRun(t, bare, "init", "-q", "-b", "main", "--bare")
	cloneDir := filepath.Join(t.TempDir(), "seed")
	gitRun(t, t.TempDir(), "clone", "-q", bare, cloneDir)
	writeFile(t, filepath.Join(cloneDir, "go.mod"), "module stub\n\ngo 1.24\n", 0o644)
	writeFile(t, filepath.Join(cloneDir, "main.go"), "package main\n\nfunc main() {}\n", 0o644)
	writeFile(t, filepath.Join(cloneDir, "README.md"), "# stub origin\n", 0o644)
	gitRun(t, cloneDir, "add", "-A")
	gitRun(t, cloneDir, "commit", "-q", "-m", "seed")
	gitRun(t, cloneDir, "push", "-q", "origin", "main")
	t.Setenv("PI_STUB_ORIGIN", bare)
	return bare
}

// cloneCheckout pre-seeds a project worktree (so ensureCheckout is a no-op)
// at <projDir>/worktrees/<name>, cloned from the bare origin.
func cloneCheckout(t *testing.T, projDir, origin, name string) {
	t.Helper()
	wd := filepath.Join(projDir, "worktrees")
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatalf("mkdir worktrees: %v", err)
	}
	gitRun(t, wd, "clone", "-q", origin, name)
}

// --- Config and state seeding -----------------------------------------------

func baseCfg(root string, projects ...autopilot.Project) autopilot.Config {
	models := map[string]autopilot.ModelProfile{}
	for _, r := range allRoles {
		models[r] = autopilot.ModelProfile{Provider: "ollama", ID: stubModelAlpha}
	}
	return autopilot.Config{
		StateDir:            root,
		PiAgentDir:          filepath.Join(root, "pi", "agent"),
		PollSeconds:         1,
		MaxStageRetries:     1,
		StageTimeoutMinutes: 30,
		IdleTimeoutMinutes:  30,
		CheckCommands:       []string{"true"},
		Models:              models,
		AllowedModels:       []string{stubModelAlpha, stubModelBeta, stubFailModel},
		Projects:            projects,
		Workers:             autopilot.Workers{MaxParallel: len(projects)},
	}
}

func projectWithModel(id, repo, model string, mutate func(*autopilot.Project)) autopilot.Project {
	p := autopilot.Project{ID: id, Repo: repo}
	models := map[string]autopilot.ModelProfile{}
	for _, r := range allRoles {
		models[r] = autopilot.ModelProfile{Provider: "ollama", ID: model}
	}
	p.Models = models
	if mutate != nil {
		mutate(&p)
	}
	return p
}

func openAICompatibleModels(baseURL, model string) map[string]autopilot.ModelProfile {
	models := map[string]autopilot.ModelProfile{}
	for _, r := range allRoles {
		models[r] = autopilot.ModelProfile{Provider: "openai-compatible", BaseURL: baseURL, ID: model}
	}
	return models
}

func seedState(t *testing.T, projDir string, number int, phase, repo string) {
	t.Helper()
	body := fmt.Sprintf(
		`{"issue":{"number":%d,"title":"e2e fixture issue","url":"https://example.invalid/%s/issues/%d"},`+
			`"phase":%q,"merge_policy":"manual","repo":%q,"base_branch":"main","run_id":"run-seed","attempts":{"plan":0}}`,
		number, repo, number, phase, repo)
	writeFile(t, filepath.Join(projDir, "state.json"), body, 0o644)
}

// seedHandoff writes a durable handoff receipt (plus its report artifact)
// that reconcileHandoff accepts: matching issue, from==current phase,
// non-empty report, matching merge policy.
func seedHandoff(t *testing.T, projDir string, number int, from, to string) {
	t.Helper()
	n := strconv.Itoa(number)
	handoff := fmt.Sprintf(
		`{"issue_number":%d,"run_id":"run-seed","merge_policy":"manual","from_phase":%q,"to_phase":%q,`+
			`"report_file":"attempts/plan/seed.md","status_file":"attempts/plan/seed.status.txt","completed_at":"2025-01-01T00:00:00Z"}`,
		number, from, to)
	writeFile(t, filepath.Join(projDir, "artifacts", n, "handoff.json"), handoff, 0o644)
	writeFile(t, filepath.Join(projDir, "artifacts", n, "attempts", "plan", "seed.md"), "# seed plan\n", 0o644)
	writeFile(t, filepath.Join(projDir, "artifacts", n, "attempts", "plan", "seed.status.txt"), "", 0o644)
}

// --- Reading durable state ---------------------------------------------------

type stateView struct {
	Number         int    `json:"-"`
	Phase          string `json:"phase"`
	BlockedPhase   string `json:"blocked_phase"`
	LastError      string `json:"last_error"`
	MergePolicy    string `json:"merge_policy"`
	Repo           string `json:"repo"`
	BaseSyncRounds int    `json:"base_sync_rounds"`
	PublishedSHA   string `json:"published_sha"`
	PRNumber       int    `json:"pr_number"`
}

func readStateFile(path string) (stateView, error) {
	var v struct {
		Issue struct {
			Number int `json:"number"`
		} `json:"issue"`
		Phase          string `json:"phase"`
		BlockedPhase   string `json:"blocked_phase"`
		LastError      string `json:"last_error"`
		MergePolicy    string `json:"merge_policy"`
		Repo           string `json:"repo"`
		BaseSyncRounds int    `json:"base_sync_rounds"`
		PublishedSHA   string `json:"published_sha"`
		PRNumber       int    `json:"pr_number"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return stateView{}, err
	}
	if err := jsonUnmarshal(data, &v); err != nil {
		return stateView{}, err
	}
	return stateView{Number: v.Issue.Number, Phase: v.Phase, BlockedPhase: v.BlockedPhase,
		LastError: v.LastError, MergePolicy: v.MergePolicy, Repo: v.Repo,
		BaseSyncRounds: v.BaseSyncRounds, PublishedSHA: v.PublishedSHA, PRNumber: v.PRNumber}, nil
}

func readState(t *testing.T, projDir string) stateView {
	t.Helper()
	v, err := readStateFile(filepath.Join(projDir, "state.json"))
	if err != nil {
		t.Fatalf("read state %s: %v", projDir, err)
	}
	return v
}

type handoffView struct {
	IssueNumber int    `json:"issue_number"`
	FromPhase   string `json:"from_phase"`
	ToPhase     string `json:"to_phase"`
	MergePolicy string `json:"merge_policy"`
	ReportFile  string `json:"report_file"`
}

func readHandoff(t *testing.T, projDir string, number int) handoffView {
	t.Helper()
	path := filepath.Join(projDir, "artifacts", strconv.Itoa(number), "handoff.json")
	var h handoffView
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read handoff %s: %v", path, err)
	}
	if err := jsonUnmarshal(data, &h); err != nil {
		t.Fatalf("parse handoff %s: %v", path, err)
	}
	return h
}

func readInstanceID(t *testing.T, path string) string {
	t.Helper()
	var v struct {
		ID string `json:"id"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read identity %s: %v", path, err)
	}
	if err := jsonUnmarshal(data, &v); err != nil || v.ID == "" {
		t.Fatalf("identity %s missing id: %v", path, err)
	}
	return v.ID
}

func liveMarkers(t *testing.T, liveDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(liveDir)
	if err != nil {
		t.Fatalf("read live dir: %v", err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func hasMarker(markers []string, model string) bool {
	for _, m := range markers {
		if m == model {
			return true
		}
	}
	return false
}

func sessionFiles(t *testing.T, projDir string, number int) []string {
	t.Helper()
	dir := filepath.Join(projDir, "artifacts", strconv.Itoa(number), "sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read sessions dir %s: %v", dir, err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func hasSessionPrefix(files []string, prefix string) bool {
	for _, f := range files {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

// leaseRecords lists the durable lease records in a shared fs store.
func leaseRecords(t *testing.T, storeDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		t.Fatalf("read store %s: %v", storeDir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func leaseOwner(t *testing.T, storeDir string) (string, bool) {
	t.Helper()
	for _, name := range leaseRecords(t, storeDir) {
		data, err := os.ReadFile(filepath.Join(storeDir, name))
		if err != nil {
			continue
		}
		var rec struct {
			Owner string `json:"owner"`
		}
		if jsonUnmarshal(data, &rec) == nil && rec.Owner != "" {
			return rec.Owner, true
		}
	}
	return "", false
}

// waitUntil polls fn every 50ms until it returns true or the deadline
// expires (bounded; no wall-clock sleep is ever the mechanism of correctness).
func waitUntil(t *testing.T, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func writeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to not exist (err=%v)", path, err)
	}
}

// startSupervisor constructs a Supervisor, runs Work on a cancellable
// context, and registers cleanup that cancels, drains, and closes.
func startSupervisor(t *testing.T, cfg autopilot.Config) *autopilot.Supervisor {
	t.Helper()
	sup, err := autopilot.NewSupervisor(cfg, "")
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.Work(ctx, false) }()
	t.Cleanup(func() {
		cancel()
		<-done
		if err := sup.Close(); err != nil {
			t.Errorf("Supervisor.Close: %v", err)
		}
	})
	return sup
}

// --- Fixtures ----------------------------------------------------------------

// TestE2ESameIssueNumber proves multi-project isolation when two projects
// process the SAME issue number concurrently: state, artifacts, sessions, and
// worktrees land only under the owning project's tree, and per-project plan
// output never carries sibling content (AC-3).
func TestE2ESameIssueNumber(t *testing.T) {
	env := installStubs(t)
	makeBareOrigin(t)
	root := t.TempDir()
	cfg := baseCfg(root,
		projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil),
		projectWithModel("beta", "fixture/repo-b", stubModelBeta, nil),
	)
	seedState(t, filepath.Join(root, "alpha"), 1, "plan", "fixture/repo-a")
	seedState(t, filepath.Join(root, "beta"), 1, "plan", "fixture/repo-b")
	sup := startSupervisor(t, cfg)

	// Both runners reach a live plan session on issue #1 at the same time.
	waitUntil(t, "both projects hold live plan sessions on issue #1", func() bool {
		m := liveMarkers(t, env.liveDir)
		return hasMarker(m, stubModelAlpha) && hasMarker(m, stubModelBeta)
	})

	// Disjoint per-project trees while both sessions are live.
	for _, p := range []struct{ id, repo string }{
		{"alpha", "fixture/repo-a"}, {"beta", "fixture/repo-b"},
	} {
		projDir := filepath.Join(root, p.id)
		st := readState(t, projDir)
		if st.Number != 1 || st.Repo != p.repo {
			t.Errorf("project %s state: got issue %d repo %q, want issue 1 repo %q", p.id, st.Number, st.Repo, p.repo)
		}
		mustExist(t, filepath.Join(projDir, "worktrees", "issue-1", ".git"))
		if files := sessionFiles(t, projDir, 1); len(files) == 0 {
			t.Errorf("project %s: expected a live plan session file", p.id)
		}
	}
	status := sup.Status()
	if !strings.Contains(status, "Registry: 2 projects (alpha, beta)") {
		t.Errorf("Supervisor.Status missing registry header: %s", status)
	}

	// Advance both past plan; the deterministic stub output (no DECISION line)
	// then drives every pipeline to its stable terminal block on review, never
	// back to plan and never into a sibling's tree.
	env.releaseAll(t)
	waitUntil(t, "both projects settle blocked on review", func() bool {
		a := readState(t, filepath.Join(root, "alpha"))
		b := readState(t, filepath.Join(root, "beta"))
		return a.Phase == "blocked" && b.Phase == "blocked" &&
			a.BlockedPhase == "review" && b.BlockedPhase == "review"
	})

	for _, p := range []struct{ id, model string }{
		{"alpha", stubModelAlpha}, {"beta", stubModelBeta},
	} {
		projDir := filepath.Join(root, p.id)
		// Terminal durable handoff: local_verify -> review (the deterministic
		// stub review output never carries a DECISION line).
		h := readHandoff(t, projDir, 1)
		if h.FromPhase != "local_verify" || h.ToPhase != "review" || h.MergePolicy != "manual" {
			t.Errorf("project %s handoff: got %+v, want local_verify->review manual", p.id, h)
		}
		// Merge policy stayed immutable in durable state.
		st := readState(t, projDir)
		if st.MergePolicy != "manual" {
			t.Errorf("project %s merge policy changed: %q", p.id, st.MergePolicy)
		}
		// Scoped output: the canonical plan report carries only this
		// project's model output, never the sibling's.
		report, err := os.ReadFile(filepath.Join(projDir, "artifacts", "1", "plan.md"))
		if err != nil {
			t.Fatalf("project %s plan report: %v", p.id, err)
		}
		if !strings.Contains(string(report), p.model) {
			t.Errorf("project %s plan report missing own model output %q", p.id, p.model)
		}
		if other := siblingModel(p.model); strings.Contains(string(report), other) {
			t.Errorf("project %s plan report leaks sibling output %q", p.id, other)
		}
	}
}

// TestE2ETwoBackendsConcurrent proves two projects bound to two different
// remote backends (each capped at 1) acquire their inference slots
// simultaneously: the shared BackendPool serializes per backend, not across
// backends (AC-2). Preflight is exercised against local httptest stubs.
func TestE2ETwoBackendsConcurrent(t *testing.T) {
	env := installStubs(t)
	makeBareOrigin(t)
	srvA := httptest.NewServer(catalogHandler(stubModelAlpha))
	defer srvA.Close()
	srvB := httptest.NewServer(catalogHandler(stubModelBeta))
	defer srvB.Close()
	root := t.TempDir()

	cfg := baseCfg(root,
		projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, func(p *autopilot.Project) {
			p.Models = openAICompatibleModels(srvA.URL, stubModelAlpha)
		}),
		projectWithModel("beta", "fixture/repo-b", stubModelBeta, func(p *autopilot.Project) {
			p.Models = openAICompatibleModels(srvB.URL, stubModelBeta)
		}),
	)
	cfg.Inference = autopilot.Inference{Backends: []autopilot.InferenceBackend{
		{Name: "stub-a", Provider: "openai-compatible", BaseURL: srvA.URL, MaxConcurrentSessions: 1},
		{Name: "stub-b", Provider: "openai-compatible", BaseURL: srvB.URL, MaxConcurrentSessions: 1},
	}}
	seedState(t, filepath.Join(root, "alpha"), 2, "plan", "fixture/repo-a")
	seedState(t, filepath.Join(root, "beta"), 2, "plan", "fixture/repo-b")
	sup := startSupervisor(t, cfg)

	// Both runners acquire their (different) backends at once and hold them.
	waitUntil(t, "both backends held simultaneously", func() bool {
		m := liveMarkers(t, env.liveDir)
		return hasMarker(m, stubModelAlpha) && hasMarker(m, stubModelBeta)
	})
	status := sup.Status()
	if !strings.Contains(status, "Inference backend pool") {
		t.Errorf("Supervisor.Status missing pool section: %s", status)
	}
	if got := strings.Count(status, "held=1/1"); got != 2 {
		t.Errorf("pool status: want exactly two backends at held=1/1, got %d occurrences in:\n%s", got, status)
	}

	env.releaseAll(t)
	waitUntil(t, "both projects advance past plan", func() bool {
		a := readState(t, filepath.Join(root, "alpha"))
		b := readState(t, filepath.Join(root, "beta"))
		return a.Phase != "plan" && b.Phase != "plan"
	})
}

// TestE2ECapacityOneQueue proves a single capacity-1 backend serializes two
// projects: exactly one live session at a time, the queued project starts only
// when the holder releases, and no overlap is ever observed (AC-2).
func TestE2ECapacityOneQueue(t *testing.T) {
	env := installStubs(t)
	makeBareOrigin(t)
	root := t.TempDir()
	cfg := baseCfg(root,
		projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, func(p *autopilot.Project) { p.Priority = 1 }),
		projectWithModel("beta", "fixture/repo-b", stubModelBeta, func(p *autopilot.Project) { p.Priority = 0 }),
	)
	cfg.Inference = autopilot.Inference{Backends: []autopilot.InferenceBackend{
		{Name: "shared", Provider: "ollama", MaxConcurrentSessions: 1},
	}}
	seedState(t, filepath.Join(root, "alpha"), 3, "plan", "fixture/repo-a")
	seedState(t, filepath.Join(root, "beta"), 3, "plan", "fixture/repo-b")
	sup := startSupervisor(t, cfg)

	// Exactly one holder appears; the other waits in the pool.
	waitUntil(t, "exactly one live session on the shared backend", func() bool {
		return len(liveMarkers(t, env.liveDir)) == 1
	})
	m := liveMarkers(t, env.liveDir)
	winner, loser := m[0], ""
	for _, model := range []string{stubModelAlpha, stubModelBeta} {
		if model != winner {
			loser = model
		}
	}
	if winner == stubModelAlpha {
		winner, loser = "alpha", "beta"
	} else {
		winner, loser = "beta", "alpha"
	}
	winnerModel, loserModel := stubModelAlpha, stubModelBeta
	if winner == "beta" {
		winnerModel, loserModel = stubModelBeta, stubModelAlpha
	}

	// The queued project has not started any session and is still in plan.
	loserDir := filepath.Join(root, loser)
	if files := sessionFiles(t, loserDir, 3); len(files) != 0 {
		t.Fatalf("queued project %s should have no sessions yet: %v", loser, files)
	}
	if st := readState(t, loserDir); st.Phase != "plan" {
		t.Fatalf("queued project %s left plan before its turn: %s", loser, st.Phase)
	}
	status := sup.Status()
	if !strings.Contains(status, "Inference backend pool") || !strings.Contains(status, "held=1/1") {
		t.Errorf("pool status should show the shared backend at held=1/1:\n%s", status)
	}

	// The holder releases; the queued project acquires and holds the slot.
	env.release(t, winnerModel)
	waitUntil(t, "queued project acquires the released slot", func() bool {
		m := liveMarkers(t, env.liveDir)
		return len(m) == 1 && m[0] == loserModel
	})
	// While the loser holds, the winner is strictly past plan (its first
	// session released the slot; the capacity is never exceeded).
	waitUntil(t, "winner advances past plan", func() bool {
		return readState(t, filepath.Join(root, winner)).Phase != "plan"
	})
}

// TestE2EProjectFailureIsolation proves a failing project blocks with a
// scoped error in its OWN durable state while the sibling proceeds untouched
// (AC-4).
func TestE2EProjectFailureIsolation(t *testing.T) {
	env := installStubs(t)
	makeBareOrigin(t)
	root := t.TempDir()
	cfg := baseCfg(root,
		projectWithModel("alpha", "fixture/repo-a", stubFailModel, nil),
		projectWithModel("beta", "fixture/repo-b", stubModelBeta, nil),
	)
	seedState(t, filepath.Join(root, "alpha"), 4, "plan", "fixture/repo-a")
	seedState(t, filepath.Join(root, "beta"), 4, "plan", "fixture/repo-b")
	startSupervisor(t, cfg)

	// Alpha fails its first plan attempt and blocks; the error is scoped to
	// alpha's own state.
	waitUntil(t, "alpha blocked on plan with the simulated failure", func() bool {
		st := readState(t, filepath.Join(root, "alpha"))
		return st.Phase == "blocked" && st.BlockedPhase == "plan" &&
			strings.Contains(st.LastError, "simulated provider failure")
	})
	// Beta is unaffected: it acquires its own live session (polled — spawn
	// latency under CI load is not bounded by alpha's block) and its durable
	// state shows no error from alpha's failure. Once beta's marker is visible
	// its first session is held in the stub, so the phase assertion below is
	// stable until the release.
	betaDir := filepath.Join(root, "beta")
	waitUntil(t, "beta holds its own live session after alpha failed", func() bool {
		m := liveMarkers(t, env.liveDir)
		return hasMarker(m, stubModelBeta) && !hasMarker(m, stubFailModel)
	})
	if st := readState(t, betaDir); st.Phase != "plan" || st.LastError != "" {
		t.Fatalf("beta state touched by alpha's failure: phase=%s last_error=%q", st.Phase, st.LastError)
	}

	// Beta completes its pipeline once released; it settles on the same
	// deterministic review block that proves it ran independently.
	env.release(t, stubModelBeta)
	waitUntil(t, "beta settles blocked on review (ran independently)", func() bool {
		st := readState(t, betaDir)
		return st.Phase == "blocked" && st.BlockedPhase == "review"
	})
	if h := readHandoff(t, betaDir, 4); h.FromPhase != "local_verify" || h.ToPhase != "review" {
		t.Fatalf("beta handoff: %+v", h)
	}
	// Beta's plan report is clean: own model only, no trace of alpha's failure.
	report, err := os.ReadFile(filepath.Join(betaDir, "artifacts", "4", "plan.md"))
	if err != nil {
		t.Fatalf("beta plan report: %v", err)
	}
	if !strings.Contains(string(report), stubModelBeta) || strings.Contains(string(report), stubFailModel) {
		t.Fatalf("beta plan report not clean: %q", report)
	}
	// Alpha's failure stayed scoped: beta's durable state never carries it.
	if st := readState(t, betaDir); strings.Contains(st.LastError, "stub-fail") {
		t.Fatalf("beta state carries alpha's failure: %q", st.LastError)
	}
	if st := readState(t, filepath.Join(root, "alpha")); st.Number != 4 {
		t.Fatalf("alpha state issue number changed: %+v", st)
	}
}

// TestE2ERestartTwoProjects proves a restarted registry recovers each
// project independently from durable state: a completed handoff is honored
// (no plan replay), a mid-run project continues from its phase, and both
// runners re-enter the shared pool (AC-2).
func TestE2ERestartTwoProjects(t *testing.T) {
	env := installStubs(t)
	origin := makeBareOrigin(t)
	root := t.TempDir()
	cfg := baseCfg(root,
		projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil),
		projectWithModel("beta", "fixture/repo-b", stubModelBeta, nil),
	)
	// alpha: plan finished before the crash; durable handoff plan -> implement.
	alphaDir := filepath.Join(root, "alpha")
	seedState(t, alphaDir, 7, "plan", "fixture/repo-a")
	seedHandoff(t, alphaDir, 7, "plan", "implement")
	cloneCheckout(t, alphaDir, origin, "issue-7")
	// beta: crashed mid-implement (no handoff yet).
	betaDir := filepath.Join(root, "beta")
	seedState(t, betaDir, 8, "implement", "fixture/repo-b")
	cloneCheckout(t, betaDir, origin, "issue-8")
	// Release every model before the restart so each stub session completes
	// immediately and both pipelines reach their deterministic terminal block.
	env.releaseAll(t)
	sup := startSupervisor(t, cfg)

	// Both pipelines run to the deterministic review block (stub review output
	// carries no DECISION line).
	waitUntil(t, "both projects settle blocked after restart", func() bool {
		a := readState(t, alphaDir)
		b := readState(t, betaDir)
		return a.Phase == "blocked" && b.Phase == "blocked" &&
			a.BlockedPhase == "review" && b.BlockedPhase == "review"
	})

	// No handoff replay: alpha's terminal handoff is local_verify -> review
	// (its implement stage ran after reconcile honored plan -> implement).
	h := readHandoff(t, alphaDir, 7)
	if h.FromPhase != "local_verify" || h.ToPhase != "review" {
		t.Fatalf("alpha terminal handoff after restart: %+v", h)
	}
	// Plan never re-ran for alpha: no plan session jsonl, implement did run.
	alphaSessions := sessionFiles(t, alphaDir, 7)
	if hasSessionPrefix(alphaSessions, "plan-") {
		t.Fatalf("alpha plan session re-ran after restart: %v", alphaSessions)
	}
	if !hasSessionPrefix(alphaSessions, "implement-") {
		t.Fatalf("alpha implement session missing after restart: %v", alphaSessions)
	}
	// Beta continued from implement.
	if !hasSessionPrefix(sessionFiles(t, betaDir, 8), "implement-") {
		t.Fatalf("beta implement session missing after restart")
	}
	if !strings.Contains(sup.Status(), "Registry: 2 projects (alpha, beta)") {
		t.Errorf("Supervisor.Status missing registry header after restart")
	}
}

// TestE2ELegacyMigration proves pre-#18 root layouts migrate into the single
// enabled project's tree with a byte-for-byte root backup, idempotently;
// corrupt or ambiguous roots fail explicitly and move nothing (AC-2).
func TestE2ELegacyMigration(t *testing.T) {
	installStubs(t) // PATH check only; no Work runs in this fixture.

	legacyState := `{"issue":{"number":3,"title":"legacy","url":"https://example.invalid/fixture/repo-a/issues/3"},` +
		`"phase":"plan","merge_policy":"manual","repo":"fixture/repo-a","base_branch":"main","run_id":"run-legacy","attempts":{"plan":0}}`

	seedLegacyRoot := func(root string) {
		writeFile(t, filepath.Join(root, "state.json"), legacyState, 0o644)
		writeFile(t, filepath.Join(root, "artifacts", "3", "plan.md"), "legacy artifact", 0o644)
		writeFile(t, filepath.Join(root, "worktrees", "issue-3", "README.md"), "legacy worktree", 0o644)
		writeFile(t, filepath.Join(root, "sessions", "plan-old.jsonl"), "{}\n", 0o644)
		writeFile(t, filepath.Join(root, "pi", "agent", "models.json"), "{}\n", 0o644)
		writeFile(t, filepath.Join(root, "config-manual-reset.json"), `{"repo":"fixture/repo-a"}`, 0o644)
	}
	countBackups := func(root string) int {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("read %s: %v", root, err)
		}
		n := 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "state.json.bak-") {
				n++
			}
		}
		return n
	}

	// Success: one enabled project, everything moves, backup kept at root.
	root := t.TempDir()
	seedLegacyRoot(root)
	cfg := baseCfg(root, projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil))
	sup, err := autopilot.NewSupervisor(cfg, "")
	if err != nil {
		t.Fatalf("NewSupervisor (migration): %v", err)
	}
	mustNotExist(t, filepath.Join(root, "state.json"))
	mustNotExist(t, filepath.Join(root, "artifacts"))
	mustNotExist(t, filepath.Join(root, "worktrees"))
	mustNotExist(t, filepath.Join(root, "sessions"))
	mustNotExist(t, filepath.Join(root, "config-manual-reset.json"))
	if n := countBackups(root); n != 1 {
		t.Fatalf("want exactly one root backup, got %d", n)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "state.json.bak-") {
			got, err := os.ReadFile(filepath.Join(root, e.Name()))
			if err != nil || string(got) != legacyState {
				t.Fatalf("backup not byte-for-byte: %v", err)
			}
		}
	}
	alphaDir := filepath.Join(root, "alpha")
	got, err := os.ReadFile(filepath.Join(alphaDir, "state.json"))
	if err != nil || string(got) != legacyState {
		t.Fatalf("migrated project state: %v (bytes=%q)", err, got)
	}
	mustExist(t, filepath.Join(alphaDir, "artifacts", "3", "plan.md"))
	mustExist(t, filepath.Join(alphaDir, "config-manual-reset.json"))
	// The legacy pi tree moved with the project; the root pi dir is newly
	// regenerated by SyncManagedPi during runner construction (expected).
	mustExist(t, filepath.Join(alphaDir, "pi", "agent", "models.json"))
	if err := sup.Close(); err != nil {
		t.Fatalf("Close after migration: %v", err)
	}

	// Idempotent: a second start finds nothing to move and adds no backup.
	sup2, err := autopilot.NewSupervisor(cfg, "")
	if err != nil {
		t.Fatalf("second NewSupervisor (idempotency): %v", err)
	}
	if n := countBackups(root); n != 1 {
		t.Fatalf("idempotent restart created extra backups: %d", n)
	}
	got, err = os.ReadFile(filepath.Join(alphaDir, "state.json"))
	if err != nil || string(got) != legacyState {
		t.Fatalf("project state changed on restart: %v", err)
	}
	if err := sup2.Close(); err != nil {
		t.Fatalf("Close after idempotent start: %v", err)
	}

	// Corrupt legacy state: explicit failure, file left in place, nothing moved.
	rootCorrupt := t.TempDir()
	writeFile(t, filepath.Join(rootCorrupt, "state.json"), "{corrupt", 0o644)
	cfgCorrupt := baseCfg(rootCorrupt, projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil))
	_, err = autopilot.NewSupervisor(cfgCorrupt, "")
	if err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("corrupt legacy state must fail explicitly, got %v", err)
	}
	mustExist(t, filepath.Join(rootCorrupt, "state.json"))
	mustNotExist(t, filepath.Join(rootCorrupt, "alpha"))

	// Ambiguous (two enabled projects): explicit failure, nothing moved.
	rootAmb := t.TempDir()
	seedLegacyRoot(rootAmb)
	cfgAmb := baseCfg(rootAmb,
		projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil),
		projectWithModel("beta", "fixture/repo-b", stubModelBeta, nil),
	)
	_, err = autopilot.NewSupervisor(cfgAmb, "")
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous legacy state must fail explicitly, got %v", err)
	}
	// Nothing moved: the root entries stay exactly where they were and no
	// project tree was created for either candidate.
	mustExist(t, filepath.Join(rootAmb, "state.json"))
	mustExist(t, filepath.Join(rootAmb, "artifacts", "3", "plan.md"))
	mustNotExist(t, filepath.Join(rootAmb, "alpha"))
	mustNotExist(t, filepath.Join(rootAmb, "beta"))
}

// TestE2ETwoInstancesOneToken proves cross-instance safety (AC-2): a second
// standalone supervisor over the same state root is refused (fail closed),
// and in distributed mode one instance holds the issue lease while the other
// is fenced before doing any work — no checkout, no session, no artifacts —
// and never silently degrades to standalone. (The poll-lease holder and
// stale-owner merge-fencing invariants are covered by the unit tests
// TestTelegramPollExcludesSecondInstance and TestMergeFencedOnLostLease.)
func TestE2ETwoInstancesOneToken(t *testing.T) {
	env := installStubs(t)
	makeBareOrigin(t)

	// (a) Standalone fail closed: two supervisors, same state root.
	rootA := t.TempDir()
	cfgA := baseCfg(rootA, projectWithModel("alpha", "fixture/repo-42", stubModelAlpha, nil))
	supA, err := autopilot.NewSupervisor(cfgA, "")
	if err != nil {
		t.Fatalf("first standalone supervisor: %v", err)
	}
	if dup, dupErr := autopilot.NewSupervisor(cfgA, ""); dupErr == nil {
		dup.Close()
		t.Fatalf("second standalone supervisor over the same state root must be refused")
	} else if !strings.Contains(dupErr.Error(), "unsafe concurrent control") {
		t.Fatalf("unexpected refusal error: %v", dupErr)
	}
	if err := supA.Close(); err != nil {
		t.Fatalf("close first standalone supervisor: %v", err)
	}

	// (b) Distributed: shared fs store, same issue #42 on both instances.
	store := t.TempDir()
	root1 := t.TempDir()
	root2 := t.TempDir()
	coord := autopilot.CoordinationConfig{
		Mode:                 "distributed",
		Store:                autopilot.CoordinationStoreConfig{Type: "fs", Path: store},
		LeaseTTLSeconds:      30,
		RenewIntervalSeconds: 10,
	}
	cfg1 := baseCfg(root1, projectWithModel("alpha", "fixture/repo-42", stubModelAlpha, nil))
	cfg1.Coordination = coord
	cfg2 := baseCfg(root2, projectWithModel("alpha", "fixture/repo-42", stubModelBeta, nil))
	cfg2.Coordination = coord
	seedState(t, filepath.Join(root1, "alpha"), 42, "plan", "fixture/repo-42")
	seedState(t, filepath.Join(root2, "alpha"), 42, "plan", "fixture/repo-42")

	sup1, err := autopilot.NewSupervisor(cfg1, "")
	if err != nil {
		t.Fatalf("distributed instance 1: %v", err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- sup1.Work(ctx1, false) }()
	id1 := readInstanceID(t, filepath.Join(root1, "instance.json"))

	// Instance 1 acquires the issue lease and starts work.
	waitUntil(t, "instance 1 holds the issue #42 lease and is running", func() bool {
		owner, ok := leaseOwner(t, store)
		return ok && owner == id1 && hasMarker(liveMarkers(t, env.liveDir), stubModelAlpha)
	})
	if recs := leaseRecords(t, store); len(recs) != 1 {
		t.Fatalf("want exactly one lease record while instance 1 works, got %v", recs)
	}

	// Instance 2, same issue: fenced BEFORE any work.
	sup2, err := autopilot.NewSupervisor(cfg2, "")
	if err != nil {
		t.Fatalf("distributed instance 2: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- sup2.Work(ctx2, false) }()

	waitUntil(t, "instance 2 fenced on the issue #42 lease", func() bool {
		st := readState(t, filepath.Join(root2, "alpha"))
		return st.Phase == "blocked" && strings.HasPrefix(st.LastError, "fenced:") &&
			strings.Contains(st.LastError, "issue #42") && strings.Contains(st.LastError, id1)
	})
	// Zero work by the fenced instance: no checkout, no session, no artifact.
	mustNotExist(t, filepath.Join(root2, "alpha", "worktrees"))
	mustNotExist(t, filepath.Join(root2, "alpha", "sessions"))
	mustNotExist(t, filepath.Join(root2, "alpha", "artifacts"))
	if owner, _ := leaseOwner(t, store); owner != id1 {
		t.Fatalf("lease owner changed while instance 2 was fenced: %q", owner)
	}

	// Instance 1 finishes its deterministic pipeline (blocks on review).
	env.release(t, stubModelAlpha)
	waitUntil(t, "instance 1 settles blocked on review", func() bool {
		st := readState(t, filepath.Join(root1, "alpha"))
		return st.Phase == "blocked" && st.BlockedPhase == "review"
	})

	// Instance 1 shuts down and releases the lease; instance 2 must stay
	// fenced — it never degrades to standalone and never takes over.
	cancel1()
	<-done1
	if err := sup1.Close(); err != nil {
		t.Fatalf("close instance 1: %v", err)
	}
	if recs := leaseRecords(t, store); len(recs) != 0 {
		t.Fatalf("instance 1 lease not released on close: %v", recs)
	}
	if st := readState(t, filepath.Join(root2, "alpha")); st.Phase != "blocked" {
		t.Fatalf("fenced instance 2 must stay blocked without an operator /retry: %s", st.Phase)
	}
	mustNotExist(t, filepath.Join(root2, "alpha", "worktrees"))
	mustNotExist(t, filepath.Join(root2, "alpha", "artifacts"))
	cancel2()
	<-done2
	if err := sup2.Close(); err != nil {
		t.Fatalf("close instance 2: %v", err)
	}
}

// gitOut runs a git command in dir and returns its trimmed stdout.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// conflictOrigin moves the given bare origin so that autopilot/issue-99 is
// one commit behind main and the rebase onto main CONFLICTS: main rewrote the
// same line the feature branch changed (issue #44 merge fixture). It returns
// the feature branch SHA (the PR head before the rebase).
func conflictOrigin(t *testing.T, bare string) string {
	t.Helper()
	cloneDir := filepath.Join(t.TempDir(), "fixture")
	gitRun(t, t.TempDir(), "clone", "-q", bare, cloneDir)
	writeFile(t, filepath.Join(cloneDir, "file.txt"), "one\ntwo\nthree\nfour\nfive\nsix\n", 0o644)
	gitRun(t, cloneDir, "add", "-A")
	gitRun(t, cloneDir, "commit", "-q", "-m", "add file")
	gitRun(t, cloneDir, "push", "-q", "origin", "main")
	gitRun(t, cloneDir, "switch", "-q", "-c", "autopilot/issue-99")
	writeFile(t, filepath.Join(cloneDir, "file.txt"), "one\nfeature two\nthree\nfour\nfive\nsix\n", 0o644)
	gitRun(t, cloneDir, "add", "-A")
	gitRun(t, cloneDir, "commit", "-q", "-m", "feature change")
	gitRun(t, cloneDir, "push", "-q", "origin", "autopilot/issue-99")
	featureSHA := gitOut(t, cloneDir, "rev-parse", "HEAD")
	gitRun(t, cloneDir, "switch", "-q", "main")
	writeFile(t, filepath.Join(cloneDir, "file.txt"), "one\nmain two\nthree\nfour\nfive\nsix\n", 0o644)
	gitRun(t, cloneDir, "add", "-A")
	gitRun(t, cloneDir, "commit", "-q", "-m", "main move (conflicting)")
	gitRun(t, cloneDir, "push", "-q", "origin", "main")
	return featureSHA
}

// seedMergeState seeds a merge-phase state record: OPEN PR (PI_STUB_PR_HEAD)
// at publishedSHA on base main, auto merge policy.
func seedMergeState(t *testing.T, projDir string, number int, repo, publishedSHA string) {
	t.Helper()
	body := fmt.Sprintf(
		`{"issue":{"number":%d,"title":"e2e base-sync conflict","url":"https://example.invalid/%s/issues/%d"},`+
			`"phase":"merge","merge_policy":"auto","repo":%q,"base_branch":"main","run_id":"run-merge",`+
			`"pr_number":1,"published_sha":%q,"base_sync_rounds":0,"attempts":{}}`,
		number, repo, number, repo, publishedSHA)
	writeFile(t, filepath.Join(projDir, "state.json"), body, 0o644)
}

// TestE2EConflictResolution proves the issue #44 fallback through the full
// supervisor: a merge-phase issue whose PR head is behind a moved main that
// conflicts is resolved by the implementation LLM (stub pi), the resolved
// branch is pushed, and the pipeline re-enters local_verify -> review (the
// deterministic terminal block) with one base-sync round consumed.
func TestE2EConflictResolution(t *testing.T) {
	env := installStubs(t)
	bare := makeBareOrigin(t)
	featureSHA := conflictOrigin(t, bare)
	t.Setenv("PI_STUB_RESOLVE_CONFLICT", "1")
	t.Setenv("PI_STUB_PR_HEAD", featureSHA)
	t.Setenv("PI_STUB_PR_CLOSES", "99")

	root := t.TempDir()
	cfg := baseCfg(root, projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil))
	cfg.MaxBaseSyncRounds = 3
	projDir := filepath.Join(root, "alpha")
	seedMergeState(t, projDir, 99, "fixture/repo-a", featureSHA)
	cloneCheckout(t, projDir, bare, "issue-99")
	gitRun(t, filepath.Join(projDir, "worktrees", "issue-99"), "switch", "-q", "autopilot/issue-99")
	// Release the stub holds so every session (conflict resolution, local
	// verify, review) completes immediately.
	env.releaseAll(t)
	startSupervisor(t, cfg)

	// The conflict is resolved by the LLM session, the branch is pushed,
	// the pipeline re-enters local_verify, and settles on the deterministic
	// review block.
	waitUntil(t, "pipeline settles blocked on review after conflict resolution", func() bool {
		st := readState(t, projDir)
		return st.Phase == "blocked" && st.BlockedPhase == "review"
	})

	st := readState(t, projDir)
	if st.BaseSyncRounds != 1 {
		t.Fatalf("the resolution must consume exactly one base-sync round: %d", st.BaseSyncRounds)
	}
	// Terminal durable handoff: local_verify -> review (the deterministic
	// stub review output carries no DECISION line); the merge -> local_verify
	// handoff that preceded it is proven by its attempt report artifact.
	h := readHandoff(t, projDir, 99)
	if h.FromPhase != "local_verify" || h.ToPhase != "review" || h.MergePolicy != "auto" {
		t.Fatalf("terminal handoff: got %+v, want local_verify->review auto", h)
	}
	mergeReports, err := filepath.Glob(filepath.Join(projDir, "artifacts", "99", "attempts", "merge", "*.md"))
	if err != nil || len(mergeReports) == 0 {
		t.Fatalf("no merge-phase attempt report artifact (conflict handoff missing): %v (%d files)", err, len(mergeReports))
	}
	var sawConflictReport bool
	for _, p := range mergeReports {
		report, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read merge attempt report: %v", err)
		}
		if strings.Contains(string(report), "LLM conflict resolution") {
			sawConflictReport = true
			if !strings.Contains(string(report), "origin/main") {
				t.Fatalf("conflict report missing the base branch evidence: %q", report)
			}
		}
	}
	if !sawConflictReport {
		t.Fatalf("no merge attempt report records the LLM conflict resolution: %v", mergeReports)
	}
	// The implementation LLM session actually ran.
	if !hasSessionPrefix(sessionFiles(t, projDir, 99), "implement-") {
		t.Fatal("no implement (conflict-resolution) session recorded")
	}
	// The local feature branch was rebased: it now contains the moved base and
	// the resolved file keeps both sides of the conflict. (The remote is
	// updated by the publication stage, which this deterministic fixture never
	// reaches: review blocks without a DECISION line.)
	worktree := filepath.Join(projDir, "worktrees", "issue-99")
	if behind := gitOut(t, worktree, "rev-list", "--count", "HEAD..origin/main"); behind != "0" {
		t.Fatalf("rebased feature branch still behind origin/main: %s", behind)
	}
	if head := gitOut(t, worktree, "rev-parse", "HEAD"); head == featureSHA {
		t.Fatal("the local HEAD must have moved after the completed rebase")
	}
	resolved := gitOut(t, worktree, "show", "HEAD:file.txt")
	if !strings.Contains(resolved, "feature two") || !strings.Contains(resolved, "main two") {
		t.Fatalf("resolved file must keep both sides: %q", resolved)
	}
}

func siblingModel(model string) string {
	if model == stubModelAlpha {
		return stubModelBeta
	}
	return stubModelAlpha
}

func catalogHandler(model string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
	}
}

func jsonUnmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

// TestE2EWebResearch (issue #49): web_research enabled for a
// supervisor-managed project. The read-only plan session runs with the
// supervisor-generated entry (explicit -e) and the per-session loopback
// sidecar env; write-capable sessions run without either. The generated
// entry and manifest exist under the managed agent directory.
func TestE2EWebResearch(t *testing.T) {
	env := installStubs(t)
	recordDir := t.TempDir()
	t.Setenv("PI_STUB_RECORD_DIR", recordDir)
	makeBareOrigin(t)
	root := t.TempDir()
	cfg := baseCfg(root,
		projectWithModel("alpha", "fixture/repo-a", stubModelAlpha, nil),
	)
	cfg.WebResearch = autopilot.WebResearch{
		Enabled:      true,
		AllowedRoles: []string{"plan"},
		Search:       autopilot.WebResearchSearch{Backend: "searxng", BackendURL: "http://127.0.0.1:8080"},
	}
	seedState(t, filepath.Join(root, "alpha"), 1, "plan", "fixture/repo-a")
	startSupervisor(t, cfg)
	env.releaseAll(t)
	waitUntil(t, "project settles blocked on review", func() bool {
		st := readState(t, filepath.Join(root, "alpha"))
		return st.Phase == "blocked" && st.BlockedPhase == "review"
	})

	// Supervisor-generated entry + manifest under the managed agent dir.
	agentDir := filepath.Join(root, "pi", "agent")
	mustExist(t, filepath.Join(agentDir, "extensions", "pi-webresearch", "index.js"))
	mustExist(t, filepath.Join(agentDir, "webresearch.json"))

	// Per-session records: the research-allowed (plan) session carries the
	// entry and sidecar env; write-capable sessions carry neither.
	data, err := os.ReadFile(filepath.Join(recordDir, "sessions.log"))
	if err != nil {
		t.Fatalf("sessions log must exist: %v", err)
	}
	var sawAllowed, sawWrite bool
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		tools := sessionField(line, "tools=")
		ext := sessionField(line, "ext_entry=")
		u := sessionField(line, "research_url=")
		tok := sessionField(line, "research_token=")
		if tools == "" {
			continue // e.g. doctor --list-models probes
		}
		if strings.Contains(tools, "web_research") {
			if ext != "1" || u != "1" || tok != "1" {
				t.Fatalf("research-allowed session must carry entry + sidecar env: %s", line)
			}
			sawAllowed = true
		}
		if strings.Contains(tools, "bash") {
			if ext != "0" || u != "0" || tok != "0" {
				t.Fatalf("write-capable session must carry no entry or sidecar env: %s", line)
			}
			sawWrite = true
		}
	}
	if !sawAllowed {
		t.Fatal("no research-allowed session was recorded")
	}
	if !sawWrite {
		t.Fatal("no write-capable session was recorded")
	}
}

// sessionField extracts key=value fields from a recorded session line.
func sessionField(line, prefix string) string {
	for _, f := range strings.Fields(line) {
		if strings.HasPrefix(f, prefix) {
			return strings.TrimPrefix(f, prefix)
		}
	}
	return ""
}
