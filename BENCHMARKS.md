# Coding-memory benchmark

**The largest improvement was in what Ohara left out.** On the same five
negative tasks, the starting store filled every pack. The revised store left
all five empty in both modes. Neither mode found the architectural decision
for "which component owns persistence".

## Reproduce

Run from the repository root in PowerShell. The measured code was
`1d93d0a` on Windows amd64 with Go 1.27.4.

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
| Task relevance | fts5 | 4 | 1.000 | 1.000 | 1.000 | 0.875 | 0.621 |
| Task relevance | hybrid | 4 | 1.000 | 1.000 | 1.000 | 0.875 | 0.621 |
| Multi-aspect task | fts5 | 3 | 1.000 | 1.000 | 1.000 | 0.888 | 0.651 |
| Multi-aspect task | hybrid | 3 | 1.000 | 1.000 | 1.000 | 0.888 | 0.651 |
| Abstention | fts5 | 5 | n/a | n/a | n/a | n/a | n/a |
| Abstention | hybrid | 5 | n/a | n/a | n/a | n/a | n/a |

Abstention has no relevant IDs. The useful measurement is how often a
negative request returned anything. All negative packs and Markdown primes
had zero tokens. A search hit does not imply injection.
The separate retrieval fixture gates abstention on no expected or forbidden
search hits and an empty task pack; nonempty explicit searches are reported
separately without a score threshold.

| Mode | Nonempty searches | Nonempty packs | Nonempty Markdown primes |
| --- | ---: | ---: | ---: |
| fts5 | 3/5 | 0/5 | 0/5 |
| hybrid | 4/5 | 0/5 | 0/5 |

## Task selection trade-off

Task packs keep candidates whose term overlap is at least half the best
match (and at least two distinct terms for multi-term tasks). An earlier
revision kept only candidates tied for the best overlap. On this fixture
that rule scored 1.000 pack precision on both task scenarios, but it
depends on every relevant memory sharing the same number of task terms.
The half-best rule passes all gates at the cost shown above: one extra
related webhook memory in one task query and one multi-aspect query.

## Regression check against curated benchmarks

Stricter selection must not cost recall elsewhere. These are the existing
curated fixtures, run per commit with `-enforce=false` so that every metric
is reported. Values are passed cases, Recall@5 and MRR. `ccc91c7` is the
starting store, `780277c` is the first revision of this work, and `1d93d0a`
is the measured code.

| Benchmark | Mode | `ccc91c7` | `780277c` | `1d93d0a` |
| --- | --- | --- | --- | --- |
| LongMemEval curated (30) | fts5 | 30, 1.000, 1.000 | 30, 1.000, 0.983 | 30, 1.000, 0.983 |
| LongMemEval curated (30) | hybrid | 30, 1.000, 0.803 | 30, 1.000, 0.967 | 30, 1.000, 0.967 |
| LoCoMo curated (10) | fts5 | 8, 0.800, 0.550 | 7, 0.700, 0.520 | 8, 0.800, 0.545 |
| LoCoMo curated (10) | hybrid | 9, 0.900, 0.528 | 9, 0.900, 0.653 | 9, 0.900, 0.603 |
| BEAM curated (28) | fts5 | 22, 0.786, 0.688 | 18, 0.643, 0.589 | 22, 0.786, 0.688 |
| BEAM curated (28) | hybrid | 23, 0.821, 0.667 | 21, 0.750, 0.643 | 23, 0.821, 0.667 |

`780277c` made explicit search return nothing when a query shared a single
term with the corpus, which cost BEAM and LoCoMo probes such as "What is
Ohara's policy on CGO?". `1d93d0a` keeps explicit search best-effort and
applies abstention only to task packs. BEAM matches the starting store in
both modes. LoCoMo fts5 recovers the lost probe, with MRR 0.545 against
0.550. LongMemEval fts5 still ranks one question second rather than first,
and LoCoMo hybrid MRR sits between the two earlier commits.

The [retrieval fixture](bench/fixtures/retrieval_fixture.json) at `1d93d0a`:

| Mode | Recall@1 | Recall@3 | MRR | Abstention false positives | Nonempty search on abstention | Passed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| fts5 | 0.831 | 0.983 | 0.904 | 0.000 | 0.667 | 68/70 |
| hybrid-deterministic | 0.847 | 0.983 | 0.912 | 0.000 | 0.833 | 69/70 |

Reproduce for one commit (PowerShell, from a checkout of that commit):

```powershell
foreach ($r in "run-longmemeval","run-locomo","run-beam","run-retrieval") { go build -o "$env:TEMP/$r.exe" "./bench/cmd/$r" }
foreach ($m in "fts5","hybrid") {
  & "$env:TEMP/run-longmemeval.exe" -fixture bench/longmemeval/fixture.json -dataset "" -enforce=false -skip-latency -json -mode $m
  & "$env:TEMP/run-locomo.exe" -enforce=false -skip-latency -json -mode $m
  & "$env:TEMP/run-beam.exe" -enforce=false -skip-latency -json -mode $m
}
& "$env:TEMP/run-retrieval.exe" -enforce=false -sweep
```

Read `overall_metrics` in each JSON report. All hybrid figures use the
deterministic hash embedder and say nothing about semantic retrieval.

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
- Multi-aspect tasks each span two unrelated decisions, such as retry jitter
  plus signature checks. Keeping only the single best match fails them.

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

Protocol: the [per-question runner](bench/longmemeval/perquestion.go) isolates
every question in its own temporary store containing only that question's
haystack sessions, one memory per session. Search is scored against
`answer_session_ids`: headline recall counts any answer session in the top k,
and all-answer recall is reported alongside. `_abs` abstention questions run
but are excluded from averages. The full dataset is 500 questions, 470 scored,
38-62 sessions per question (mean 47.7). Measured on
`longmemeval_s_cleaned.json` (277 MB, gitignored), k=5, depth 10. Code:
`3164a9c`, Windows amd64, Go 1.27.4.

Full-500 results without dreaming, overall rows:

| Mode | Recall@1 | Recall@3 | Recall@5 | Recall@10 | All@5 | MRR | nDCG@10 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| fts5 | 0.809 | 0.930 | 0.955 | 0.979 | 0.815 | 0.874 | 0.871 |
| hybrid-deterministic | 0.745 | 0.906 | 0.955 | 0.974 | 0.783 | 0.831 | 0.832 |
| hybrid-qwen | 0.855 | 0.943 | 0.947 | 0.955 | 0.836 | 0.898 | 0.888 |

The weakest question type in every mode is `single-session-preference`
(fts5 Recall@1 0.200, qwen 0.433). The strongest are `single-session-assistant`
and `knowledge-update` (qwen Recall@1 0.964 and 0.944).

The hybrid-qwen row used a local Qwen3-Embedding-0.6B server
(`--pooling last`, 8192-token context shared across its slots) at workers=2.
Ten of the 500 questions errored and score as zero: eight contain at least one
session longer than the server's 8192-token context, which cannot be embedded
at any concurrency, and two hit a residual concurrency error. Excluding all
ten, qwen reaches Recall@1 0.874 and Recall@5 0.967 (n=460). A run at
workers=8 is invalid and was discarded: concurrent long inputs collectively
overflow the shared context. Deterministic-hash hybrid is a control; it is
not evidence about semantic retrieval.

Reproduce (PowerShell, from the repository root):

```powershell
go build -o "$env:TEMP/run-longmemeval.exe" ./bench/cmd/run-longmemeval
& "$env:TEMP/run-longmemeval.exe" -dataset <path-to-longmemeval_s_cleaned.json> -mode fts5 -workers 8 -enforce=false -skip-latency -json
```

For hybrid-qwen, start an embedding server and repeat with `-mode hybrid` and
the embedding environment variables from [bench/embedenv](bench/embedenv).
Dreaming measurements on this dataset are in the next section.

## Offline dreaming

`ohara dream` is an explicit offline pass over existing memories using a
local chat model. It writes search-only cue questions and keywords, extracts
derived facts from long memories, and proposes supersessions. Retrieval,
pack and prime never call the model. Everything in this section was measured
with capture/replay: the model ran once per corpus, its full output was
recorded in a snapshot keyed by stable benchmark keys, and every retrieval
mode replays the same bytes. Retrieval comparisons are not confounded by
model nondeterminism.

Extraction for the snapshot below: Qwen3-4B-Instruct-2507-Q4_K_M on a local
llama.cpp server (RTX 3070), prompt versions cues=2, facts=1, supersede=1.
541 seconds for 253 memories (484 memory-operations, about 99k prompt and
101k completion tokens), 253/253 cues written, 35 derived facts, 24
supersession proposals, zero errors.

### DreamBench held-out test results

[DreamBench](bench/dreambench) is a small hand-written regression benchmark:
fixture memories plus 200 deterministic noise memories, with paraphrase,
supersession, buried-fact and abstention tracks. The test split below was
not used for any tuning decision. Positive rows aggregate the 37 positive
queries (28 paraphrase, 6 supersession, 3 buried); R@1/R@5/MRR are search
metrics, PackR/PackP are pack recall/precision, CurF is current-first rate
and StaleP the stale-in-pack rate on the supersession track.

| Mode | R@1 | R@5 | MRR | PackR | PackP | CurF | StaleP |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| fts5 | 0.351 | 0.676 | 0.490 | 0.297 | 0.539 | 0.833 | 0.167 |
| fts5 + dream | 0.514 | 0.838 | 0.646 | 0.595 | 0.308 | 0.667 | 0.500 |
| fts5 + dream + apply | 0.541 | 0.838 | 0.660 | 0.595 | 0.326 | 0.833 | **0.000** |
| hybrid-deterministic | 0.297 | 0.649 | 0.462 | 0.297 | 0.510 | 0.667 | 0.167 |
| + dream | 0.378 | 0.757 | 0.545 | 0.595 | 0.306 | 0.667 | 0.500 |
| + dream + apply | 0.405 | 0.757 | 0.559 | 0.595 | 0.323 | 0.833 | **0.000** |
| hybrid-qwen | 0.649 | 0.865 | 0.724 | 0.297 | 0.481 | 1.000 | 0.167 |
| + dream | 0.622 | 0.865 | 0.741 | 0.622 | 0.331 | 0.833 | 0.500 |
| + dream + apply | 0.649 | 0.865 | 0.757 | 0.622 | 0.327 | 1.000 | **0.000** |

What the results support:

- **Dreaming roughly doubles pack recall** (0.297 to 0.595-0.622) in every
  mode, because cue questions bridge the vocabulary gap between how memories
  are written and how they are queried.
- **Applying supersession matters.** Dreaming without it *amplifies* stale
  memories (stale-in-pack 0.167 to 0.500): facts and cues derived from a
  stale memory re-strengthen it. With `--apply-supersession`, measured stale
  contamination is zero on every row and current-first recovers or improves.
- For fts5, dream+apply substantially improves search itself
  (R@1 0.351 to 0.541, MRR 0.490 to 0.660). For hybrid-qwen, search was
  already strong; dreaming adds pack recall and MRR, not top-rank hits.
- On the supersession track, qwen dream+apply reaches current-first 1.000
  and stale-in-pack 0.000.

What the results do not support, or cost:

- **Pack precision halves** (for example fts5 0.539 to 0.326): packs are
  fuller, so more noise enters. This is a recall/precision trade-off, not a
  pure win.
- **Buried-fact pack recall stays 0.000 in every row**, including the
  baselines. Derived facts are searchable, but the pack selection does not
  surface them for these queries.
- **Abstention is unchanged** at 0.750: one of four negative queries still
  returns a nonempty pack in every configuration, with or without dreaming.
- Dreaming did not improve qwen Recall@1 (one query regressed without apply,
  restored with it). Claims are limited to what the tables show.
- **Extraction quality is unaudited at scale.** A manual review found the
  35 derived facts atomic and faithful to their sources, and all six gold
  supersession pairs were proposed at confidence 0.95. The other 18
  proposals pair near-duplicate noise memories that share rotating fixture
  templates; they did not affect gold recall, but they show the proposal
  step over-fires on highly similar texts. Treat `--apply-supersession` as
  a reviewed operation, not an automatic one.
- DreamBench is small and hand-written, and its queries share vocabulary
  with fixture memories. It is a regression check for the dreaming
  mechanism, not evidence of general quality.

Reproduce: the capture is the slow step (about 9 minutes on an RTX 3070);
replays take seconds per mode.

```powershell
go build -o "$env:TEMP/run-dreambench.exe" ./bench/cmd/run-dreambench
& "$env:TEMP/run-dreambench.exe" -mode fts5 -split test -dream-capture snap.json -out capture.json
& "$env:TEMP/run-dreambench.exe" -mode fts5 -split test -dream-replay snap.json -dream-apply-supersession -out apply.json
```

### LongMemEval-S with dreaming

A stratified sample of 40 questions (seed 7, the same questions in every
mode) was measured with dreaming. Capture used fts5 at workers=2 with the
resumable per-question JSONL log, then all modes replayed the same captured
output. No-dream control rows for the identical sample (36 scored questions,
4 abstention excluded):

| Mode | Recall@1 | Recall@3 | Recall@5 | All@5 | MRR |
| --- | ---: | ---: | ---: | ---: | ---: |
| fts5 | 0.778 | 0.889 | 0.917 | 0.722 | 0.845 |
| hybrid-deterministic | 0.750 | 0.889 | 0.944 | 0.694 | 0.823 |
| hybrid-qwen | 0.861 | 0.917 | 0.917 | 0.833 | 0.893 |

Dream rows, replayed from the captured output:

| Mode | Recall@1 | Recall@3 | Recall@5 | All@5 | MRR |
| --- | ---: | ---: | ---: | ---: | ---: |
| fts5 + dream | 0.778 | 0.889 | 0.917 | 0.667 | 0.845 |
| hybrid-deterministic + dream | 0.750 | 0.917 | 0.917 | 0.639 | 0.838 |
| hybrid-qwen + dream | 0.806 | 0.889 | 0.889 | 0.722 | 0.852 |

Recall@1 dream-minus-control deltas: fts5 0.000, hybrid-deterministic
0.000, hybrid-qwen -0.056.

**Dreaming does not improve top-rank retrieval on this benchmark.**
Recall@1 is flat for fts5 and hybrid-deterministic and drops two questions
for hybrid-qwen, and All@5 falls in every mode (most sharply qwen, 0.833
to 0.722) because derived cues and facts compete with source sessions for
top-5 slots. The one consistent per-type gain is multi-session (Recall@1
0.778 to 0.889 fts5, 0.667 to 0.889 deterministic, 0.778 to 0.889 qwen),
where derived cues bridge vocabulary across sessions;
single-session-preference does not benefit — flat at zero for fts5 and
deterministic, and qwen loses its only hit (0.500 to 0.000, n=2). The
sample is small (36 scored questions, 2-10 per type), so one question
swings a per-type rate by 0.1-0.5 and only the cross-mode consistency of
the multi-session gain is trustworthy. Derived facts and cues are scored
back to their source session: a hit on derived content counts as a hit on
the session it was extracted from.

The extraction cost is material: capturing this sample took 5 hours 49
minutes on the RTX 3070 (about 8.5M prompt and 2.4M completion tokens for
40 questions, roughly 21k derived facts) — about 8.7 minutes of GPU time
per question. The supersede operation never fired on this dataset, so the
apply/no-apply distinction is untested here. Combined with the flat or
negative retrieval effect above, dreaming a LongMemEval-style corpus of
this size is not worthwhile for retrieval alone; the DreamBench results
show the mechanism working only where a real vocabulary gap exists.
