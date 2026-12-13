package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSearchTopUpUsesDreamKeysAndSourceEligibility(t *testing.T) {
	s := dreamTestStore(t)
	strict := addTopUpMemory(t, s, AddMemoryParams{Title: "strict", Body: "quasar nebula orbit"})
	cueOnly := addTopUpMemory(t, s, AddMemoryParams{Title: "ordinary memo", Body: "Unrelated source text."})
	if err := s.SetDreamKeys(strict, "private strict cue", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDreamKeys(cueOnly, "quasar nebula private topup cue", 1); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		addTopUpMemory(t, s, AddMemoryParams{Title: fmt.Sprintf("partial-%d", i), Body: "quasar nebula notes"})
	}
	sourceID := addTopUpMemory(t, s, AddMemoryParams{Kind: MemoryKindDecision, Title: "source", Body: "original transcript"})
	source, err := s.PeekMemory(sourceID)
	if err != nil {
		t.Fatal(err)
	}
	factID, _, err := s.AddDreamFact(*source, "quasar nebula obsolete fact", "")
	if err != nil {
		t.Fatal(err)
	}
	archived := MemoryStatusArchived
	if _, err := s.UpdateMemory(sourceID, UpdateMemoryParams{Status: &archived}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"quasar nebula orbit", "quasar nebula orbit absentterm"} {
		items, err := s.SearchMemories(query, "topup", "", "", "", MemoryStatusActive, 20, "")
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, item := range items {
			if item.ID == factID {
				t.Errorf("%q returned fact with archived source", query)
			}
			if item.DreamKeys != "" {
				t.Errorf("%q exposed cues for memory %d", query, item.ID)
			}
			found = found || item.ID == cueOnly
		}
		if !found {
			t.Errorf("%q did not return cue-only candidate: %v", query, searchTitles(items))
		}
	}
	internal, err := s.searchMemories("quasar nebula orbit", "topup", "", "", "", MemoryStatusActive, 20, "", "", false)
	if err != nil || len(internal) != 1 || internal[0].ID != strict || internal[0].DreamKeys == "" {
		t.Fatalf("task search must remain strict and retain internal cues: %+v err=%v", internal, err)
	}
}

func addTopUpMemory(t *testing.T, s *Store, p AddMemoryParams) int64 {
	t.Helper()
	if p.ProjectID == "" {
		p.ProjectID = "topup"
	}
	if p.Scope == "" {
		p.Scope = MemoryScopeProject
	}
	if p.Kind == "" {
		p.Kind = MemoryKindDiscovery
	}
	id, err := s.AddMemory(p)
	if err != nil {
		t.Fatalf("add %q: %v", p.Title, err)
	}
	return id
}

func searchTitles(items []MemoryItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Title)
	}
	return out
}

func seedKafkaTopUp(t *testing.T, s *Store) []int64 {
	t.Helper()
	var ids []int64
	for _, m := range []struct{ title, body string }{
		{"strict", "kafka consumer rebalance storm during deploy"},
		{"partial-kc", "kafka consumer group naming convention"},
		{"partial-cr", "consumer rebalance protocol switched to cooperative"},
		{"partial-kr", "kafka rebalance timeout raised"},
		{"partial-kr2", "kafka partitions rebalance after broker loss"},
		{"single", "kafka broker disk filled up"},
		{"unrelated", "postgres vacuum schedule"},
	} {
		ids = append(ids, addTopUpMemory(t, s, AddMemoryParams{Title: m.title, Body: m.body}))
	}
	return ids
}

// TestSearchMemoriesTopsUpPartialMatches reproduces the truncation seen on
// LongMemEval-S: a single strict (AND) match used to suppress the OR fallback
// entirely, so explicit search returned one result even when many memories
// shared most of the query terms.
func TestSearchMemoriesTopsUpPartialMatches(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	ids := seedKafkaTopUp(t, s)

	items, err := s.SearchMemories("kafka consumer rebalance", "topup", "", "", "", MemoryStatusActive, 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 5 {
		t.Fatalf("want 5 results (1 strict + 4 top-up), got %d: %v", len(items), searchTitles(items))
	}
	if items[0].ID != ids[0] {
		t.Fatalf("strict match must rank first, got %v", searchTitles(items))
	}
	for _, item := range items[1:] {
		if !strings.HasPrefix(item.Title, "partial-") {
			t.Fatalf("only two-term partial matches may top up, got %v", searchTitles(items))
		}
	}

	wide, err := s.SearchMemories("kafka consumer rebalance", "topup", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(wide) != 5 {
		t.Fatalf("single-term and unrelated memories must not pad results, got %v", searchTitles(wide))
	}

	limited, err := s.SearchMemories("kafka consumer rebalance", "topup", "", "", "", MemoryStatusActive, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 2 || limited[0].ID != ids[0] {
		t.Fatalf("limit 2: got %v", searchTitles(limited))
	}
}

func TestSearchMemoriesTopUpKeepsStrictOrderAndDedupes(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	addTopUpMemory(t, s, AddMemoryParams{Title: "strict-1", Body: "redis cache eviction policy changed to allkeys-lru"})
	addTopUpMemory(t, s, AddMemoryParams{Title: "strict-2", Body: "redis cache eviction storms on deploy"})
	addTopUpMemory(t, s, AddMemoryParams{Title: "partial-1", Body: "redis cache warmup on boot"})
	addTopUpMemory(t, s, AddMemoryParams{Title: "partial-2", Body: "cache eviction metrics dashboard"})

	strictOnly, err := s.searchMemories("redis cache eviction", "topup", "", "", "", MemoryStatusActive, 10, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(strictOnly) != 2 {
		t.Fatalf("strict baseline: got %v", searchTitles(strictOnly))
	}

	items, err := s.SearchMemories("redis cache eviction", "topup", "", "", "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("want 4 results, got %v", searchTitles(items))
	}
	for i := range strictOnly {
		if items[i].ID != strictOnly[i].ID {
			t.Fatalf("strict prefix changed: strict=%v got=%v", searchTitles(strictOnly), searchTitles(items))
		}
	}
	seen := map[int64]bool{}
	for _, item := range items {
		if seen[item.ID] {
			t.Fatalf("duplicate result %q in %v", item.Title, searchTitles(items))
		}
		seen[item.ID] = true
	}
}

func TestSearchMemoriesTopUpHonoursFilters(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	addTopUpMemory(t, s, AddMemoryParams{Title: "strict", Body: "grafana dashboard alert routing", SessionID: "sess-a"})
	addTopUpMemory(t, s, AddMemoryParams{Title: "ok-partial", Body: "grafana alert thresholds", SessionID: "sess-a"})
	addTopUpMemory(t, s, AddMemoryParams{Title: "other-session", Body: "grafana alert upgrade notes", SessionID: "sess-b"})
	addTopUpMemory(t, s, AddMemoryParams{ProjectID: "elsewhere", Title: "other-project", Body: "grafana dashboard backups", SessionID: "sess-a"})
	addTopUpMemory(t, s, AddMemoryParams{Title: "expired", Body: "grafana alert silence", SessionID: "sess-a",
		ExpiresAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)})
	oldID := addTopUpMemory(t, s, AddMemoryParams{Title: "superseded", Body: "grafana dashboard routing tree v1", SessionID: "sess-a"})
	newID := addTopUpMemory(t, s, AddMemoryParams{Title: "replacement", Body: "loki retention policy", SessionID: "sess-a"})
	if _, err := s.db.Exec(`UPDATE memory_items SET superseded_by = ? WHERE id = ?`, newID, oldID); err != nil {
		t.Fatal(err)
	}
	addTopUpMemory(t, s, AddMemoryParams{Title: "wrong-kind", Kind: MemoryKindDecision, Body: "grafana alert ownership", SessionID: "sess-a"})

	items, err := s.SearchMemories("grafana dashboard alert session:sess-a", "topup", "", MemoryKindDiscovery, "", MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Title != "strict" || items[1].Title != "ok-partial" {
		t.Fatalf("want [strict ok-partial], got %v", searchTitles(items))
	}
}

func TestSearchMemoriesTopUpNeverFillsEmptyStrictResult(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	seedKafkaTopUp(t, s)

	// "zookeeper" matches nothing, so the strict query is empty and the
	// existing zero-match fallback decides the result, not top-up.
	got, err := s.SearchMemories("zookeeper ensemble", "topup", "", "", "", MemoryStatusActive, 5, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("want no results, got %v", searchTitles(got))
	}
}

// topUpVectorEmbedder makes only the query, the strict memory and one
// lexically unrelated memory vector-similar, so hybrid fusion returns fewer
// candidates than the limit and top-up has room to fill.
type topUpVectorEmbedder struct{}

func (topUpVectorEmbedder) Embed(text string) ([]float32, error) {
	if strings.Contains(text, `"kafka"`) || strings.Contains(text, "storm") || strings.Contains(text, "postgres") {
		return []float32{1, 0, 0, 0}, nil
	}
	return []float32{0, 1, 0, 0}, nil
}

func TestSearchMemoriesHybridAppendsTopUpAfterFusedResults(t *testing.T) {
	RegisterEmbedder("topup-vector-test", topUpVectorEmbedder{})
	s := newHybridTestStoreWithBackend(t, "topup-vector-test", "")
	ids := seedKafkaTopUp(t, s)
	if n, err := s.IndexEmbeddings(ids); err != nil || n != len(ids) {
		t.Fatalf("indexed %d/%d: %v", n, len(ids), err)
	}

	items, err := s.SearchMemories("kafka consumer rebalance", "topup", "", "", "", MemoryStatusActive, 5, "")
	if err != nil {
		t.Fatal(err)
	}
	got := searchTitles(items)
	if len(items) != 5 || items[0].ID != ids[0] || items[1].Title != "unrelated" {
		t.Fatalf("want [strict unrelated partial-*...], got %v", got)
	}
	for i, item := range items[2:] {
		if !strings.HasPrefix(item.Title, "partial-") {
			t.Fatalf("top-up must follow fused results, got %v", got)
		}
		if item.RelevanceScore >= items[1].RelevanceScore || (i > 0 && item.RelevanceScore >= items[i+1].RelevanceScore) {
			t.Fatalf("top-up scores must stay below fused scores and decrease: %v", items)
		}
	}
}

// TestPackTaskSearchDoesNotTopUp guards context packs: task-context selection
// must stay as selective as before, so its internal search keeps strict-only
// results when the AND query matches.
func TestPackTaskSearchDoesNotTopUp(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	addTopUpMemory(t, s, AddMemoryParams{Title: "strict", Body: "terraform state lock contention"})
	addTopUpMemory(t, s, AddMemoryParams{Title: "partial", Body: "terraform state module layout"})

	explicit, err := s.SearchMemories("terraform state lock", "topup", "", "", "", MemoryStatusActive, 40, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(explicit) != 2 {
		t.Fatalf("explicit search should top up, got %v", searchTitles(explicit))
	}
	items, err := s.searchMemories("terraform state lock", "topup", "", "", "", MemoryStatusActive, 40, "", "now", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title != "strict" {
		t.Fatalf("pack search must stay strict-only, got %v", searchTitles(items))
	}
}
