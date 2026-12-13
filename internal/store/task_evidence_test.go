package store

import "testing"

func TestTaskEvidence(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "hybrid"
	s.cfg.EmbeddingBackend = "static-test"
	id, err := s.AddMemory(AddMemoryParams{ProjectID: "demo", Kind: MemoryKindDecision, Title: "Cache retries", Body: "Use backoff on a cache miss.", Classification: "foundational"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.IndexEmbeddings([]int64{id}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		task string
		want int
	}{
		{"", 1}, {"  ", 1}, {"cache", 1}, {"implement cache retries", 1}, {"rotate cache certificates", 0}, {"relocate icons", 0}, {"the and", 0}, {"fix retries elsewhere", 0},
	} {
		pack, err := s.BuildPack(PackParams{ProjectID: "demo", Task: tc.task, Explain: true})
		if err != nil || pack.ItemCount != tc.want || pack.Truncated {
			t.Errorf("task %q: %+v, %v", tc.task, pack, err)
		}
	}
}
