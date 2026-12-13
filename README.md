<p align="center">
  <img src="assets/ohara.png" alt="Ohara" width="128" /><br>
  <strong>Ohara</strong><br>
  <em>Persistent memory with typed retrieval, conflict detection, and context injection for AI coding agents</em>
</p>

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

---

> **Ohara** is a fork of [**Engram**](https://github.com/Gentleman-Programming/engram) by [**Gentleman-Programming**](https://github.com/Gentleman-Programming). The core memory system and MCP architecture were built by the Engram authors. This fork adds typed memory, conflict detection, relation graphs, hybrid search, and context injection for multi-project, multi-agent workflows.

---

## What It Is

A single Go binary that gives AI coding agents persistent, searchable, structured memory across sessions and projects. One binary, one SQLite file. No runtime dependencies.

Agents forget everything when a session ends. Ohara stores what they learn — architectural decisions, bug fixes, patterns, procedures — and injects relevant context at the start of the next session so they don't repeat mistakes or re-discover what was already known.

## Architecture

```mermaid
%%{init: {'theme': 'dark', 'themeVariables': { 'primaryColor': '#6366f1', 'primaryTextColor': '#fff', 'primaryBorderColor': '#818cf8', 'lineColor': '#94a3b8', 'secondaryColor': '#10b981', 'tertiaryColor': '#f59e0b'}}}%%
graph TB
    subgraph Agents["AI Agents"]
        direction LR
        OC["OpenCode (native)"]
        CC["Claude Code (MCP)"]
        GC["Gemini CLI (MCP)"]
        ANY["Any MCP client"]
    end

    subgraph Ohara["Ohara (single binary)"]
        direction TB
        CLI["CLI: search, save, prime, validate, doctor, consolidate"]
        MCP["MCP Server: 35 tools via stdio"]
        HTTP["HTTP API: port 7331"]
    end

    subgraph Storage["Storage Layer"]
        direction LR
        DB["SQLite + FTS5: ~/.local/share/ohara/"]
        EMB["Embeddings: Ollama (opt-in)"]
        REL["Relations: memory_relations table"]
        AUD["Audit Log: append-only"]
    end

    subgraph Output["Output Formats"]
        direction LR
        PACK["Context Pack: token-budgeted JSON"]
        PRIME["Prime Pack: markdown for system prompt"]
        SYNC["Git Sync: .ohara/*.jsonl"]
    end

    OC -->|native plugin| MCP
    CC -->|MCP stdio| MCP
    GC -->|MCP stdio| MCP
    ANY -->|MCP stdio| MCP
    CLI --> DB
    MCP --> DB
    HTTP --> DB

    DB --> EMB
    DB --> REL
    DB --> AUD

    DB --> PACK
    DB --> PRIME
    DB --> SYNC

    style Agents fill:#1e293b,stroke:#6366f1,stroke-width:2px,color:#fff
    style Ohara fill:#1e293b,stroke:#10b981,stroke-width:2px,color:#fff
    style Storage fill:#1e293b,stroke:#f59e0b,stroke-width:2px,color:#fff
    style Output fill:#1e293b,stroke:#ec4899,stroke-width:2px,color:#fff
```

**What this diagram shows:**

- **Top row**: Any AI agent (OpenCode, Claude Code, Gemini CLI, or any MCP-compatible client) connects to Ohara
- **Middle row**: Ohara exposes three interfaces: CLI for humans, MCP server for agents, HTTP API for programmatic access
- **Bottom two rows**: All data flows through SQLite with FTS5 full-text search. Optional features (embeddings, relations, audit) are sidecars layered on top
- **Rightmost column**: Memory can be exported as JSON (context pack), Markdown (prime pack), or synced as JSONL to git

## How It Works

```mermaid
%%{init: {'theme': 'dark', 'themeVariables': { 'primaryColor': '#6366f1'}}}%%
sequenceDiagram
    participant A as Agent
    participant O as Ohara
    participant S as SQLite

    Note over A,S: Session 1 (first encounter)
    A->>O: mem_save(<br/>title="Fixed N+1 in UserList",<br/>type=bugfix,<br/>domain=database)
    O->>S: 1. Persist to memory_items<br/>2. Index in FTS5<br/>3. Write audit log
    O->>O: Run conflict detection<br/>against existing memories
    O->>O: Async: embed via Ollama<br/>(if hybrid mode enabled)
    A->>O: mem_session_summary(<br/>Goal, Discoveries,<br/>Accomplished, Next Steps)
    O->>S: Store session summary<br/>(episodic record)

    Note over A,S: Hours or days later
    A->>O: mem_prime(<br/>project_id="myapp",<br/>budget_tokens=2000)
    O->>S: Gather scored knowledge candidates<br/>(episodes opt in via session_id)
    O->>O: Rank by relevance, recency,<br/>usage and outcomes
    O-->>A: Markdown sections:<br/>Decisions / Patterns / Known Failures<br/>/ Procedures / Reference / …

    A->>O: mem_search(<br/>"auth middleware",<br/>domain=auth)
    O->>S: FTS5 search + optional<br/>embedding hybrid (RRF blend)
    O->>O: Recompute relevance<br/>(fresh access_count)
    O-->>A: Ranked results with<br/>relevance_score + conflicts
```

**What happens in each step:**

1. **Session 1**: Agent makes a discovery (e.g., fixed a bug). It calls `mem_save` with the title, what was done, and why. Ohara stores the memory in SQLite with domain/kind/classification tags, indexes in FTS5 for keyword search, runs conflict detection, and optionally generates embeddings via Ollama (async, non-blocking).

2. **Session end**: Agent calls `mem_session_summary` with what was accomplished. This stores an episodic record that can later be consolidated into semantic knowledge.

3. **Session 2**: Agent starts fresh but calls `mem_prime` to get context. Ohara fetches Knowledge-tier memories (decisions, patterns, procedures), filters by project and domain, scores by recency, access frequency, and outcome history, and returns markdown ready to paste into the system prompt.

4. **During work**: Agent searches with `mem_search`. Ohara blends FTS5 plus embeddings (if hybrid enabled), surfaces any conflicts (superseded memories that are still active), and returns ranked results with relevance scores.

### Memory lifecycle

```mermaid
%%{init: {'theme': 'dark', 'themeVariables': { 'primaryColor': '#6366f1'}}}%%
stateDiagram-v2
    [*] --> Active: mem_save
    
    note right of Active
        Default state.
        Full-text indexed.
        Ranked in results.
    end note

    Active --> Active: mem_update
    note right of Active: revision++ (audit trail)

    Active --> Expired: auto-expire
    note right of Expired: relevance_score lt floor<br/>OR expires_at reached

    Active --> Archived: mem_forget
    note right of Archived: soft-delete with reason<br/>(creates "supersedes" relation)

    Active --> Superseded: replacement
    note right of Superseded: newer memory<br/>replaces old one

    Active --> Candidate: consolidation
    note right of Candidate: heuristic groups<br/>episodic memories

    Candidate --> Active: agent review
    note right of Active: promotion to semantic<br/>(knowledge tier)

    Expired --> Archived: background sweep
    Superseded --> Archived: background sweep

    Archived --> [*]
    note right of Archived: Soft-deleted.<br/>Queryable for history.

    %% Styles
    classDef active fill:#22c55e,stroke:#10b981,stroke-width:2px,color:#fff
    classDef expired fill:#f59e0b,stroke:#d97706,stroke-width:2px,color:#fff
    classDef archived fill:#64748b,stroke:#475569,stroke-width:2px,color:#fff
    classDef candidate fill:#a855f7,stroke:#9333ea,stroke-width:2px,color:#fff
    classDef superseded fill:#ef4444,stroke:#dc2626,stroke-width:2px,color:#fff

    class Active active
    class Expired expired
    class Archived archived
    class Candidate candidate
    class Superseded superseded
```

**What each state means:**

- **Active**: the memory is alive and appears in search results. This is where most memories live.
- **Expired**: relevance dropped below threshold (older, unaccessed) OR an explicit TTL was set and passed.
- **Archived**: manually forgotten via `mem_forget` (with reason) OR auto-archived after being superseded or expired. Still in database for audit, excluded from results.
- **Superseded**: a newer memory explicitly replaced this one. The old one is kept for history but marked superseded.
- **Candidate**: consolidation algorithm grouped this with related memories. Needs agent review before promotion back to Active.

## Memory Model

Ohara uses typed memory kinds, each with different durability and injection priority:

| Kind | What it stores | Default classification | Included in `prime` |
|------|---------------|----------------------|:---:|
| `decision` | Architectural or design choices | foundational | always |
| `procedure` | Verified step-by-step workflows | foundational | always |
| `pattern` | Recurring solutions and conventions | tactical | always |
| `bugfix` | Root cause + resolution of bugs | tactical | always |
| `learned` | Non-obvious discoveries and gotchas | tactical | always |
| `discovery` | Raw session notes and memories | observational | only with `--include-episodes` |

**Classification tiers** control shelf life and injection priority:
- **foundational** — never auto-pruned, always included in context injection
- **tactical** — pruned when relevance decays below threshold
- **observational** — short TTL, excluded from injection by default

## Feature Reasoning

Each feature was motivated by a specific failure mode identified through comparative analysis of [Mulch](https://github.com/jayminwest/mulch), [Graphiti/Zep](https://github.com/getzep/graphiti), [Mem0](https://github.com/mem0ai/mem0), [Letta/MemGPT](https://github.com/letta-ai/letta), and current agent memory research (CoALA, Mem0, MemRL, AgeMem surveys).

### Domain scoping

**Problem**: All memories for a project queried together. As projects grow, search returns noise across unrelated subsystems — auth results mixed with deployment results mixed with database results.

**Why**: Every subsequent feature (consolidation, conflict detection, context injection) becomes more useful when scoped to a domain rather than operating across a flat global pool. Domain is the single highest-leverage field.

### Evidence and provenance fields

**Problem**: Memories have no machine-readable link to commits, issues, or files that justify them. Over time it becomes impossible to audit whether a `decision` is still valid or which file it applies to.

**Why**: Mulch treats evidence as first-class schema. It enables file-targeted context packs, reduces irrelevant retrieval, and makes memories maintainable across code churn.

### Context injection (`ohara prime`)

**Problem**: Raw JSON retrieval wastes context tokens on scaffolding. Agents spend tokens parsing structure instead of acting on substance.

**Why**: Mulch's `prime` emits compact markdown designed for direct injection into a system prompt. The two-tier model (Knowledge tier injected by default, Episode tier opt-in) prevents session noise from crowding out high-signal decisions and patterns.

`ohara prime --project myapp --session session-id --kinds decision,pattern --files path/to/file --format json` uses the same scored selection as `mem_prime`. Omit `--session` (or `session_id` for MCP) to exclude episode memories. Formats are `md`, `json`, and `xml`; the default budget is 2000 tokens and the maximum is 8000.

Use `ohara prime --project myapp --task "implement webhook retries" --explain` to rank task matches and explain selections. `ohara pack` accepts the same `--task` hint and its `--explain` shows scores; MCP `mem_prime`, `mem_pack`, and `mem_pack_explain` accept `task`, and `mem_prime` also accepts `explain`.

### Lifecycle forgetting and consolidation maintenance

**Problem**: Old, unused memories accumulate and never get cleaned up. Candidate memories from consolidation sit unreviewed and pile up.

**Why**: The `ohara maintain` lifecycle pass decays `utility_weight` for old, unaccessed memories (non-foundational), archives stale consolidation candidates, and archives memories whose utility dropped too low. An opt-in `Scheduler` runs this on a background goroutine at configurable intervals. Foundational memories are always protected from decay and archive.

### Relevance scoring with temporal decay

**Problem**: Two `active` memories treated as equally relevant regardless of access patterns. An 8-month-old unaccessed memory ranks the same as one used yesterday.

**Why**: Research on temporal decay (AgeMem, MemoryAgentBench) shows that scoring by recency + access frequency materially improves retrieval precision. The formula `fts5_rank × decay_factor × log(1 + access_count) × outcome_boost` gives four independent signals.

### Outcome tracking

**Problem**: No feedback loop on whether a memory was *correct*. A bugfix whose resolution was wrong is treated identically to one verified ten times.

**Why**: Evo-Memory research identifies outcome tracking as the simplest precursor to RL scoring. Success/failure counts feed into `outcome_boost` in the relevance formula.

### Actor-aware writes (`written_by`)

**Problem**: Multiple agents (OpenCode, Claude Code, consolidation jobs, git imports) write to the same DB with no source tracking. A consolidation job's inference is treated as user ground-truth at retrieval time.

**Why**: Mem0 Group-Chat v2 identified this as a systematic error vector in multi-agent systems. Tagging writes as `user`, `agent`, `consolidation`, or `import` lets the receiving agent weight inferences lower than verified facts.

### Conflict detection and resolution

**Problem**: Two memories with contradictory advice (e.g., "use WAL mode" vs "disable WAL for replicas") both surface in results with no warning.

**Why**: Mem0's four-choice Update Resolver (add/merge/invalidate/relate/suppress) models all real-world conflict patterns. Surface-time conflict detection catches contradictions that slip through save-time checks.

### Relation graph

**Problem**: All memories are flat rows with no expressed relationships. If a `decision` caused three `bugfix` entries, that structure is invisible.

**Why**: Mem0 graph and MAGMA research show that typed relations (`caused`, `resolves`, `supersedes`, `implements`, `contradicts`) enable traversal queries that flat search cannot answer — "what did this decision lead to?" or "which memories resolve this pattern?"

### Hybrid retrieval (FTS5 + embeddings)

**Problem**: FTS5 is keyword-frequency matching. "Failed auth middleware" misses "JWT verification race condition" despite being semantically identical.

**Why**: Mem0 (arXiv:2504.19413) shows 26% relative improvement in recall with hybrid BM25 + vector retrieval. The zero-LLM-at-retrieval constraint (from Graphiti) keeps query latency deterministic.

### Consolidation

**Problem**: Session memories accumulate as raw episodic records and are never abstracted into durable knowledge. Over time, episode noise crowds out high-signal semantic memories.

**Why**: CoALA and AgeMem research identify episodic-to-semantic consolidation as the highest-leverage improvement for long-running agents. The heuristic grouping step runs in background (sleep-time compute from Letta); agent curation remains mandatory before promotion.

### Secret redaction

**Problem**: Agents may accidentally persist API keys, tokens, or credentials in memory content.

**Why**: Regex-based pre-write redaction (GitHub tokens, OpenAI keys, etc.) runs before any content touches the database. This is defense-in-depth alongside the plugin-side stripping.

## Features

- **Typed memory** — 6 memory kinds (`decision`, `procedure`, `pattern`, `bugfix`, `learned`, `discovery`) with classification tiers (foundational, tactical, observational) controlling shelf life and injection priority
- **Domain scoping** — memories scoped by subsystem (`auth`, `database`, `api`) to prevent cross-concern noise in retrieval
- **Context injection** — `ohara prime` builds token-budgeted markdown packs for direct system prompt injection (Knowledge tier by default, Episode tier opt-in)
- **Relevance scoring** — temporal decay, access frequency, and outcome tracking combine into a composite score that ranks results by actual utility
- **Conflict detection and resolution** — save-time and retrieval-time contradiction surfacing with a 5-action resolver (add, merge, invalidate, relate, suppress)
- **Relation graph** — typed directional links between memories (`caused`, `resolves`, `supersedes`, `implements`, `contradicts`) enabling traversal queries
- **Hybrid retrieval** — FTS5 + optional Ollama embedding sidecar with Reciprocal Rank Fusion, zero LLM calls at query time
- **PPR graph reranker** — Personalized PageRank engine that propagates relevance through the typed relation graph, boosting multi-hop recall without LLM calls (flag-gated, off by default)
- **Consolidation** — heuristic grouping of episodic memories into candidates for promotion to semantic knowledge, with mandatory agent review
- **Actor-aware writes** — source tracking (`user`, `agent`, `consolidation`, `import`, `system`) so agents can weight inferences lower than verified facts
- **Secret redaction** — regex-based pre-write redaction strips tokens and keys before they touch the database
- **35 MCP tools** — save, search, retrieve, link, consolidate, feedback, outcomes, conflict resolution, entity extraction, graph traversal, file-aware retrieval, and pack explain
- **Durable post-write pipeline** — memory writes enqueue SQLite-backed jobs (`memory_jobs`) for embedding/entity/relation/utility processing; writes stay fast and reliable
- **True hybrid fusion** — rank-level RRF fusion for FTS + vector lanes, with deterministic FTS fallback if embeddings are unavailable
- **Configurable passive capture** — OpenCode plugin observation capture via `OHARA_PASSIVE_CAPTURE_LEVEL=off|prompts|metadata|tools|full`
- **Multi-agent** — OpenCode native plugin, MCP stdio for Claude Code / Gemini CLI / any MCP client, HTTP API
- **Git sync** — JSONL mirror for repo-portable project memory with union merge strategy
- **Schema validation and health checks** — `ohara validate` for CI, `ohara doctor --fix` for periodic maintenance

Example runtime commands:

```bash
OHARA_RETRIEVAL_MODE=hybrid OHARA_EMBEDDING_BACKEND=ollama ohara serve
ohara jobs run --once
ohara pack --project my-project --explain
```

Retrieval defaults to `auto`, using hybrid when embeddings are available and FTS5 otherwise. Set `OHARA_RETRIEVAL_MODE=fts5` to disable the vector lane explicitly.

## Production Ready

Ohara is production-oriented for local, source-built use:

- GitHub Releases provide signed-source, checksum-verified binaries for Linux and macOS
- Local-first by default: HTTP binds to loopback; Unix socket mode is available for single-user setups
- Operational tooling: `ohara check`, `ohara validate`, `ohara doctor`, `ohara backup`, and `ohara maintain`
- Recovery path: SQLite snapshots plus import/export and git-sync JSONL mirrors

Start with the install section below, then see the [docs/](docs/) folder for runbooks and reference material: [Architecture](docs/ARCHITECTURE.md), [Operations](docs/OPERATIONS.md), [Plugins](docs/PLUGINS.md), [Benchmarks](docs/BENCHMARKS_RESULTS.md), and [Multi-system comparison](docs/COMPARISON.md).

## Project Notes

- **License**: [MIT](LICENSE)
- **Install options**: one-command installer, manual release downloads, or source build fallback
- **No TUI**: CLI and MCP are the production interface
- **Docs**: see [docs/](docs/) for architecture, operations, and plugin setup

## License

[MIT](LICENSE). Built on the Engram core memory system (MIT).

## Install

One-command install (latest release):

```bash
curl -fsSL https://raw.githubusercontent.com/ashwnn/ohara/main/install.sh | sh
```

Install a pinned version:

```bash
OHARA_VERSION=v1 curl -fsSL https://raw.githubusercontent.com/ashwnn/ohara/main/install.sh | sh
```

Build from source via installer fallback:

```bash
OHARA_FROM_SOURCE=1 curl -fsSL https://raw.githubusercontent.com/ashwnn/ohara/main/install.sh | sh
```

Verify install:

```bash
ohara --version
```

Supported release artifacts:

- Linux x86_64 (`linux-amd64`)
- Linux arm64 (`linux-arm64`)
- macOS x86_64 (`darwin-amd64`)
- macOS arm64 (`darwin-arm64`)

Manual install from GitHub Releases:

1. Open https://github.com/ashwnn/ohara/releases
2. Download `ohara-<tag>-<os>-<arch>.tar.gz` and `checksums.txt`
3. Verify checksum (`sha256sum -c checksums.txt` or `shasum -a 256`)
4. Extract and copy `ohara` into `~/.local/bin`

Uninstall:

```bash
rm -f ~/.local/bin/ohara
```

## Maintainer Release Process

Tag and push a semantic version; GitHub Actions handles build and release publication:

```bash
git tag v1
git push origin v1
```

The release workflow runs tests, builds archives for supported targets, writes `checksums.txt`, and uploads all artifacts to GitHub Releases.

For exhaustive benchmark validation, use the local benchmark-build path instead
of GitHub Actions:

```bash
./bench/run-benchmark-build.sh
```

That script uses the official cleaned LongMemEval dataset from
`bench/longmemeval/data/longmemeval_s_cleaned.json` when present and runs both
`fts5` and deterministic `hybrid` modes locally.

The full 500-question LongMemEval-S run (18,460 sessions) completes in roughly
75 minutes (both modes) after seeding and query-path optimizations; see
[BENCHMARKS.md](BENCHMARKS.md) for measured results and methodology. The 30-question
curated fixture gate runs in well under a second and is the CI-friendly path.
