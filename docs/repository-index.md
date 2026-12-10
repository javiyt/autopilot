# Deterministic repository index (issue #143)

Find relevant repository context without routinely reading entire trees or
large files. A lightweight, project-scoped index over git-tracked paths —
pure Go (Raspberry Pi ARM64 friendly), **no embeddings, no extra LLM
calls**, fully deterministic.

Enable with `repo_index.enabled: true` (`version: 1`). Default off: the
existing tools keep the full search surface, byte-identical.

## Index

`BuildRepoIndex(dir, cfg)` indexes git-tracked files with:

- **Language classification** by extension (Go, markdown, YAML, JSON,
  shell, gomod, build files, text).
- **Go AST symbols and imports** (top-level funcs/types with 1-based line
  numbers) via `go/parser` — unparsable Go stays text-searchable.
- **Configurable policies** for binary (NUL-detected), generated/vendor
  content (default skip dirs: `vendor`, `node_modules`, `.git`, `dist`,
  `build` — configurable via `skip_dirs`), secret files (`.env*`,
  `*.pem`, `*.key`, `*secret*`, `*credential*`) and resource bounds
  (`max_files` default 20000, `max_file_bytes` default 1 MiB).

The index **key** covers repository root + HEAD revision + tracked-file
list + worktree dirtiness (`git status --porcelain`), so edits, renames,
deletions, new files and revision changes all invalidate it.
`RepoIndexStale` refuses stale results explicitly — never silently trusted.

## Search and expansion

- `SearchRepoIndex(idx, query, limit)` — deterministic bounded ranking:
  path token match (+100), Go symbol match (+60), import match (+30),
  content line match with **line references** (+40). Tests, build config
  and repo instructions get relevance bonuses — ranking is **never a hard
  exclusion** of required files.
- An empty query lists indexable paths deterministically (no ranking).
- `ReadRepoFileRange(idx, path, from, to)` — explicit expansion with
  1-based line references and the #139 byte bound. Works for
  policy-skipped and ranked-below entries: misses are always recoverable.
- Results carry `FilesExamined` / `BytesRead` measurement fields (AC:
  measure files/bytes read versus unrestricted search).

## Safety

- **Worktree containment**: every path resolves inside the worktree;
  traversal (`../`) and symlinks escaping the tree are refused.
- **Secret exclusion**: secret-named files are indexed as paths only
  (`skipped: secret`), never content-searched.
- **Project isolation**: indexes are built per worktree root; keys mix in
  the root, so no cross-project leakage.
- Untracked files are never indexed or readable through the index.

## CLI

```
pi-autopilot repo-search <dir> <query words...>
```

Offline benchmark-style report: index key + HEAD, unrestricted vs guided
files/bytes, ranked matches with line references, stale-index guard. No
network, no inference.

`pi-autopilot doctor` reports the effective repo-index state.

## Tests

`repoindex143_test.go` covers: Go + generic fixtures (impl/tests/contracts
located with line references), AST symbols/imports, binary/secret/vendor
policies, ranged retrieval with line references, traversal/untracked/
invalid-range refusal, dirty-worktree and new-commit staleness, benchmark
determinism and stale refusal, config validation.