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
