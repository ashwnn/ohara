package store

import "testing"

func TestRareIdentifierScore(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	var rows []BulkSeedMemoryParams
	for _, title := range []string{"ParseLedgerFile", "schema", "queue", "export", "worker", "database", "cache", "payments"} {
		rows = append(rows, BulkSeedMemoryParams{ProjectID: "ledger", Kind: MemoryKindPattern, Title: title, Body: "implementation notes"})
	}
	if _, err := s.BulkSeedMemories(rows); err != nil {
		t.Fatal(err)
	}
	items, err := s.SearchMemories("ParseLedgerFile", "ledger", "", "", "", "", 1, "")
	if err != nil || len(items) != 1 || items[0].RelevanceScore <= 0 {
		t.Fatalf("rare match should score above zero: %+v, %v", items, err)
	}
}

func TestHybridFallbackPrefersSpecificFix(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "hybrid"
	s.cfg.EmbeddingBackend = "static-test"
	ids, err := s.BulkSeedMemories([]BulkSeedMemoryParams{
		{ProjectID: "ledger", Kind: MemoryKindDecision, Title: "Webhook signature", Body: "Validate signatures before accepting the payload."},
		{ProjectID: "ledger", Kind: MemoryKindBugfix, Title: "Webhook retry jitter", Body: "Randomize the delay on each delivery attempt."},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IndexEmbeddings(ids); err != nil {
		t.Fatal(err)
	}
	items, err := s.SearchMemories("fix webhook retry jitter", "ledger", "", "", "", "", 3, "")
	if err != nil || len(items) != 2 || items[0].ID != ids[1] {
		t.Fatalf("fallback order=%v err=%v", memoryItemIDs(items), err)
	}
}

func TestSparseFallbackAbstains(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	if _, err := s.BulkSeedMemories([]BulkSeedMemoryParams{
		{ProjectID: "ledger", Kind: MemoryKindBugfix, Title: "Fix ledger rounding", Body: "Use decimal arithmetic."},
		{ProjectID: "ledger", Kind: MemoryKindPattern, Title: "Frontend notes", Body: "Track colour palettes."},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"fix typography", 0}, {"distributed stream processing notes", 0}, {"migrate decimal compiler plugin", 0},
		{"fix rounding", 1}, {"ledger rounding regression", 1}, {"decimal", 1},
	} {
		items, err := s.SearchMemories(tc.query, "ledger", "", "", "", "", 5, "")
		if err != nil || len(items) != tc.want {
			t.Errorf("%q returned %v err=%v", tc.query, memoryItemIDs(items), err)
		}
	}
}
