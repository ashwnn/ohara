# Should a coding agent carry this memory forward?

## Verdict

Keep the local store. A decision can outlive a chat, and a search result can
be inspected before use. Automatic injection deserves a higher bar. A stale
instruction in a prompt can be worse than a missed search result. I would
ship a narrow save, search, prime and retire workflow before investing in
another ranking layer. Whether that beats a checked-in decision log on actual
coding tasks remains an open question.

## Findings at ccc91c7

Each row separates an implementation fact from my assessment.

| Area | Observed in the tree | Assessment |
| --- | --- | --- |
| Agent interface | [MCP registration](../internal/mcp/mcp.go) has 38 `mcp.NewTool` call sites, including compatibility search/fetch, multiple context tools, curation and administration. `ResolveTools` supports profiles. | The earlier README advertised 35 tools. A fixed count is a poor contract. Advertise a small workflow. Tool count says nothing about agents choosing correctly. |
| Local retrieval | [AddMemory and SearchMemories](../internal/store/memories.go) store typed rows, apply project filters and try AND then OR. FTS relevance uses `1/(1+fts.rank)`. | Keep typed provenance and lexical search for identifiers. The reciprocal has a pole at -1 and changes sign across it. Test ranking on rare identifiers before tuning more boosts. |
| Hybrid | [hybrid.go](../internal/store/hybrid.go) combines ranks, lexical bonuses and metadata. The test embedder hashes tokens. [SearchMemories](../internal/store/memories.go) tolerates vector errors. | Optional hybrid earns an experiment. A configured backend alone cannot establish that vectors contributed. Require a vector-only witness. |
| Graph | [ppr.go](../internal/store/ppr.go) expands sparse sets via relations and fetches neighbors by ID. [pack_scoring.go](../internal/store/pack_scoring.go) credits both ends of a link, even a contradiction. | Keep explicit lineage. Leave PPR off until it preserves search filters and beats a lexical baseline on linked coding tasks. A link is weak evidence of usefulness. |
| Conflict and replacement | [DetectConflict and AddRelation](../internal/store/memories.go) use overlap/similarity and insert edges respectively. [handleResolveConflict](../internal/mcp/mcp.go) ignores update errors on merge and returns a suppression message without persisting suppression. | Similarity cannot distinguish agreement from reversal. Prefer explicit replacement IDs. A graph edge alone does not retire a row. Atomic resolution and durable suppression matter more than new actions. |
| Consolidation | [GenerateConsolidationCandidates](../internal/store/memories.go) groups active observations by project, domain and kind and joins titles. | Useful review queue, weak knowledge extraction. Require source checks before acting on a synthesis. |
| Outcomes | [SearchMemories](../internal/store/memories.go) multiplies by a function of success and failure counts. [scorePackCandidates](../internal/store/pack_scoring.go) adds a bounded adjustment. | Keep explicit feedback for inspection. Different formulas and repeated votes make this a poor proxy for whether a patch worked. |
| Validity | [InvalidateMemory](../internal/store/memories.go) leaves status active and sets valid_to. Search checks that window only with asof. [Candidate collection](../internal/store/pack_scoring.go) can admit active rows with a replacement pointer. | An explicit end or replacement should override relevance. Code evidence can also go stale without a timestamp. [File matching](../internal/store/file_context.go) does not validate the referenced commit against a checkout. |
| Injection | [selectContext](../internal/store/pack.go) spends remaining budget on scored candidates even without task evidence. [BuildPrime](../internal/store/prime.go) adds formatting after selection. [runPackCase](../bench/retrieval/harness.go) checks hits and budget without a task. | A budget is a ceiling. Measure irrelevant text, including formatting, and allow empty packs. Prime output can cost more than the selection estimate. |
| Sync and cloud | [ChunkData](../internal/sync/sync.go) carries sessions and prompts. [transport.go](../internal/sync/transport.go) defines an interface and file implementation. No cloud package is present under internal. | Do not sell this as decision replication or recovery. A round trip preserving memory IDs, lifecycle and provenance should precede shared deployment claims. |

Reproduce the source count from the repository root in PowerShell with
`(rg 'mcp.NewTool\(' internal/mcp/mcp.go | Measure-Object).Count`.
The count covers registration sites. A client's tools depend on its profile.
Inspect the previous claim with `git show ccc91c7:README.md | Select-String "35 MCP tools"`.
For the original implementation of a linked file, use `git show ccc91c7:internal/store/memories.go`
with the corresponding repository path.

## Session goal, set before implementation

Make task-specific context selective enough to trust on a reproducible
coding-memory regression suite. Use the real store with FTS5 and indexed
deterministic hybrid. Apply these gates separately to each mode.

1. For each positive scenario (architecture retention, explicit supersession,
   scoped episodes, stale/expired exclusion and task relevance), mean search
   Recall@3 >= 0.80 and MRR@3 >= 0.75.
2. For each positive scenario, mean pack recall and precision >= 0.80 each,
   and mean relevant title/body tokens divided by rendered pack tokens >= 0.50.
   Empty positive packs score zero. Check the requested pack budget per case.
3. Zero forbidden results in scoped search and selected context. No episode
   from another session in pack or prime. Unrelated tasks must inject zero
   items and zero pack tokens. Report empty-gold ratios as undefined.
4. Verify hybrid indexing and a vector-only result. Publish reproducible
   measurements and limit README claims to demonstrated behavior. No semantic
   quality or coding productivity claim follows from these tests.

## What changed

- [Search and list filters](../internal/store/memories.go) now exclude ended
  and future windows from current reads. The FTS query, [vector reads](../internal/store/hybrid.go)
  and [PPR neighbor fetch](../internal/store/ppr.go) share the search predicate.
  [Pack candidate SQL](../internal/store/pack_scoring.go) also checks validity
  and replacement pointers before limiting. [Window tests](../internal/store/current_context_test.go)
  exercise explicit historical reads. [Graph tests](../internal/store/task_context_test.go)
  check that an eligible neighbor survives while foreign, expired and archived
  neighbors stay out. The previous test explicitly required a foreign result.
- [Lexical scoring](../internal/store/memories.go) now uses `1 - fts.rank`.
  The old formula gave a negative score to an exact rare identifier.
  Correcting it exposed unrelated OR matches previously hidden by low scores.
  Explicit search no longer applies the sparse-fallback abstention filter;
  task context enforces a separate minimum overlap. [Hybrid fusion](../internal/store/hybrid.go)
  scales the fallback lexical bonus by relative term overlap.
  [Regression tests](../internal/store/lexical_score_test.go) cover these failures.
- [Task selection](../internal/store/pack_scoring.go) restricts eligible search
  hits by overlap relative to the best match. It requires at least two distinct query
  terms for multi-term tasks and a match for a single term. Matching considers
  title, body, tags and trigger after trust filtering, with simple plural
  variants. [Pack selection](../internal/store/pack.go) drops other sessions'
  observations before explanations. [Markdown prime](../internal/store/prime.go)
  returns empty text on task abstention. Structured formats retain their envelopes.
- The [coding suite](../bench/retrieval/coding_test.go) measures ranked search
  and rendered context on the same labels. In separate runs the older
  [retrieval](../bench/retrieval/harness.go) and [quality](../bench/quality/quality_test.go)
  fixtures hit SQLite locks during seeding. Their test stores now pin lexical
  mode unless overridden and skip the [background worker](../internal/store/jobs.go).
  The retrieval harness explicitly indexes available hybrid backends before
  queries. `TestRetrievalHybridReadyAtSeed` observed zero indexed rows for its
  fixture before this change. Production job scheduling is unchanged.

## Results and interpretation

[Measurements and commands](../BENCHMARKS.md) cover the same 168-row
fixture before and after the changes. All four criteria passed.

| Criterion | Evidence in both modes |
| --- | --- |
| Ranked retrieval | Architecture Recall@3 and MRR@3 were 0.800. Both were 1.000 in each other positive scenario. |
| Pack quality | Minimum scenario recall and precision were 0.800. Efficiency ranged from 0.558 to 0.691. No pack exceeded the requested budget. |
| Isolation and abstention | Zero forbidden results. Negative tasks producing a nonempty pack fell from 5/5 to 0/5 per mode. |
| Reproducible evidence | The hybrid run indexed every record. A pattern outside the strict FTS result appeared in hybrid. The README links to the tests and drops unsupported release, speed, sync and productivity claims. |

My interpretation is that the strongest case for Ohara is selective recall of
explicit decisions inside a known project. On the webhook tasks, FTS5 already
had MRR@3 of 1.000 while only 0.151 of pack tokens were relevant under this
metric. Improving search rank alone could not solve that problem.

## Follow-up review

A second pass re-ran the existing curated benchmarks at the starting commit
and after the first revision of this work (see the
[regression check](../BENCHMARKS.md#regression-check-against-curated-benchmarks)).
The first revision had added a sparse-overlap filter to explicit search.
It passed the coding gates but returned nothing for real questions that
share one rare term with the corpus, such as "What is Ohara's policy on CGO?".
BEAM fell from 22 to 18 passing probes in fts5 and from 23 to 21 in hybrid,
and LoCoMo fts5 from 8 to 7. The coding suite logged search abstention without
gating it, so its gates did not catch the loss.

Measured on these fixtures, query-term coverage cannot separate
out-of-domain requests from sparse genuine ones. BEAM p-009 shares one of
five terms with its corpus, and so does the out-of-domain retrieval case
abs_06. The revision therefore keeps explicit search best-effort and applies
abstention only to task packs, where text is injected without being asked
for. The legacy `search_abstain` cases now gate on expected or forbidden
search hits and on an empty task pack for the same query. Their former
`max_top_score` ceilings were calibrated to the replaced `1/(1+rank)`
formula, and none of the results that broke them were forbidden memories.

The best-overlap-only task rule was replaced by a half-of-best threshold
after adding multi-aspect tasks. Both rules passed every gate. The
half-best rule trades some precision on single-topic tasks (0.875 against
1.000) for not depending on every relevant memory sharing the same number
of task terms.

## What remains unproven

- Both modes missed the paraphrase about persistence ownership. The task
  filter can discard a useful vector-only match, a file-only hint or a second
  decision with fewer shared terms. More permissive search can still return
  noise. The hash backend cannot settle the semantic tradeoff.
- Supersession assumes an explicit retirement. Independent saves can remain
  contradictory. I would add a stable decision subject and a transactional
  replacement operation before automating conflict resolution.
- The test labels whole memories. It does not verify each sentence against
  the current checkout or price every transport and explanation. See
  [token counting](../internal/token/count.go) and [prime rendering](../internal/store/prime.go).
- The fixture cannot measure the value of PPR, consolidation, outcome
  feedback or sync. The next evaluation should compare the same repository
  tasks with no memory, a checked-in decision log and Ohara. Grade patches
  with hidden tests and record total prompt tokens and stale advice followed.
- Fallback search over queries with twelve or more terms still requires two
  matching terms per result. A long question whose only match is one rare
  identifier returns nothing.

## Dreaming follow-up (measured after this audit)

Since this audit, the official LongMemEval-S dataset was run with
per-question isolation (500 questions, 470 scored): fts5 Recall@5 0.955
and MRR 0.874 without any dreaming, so the "no official dataset run" gap
above is closed. Offline dreaming (local-model cue generation, fact
extraction and supersession proposals) was added and measured on the
held-out DreamBench test split: pack recall roughly doubled in every
retrieval mode, and supersession application removed measured stale-memory
contamination, at the cost of lower pack precision. On a 40-question
LongMemEval-S sample, dreaming was neutral for fts5 and slightly negative
for dense retrieval, so it is not a general retrieval win. Buried-fact
pack recall remains zero and one of four abstention queries still injects
a nonempty pack. Full tables and caveats are in
[../BENCHMARKS.md](../BENCHMARKS.md). The audit's core tradeoffs stand:
dreaming improves what retrieval finds where a vocabulary gap exists,
not what pack selection surfaces, and neither measurement establishes
that agents produce better patches.
