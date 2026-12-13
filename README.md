<p align="center">
  <img src="assets/ohara.png" alt="Ohara" width="128" />
</p>

# Ohara

Ohara stores project decisions, bug fixes and other notes in a local SQLite
database. A coding agent can search them or request a short context pack for
the task at hand. Start with a decision you would otherwise have to explain
again after a session ends.

Ohara is a fork of [Engram](https://github.com/Gentleman-Programming/engram)
by Gentleman-Programming. See the [MIT license](LICENSE).

## Try it from source on Windows

Run this in a fresh PowerShell session at the repository root with Go
installed. The demo creates a temporary directory for the executable and
database. The environment variables apply to this shell.

```powershell
$demo = New-Item -ItemType Directory -Path (Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid()))
$env:OHARA_DATA_DIR = $demo.FullName
$env:OHARA_RETRIEVAL_MODE = "fts5"
go build -o "$demo/ohara.exe" ./cmd/ohara
& "$demo/ohara.exe" save "Storage boundary" "Keep SQL inside the repository package." --kind decision --project ledger
& "$demo/ohara.exe" search "storage boundary" --project ledger
& "$demo/ohara.exe" prime --project ledger --task "storage boundary" --explain
& "$demo/ohara.exe" pack --project ledger --task "resize avatar thumbnails"
```

Search and prime should show the storage decision. The last command should
say `No memory context available.` The example pins FTS5 so it does not need
an embedding service. See [CLI tests](cmd/ohara/main_test.go)
(`TestCmdSaveAndSearch`, `TestTaskPackAndPrimeCLI`) and
[retrieval mode tests](internal/store/memories_regression_test.go)
(`TestRegressionRetrievalMode`).

## Using context

| Need | Interface | Test |
| --- | --- | --- |
| Save a note or inspect matches | CLI `save` and `search`, MCP `mem_save` and `mem_search` | [MCP handler tests](internal/mcp/mcp_test.go) cover save and search in `TestHandleSaveDefaultProjectFillIn` and `TestHandleSearchAndCRUDHandlers` |
| Prepare a prompt | CLI `prime` or MCP `mem_prime`, with Markdown, JSON and XML output | [CLI format tests](cmd/ohara/main_test.go) and [MCP format tests](internal/mcp/mcp_test.go) |
| Request a task pack | CLI `pack`, MCP `mem_pack` or HTTP `POST /pack` | [TestTaskPackAndPrimeCLI](cmd/ohara/main_test.go), [TestTaskPackMCPTrustAndSession](internal/mcp/mcp_test.go), [TestTaskPackHTTP](internal/server/server_test.go) |

Use `--task` to narrow a pack or prime request. Selection keeps memories
that share at least half as many task terms as the strongest match. A task can return nothing, even with room left in the budget.
Omit the task for a general briefing. Use `--explain` for diagnostics.
[Selection tests](internal/store/task_context_test.go) and
[abstention tests](internal/store/task_evidence_test.go) cover these choices.

Pass `--session` or MCP `session_id` to include observations from that
session. Ordinary project search can also find observations across sessions.
Use `session:<id>` in a search query to restrict it. The
[coding benchmark](bench/retrieval/coding_test.go) checks scoped search,
pack and prime separately.

Retire old guidance explicitly. Active retrieval honors replacement pointers
and validity windows, as checked by
[TestCurrentMemoryWindow](internal/store/current_context_test.go).
A later save with similar wording can leave both decisions active.
Review the source before acting on a remembered decision.

## Optional offline dreaming

`ohara dream` explicitly enriches existing memories with a local,
OpenAI-compatible chat model; search, pack and prime never call it. For example:

```sh
ohara dream --project ledger --ops cues,facts,supersede --url http://localhost:8091/v1 --model qwen --json
```

The model receives the selected memory text, so use a trusted local endpoint.
`OHARA_DREAM_URL` defaults to `http://localhost:8080/v1`; `OHARA_DREAM_MODEL`
supplies the model name. Without `--project` all projects are eligible.
`--limit` caps memories per operation and `--concurrency` defaults to two.
Cues are search-only and are omitted from memory, file-context, pack and
search HTTP responses; long memories can produce derived facts that should be
reviewed against their sources. Context identifies these facts by source ID
and excludes them when their source is inactive. Supersession proposals create
relations; add `--apply-supersession` to update the replaced memories.
Failures are counted in the report and retried on the next run; the report
includes up to 20 redacted failure details, and the latest details are stored
in SQLite's `memory_jobs.last_error`. The CLI exits nonzero on failure.

## What the evidence supports

[BENCHMARKS.md](BENCHMARKS.md) reports search ranks, pack relevance, token
efficiency and empty-context cases, plus measured dreaming results. On the
held-out DreamBench test split, dreaming roughly doubled pack recall in every
retrieval mode; combined with supersession application it removed measured
stale-memory contamination, at the cost of lower pack precision. On
LongMemEval-S (500 questions, per-question isolation), fts5 reaches
Recall@5 0.955 without dreaming, and dreaming was neutral to slightly
negative there — it helps where a real vocabulary gap exists, not where
lexical overlap is already high. Both tested modes missed a paraphrase
about which component owns persistence. Hash-embedded hybrid rows are a
control and cannot establish semantic recall; the local-embedding rows use
Qwen3-Embedding-0.6B. The pack budget covers selection.
Prime formatting and explanations can add tokens afterward
([rendering tests](internal/store/task_context_test.go)).

See the [design audit](docs/design-audit.md) for tradeoffs and open risks.
These tests do not establish that agents finish coding tasks faster or
produce better patches.

## Verify locally

```powershell
go vet ./internal/... ./cmd/... ./bench/...
go test ./internal/... ./cmd/...
go test -count=1 -v ./bench/retrieval -run '^TestCoding'
go test ./...
```
