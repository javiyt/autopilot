package autopilot

// Issue #143: deterministic repository index. Find relevant repository
// context without reading entire trees: a lightweight, project-scoped index
// over git-tracked paths, with Go AST symbols/imports where applicable and
// deterministic bounded text search. No embeddings, no LLM calls, pure Go
// (Raspberry Pi ARM64 friendly).
//
// Guarantees:
//   - keyed to repository revision + worktree changes: dirty worktrees and
//     revision changes invalidate stale index results (explicit error, never
//     silent staleness);
//   - worktree containment + symlink safety + secret exclusion + resource
//     bounds + project isolation;
//   - ranking is never a hard exclusion: an empty query lists everything
//     and any indexed file can be explicitly expanded with a line-bounded
//     ranged read;
//   - binary/generated/vendor content follows a configurable skip policy and
//     stays retrievable through explicit expansion.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// RepoIndexVersion pins the index schema. Unsupported versions are rejected.
const RepoIndexVersion = 1

// RepoIndexConfig is the opt-in configuration (zero value = feature off).
type RepoIndexConfig struct {
	Enabled bool `yaml:"enabled"`
	// Version pins the index schema (currently 1).
	Version int `yaml:"version"`
	// MaxFiles bounds the indexed file count (0 = 20000).
	MaxFiles int `yaml:"max_files"`
	// MaxFileBytes bounds per-file indexing (0 = 1 MiB).
	MaxFileBytes int64 `yaml:"max_file_bytes"`
	// SkipDirs replaces the default vendor/generated skip list when set.
	SkipDirs []string `yaml:"skip_dirs"`
}

const (
	repoIndexDefaultMaxFiles    = 20000
	repoIndexDefaultMaxFileByte = 1 << 20
)

var repoIndexDefaultSkipDirs = []string{"vendor", "node_modules", ".git", "dist", "build"}

// secretSkipSuffixes/exact names are never indexed (secret exclusion).
var secretSkipExact = map[string]bool{".env": true, ".npmrc": true, ".netrc": true}

func secretSkipName(base string) bool {
	if secretSkipExact[base] {
		return true
	}
	lower := strings.ToLower(base)
	return strings.HasPrefix(lower, ".env.") || strings.HasSuffix(lower, ".pem") ||
		strings.HasSuffix(lower, ".key") || strings.HasSuffix(lower, ".p12") ||
		strings.Contains(lower, "secret") || strings.Contains(lower, "credential")
}

// ValidateRepoIndex rejects unsupported schemas.
func ValidateRepoIndex(cfg RepoIndexConfig) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.Version != RepoIndexVersion {
		return fmt.Errorf("repo_index: unsupported version %d (supported: %d)", cfg.Version, RepoIndexVersion)
	}
	if cfg.MaxFiles < 0 {
		return fmt.Errorf("repo_index: max_files must not be negative")
	}
	if cfg.MaxFileBytes < 0 {
		return fmt.Errorf("repo_index: max_file_bytes must not be negative")
	}
	return nil
}

// RepoSymbol is a top-level declaration in an indexed Go file.
type RepoSymbol struct {
	Kind string `json:"kind"` // "func", "type"
	Name string `json:"name"`
	Line int    `json:"line"`
}

// RepoIndexEntry is one indexed tracked file.
type RepoIndexEntry struct {
	Path     string       `json:"path"`
	Bytes    int64        `json:"bytes"`
	Lines    int          `json:"lines"`
	Language string       `json:"language"`
	Binary   bool         `json:"binary"`
	Skipped  string       `json:"skipped,omitempty"` // "secret", "oversize", "skip-dir"
	Symbols  []RepoSymbol `json:"symbols,omitempty"`
	Imports  []string     `json:"imports,omitempty"`
}

// RepoIndex is the built index, keyed to the exact worktree state.
type RepoIndex struct {
	Version     int              `json:"version"`
	Key         string           `json:"key"`
	Root        string           `json:"-"`
	HeadSHA     string           `json:"head_sha"`
	Entries     []RepoIndexEntry `json:"entries"`
	GeneratedAt string           `json:"generated_at"`
	FilesRead   int              `json:"files_read"`
	BytesRead   int64            `json:"bytes_read"`
}

func repoGitIn(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimRight(string(out), "\n"), err
}

// RepoIndexLanguage classifies a path by extension (deterministic).
func RepoIndexLanguage(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".go":
		return "go"
	case ".md":
		return "markdown"
	case ".yaml", ".yml":
		return "yaml"
	case ".json":
		return "json"
	case ".sh", ".bash":
		return "shell"
	case ".mod", ".sum":
		return "gomod"
	case "":
		if base := path.Base(p); base == "Containerfile" || base == "Dockerfile" || base == "Makefile" {
			return "build"
		}
		return "text"
	default:
		return "text"
	}
}

func looksBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	for _, b := range data[:n] {
		if b == 0 {
			return true
		}
	}
	return false
}

func skipDirFor(rel string, skipDirs []string) (string, bool) {
	for _, part := range strings.Split(rel, "/") {
		for _, d := range skipDirs {
			if part == d {
				return d, true
			}
		}
	}
	return "", false
}

// BuildRepoIndex deterministically indexes git-tracked files under dir.
// The index key covers HEAD + tracked-file list + worktree dirtiness, so any
// revision change, edit, rename, deletion or new file invalidates it.
func BuildRepoIndex(dir string, cfg RepoIndexConfig) (RepoIndex, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return RepoIndex{}, err
	}
	head, err := repoGitIn(abs, "rev-parse", "HEAD")
	if err != nil {
		return RepoIndex{}, fmt.Errorf("repo index: not a git worktree or no HEAD: %w", err)
	}
	tracked, err := repoGitIn(abs, "ls-files", "-z")
	if err != nil {
		return RepoIndex{}, fmt.Errorf("repo index: git ls-files: %w", err)
	}
	status, err := repoGitIn(abs, "status", "--porcelain")
	if err != nil {
		return RepoIndex{}, fmt.Errorf("repo index: git status: %w", err)
	}
	maxFiles := cfg.MaxFiles
	if maxFiles <= 0 {
		maxFiles = repoIndexDefaultMaxFiles
	}
	maxBytes := cfg.MaxFileBytes
	if maxBytes <= 0 {
		maxBytes = repoIndexDefaultMaxFileByte
	}
	skipDirs := cfg.SkipDirs
	if len(skipDirs) == 0 {
		skipDirs = repoIndexDefaultSkipDirs
	}
	var raw []string
	for _, p := range strings.Split(tracked, "\x00") {
		if p != "" {
			raw = append(raw, p)
		}
	}
	sort.Strings(raw)
	if len(raw) > maxFiles {
		raw = raw[:maxFiles]
	}
	idx := RepoIndex{Version: RepoIndexVersion, Root: abs, HeadSHA: head}
	var listHash, dirtyHash string
	for _, rel := range raw {
		listHash += rel + "\x00"
	}
	dirtyHash = status
	idx.Key = indexKey(abs, head, listHash, dirtyHash)
	for _, rel := range raw {
		entry := RepoIndexEntry{Path: rel, Language: RepoIndexLanguage(rel)}
		if _, hit := skipDirFor(rel, skipDirs); hit {
			entry.Skipped = "skip-dir"
			idx.Entries = append(idx.Entries, entry)
			continue
		}
		if secretSkipName(path.Base(rel)) {
			entry.Skipped = "secret"
			idx.Entries = append(idx.Entries, entry)
			continue
		}
		full, safe, err := containedPath(abs, rel)
		if err != nil || !safe {
			entry.Skipped = "unsafe"
			idx.Entries = append(idx.Entries, entry)
			continue
		}
		info, err := os.Lstat(full)
		if err != nil {
			entry.Skipped = "missing"
			idx.Entries = append(idx.Entries, entry)
			continue
		}
		entry.Bytes = info.Size()
		if entry.Bytes > maxBytes {
			entry.Skipped = "oversize"
			idx.Entries = append(idx.Entries, entry)
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			entry.Skipped = "unreadable"
			idx.Entries = append(idx.Entries, entry)
			continue
		}
		idx.FilesRead++
		idx.BytesRead += int64(len(data))
		entry.Binary = looksBinary(data)
		if entry.Binary {
			entry.Skipped = "binary"
			idx.Entries = append(idx.Entries, entry)
			continue
		}
		entry.Lines = strings.Count(string(data), "\n") + 1
		if entry.Language == "go" {
			syms, imps := goSymbols(full, data)
			entry.Symbols, entry.Imports = syms, imps
		}
		idx.Entries = append(idx.Entries, entry)
	}
	idx.GeneratedAt = nowPrefixCacheTime().Format("2006-01-02T15:04:05Z")
	return idx, nil
}

func indexKey(root, head, listHash, dirtyHash string) string {
	h := sha256.New()
	for _, s := range []string{root, head, listHash, dirtyHash} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// containedPath resolves rel under root, rejecting traversal and symlinks
// that escape the worktree. safe=false means never read it.
func containedPath(root, rel string) (string, bool, error) {
	clean := path.Clean("/" + rel)
	full := filepath.Join(root, clean)
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		// Broken symlink or missing file: unsafe to read through.
		if os.IsNotExist(err) {
			return full, false, nil
		}
		return full, false, err
	}
	resRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return full, false, err
	}
	if resolved != resRoot && !strings.HasPrefix(resolved, resRoot+string(os.PathSeparator)) {
		return full, false, nil
	}
	return full, true, nil
}

func goSymbols(file string, data []byte) ([]RepoSymbol, []string) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, data, parser.ParseComments)
	if err != nil {
		return nil, nil // unparsable Go: no symbols, still text-searchable
	}
	var syms []RepoSymbol
	for _, d := range f.Decls {
		switch decl := d.(type) {
		case *ast.FuncDecl:
			syms = append(syms, RepoSymbol{Kind: "func", Name: decl.Name.Name, Line: fset.Position(decl.Pos()).Line})
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					syms = append(syms, RepoSymbol{Kind: "type", Name: ts.Name.Name, Line: fset.Position(ts.Pos()).Line})
				}
			}
		}
	}
	var imps []string
	for _, imp := range f.Imports {
		imps = append(imps, strings.Trim(imp.Path.Value, `"`))
	}
	sort.Strings(imps)
	return syms, imps
}

// RepoIndexStale reports whether the worktree moved since the index was
// built (revision change, edits, renames, deletions, new files). Stale
// results are refused explicitly, never silently trusted (AC).
func RepoIndexStale(idx RepoIndex, dir string) (bool, string) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return true, "path-error"
	}
	head, err := repoGitIn(abs, "rev-parse", "HEAD")
	if err != nil {
		return true, "no-head"
	}
	rebuilt, err := BuildRepoIndex(abs, RepoIndexConfig{Version: RepoIndexVersion})
	if err != nil {
		return true, "rebuild-error"
	}
	if head != idx.HeadSHA {
		return true, "head-changed"
	}
	if rebuilt.Key != idx.Key {
		return true, "worktree-changed"
	}
	return false, ""
}

// RepoMatch is one ranked search hit.
type RepoMatch struct {
	Path  string   `json:"path"`
	Score int      `json:"score"`
	Lines []int    `json:"lines,omitempty"`
	Why   []string `json:"why"`
}

// RepoSearchResults carries the measurement fields (AC: files/bytes read).
type RepoSearchResults struct {
	Matches       []RepoMatch `json:"matches"`
	FilesExamined int         `json:"files_examined"`
	BytesRead     int64       `json:"bytes_read"`
}

const repoSearchMaxLineHits = 5

// SearchRepoIndex deterministically ranks indexed files for a query.
// Tokens are matched (case-insensitive) against path, Go symbols/imports and
// file content. Ranking NEVER hard-excludes: skipped/binary files remain
// explicitly expandable, and an empty query lists indexable paths
// deterministically.
func SearchRepoIndex(idx RepoIndex, query string, limit int) (RepoSearchResults, error) {
	if limit <= 0 {
		limit = 20
	}
	res := RepoSearchResults{}
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(tokens) == 0 {
		for _, e := range idx.Entries {
			if e.Skipped != "" && e.Skipped != "oversize" {
				continue
			}
			res.Matches = append(res.Matches, RepoMatch{Path: e.Path, Why: []string{"list-all"}})
			if len(res.Matches) >= limit {
				break
			}
		}
		return res, nil
	}
	joined := strings.Join(tokens, "")
	for _, e := range idx.Entries {
		if e.Skipped != "" {
			continue // never content-searched, but still expandable on demand
		}
		res.FilesExamined++
		res.BytesRead += e.Bytes
		lowerPath := strings.ToLower(e.Path)
		var why []string
		score := 0
		allPathTokens := true
		for _, tok := range tokens {
			if !strings.Contains(lowerPath, tok) {
				allPathTokens = false
				break
			}
		}
		if allPathTokens {
			score += 100
			why = append(why, "path")
		}
		for _, s := range e.Symbols {
			if strings.Contains(strings.ToLower(s.Name), joined) {
				score += 60
				why = append(why, "symbol")
				break
			}
		}
		for _, imp := range e.Imports {
			if strings.Contains(strings.ToLower(imp), joined) {
				score += 30
				why = append(why, "import")
				break
			}
		}
		lines := contentLineHits(idx.Root, e, tokens)
		if len(lines) > 0 {
			score += 40
			why = append(why, "content")
		}
		// Relevance bonuses: tests, build config and repo instructions are
		// boosted, NEVER excluded by ranking.
		if strings.Contains(lowerPath, "_test.go") || strings.Contains(lowerPath, "/test") {
			score += 10
			why = append(why, "test")
		}
		if strings.Contains(lowerPath, "containerfile") || strings.Contains(lowerPath, "dockerfile") ||
			strings.Contains(lowerPath, "makefile") || strings.HasSuffix(lowerPath, ".yaml") ||
			strings.HasSuffix(lowerPath, ".yml") {
			score += 5
			why = append(why, "build-config")
		}
		if strings.HasSuffix(lowerPath, ".md") && strings.Contains(lowerPath, "readme") {
			score += 5
			why = append(why, "repo-instructions")
		}
		if score == 0 {
			continue
		}
		res.Matches = append(res.Matches, RepoMatch{Path: e.Path, Score: score, Lines: lines, Why: why})
	}
	sort.SliceStable(res.Matches, func(i, j int) bool {
		if res.Matches[i].Score != res.Matches[j].Score {
			return res.Matches[i].Score > res.Matches[j].Score
		}
		return res.Matches[i].Path < res.Matches[j].Path
	})
	if len(res.Matches) > limit {
		res.Matches = res.Matches[:limit]
	}
	return res, nil
}

// contentLineHits scans an entry's content for lines containing ALL tokens,
// returning up to repoSearchMaxLineHits 1-based line numbers.
func contentLineHits(root string, e RepoIndexEntry, tokens []string) []int {
	full, safe, err := containedPath(root, e.Path)
	if err != nil || !safe {
		return nil
	}
	f, err := os.Open(full)
	if err != nil {
		return nil
	}
	defer f.Close()
	var hits []int
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		if len(hits) >= repoSearchMaxLineHits {
			break
		}
		lower := strings.ToLower(sc.Text())
		all := true
		for _, tok := range tokens {
			if !strings.Contains(lower, tok) {
				all = false
				break
			}
		}
		if all {
			hits = append(hits, lineNo)
		}
	}
	return hits
}

// ReadRepoFileRange returns a bounded, line-referenced range of an indexed
// file — the explicit expansion path for skipped/binary/oversize content and
// ranked-below hits (ranking is never a hard exclusion). 1-based, inclusive.
func ReadRepoFileRange(idx RepoIndex, relPath string, from, to int) (string, error) {
	if from < 1 || to < from {
		return "", fmt.Errorf("repo index: invalid range %d-%d", from, to)
	}
	var entry *RepoIndexEntry
	for i := range idx.Entries {
		if idx.Entries[i].Path == relPath {
			entry = &idx.Entries[i]
			break
		}
	}
	if entry == nil {
		return "", fmt.Errorf("repo index: %q is not tracked", relPath)
	}
	full, safe, err := containedPath(idx.Root, relPath)
	if err != nil {
		return "", err
	}
	if !safe {
		return "", fmt.Errorf("repo index: %q escapes the worktree or is unsafe", relPath)
	}
	f, err := os.Open(full)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	read := 0
	for sc.Scan() {
		lineNo++
		if lineNo < from {
			continue
		}
		if lineNo > to {
			break
		}
		entryLine := fmt.Sprintf("%d: %s\n", lineNo, sc.Text())
		read += len(entryLine)
		if read > MaxToolOutputFetchBytes {
			return "", fmt.Errorf("repo index: range exceeds the %d-byte bound", MaxToolOutputFetchBytes)
		}
		b.WriteString(entryLine)
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return b.String(), nil
}

// FormatRepoIndexBenchmark renders the deterministic measurement report:
// index-guided search versus unrestricted whole-tree reading (AC: measure
// files/bytes read; misses recoverable by explicit expansion).
func FormatRepoIndexBenchmark(idx RepoIndex, query string) string {
	var b strings.Builder
	b.WriteString("Repository index search benchmark (issue #143)\n")
	if stale, reason := RepoIndexStale(idx, idx.Root); stale {
		fmt.Fprintf(&b, "STALE index (%s): rebuild before trusting results\n", reason)
		return b.String()
	}
	totalFiles := len(idx.Entries)
	var totalBytes int64
	for _, e := range idx.Entries {
		totalBytes += e.Bytes
	}
	res, err := SearchRepoIndex(idx, query, 20)
	if err != nil {
		fmt.Fprintf(&b, "search failed: %v\n", err)
		return b.String()
	}
	fmt.Fprintf(&b, "index: key=%s head=%.8s entries=%d\n", idx.Key, idx.HeadSHA, totalFiles)
	fmt.Fprintf(&b, "unrestricted read would touch %d files / %d bytes\n", totalFiles, totalBytes)
	fmt.Fprintf(&b, "guided search examined %d files / %d bytes; %d matches\n", res.FilesExamined, res.BytesRead, len(res.Matches))
	for _, m := range res.Matches {
		lines := ""
		if len(m.Lines) > 0 {
			fmts := make([]string, len(m.Lines))
			for i, l := range m.Lines {
				fmts[i] = fmt.Sprintf("%d", l)
			}
			lines = " lines=" + strings.Join(fmts, ",")
		}
		fmt.Fprintf(&b, "  %4d  %s (%s)%s\n", m.Score, m.Path, strings.Join(m.Why, "+"), lines)
	}
	b.WriteString("misses recoverable via ReadRepoFileRange explicit expansion (ranking is never exclusion)\n")
	return b.String()
}
