package store

import "testing"

func TestCurrentMemoryWindow(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "hybrid"
	s.cfg.EmbeddingBackend = "deterministic-test"
	add := func(title string) int64 {
		t.Helper()
		id, err := s.AddMemory(AddMemoryParams{ProjectID: "window", Kind: MemoryKindDecision, Title: title, Body: "cache configuration"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	past, future, replaced, live := add("past"), add("future"), add("replaced"), add("live")
	if _, err := s.Exec("UPDATE memory_items SET valid_to='2002-01-01T00:00:00Z' WHERE id=?", past); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec("UPDATE memory_items SET valid_from='2999-01-01T00:00:00Z' WHERE id=?", future); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateMemory(replaced, UpdateMemoryParams{SupersededBy: &live}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IndexEmbeddings([]int64{past, future, replaced, live}); err != nil {
		t.Fatal(err)
	}
	check := func(label string, items []MemoryItem, err error) {
		t.Helper()
		if err != nil || len(items) != 1 || items[0].ID != live {
			t.Errorf("%s: ids=%v err=%v", label, memoryItemIDs(items), err)
		}
	}
	items, err := s.GetMemories("window", "", "", "", 10)
	check("list", items, err)
	items, err = s.SearchMemories("cache", "window", "", "", "", "", 10, "")
	check("search", items, err)
	for _, task := range []string{"", "cache"} {
		pack, err := s.BuildPack(PackParams{ProjectID: "window", Task: task})
		if err != nil {
			t.Fatal(err)
		}
		check("pack "+task, pack.MemoryItems, nil)
		historical, err := s.BuildPack(PackParams{ProjectID: "window", Task: task, Asof: "2001-01-01T00:00:00Z"})
		if err != nil || historical.ItemCount != 2 {
			t.Errorf("history task %q: %+v, %v", task, historical, err)
		}
	}
}
