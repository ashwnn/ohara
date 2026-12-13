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
