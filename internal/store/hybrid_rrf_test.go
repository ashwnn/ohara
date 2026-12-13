package store

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newHybridTestStore(t *testing.T, ollamaURL string) *Store {
	t.Helper()
	return newHybridTestStoreWithBackend(t, "ollama", ollamaURL)
}

func newHybridTestStoreWithBackend(t *testing.T, backend, ollamaURL string) *Store {
	t.Helper()
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()
	cfg.DedupeWindow = time.Hour
	cfg.RetrievalMode = "hybrid"
	cfg.EmbeddingBackend = backend
	cfg.OllamaURL = ollamaURL

	s, err := New(cfg)
	if err != nil {
		t.Fatalf("new hybrid store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newMockEmbeddingServer(t *testing.T, embedding []float32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embeddings" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": embedding})
	}))
}

func TestSearchMemoriesFTSOnlyWorks(t *testing.T) {
	s := newTestStore(t)
	_, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindBugfix,
		Title:     "Fixed JWT refresh race",
		Body:      "Added lock around refresh rotation in auth middleware.",
	})
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	results, err := s.SearchMemories("JWT refresh", "ohara", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected FTS results")
	}
}

func TestSearchMemoriesHybridFallsBackWhenEmbeddingUnavailable(t *testing.T) {
	s := newHybridTestStore(t, "http://127.0.0.1:1")
	firstID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "JWT refresh policy",
		Body:      "Use short-lived access tokens with rotated refresh tokens.",
	})
	if err != nil {
		t.Fatalf("AddMemory first: %v", err)
	}
	_, _ = s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "Cache warmup checklist",
		Body:      "Run warmup after deploy.",
	})

	results, err := s.SearchMemories("JWT refresh", "ohara", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("SearchMemories fallback: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected results when embedding backend is unavailable")
	}
	if results[0].ID != firstID {
		t.Fatalf("expected FTS-first result %d, got %d", firstID, results[0].ID)
	}
}

func TestSearchMemoriesRRFPrefersDualLaneResult(t *testing.T) {
	embServer := newMockEmbeddingServer(t, []float32{1, 0})
	defer embServer.Close()

	s := newHybridTestStore(t, embServer.URL)
	ftsOnlyID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "JWT rotation policy and refresh strategy",
		Body:      "Primary policy for JWT rotation.",
	})
	if err != nil {
		t.Fatalf("AddMemory fts-only: %v", err)
	}
	dualLaneID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "JWT rotation strategy",
		Body:      "Secondary policy entry.",
	})
	if err != nil {
		t.Fatalf("AddMemory dual-lane: %v", err)
	}

	// Make the dual-lane item strongly similar in vector space.
	if _, err := s.Exec(
		`INSERT INTO obs_embeddings (obs_id, embedding, model, created_at) VALUES (?, ?, ?, datetime('now'))
		 ON CONFLICT(obs_id) DO UPDATE SET embedding=excluded.embedding, model=excluded.model, created_at=excluded.created_at`,
		dualLaneID, floatsToBytes([]float32{1, 0}), "test", time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("insert embedding: %v", err)
	}

	results, err := s.SearchMemories("JWT rotation policy", "ohara", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("SearchMemories hybrid: %v", err)
	}
	if len(results) < 2 {
		t.Fatalf("expected at least 2 results, got %d", len(results))
	}
	if results[0].ID != dualLaneID {
		t.Fatalf("expected dual-lane memory %d to rank first, got %d (fts-only=%d)", dualLaneID, results[0].ID, ftsOnlyID)
	}
}

func TestSearchMemoriesHybridCanReturnVectorOnlyCandidates(t *testing.T) {
	embServer := newMockEmbeddingServer(t, []float32{1, 0, 0})
	defer embServer.Close()

	s := newHybridTestStore(t, embServer.URL)
	lexicalID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "API pagination strategy",
		Body:      "Use cursor pagination for list endpoints.",
	})
	if err != nil {
		t.Fatalf("AddMemory lexical: %v", err)
	}
	vectorOnlyID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "Client identity assertion",
		Body:      "Trusted token replay prevention policy.",
	})
	if err != nil {
		t.Fatalf("AddMemory vector-only: %v", err)
	}

	// Ensure only the vector-only memory has an embedding.
	if _, err := s.Exec(`DELETE FROM obs_embeddings WHERE obs_id = ?`, lexicalID); err != nil {
		t.Fatalf("delete lexical embedding: %v", err)
	}
	if _, err := s.Exec(
		`INSERT INTO obs_embeddings (obs_id, embedding, model, created_at) VALUES (?, ?, ?, datetime('now'))
		 ON CONFLICT(obs_id) DO UPDATE SET embedding=excluded.embedding, model=excluded.model, created_at=excluded.created_at`,
		vectorOnlyID, floatsToBytes([]float32{1, 0, 0}), "test", time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("insert vector embedding: %v", err)
	}

	results, err := s.SearchMemories("non-lexical semantic prompt", "ohara", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	foundVectorOnly := false
	for _, item := range results {
		if item.ID == vectorOnlyID {
			foundVectorOnly = true
			break
		}
	}
	if !foundVectorOnly {
		t.Fatal("expected vector-only candidate to appear in hybrid results")
	}
}

func TestSearchMemoriesHybridKeepsStrongLexicalMatchFirst(t *testing.T) {
	embServer := newMockEmbeddingServer(t, []float32{1, 0})
	defer embServer.Close()

	s := newHybridTestStore(t, embServer.URL)
	lexicalID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindBugfix,
		Title:     "Fix auth middleware nil principal panic",
		Body:      "Guard nil principal before role checks.",
	})
	if err != nil {
		t.Fatalf("AddMemory lexical: %v", err)
	}
	noiseID, err := s.AddMemory(AddMemoryParams{
		ProjectID:      "ohara",
		Kind:           MemoryKindDecision,
		Title:          "Unrelated planning decision",
		Body:           "Mostly unrelated content.",
		Classification: "foundational",
	})
	if err != nil {
		t.Fatalf("AddMemory noise: %v", err)
	}
	if _, err := s.Exec(
		`INSERT INTO obs_embeddings (obs_id, embedding, model, created_at) VALUES (?, ?, ?, datetime('now'))
		 ON CONFLICT(obs_id) DO UPDATE SET embedding=excluded.embedding, model=excluded.model, created_at=excluded.created_at`,
		noiseID, floatsToBytes([]float32{1, 0}), "test", time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("insert noise embedding: %v", err)
	}

	results, err := s.SearchMemories("auth middleware nil principal panic", "ohara", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if len(results) == 0 {
		t.Fatal("expected search results")
	}
	if results[0].ID != lexicalID {
		t.Fatalf("expected strong lexical match first, got id=%d", results[0].ID)
	}
}

func TestSearchMemoriesHybridLoadsEmbeddingsInSingleQuery(t *testing.T) {
	embServer := newMockEmbeddingServer(t, []float32{1, 0})
	defer embServer.Close()

	s := newHybridTestStore(t, embServer.URL)
	for i := 0; i < 3; i++ {
		id, err := s.AddMemory(AddMemoryParams{
			ProjectID: "ohara",
			Kind:      MemoryKindBugfix,
			Title:     "Auth middleware token issue",
			Body:      "Token bug details.",
		})
		if err != nil {
			t.Fatalf("AddMemory %d: %v", i, err)
		}
		if _, err := s.Exec(
			`INSERT INTO obs_embeddings (obs_id, embedding, model, created_at) VALUES (?, ?, ?, datetime('now'))
			 ON CONFLICT(obs_id) DO UPDATE SET embedding=excluded.embedding, model=excluded.model, created_at=excluded.created_at`,
			id, floatsToBytes([]float32{1, 0}), "test", time.Now().UTC().Format(time.RFC3339Nano),
		); err != nil {
			t.Fatalf("insert embedding %d: %v", i, err)
		}
	}

	originalQueryIt := s.hooks.queryIt
	defer func() { s.hooks.queryIt = originalQueryIt }()
	embeddingQueries := 0
	s.hooks.queryIt = func(db queryer, query string, args ...any) (rowScanner, error) {
		if strings.Contains(query, "FROM obs_embeddings") {
			embeddingQueries++
		}
		return originalQueryIt(db, query, args...)
	}

	if _, err := s.SearchMemories("Auth middleware token issue", "ohara", "", "", "", MemoryStatusActive, 10, ""); err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if embeddingQueries != 1 {
		t.Fatalf("expected 1 embedding query, got %d", embeddingQueries)
	}
}

func TestSearchMemoriesExcludesArchivedAndExpired(t *testing.T) {
	s := newTestStore(t)

	_, _ = s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "Auth middleware baseline",
		Body:      "Current policy",
	})

	archivedID, _ := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "Auth middleware baseline",
		Body:      "Old archived policy",
	})
	_, _ = s.UpdateMemory(archivedID, UpdateMemoryParams{
		Status:  &[]string{MemoryStatusArchived}[0],
		ActorID: "test",
	})

	_, _ = s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "Auth middleware baseline",
		Body:      "Expired policy",
		ExpiresAt: time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339),
	})

	results, err := s.SearchMemories("Auth middleware baseline", "ohara", "", "", "", MemoryStatusActive, 20, "")
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	for _, item := range results {
		if item.Status == MemoryStatusArchived {
			t.Fatalf("archived memory %d should not be returned in active search", item.ID)
		}
	}
}

func TestDeterministicEmbeddingBackendSupportsHybridRRF(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "http://127.0.0.1:11434")
	ftsOnlyID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindPattern,
		Title:     "Middleware ranking notes",
		Body:      "Search ranking notes with loose guidance.",
	})
	if err != nil {
		t.Fatalf("AddMemory fts-only: %v", err)
	}
	dualLaneID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "Reciprocal rank fusion policy",
		Body:      "Combine lexical and vector lanes with reciprocal rank fusion.",
	})
	if err != nil {
		t.Fatalf("AddMemory dual-lane: %v", err)
	}
	if _, err := s.Exec(`DELETE FROM obs_embeddings WHERE obs_id = ?`, ftsOnlyID); err != nil {
		t.Fatalf("delete fts-only embedding: %v", err)
	}

	results, err := s.SearchMemories("combine search ranks with reciprocal fusion", "ohara", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	if len(results) < 2 {
		t.Fatalf("expected at least 2 results, got %d", len(results))
	}
	if results[0].ID != dualLaneID {
		t.Fatalf("expected dual-lane memory %d first, got %d (fts-only=%d)", dualLaneID, results[0].ID, ftsOnlyID)
	}
}

func TestSearchMemoriesActiveFiltersSupersededAndWrongProject(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "http://127.0.0.1:11434")
	currentID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "Current auth policy",
		Body:      "Use rotating refresh tokens with replay protection.",
	})
	if err != nil {
		t.Fatalf("AddMemory current: %v", err)
	}
	oldID, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "Current auth policy",
		Body:      "Legacy static refresh tokens.",
	})
	if err != nil {
		t.Fatalf("AddMemory old: %v", err)
	}
	if _, err := s.Exec(`UPDATE memory_items SET superseded_by = ? WHERE id = ?`, currentID, oldID); err != nil {
		t.Fatalf("mark superseded_by: %v", err)
	}
	_, err = s.AddMemory(AddMemoryParams{
		ProjectID: "other-project",
		Kind:      MemoryKindDecision,
		Title:     "Current auth policy",
		Body:      "Wrong project policy should not leak.",
	})
	if err != nil {
		t.Fatalf("AddMemory wrong-project: %v", err)
	}

	results, err := s.SearchMemories("current auth policy", "ohara", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	for _, item := range results {
		if item.ProjectID != "ohara" {
			t.Fatalf("wrong project memory leaked: %s", item.ProjectID)
		}
		if item.ID == oldID {
			t.Fatalf("superseded-linked memory %d leaked into active results", oldID)
		}
	}
}

// -- TF-IDF reranker tests --

func TestRerankTFIDFBasic(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	s.cfg.RerankerBackend = "tfidf"

	items := []MemoryItem{
		{ID: 1, Title: "JWT signing algorithm", Body: "All tokens signed with RS256 using 2048-bit RSA keys."},
		{ID: 2, Title: "Database backup strategy", Body: "Backups run daily at 2 AM using SQLite .backup command."},
		{ID: 3, Title: "API rate limiting", Body: "Login endpoint limited to 5 requests per minute per IP."},
	}
	ranked, err := s.RerankMemoriesWithLLM("JWT signing RSA keys", items, 3)
	if err != nil {
		t.Fatalf("rerank failed: %v", err)
	}
	if len(ranked) != 3 {
		t.Fatalf("expected 3 results, got %d", len(ranked))
	}
	// Item 1 (JWT) should be ranked highest.
	if ranked[0].ID != 1 {
		t.Errorf("expected JWT item first, got ID %d", ranked[0].ID)
	}
}

func TestRerankTFIDFInvertsOrder(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	s.cfg.RerankerBackend = "tfidf"

	items := []MemoryItem{
		{ID: 1, Title: "Database connection pool", Body: "Connection pool capped at 25 with SetMaxOpenConns."},
		{ID: 2, Title: "Deploy blue-green", Body: "Production uses blue-green deployment with traffic shifting."},
		{ID: 3, Title: "Logging with slog", Body: "All services use structured logging with Go slog package."},
	}
	ranked, err := s.RerankMemoriesWithLLM("deployment strategy production traffic", items, 3)
	if err != nil {
		t.Fatalf("rerank failed: %v", err)
	}
	// Item 2 (deployment) should be ranked highest.
	if ranked[0].ID != 2 {
		t.Errorf("expected deployment item first, got ID %d", ranked[0].ID)
	}
}

func TestRerankNoneBackend(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	s.cfg.RerankerBackend = "none"

	items := []MemoryItem{
		{ID: 1, Title: "First", Body: "First item body."},
		{ID: 2, Title: "Second", Body: "Second item body."},
		{ID: 3, Title: "Third", Body: "Third item body."},
	}
	ranked, err := s.RerankMemoriesWithLLM("any query", items, 3)
	if err != nil {
		t.Fatalf("rerank with none backend failed: %v", err)
	}
	// With "none", should return items in original order.
	if ranked[0].ID != 1 {
		t.Errorf("expected original order preserved, got ID %d", ranked[0].ID)
	}
}

func TestRerankTFIDFHandlesEmpty(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	s.cfg.RerankerBackend = "tfidf"

	ranked, err := s.RerankMemoriesWithLLM("query", nil, 3)
	if err != nil {
		t.Fatalf("rerank nil failed: %v", err)
	}
	if len(ranked) != 0 {
		t.Errorf("expected empty for nil input, got %d", len(ranked))
	}
}

func TestRerankUnknownBackendFallsBackToTFIDF(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	s.cfg.RerankerBackend = "magical-ranker"

	items := []MemoryItem{
		{ID: 1, Title: "Target item", Body: "This is the target item body that matches the query."},
		{ID: 2, Title: "Noise item", Body: "Completely unrelated body text here."},
	}
	ranked, err := s.RerankMemoriesWithLLM("target matches query", items, 2)
	if err != nil {
		t.Fatalf("rerank with unknown backend failed: %v", err)
	}
	// Should fall back to tfidf and rank correctly.
	if ranked[0].ID != 1 {
		t.Errorf("expected target item first (tfidf fallback), got ID %d", ranked[0].ID)
	}
}

func TestCosineTFIDFExactMatch(t *testing.T) {
	a := map[string]float64{"jwt": 1.0, "signing": 1.0, "rs256": 1.0}
	b := map[string]float64{"jwt": 1.0, "signing": 1.0, "rs256": 1.0}
	score := cosineTFIDF(a, b)
	if score < 0.99 {
		t.Errorf("expected near 1.0 for identical vectors, got %.3f", score)
	}
}

func TestCosineTFIDFNoMatch(t *testing.T) {
	a := map[string]float64{"jwt": 1.0, "signing": 1.0}
	b := map[string]float64{"database": 1.0, "backup": 1.0}
	score := cosineTFIDF(a, b)
	if score > 0.01 {
		t.Errorf("expected near 0 for disjoint vectors, got %.3f", score)
	}
}

func TestCosineTFIDFEmpty(t *testing.T) {
	if cosineTFIDF(nil, map[string]float64{"x": 1.0}) != 0 {
		t.Error("expected 0 for nil a")
	}
	if cosineTFIDF(map[string]float64{"x": 1.0}, nil) != 0 {
		t.Error("expected 0 for nil b")
	}
}

// -- Hybrid auto-detection tests --

func TestCheckHybridAvailabilityDeterministic(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	avail := s.checkHybridAvailability()
	if !avail.Enabled {
		t.Fatal("expected deterministic-test backend to be enabled")
	}
	if !avail.EmbeddingsAvailable {
		t.Fatal("expected deterministic-test embeddings to be available")
	}
}

func TestCheckHybridAvailabilityUnreachableOllama(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "ollama", "http://127.0.0.1:19999")
	avail := s.checkHybridAvailability()
	if avail.Enabled {
		t.Fatal("expected unreachable ollama to not be enabled")
	}
	if avail.Reason == "" {
		t.Fatal("expected reason for unavailable ollama")
	}
}

func TestCheckHybridAvailabilityUnknownBackend(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "unknown-backend", "")
	avail := s.checkHybridAvailability()
	if avail.Enabled {
		t.Fatal("expected unknown backend to not be enabled")
	}
}

// -- Reranker configuration tests --

func TestDefaultRerankerBackendIsTFIDF(t *testing.T) {
	cfg := FallbackConfig(t.TempDir())
	if cfg.RerankerBackend != "tfidf" {
		t.Errorf("default reranker backend = %q, want tfidf", cfg.RerankerBackend)
	}
}

func TestRerankerBackendEnvVar(t *testing.T) {
	t.Setenv("OHARA_RERANKER_BACKEND", "none")
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	if cfg.RerankerBackend != "none" {
		t.Errorf("reranker backend from env = %q, want none", cfg.RerankerBackend)
	}
}

// -- Scoring weights tests --

func TestScoringWeightsDefaultsApplied(t *testing.T) {
	cfg := FallbackConfig(t.TempDir())
	if cfg.Scoring.KindDecision != 1.5 {
		t.Errorf("default KindDecision = %f, want 1.5", cfg.Scoring.KindDecision)
	}
	if cfg.Scoring.KindDiscovery != 0.85 {
		t.Errorf("default KindDiscovery = %f, want 0.85", cfg.Scoring.KindDiscovery)
	}
	if cfg.Scoring.ClassFoundational != 1.10 {
		t.Errorf("default ClassFoundational = %f, want 1.10", cfg.Scoring.ClassFoundational)
	}
	if cfg.Scoring.HybridLexicalBonus != 0.010 {
		t.Errorf("default HybridLexicalBonus = %f, want 0.010", cfg.Scoring.HybridLexicalBonus)
	}
	if cfg.Scoring.HybridUtilityMultiplier != 0.004 {
		t.Errorf("default HybridUtilityMultiplier = %f, want 0.004", cfg.Scoring.HybridUtilityMultiplier)
	}
}

func TestScoringWeightsCustomPreserved(t *testing.T) {
	cfg := FallbackConfig(t.TempDir())
	cfg.Scoring = ScoringWeights{
		KindDecision: 2.0,
		KindBugfix:   5.0,
	}
	applyScoringDefaults(&cfg.Scoring)
	// Set values should be preserved.
	if cfg.Scoring.KindDecision != 2.0 {
		t.Errorf("custom KindDecision = %f, want 2.0", cfg.Scoring.KindDecision)
	}
	if cfg.Scoring.KindBugfix != 5.0 {
		t.Errorf("custom KindBugfix = %f, want 5.0", cfg.Scoring.KindBugfix)
	}
	// Unset values should get defaults.
	if cfg.Scoring.KindProcedure != 1.4 {
		t.Errorf("default KindProcedure = %f, want 1.4", cfg.Scoring.KindProcedure)
	}
}

func TestHybridScoreModifiersUsesConfig(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	// Set extreme custom weights.
	s.cfg.Scoring.HybridKindDecisionBonus = 0.999
	s.cfg.Scoring.HybridArchivedPenalty = 0.001

	item := MemoryItem{
		ID:     1,
		Kind:   MemoryKindDecision,
		Status: MemoryStatusActive,
		Title:  "Test",
		Body:   "Test body",
	}
	mod := s.hybridScoreModifiers(item)
	if mod < 0.9 {
		t.Errorf("expected high decision bonus from custom weight, got %f", mod)
	}
}

func TestScoringWeightsAllHaveDefaults(t *testing.T) {
	sw := ScoringWeights{}
	applyScoringDefaults(&sw)
	// Spot-check that all fields are non-zero after defaults.
	checks := []struct {
		name  string
		value float64
	}{
		{"KindDecision", sw.KindDecision},
		{"KindProcedure", sw.KindProcedure},
		{"KindBugfix", sw.KindBugfix},
		{"KindPattern", sw.KindPattern},
		{"KindConfig", sw.KindConfig},
		{"KindPostmortem", sw.KindPostmortem},
		{"KindDiscovery", sw.KindDiscovery},
		{"ClassFoundational", sw.ClassFoundational},
		{"ClassTactical", sw.ClassTactical},
		{"ClassObservational", sw.ClassObservational},
		{"Recency7DayBoost", sw.Recency7DayBoost},
		{"Recency30DayBoost", sw.Recency30DayBoost},
		{"OutcomeSuccessBonus", sw.OutcomeSuccessBonus},
		{"OutcomeFailurePenalty", sw.OutcomeFailurePenalty},
		{"HybridLexicalBonus", sw.HybridLexicalBonus},
		{"HybridLexicalScoreBonus", sw.HybridLexicalScoreBonus},
		{"HybridKindDecisionBonus", sw.HybridKindDecisionBonus},
		{"HybridKindProcedureBonus", sw.HybridKindProcedureBonus},
		{"HybridKindPatternBonus", sw.HybridKindPatternBonus},
		{"HybridKindBugfixBonus", sw.HybridKindBugfixBonus},
		{"HybridClassFoundBonus", sw.HybridClassFoundBonus},
		{"HybridClassObsPenalty", sw.HybridClassObsPenalty},
		{"HybridArchivedPenalty", sw.HybridArchivedPenalty},
		{"HybridExpiredPenalty", sw.HybridExpiredPenalty},
		{"HybridUntrustedPenalty", sw.HybridUntrustedPenalty},
		{"HybridRecency7DayBonus", sw.HybridRecency7DayBonus},
		{"HybridRecencyOldPenalty", sw.HybridRecencyOldPenalty},
		{"HybridUtilityMultiplier", sw.HybridUtilityMultiplier},
	}
	for _, c := range checks {
		if c.value == 0 {
			t.Errorf("scoring weight %s has zero value after defaults", c.name)
		}
	}
}

// -- Embedder interface and registry tests --

// testEmbedder is a mock embedder for testing the registry.
type testEmbedder struct {
	dim int
}

func (t testEmbedder) Embed(text string) ([]float32, error) {
	vec := make([]float32, t.dim)
	for i := range vec {
		vec[i] = float32(i) * 0.001
	}
	return vec, nil
}

func TestRegisterEmbedderAndUse(t *testing.T) {
	// Register a custom backend.
	RegisterEmbedder("test-registry", testEmbedder{dim: 64})

	s := newHybridTestStoreWithBackend(t, "test-registry", "")
	vec, err := s.embedText("hello world")
	if err != nil {
		t.Fatalf("embedText with registered backend: %v", err)
	}
	if len(vec) != 64 {
		t.Errorf("expected dim 64 from registered embedder, got %d", len(vec))
	}
}

func TestEmbedderInterfaceSatisfied(t *testing.T) {
	// Verify deterministicEmbedder satisfies the Embedder interface.
	var _ Embedder = deterministicEmbedder{dim: 128}
	// Verify testEmbedder satisfies it too.
	var _ Embedder = testEmbedder{dim: 64}
}

func TestRegisteredBackendShowsAvailable(t *testing.T) {
	RegisterEmbedder("available-check", testEmbedder{dim: 32})
	s := newHybridTestStoreWithBackend(t, "available-check", "")
	avail := s.checkHybridAvailability()
	if !avail.Enabled {
		t.Fatal("expected registered backend to be available")
	}
	if !avail.EmbeddingsAvailable {
		t.Fatal("expected registered backend embeddings to be available")
	}
}

func TestDefaultDeterministicIsRegistered(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "deterministic-test", "")
	vec, err := s.embedText("test")
	if err != nil {
		t.Fatalf("deterministic-test embedder not registered: %v", err)
	}
	if len(vec) != 128 {
		t.Errorf("expected default dim 128, got %d", len(vec))
	}
}

func TestUnknownBackendStillFails(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "nonexistent-vendor-xyz", "")
	_, err := s.embedText("test")
	if err == nil {
		t.Fatal("expected error for unregistered backend")
	}
}

func TestStaticTestBackendRegisteredAndWorks(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "static-test", "")
	vec, err := s.embedText("any text")
	if err != nil {
		t.Fatalf("static-test embedder not registered: %v", err)
	}
	if len(vec) != 64 {
		t.Errorf("expected static-test dim 64, got %d", len(vec))
	}
	// All text should produce the same vector (constant).
	vec2, _ := s.embedText("different text")
	for i := range vec {
		if vec[i] != vec2[i] {
			t.Fatalf("static-test should be constant, mismatch at index %d", i)
		}
	}
}

func TestStaticTestBackendEnablesHybrid(t *testing.T) {
	// hybridEnabled should return true for registered backends.
	s := newHybridTestStoreWithBackend(t, "static-test", "")
	if !s.hybridEnabled() {
		t.Fatal("expected hybridEnabled=true for static-test backend")
	}
}

func TestHybridEnabledForRegisteredCustomBackend(t *testing.T) {
	RegisterEmbedder("custom-hybrid-check", testEmbedder{dim: 16})
	s := newHybridTestStoreWithBackend(t, "custom-hybrid-check", "")
	if !s.hybridEnabled() {
		t.Fatal("expected hybridEnabled=true for custom registered backend")
	}
}

func TestCosineSimilarityDimMismatchReturnsZero(t *testing.T) {
	// Different dimensions should not silently truncate — return 0.
	a := []float32{1, 0, 0, 0}
	b := []float32{1, 0, 0}
	score := cosineSimilarity(a, b)
	if score != 0 {
		t.Errorf("expected 0 for dim mismatch, got %f", score)
	}
}

func TestVectorSearchSkipsDimMismatchedEmbeddings(t *testing.T) {
	s := newHybridTestStoreWithBackend(t, "static-test", "")
	id, err := s.AddMemory(AddMemoryParams{
		ProjectID: "ohara",
		Kind:      MemoryKindDecision,
		Title:     "Dim mismatch test",
		Body:      "This memory has a wrong-dimension embedding.",
	})
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	// Store a 2-d embedding (static-test produces 64-d, so this is mismatched).
	if _, err := s.Exec(
		`INSERT INTO obs_embeddings (obs_id, embedding, model, created_at) VALUES (?, ?, ?, datetime('now'))
		 ON CONFLICT(obs_id) DO UPDATE SET embedding=excluded.embedding, model=excluded.model, created_at=excluded.created_at`,
		id, floatsToBytes([]float32{1, 0}), "wrong-model", time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("insert mismatched embedding: %v", err)
	}

	// Query with 64-d vector (static-test produces 64-d via embedText).
	queryVec, err := s.embedText("test query")
	if err != nil {
		t.Fatalf("embedText: %v", err)
	}
	if len(queryVec) != 64 {
		t.Fatalf("expected 64-d query, got %d", len(queryVec))
	}

	// vectorSearchMemories should skip the 2-d stored embedding and return no candidates.
	results, err := s.vectorSearchMemories(queryVec, searchFilter("ohara", "", "", "", MemoryStatusActive, "", temporalFilters{}), 10)
	if err != nil {
		t.Fatalf("vectorSearchMemories: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results (mismatched dim should be skipped), got %d", len(results))
	}
}
