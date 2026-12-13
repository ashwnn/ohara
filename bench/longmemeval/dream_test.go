package longmemeval

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ashwnn/ohara/bench/dreamreplay"
	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

func TestDreamLogCaptureResumeReplay(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		content := `{"questions":["question one","question two","question three","question four"],"keywords":["museum"]}`
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	opts := dream.Options{BaseURL: server.URL, Ops: []string{"cues"}, Concurrency: 2}
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	log, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	recs := syntheticRecords()[:2]
	recs[1].HaystackSessionIDs[0] = recs[0].HaystackSessionIDs[0]
	recs[1].HaystackSessions[0] = recs[0].HaystackSessions[0]
	first, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: log.Hook})
	if err != nil || calls.Load() != 5 {
		t.Fatalf("first=%+v calls=%d err=%v", first, calls.Load(), err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"question"`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	resumed, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	second, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: resumed.Hook})
	if err != nil || calls.Load() != 5 {
		t.Fatalf("resume=%+v calls=%d err=%v", second, calls.Load(), err)
	}
	replay, err := OpenDreamLog(path, false, dream.Options{})
	if err != nil {
		t.Fatal(err)
	}
	third, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: replay.Hook})
	if err != nil || calls.Load() != 5 {
		t.Fatalf("replay=%+v calls=%d err=%v", third, calls.Load(), err)
	}
	for i := range first.Cases {
		if !reflect.DeepEqual(first.Cases[i].RetrievedSessionIDs, third.Cases[i].RetrievedSessionIDs) {
			t.Fatalf("question %d capture=%v replay=%v", i, first.Cases[i].RetrievedSessionIDs, third.Cases[i].RetrievedSessionIDs)
		}
	}
}

func TestDreamLogRetriesFailedSessions(t *testing.T) {
	var calls, failures atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		content := `{"questions":["one","two","three","four"],"keywords":[]}`
		if strings.Contains(request.Messages[1].Content, "sourdough") && failures.Add(1) <= 2 {
			content = `{`
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	opts := dream.Options{BaseURL: server.URL, Ops: []string{"cues"}, Concurrency: 1}
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	log, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	recs := syntheticRecords()[:1]
	if _, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: log.Hook}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 || log.complete["a_d1"] {
		t.Fatalf("calls=%d completion=%v", calls.Load(), log.complete)
	}
	resumed, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: resumed.Hook}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 5 || !resumed.complete["a_d1"] {
		t.Fatalf("calls=%d completion=%v", calls.Load(), resumed.complete)
	}
}

func TestMemorySessionUsesDerivedSource(t *testing.T) {
	cfg := store.FallbackConfig(t.TempDir())
	cfg.NoJobWorker, cfg.RetrievalMode = true, "fts5"
	s, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	id, err := s.AddMemory(store.AddMemoryParams{ProjectID: "test", SessionID: "source-session",
		Kind: store.MemoryKindDecision, Title: "Source", Body: "Repository stores SQL."})
	if err != nil {
		t.Fatal(err)
	}
	source, err := s.PeekMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	factID, _, err := s.AddDreamFact(*source, "Repository stores SQL.", "")
	if err != nil {
		t.Fatal(err)
	}
	fact, err := s.PeekMemory(factID)
	if err != nil || fact.SessionID != source.SessionID {
		t.Fatalf("fact=%+v source=%+v err=%v", fact, source, err)
	}
	fact.SessionID = "incorrect"
	if got, err := memorySession(s, *fact); err != nil || got != "source-session" {
		t.Fatalf("source session=%q err=%v", got, err)
	}
}

func TestDreamReplayIndexesDerivedFactsForHybrid(t *testing.T) {
	t.Setenv("OHARA_BENCH_EMBEDDING_BACKEND", "")
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	if _, err := OpenDreamLog(path, true, dream.Options{Ops: []string{"facts"}}); err != nil {
		t.Fatal(err)
	}
	rec := dreamLogRecord{Type: "question", Sessions: []string{"answer_a"}, Snapshot: &dreamreplay.Snapshot{
		Facts: []dreamreplay.FactEntry{{SourceKey: "answer_a", Text: "The zeppelin museum is great."}},
	}}
	if err := appendDreamRecord(path, rec); err != nil {
		t.Fatal(err)
	}
	log, err := OpenDreamLog(path, false, dream.Options{})
	if err != nil {
		t.Fatal(err)
	}
	hook := func(ctx context.Context, s *store.Store, ids []int64) error {
		if err := log.Hook(ctx, s, ids); err != nil {
			return err
		}
		var id int64
		if err := s.QueryRow(`SELECT m.id FROM memory_items m JOIN obs_embeddings e ON e.obs_id = m.id WHERE m.derived_from IS NOT NULL`).Scan(&id); err != nil {
			return err
		}
		item, err := s.PeekMemory(id)
		if err != nil {
			return err
		}
		if session, err := memorySession(s, *item); err != nil || session != "answer_a" {
			t.Errorf("derived source session=%q err=%v", session, err)
		}
		return nil
	}
	if _, err := RunPerQuestionRecords(context.Background(), syntheticRecords()[:1], RunOptions{
		Mode: "hybrid", Workers: 1, PreRetrieval: hook,
	}); err != nil {
		t.Fatal(err)
	}
}
