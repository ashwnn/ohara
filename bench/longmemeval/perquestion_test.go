package longmemeval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ashwnn/ohara/internal/store"
)

func msg(role, content string) HaystackMessage {
	return HaystackMessage{Role: role, Content: content}
}

// syntheticRecords is a tiny dataset in the official LongMemEval schema.
func syntheticRecords() []LongMemEvalArrayRecord {
	return []LongMemEvalArrayRecord{
		{
			QuestionID:         "qa",
			QuestionType:       "single-session-user",
			Question:           "zeppelin museum visit",
			Answer:             "Friedrichshafen",
			AnswerSessionIDs:   []string{"answer_a"},
			HaystackDates:      []string{"2023/05/20 (Sat) 02:21", "2023/05/21 (Sun) 10:00", "2023/05/22 (Mon) 11:00"},
			HaystackSessionIDs: []string{"a_d1", "answer_a", "a_d2"},
			HaystackSessions: [][]HaystackMessage{
				{msg("user", "How do I bake sourdough bread?"), msg("assistant", "Feed the starter first.")},
				{msg("user", "I loved my zeppelin museum visit in Friedrichshafen."), msg("assistant", "The zeppelin museum is great.")},
				{msg("user", "Recommend a hiking trail."), msg("assistant", "Try the ridge loop.")},
			},
		},
		{
			QuestionID:         "qb",
			QuestionType:       "multi-session",
			Question:           "zeppelin guitar lessons",
			Answer:             "two",
			AnswerSessionIDs:   []string{"answer_b1", "answer_b2"},
			HaystackDates:      []string{"2023/05/20", "2023/05/21", "2023/05/22", "2023/05/23"},
			HaystackSessionIDs: []string{"answer_b1", "b_d1", "answer_b2", "b_d1"},
			HaystackSessions: [][]HaystackMessage{
				{msg("user", "I started guitar lessons this week."), msg("assistant", "Guitar lessons are fun.")},
				{msg("user", "What is the capital of Peru?"), msg("assistant", "Lima.")},
				{msg("user", "My second guitar teacher gives lessons on Fridays."), msg("assistant", "Nice guitar lessons.")},
				{msg("user", "What is the capital of Peru?"), msg("assistant", "Lima.")},
			},
		},
		{
			QuestionID:         "qc_abs",
			QuestionType:       "temporal-reasoning",
			Question:           "when did I adopt the parrot",
			Answer:             "You did not mention a parrot.",
			AnswerSessionIDs:   []string{"answer_c"},
			HaystackDates:      []string{"2023/05/20", "2023/05/21"},
			HaystackSessionIDs: []string{"answer_c", "c_d1"},
			HaystackSessions: [][]HaystackMessage{
				{msg("user", "I adopted a cat named Miso."), msg("assistant", "Congrats on adopting Miso.")},
				{msg("user", "Suggest a pasta recipe."), msg("assistant", "Try carbonara.")},
			},
		},
		{
			QuestionID:         "qd",
			QuestionType:       "temporal-reasoning",
			Question:           "marathon training schedule",
			Answer:             "16 weeks",
			AnswerSessionIDs:   []string{"answer_d"},
			HaystackDates:      []string{"2023/05/20", "2023/05/21"},
			HaystackSessionIDs: []string{"d_d1", "answer_d"},
			HaystackSessions: [][]HaystackMessage{
				{msg("user", "Explain photosynthesis."), msg("assistant", "Plants convert light.")},
				{msg("user", "My marathon training schedule is 16 weeks long."), msg("assistant", "A 16 week marathon training schedule works.")},
			},
		},
	}
}

func runSynthetic(t *testing.T, opts RunOptions) PerQuestionReport {
	t.Helper()
	report, err := RunPerQuestionRecords(context.Background(), syntheticRecords(), opts)
	if err != nil {
		t.Fatalf("RunPerQuestionRecords: %v", err)
	}
	return report
}

func TestPerQuestionIsolation(t *testing.T) {
	recs := syntheticRecords()
	haystacks := map[string]map[string]bool{}
	for _, r := range recs {
		haystacks[r.QuestionID] = map[string]bool{}
		for _, sid := range r.HaystackSessionIDs {
			haystacks[r.QuestionID][sid] = true
		}
	}
	report := runSynthetic(t, RunOptions{Workers: 2})
	if len(report.Cases) != len(recs) {
		t.Fatalf("cases = %d, want %d", len(report.Cases), len(recs))
	}
	for _, c := range report.Cases {
		for _, sid := range c.RetrievedSessionIDs {
			if !haystacks[c.QuestionID][sid] {
				t.Errorf("question %s retrieved foreign session %s", c.QuestionID, sid)
			}
		}
	}
	// qb asks about "zeppelin", which only appears in qa's haystack.
	for _, c := range report.Cases {
		if c.QuestionID != "qb" {
			continue
		}
		for _, sid := range c.RetrievedSessionIDs {
			if sid == "answer_a" {
				t.Fatal("qb retrieved qa's answer session")
			}
		}
	}
	// qa's answer session must rank first in its own haystack.
	if c := report.Cases[0]; c.QuestionID != "qa" || c.FirstRelevantRank != 1 {
		t.Fatalf("qa first relevant rank = %d (case %s), want 1", c.FirstRelevantRank, c.QuestionID)
	}
}

func TestPerQuestionDedupesRepeatedHaystackSessions(t *testing.T) {
	params := haystackSeedParams(syntheticRecords()[1])
	if len(params) != 3 {
		t.Fatalf("seed params = %d, want 3 (duplicate b_d1 seeded once)", len(params))
	}
	seen := map[string]bool{}
	for _, p := range params {
		if seen[p.SessionID] {
			t.Fatalf("session %s seeded twice", p.SessionID)
		}
		seen[p.SessionID] = true
		if p.ProjectID != perQuestionProjectID {
			t.Fatalf("project = %q", p.ProjectID)
		}
	}
	empty := LongMemEvalArrayRecord{
		HaystackSessionIDs: []string{"x", ""},
		HaystackSessions:   [][]HaystackMessage{{msg("user", "   ")}, {msg("user", "hello there")}},
	}
	if got := haystackSeedParams(empty); len(got) != 0 {
		t.Fatalf("expected empty and id-less sessions skipped, got %d", len(got))
	}
}

func TestPerQuestionAbstentionExcluded(t *testing.T) {
	report := runSynthetic(t, RunOptions{})
	if report.SelectedQuestions != 4 || report.ScoredQuestions != 3 || report.AbstentionQuestions != 1 {
		t.Fatalf("selected/scored/abstention = %d/%d/%d, want 4/3/1",
			report.SelectedQuestions, report.ScoredQuestions, report.AbstentionQuestions)
	}
	tr := report.ByQuestionType["temporal-reasoning"]
	if tr.Questions != 1 || tr.Abstention != 1 {
		t.Fatalf("temporal-reasoning questions/abstention = %d/%d, want 1/1", tr.Questions, tr.Abstention)
	}
	if report.Overall.Questions != 3 {
		t.Fatalf("overall questions = %d, want 3", report.Overall.Questions)
	}
	for _, c := range report.Cases {
		if c.QuestionID == "qc_abs" && (!c.Abstention || c.FirstRelevantRank != 0 || c.ReciprocalRank != 0) {
			t.Fatalf("abstention case scored: %+v", c)
		}
	}
	if !IsAbstention("gpt4_c27434e8_abs") || IsAbstention("abs_q1") {
		t.Fatal("IsAbstention suffix detection wrong")
	}
}

func TestPerQuestionHookCalledOncePerQuestion(t *testing.T) {
	var calls atomic.Int64
	var mu sync.Mutex
	idsPerCall := []int{}
	hook := func(ctx context.Context, s *store.Store, ids []int64) error {
		calls.Add(1)
		var n int
		if err := s.QueryRow("SELECT COUNT(*) FROM memory_items").Scan(&n); err != nil {
			return err
		}
		if n != len(ids) {
			return fmt.Errorf("store has %d memories, hook got %d ids", n, len(ids))
		}
		mu.Lock()
		idsPerCall = append(idsPerCall, len(ids))
		mu.Unlock()
		return nil
	}
	report := runSynthetic(t, RunOptions{Workers: 3, PreRetrieval: hook})
	if got := calls.Load(); got != 4 {
		t.Fatalf("hook calls = %d, want 4", got)
	}
	if !report.HookEnabled {
		t.Fatal("HookEnabled = false")
	}
	total := 0
	for _, n := range idsPerCall {
		total += n
	}
	seeded := 0
	for _, c := range report.Cases {
		seeded += c.SeededMemories
		if c.SeedMs <= 0 {
			t.Errorf("%s seed_ms = %v, want > 0", c.QuestionID, c.SeedMs)
		}
	}
	if total != seeded || seeded != 3+3+2+2 {
		t.Fatalf("hook ids total = %d, seeded = %d, want 10", total, seeded)
	}
}

func TestPerQuestionHookErrorScoredAsMiss(t *testing.T) {
	hook := func(ctx context.Context, s *store.Store, ids []int64) error {
		return errors.New("boom")
	}
	report, err := RunPerQuestionRecords(context.Background(), syntheticRecords(), RunOptions{PreRetrieval: hook})
	if err == nil {
		t.Fatal("expected error when hook fails")
	}
	if report.ErroredQuestions != 4 {
		t.Fatalf("errored = %d, want 4", report.ErroredQuestions)
	}
	if report.Overall.Questions != 3 || report.Overall.RecallAt10 != 0 {
		t.Fatalf("errored questions must stay in denominator as misses: %+v", report.Overall)
	}
}

func TestPerQuestionMismatchedArraysErrors(t *testing.T) {
	recs := syntheticRecords()[:1]
	recs[0].HaystackSessions = recs[0].HaystackSessions[:2]
	report, err := RunPerQuestionRecords(context.Background(), recs, RunOptions{})
	if err == nil || report.ErroredQuestions != 1 || report.Cases[0].Error == "" {
		t.Fatalf("expected mismatched arrays error, got err=%v cases=%+v", err, report.Cases)
	}
}

func TestPerQuestionCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report, err := RunPerQuestionRecords(ctx, syntheticRecords(), RunOptions{})
	if err == nil || report.ErroredQuestions != 4 {
		t.Fatalf("expected all questions to fail on canceled context, err=%v errored=%d", err, report.ErroredQuestions)
	}
}

func TestPerQuestionWorkersDeterministic(t *testing.T) {
	serial := runSynthetic(t, RunOptions{Workers: 1})
	parallel := runSynthetic(t, RunOptions{Workers: 4})
	if !reflect.DeepEqual(serial.Overall, parallel.Overall) {
		t.Fatalf("overall differs: %+v vs %+v", serial.Overall, parallel.Overall)
	}
	for i := range serial.Cases {
		if !reflect.DeepEqual(serial.Cases[i].RetrievedSessionIDs, parallel.Cases[i].RetrievedSessionIDs) {
			t.Fatalf("case %d retrieval differs", i)
		}
	}
}

func TestPerQuestionHybridMode(t *testing.T) {
	report := runSynthetic(t, RunOptions{Mode: "hybrid"})
	if report.RetrievalMode != "hybrid" || report.Embedder == "none" {
		t.Fatalf("mode/embedder = %s/%s", report.RetrievalMode, report.Embedder)
	}
	if _, err := RunPerQuestionRecords(context.Background(), syntheticRecords(), RunOptions{Mode: "bogus"}); err == nil {
		t.Fatal("expected unsupported mode error")
	}
}

func TestRunPerQuestionFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lme.json")
	data := `[{"question_id":"q1","question_type":"single-session-user","question":"zeppelin museum",
	"question_date":"2023/05/30","answer":7,"answer_session_ids":["s1"],
	"haystack_dates":["2023/05/20","2023/05/21"],"haystack_session_ids":["s1","s2"],
	"haystack_sessions":[[{"role":"user","content":"zeppelin museum trip","has_answer":true}],
	[{"role":"user","content":"pasta recipe"}]]}]`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err := RunPerQuestion(context.Background(), RunOptions{DatasetPath: path})
	if err != nil {
		t.Fatalf("RunPerQuestion: %v", err)
	}
	if report.DatasetPath != path || report.Overall.RecallAt1 != 1 || report.Protocol != ProtocolPerQuestion {
		t.Fatalf("unexpected report: %+v", report)
	}
	if _, err := RunPerQuestion(context.Background(), RunOptions{DatasetPath: filepath.Join(t.TempDir(), "missing.json")}); err == nil {
		t.Fatal("expected missing file error")
	}
	emptyPath := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyPath, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLongMemEvalArray(emptyPath); err == nil {
		t.Fatal("expected empty dataset error")
	}
}

func stratRecords(counts map[string]int) []LongMemEvalArrayRecord {
	var out []LongMemEvalArrayRecord
	i := 0
	// Interleave types so dataset order is not grouped by type.
	for remaining := true; remaining; {
		remaining = false
		for _, typ := range []string{"a", "b", "c"} {
			if counts[typ] > 0 {
				counts[typ]--
				out = append(out, LongMemEvalArrayRecord{QuestionID: fmt.Sprintf("q%03d", i), QuestionType: typ})
				i++
				remaining = true
			}
		}
	}
	return out
}

func typeCounts(recs []LongMemEvalArrayRecord) map[string]int {
	out := map[string]int{}
	for _, r := range recs {
		out[r.QuestionType]++
	}
	return out
}

func questionIDs(recs []LongMemEvalArrayRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.QuestionID
	}
	return out
}

func TestStratifiedSampleProportionalAndDeterministic(t *testing.T) {
	recs := stratRecords(map[string]int{"a": 50, "b": 30, "c": 20})
	s1 := StratifiedSample(recs, 10, 7)
	s2 := StratifiedSample(recs, 10, 7)
	if !reflect.DeepEqual(questionIDs(s1), questionIDs(s2)) {
		t.Fatal("same seed produced different samples")
	}
	if got := typeCounts(s1); got["a"] != 5 || got["b"] != 3 || got["c"] != 2 {
		t.Fatalf("allocation = %v, want a=5 b=3 c=2", got)
	}
	for i := 1; i < len(s1); i++ {
		if s1[i-1].QuestionID >= s1[i].QuestionID {
			t.Fatal("sample does not preserve dataset order")
		}
	}
	if reflect.DeepEqual(questionIDs(s1), questionIDs(StratifiedSample(recs, 10, 8))) {
		t.Fatal("different seeds produced identical samples")
	}
	if got := StratifiedSample(recs, 0, 7); len(got) != len(recs) {
		t.Fatalf("n=0 returned %d, want all", len(got))
	}
	if got := StratifiedSample(recs, 1000, 7); len(got) != len(recs) {
		t.Fatalf("n>len returned %d, want all", len(got))
	}
}

func TestStratifiedSampleLargestRemainder(t *testing.T) {
	recs := stratRecords(map[string]int{"a": 34, "b": 33, "c": 33})
	got := typeCounts(StratifiedSample(recs, 10, 7))
	// exact: a=3.4 b=3.3 c=3.3 -> floors 3/3/3, remainder seat to a.
	if got["a"] != 4 || got["b"] != 3 || got["c"] != 3 {
		t.Fatalf("allocation = %v, want a=4 b=3 c=3", got)
	}
	// Ties on remainder break by type name: 1/1/1 of 2 -> a and b.
	tie := typeCounts(StratifiedSample(stratRecords(map[string]int{"a": 1, "b": 1, "c": 1}), 2, 7))
	if tie["a"] != 1 || tie["b"] != 1 || tie["c"] != 0 {
		t.Fatalf("tie allocation = %v, want a=1 b=1", tie)
	}
}

func TestSelectQuestionsSampleThenLimit(t *testing.T) {
	recs := stratRecords(map[string]int{"a": 50, "b": 30, "c": 20})
	sel := SelectQuestions(recs, 10, 0, 4)
	if len(sel) != 4 {
		t.Fatalf("len = %d, want 4", len(sel))
	}
	if !reflect.DeepEqual(questionIDs(sel), questionIDs(StratifiedSample(recs, 10, DefaultSampleSeed)[:4])) {
		t.Fatal("seed 0 should use DefaultSampleSeed and limit should truncate the sample")
	}
	if got := SelectQuestions(recs, 0, 0, 3); !reflect.DeepEqual(questionIDs(got), questionIDs(recs[:3])) {
		t.Fatal("questions-limit alone should take the first N questions")
	}
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestScoreSessionsMath(t *testing.T) {
	ranked := []string{"x", "a1", "y", "a2", "z", "w", "v", "u", "t", "s"}
	sc := scoreSessions(ranked, []string{"a1", "a2"})
	if sc.firstRank != 2 || !approx(sc.rr, 0.5) {
		t.Fatalf("firstRank/rr = %d/%v", sc.firstRank, sc.rr)
	}
	if sc.hitAny != [4]bool{false, true, true, true} {
		t.Fatalf("hitAny = %v", sc.hitAny)
	}
	if !sc.hitAll5 || !sc.hitAll10 {
		t.Fatal("both answers are in top 5")
	}
	dcg := 1/math.Log2(3) + 1/math.Log2(5)
	idcg := 1 + 1/math.Log2(3)
	if !approx(sc.ndcg10, dcg/idcg) || !approx(sc.ndcg5, dcg/idcg) {
		t.Fatalf("ndcg = %v/%v, want %v", sc.ndcg5, sc.ndcg10, dcg/idcg)
	}

	partial := scoreSessions([]string{"a1", "x", "y", "z", "w", "a2"}, []string{"a1", "a2", "a3"})
	if !partial.hitAny[0] || partial.hitAll5 || partial.hitAll10 {
		t.Fatalf("partial = %+v", partial)
	}
	miss := scoreSessions([]string{"x", "y"}, []string{"a"})
	if miss.firstRank != 0 || miss.rr != 0 || miss.ndcg10 != 0 || miss.hitAny[3] {
		t.Fatalf("miss = %+v", miss)
	}
	if none := scoreSessions([]string{"a"}, nil); none.hitAny[0] || none.ndcg10 != 0 {
		t.Fatalf("no answers must score zero: %+v", none)
	}
}

func TestSessionAggMetrics(t *testing.T) {
	agg := &sessionAgg{}
	agg.add(scoreSessions([]string{"a"}, []string{"a"}))
	agg.add(scoreSessions([]string{"x", "y", "z", "a"}, []string{"a"}))
	m := agg.metrics()
	if m.Questions != 2 || !approx(m.RecallAt1, 0.5) || !approx(m.RecallAt3, 0.5) || !approx(m.RecallAt5, 1) ||
		!approx(m.RecallAt10, 1) || !approx(m.MRR, 0.625) {
		t.Fatalf("metrics = %+v", m)
	}
	if empty := (&sessionAgg{}).metrics(); empty.RecallAt1 != 0 || empty.Questions != 0 {
		t.Fatalf("empty metrics = %+v", empty)
	}
}

func TestRankSessionsUsesMemorySessionAndDedupes(t *testing.T) {
	items := []store.MemoryItem{
		{ID: 1, SessionID: "s1"},
		{ID: 2, SessionID: "s1"},
		{ID: 3, SessionID: ""},
		{ID: 4, SessionID: "s2"},
		{ID: 5, SessionID: "s3"},
	}
	if got, err := rankSessions(nil, items, 10); err != nil || !reflect.DeepEqual(got, []string{"s1", "s2", "s3"}) {
		t.Fatalf("ranked = %v err=%v", got, err)
	}
	if got, err := rankSessions(nil, items, 2); err != nil || !reflect.DeepEqual(got, []string{"s1", "s2"}) {
		t.Fatalf("depth-truncated = %v err=%v", got, err)
	}
	if got, err := memorySession(nil, store.MemoryItem{SessionID: "abc"}); err != nil || got != "abc" {
		t.Fatal("memorySession should map to SessionID")
	}
}

func TestLatencyOf(t *testing.T) {
	if (latencyOf(nil) != LatencyMetrics{}) {
		t.Fatal("empty latency should be zero")
	}
	l := latencyOf([]float64{3, 1, 2})
	if l.MaxMs != 3 || l.P50Ms != 2 || l.MeanMs != 2 {
		t.Fatalf("latency = %+v", l)
	}
}
