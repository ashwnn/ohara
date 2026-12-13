<p align="center">
  <img src="assets/ohara.png" alt="Ohara" width="128" />
</p>

# Ohara

**Persistent memory for coding agents — one binary, one SQLite file, no cloud.**

A coding agent forgets everything when the session ends. Ohara fixes that:
the agent saves decisions, bug fixes and discoveries as they happen, and
recalls them in later sessions — across Claude Code, OpenCode, Cursor,
Gemini CLI, or any other MCP client. Retrieval is pure SQL, with no LLM
calls on the recall path. Everything stays on your machine unless you
explicitly point an embedding or dreaming endpoint somewhere remote.

Ohara is a fork of [Engram](https://github.com/Gentleman-Programming/engram)
by Gentleman-Programming. [MIT licensed](LICENSE).

## How it fits together

```
 Claude Code   OpenCode      Cursor     Gemini CLI any MCP client
      │            │            │            │            │
      │ MCP stdio  │ HTTP+plugin│ MCP stdio  │ MCP stdio  │ MCP stdio
      └────────────┴────────────┬────────────┴────────────┘
                                ▼
                      ┌──────────────────┐   single static Go binary,
                      │   ohara binary   │   no CGO
                      │                  │
                      │ save · search    │   retrieval: SQLite FTS5
                      │ prime · pack     │   (+ optional local embeddings)
                      │ dream · serve    │
                      └──────────────────┘
                                ▼
                      ┌──────────────────┐   memories, relation graph,
                      │   SQLite file    │   FTS5 index, embeddings, jobs
                      │    (.ohara/)     │
                      └──────────────────┘
```

The hot path never calls a model. Enrichment is a separate, explicit,
offline step:

```
hot path — every agent request       offline — `ohara dream` only

┌────────────────────────────────┐   ┌────────────────────────────────┐
│  mem_search / mem_pack / prime │   │  local LLM — llama.cpp, Ollama,│
│                                │   │  any OpenAI-compatible server  │
│  pure SQL — no network,        │   │                                │
│  no LLM, milliseconds          │   │  writes cue questions, derived │
│                                │   │  facts, supersession proposals │
└────────────────────────────────┘   └────────────────────────────────┘

Both lanes read and write the same SQLite store. Dreaming never runs
during a session; retrieval never calls a model.
```

## Install

**Build from source** (any platform with Go, the current recommended path):

```sh
git clone https://github.com/ashwnn/ohara.git
cd ohara
go build -o ohara ./cmd/ohara        # or: go install ./cmd/ohara
```

**Release binary** (Linux/macOS only):

```sh
curl -fsSL https://raw.githubusercontent.com/ashwnn/ohara/main/install.sh | sh
```

Note: tagged releases lag behind `main` — the v1 release predates the
retrieval-correctness and dreaming work. Build from source for the current
code. Windows is supported from source; the install script is Linux/macOS only.

## Quick start

Save a decision, then recall it — no configuration or embedding service
needed (this pins FTS5 mode; the database migrates itself on first run).
On PowerShell use `$env:OHARA_DATA_DIR = "..."` and
`$env:OHARA_RETRIEVAL_MODE = "fts5"` instead of the `export` line.

```sh
export OHARA_DATA_DIR=/tmp/ohara-demo OHARA_RETRIEVAL_MODE=fts5

ohara save "Storage boundary" \
  "Keep SQL inside the repository package. Handlers never open connections." \
  --kind decision --project ledger
# Memory saved (#1): Storage boundary

ohara save "N+1 query fix" \
  "Fixed N+1 on the invoice list by adding eager loading of line items." \
  --kind bugfix --project ledger
# Memory saved (#2): N+1 query fix
```

All output shown in this README is copied from real runs.

## Real-world examples

### 1. The agent recalls what it fixed last week — in different words

Monday, session 1: the agent fixes an N+1 query and saves the bugfix above.
Thursday, session 9: you ask it to work on invoice list performance. Neither
you nor the agent remembers the exact title — but the words overlap enough:

```sh
$ ohara search "eager loading invoices" --project ledger
Found 1 memories

[bugfix] N+1 query fix ( | project | tactical)
Fixed N+1 on the invoice list by adding eager loading of line items. Went from 41 queries to 2.
```

An agent does this through `mem_search` / `mem_pack` instead of the CLI,
but the store, the ranking and the result are the same.

### 2. Task packs inject what matters — and nothing when nothing matches

`pack` builds the small block of memory context an agent prepends to a
task. For a relevant task:

```sh
$ ohara pack --project ledger --task "improve invoice list query performance"
## Memory Context

## Project

**N+1 query fix** (bugfix)
Fixed N+1 on the invoice list by adding eager loading of line items. Went from 41 queries to 2.

*39 tokens | 1 items*
```

For an unrelated task in the same project, the correct answer is *nothing* —
a stale or irrelevant instruction in a prompt is worse than no instruction:

```sh
$ ohara pack --project ledger --task "resize avatar thumbnails"
No memory context available.
```

This abstention is deliberate and tested: on the benchmark fixture,
unrelated tasks went from 5/5 junk-filled packs to 0/5. A task pack can
always return empty, even with budget to spare.

### 3. The agent loop in practice

With `ohara setup opencode` (or `claude-code`, `cursor`, `windsurf`,
`gemini-cli`, `vscode-copilot`), the agent is instructed to:

1. **Save** (`mem_save`) immediately after a bug fix, design decision,
   discovery, or learned preference — with topic keys so evolving decisions
   update instead of duplicate.
2. **Search** (`mem_search` / `mem_context`) when you reference past work,
   and proactively when a task might have history.
3. **Close** each session with `mem_session_summary` — goal, discoveries,
   accomplished — so the next session can pick up the thread.

The OpenCode plugin additionally auto-starts the server, captures session
observations, and strips `<private>` tags before anything is written —
redaction is enforced again inside the binary before any database write.

### 4. Offline dreaming: a local model tidies memory while you're away

`ohara dream` is an explicit, offline pass over existing memories using a
local chat model. It writes search-only cue questions (bridging the
vocabulary gap between how memories are written and how they're queried),
extracts derived facts from long memories, and proposes supersessions:

```sh
ohara dream --project ledger --ops cues,facts,supersede \
  --url http://localhost:8091/v1 --model qwen --apply-supersession
```

Measured on the held-out DreamBench test split (see below): dreaming
roughly **doubled pack recall**, and applying supersession removed measured
stale-memory contamination entirely. It is a reviewed operation, not a
fire-and-forget one — see the caveats.

## Benchmark excerpts

Everything below is reproducible; full tables, commands, fixtures and
caveats are in [BENCHMARKS.md](BENCHMARKS.md).

**LongMemEval-S, full 500 questions, per-question isolation** — one memory
per session, 38–62 sessions per question, no dreaming:

| Mode | Recall@1 | Recall@5 | MRR |
| --- | ---: | ---: | ---: |
| fts5 (no embeddings at all) | 0.809 | 0.955 | 0.874 |
| hybrid + Qwen3-Embedding-0.6B (local) | 0.855 | 0.947 | 0.898 |

**DreamBench held-out test split** — paraphrase, supersession, buried-fact
and abstention tracks over fixture memories plus 200 noise memories:

| Mode | Search R@1 | Pack recall | Stale in pack |
| --- | ---: | ---: | ---: |
| fts5 baseline | 0.351 | 0.297 | 0.167 |
| fts5 + dream + apply supersession | 0.541 | 0.595 | **0.000** |
| hybrid-qwen baseline | 0.649 | 0.297 | 0.167 |
| hybrid-qwen + dream + apply supersession | 0.649 | 0.622 | **0.000** |

**Coding-memory regression suite** — 168-record fixture with labeled
distractors, gated in tests: search Recall@3 0.800–1.000 across all
scenarios, zero forbidden results, zero cross-session leakage, zero
nonempty packs on negative tasks.

## What the evidence does not support

Ohara's documentation practice is to publish negative results alongside
positive ones. Before relying on these numbers, read the caveats:

- **Dreaming is not a uniform win.** On LongMemEval-S it was neutral to
  slightly negative — it helps where a real vocabulary gap exists, not
  where lexical overlap is already high. Extraction cost is material
  (~8.7 GPU-minutes per question on an RTX 3070 for that corpus).
- **Pack precision drops when dreaming fills packs fuller** (e.g. 0.539 →
  0.326 on fts5): recall/precision trade-off, not a free lunch.
- **Small fixtures.** DreamBench is hand-written; the coding suite is a
  regression check, not evidence of general quality. Hash-embedded hybrid
  rows are controls and say nothing about semantic retrieval.
- **Supersession proposals over-fire** on highly similar texts. Treat
  `--apply-supersession` as a reviewed operation.
- **No productivity claim.** These tests measure retrieval, not whether
  agents finish tasks faster or write better patches. See the
  [design audit](docs/design-audit.md) for the full list of open risks.

## Interfaces

| Need | Interface |
| --- | --- |
| Save / search notes | CLI `save`/`search`, MCP `mem_save`/`mem_search` |
| Prepare a prompt briefing | CLI `prime`, MCP `mem_prime` (Markdown, JSON, XML) |
| Task-scoped context pack | CLI `pack`, MCP `mem_pack`, HTTP `POST /pack` |
| Session lifecycle | MCP `mem_session_start`/`mem_session_end`/`mem_session_summary` |
| Lineage & supersession | MCP `mem_supersedes`/`mem_lineage`/`mem_temporal_state` |
| Offline enrichment | CLI `dream` |
| Everything else | 36 `mem_*` MCP tools, a TUI, HTTP server, export/import, jobs |

Memory kinds: `decision`, `bugfix`, `discovery`, `pattern`, `procedure`,
`config`, `postmortem`, `identity`, `glossary`, `user_preference`.

Retirement is explicit: active retrieval honors replacement pointers and
validity windows. A later save with similar wording can leave both
decisions active — review the source before acting on a remembered
decision.

## Using it with your agent

```sh
ohara setup opencode       # OpenCode plugin (auto-start, capture, injection)
ohara setup claude-code    # Claude Code MCP config
ohara setup cursor         # Cursor MCP config
ohara setup gemini-cli     # Gemini CLI MCP config
ohara setup --check        # verify integration
```

Details in [docs/PLUGINS.md](docs/PLUGINS.md); operations in
[docs/OPERATIONS.md](docs/OPERATIONS.md); architecture in
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md); how Ohara compares to Mem0,
Zep, Letta and others in [docs/COMPARISON.md](docs/COMPARISON.md).

## Verify locally

```powershell
go vet ./internal/... ./cmd/... ./bench/...
go test ./internal/... ./cmd/...
go test -count=1 -v ./bench/retrieval -run '^TestCoding'
go test ./...
```
