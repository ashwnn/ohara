package dreambench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/bench/dreamreplay"
	"github.com/ashwnn/ohara/bench/embedenv"
	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

func TestDreamCaptureAndReplayAgree(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := `{"questions":["which queue handles events","how are events sent","what is the queue","where do events go"],"keywords":["messages"]}`
		if err := json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	fixture := tinyFixture(t)
	snapshot := t.TempDir() + "/snapshot.json"
	captured, err := Run(context.Background(), RunOptions{FixturePath: fixture, DataDir: t.TempDir(),
		DreamCapture: snapshot, DreamOptions: dream.Options{BaseURL: server.URL, Ops: []string{"cues"}, Concurrency: 2}})
	if err != nil || captured.Dream == nil || captured.Dream.Report.CuesWritten != 3 {
		t.Fatalf("capture dream=%+v err=%v", captured.Dream, err)
	}
	replayed, err := Run(context.Background(), RunOptions{FixturePath: fixture, DataDir: t.TempDir(), DreamReplay: snapshot})
	if err != nil || replayed.Dream == nil || replayed.Dream.Apply.CuesWritten != 3 {
		t.Fatalf("replay dream=%+v err=%v", replayed.Dream, err)
	}
	if !reflect.DeepEqual(captured.Aggregates, replayed.Aggregates) {
		t.Fatalf("capture=%+v replay=%+v", captured.Aggregates, replayed.Aggregates)
	}
}

func TestDreamReplayMapsFactToSource(t *testing.T) {
	path := t.TempDir() + "/snapshot.json"
	if err := dreamreplay.WriteFile(path, &dreamreplay.Snapshot{
		Facts: []dreamreplay.FactEntry{{SourceKey: "a", Text: "which queue for events", Keys: "events queue"}},
	}); err != nil {
		t.Fatal(err)
	}
	report, err := Run(context.Background(), RunOptions{FixturePath: tinyFixture(t), DataDir: t.TempDir(), DreamReplay: path})
	if err != nil || report.Dream == nil || report.Dream.CreatedFacts != 1 || len(report.Dream.Apply.FactIDs) != 1 {
		t.Fatalf("report=%+v err=%v", report.Dream, err)
	}
	row := report.Queries[0]
	if !slices.Contains(row.RankedIDs, report.Dream.Apply.FactIDs[0]) ||
		!slices.Contains(row.Ranked, "a") || slices.Contains(row.Ranked, UnknownKey) {
		t.Fatalf("derived fact was not scored as source: %+v", row)
	}
}

func TestRunDevSmokeFTS5(t *testing.T) {
	f := loadRepoFixture(t)
	dev, err := f.SelectQueries(SplitDev)
	if err != nil {
		t.Fatal(err)
	}
	report, err := Run(context.Background(), RunOptions{FixturePath: "fixture.json", Mode: "fts5", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if report.Split != SplitDev || report.ResolvedMode != "fts5" {
		t.Errorf("split=%s resolved=%s", report.Split, report.ResolvedMode)
	}
	if report.SeededMemories != len(f.Memories) || report.NoiseMemories != f.Noise.Count {
		t.Errorf("seeded=%d noise=%d", report.SeededMemories, report.NoiseMemories)
	}
	if report.HookRan || report.HookMemories != 0 {
		t.Error("hook reported without a hook")
	}
	if len(report.Queries) != len(dev) {
		t.Fatalf("got %d rows, want %d", len(report.Queries), len(dev))
	}
	for i, row := range report.Queries {
		if row.ID != dev[i].ID || row.Split != SplitDev {
			t.Errorf("row %d = %s/%s, want %s/dev", i, row.ID, row.Split, dev[i].ID)
		}
		if len(row.Ranked) > searchLimit || len(row.Ranked) != len(row.RankedIDs) {
			t.Errorf("%s: ranked=%d ids=%d", row.ID, len(row.Ranked), len(row.RankedIDs))
		}
		if row.Track == TrackAbstention && row.EmptyPack == nil {
			t.Errorf("%s: abstention row not scored", row.ID)
		}
		if row.Track != TrackAbstention && (row.RecallAt5 == nil || row.MRR == nil || row.PackRecall == nil) {
			t.Errorf("%s: positive row not scored", row.ID)
		}
		if strings.Contains(strings.Join(row.Ranked, ","), UnknownKey) {
			t.Errorf("%s: unmapped result without a hook: %v", row.ID, row.Ranked)
		}
	}
	if len(report.Aggregates) == 0 {
		t.Error("no aggregates")
	}
	var buf bytes.Buffer
	if err := WriteTable(&buf, report); err != nil || !strings.Contains(buf.String(), "positive") {
		t.Errorf("table: %v\n%s", err, buf.String())
	}
}

// The hook must run exactly once, after seeding and before any query, and
// the memories it creates must be indexed and mapped through sourceID.
func TestRunPreRetrievalHook(t *testing.T) {
	var calls int
	var sourceKeyID, derivedID int64
	hook := func(ctx context.Context, s *store.Store) error {
		calls++
		var seeded int
		if err := s.QueryRow(`SELECT COUNT(*) FROM memory_items`).Scan(&seeded); err != nil {
			return err
		}
		if seeded == 0 {
			return errors.New("hook ran before seeding")
		}
		if err := s.QueryRow(`SELECT id FROM memory_items WHERE title = 'Rotating the carrier API keys'`).Scan(&sourceKeyID); err != nil {
			return err
		}
		id, err := s.AddMemory(store.AddMemoryParams{
			ProjectID: "harbor", Kind: store.MemoryKindProcedure, Classification: "foundational",
			Title: "Replace a shipping provider credential",
			Body:  "Steps to replace a shipping provider credential: create the new carrier key, store it in Vault, deploy, revoke the old key after a day.",
		})
		derivedID = id
		return err
	}
	withDerived := func(t *testing.T) {
		prev := sourceIDFunc
		sourceIDFunc = func(item store.MemoryItem) int64 {
			if item.ID == derivedID {
				return sourceKeyID
			}
			return prev(item)
		}
		t.Cleanup(func() { sourceIDFunc = prev })
	}
	withDerived(t)

	report, err := Run(context.Background(), RunOptions{FixturePath: "fixture.json", Mode: "hybrid", DataDir: t.TempDir(), PreRetrieval: hook})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !report.HookRan {
		t.Fatalf("hook calls=%d ran=%t, want exactly one", calls, report.HookRan)
	}
	if report.HookMemories != 1 || report.HookIndexed != 1 {
		t.Errorf("hook memories=%d indexed=%d, want 1/1", report.HookMemories, report.HookIndexed)
	}
	var row *QueryResult
	for i := range report.Queries {
		if report.Queries[i].ID == "q15d" {
			row = &report.Queries[i]
		}
	}
	if row == nil {
		t.Fatal("q15d missing from dev results")
	}
	if !slices.Contains(row.RankedIDs, derivedID) {
		t.Fatalf("hook memory %d not retrieved, so it was not visible before queries: %v", derivedID, row.RankedIDs)
	}
	if !slices.Contains(row.Ranked, "m15") || slices.Contains(row.Ranked, UnknownKey) {
		t.Errorf("derived memory not mapped to its source key: %v", row.Ranked)
	}
}

func TestRunHookErrorStopsRun(t *testing.T) {
	boom := errors.New("boom")
	_, err := Run(context.Background(), RunOptions{FixturePath: tinyFixture(t), DataDir: t.TempDir(),
		PreRetrieval: func(context.Context, *store.Store) error { return boom }})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want hook error", err)
	}
}

func tinyFixture(t *testing.T) string {
	t.Helper()
	path := t.TempDir() + "/tiny.json"
	err := writeFile(path, `{"project":"harbor",
		"memories":[{"key":"a","kind":"decision","title":"Queue","body":"Use NATS for events.","updated_days_ago":3}],
		"noise":{"count":2,"subjects":["retro"],"templates":["Retro {n} about {subject}."]},
		"queries":[{"id":"q","split":"dev","track":"paraphrase","query":"which queue for events","gold":["a"]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunTinyFixtureBackdatesAndMaps(t *testing.T) {
	var ages []string
	hook := func(ctx context.Context, s *store.Store) error {
		rows, err := s.Query(`SELECT title, updated_at, created_at, written_by, utility_weight FROM memory_items ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var title, updated, created, writtenBy string
			var weight float64
			if err := rows.Scan(&title, &updated, &created, &writtenBy, &weight); err != nil {
				return err
			}
			if updated != created {
				return errors.New("created_at not backdated with updated_at for " + title)
			}
			if writtenBy != "agent" || weight != 0 {
				return errors.New("noise provenance not aligned for " + title)
			}
			ages = append(ages, title+"@"+updated[:10])
		}
		return rows.Err()
	}
	report, err := Run(context.Background(), RunOptions{FixturePath: tinyFixture(t), DataDir: t.TempDir(), PreRetrieval: hook})
	if err != nil {
		t.Fatal(err)
	}
	if len(ages) != 3 || !strings.HasPrefix(ages[1], "Retro note 1@") || !strings.HasPrefix(ages[2], "Retro note 2@") {
		t.Fatalf("seeded rows = %v", ages)
	}
	date := func(i int) string { return ages[i][len(ages[i])-10:] }
	// a is 3 days old, noise note 2 is 1 day old, noise note 1 is 0 days old.
	if !(date(0) < date(2) && date(2) < date(1)) {
		t.Errorf("backdates out of order: %v", ages)
	}
	if len(report.Queries) != 1 || report.Queries[0].Ranked[0] != "a" {
		t.Errorf("tiny query rows = %+v", report.Queries)
	}
}

func TestRunRejectsBadOptions(t *testing.T) {
	cases := []RunOptions{
		{FixturePath: "fixture.json", Mode: "vector"},
		{FixturePath: "fixture.json", Split: "train"},
		{FixturePath: "missing.json"},
	}
	for _, opts := range cases {
		opts.DataDir = t.TempDir()
		if _, err := Run(context.Background(), opts); err == nil {
			t.Errorf("Run(%+v) succeeded, want error", opts)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, RunOptions{FixturePath: "fixture.json", DataDir: t.TempDir()}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled run err = %v", err)
	}
}

func TestStoreConfig(t *testing.T) {
	cfg, info := storeConfig(t.TempDir(), "fts5")
	if cfg.RetrievalMode != "fts5" || !cfg.NoJobWorker || info.Backend != "" {
		t.Errorf("fts5 config = %+v info=%+v", cfg, info)
	}
	cfg, info = storeConfig(t.TempDir(), "hybrid")
	if cfg.EmbeddingBackend != embedenv.DeterministicBackend || cfg.EmbeddingDim != embedenv.DeterministicDim ||
		info.Label != embedenv.HybridEmbedderLabel() || len(info.SkippedOverrides) != 0 {
		t.Errorf("hybrid default config = %+v info=%+v", cfg, info)
	}

	t.Setenv("OHARA_BENCH_EMBEDDING_BACKEND", "ollama")
	t.Setenv("OHARA_BENCH_EMBEDDING_MODEL", "nomic-embed-text")
	t.Setenv("OHARA_BENCH_EMBEDDING_DIM", "768")
	t.Setenv("OHARA_BENCH_EMBEDDING_URL", "http://127.0.0.1:1")
	t.Setenv("OHARA_BENCH_EMBEDDING_QUERY_PREFIX", "search_query: ")
	cfg, info = storeConfig(t.TempDir(), "hybrid")
	if cfg.EmbeddingBackend != "ollama" || cfg.EmbeddingModel != "nomic-embed-text" || cfg.EmbeddingDim != 768 {
		t.Errorf("overrides not applied: %+v", cfg)
	}
	if cfg.EmbeddingURL != "http://127.0.0.1:1" || cfg.EmbeddingQueryPrefix != "search_query: " ||
		info.Label != "ollama/nomic-embed-text" {
		t.Errorf("endpoint, query prefix, or label not applied: cfg=%+v info=%+v", cfg, info)
	}

	t.Setenv("OHARA_BENCH_EMBEDDING_DIM", "not-a-number")
	if cfg, _ = storeConfig(t.TempDir(), "hybrid"); cfg.EmbeddingDim != embedenv.DeterministicDim {
		t.Errorf("invalid dim override applied: %d", cfg.EmbeddingDim)
	}
}
