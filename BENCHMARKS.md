# Coding-memory benchmark

**The largest improvement was in what Ohara left out.** On the same five
negative tasks, the starting store filled every pack. The revised store left
all five empty in both modes. Neither mode found the architectural decision
for "which component owns persistence".

## Reproduce

Run from the repository root in PowerShell. The measured code was
`182e24c` on Windows amd64 with Go 1.27.4.

```powershell
go version
go env GOOS GOARCH
go test -count=1 -v ./bench/retrieval -run '^TestCoding'
```

[TestCodingContext and TestCodingMetrics](bench/retrieval/coding_test.go)
print the cases and enforce the gates. Look for `cl100k_base=true` to compare
token figures. If the tokenizer cannot load, [token.Count](internal/token/count.go)
uses a word estimate and the efficiencies are not directly comparable.

## Measured results

Each row is the arithmetic mean over queries in that scenario. Displayed
ratios are truncated to three decimal places. Tests use the unrounded values.

| Scenario | Mode | Queries | Recall@3 | MRR@3 | Pack recall | Pack precision | Token efficiency |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Architecture | fts5 | 5 | 0.800 | 0.800 | 0.800 | 0.800 | 0.558 |
| Architecture | hybrid | 5 | 0.800 | 0.800 | 0.800 | 0.800 | 0.558 |
| Supersession | fts5 | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.666 |
| Supersession | hybrid | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.666 |
| Session isolation | fts5 | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.666 |
| Session isolation | hybrid | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.666 |
| Expired or archived | fts5 | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.691 |
| Expired or archived | hybrid | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.691 |
| Task relevance | fts5 | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.701 |
| Task relevance | hybrid | 4 | 1.000 | 1.000 | 1.000 | 1.000 | 0.701 |
| Abstention | fts5 | 5 | n/a | n/a | n/a | n/a | n/a |
| Abstention | hybrid | 5 | n/a | n/a | n/a | n/a | n/a |

Abstention has no relevant IDs. The useful measurement is how often a
negative request returned anything. All negative packs and Markdown primes
had zero tokens. A search hit does not imply injection.

| Mode | Nonempty searches | Nonempty packs | Nonempty Markdown primes |
| --- | ---: | ---: | ---: |
| fts5 | 3/5 | 0/5 | 0/5 |
| hybrid | 4/5 | 0/5 | 0/5 |

## What the tests measure

The [fixture](bench/retrieval/coding_test.go) opens a temporary SQLite
store per mode. It writes 18 labeled or distracting records via `AddMemory`,
then bulk seeds 150 similar build notes, for 168 records. The store is closed
and reopened before queries. This is a small, hand-authored regression set.
Queries reuse decisions and vocabulary. The build notes test crowding,
with little linguistic diversity.

- Architecture questions use titles, body text and an indirect paraphrase.
  A different project contains the same decision title.
- Supersession uses an explicit `SupersededBy` update for the cache and
  `InvalidateMemory` for the old export format. The test never asks Ohara
  to infer contradictory intent from two active notes.
- Session questions use `session:<id>` in search and `SessionID` for selection.
  Negative cases include a missing session and a third session. Unscoped
  search can return observations across sessions.
- Stale cases pair an expired migration instruction and an archived queue
  instruction with current replacements. Repository drift is outside this test.
- Webhook tasks distinguish retry jitter, deduplication and signature
  verification. The broad retry request needs both retry memories.

**Hybrid uses the deterministic hash embedder.** Ollama was unreachable
during this run. The benchmark calls [IndexEmbeddings](internal/store/hybrid.go)
for every ID and checks the indexed count. A probe for `webhook jitter`
returns the jitter fix in both modes and the deduplication pattern only in
hybrid. This checks participation of the vector lane. It does not measure
semantic retrieval, a live embedding model or PPR.

## Metrics and gates

The [goal](docs/design-audit.md) was recorded before implementation.
Every positive scenario must pass separately in each mode.

| Measurement | Definition | Minimum |
| --- | --- | ---: |
| Recall@3 | Distinct labeled IDs found in the first three search results divided by all labeled IDs | 0.80 |
| MRR@3 | Mean reciprocal rank of the first labeled search result, zero for a miss in the first three | 0.75 |
| Pack recall | Distinct labeled IDs selected divided by all labeled IDs | 0.80 |
| Pack precision | Distinct labeled IDs selected divided by selected items | 0.80 |
| Token efficiency | Sum of separately counted rendered titles and bodies for distinct labeled IDs divided by the token count of the complete Markdown pack | 0.50 |

For positive queries an empty pack scores zero on all pack metrics.
Efficiency treats the entire labeled title and visible body as relevant.
Headings, annotations, separators and unrelated items cost tokens. Separate
tokenization of the numerator makes this a proxy for useful content.
The denominator excludes diagnostics, transport wrappers and prime formatting.

The tests reject packs over the requested 180 tokens, forbidden IDs in
search or selection, forbidden titles in pack explanations and forbidden
bodies in rendered context. They check prime and pack selection parity.
No forbidden results or pack budget violations were observed. The negative
task results above have their own zero-injection gate.

## Comparison with the starting store

The same test on `ccc91c7` failed. These are measured comparisons for the
webhook scenario and all negative tasks. Small variations in tied baseline
ordering can change which items fit.

| Mode | Store | Task MRR@3 | Task pack recall | Task pack precision | Task efficiency | Nonempty negative packs |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| fts5 | starting | 1.000 | 1.000 | 0.178 | 0.151 | 5/5 |
| fts5 | revised | 1.000 | 1.000 | 1.000 | 0.701 | 0/5 |
| hybrid | starting | 0.833 | 0.750 | 0.166 | 0.125 | 5/5 |
| hybrid | revised | 1.000 | 1.000 | 1.000 | 0.701 | 0/5 |

Run this in PowerShell 7 from the measured revision to substitute the
original store files for this test only. A failing exit status is expected.

```powershell
$tmp = New-Item -ItemType Directory -Path (Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid()))
$replace = @{}
foreach ($file in 'memories.go','hybrid.go','ppr.go','pack.go','prime.go','pack_scoring.go') {
    $path = "internal/store/$file"
    $copy = Join-Path $tmp.FullName $file
    git show "ccc91c7:$path" | Set-Content -Encoding utf8NoBOM $copy
    $replace[(Resolve-Path $path).Path] = $copy
}
$overlay = Join-Path $tmp.FullName 'baseline.json'
@{Replace=$replace} | ConvertTo-Json | Set-Content -Encoding utf8NoBOM $overlay
go test -overlay $overlay -count=1 -v ./bench/retrieval -run '^TestCoding'
```

## LongMemEval-S

| Mode | Status |
| --- | --- |
| fts5 | No measurement this session |
| hybrid | **Invalid**. The prior bulk seed skipped embedding indexing. No replacement run. |

The cleaned dataset was absent. The [local runner](bench/run-benchmark-build.sh)
requires it. The [hybrid seeding regression test](bench/longmemeval/longmemeval_test.go)
checks indexing on a fixture. It cannot validate the old row. No throughput,
latency, agent success rate or cross-system comparison is claimed here.
