package dreamreplay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	cfg := store.FallbackConfig(t.TempDir())
	cfg.NoJobWorker, cfg.RetrievalMode = true, "fts5"
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func seed(t *testing.T, s *store.Store, title, body string, older bool) int64 {
	t.Helper()
	id, err := s.AddMemory(store.AddMemoryParams{ProjectID: "ledger", Kind: store.MemoryKindDecision, Title: title, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	date := "2021-01-01T00:00:00Z"
	if older {
		date = "2020-01-01T00:00:00Z"
	}
	if _, err := s.Exec(`UPDATE memory_items SET created_at = ?, updated_at = ? WHERE id = ?`, date, date, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApplySnapshot(t *testing.T) {
	s := testStore(t)
	old := seed(t, s, "Old storage", "Old note.", true)
	newer := seed(t, s, "New storage", "New note.", false)
	snap := &Snapshot{PromptVersions: dream.PromptVersions(),
		Cues:          []CueEntry{{SourceKey: "old", Keys: "database persistence"}, {SourceKey: "missing", Keys: "ignored"}},
		Facts:         []FactEntry{{SourceKey: "old", Text: "Storage uses SQL.", Keys: "database"}},
		Supersessions: []SupersessionEntry{{OlderKey: "old", NewerKey: "new", Relation: "supersedes", Confidence: 0.93}}}
	ids := map[string]int64{"old": old, "new": newer}
	stats, err := Apply(s, snap, func(key string) (int64, bool) { id, ok := ids[key]; return id, ok }, true)
	if err != nil || stats.CuesWritten != 1 || stats.FactsCreated != 1 || stats.UnknownKeys != 1 ||
		stats.SupersessionsProposed != 1 || stats.SupersessionsApplied != 1 || len(stats.FactIDs) != 1 {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	item, err := s.PeekMemory(old)
	if err != nil || item.DreamKeys != "database persistence" || item.SupersededBy == nil || *item.SupersededBy != newer {
		t.Fatalf("source=%+v err=%v", item, err)
	}
	fact, err := s.PeekMemory(stats.FactIDs[0])
	if err != nil || fact.DerivedFrom == nil || *fact.DerivedFrom != old || fact.DreamKeys != "database" {
		t.Fatalf("fact=%+v err=%v", fact, err)
	}
}

func TestCaptureApplyRoundTrip(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		response := `{"questions":["who owns storage","where are queries","which component persists data","how are records stored"],"keywords":["persistence"]}`
		switch {
		case strings.Contains(req.Messages[0].Content, "Extract up to"):
			response = `{"facts":[{"text":"Repository stores SQL queries.","keywords":["database"]}]}`
		case strings.Contains(req.Messages[0].Content, "Compare an older"):
			response = `{"relation":"supersedes","confidence":0.93,"reason":"newer decision"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": response}}}})
	}))
	t.Cleanup(server.Close)
	s := testStore(t)
	body := strings.Repeat("Repository stores SQL queries. ", 120)
	old := seed(t, s, "Storage decision", body, true)
	newer := seed(t, s, "Storage decision", "Repository stores SQL queries.", false)
	keyByID := map[int64]string{old: "old", newer: "new"}
	snap, err := Capture(context.Background(), s, dream.Options{BaseURL: server.URL, Ops: []string{"cues", "facts", "supersede"}},
		func(item store.MemoryItem) (string, bool) { key, ok := keyByID[item.ID]; return key, ok })
	if err != nil || snap.Report.Errors != 0 || len(snap.Facts) == 0 || len(snap.Supersessions) != 1 ||
		snap.Supersessions[0].Confidence != .93 || len(snap.Report.Proposals) != 0 {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
	if got := snap.Report.OperationResults[old]["facts"]; got != dream.OperationSucceeded {
		t.Fatalf("old facts outcome=%q, want %q", got, dream.OperationSucceeded)
	}
	if got := snap.Report.OperationResults[newer]["facts"]; got != dream.OperationSkipped {
		t.Fatalf("new facts outcome=%q, want %q", got, dream.OperationSkipped)
	}
	if got := snap.Report.OperationResults[newer]["supersede"]; got != dream.OperationSucceeded {
		t.Fatalf("new supersede outcome=%q, want %q", got, dream.OperationSucceeded)
	}
	path := filepath.Join(t.TempDir(), "snapshot.json")
	if err := WriteFile(path, snap); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadFile(path)
	if err != nil || !reflect.DeepEqual(snap, loaded) {
		t.Fatalf("snapshot round trip mismatch: %v", err)
	}
	fresh := testStore(t)
	seed(t, fresh, "Unrelated", "Other.", true)
	old2 := seed(t, fresh, "Storage decision", body, true)
	new2 := seed(t, fresh, "Storage decision", "Repository stores SQL queries.", false)
	ids := map[string]int64{"old": old2, "new": new2}
	stats, err := Apply(fresh, loaded, func(key string) (int64, bool) { id, ok := ids[key]; return id, ok }, false)
	if err != nil || stats.FactsCreated != len(snap.Facts) {
		t.Fatalf("apply=%+v err=%v", stats, err)
	}
	oldItem, err := fresh.PeekMemory(old2)
	if err != nil || oldItem.SupersededBy != nil {
		t.Fatalf("proposal applied without flag: item=%+v err=%v", oldItem, err)
	}
	for _, cue := range snap.Cues {
		item, err := fresh.PeekMemory(ids[cue.SourceKey])
		if err != nil || item.DreamKeys != cue.Keys {
			t.Errorf("cue %s: %+v err=%v", cue.SourceKey, item, err)
		}
	}
	for i, factID := range stats.FactIDs {
		item, err := fresh.PeekMemory(factID)
		want := snap.Facts[i]
		if err != nil || item.DerivedFrom == nil || *item.DerivedFrom != ids[want.SourceKey] ||
			item.Body != want.Text || item.DreamKeys != want.Keys {
			t.Errorf("fact %d: %+v err=%v want=%s", i, item, err, fmt.Sprint(want))
		}
	}
}

func TestCaptureSkipsUnmappedSources(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := `{"questions":["one","two","three","four"],"keywords":["persistence"]}`
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	s := testStore(t)
	keep := seed(t, s, "Storage", "Repository stores SQL.", true)
	seed(t, s, "Other", "Other note.", false)
	snap, err := Capture(context.Background(), s, dream.Options{BaseURL: server.URL, Ops: []string{"cues"}},
		func(item store.MemoryItem) (string, bool) { return "keep", item.ID == keep })
	if err != nil || snap.SkippedSources != 1 || len(snap.Cues) != 1 || snap.Cues[0].SourceKey != "keep" {
		t.Fatalf("snapshot=%+v err=%v", snap, err)
	}
}
