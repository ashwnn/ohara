package dreambench

import (
	"fmt"
	"io"
	"strings"
)

// WriteTable renders the report as a human-readable summary.
func WriteTable(w io.Writer, r Report) error {
	var b strings.Builder
	fmt.Fprintf(&b, "DreamBench  fixture=%s  project=%s  mode=%s  split=%s\n", r.Fixture, r.Project, r.Mode, r.Split)
	if r.Mode == "hybrid" {
		fmt.Fprintf(&b, "embedding: backend=%s model=%s dim=%d label=%s", r.Embedding.Backend, r.Embedding.Model, r.Embedding.Dim, r.Embedding.Label)
		if len(r.Embedding.SkippedOverrides) > 0 {
			fmt.Fprintf(&b, " skipped=%s", strings.Join(r.Embedding.SkippedOverrides, ","))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "seeded=%d noise=%d hook_ran=%t hook_memories=%d hook_indexed=%d\n",
		r.SeededMemories, r.NoiseMemories, r.HookRan, r.HookMemories, r.HookIndexed)
	if len(r.ModifiedOnInsert) > 0 {
		fmt.Fprintf(&b, "bodies changed on insert (truncation/redaction): %s\n", strings.Join(r.ModifiedOnInsert, ","))
	}
	fmt.Fprintf(&b, "seed=%.0fms hook=%.0fms queries=%.0fms\n\n", r.SeedMs, r.HookMs, r.QueryMs)
	fmt.Fprintf(&b, "%-5s %-13s %3s %6s %6s %6s %6s %6s %5s %5s %6s %6s %6s\n",
		"split", "track", "n", "R@1", "R@5", "MRR", "PackR", "PackP", "P(n)", "empty", "CurF", "StaleP", "EmptyP")
	b.WriteString(strings.Repeat("-", 92) + "\n")
	for _, a := range r.Aggregates {
		fmt.Fprintf(&b, "%-5s %-13s %3d %6s %6s %6s %6s %6s %5d %5d %6s %6s %6s\n",
			a.Split, a.Track, a.Queries, num(a.RecallAt1), num(a.RecallAt5), num(a.MRR), num(a.PackRecall),
			num(a.PackPrecision), a.PrecisionCount, a.EmptyPacks, num(a.CurrentFirst), num(a.StaleInPack), num(a.EmptyPack))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func num(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.3f", *v)
}
