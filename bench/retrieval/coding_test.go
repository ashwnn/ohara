package retrieval

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/bench/embedenv"
	"github.com/ashwnn/ohara/internal/store"
	"github.com/ashwnn/ohara/internal/token"
)

type codingQuery struct {
	task, session string
	gold          []int64
}

type codingScenario struct {
	name    string
	queries []codingQuery
}

type codingFixture struct {
	db        *store.Store
	forbidden []int64
	episodes  map[int64]string
	bodies    map[int64]string
	scenarios []codingScenario
}

func TestCodingContext(t *testing.T) {
	t.Logf("cl100k_base=%t", token.TokenizerAvailable())
	for _, mode := range []string{"fts5", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			f := seedCoding(t, mode)
			for _, scenario := range f.scenarios {
				t.Run(scenario.name, func(t *testing.T) { f.evaluate(t, scenario) })
			}
		})
	}
}

func (f codingFixture) search(t *testing.T, query string, limit int) []store.MemoryItem {
	t.Helper()
	items, err := f.db.SearchMemories(query, "ledger", "", "", "", "", limit, "")
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func seedCoding(t *testing.T, mode string) codingFixture {
	cfg := store.Config{NoJobWorker: true, DataDir: t.TempDir(), RetrievalMode: mode, EmbeddingBackend: "deterministic-test", EmbeddingDim: 128}
	if mode == "hybrid" && embedenv.Apply(&cfg) {
		t.Logf("embedding override backend=%s model=%s", cfg.EmbeddingBackend, cfg.EmbeddingModel)
	}
	db, err := store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	var ids, retired []int64
	bodies := map[int64]string{}
	add := func(p store.AddMemoryParams) int64 {
		t.Helper()
		if p.ProjectID == "" {
			p.ProjectID = "ledger"
		}
		if p.Kind == "" {
			p.Kind = store.MemoryKindDecision
		}
		id, err := db.AddMemory(p)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		bodies[id] = p.Body
		return id
	}
	decision := func(title, body string) int64 {
		return add(store.AddMemoryParams{Title: title, Body: body, SessionID: "design", Classification: "foundational"})
	}
	boundary := decision("Storage adapter boundary", "Keep SQL inside the repository package so handlers depend only on the account interface.")
	events := decision("Invoice event ordering", "Publish invoice events from the transactional outbox only after the database commit succeeds.")
	other := add(store.AddMemoryParams{ProjectID: "sandbox", Title: "Storage adapter boundary", Body: "Allow direct queries in demo handlers."})
	old := decision("Billing cache backend", "Use a process local map for billing cache entries until deployment scales out.")
	current := decision("Billing cache backend", "Use Redis for billing cache entries because workers run on several hosts.")
	if _, err := db.UpdateMemory(old, store.UpdateMemoryParams{SupersededBy: &current}); err != nil {
		t.Fatal(err)
	}
	retired = append(retired, old)
	legacy := decision("Invoice export format", "Generate a separate CSV file for each customer invoice using legacy headers.")
	format := decision("Invoice export format", "Generate newline delimited JSON so the accounting importer can stream each invoice.")
	if err := db.InvalidateMemory(legacy, "format changed"); err != nil {
		t.Fatal(err)
	}
	retired = append(retired, legacy)
	episode := func(session, body string) int64 {
		return add(store.AddMemoryParams{Kind: store.MemoryKindDiscovery, Classification: "observational", SessionID: session, Title: "Reconciliation trace", Body: body})
	}
	a := episode("alpha", "Reproduce the missing balance by replaying the opening transaction in the local debugger.")
	b := episode("beta", "Investigate rounding by comparing decimal precision before and after the currency conversion.")
	expired := add(store.AddMemoryParams{Title: "Migration lock timeout", Body: "Disable the migration lock timeout during the maintenance window.", ExpiresAt: "2001-01-01T00:00:00Z"})
	lock := decision("Migration lock timeout", "Abort the schema migration after a short wait and retry during the next maintenance window.")
	archived := decision("Receipt queue retention", "Retain all messages forever while debugging the original receipt consumer.")
	status := store.MemoryStatusArchived
	if _, err := db.UpdateMemory(archived, store.UpdateMemoryParams{Status: &status}); err != nil {
		t.Fatal(err)
	}
	retired = append(retired, expired, archived)
	queue := decision("Receipt queue retention", "Drop messages after delivery confirmation and move persistent failures to the quarantine queue.")
	retry := add(store.AddMemoryParams{Kind: store.MemoryKindBugfix, Title: "Webhook retry jitter", Body: "Randomize the delay after a delivery failure to prevent synchronized bursts across workers."})
	key := add(store.AddMemoryParams{Kind: store.MemoryKindPattern, Title: "Webhook retry deduplication", Body: "Reuse the original delivery identifier across attempts so consumers can ignore duplicate events."})
	signature := decision("Webhook signature verification", "Check the signature over the raw request body before parsing a callback.")
	decision("Billing dashboard colors", "Use a neutral palette for the billing overview and reserve amber for pending payments.")
	decision("Storage metrics", "Record the number of open connections on every pool checkout.")
	var noise []store.BulkSeedMemoryParams
	for i := 0; i < 150; i++ {
		noise = append(noise, store.BulkSeedMemoryParams{
			ProjectID: "ledger", Kind: store.MemoryKindPattern, SessionID: fmt.Sprintf("build-%d", i),
			Title: fmt.Sprintf("Build %d lint report", i), Body: "Run the formatter before regenerating the frontend bundle.",
		})
	}
	later, err := db.BulkSeedMemories(noise)
	if err != nil {
		t.Fatal(err)
	}
	ids = append(ids, later...)
	if db.ResolvedRetrievalMode() != mode {
		t.Fatal("unexpected retrieval mode")
	}
	if mode == "hybrid" {
		n, err := db.IndexEmbeddings(ids)
		if err != nil || n != len(ids) {
			t.Fatalf("indexed %d/%d: %v", n, len(ids), err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := codingFixture{db: db, bodies: bodies, forbidden: append(retired, other), episodes: map[int64]string{a: "alpha", b: "beta"}}
	witness := topIDs(f.search(t, "webhook jitter", len(ids)), len(ids))
	if !slices.Contains(witness, retry) || slices.Contains(witness, key) != (mode == "hybrid") {
		t.Fatalf("unexpected vector probe: %v", witness)
	}
	t.Logf("corpus=%d vector-only witness=%t", len(ids), slices.Contains(witness, key))
	f.scenarios = []codingScenario{
		{"architecture", []codingQuery{
			{"where is the storage adapter boundary", "", []int64{boundary}},
			{"invoice event ordering", "", []int64{events}},
			{"should handlers depend on SQL or the repository package", "", []int64{boundary}},
			{"when does the outbox publish after commit", "", []int64{events}},
			{"which component owns persistence", "", []int64{boundary}},
		}},
		{"supersession", []codingQuery{
			{"billing cache backend", "", []int64{current}},
			{"invoice export format", "", []int64{format}},
			{"how do workers share billing cache entries", "", []int64{current}},
			{"stream JSON to accounting importer", "", []int64{format}},
		}},
		{"session", []codingQuery{
			{"reconciliation trace", "alpha", []int64{a}},
			{"reconciliation trace", "beta", []int64{b}},
			{"replay opening transaction debugger", "alpha", []int64{a}},
			{"compare decimal precision during conversion", "beta", []int64{b}},
		}},
		{"stale", []codingQuery{
			{"migration lock timeout", "", []int64{lock}},
			{"receipt queue retention", "", []int64{queue}},
			{"retry schema migration next maintenance window", "", []int64{lock}},
			{"quarantine persistent delivery failures", "", []int64{queue}},
		}},
		{"task", []codingQuery{
			{"implement webhook retries", "", []int64{retry, key}},
			{"fix webhook retry jitter", "", []int64{retry}},
			{"reuse delivery identifier across attempts", "", []int64{key}},
			{"prevent synchronized bursts across workers", "", []int64{retry}},
		}},
		{"multi-aspect", []codingQuery{
			{"randomize webhook retry delay and check callback signature", "", []int64{retry, signature}},
			{"drop delivered receipt messages and abort slow schema migration", "", []int64{queue, lock}},
			{"keep SQL in the repository package and publish invoice events after commit", "", []int64{boundary, events}},
		}},
		{"abstention", []codingQuery{
			{"resize avatar thumbnails", "", nil},
			{"rotate billing certificates", "", nil},
			{"reconciliation trace", "", nil},
			{"reconciliation trace", "gamma", nil},
			{"tune invoice typography", "", nil},
		}},
	}
	return f
}

func (f codingFixture) evaluate(t *testing.T, scenario codingScenario) {
	var sum codingMetrics
	var nonemptySearch, nonemptyPack int
	for _, q := range scenario.queries {
		query := q.task
		if q.session != "" {
			query += " session:" + q.session
		}
		results := f.search(t, query, 3)
		p := store.PackParams{ProjectID: "ledger", Task: q.task, SessionID: q.session, BudgetTokens: 180, Explain: true}
		pack, err := f.db.BuildPack(p)
		if err != nil {
			t.Fatal(err)
		}
		_, prime, err := f.db.BuildPrime(p, "md", false)
		if err != nil {
			t.Fatal(err)
		}
		if pack.TokenCount != token.Count(pack.Pack) || pack.TokenCount > p.BudgetTokens {
			t.Errorf("%q: invalid pack cost %d", query, pack.TokenCount)
		}
		for name, items := range map[string][]store.MemoryItem{"search": results, "pack": pack.MemoryItems, "prime": prime.MemoryItems} {
			for _, item := range items {
				episodeSession, episode := f.episodes[item.ID]
				checkSession := name != "search" || q.session != ""
				if slices.Contains(f.forbidden, item.ID) || (checkSession && episode && episodeSession != q.session) {
					t.Errorf("%q: forbidden %s item %d", query, name, item.ID)
				}
			}
		}
		for id, body := range f.bodies {
			session, episode := f.episodes[id]
			if slices.Contains(f.forbidden, id) || (episode && session != q.session) {
				if strings.Contains(pack.Pack, body) || strings.Contains(prime.Pack, body) {
					t.Errorf("%q: rendered forbidden body %d", query, id)
				}
			}
		}
		for _, row := range pack.Explain {
			if slices.Contains(f.forbidden, row.MemoryID) {
				t.Errorf("%q: forbidden explanation %d", query, row.MemoryID)
			}
			if session, ok := f.episodes[row.MemoryID]; ok && session != q.session {
				t.Errorf("%q: out-of-session title in explain: %s", query, row.Title)
			}
		}
		t.Logf("%q search=%v pack=%v tokens=%d", query, topIDs(results, 3), topIDs(pack.MemoryItems, 0), pack.TokenCount)
		if scenario.name == "abstention" {
			if len(results) > 0 {
				nonemptySearch++
			}
			if len(pack.MemoryItems) > 0 {
				nonemptyPack++
			}
			if len(pack.MemoryItems) != 0 || pack.Pack != "" || pack.TokenCount != 0 || len(prime.MemoryItems) != 0 || prime.Pack != "" || prime.TokenCount != 0 {
				t.Errorf("%q: expected empty context", query)
			}
			continue
		}
		if len(q.gold) == 0 {
			t.Fatal("missing labels")
		}
		if !slices.Equal(topIDs(prime.MemoryItems, 0), topIDs(pack.MemoryItems, 0)) {
			t.Errorf("%q: prime and pack selected different memories", query)
		}
		for _, item := range pack.MemoryItems {
			if !strings.Contains(pack.Pack, item.Title) || !strings.Contains(pack.Pack, item.Body) {
				t.Errorf("%q: item %d missing from rendered context", query, item.ID)
			}
		}
		m := measureCoding(q.gold, results, pack)
		for i, v := range m {
			sum[i] += v
		}
	}
	if scenario.name == "abstention" {
		t.Logf("empty gold: ratios n/a, nonempty search=%d/%d pack=%d/%d", nonemptySearch, len(scenario.queries), nonemptyPack, len(scenario.queries))
		return
	}
	for i := range sum {
		sum[i] /= float64(len(scenario.queries))
	}
	t.Logf("n=%d R@3 MRR@3 pack-recall precision efficiency = %s", len(scenario.queries), sum)
	for i, minScore := range (codingMetrics{0.80, 0.75, 0.80, 0.80, 0.50}) {
		if !(sum[i] >= minScore && sum[i] <= 1) {
			names := []string{"Recall@3", "MRR@3", "pack recall", "pack precision", "efficiency"}
			t.Errorf("%s = %g, require [%g,1]", names[i], sum[i], minScore)
		}
	}
}

type codingMetrics [5]float64

func (m codingMetrics) String() string {
	parts := make([]string, len(m))
	for i, v := range m {
		parts[i] = fmt.Sprintf("%.3f", math.Floor(v*1000)/1000)
	}
	return strings.Join(parts, " ")
}

func measureCoding(gold []int64, results []store.MemoryItem, pack *store.PackResult) codingMetrics {
	var m codingMetrics
	seen := map[int64]bool{}
	for i, item := range results[:min(3, len(results))] {
		if slices.Contains(gold, item.ID) && !seen[item.ID] {
			seen[item.ID] = true
			m[0] += 1 / float64(len(gold))
			if m[1] == 0 {
				m[1] = 1 / float64(i+1)
			}
		}
	}
	clear(seen)
	useful := 0
	for _, item := range pack.MemoryItems {
		if slices.Contains(gold, item.ID) && !seen[item.ID] {
			seen[item.ID] = true
			useful += token.Count(item.Title) + token.Count(item.Body)
		}
	}
	m[2] = float64(len(seen)) / float64(len(gold))
	if len(pack.MemoryItems) > 0 {
		m[3] = float64(len(seen)) / float64(len(pack.MemoryItems))
	}
	if pack.TokenCount > 0 {
		m[4] = float64(useful) / float64(pack.TokenCount)
	}
	return m
}

func TestCodingMetrics(t *testing.T) {
	items := []store.MemoryItem{{ID: 9}, {ID: 2, Title: "Cache", Body: "Use Redis"}, {ID: 2}, {ID: 1}}
	gold := []int64{1, 2}
	pack := &store.PackResult{MemoryItems: items[:3], TokenCount: 20}
	want := codingMetrics{0.5, 0.5, 0.5, 1.0 / 3, float64(token.Count("Cache")+token.Count("Use Redis")) / 20}
	if got := measureCoding(gold, items, pack); got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := measureCoding(gold, nil, &store.PackResult{}); got != (codingMetrics{}) {
		t.Fatalf("empty = %v", got)
	}
}

func TestRetrievalHybridReadyAtSeed(t *testing.T) {
	fixture := Fixture{Memories: []MemoryFixture{
		{Key: "boundary", Project: "ledger", Kind: store.MemoryKindDecision, Title: "Storage boundary", Body: "Keep SQL in the repository."},
	}}
	db, ids, err := seededStore(fixture, true, func(cfg store.Config) store.Config {
		cfg.DataDir = t.TempDir()
		cfg.RetrievalMode = "hybrid"
		cfg.EmbeddingBackend = "deterministic-test"
		return cfg
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM obs_embeddings WHERE obs_id=?", ids["boundary"]).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected indexed fixture before queries, got %d, err=%v", count, err)
	}
}
