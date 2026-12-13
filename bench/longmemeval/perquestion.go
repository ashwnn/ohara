package longmemeval

// Per-question LongMemEval protocol.
//
// The official LongMemEval evaluation gives every question its own haystack
// (~50 sessions listed in haystack_session_ids / haystack_sessions) and scores
// retrieval at the session level against answer_session_ids. RunPerQuestion
// implements that protocol: each selected question gets a fresh temporary
// store seeded with only its own haystack sessions (one memory per session),
// then the question text is used as the retrieval query.
//
// The legacy global protocol (RunBenchmark with a dataset) pools every
// haystack session of every question into one store; it is a much harder,
// nonstandard setting and its numbers are not comparable to published
// LongMemEval results.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ashwnn/ohara/bench/embedenv"
	"github.com/ashwnn/ohara/internal/store"
)

const (
	// ProtocolGlobal pools all haystack sessions into one store (legacy mode).
	ProtocolGlobal = "global"
	// ProtocolPerQuestion seeds a fresh store per question with only that
	// question's haystack (official LongMemEval protocol).
	ProtocolPerQuestion = "per-question"

	// DefaultSampleSeed is the stratified-sampling seed used when Seed is 0.
	DefaultSampleSeed int64 = 7

	// perQuestionMinDepth is the minimum number of ranked sessions scored per
	// question, so Recall@10 and nDCG@10 are always measurable.
	perQuestionMinDepth = 10

	perQuestionProjectID = "longmemeval"
	abstentionSuffix     = "_abs"
)

// PreRetrievalHook runs after a per-question store is seeded and before the
// question is asked. ids are the memory IDs of the seeded haystack sessions.
// It is the extension point for offline enrichment passes (e.g. dreaming).
type PreRetrievalHook func(ctx context.Context, s *store.Store, ids []int64) error

// SessionMetrics holds session-level retrieval metrics averaged over scored
// (non-abstention) questions.
//
// RecallAtK is "recall_any": the fraction of questions with at least one
// answer session in the top K. RecallAllAtK requires every answer session to
// be in the top K. nDCG uses binary relevance per answer session.
type SessionMetrics struct {
	Questions     int     `json:"questions"`
	Abstention    int     `json:"abstention_questions"`
	Errored       int     `json:"errored_questions"`
	RecallAt1     float64 `json:"recall_at_1"`
	RecallAt3     float64 `json:"recall_at_3"`
	RecallAt5     float64 `json:"recall_at_5"`
	RecallAt10    float64 `json:"recall_at_10"`
	RecallAllAt5  float64 `json:"recall_all_at_5"`
	RecallAllAt10 float64 `json:"recall_all_at_10"`
	MRR           float64 `json:"mrr"`
	NDCGAt5       float64 `json:"ndcg_at_5"`
	NDCGAt10      float64 `json:"ndcg_at_10"`
}

// PerQuestionCase records the outcome of one question.
type PerQuestionCase struct {
	QuestionID          string   `json:"question_id"`
	QuestionType        string   `json:"question_type"`
	Question            string   `json:"question"`
	Abstention          bool     `json:"abstention"`
	HaystackSessions    int      `json:"haystack_sessions"`
	SeededMemories      int      `json:"seeded_memories"`
	AnswerSessionIDs    []string `json:"answer_session_ids"`
	RetrievedSessionIDs []string `json:"retrieved_session_ids"`
	FirstRelevantRank   int      `json:"first_relevant_rank"`
	ReciprocalRank      float64  `json:"reciprocal_rank"`
	NDCGAt10            float64  `json:"ndcg_at_10"`
	SeedMs              float64  `json:"seed_ms"`
	HookMs              float64  `json:"hook_ms"`
	QueryMs             float64  `json:"query_ms"`
	Error               string   `json:"error,omitempty"`
}

// PerQuestionTiming aggregates per-question phase timings.
type PerQuestionTiming struct {
	SeedTotalMs  float64        `json:"seed_total_ms"`
	HookTotalMs  float64        `json:"hook_total_ms"`
	QueryTotalMs float64        `json:"query_total_ms"`
	Seed         LatencyMetrics `json:"seed"`
	Hook         LatencyMetrics `json:"hook"`
	Query        LatencyMetrics `json:"query"`
}

// PerQuestionReport is the output of RunPerQuestion.
type PerQuestionReport struct {
	Protocol            string                    `json:"protocol"`
	DatasetPath         string                    `json:"dataset_path"`
	RetrievalMode       string                    `json:"retrieval_mode"`
	Embedder            string                    `json:"embedder"`
	K                   int                       `json:"k"`
	Depth               int                       `json:"depth"`
	Sample              int                       `json:"sample"`
	Seed                int64                     `json:"seed"`
	QuestionsLimit      int                       `json:"questions_limit"`
	Workers             int                       `json:"workers"`
	HookEnabled         bool                      `json:"hook_enabled"`
	DatasetQuestions    int                       `json:"dataset_questions"`
	SelectedQuestions   int                       `json:"selected_questions"`
	ScoredQuestions     int                       `json:"scored_questions"`
	AbstentionQuestions int                       `json:"abstention_questions"`
	ErroredQuestions    int                       `json:"errored_questions"`
	SelectedByType      map[string]int            `json:"selected_by_type"`
	Overall             SessionMetrics            `json:"overall"`
	ByQuestionType      map[string]SessionMetrics `json:"by_question_type"`
	Timing              PerQuestionTiming         `json:"timing"`
	RuntimeMs           float64                   `json:"runtime_ms"`
	Cases               []PerQuestionCase         `json:"cases"`
}

// LoadLongMemEvalArray reads the official LongMemEval cleaned JSON array.
func LoadLongMemEvalArray(path string) ([]LongMemEvalArrayRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var records []LongMemEvalArrayRecord
	if err := json.NewDecoder(f).Decode(&records); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	if len(records) == 0 {
		return nil, fmt.Errorf("no records in %s", path)
	}
	return records, nil
}

// IsAbstention reports whether a LongMemEval question is an abstention
// question (question_id ends in "_abs"). Abstention questions are excluded
// from retrieval averages.
func IsAbstention(questionID string) bool {
	return strings.HasSuffix(questionID, abstentionSuffix)
}

// StratifiedSample deterministically selects n records stratified by
// question_type with proportional (largest-remainder) allocation. The result
// preserves dataset order. n <= 0 or n >= len(records) returns all records.
func StratifiedSample(records []LongMemEvalArrayRecord, n int, seed int64) []LongMemEvalArrayRecord {
	if n <= 0 || n >= len(records) {
		return append([]LongMemEvalArrayRecord(nil), records...)
	}
	groups := map[string][]int{}
	for i, rec := range records {
		groups[rec.QuestionType] = append(groups[rec.QuestionType], i)
	}
	types := make([]string, 0, len(groups))
	for t := range groups {
		types = append(types, t)
	}
	sort.Strings(types)

	total := len(records)
	quota := make(map[string]int, len(types))
	type remainder struct {
		typ  string
		frac float64
	}
	rems := make([]remainder, 0, len(types))
	allocated := 0
	for _, t := range types {
		exact := float64(n) * float64(len(groups[t])) / float64(total)
		q := int(math.Floor(exact))
		quota[t] = q
		allocated += q
		rems = append(rems, remainder{typ: t, frac: exact - float64(q)})
	}
	sort.SliceStable(rems, func(i, j int) bool {
		if rems[i].frac != rems[j].frac {
			return rems[i].frac > rems[j].frac
		}
		return rems[i].typ < rems[j].typ
	})
	for i := 0; allocated < n && i < len(rems); i++ {
		quota[rems[i].typ]++
		allocated++
	}

	picked := make([]int, 0, n)
	for _, t := range types {
		idx := groups[t]
		rng := rand.New(rand.NewSource(seed ^ int64(stringHash(t))))
		perm := rng.Perm(len(idx))
		for _, p := range perm[:minInt(quota[t], len(idx))] {
			picked = append(picked, idx[p])
		}
	}
	sort.Ints(picked)
	out := make([]LongMemEvalArrayRecord, 0, len(picked))
	for _, i := range picked {
		out = append(out, records[i])
	}
	return out
}

func stringHash(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// SelectQuestions applies -sample (stratified) and then -questions-limit.
func SelectQuestions(records []LongMemEvalArrayRecord, sample int, seed int64, limit int) []LongMemEvalArrayRecord {
	if seed == 0 {
		seed = DefaultSampleSeed
	}
	selected := StratifiedSample(records, sample, seed)
	if limit > 0 && limit < len(selected) {
		selected = selected[:limit]
	}
	return selected
}

// memorySession maps a retrieved memory to its source haystack session.
func memorySession(s *store.Store, item store.MemoryItem) (string, error) {
	if item.DerivedFrom != nil {
		if s == nil {
			return "", fmt.Errorf("source store required for derived memory %d", item.ID)
		}
		source, err := s.PeekMemory(*item.DerivedFrom)
		if err != nil {
			return "", err
		}
		return source.SessionID, nil
	}
	return item.SessionID, nil
}

// rankSessions converts ranked memories into a deduplicated, ranked list of
// session IDs (first occurrence wins), truncated to depth.
func rankSessions(s *store.Store, items []store.MemoryItem, depth int) ([]string, error) {
	out := make([]string, 0, minInt(len(items), depth))
	seen := map[string]bool{}
	for _, item := range items {
		sid, err := memorySession(s, item)
		if err != nil {
			return nil, err
		}
		if sid == "" || seen[sid] {
			continue
		}
		seen[sid] = true
		out = append(out, sid)
		if len(out) >= depth {
			break
		}
	}
	return out, nil
}

// sessionScore holds the per-question session-level scores.
type sessionScore struct {
	firstRank int
	hitAny    [4]bool // @1, @3, @5, @10
	hitAll5   bool
	hitAll10  bool
	rr        float64
	ndcg5     float64
	ndcg10    float64
}

var recallCutoffs = [4]int{1, 3, 5, 10}

func scoreSessions(ranked []string, answers []string) sessionScore {
	answerSet := map[string]bool{}
	for _, a := range answers {
		answerSet[a] = true
	}
	var sc sessionScore
	if len(answerSet) == 0 {
		return sc
	}
	for i, sid := range ranked {
		if answerSet[sid] {
			sc.firstRank = i + 1
			break
		}
	}
	for i, k := range recallCutoffs {
		sc.hitAny[i] = sc.firstRank > 0 && sc.firstRank <= k
	}
	sc.hitAll5 = allInTop(ranked, answerSet, 5)
	sc.hitAll10 = allInTop(ranked, answerSet, 10)
	if sc.firstRank > 0 {
		sc.rr = 1.0 / float64(sc.firstRank)
	}
	sc.ndcg5 = sessionNDCG(ranked, answerSet, 5)
	sc.ndcg10 = sessionNDCG(ranked, answerSet, 10)
	return sc
}

func allInTop(ranked []string, answerSet map[string]bool, k int) bool {
	found := 0
	for i := 0; i < len(ranked) && i < k; i++ {
		if answerSet[ranked[i]] {
			found++
		}
	}
	return found == len(answerSet)
}

func sessionNDCG(ranked []string, answerSet map[string]bool, k int) float64 {
	dcg := 0.0
	for i := 0; i < len(ranked) && i < k; i++ {
		if answerSet[ranked[i]] {
			dcg += 1.0 / math.Log2(float64(i+2))
		}
	}
	idcg := 0.0
	for i := 0; i < minInt(len(answerSet), k); i++ {
		idcg += 1.0 / math.Log2(float64(i+2))
	}
	if idcg == 0 {
		return 0
	}
	return dcg / idcg
}

type sessionAgg struct {
	count, abstention, errored int
	hitAny                     [4]int
	hitAll5, hitAll10          int
	rr, ndcg5, ndcg10          float64
}

func (a *sessionAgg) add(sc sessionScore) {
	a.count++
	for i, hit := range sc.hitAny {
		if hit {
			a.hitAny[i]++
		}
	}
	if sc.hitAll5 {
		a.hitAll5++
	}
	if sc.hitAll10 {
		a.hitAll10++
	}
	a.rr += sc.rr
	a.ndcg5 += sc.ndcg5
	a.ndcg10 += sc.ndcg10
}

func (a *sessionAgg) metrics() SessionMetrics {
	m := SessionMetrics{Questions: a.count, Abstention: a.abstention, Errored: a.errored}
	if a.count == 0 {
		return m
	}
	n := float64(a.count)
	m.RecallAt1 = float64(a.hitAny[0]) / n
	m.RecallAt3 = float64(a.hitAny[1]) / n
	m.RecallAt5 = float64(a.hitAny[2]) / n
	m.RecallAt10 = float64(a.hitAny[3]) / n
	m.RecallAllAt5 = float64(a.hitAll5) / n
	m.RecallAllAt10 = float64(a.hitAll10) / n
	m.MRR = a.rr / n
	m.NDCGAt5 = a.ndcg5 / n
	m.NDCGAt10 = a.ndcg10 / n
	return m
}

// RunPerQuestion runs the official per-question LongMemEval protocol against
// opts.DatasetPath (default DefaultEvalsDatasetPath).
func RunPerQuestion(ctx context.Context, opts RunOptions) (PerQuestionReport, error) {
	path := strings.TrimSpace(opts.DatasetPath)
	if path == "" {
		path = DefaultEvalsDatasetPath
	}
	records, err := LoadLongMemEvalArray(path)
	if err != nil {
		return PerQuestionReport{}, err
	}
	report, err := RunPerQuestionRecords(ctx, records, opts)
	report.DatasetPath = path
	return report, err
}

// RunPerQuestionRecords runs the per-question protocol over in-memory records.
// A non-nil error is returned alongside a complete report when any question
// failed; failed questions are scored as misses.
func RunPerQuestionRecords(ctx context.Context, records []LongMemEvalArrayRecord, opts RunOptions) (PerQuestionReport, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.K <= 0 {
		opts.K = 5
	}
	seed := opts.Seed
	if seed == 0 {
		seed = DefaultSampleSeed
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(os.Getenv("OHARA_RETRIEVAL_MODE")))
	}
	if mode == "" {
		mode = "fts5"
	}
	if mode != "fts5" && mode != "hybrid" {
		return PerQuestionReport{}, fmt.Errorf("unsupported retrieval mode %q (want fts5 or hybrid)", mode)
	}
	depth := maxInt(opts.K, perQuestionMinDepth)
	workers := resolveWorkerCount(opts.Workers)

	selected := SelectQuestions(records, opts.Sample, seed, opts.QuestionsLimit)
	report := PerQuestionReport{
		Protocol:          ProtocolPerQuestion,
		RetrievalMode:     mode,
		Embedder:          "none",
		K:                 opts.K,
		Depth:             depth,
		Sample:            opts.Sample,
		Seed:              seed,
		QuestionsLimit:    opts.QuestionsLimit,
		Workers:           workers,
		HookEnabled:       opts.PreRetrieval != nil,
		DatasetQuestions:  len(records),
		SelectedQuestions: len(selected),
		SelectedByType:    map[string]int{},
		ByQuestionType:    map[string]SessionMetrics{},
		Cases:             make([]PerQuestionCase, len(selected)),
	}
	if mode == "hybrid" {
		report.Embedder = perQuestionEmbedder()
	}
	for _, rec := range selected {
		report.SelectedByType[rec.QuestionType]++
	}

	fmt.Fprintf(os.Stderr, "[ohara-bench] per-question protocol: %d of %d questions, mode=%s, workers=%d\n",
		len(selected), len(records), mode, workers)

	var completed atomic.Int64
	progressEvery := int64(maxInt(1, len(selected)/20))
	workCh := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for qi := range workCh {
				report.Cases[qi] = evaluatePerQuestion(ctx, selected[qi], mode, depth, opts.PreRetrieval)
				done := completed.Add(1)
				if done%progressEvery == 0 || done == int64(len(selected)) {
					fmt.Fprintf(os.Stderr, "[ohara-bench] per-question: %d/%d | elapsed %v\n",
						done, len(selected), time.Since(start).Round(time.Millisecond))
				}
			}
		}()
	}
	for qi := range selected {
		workCh <- qi
	}
	close(workCh)
	wg.Wait()

	overall := &sessionAgg{}
	byType := map[string]*sessionAgg{}
	var seedMs, hookMs, queryMs []float64
	var failures []string
	for _, c := range report.Cases {
		typeAgg := byType[c.QuestionType]
		if typeAgg == nil {
			typeAgg = &sessionAgg{}
			byType[c.QuestionType] = typeAgg
		}
		seedMs = append(seedMs, c.SeedMs)
		hookMs = append(hookMs, c.HookMs)
		queryMs = append(queryMs, c.QueryMs)
		if c.Error != "" {
			failures = append(failures, c.QuestionID+": "+c.Error)
			overall.errored++
			typeAgg.errored++
		}
		if c.Abstention {
			overall.abstention++
			typeAgg.abstention++
			continue
		}
		// Errored questions stay in the denominator as misses.
		sc := scoreSessions(c.RetrievedSessionIDs, c.AnswerSessionIDs)
		overall.add(sc)
		typeAgg.add(sc)
	}
	report.Overall = overall.metrics()
	for t, agg := range byType {
		report.ByQuestionType[t] = agg.metrics()
	}
	report.ScoredQuestions = overall.count
	report.AbstentionQuestions = overall.abstention
	report.ErroredQuestions = overall.errored
	report.Timing = PerQuestionTiming{
		SeedTotalMs:  sumFloat(seedMs),
		HookTotalMs:  sumFloat(hookMs),
		QueryTotalMs: sumFloat(queryMs),
		Seed:         latencyOf(seedMs),
		Hook:         latencyOf(hookMs),
		Query:        latencyOf(queryMs),
	}
	report.RuntimeMs = float64(time.Since(start)) / float64(time.Millisecond)
	fmt.Fprintf(os.Stderr, "[ohara-bench] per-question complete in %v | scored=%d abstention=%d errored=%d\n",
		time.Since(start).Round(time.Millisecond), report.ScoredQuestions, report.AbstentionQuestions, report.ErroredQuestions)

	if len(failures) > 0 {
		shown := failures
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return report, fmt.Errorf("%d questions failed: %s", len(failures), strings.Join(shown, "; "))
	}
	return report, nil
}

// evaluatePerQuestion seeds an isolated store with one question's haystack,
// runs the pre-retrieval hook, and retrieves sessions for the question.
func evaluatePerQuestion(ctx context.Context, rec LongMemEvalArrayRecord, mode string, depth int, hook PreRetrievalHook) PerQuestionCase {
	c := PerQuestionCase{
		QuestionID:       rec.QuestionID,
		QuestionType:     rec.QuestionType,
		Question:         rec.Question,
		Abstention:       IsAbstention(rec.QuestionID),
		HaystackSessions: len(rec.HaystackSessionIDs),
		AnswerSessionIDs: dedupeStrings(rec.AnswerSessionIDs),
	}
	if err := ctx.Err(); err != nil {
		c.Error = err.Error()
		return c
	}
	if len(rec.HaystackSessionIDs) != len(rec.HaystackSessions) {
		c.Error = fmt.Sprintf("haystack_session_ids length %d != haystack_sessions length %d",
			len(rec.HaystackSessionIDs), len(rec.HaystackSessions))
		return c
	}

	seedStart := time.Now()
	s, cleanup, ids, err := seedQuestionStore(rec, mode)
	c.SeedMs = msSince(seedStart)
	if err != nil {
		c.Error = "seed: " + err.Error()
		return c
	}
	defer cleanup()
	c.SeededMemories = len(ids)

	if hook != nil {
		hookStart := time.Now()
		err := hook(context.WithValue(ctx, questionContextKey{}, rec.QuestionID), s, ids)
		c.HookMs = msSince(hookStart)
		if err != nil {
			c.Error = "pre-retrieval hook: " + err.Error()
			return c
		}
	}

	queryStart := time.Now()
	items, err := s.SearchMemories(rec.Question, perQuestionProjectID, "", "", "", store.MemoryStatusActive, depth, "")
	c.QueryMs = msSince(queryStart)
	if err != nil {
		c.Error = "search: " + err.Error()
		return c
	}
	c.RetrievedSessionIDs, err = rankSessions(s, items, depth)
	if err != nil {
		c.Error = "source session: " + err.Error()
		return c
	}
	if !c.Abstention {
		sc := scoreSessions(c.RetrievedSessionIDs, c.AnswerSessionIDs)
		c.FirstRelevantRank = sc.firstRank
		c.ReciprocalRank = sc.rr
		c.NDCGAt10 = sc.ndcg10
	}
	return c
}

// haystackSeedParams builds one memory per unique haystack session. Repeated
// session IDs within a question (identical distractor sessions in the
// official data) are seeded once; empty sessions are skipped.
func haystackSeedParams(rec LongMemEvalArrayRecord) []store.BulkSeedMemoryParams {
	params := make([]store.BulkSeedMemoryParams, 0, len(rec.HaystackSessionIDs))
	seen := map[string]bool{}
	for i, sid := range rec.HaystackSessionIDs {
		if sid == "" || seen[sid] || i >= len(rec.HaystackSessions) {
			continue
		}
		body := buildConversationBody(rec.HaystackSessions[i])
		if strings.TrimSpace(body) == "" {
			continue
		}
		seen[sid] = true
		params = append(params, store.BulkSeedMemoryParams{
			ProjectID: perQuestionProjectID,
			Kind:      "discovery",
			Title:     firstLine(body, 80),
			Body:      body,
			Domain:    rec.QuestionType,
			SessionID: sid,
		})
	}
	return params
}

// perQuestionEmbedder names the embedder a hybrid per-question run uses: the
// OHARA_BENCH_EMBEDDING_* override's backend/model when configured, otherwise
// the deterministic hash embedder.
func perQuestionEmbedder() string {
	if _, ok := embedenv.FromEnv(); ok {
		return embedenv.HybridEmbedderLabel()
	}
	return embedenv.DeterministicBackend + " (hash embedder, not semantic)"
}

func seedQuestionStore(rec LongMemEvalArrayRecord, mode string) (*store.Store, func(), []int64, error) {
	tmp, err := os.MkdirTemp("", "ohara-bench-lme-pq-")
	if err != nil {
		return nil, nil, nil, err
	}
	cfg := store.FallbackConfig(tmp)
	cfg.NoJobWorker = true
	cfg.MaxOpenConns = 1
	cfg.SQLiteCacheSizeKB = 16 * 1024
	cfg.SQLiteTempStoreMemory = true
	cfg.RetrievalMode = "fts5"
	if mode == "hybrid" {
		embedenv.ConfigureHybrid(&cfg)
	}
	s, err := store.New(cfg)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, nil, nil, err
	}
	cleanup := func() {
		_ = s.Close()
		_ = os.RemoveAll(tmp)
	}
	params := haystackSeedParams(rec)
	if len(params) == 0 {
		cleanup()
		return nil, nil, nil, errors.New("no non-empty haystack sessions")
	}
	ids, err := s.BulkSeedMemories(params)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("bulk seed: %w", err)
	}
	if mode == "hybrid" {
		count, err := s.IndexEmbeddings(ids)
		if err != nil || count != len(ids) {
			cleanup()
			return nil, nil, nil, fmt.Errorf("index embeddings: indexed %d of %d: %v", count, len(ids), err)
		}
	}
	return s, cleanup, ids, nil
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func msSince(t time.Time) float64 {
	return float64(time.Since(t)) / float64(time.Millisecond)
}

func sumFloat(xs []float64) float64 {
	total := 0.0
	for _, x := range xs {
		total += x
	}
	return total
}

func latencyOf(xs []float64) LatencyMetrics {
	if len(xs) == 0 {
		return LatencyMetrics{}
	}
	sorted := append([]float64(nil), xs...)
	sort.Float64s(sorted)
	return LatencyMetrics{
		P50Ms:  percentileSorted(sorted, 0.50),
		P95Ms:  percentileSorted(sorted, 0.95),
		MaxMs:  sorted[len(sorted)-1],
		MeanMs: sumFloat(sorted) / float64(len(sorted)),
	}
}

// SortedSessionMetricKeys returns question types in alphabetical order.
func SortedSessionMetricKeys(input map[string]SessionMetrics) []string {
	keys := make([]string, 0, len(input))
	for k := range input {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
