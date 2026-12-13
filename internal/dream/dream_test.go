package dream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashwnn/ohara/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New(store.Config{DataDir: t.TempDir(), NoJobWorker: true, RetrievalMode: "fts5"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func addMemory(t *testing.T, s *store.Store, p store.AddMemoryParams) int64 {
	t.Helper()
	if p.ProjectID == "" {
		p.ProjectID = "ledger"
	}
	if p.Kind == "" {
		p.Kind = store.MemoryKindPattern
	}
	id, err := s.AddMemory(p)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func fakeLLM(t *testing.T, content func(string) string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var req struct {
			Model          string  `json:"model"`
			Temperature    float64 `json:"temperature"`
			ResponseFormat struct {
				Type string `json:"type"`
			} `json:"response_format"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Model != "test-model" || req.Temperature != 0 || req.ResponseFormat.Type != "json_object" {
			t.Errorf("unexpected chat parameters: %+v", req)
		}
		var prompt strings.Builder
		for _, message := range req.Messages {
			prompt.WriteString(message.Content)
			prompt.WriteByte('\n')
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content(prompt.String())}}},
			"usage":   map[string]int{"prompt_tokens": 11, "completion_tokens": 6},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestRunCuesIncremental(t *testing.T) {
	s := testStore(t)
	id := addMemory(t, s, store.AddMemoryParams{Title: "Storage boundary", Body: "Keep SQL inside the repository package."})
	server, calls := fakeLLM(t, func(string) string {
		return `{"questions":["which component owns persistence","where are SQL statements","who manages storage","which package keeps queries"],"keywords":["persistence","database"]}`
	})
	opts := Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}}
	report, err := Run(context.Background(), s, opts)
	if err != nil || report.Processed != 1 || report.CuesWritten != 1 || report.Errors != 0 ||
		report.PromptTokens != 11 || report.CompletionTokens != 6 || calls.Load() != 1 {
		t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
	}
	item, err := s.GetMemory(id)
	if err != nil || !strings.Contains(item.DreamKeys, "persistence") {
		t.Fatalf("stored cues: %+v err=%v", item, err)
	}
	items, err := s.SearchMemories("which component owns persistence", "ledger", "", "", "", "", 10, "")
	if err != nil || len(items) != 1 || items[0].ID != id || items[0].DreamKeys != "" {
		t.Fatalf("cue search: %+v err=%v", items, err)
	}
	report, err = Run(context.Background(), s, opts)
	if err != nil || report.Processed != 0 || calls.Load() != 1 {
		t.Fatalf("second run=%+v calls=%d err=%v", report, calls.Load(), err)
	}
}

func TestRunCuesTruncatesExcessKeywords(t *testing.T) {
	s := testStore(t)
	id := addMemory(t, s, store.AddMemoryParams{Title: "Storage boundary", Body: "Keep SQL inside the repository package."})
	server, calls := fakeLLM(t, func(string) string {
		return `{"questions":["q1","q2","q3","q4"],"keywords":["k1","k2","k3","k4","k5","k6","k7","k8","k9","k10"]}`
	})
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}})
	if err != nil || report.Processed != 1 || report.CuesWritten != 1 || report.Errors != 0 || calls.Load() != 1 {
		t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
	}
	item, err := s.GetMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	want := "q1\nq2\nq3\nq4\nk1\nk2\nk3\nk4\nk5\nk6\nk7\nk8"
	if item.DreamKeys != want {
		t.Fatalf("stored cues=%q, want %q", item.DreamKeys, want)
	}
}

func TestRunCuesFiltersInvalidKeywordsBeforeTruncation(t *testing.T) {
	s := testStore(t)
	id := addMemory(t, s, store.AddMemoryParams{Title: "Storage boundary", Body: "Keep SQL inside the repository package."})
	oversize := strings.Repeat("x", 501)
	payload, err := json.Marshal(map[string]any{
		"questions": []string{"q1", "q2", "q3", "q4"},
		"keywords":  []string{"k1", "", "k2", oversize, "k3", "k4", "k5", "k6", "k7", "k8", "k9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	server, calls := fakeLLM(t, func(string) string { return string(payload) })
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}})
	if err != nil || report.Processed != 1 || report.CuesWritten != 1 || report.Errors != 0 || calls.Load() != 1 {
		t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
	}
	item, err := s.GetMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	want := "q1\nq2\nq3\nq4\nk1\nk2\nk3\nk4\nk5\nk6\nk7\nk8"
	if item.DreamKeys != want {
		t.Fatalf("stored cues=%q, want %q", item.DreamKeys, want)
	}
}

func TestRunCuesRejectsInvalidQuestions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		questions []string
	}{
		{name: "three questions", questions: []string{"q1", "q2", "q3"}},
		{name: "five questions", questions: []string{"q1", "q2", "q3", "q4", "q5"}},
		{name: "empty question", questions: []string{"q1", " \t", "q3", "q4"}},
		{name: "oversize question", questions: []string{strings.Repeat("x", 501), "q2", "q3", "q4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			id := addMemory(t, s, store.AddMemoryParams{Title: "Storage", Body: "Keep SQL in the repository."})
			payload, err := json.Marshal(map[string]any{"questions": tc.questions, "keywords": []string{"database"}})
			if err != nil {
				t.Fatal(err)
			}
			server, calls := fakeLLM(t, func(string) string { return string(payload) })
			report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}})
			if err != nil || report.Processed != 1 || report.CuesWritten != 0 || report.Errors != 1 || calls.Load() != 2 {
				t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
			}
			item, err := s.GetMemory(id)
			if err != nil || item.DreamKeys != "" {
				t.Fatalf("invalid cues were stored: %+v err=%v", item, err)
			}
		})
	}
}

func TestRunCuesReprocessesVersionOneCues(t *testing.T) {
	s := testStore(t)
	id := addMemory(t, s, store.AddMemoryParams{Title: "Storage boundary", Body: "Keep SQL inside the repository package."})
	item, err := s.GetMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDreamKeys(id, "old cue", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDreamed(id, "cues", 1, item.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	server, calls := fakeLLM(t, func(string) string {
		return `{"questions":["q1","q2","q3","q4"],"keywords":["database"]}`
	})
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}})
	if err != nil || report.Processed != 1 || report.CuesWritten != 1 || report.Errors != 0 || calls.Load() != 1 {
		t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
	}
	item, err = s.GetMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	if want := "q1\nq2\nq3\nq4\ndatabase"; item.DreamKeys != want {
		t.Fatalf("stored cues=%q, want %q", item.DreamKeys, want)
	}
	var dreamVersion int
	if err := s.QueryRow(`SELECT dream_version FROM memory_items WHERE id = ?`, id).Scan(&dreamVersion); err != nil || dreamVersion != 2 {
		t.Fatalf("dream_version=%d err=%v, want 2", dreamVersion, err)
	}
	var progressVersion int
	if err := s.QueryRow(`SELECT prompt_version FROM dream_progress WHERE memory_id = ? AND op = 'cues'`, id).Scan(&progressVersion); err != nil || progressVersion != 2 {
		t.Fatalf("prompt_version=%d err=%v, want 2", progressVersion, err)
	}
}

func TestPromptVersions(t *testing.T) {
	versions := PromptVersions()
	if versions["cues"] != 2 || versions["facts"] != 1 || versions["supersede"] != 1 {
		t.Fatalf("prompt versions=%+v, want cues=2 facts=1 supersede=1", versions)
	}
}

func TestRunFactsGroundingAndDedupe(t *testing.T) {
	s := testStore(t)
	source := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindPostmortem, Title: "Transcript",
		Body: strings.Repeat("Repository layer owns persistence and stores invoice events after commit. ", 100), SessionID: "s1"})
	server, _ := fakeLLM(t, func(string) string {
		return `{"facts":[{"text":"Repository layer owns persistence.","keywords":["storage"]},{"text":"Repository layer owns persistence.","keywords":[]},{"text":"The moon is made entirely of caramel.","keywords":["astronomy"]}]}`
	})
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"facts"}})
	if err != nil || report.FactsCreated != 1 || report.FactsRejected != 1 || report.Errors != 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	items, err := s.GetMemories("ledger", "", store.MemoryKindDiscovery, "", 10)
	if err != nil || len(items) != 1 || items[0].DerivedFrom == nil || *items[0].DerivedFrom != source ||
		items[0].SessionID != "s1" || items[0].Body != "Repository layer owns persistence." ||
		items[0].Source != "dream" || items[0].WrittenBy != "dream" || items[0].DreamKeys != "storage" {
		t.Fatalf("derived facts: %+v err=%v", items, err)
	}
	if _, err := s.Exec(`UPDATE memory_items SET updated_at = '2099-01-01T00:00:00.000' WHERE id = ?`, source); err != nil {
		t.Fatal(err)
	}
	report, err = Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"facts"}})
	if err != nil || report.FactsCreated != 0 || report.FactsRejected != 1 {
		t.Fatalf("rerun duplicated facts: report=%+v err=%v", report, err)
	}
}

func TestRunSupersede(t *testing.T) {
	for _, tc := range []struct {
		name       string
		confidence float64
		apply      bool
		proposed   int
		applied    int
	}{
		{"propose only", 0.9, false, 1, 0},
		{"apply", 0.9, true, 1, 1},
		{"low confidence", 0.79, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			old := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindDecision, Title: "Cache backend", Body: "Use a local cache."})
			current := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindDecision, Title: "Cache backend", Body: "Use Redis cache."})
			for id, ts := range map[int64]string{old: "2020-01-01T00:00:00.000", current: "2021-01-01T00:00:00.000"} {
				if _, err := s.Exec(`UPDATE memory_items SET created_at = ? WHERE id = ?`, ts, id); err != nil {
					t.Fatal(err)
				}
			}
			server, _ := fakeLLM(t, func(prompt string) string {
				if strings.Index(prompt, "Use a local cache.") > strings.Index(prompt, "Use Redis cache.") {
					t.Errorf("older A and newer B were reversed: %s", prompt)
				}
				return fmt.Sprintf(`{"relation":"supersedes","confidence":%.2f,"reason":"backend changed"}`, tc.confidence)
			})
			report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model",
				Ops: []string{"supersede"}, ApplySupersession: tc.apply})
			if err != nil || report.Errors != 0 || report.SupersessionsProposed != tc.proposed || report.SupersessionsApplied != tc.applied {
				t.Fatalf("report=%+v err=%v", report, err)
			}
			if len(report.Proposals) != tc.proposed {
				t.Fatalf("proposals=%+v, want %d", report.Proposals, tc.proposed)
			}
			for _, id := range []int64{old, current} {
				if got := report.OperationResults[id]["supersede"]; got != OperationSucceeded {
					t.Errorf("memory %d supersede outcome=%q, want %q", id, got, OperationSucceeded)
				}
			}
			if tc.proposed != 0 {
				proposal := report.Proposals[0]
				if proposal.OlderID != old || proposal.NewerID != current || proposal.Relation != "supersedes" ||
					proposal.Confidence != tc.confidence || proposal.Applied != tc.apply {
					t.Fatalf("proposal=%+v", proposal)
				}
			}
			var accesses int
			if err := s.QueryRow(`SELECT sum(access_count) FROM memory_items WHERE id IN (?, ?)`, old, current).Scan(&accesses); err != nil || accesses != 0 {
				t.Fatalf("dreaming recorded retrieval accesses: count=%d err=%v", accesses, err)
			}
			item, err := s.GetMemory(old)
			if err != nil || (item.SupersededBy != nil) != (tc.applied == 1) ||
				(item.SupersededBy != nil && *item.SupersededBy != current) {
				t.Fatalf("old item=%+v err=%v", item, err)
			}
			related, err := s.GetRelated(current, "supersedes")
			if err != nil || len(related) != tc.proposed {
				t.Fatalf("relations=%+v err=%v", related, err)
			}
		})
	}
}

func TestMalformedJSONRetriesOnce(t *testing.T) {
	s := testStore(t)
	addMemory(t, s, store.AddMemoryParams{Title: "Storage", Body: "Keep SQL in the repository."})
	server, calls := fakeLLM(t, func(string) string { return `{"questions":` })
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}})
	if err != nil || report.Processed != 1 || report.Errors != 1 || calls.Load() != 2 ||
		report.PromptTokens != 22 || report.CompletionTokens != 12 {
		t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
	}
}

func TestReportIncludesBoundedRedactedOperationErrors(t *testing.T) {
	s := testStore(t)
	for i := range 23 {
		addMemory(t, s, store.AddMemoryParams{Title: fmt.Sprintf("Note %d", i), Body: "Storage note."})
	}
	secret := "sk-" + strings.Repeat("a", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("server does not support hijacking")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/" + secret,
		Ops: []string{"cues"}, Concurrency: 4})
	if err != nil || report.Processed != 23 || report.Errors != 23 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		ErrorDetails []struct {
			MemoryID int64  `json:"memory_id"`
			Op       string `json:"op"`
			Message  string `json:"message"`
		} `json:"error_details"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.ErrorDetails) != 20 {
		t.Fatalf("error details count=%d, want 20", len(output.ErrorDetails))
	}
	seen := map[int64]bool{}
	for _, detail := range output.ErrorDetails {
		if detail.MemoryID == 0 || seen[detail.MemoryID] || detail.Op != "cues" ||
			(!strings.Contains(detail.Message, "[SECRET]") && !strings.Contains(detail.Message, "[endpoint]")) ||
			strings.Contains(detail.Message, secret) {
			t.Errorf("invalid or insufficiently redacted detail for memory %d, op %q", detail.MemoryID, detail.Op)
		}
		seen[detail.MemoryID] = true
	}
}

func TestReportErrorDetailsForFactsAndSupersede(t *testing.T) {
	for _, op := range []string{"facts", "supersede"} {
		t.Run(op, func(t *testing.T) {
			s := testStore(t)
			if op == "facts" {
				addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindPostmortem, Title: "Transcript",
					Body: strings.Repeat("The repository stores invoices after transactions commit. ", 100)})
			} else {
				for i, body := range []string{"Use a local cache.", "Use a Redis cache."} {
					id := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindDecision, Title: "Cache backend", Body: body})
					if _, err := s.Exec(`UPDATE memory_items SET created_at = ? WHERE id = ?`,
						fmt.Sprintf("202%d-01-01T00:00:00Z", i), id); err != nil {
						t.Fatal(err)
					}
				}
			}
			server, _ := fakeLLM(t, func(string) string { return `{` })
			report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1",
				Model: "test-model", Ops: []string{op}})
			if err != nil || report.Errors != 1 || len(report.ErrorDetails) != 1 ||
				report.ErrorDetails[0].MemoryID == 0 || report.ErrorDetails[0].Op != op ||
				report.ErrorDetails[0].Message == "" {
				t.Fatalf("report=%+v err=%v", report, err)
			}
		})
	}
}

func TestMalformedJSONRepair(t *testing.T) {
	s := testStore(t)
	addMemory(t, s, store.AddMemoryParams{Title: "Storage", Body: "Keep SQL in the repository."})
	var replies atomic.Int64
	server, calls := fakeLLM(t, func(string) string {
		if replies.Add(1) == 1 {
			return "{"
		}
		return `{"questions":["where is SQL","where are queries","which package owns storage","how is persistence organized"],"keywords":["database"]}`
	})
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}})
	if err != nil || report.CuesWritten != 1 || report.Errors != 0 || calls.Load() != 2 ||
		report.PromptTokens != 22 || report.CompletionTokens != 12 {
		t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
	}
}

func TestReportOperationResultsDistinguishOutcomes(t *testing.T) {
	s := testStore(t)
	short := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindDiscovery, Title: "Short note", Body: "A short note."})
	long := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindDiscovery, Title: "Long transcript",
		Body: strings.Repeat("Repository stores SQL queries. ", 130)})
	failed := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindDiscovery, Title: "Bad cue", Body: "bad cue transcript"})
	server, _ := fakeLLM(t, func(prompt string) string {
		switch {
		case strings.Contains(prompt, "Extract up to"):
			return `{"facts":[{"text":"Repository stores SQL queries.","keywords":["database"]}]}`
		case strings.Contains(prompt, "bad cue"):
			return `{`
		default:
			return `{"questions":["where is SQL","where are queries","which package owns storage","how is persistence organized"],"keywords":["database"]}`
		}
	})
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model",
		Ops: []string{"cues", "facts", "supersede"}})
	if err != nil || report.Processed != 4 || report.Errors != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	assertOutcome := func(id int64, op string, want OperationStatus) {
		t.Helper()
		if got := report.OperationResults[id][op]; got != want {
			t.Errorf("memory %d %s outcome=%q, want %q (all outcomes: %+v)", id, op, got, want, report.OperationResults)
		}
	}
	for _, id := range []int64{short, long, failed} {
		assertOutcome(id, "supersede", OperationSkipped)
	}
	assertOutcome(short, "cues", OperationSucceeded)
	assertOutcome(short, "facts", OperationSkipped)
	assertOutcome(long, "cues", OperationSucceeded)
	assertOutcome(long, "facts", OperationSucceeded)
	assertOutcome(failed, "cues", OperationFailed)
	assertOutcome(failed, "facts", OperationSkipped)
	var status string
	if err := s.QueryRow(`SELECT status FROM memory_jobs WHERE memory_id = ? AND job_type = 'dream_cues'`, failed).Scan(&status); err != nil || status != "retry" {
		t.Errorf("failed cues job status=%q err=%v, want retry", status, err)
	}
	if err := s.QueryRow(`SELECT status FROM memory_jobs WHERE memory_id = ? AND job_type = 'dream_facts'`, long).Scan(&status); err != nil || status != "done" {
		t.Errorf("successful facts job status=%q err=%v, want done", status, err)
	}
	var skippedJobs int
	if err := s.QueryRow(`SELECT COUNT(*) FROM memory_jobs WHERE memory_id = ? AND job_type IN ('dream_facts', 'dream_supersede')`, short).Scan(&skippedJobs); err != nil || skippedJobs != 0 {
		t.Errorf("inapplicable facts/supersede jobs=%d err=%v, want no rows", skippedJobs, err)
	}
}

func TestReportOperationResultsAreExactBeyondErrorCap(t *testing.T) {
	s := testStore(t)
	ids := make([]int64, 0, 23)
	for i := range 23 {
		ids = append(ids, addMemory(t, s, store.AddMemoryParams{Title: fmt.Sprintf("Note %d", i), Body: "Storage note."}))
	}
	server, _ := fakeLLM(t, func(string) string { return `{` })
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model",
		Ops: []string{"cues"}, Concurrency: 4})
	if err != nil || report.Errors != 23 || len(report.ErrorDetails) != 20 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if len(report.OperationResults) != len(ids) {
		t.Fatalf("operation result memories=%d, want %d", len(report.OperationResults), len(ids))
	}
	for _, id := range ids {
		if got := report.OperationResults[id]["cues"]; got != OperationFailed {
			t.Errorf("memory %d cues outcome=%q, want %q", id, got, OperationFailed)
		}
	}
}

func TestReportOperationResultsMarkLimitedWorkPending(t *testing.T) {
	s := testStore(t)
	first := addMemory(t, s, store.AddMemoryParams{Title: "First", Body: "Storage note."})
	second := addMemory(t, s, store.AddMemoryParams{Title: "Second", Body: "Storage note."})
	server, _ := fakeLLM(t, func(string) string {
		return `{"questions":["where is SQL","where are queries","which package owns storage","how is persistence organized"],"keywords":["database"]}`
	})
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model",
		Ops: []string{"cues"}, Limit: 1})
	if err != nil || report.Processed != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if got := report.OperationResults[first]["cues"]; got != OperationSucceeded {
		t.Errorf("first outcome=%q, want %q", got, OperationSucceeded)
	}
	if got := report.OperationResults[second]["cues"]; got != OperationPending {
		t.Errorf("second outcome=%q, want %q", got, OperationPending)
	}
}

func TestConcurrencyAndProjectLimit(t *testing.T) {
	s := testStore(t)
	for i := range 4 {
		addMemory(t, s, store.AddMemoryParams{Title: fmt.Sprintf("Ledger %d", i), Body: "Storage note."})
	}
	addMemory(t, s, store.AddMemoryParams{ProjectID: "other", Title: "Other", Body: "Other note."})
	var active, peak, calls atomic.Int64
	gate := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		if calls.Add(1) == 2 {
			close(gate)
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": `{"questions":["question one","question two","question three","question four"],"keywords":[]}`}}},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL, Ops: []string{"cues"},
		Project: "ledger", Limit: 2, Concurrency: 2, Timeout: 3 * time.Second})
	if err != nil || report.Processed != 2 || report.CuesWritten != 2 || calls.Load() != 2 || peak.Load() != 2 {
		t.Fatalf("report=%+v calls=%d peak=%d err=%v", report, calls.Load(), peak.Load(), err)
	}
}

func TestSupersedeRequiresStrictlyNewerMemory(t *testing.T) {
	s := testStore(t)
	for _, body := range []string{"Use a local cache.", "Use Redis cache."} {
		id := addMemory(t, s, store.AddMemoryParams{Kind: store.MemoryKindDecision, Title: "Cache backend", Body: body})
		if _, err := s.Exec(`UPDATE memory_items SET created_at = '2020-01-01T00:00:00.000' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	server, calls := fakeLLM(t, func(string) string {
		return `{"relation":"supersedes","confidence":1,"reason":"changed"}`
	})
	report, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model",
		Ops: []string{"supersede"}, ApplySupersession: true})
	if err != nil || report.SupersessionsProposed != 0 || report.SupersessionsApplied != 0 || calls.Load() != 0 {
		t.Fatalf("report=%+v calls=%d err=%v", report, calls.Load(), err)
	}
}

func TestHTTPFailureIsRetryableWithoutRepair(t *testing.T) {
	s := testStore(t)
	addMemory(t, s, store.AddMemoryParams{Title: "Storage", Body: "Keep SQL in the repository."})
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	opts := Options{BaseURL: server.URL, Ops: []string{"cues"}}
	for i := int64(1); i <= 2; i++ {
		report, err := Run(context.Background(), s, opts)
		if err != nil || report.Processed != 1 || report.Errors != 1 || calls.Load() != i {
			t.Fatalf("run=%d report=%+v calls=%d err=%v", i, report, calls.Load(), err)
		}
	}
}

func TestCancellationStopsRequest(t *testing.T) {
	s := testStore(t)
	addMemory(t, s, store.AddMemoryParams{Title: "Storage", Body: "Keep SQL in the repository."})
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		close(started)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("server did not observe cancellation")
		}
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, s, Options{BaseURL: server.URL, Ops: []string{"cues"}})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run error=%v, want context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not stop dream worker")
	}
}

func TestRetrievalDoesNotCallModel(t *testing.T) {
	s := testStore(t)
	addMemory(t, s, store.AddMemoryParams{Title: "Storage boundary", Body: "Keep SQL inside the repository package."})
	server, calls := fakeLLM(t, func(string) string {
		return `{"questions":["which component owns persistence","where are SQL statements","who manages storage","which package keeps queries"],"keywords":["persistence"]}`
	})
	if _, err := Run(context.Background(), s, Options{BaseURL: server.URL + "/v1", Model: "test-model", Ops: []string{"cues"}}); err != nil {
		t.Fatal(err)
	}
	server.Close()
	query := "which component owns persistence"
	items, err := s.SearchMemories(query, "ledger", "", "", "", "", 10, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("search: %+v err=%v", items, err)
	}
	pack, err := s.BuildPack(store.PackParams{ProjectID: "ledger", Task: query})
	if err != nil || pack.ItemCount != 1 {
		t.Fatalf("pack: %+v err=%v", pack, err)
	}
	prime, _, err := s.BuildPrime(store.PackParams{ProjectID: "ledger", Task: query}, "md", false)
	if err != nil || !strings.Contains(prime, "Storage boundary") || calls.Load() != 1 {
		t.Fatalf("prime=%q calls=%d err=%v", prime, calls.Load(), err)
	}
}
