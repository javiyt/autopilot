package autopilot

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// newIndexFixtureRepo builds a deterministic git repo fixture: Go source
// with symbols/imports, its test, README, build config, vendor content, a
// secret file, a binary and an escaping symlink.
func newIndexFixtureRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q", "-b", "main")
	write("go.mod", "module example.com/fixture\n\ngo 1.22\n")
	write("impl.go", "package fixture\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\n// CompactionPolicy evaluates compaction admission.\ntype CompactionPolicy struct{ Enabled bool }\n\nfunc EvaluateCompactionAdmission(p CompactionPolicy) string {\n\treturn strings.TrimSpace(fmt.Sprint(p.Enabled))\n}\n")
	write("impl_test.go", "package fixture\n\nimport \"testing\"\n\nfunc TestCompactionAdmission(t *testing.T) {\n\tif EvaluateCompactionAdmission(CompactionPolicy{}) == \"\" {\n\t\tt.Fatal(\"empty\")\n\t}\n}\n")
	write("README.md", "# fixture\n\nDeterministic repository index fixture.\n")
	write("Makefile", "check:\n\tgo test ./...\n")
	write("vendor/lib/lib.go", "package lib\n\n// vendored, skipped by policy\n")
	write(".env", "TOKEN=***\n")
	write("docs/notes.txt", "compaction policies are discussed here\n")
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0, 1, 2, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-q", "-m", "fixture")
	// Escaping symlink (untracked on purpose; index must never follow it).
	_ = os.Symlink("/etc", filepath.Join(dir, "escape"))
	return dir
}

func TestRepoIndexBuildAndPolicies(t *testing.T) {
	dir := newIndexFixtureRepo(t)
	idx, err := BuildRepoIndex(dir, RepoIndexConfig{Version: RepoIndexVersion})
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]RepoIndexEntry{}
	for _, e := range idx.Entries {
		byPath[e.Path] = e
	}
	impl := byPath["impl.go"]
	if impl.Language != "go" || impl.Skipped != "" {
		t.Fatalf("impl.go entry wrong: %+v", impl)
	}
	foundFunc, foundType := false, false
	for _, s := range impl.Symbols {
		if s.Kind == "func" && s.Name == "EvaluateCompactionAdmission" && s.Line > 0 {
			foundFunc = true
		}
		if s.Kind == "type" && s.Name == "CompactionPolicy" {
			foundType = true
		}
	}
	if !foundFunc || !foundType {
		t.Fatalf("Go AST symbols missing: %+v", impl.Symbols)
	}
	if len(impl.Imports) != 2 || impl.Imports[0] != "fmt" {
		t.Fatalf("imports wrong: %v", impl.Imports)
	}
	if byPath["vendor/lib/lib.go"].Skipped != "skip-dir" {
		t.Fatalf("vendor must be skipped by policy: %+v", byPath["vendor/lib/lib.go"])
	}
	if byPath[".env"].Skipped != "secret" {
		t.Fatalf("secret files must be excluded: %+v", byPath[".env"])
	}
	if !byPath["blob.bin"].Binary {
		t.Fatal("NUL-bearing file must be classified binary")
	}
	if stale, _ := RepoIndexStale(idx, dir); stale {
		t.Fatal("fresh index must not be stale")
	}
}

func TestRepoIndexSearchDeterministic(t *testing.T) {
	dir := newIndexFixtureRepo(t)
	idx, err := BuildRepoIndex(dir, RepoIndexConfig{Version: RepoIndexVersion})
	if err != nil {
		t.Fatal(err)
	}
	a, err := SearchRepoIndex(idx, "compaction admission", 20)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := SearchRepoIndex(idx, "compaction admission", 20)
	if a.FilesExamined != b.FilesExamined || len(a.Matches) != len(b.Matches) {
		t.Fatal("search must be deterministic")
	}
	if len(a.Matches) == 0 {
		t.Fatal("query must locate relevant files")
	}
	// The Go implementation and its test must be located (AC).
	seen := map[string]RepoMatch{}
	for _, m := range a.Matches {
		seen[m.Path] = m
	}
	if m, ok := seen["impl.go"]; !ok || m.Score <= 0 {
		t.Fatalf("impl.go must be a match: %+v", seen)
	}
	if _, ok := seen["impl_test.go"]; !ok {
		t.Fatalf("related tests must be located: %v", a.Matches)
	}
	if len(seen["impl.go"].Lines) == 0 {
		t.Fatal("content matches must carry line references")
	}
	// Ranking never hard-excludes: empty query lists skipped-policy files too.
	all, _ := SearchRepoIndex(idx, "", 100)
	listed := map[string]bool{}
	for _, m := range all.Matches {
		listed[m.Path] = true
	}
	if !listed["docs/notes.txt"] || !listed["README.md"] {
		t.Fatal("empty query must list indexable paths")
	}
	// Files/bytes measured (AC).
	if a.FilesExamined <= 0 || a.BytesRead <= 0 {
		t.Fatalf("measurement fields empty: %+v", a)
	}
}

func TestRepoIndexRangeRetrievalAndSafety(t *testing.T) {
	dir := newIndexFixtureRepo(t)
	idx, _ := BuildRepoIndex(dir, RepoIndexConfig{Version: RepoIndexVersion})
	text, err := ReadRepoFileRange(idx, "impl.go", 9, 11)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "9: ") || !strings.Contains(text, "11: ") {
		t.Fatalf("line references missing: %q", text)
	}
	// Explicit expansion reaches policy-skipped content (vendor is indexed
	// as a path entry; ranged read still respects containment).
	if _, err := ReadRepoFileRange(idx, "vendor/lib/lib.go", 1, 5); err != nil {
		t.Fatalf("explicit expansion must work for skipped-dir entries: %v", err)
	}
	// Untracked path refused.
	if _, err := ReadRepoFileRange(idx, "not-tracked.txt", 1, 5); err == nil {
		t.Fatal("untracked path must be refused")
	}
	// Traversal refused.
	if _, err := ReadRepoFileRange(idx, "../escape/passwd", 1, 5); err == nil {
		t.Fatal("traversal must be refused")
	}
	// Invalid range refused.
	if _, err := ReadRepoFileRange(idx, "impl.go", 0, 5); err == nil {
		t.Fatal("invalid range must be refused")
	}
}

func TestRepoIndexStaleness(t *testing.T) {
	dir := newIndexFixtureRepo(t)
	idx, _ := BuildRepoIndex(dir, RepoIndexConfig{Version: RepoIndexVersion})
	// Dirty worktree invalidates (edit).
	if err := os.WriteFile(filepath.Join(dir, "impl.go"), []byte("package fixture // edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale, reason := RepoIndexStale(idx, dir)
	if !stale || reason != "worktree-changed" {
		t.Fatalf("edited worktree must invalidate: stale=%v reason=%s", stale, reason)
	}
	// New file invalidates.
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "second")
	stale, reason = RepoIndexStale(idx, dir)
	if !stale || reason != "head-changed" {
		t.Fatalf("new commit must invalidate: stale=%v reason=%s", stale, reason)
	}
}

func TestRepoIndexGenericFixtureAndBenchmark(t *testing.T) {
	// Generic (non-Go) repository fixture: language detection without AST.
	dir := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	os.WriteFile(filepath.Join(dir, "app.py"), []byte("def deploy_service():\n    pass\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "deploy.yaml"), []byte("service: portal\n"), 0o600)
	runGit("init", "-q", "-b", "main")
	runGit("add", "-A")
	runGit("commit", "-q", "-m", "generic")
	idx, err := BuildRepoIndex(dir, RepoIndexConfig{Version: RepoIndexVersion})
	if err != nil {
		t.Fatal(err)
	}
	if byPath := idx.Entries; len(byPath) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(byPath))
	}
	if idx.Entries[0].Language != "text" && idx.Entries[0].Language != "yaml" {
		t.Fatalf("unexpected languages: %+v", idx.Entries)
	}
	res, _ := SearchRepoIndex(idx, "deploy", 10)
	if len(res.Matches) == 0 {
		t.Fatal("generic repo must support text search")
	}
	// Benchmark: deterministic, measures guided vs unrestricted.
	b1 := FormatRepoIndexBenchmark(idx, "deploy")
	b2 := FormatRepoIndexBenchmark(idx, "deploy")
	if b1 != b2 {
		t.Fatal("benchmark must be deterministic")
	}
	if !strings.Contains(b1, "guided search examined") || !strings.Contains(b1, "unrestricted read") {
		t.Fatalf("benchmark missing measurements:\n%s", b1)
	}
	// Stale-index guard in benchmark output.
	idx.HeadSHA = "0000000000000000000000000000000000000000"
	if !strings.Contains(FormatRepoIndexBenchmark(idx, "deploy"), "STALE index") {
		t.Fatal("stale index must be flagged, not silently used")
	}
}

func TestRepoIndexConfigValidation(t *testing.T) {
	if err := ValidateRepoIndex(RepoIndexConfig{}); err != nil {
		t.Fatalf("disabled must validate: %v", err)
	}
	if err := ValidateRepoIndex(RepoIndexConfig{Enabled: true, Version: RepoIndexVersion}); err != nil {
		t.Fatalf("v1 must validate: %v", err)
	}
	if err := ValidateRepoIndex(RepoIndexConfig{Enabled: true, Version: 7}); err == nil {
		t.Fatal("unsupported version must be rejected")
	}
	if err := ValidateRepoIndex(RepoIndexConfig{Enabled: true, Version: RepoIndexVersion, MaxFiles: -1}); err == nil {
		t.Fatal("negative max_files must be rejected")
	}
}
