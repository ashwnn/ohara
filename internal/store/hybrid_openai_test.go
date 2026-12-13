package store

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOpenAIEmbeddings is an httptest-backed OpenAI-compatible /embeddings
// server. It records every request and maps input text to a vector via embed.
type fakeOpenAIEmbeddings struct {
	srv    *httptest.Server
	mu     sync.Mutex
	inputs []string
	reqs   []map[string]any
	paths  []string
	status int
	raw    string
	embed  func(input string) []float32
}

func newFakeOpenAIEmbeddings(t *testing.T, embed func(string) []float32) *fakeOpenAIEmbeddings {
	t.Helper()
	f := &fakeOpenAIEmbeddings{embed: embed}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.paths = append(f.paths, r.Method+" "+r.URL.Path)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.reqs = append(f.reqs, req)
		input, _ := req["input"].(string)
		f.inputs = append(f.inputs, input)
		if f.status != 0 {
			http.Error(w, `{"error":{"message":"boom"}}`, f.status)
			return
		}
		if f.raw != "" {
			_, _ = w.Write([]byte(f.raw))
			return
		}
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"model":  req["model"],
			"data": []map[string]any{
				{"object": "embedding", "index": 0, "embedding": f.embed(input)},
			},
		})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOpenAIEmbeddings) recordedInputs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.inputs...)
}

func newOpenAITestStore(t *testing.T, url, queryPrefix string) *Store {
	t.Helper()
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour
	cfg.RetrievalMode = "hybrid"
	cfg.EmbeddingBackend = "openai"
	cfg.EmbeddingModel = "qwen3-embedding-test"
	cfg.EmbeddingDim = 3
	cfg.EmbeddingURL = url
	cfg.EmbeddingQueryPrefix = queryPrefix
	cfg.NoJobWorker = true
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new openai store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func constantVec(string) []float32 { return []float32{0.1, 0.2, 0.3} }

func TestOpenAIEmbedTextRequestShapeAndParsing(t *testing.T) {
	f := newFakeOpenAIEmbeddings(t, constantVec)
	s := newOpenAITestStore(t, f.srv.URL+"/v1/", "")

	vec, err := s.embedText("hello world")
	if err != nil {
		t.Fatalf("embedText: %v", err)
	}
	if len(vec) != 3 || vec[0] != 0.1 || vec[2] != 0.3 {
		t.Fatalf("unexpected vector %v", vec)
	}
	if len(f.paths) != 1 || f.paths[0] != "POST /v1/embeddings" {
		t.Fatalf("expected one POST /v1/embeddings (trailing slash trimmed), got %v", f.paths)
	}
	req := f.reqs[0]
	if req["model"] != "qwen3-embedding-test" || req["input"] != "hello world" || len(req) != 2 {
		t.Fatalf("unexpected request body %v", req)
	}
}

func TestOpenAIEmbedTextErrors(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		raw     string
		wantErr string
	}{
		{name: "http status", status: http.StatusServiceUnavailable, wantErr: "status 503"},
		{name: "malformed json", raw: "{not json", wantErr: "decode response"},
		{name: "empty data", raw: `{"data":[]}`, wantErr: "empty embedding"},
		{name: "empty vector", raw: `{"data":[{"embedding":[]}]}`, wantErr: "empty embedding"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeOpenAIEmbeddings(t, constantVec)
			f.status, f.raw = tc.status, tc.raw
			s := newOpenAITestStore(t, f.srv.URL+"/v1", "")
			_, err := s.embedText("x")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}

	t.Run("missing url", func(t *testing.T) {
		s := newOpenAITestStore(t, "", "")
		if _, err := s.embedText("x"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("expected not configured error, got %v", err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		s := newOpenAITestStore(t, "http://127.0.0.1:1/v1", "")
		if _, err := s.embedText("x"); err == nil {
			t.Fatal("expected error for unreachable server")
		}
	})
}

func TestOpenAIAvailabilityProbe(t *testing.T) {
	f := newFakeOpenAIEmbeddings(t, constantVec)
	s := newOpenAITestStore(t, f.srv.URL+"/v1", "")
	if !s.hybridBackendAvailable() {
		t.Fatal("expected openai to be a supported hybrid backend")
	}
	avail := s.checkHybridAvailability()
	if !avail.Enabled || !avail.EmbeddingsAvailable || avail.Backend != "openai" {
		t.Fatalf("expected available openai backend, got %+v", avail)
	}
	// Cached: a second check within the TTL must not probe again.
	_ = s.checkHybridAvailability()
	if got := len(f.recordedInputs()); got != 1 {
		t.Fatalf("expected exactly 1 probe request (cached), got %d", got)
	}

	// Auto mode resolves to hybrid when the probe succeeds.
	s.cfg.RetrievalMode = "auto"
	s.cfg.RetrievalAutoMode = "auto"
	if mode := s.ResolvedRetrievalMode(); mode != "hybrid" {
		t.Fatalf("expected auto mode to resolve to hybrid, got %q", mode)
	}
}

func TestOpenAIAvailabilityProbeFailures(t *testing.T) {
	f := newFakeOpenAIEmbeddings(t, constantVec)
	f.status = http.StatusInternalServerError
	s := newOpenAITestStore(t, f.srv.URL+"/v1", "")
	avail := s.probeHybridAvailability()
	if avail.EmbeddingsAvailable || !strings.Contains(avail.Reason, "status 500") {
		t.Fatalf("expected unavailable with status reason, got %+v", avail)
	}

	s2 := newOpenAITestStore(t, "  ", "")
	avail = s2.probeHybridAvailability()
	if avail.EmbeddingsAvailable || avail.Reason != "embedding URL not configured" {
		t.Fatalf("expected not-configured reason, got %+v", avail)
	}

	// Auto mode falls back to fts5 when the probe fails.
	s.cfg.RetrievalMode = "auto"
	s.cfg.RetrievalAutoMode = "auto"
	if mode := s.ResolvedRetrievalMode(); mode != "fts5" {
		t.Fatalf("expected fts5 fallback, got %q", mode)
	}
}

// semanticFake maps anything about container orchestration onto one axis and
// everything else onto another, so a memory can match a query by meaning only.
func semanticFake(input string) []float32 {
	lower := strings.ToLower(input)
	if strings.Contains(lower, "kubernetes") || strings.Contains(lower, "k8s") || strings.Contains(lower, "orchestration") {
		return []float32{1, 0, 0}
	}
	return []float32{0, 1, 0}
}

func TestOpenAIQueryPrefixAppliedToQueriesOnly(t *testing.T) {
	const prefix = "Instruct: Given a query, retrieve relevant memory notes\nQuery: "
	f := newFakeOpenAIEmbeddings(t, semanticFake)
	s := newOpenAITestStore(t, f.srv.URL+"/v1", prefix)

	id, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "Container orchestration choice",
		Body:      "Workloads run on k8s.",
	})
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	if _, err := s.IndexEmbeddings([]int64{id}); err != nil {
		t.Fatalf("IndexEmbeddings: %v", err)
	}
	if _, err := s.SearchMemories("Which kubernetes cluster do we use?", "ohara", "", "", "", MemoryStatusActive, 5, ""); err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}

	var docInputs, queryInputs []string
	for _, in := range f.recordedInputs() {
		if strings.HasPrefix(in, prefix) {
			queryInputs = append(queryInputs, in)
		} else {
			docInputs = append(docInputs, in)
		}
	}
	if len(docInputs) == 0 {
		t.Fatal("expected unprefixed document embedding request")
	}
	for _, in := range docInputs {
		if strings.Contains(in, "Instruct:") {
			t.Fatalf("document embedding must not carry the query prefix: %q", in)
		}
	}
	if len(queryInputs) != 1 || queryInputs[0] != prefix+"Which kubernetes cluster do we use?" {
		t.Fatalf("expected one prefixed natural-language query, got %q", queryInputs)
	}
}

func TestOpenAIHybridSearchRetrievesVectorOnlyMatch(t *testing.T) {
	f := newFakeOpenAIEmbeddings(t, semanticFake)
	s := newOpenAITestStore(t, f.srv.URL+"/v1", "")

	semanticID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "Container orchestration choice",
		Body:      "Workloads run on k8s with autoscaling.",
	})
	if err != nil {
		t.Fatalf("AddMemory semantic: %v", err)
	}
	otherID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "Database migration naming",
		Body:      "Prefix migration files with a timestamp.",
	})
	if err != nil {
		t.Fatalf("AddMemory other: %v", err)
	}
	if _, err := s.IndexEmbeddings([]int64{semanticID, otherID}); err != nil {
		t.Fatalf("IndexEmbeddings: %v", err)
	}

	// No lexical overlap with the semantic memory: only the vector lane can find it.
	results, err := s.SearchMemories("kubernetes cluster", "ohara", "", "", "", MemoryStatusActive, 5, "")
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if len(results) == 0 || results[0].ID != semanticID {
		t.Fatalf("expected vector-only match %d first, got %+v", semanticID, results)
	}

	// The same query under fts5 finds nothing, proving the hit came from vectors.
	s.cfg.RetrievalMode = "fts5"
	s.cfg.RetrievalAutoMode = "fts5"
	ftsResults, err := s.SearchMemories("kubernetes cluster", "ohara", "", "", "", MemoryStatusActive, 5, "")
	if err != nil {
		t.Fatalf("SearchMemories fts5: %v", err)
	}
	for _, r := range ftsResults {
		if r.ID == semanticID {
			t.Fatalf("fts5 should not lexically match the semantic memory")
		}
	}
}

func TestQueryEmbeddingTextKeepsLegacyBackendsOnFTSForm(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	if got := s.queryEmbeddingText("raw query", `"raw" "query"`); got != `"raw" "query"` {
		t.Fatalf("legacy backend should embed the FTS form, got %q", got)
	}
	s.cfg.EmbeddingBackend = "openai"
	if got := s.queryEmbeddingText("  raw query ", `"raw" "query"`); got != "raw query" {
		t.Fatalf("openai backend should embed the raw query, got %q", got)
	}
	if got := s.queryEmbeddingText("   ", `"x"`); got != `"x"` {
		t.Fatalf("empty raw query should fall back to the FTS form, got %q", got)
	}
}

func TestDefaultConfigEmbeddingURLAndPrefixEnv(t *testing.T) {
	t.Setenv("OHARA_EMBEDDING_URL", "")
	t.Setenv("OHARA_EMBEDDING_QUERY_PREFIX", "")
	cfg := mustDefaultConfig(t)
	if cfg.EmbeddingURL != DefaultEmbeddingURL || cfg.EmbeddingQueryPrefix != "" {
		t.Fatalf("unexpected defaults url=%q prefix=%q", cfg.EmbeddingURL, cfg.EmbeddingQueryPrefix)
	}
	if fb := FallbackConfig(t.TempDir()); fb.EmbeddingURL != DefaultEmbeddingURL {
		t.Fatalf("FallbackConfig EmbeddingURL = %q", fb.EmbeddingURL)
	}

	t.Setenv("OHARA_EMBEDDING_URL", "http://127.0.0.1:8092/v1")
	t.Setenv("OHARA_EMBEDDING_QUERY_PREFIX", `Instruct: find notes\nQuery: `)
	cfg = mustDefaultConfig(t)
	if cfg.EmbeddingURL != "http://127.0.0.1:8092/v1" {
		t.Fatalf("EmbeddingURL = %q", cfg.EmbeddingURL)
	}
	if cfg.EmbeddingQueryPrefix != "Instruct: find notes\nQuery: " {
		t.Fatalf("EmbeddingQueryPrefix = %q", cfg.EmbeddingQueryPrefix)
	}
}
