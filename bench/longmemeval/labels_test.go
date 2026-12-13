package longmemeval

import (
	"strings"
	"testing"
)

func clearEmbeddingEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"BACKEND", "URL", "MODEL", "DIM", "QUERY_PREFIX"} {
		t.Setenv("OHARA_BENCH_EMBEDDING_"+k, "")
	}
}

func hybridSweepName(t *testing.T) string {
	t.Helper()
	for _, m := range DefaultLmeSweepModes() {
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

func TestPerQuestionEmbedderLabel(t *testing.T) {
	clearEmbeddingEnv(t)
	if got := perQuestionEmbedder(); got != "deterministic-test (hash embedder, not semantic)" {
		t.Fatalf("default embedder = %q", got)
	}
	report := runSynthetic(t, RunOptions{Mode: "hybrid"})
	if report.Embedder != "deterministic-test (hash embedder, not semantic)" {
		t.Fatalf("hybrid report embedder = %q", report.Embedder)
	}
	if report := runSynthetic(t, RunOptions{Mode: "fts5"}); report.Embedder != "none" {
		t.Fatalf("fts5 report embedder = %q, want none", report.Embedder)
	}

	t.Setenv("OHARA_BENCH_EMBEDDING_BACKEND", "openai")
	t.Setenv("OHARA_BENCH_EMBEDDING_MODEL", "qwen3-embedding")
	if got := perQuestionEmbedder(); got != "openai/qwen3-embedding" {
		t.Fatalf("override embedder = %q, want openai/qwen3-embedding", got)
	}
}

// TestSeedQuestionStoreHonoursOverride points the override at an unreachable
// endpoint: if seedQuestionStore still used the hash embedder, indexing would
// succeed.
func TestSeedQuestionStoreHonoursOverride(t *testing.T) {
	clearEmbeddingEnv(t)
	rec := syntheticRecords()[0]
	_, cleanup, _, err := seedQuestionStore(rec, "hybrid")
	if err != nil {
		t.Fatalf("deterministic hybrid seed: %v", err)
	}
	cleanup()

	t.Setenv("OHARA_BENCH_EMBEDDING_BACKEND", "openai")
	t.Setenv("OHARA_BENCH_EMBEDDING_URL", "http://127.0.0.1:1/v1")
	t.Setenv("OHARA_BENCH_EMBEDDING_MODEL", "unreachable")
	t.Setenv("OHARA_BENCH_EMBEDDING_DIM", "8")
	_, cleanup, _, err = seedQuestionStore(rec, "hybrid")
	if err == nil {
		cleanup()
		t.Fatal("expected indexing against the unreachable override endpoint to fail")
	}
	if !strings.Contains(err.Error(), "index embeddings") {
		t.Fatalf("unexpected error: %v", err)
	}
}
