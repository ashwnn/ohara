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
| Agent interface | [MCP registration](../internal/mcp/mcp.go) has 38 `mcp.NewTool` call sites, including compatibility search/fetch, multiple context tools, curation and administration. `ResolveTools` supports profiles. | The README's 35 is a poor contract. Advertise a small workflow. Tool count says nothing about agents choosing correctly. |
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
This counts call sites, not tools available to a given client.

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
