package locomo

import "testing"

func clearEmbeddingEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"BACKEND", "URL", "MODEL", "DIM", "QUERY_PREFIX"} {
		t.Setenv("OHARA_BENCH_EMBEDDING_"+k, "")
	}
}

func hybridSweepName(t *testing.T) string {
	t.Helper()
	for _, m := range DefaultSweepModes() {
		if m.Mode == "hybrid" {
			return m.Name
		}
	}
	t.Fatal("no hybrid sweep mode")
	return ""
}

func TestSweepLabelsFollowEmbeddingOverride(t *testing.T) {
	clearEmbeddingEnv(t)
	if got := hybridSweepName(t); got != "hybrid-deterministic" {
		t.Fatalf("default hybrid sweep name = %q, want hybrid-deterministic", got)
	}
	t.Setenv("OHARA_BENCH_EMBEDDING_BACKEND", "openai")
	t.Setenv("OHARA_BENCH_EMBEDDING_MODEL", "qwen3-embedding")
	if got := hybridSweepName(t); got != "hybrid-openai" {
		t.Fatalf("override hybrid sweep name = %q, want hybrid-openai", got)
	}
}

func TestFTS5ReportHasNoEmbedder(t *testing.T) {
	report, err := RunBenchmark(RunOptions{FixturePath: "fixture.json", K: 5, SkipLatency: true, Mode: "fts5", Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	if report.Embedder != "" {
		t.Fatalf("fts5 embedder = %q, want empty", report.Embedder)
	}
}
