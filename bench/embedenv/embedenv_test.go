package embedenv

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ashwnn/ohara/internal/store"
)

func clearEnv(t *testing.T) {
	for _, k := range []string{"BACKEND", "URL", "MODEL", "DIM", "QUERY_PREFIX"} {
		t.Setenv("OHARA_BENCH_EMBEDDING_"+k, "")
	}
}

func TestApplyWithoutOverrideKeepsConfig(t *testing.T) {
	clearEnv(t)
	cfg := store.Config{EmbeddingBackend: "deterministic-test", EmbeddingDim: 128}
	if Apply(&cfg) {
		t.Fatal("expected no override")
	}
	if cfg.EmbeddingBackend != "deterministic-test" || cfg.EmbeddingDim != 128 {
		t.Fatalf("config changed: %+v", cfg)
	}
}

func TestApplyOverride(t *testing.T) {
	clearEnv(t)
	t.Setenv("OHARA_BENCH_EMBEDDING_BACKEND", " OpenAI ")
	t.Setenv("OHARA_BENCH_EMBEDDING_MODEL", "qwen3-embedding")
	t.Setenv("OHARA_BENCH_EMBEDDING_DIM", "1024")
	t.Setenv("OHARA_BENCH_EMBEDDING_QUERY_PREFIX", `Instruct: x\nQuery: `)
	cfg := store.Config{EmbeddingBackend: "deterministic-test", EmbeddingDim: 128}
	if !Apply(&cfg) {
		t.Fatal("expected override")
	}
	if cfg.EmbeddingBackend != "openai" || cfg.EmbeddingURL != store.DefaultEmbeddingURL ||
		cfg.EmbeddingModel != "qwen3-embedding" || cfg.EmbeddingDim != 1024 ||
		cfg.EmbeddingQueryPrefix != "Instruct: x\nQuery: " {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	t.Setenv("OHARA_BENCH_EMBEDDING_DIM", "bogus")
	t.Setenv("OHARA_BENCH_EMBEDDING_URL", "http://127.0.0.1:8092/v1")
	cfg = store.Config{EmbeddingDim: 128}
	Apply(&cfg)
	if cfg.EmbeddingDim != 128 || cfg.EmbeddingURL != "http://127.0.0.1:8092/v1" {
		t.Fatalf("invalid dim should keep harness value: %+v", cfg)
	}
}

func TestProbe(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1]}]}`))
	}))
	defer ok.Close()
	if err := (Override{Backend: "openai", URL: ok.URL + "/v1/"}).Probe(); err != nil {
		t.Fatalf("probe ok server: %v", err)
	}
	if err := (Override{Backend: "openai", URL: ok.URL + "/missing"}).Probe(); err == nil {
		t.Fatal("expected status error")
	}
	if err := (Override{Backend: "openai", URL: "http://127.0.0.1:1"}).Probe(); err == nil {
		t.Fatal("expected unreachable error")
	}
	if err := (Override{Backend: "custom"}).Probe(); err != nil {
		t.Fatalf("non-openai backends are not probed: %v", err)
	}
}

func TestHybridLabelsWithoutOverride(t *testing.T) {
	clearEnv(t)
	if got := HybridSweepName(); got != "hybrid-deterministic" {
		t.Fatalf("sweep name = %q", got)
	}
	if got := HybridEmbedderLabel(); got != "deterministic-test" {
		t.Fatalf("embedder label = %q", got)
	}
	cfg := store.FallbackConfig("")
	ConfigureHybrid(&cfg)
	if cfg.RetrievalMode != "hybrid" || cfg.EmbeddingBackend != "deterministic-test" || cfg.EmbeddingDim != 128 {
		t.Fatalf("unexpected hybrid config: %+v", cfg)
	}
}

func TestHybridLabelsWithOverride(t *testing.T) {
	clearEnv(t)
	t.Setenv("OHARA_BENCH_EMBEDDING_BACKEND", "OpenAI")
	t.Setenv("OHARA_BENCH_EMBEDDING_MODEL", "qwen3-embedding")
	t.Setenv("OHARA_BENCH_EMBEDDING_DIM", "1024")
	if got := HybridSweepName(); got != "hybrid-openai" {
		t.Fatalf("sweep name = %q", got)
	}
	if got := HybridEmbedderLabel(); got != "openai/qwen3-embedding" {
		t.Fatalf("embedder label = %q", got)
	}
	cfg := store.FallbackConfig("")
	ConfigureHybrid(&cfg)
	if cfg.EmbeddingBackend != "openai" || cfg.EmbeddingModel != "qwen3-embedding" || cfg.EmbeddingDim != 1024 {
		t.Fatalf("override not applied: %+v", cfg)
	}

	// Without an explicit model the label names the store default in effect.
	t.Setenv("OHARA_BENCH_EMBEDDING_MODEL", "")
	want := "openai/" + store.FallbackConfig("").EmbeddingModel
	if got := HybridEmbedderLabel(); got != want {
		t.Fatalf("embedder label = %q, want %q", got, want)
	}
}

func TestEmbedderLabel(t *testing.T) {
	cases := []struct {
		cfg  store.Config
		want string
	}{
		{store.Config{EmbeddingBackend: "deterministic-test", EmbeddingModel: "nomic-embed-text"}, "deterministic-test"},
		{store.Config{EmbeddingBackend: "openai", EmbeddingModel: "m"}, "openai/m"},
		{store.Config{EmbeddingBackend: "ollama"}, "ollama"},
	}
	for _, c := range cases {
		if got := EmbedderLabel(c.cfg); got != c.want {
			t.Errorf("EmbedderLabel(%+v) = %q, want %q", c.cfg, got, c.want)
		}
	}
}
