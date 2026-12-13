// Package embedenv lets benchmark harnesses opt into a real embedding backend
// for their hybrid mode via OHARA_BENCH_EMBEDDING_* environment variables.
// When OHARA_BENCH_EMBEDDING_BACKEND is unset nothing changes: harnesses keep
// their deterministic-test hybrid configuration.
package embedenv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ashwnn/ohara/internal/store"
)

// Deterministic hybrid defaults shared by the harnesses when no override is
// configured.
const (
	DeterministicBackend   = "deterministic-test"
	DeterministicDim       = 128
	DeterministicSweepName = "hybrid-deterministic"
)

// Override is the opt-in embedding configuration read from the environment.
type Override struct {
	Backend     string // OHARA_BENCH_EMBEDDING_BACKEND, e.g. "openai"
	URL         string // OHARA_BENCH_EMBEDDING_URL (default store.DefaultEmbeddingURL)
	Model       string // OHARA_BENCH_EMBEDDING_MODEL
	Dim         int    // OHARA_BENCH_EMBEDDING_DIM (0 keeps the harness value)
	QueryPrefix string // OHARA_BENCH_EMBEDDING_QUERY_PREFIX (\n and \t expanded)
}

// FromEnv returns the override and whether OHARA_BENCH_EMBEDDING_BACKEND is set.
func FromEnv() (Override, bool) {
	backend := strings.ToLower(strings.TrimSpace(os.Getenv("OHARA_BENCH_EMBEDDING_BACKEND")))
	if backend == "" {
		return Override{}, false
	}
	ov := Override{
		Backend:     backend,
		URL:         strings.TrimSpace(os.Getenv("OHARA_BENCH_EMBEDDING_URL")),
		Model:       strings.TrimSpace(os.Getenv("OHARA_BENCH_EMBEDDING_MODEL")),
		QueryPrefix: store.DecodeEmbeddingQueryPrefix(os.Getenv("OHARA_BENCH_EMBEDDING_QUERY_PREFIX")),
	}
	if ov.URL == "" {
		ov.URL = store.DefaultEmbeddingURL
	}
	if dim, err := strconv.Atoi(strings.TrimSpace(os.Getenv("OHARA_BENCH_EMBEDDING_DIM"))); err == nil && dim > 0 {
		ov.Dim = dim
	}
	return ov, true
}

// Apply writes the override into cfg. It returns false (leaving cfg
// untouched) when no override is configured.
func Apply(cfg *store.Config) bool {
	ov, ok := FromEnv()
	if !ok {
		return false
	}
	ov.ApplyTo(cfg)
	return true
}

// ApplyTo writes the override into cfg.
func (ov Override) ApplyTo(cfg *store.Config) {
	cfg.EmbeddingBackend = ov.Backend
	cfg.EmbeddingURL = ov.URL
	if ov.Model != "" {
		cfg.EmbeddingModel = ov.Model
	}
	if ov.Dim > 0 {
		cfg.EmbeddingDim = ov.Dim
	}
	cfg.EmbeddingQueryPrefix = ov.QueryPrefix
}

// SweepName is the sweep/report label for a hybrid run using this override,
// e.g. "hybrid-openai".
func (ov Override) SweepName() string {
	return "hybrid-" + ov.Backend
}

// HybridSweepName returns the label for a harness's hybrid sweep mode:
// the override's SweepName when one is configured, otherwise
// DeterministicSweepName.
func HybridSweepName() string {
	if ov, ok := FromEnv(); ok {
		return ov.SweepName()
	}
	return DeterministicSweepName
}

// ConfigureHybrid sets cfg up for the harnesses' hybrid mode: the
// deterministic hash embedder by default, replaced by the environment
// override when one is configured.
func ConfigureHybrid(cfg *store.Config) {
	cfg.RetrievalMode = "hybrid"
	cfg.EmbeddingBackend = DeterministicBackend
	cfg.EmbeddingDim = DeterministicDim
	Apply(cfg)
}

// EmbedderLabel describes the embedder cfg uses: the bare backend name for
// the deterministic hash embedder (or when no model is set), otherwise
// "<backend>/<model>", e.g. "openai/qwen3-embedding".
func EmbedderLabel(cfg store.Config) string {
	if strings.EqualFold(cfg.EmbeddingBackend, DeterministicBackend) || cfg.EmbeddingModel == "" {
		return cfg.EmbeddingBackend
	}
	return cfg.EmbeddingBackend + "/" + cfg.EmbeddingModel
}

// HybridEmbedderLabel returns the EmbedderLabel of the store a harness builds
// for hybrid mode (store.FallbackConfig + ConfigureHybrid), so reports name
// the backend and model actually in effect.
func HybridEmbedderLabel() string {
	cfg := store.FallbackConfig("")
	ConfigureHybrid(&cfg)
	return EmbedderLabel(cfg)
}

// Probe reports whether an "openai" override endpoint answers one embeddings
// request. Other backends are reported available (the store validates them).
func (ov Override) Probe() error {
	if ov.Backend != "openai" {
		return nil
	}
	body, _ := json.Marshal(map[string]string{"model": ov.Model, "input": "healthcheck"})
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(strings.TrimRight(ov.URL, "/")+"/embeddings", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("embeddings status %d", resp.StatusCode)
	}
	return nil
}
