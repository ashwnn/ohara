package store

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countingRegressionEmbedder struct {
	calls atomic.Int64
}

func (e *countingRegressionEmbedder) Embed(text string) ([]float32, error) {
	e.calls.Add(1)
	return deterministicTestEmbedding(text, 128), nil
}

func TestRegressionMemoryExpiryAndPackRecency(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	now := time.Now().UTC()
	for _, tc := range []struct {
		title string
		when  time.Time
	}{
		{"expired", now.Add(-time.Minute)},
		{"future", now.Add(time.Minute)},
	} {
		_, err := s.AddMemory(AddMemoryParams{
			ProjectID: "expiry-regression", Scope: MemoryScopeProject,
			Kind: MemoryKindDecision, Title: tc.title, Body: "expirytest body",
			ExpiresAt: tc.when.Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.GetMemories("expiry-regression", "", "", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	search, err := s.SearchMemories("expirytest", "expiry-regression", "", "", "", "", 20, "")
	if err != nil {
		t.Fatal(err)
	}
	pack, err := s.BuildPack(PackParams{ProjectID: "expiry-regression", Explain: true})
	if err != nil {
		t.Fatal(err)
	}
	for name, items := range map[string][]MemoryItem{"get": list, "search": search, "pack": pack.MemoryItems} {
		if len(items) != 1 || items[0].Title != "future" {
			t.Errorf("%s: got %v", name, items)
		}
	}
	if len(pack.Explain) != 1 || pack.Explain[0].ScoreComponents["recency_boost"] != 0.08 {
		t.Errorf("fresh memory recency: %+v", pack.Explain)
	}
}

func TestRegressionParseDBTime(t *testing.T) {
	for _, tc := range []struct {
		text string
		ok   bool
	}{
		{"2026-01-02T03:04:05.123456789Z", true},
		{"2026-01-02T03:04:05+02:00", true},
		{"2026-01-02T03:04:05.123", true},
		{"2026-01-02 03:04:05.123", true},
		{"not-a-time", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got, ok := parseDBTime(tc.text)
			if ok != tc.ok {
				t.Fatalf("parse %q: ok=%v", tc.text, ok)
			}
			if ok && !strings.Contains(tc.text, "+") && got.Location() != time.UTC {
				t.Fatalf("expected UTC, got %v", got.Location())
			}
		})
	}
}

func TestRegressionAsOfFractionalSecondBoundary(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	id, err := s.AddMemory(AddMemoryParams{
		ProjectID: "asof-regression", Kind: MemoryKindDecision, Scope: MemoryScopeProject,
		Title: "temporal boundary", Body: "timing marker",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE memory_items SET valid_from = NULL, valid_to = ? WHERE id = ?", "2026-01-01T00:00:00.750", id); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		asof string
		want int
	}{{"2026-01-01T00:00:00Z", 1}, {"2026-01-01T00:00:00.800Z", 0}} {
		items, err := s.SearchMemories("timing asof:"+tc.asof, "asof-regression", "", "", "", "", 10, "")
		if err != nil || len(items) != tc.want {
			t.Errorf("asof %s: got %d, want %d; err=%v", tc.asof, len(items), tc.want, err)
		}
	}
}

func TestRegressionRetrievalMode(t *testing.T) {
	embedder := &countingRegressionEmbedder{}
	RegisterEmbedder("regression-count-mode", embedder)
	s := newHybridTestStoreWithBackend(t, "regression-count-mode", "")
	s.cfg.RetrievalMode = "fts5"
	if got := s.ResolvedRetrievalMode(); got != "fts5" || s.hybridEnabled() {
		t.Errorf("explicit fts5 resolved to %s", got)
	}
	_, err := s.SearchMemories("regression", "", "", "", "", "", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := embedder.calls.Load(); got != 0 {
		t.Errorf("fts5 made %d embedding calls", got)
	}
	s.cfg.RetrievalMode = "auto"
	if got := s.ResolvedRetrievalMode(); got != "hybrid" {
		t.Errorf("auto resolved to %s", got)
	}
	s.cfg.RetrievalMode = "hybrid"
	s.cfg.EmbeddingBackend = "unknown-regression-backend"
	if got := s.ResolvedRetrievalMode(); got != "fts5" {
		t.Errorf("unknown backend resolved to %s", got)
	}
}

func TestRegressionAvailabilityProbeCached(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	cfg := FallbackConfig(t.TempDir())
	cfg.NoJobWorker = true
	cfg.RetrievalMode = "auto"
	cfg.EmbeddingBackend = "ollama"
	cfg.OllamaURL = server.URL
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 3; i++ {
		if mode := s.ResolvedRetrievalMode(); mode != "hybrid" {
			t.Fatalf("resolved mode %s", mode)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("got %d probes, want 1", got)
	}
}

func TestRegressionSearchLimit(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	for i := 0; i < 8; i++ {
		_, err := s.AddMemory(AddMemoryParams{
			ProjectID: "limit-regression", Scope: MemoryScopeProject,
			Kind: MemoryKindDiscovery, Title: fmt.Sprintf("entry %d", i),
			Body: "alphaterm commonword",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{"alphaterm commonword", "alphaterm missingword"} {
		items, err := s.SearchMemories(query, "limit-regression", "", "", "", "", 2, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 2 {
			t.Errorf("query %q returned %d items", query, len(items))
		}
	}
}

func TestRegressionConflictUsesStoredEmbeddings(t *testing.T) {
	embedder := &countingRegressionEmbedder{}
	RegisterEmbedder("regression-count-conflict", embedder)
	cfg := FallbackConfig(t.TempDir())
	cfg.NoJobWorker = true
	cfg.RetrievalMode = "hybrid"
	cfg.EmbeddingBackend = "regression-count-conflict"
	cfg.EmbeddingDim = 128
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for i := 0; i < 4; i++ {
		title := fmt.Sprintf("Existing subject %d", i)
		body := fmt.Sprintf("Earlier record %d", i)
		id, err := s.AddMemory(AddMemoryParams{
			ProjectID: "conflict-regression", Scope: MemoryScopeProject,
			Kind: MemoryKindDecision, Title: title, Body: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.indexMemoryEmbedding(id, title+"\n"+body); err != nil {
			t.Fatal(err)
		}
	}
	embedder.calls.Store(0)
	_, err = s.DetectConflict(AddMemoryParams{
		ProjectID: "conflict-regression", Kind: MemoryKindDecision,
		Title: "Unrelated proposal", Body: "Different subject matter",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := embedder.calls.Load(); got != 1 {
		t.Errorf("got %d embed calls, want 1", got)
	}
}

func TestRegressionPackRejectsOtherSessionObservations(t *testing.T) {
	s := newTestStore(t)
	_, err := s.AddMemory(AddMemoryParams{
		ProjectID: "session-regression", Scope: MemoryScopeProject,
		Kind: MemoryKindDiscovery, Title: "Episode", Body: "session secret",
		Classification: "observational", SessionID: "session-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		session string
		want    bool
	}{{"", false}, {"session-b", false}, {"session-a", true}} {
		pack, err := s.BuildPack(PackParams{ProjectID: "session-regression", SessionID: tc.session})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(pack.Pack, "session secret"); got != tc.want {
			t.Errorf("session %q: got %q", tc.session, pack.Pack)
		}
	}
}

func TestRegressionPackDurableAndDomainCandidates(t *testing.T) {
	s := newTestStore(t)
	seeds := []BulkSeedMemoryParams{{
		ProjectID: "pool-regression", Kind: MemoryKindDecision,
		Title: "old durable decision", Body: "durable content", Domain: "target",
	}}
	for i := 0; i < 155; i++ {
		seeds = append(seeds, BulkSeedMemoryParams{
			ProjectID: "pool-regression", Kind: MemoryKindDiscovery,
			Title: fmt.Sprintf("newer item %d", i), Body: "other content", Domain: "other",
		})
	}
	ids, err := s.BulkSeedMemories(seeds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE memory_items SET updated_at = '2020-01-01T00:00:00' WHERE id = ?", ids[0]); err != nil {
		t.Fatal(err)
	}
	for _, domain := range []string{"", "target"} {
		pack, err := s.BuildPack(PackParams{ProjectID: "pool-regression", Domain: domain, BudgetTokens: 800})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pack.Pack, "old durable decision") {
			t.Errorf("domain %q omitted old durable decision", domain)
		}
	}
}

func TestRegressionPackReportsTruncatedBody(t *testing.T) {
	s := newTestStore(t)
	_, err := s.AddMemory(AddMemoryParams{
		ProjectID: "truncation-regression", Kind: MemoryKindDecision, Scope: MemoryScopeProject,
		Title: "long decision", Body: strings.Repeat("longword ", 120),
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.BuildPack(PackParams{ProjectID: "truncation-regression", BudgetTokens: 100, Explain: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.ItemCount != 1 || !result.Truncated {
		t.Fatalf("expected selected truncated item: %+v", result)
	}
}

func TestRegressionPackFileAndOutcomeScoring(t *testing.T) {
	s := newTestStore(t)
	id, err := s.AddMemory(AddMemoryParams{
		ProjectID: "scoring-regression", Kind: MemoryKindDecision, Scope: MemoryScopeProject,
		Title: "target", Body: "body", AppliesToJSON: `{"files":["src/target.go"]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"success", "success", "failure"} {
		if _, err := s.db.Exec("INSERT INTO memory_outcomes (memory_id, status) VALUES (?, ?)", id, status); err != nil {
			t.Fatal(err)
		}
	}
	result, err := s.BuildPack(PackParams{ProjectID: "scoring-regression", Files: []string{"target.go"}, Explain: true})
	if err != nil || len(result.Explain) != 1 {
		t.Fatalf("pack: %+v, %v", result, err)
	}
	components := result.Explain[0].ScoreComponents
	if components["file_relevance"] != 0.18 || components["outcome_weight"] < 0.009 || components["outcome_weight"] > 0.011 {
		t.Fatalf("components: %+v", components)
	}
}
