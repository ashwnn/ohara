package longmemeval

import (
	"context"
	"encoding/json"
	"fmt"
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

func dreamLogChatServer(t *testing.T, content func(system, prompt string) string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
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
		if len(request.Messages) == 0 {
			t.Error("dream request has no messages")
			return
		}
		var prompt strings.Builder
		for _, message := range request.Messages {
			prompt.WriteString(message.Content)
			prompt.WriteByte('\n')
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content(request.Messages[0].Content, prompt.String())}}},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func readDreamLogRecords(t *testing.T, path string) []dreamLogRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	records := make([]dreamLogRecord, 0, len(lines))
	for _, line := range lines {
		var record dreamLogRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode dream log record: %v", err)
		}
		records = append(records, record)
	}
	return records
}

func soleDreamQuestionRecord(t *testing.T, path string) dreamLogRecord {
	t.Helper()
	records := readDreamLogRecords(t, path)
	if len(records) != 2 || records[0].Type != "header" || records[1].Type != "question" {
		t.Fatalf("dream log records=%+v, want header plus one question", records)
	}
	return records[1]
}

func longDreamTranscript(marker string) string {
	return strings.Repeat("Repository stores SQL queries. ", 110) + "\n" + marker
}

func dreamAttributionRecord() LongMemEvalArrayRecord {
	return LongMemEvalArrayRecord{
		QuestionID:         "partial-attribution",
		QuestionType:       "single-session-user",
		Question:           "repository storage",
		Answer:             "SQL",
		AnswerSessionIDs:   []string{"good"},
		HaystackDates:      []string{"2023/05/20", "2023/05/21"},
		HaystackSessionIDs: []string{"bad", "good"},
		HaystackSessions: [][]HaystackMessage{
			{msg("user", longDreamTranscript("bad cue marker"))},
			{msg("user", longDreamTranscript("good session marker"))},
		},
	}
}

const (
	dreamCueResponse  = `{"questions":["where is SQL stored","which component stores queries","how does repository persistence work","what stores SQL queries"],"keywords":["database"]}`
	dreamFactResponse = `{"facts":[{"text":"Repository stores SQL queries.","keywords":["database"]}]}`
)

func TestDreamSessionCapturedRequiresEveryOperationOutcome(t *testing.T) {
	report := &dream.Report{OperationResults: map[int64]map[string]dream.OperationStatus{
		1: {"cues": dream.OperationSucceeded, "facts": dream.OperationSkipped},
		2: {"cues": dream.OperationSucceeded, "facts": dream.OperationPending},
		3: {"cues": dream.OperationSucceeded},
	}}
	if !dreamSessionCaptured(report, 1, []string{"cues", "facts"}) {
		t.Fatal("succeeded plus skipped operations should complete the session")
	}
	if dreamSessionCaptured(report, 2, []string{"cues", "facts"}) {
		t.Fatal("pending operation must keep the session incomplete")
	}
	if dreamSessionCaptured(report, 3, []string{"cues", "facts"}) {
		t.Fatal("missing operation outcome must keep the session incomplete")
	}
}

func TestFilterCapturedDreamSnapshotRequiresSuccessfulSupersedeEndpoints(t *testing.T) {
	results := map[int64]map[string]dream.OperationStatus{
		1: {"supersede": dream.OperationSucceeded},
		2: {"supersede": dream.OperationFailed},
		3: {"supersede": dream.OperationSucceeded},
	}
	snap := &dreamreplay.Snapshot{
		Report: dream.Report{OperationResults: results},
		Supersessions: []dreamreplay.SupersessionEntry{
			{OlderKey: "one", NewerKey: "two", Relation: store.RelationSupersedes},
			{OlderKey: "one", NewerKey: "three", Relation: store.RelationSupersedes},
		},
	}
	newKeys := map[string]bool{"one": true, "two": true, "three": true}
	present := map[string]int64{"one": 1, "two": 2, "three": 3}
	filterCapturedDreamSnapshot(snap, newKeys, present)
	if len(snap.Supersessions) != 1 || snap.Supersessions[0].NewerKey != "three" {
		t.Fatalf("supersessions=%+v, want only the pair with two successful endpoints", snap.Supersessions)
	}
}

func TestDreamLogPartialCaptureFiltersSessionOps(t *testing.T) {
	server, _ := dreamLogChatServer(t, func(system, prompt string) string {
		if strings.Contains(system, "Extract up to") {
			return dreamFactResponse
		}
		if strings.Contains(prompt, "bad cue marker") {
			return `{`
		}
		return dreamCueResponse
	})
	opts := dream.Options{BaseURL: server.URL, Ops: []string{"cues", "facts"}, Concurrency: 1}
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	log, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	recs := []LongMemEvalArrayRecord{dreamAttributionRecord()}
	if _, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: log.Hook}); err != nil {
		t.Fatal(err)
	}
	if log.complete["bad"] || !log.complete["good"] {
		t.Fatalf("completion=%v, want bad incomplete and good complete", log.complete)
	}
	question := soleDreamQuestionRecord(t, path)
	if !reflect.DeepEqual(question.Sessions, []string{"good"}) {
		t.Fatalf("captured sessions=%v, want only good", question.Sessions)
	}
	cueKeys := map[string]bool{}
	for _, cue := range question.Snapshot.Cues {
		cueKeys[cue.SourceKey] = true
	}
	if cueKeys["bad"] || !cueKeys["good"] {
		t.Fatalf("captured cue keys=%v, want only good", cueKeys)
	}
	factKeys := map[string]bool{}
	for _, fact := range question.Snapshot.Facts {
		factKeys[fact.SourceKey] = true
	}
	if !factKeys["bad"] || !factKeys["good"] {
		t.Fatalf("captured fact keys=%v, want facts for both sessions", factKeys)
	}
	if question.Snapshot.Report.Errors != 1 {
		t.Fatalf("report errors=%d, want exactly the bad cues failure", question.Snapshot.Report.Errors)
	}
}

func TestDreamLogDropsPartialFactsWhenFactsOpFails(t *testing.T) {
	var factRequests atomic.Int64
	server, _ := dreamLogChatServer(t, func(system, prompt string) string {
		if !strings.Contains(system, "Extract up to") {
			return dreamCueResponse
		}
		if factRequests.Add(1) == 1 {
			return dreamFactResponse
		}
		return `{`
	})
	opts := dream.Options{BaseURL: server.URL, Ops: []string{"facts"}, Concurrency: 1}
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	log, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	rec := dreamAttributionRecord()
	rec.HaystackDates = rec.HaystackDates[:1]
	rec.HaystackSessionIDs = []string{"bad"}
	rec.HaystackSessions = [][]HaystackMessage{{msg("user", strings.Repeat("Repository stores SQL queries. ", 350)+"bad cue marker")}}
	if _, err := RunPerQuestionRecords(context.Background(), []LongMemEvalArrayRecord{rec}, RunOptions{Workers: 1, PreRetrieval: log.Hook}); err != nil {
		t.Fatal(err)
	}
	question := soleDreamQuestionRecord(t, path)
	if len(question.Sessions) != 0 {
		t.Fatalf("captured sessions=%v, want none while facts op is failed", question.Sessions)
	}
	if question.Snapshot.Report.FactsCreated != 1 {
		t.Fatalf("facts created=%d, want one partial database write before the failure", question.Snapshot.Report.FactsCreated)
	}
	if len(question.Snapshot.Facts) != 0 {
		t.Fatalf("captured facts=%+v, want failed facts op entries filtered out", question.Snapshot.Facts)
	}
}

func TestDreamLogAttributesFailuresBeyondErrorDetailCap(t *testing.T) {
	server, _ := dreamLogChatServer(t, func(system, prompt string) string {
		if strings.Contains(prompt, "cue failure") {
			return `{`
		}
		return dreamCueResponse
	})
	opts := dream.Options{BaseURL: server.URL, Ops: []string{"cues"}, Concurrency: 4}
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	log, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	rec := LongMemEvalArrayRecord{
		QuestionID:       "capped-errors",
		QuestionType:     "single-session-user",
		Question:         "successful session",
		Answer:           "success",
		AnswerSessionIDs: []string{"good"},
	}
	for i := range 23 {
		sid := fmt.Sprintf("bad-%02d", i)
		content := fmt.Sprintf("cue failure transcript %02d", i)
		if i == 22 {
			sid = "good"
			content = "successful session transcript"
		}
		rec.HaystackDates = append(rec.HaystackDates, "2023/05/20")
		rec.HaystackSessionIDs = append(rec.HaystackSessionIDs, sid)
		rec.HaystackSessions = append(rec.HaystackSessions, []HaystackMessage{msg("user", content)})
	}
	if _, err := RunPerQuestionRecords(context.Background(), []LongMemEvalArrayRecord{rec}, RunOptions{Workers: 1, PreRetrieval: log.Hook}); err != nil {
		t.Fatal(err)
	}
	question := soleDreamQuestionRecord(t, path)
	if question.Snapshot.Report.Errors != 22 || len(question.Snapshot.Report.ErrorDetails) != 20 {
		t.Fatalf("errors=%d details=%d, want 22 errors with 20 bounded details",
			question.Snapshot.Report.Errors, len(question.Snapshot.Report.ErrorDetails))
	}
	if !reflect.DeepEqual(question.Sessions, []string{"good"}) {
		t.Fatalf("captured sessions=%v, want only good", question.Sessions)
	}
	if len(question.Snapshot.Cues) != 1 || question.Snapshot.Cues[0].SourceKey != "good" {
		t.Fatalf("captured cues=%+v, want only the successful session", question.Snapshot.Cues)
	}
	if len(log.complete) != 1 || !log.complete["good"] {
		t.Fatalf("completion=%v, want only good", log.complete)
	}
}

func TestDreamLogCompletesSessionsWhenOpsAreInapplicable(t *testing.T) {
	server, calls := dreamLogChatServer(t, func(system, prompt string) string {
		return dreamCueResponse
	})
	opts := dream.Options{BaseURL: server.URL, Concurrency: 1}
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	log, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RunPerQuestionRecords(context.Background(), syntheticRecords()[:1], RunOptions{Workers: 1, PreRetrieval: log.Hook}); err != nil {
		t.Fatal(err)
	}
	question := soleDreamQuestionRecord(t, path)
	wantSessions := []string{"a_d1", "answer_a", "a_d2"}
	if !reflect.DeepEqual(question.Sessions, wantSessions) {
		t.Fatalf("captured sessions=%v, want all sessions with inapplicable ops treated as complete: %v", question.Sessions, wantSessions)
	}
	if len(log.complete) != len(wantSessions) {
		t.Fatalf("completion=%v, want all sessions", log.complete)
	}
	if calls.Load() != int64(len(wantSessions)) {
		t.Fatalf("calls=%d, want only cue calls for %d sessions", calls.Load(), len(wantSessions))
	}
}

func TestDreamLogPartialCaptureRetryDoesNotDuplicateFacts(t *testing.T) {
	var badCueRequests atomic.Int64
	server, _ := dreamLogChatServer(t, func(system, prompt string) string {
		if strings.Contains(system, "Extract up to") {
			return dreamFactResponse
		}
		if strings.Contains(prompt, "bad cue marker") && badCueRequests.Add(1) <= 2 {
			return `{`
		}
		return dreamCueResponse
	})
	opts := dream.Options{BaseURL: server.URL, Ops: []string{"cues", "facts"}, Concurrency: 1}
	path := filepath.Join(t.TempDir(), "dream.jsonl")
	log, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	current := log
	var factCounts []int
	hook := func(ctx context.Context, s *store.Store, ids []int64) error {
		if err := current.Hook(ctx, s, ids); err != nil {
			return err
		}
		var badID int64
		for _, id := range ids {
			item, err := s.PeekMemory(id)
			if err != nil {
				return err
			}
			if item.SessionID == "bad" {
				badID = id
			}
		}
		if badID == 0 {
			t.Error("bad session source id not found")
			return nil
		}
		var count int
		if err := s.QueryRow(`SELECT COUNT(*) FROM memory_items WHERE derived_from = ?`, badID).Scan(&count); err != nil {
			return err
		}
		factCounts = append(factCounts, count)
		return nil
	}
	recs := []LongMemEvalArrayRecord{dreamAttributionRecord()}
	if _, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: hook}); err != nil {
		t.Fatal(err)
	}
	if log.complete["bad"] {
		t.Fatal("bad session unexpectedly completed after its first cues failure")
	}
	resumed, err := OpenDreamLog(path, true, opts)
	if err != nil {
		t.Fatal(err)
	}
	current = resumed
	if _, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{Workers: 1, PreRetrieval: hook}); err != nil {
		t.Fatal(err)
	}
	if !resumed.complete["bad"] {
		t.Fatalf("completion=%v, want bad complete after retry", resumed.complete)
	}
	if len(factCounts) != 2 || factCounts[0] != 1 || factCounts[1] != 1 {
		t.Fatalf("bad source derived fact counts across runs=%v, want [1 1]", factCounts)
	}
	records := readDreamLogRecords(t, path)
	if len(records) != 3 {
		t.Fatalf("dream log record count=%d, want header plus two question records", len(records))
	}
	if got := records[2].Snapshot.Report.FactsCreated; got != 0 {
		t.Fatalf("facts created on retry=%d, want idempotent replay/re-capture to create none", got)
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
