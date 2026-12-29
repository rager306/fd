# Code Intelligence and Verification

Use **GitNexus** (`gitnexus` CLI/MCP, store in `.gitnexus/`, kept out of git by `.git/info/exclude`) together with **`git grep`** for caller analysis, blast radius, and pre-commit diff checks, and run **`make check`** from the repository root for all local Go quality gates.

## Known Caveats

- **`.gitnexusignore` re-includes `api/cache/`:** GitNexus ignores bare directory names called `cache` by default (`DEFAULT_IGNORE_LIST`), which would hide the entire `api/cache/` package. Keep the repo-root `.gitnexusignore` entry `!cache/` and verify a package is indexed before trusting an empty result.
- **`codebase-memory-mcp` is available under project `root-fd`:** invoke it via MCP `mcp__codebase_memory_mcp_*` or its CLI; it indexes `api/cache/` directly. Refresh with `mcp__codebase_memory_mcp_index_repository /root/fd --mode full` after pulls or rebases; if `initialize` ever times out due to a stale `/tmp/cbm-daemon-0/*.anc` socket, restart the orphaned `--cbm-daemon-internal` daemon with `SIGTERM` and reconnect (`o2ctl mcp reconnect codebase-memory-mcp`).
- **Refresh the GitNexus index after pulling, rebasing, or merging:** run `gitnexus analyze --index-only` (writes no tracked files).

## Tool Map

| Need | Command |
| --- | --- |
| Refresh code graph | `gitnexus analyze --index-only` |
| Refresh codebase-memory-mcp index | `mcp__codebase_memory_mcp_index_repository /root/fd --mode full` (after pulls/rebases) |
| CBM symbol search / call tracing | `mcp__codebase_memory_mcp_search_graph`, `mcp__codebase_memory_mcp_trace_path` |
| Caller / blast-radius check | `node .gitnexus/run.cjs impact <symbol>` (confirm with `git grep -n <symbol>`) |
| Symbol context | `node .gitnexus/run.cjs context <symbol>` |
| Pre-commit change analysis | `node .gitnexus/run.cjs detect_changes` |
| Single-command local CI gate | `make check` (`fmt`, `vet`, `vet-integration`, `lint`, `test`, `test-python`, `vuln` with `-tags=go_json`) |
| Individual gates | `make fmt`, `make vet`, `make vet-integration`, `make lint`, `make test`, `make test-full`, `make test-python`, `make vuln` |
| Benchmarks / slim image build | `make bench`, `make docker-build` |

## Always Do

- **Check callers before editing a symbol.** Run `node .gitnexus/run.cjs impact <symbol>` plus `git grep -n <symbol>` before changing signatures, behavior, or removing code; state the callers you checked in the PR description.
- **Treat empty or `UNKNOWN` impact output as unknown, not unused.** Dynamic dispatch, interfaces, reflection, and bare-identifier references may produce zero graph edges; always confirm with `git grep` before modifying or deleting a symbol.
- **Run `make check` before committing or opening a PR.** This runs the native toolchain (Go `1.27.5`+, `golangci-lint` `v2.16.0` with `.golangci.yml`, `govulncheck`) with `-tags=go_json`, matching `.github/workflows/go-quality.yml`.
- **Keep published Compose ports on loopback (`127.0.0.1`).** Never expose `api`, `tei`, or `valkey` on `0.0.0.0`.
- **Keep `api/go.mod` and `api/go.sum` unchanged** unless a dependency change is explicitly scoped and justified.

## Never Do

- NEVER edit or delete a function, method, or type before checking its callers.
- NEVER treat an empty or `UNKNOWN` GitNexus impact verdict as proof that a symbol is unused without confirming via `git grep`.
- NEVER commit without running `make check` (and `node .gitnexus/run.cjs detect_changes` when code changes span multiple packages).
- NEVER report analysis from a stale GitNexus index as current after a rebase or merge; run `gitnexus analyze --index-only` first.

## Workflow and Knowledge Notes

- **Conversation language:** user-facing dialogue in this repository is **Russian**; reply and write user summaries in Russian.
- **Checked-out code wins over stale notes:** checked-out code, tests, and live configuration are authoritative over notes, plans, or comments; when they disagree, follow the code and update the stale note in the same change instead of following it.
- `docs/solutions/` — created on demand when `ce-compound` records a verified solution note (YAML frontmatter `module`, `tags`, `problem_type`); check it if present when implementing or debugging in a documented area.
- `.compound-engineering/artifacts/explainers/` — tracked longitudinal repository audit reports (`review-DD-MM-YYYY.md`/`.jsonl` and `manifest.json`).
- `CODING_STANDARDS.md` — rules for code defect classes in this repository; read before writing or reviewing code, and update when a change establishes or retires a rule.
- `REVIEW.md` — review policy and required evidence for this repository; read before reviewing code, and update when review expectations change.
- After a solved, verified problem, automatically invoke the `ce-compound` skill with `mode:non-interactive` at the completion checkpoint when the work corrected a wrong belief about how something behaves: an approach that failed, a review finding that exposed a real defect, or an assumption, document, or first diagnosis that turned out wrong. A naming, style, or preference change does not count. Work that went as first planned does not need it. Do not judge whether the lesson deserves a document: `ce-compound` decides whether it qualifies and what holds it (a test, a lint rule, a coding standard, or a learning), and writes nothing when nothing qualifies. Capture at the checkpoint so what it writes can ship in the PR that produced it, and only where the repository treats captured learnings as tracked, committed knowledge.
- Write every report, summary, or handoff to the user through the `ce-noslop` skill. This applies when you are the top-level agent writing to the user, not when you are a subagent reporting to its caller. Do not apply it to code, config, verbatim quotes, or text the user asked to post as written.
