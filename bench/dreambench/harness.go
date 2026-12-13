package dreambench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ashwnn/ohara/bench/dreamreplay"
	"github.com/ashwnn/ohara/bench/embedenv"
	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

const (
	searchLimit      = 10
	recallTopK       = 5
	packBudgetTokens = 400
)

// DefaultFixturePath is the fixture location relative to the repository root.
var DefaultFixturePath = filepath.Join("bench", "dreambench", "fixture.json")

// RunOptions configures one DreamBench run.
type RunOptions struct {
	FixturePath string
	Mode        string // fts5 (default) | hybrid
	Split       string // dev (default) | test | all
	// DataDir holds the temporary store; when empty a fresh temp dir is
	// created and removed after the run.
	DataDir string
	// PreRetrieval runs once after seeding and indexing and before any query.
	// Nil is a no-op.
	PreRetrieval func(ctx context.Context, s *store.Store) error
	DreamCapture string
	DreamReplay  string
	DreamOptions dream.Options
}

// Report is the full result of one run.
type Report struct {
	Fixture          string        `json:"fixture"`
	Project          string        `json:"project"`
	Mode             string        `json:"mode"`
	ResolvedMode     string        `json:"resolved_mode"`
	Split            string        `json:"split"`
	Embedding        EmbeddingInfo `json:"embedding"`
	SeededMemories   int           `json:"seeded_memories"`
	NoiseMemories    int           `json:"noise_memories"`
	ModifiedOnInsert []string      `json:"modified_on_insert,omitempty"`
	HookRan          bool          `json:"hook_ran"`
	HookMemories     int           `json:"hook_memories"`
	HookIndexed      int           `json:"hook_indexed"`
	SeedMs           float64       `json:"seed_ms"`
	HookMs           float64       `json:"hook_ms"`
	QueryMs          float64       `json:"query_ms"`
	Aggregates       []Aggregate   `json:"aggregates"`
	Queries          []QueryResult `json:"queries"`
	Dream            *DreamInfo    `json:"dream,omitempty"`
}

type DreamInfo struct {
	Source       string                 `json:"source"`
	SnapshotPath string                 `json:"snapshot_path"`
	Report       dream.Report           `json:"report"`
	Apply        dreamreplay.ApplyStats `json:"apply"`
	CreatedFacts int                    `json:"created_fact_count"`
	Indexed      int                    `json:"indexed_count"`
}

// EmbeddingInfo records the embedding configuration used in hybrid mode.
type EmbeddingInfo struct {
	Backend          string   `json:"backend,omitempty"`
	Model            string   `json:"model,omitempty"`
	Dim              int      `json:"dim,omitempty"`
	SkippedOverrides []string `json:"skipped_overrides,omitempty"`
	Label            string   `json:"label,omitempty"`
}

// QueryResult is the per-query detail row. Metrics that do not apply to the
// query's track are nil.
type QueryResult struct {
	ID            string   `json:"id"`
	Split         string   `json:"split"`
	Track         string   `json:"track"`
	Query         string   `json:"query"`
	Gold          []string `json:"gold"`
	Stale         []string `json:"stale,omitempty"`
	Ranked        []string `json:"ranked"`
	RankedIDs     []int64  `json:"ranked_ids"`
	Pack          []string `json:"pack"`
	PackIDs       []int64  `json:"pack_ids"`
	PackItems     int      `json:"pack_items"`
	PackTokens    int      `json:"pack_tokens"`
	RecallAt1     *float64 `json:"recall_at_1,omitempty"`
	RecallAt5     *float64 `json:"recall_at_5,omitempty"`
	MRR           *float64 `json:"mrr_at_10,omitempty"`
	PackRecall    *float64 `json:"pack_recall,omitempty"`
	PackPrecision *float64 `json:"pack_precision,omitempty"`
	CurrentFirst  *float64 `json:"current_first,omitempty"`
	StaleInPack   *float64 `json:"stale_in_pack,omitempty"`
	EmptyPack     *float64 `json:"empty_pack,omitempty"`
}

// Aggregate holds means over one (split, track) group. Track "positive"
// combines paraphrase, supersession and buried. Split "all" combines splits.
type Aggregate struct {
	Split          string   `json:"split"`
	Track          string   `json:"track"`
	Queries        int      `json:"queries"`
	RecallAt1      *float64 `json:"recall_at_1,omitempty"`
	RecallAt5      *float64 `json:"recall_at_5,omitempty"`
	MRR            *float64 `json:"mrr_at_10,omitempty"`
	PackRecall     *float64 `json:"pack_recall,omitempty"`
	PackPrecision  *float64 `json:"pack_precision,omitempty"`
	PrecisionCount int      `json:"pack_precision_count"`
	EmptyPacks     int      `json:"empty_packs"`
	CurrentFirst   *float64 `json:"current_first,omitempty"`
	StaleInPack    *float64 `json:"stale_in_pack,omitempty"`
	EmptyPack      *float64 `json:"empty_pack,omitempty"`
}

// Run seeds a fresh store from the fixture, runs the optional hook, then
// evaluates every query in the requested split.
func Run(ctx context.Context, opts RunOptions) (Report, error) {
	if opts.FixturePath == "" {
		opts.FixturePath = DefaultFixturePath
	}
	if opts.Mode == "" {
		opts.Mode = "fts5"
	}
	if opts.Mode != "fts5" && opts.Mode != "hybrid" {
		return Report{}, fmt.Errorf("invalid mode %q (want fts5 or hybrid)", opts.Mode)
	}
	if opts.DreamCapture != "" && opts.DreamReplay != "" {
		return Report{}, fmt.Errorf("dream capture and replay are mutually exclusive")
	}
	if opts.Split == "" {
		opts.Split = SplitDev
	}
	fixture, err := LoadFixture(opts.FixturePath)
	if err != nil {
		return Report{}, err
	}
	queries, err := fixture.SelectQueries(opts.Split)
	if err != nil {
		return Report{}, err
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}

	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir, err = os.MkdirTemp("", "ohara-dreambench-")
		if err != nil {
			return Report{}, err
		}
		defer os.RemoveAll(dataDir)
	}

	report := Report{Fixture: opts.FixturePath, Project: fixture.Project, Mode: opts.Mode, Split: opts.Split}
	cfg, info := storeConfig(dataDir, opts.Mode)
	if opts.Mode == "hybrid" {
		report.Embedding = info
	}

	seedStart := time.Now()
	s, err := store.New(cfg)
	if err != nil {
		return report, err
	}
	defer s.Close()
	report.ResolvedMode = s.ResolvedRetrievalMode()
	if report.ResolvedMode != opts.Mode {
		return report, fmt.Errorf("store resolved retrieval mode %q, want %q", report.ResolvedMode, opts.Mode)
	}
	mapper, err := seed(s, fixture, opts.Mode == "hybrid", &report)
	if err != nil {
		return report, err
	}
	report.SeedMs = msSince(seedStart)

	hookStart := time.Now()
	if opts.PreRetrieval != nil || opts.DreamCapture != "" || opts.DreamReplay != "" {
		if opts.PreRetrieval != nil {
			if err := opts.PreRetrieval(ctx, s); err != nil {
				return report, fmt.Errorf("pre-retrieval hook: %w", err)
			}
		}
		if opts.DreamCapture != "" {
			snap, err := dreamreplay.Capture(ctx, s, opts.DreamOptions, func(item store.MemoryItem) (string, bool) {
				key, ok := mapper.sourceKeys[item.ID]
				return key, ok
			})
			if err != nil {
				return report, fmt.Errorf("capture dream: %w", err)
			}
			if err := dreamreplay.WriteFile(opts.DreamCapture, snap); err != nil {
				return report, fmt.Errorf("write dream snapshot: %w", err)
			}
			report.Dream = &DreamInfo{Source: "capture", SnapshotPath: opts.DreamCapture, Report: snap.Report,
				CreatedFacts: snap.Report.FactsCreated}
		}
		if opts.DreamReplay != "" {
			snap, err := dreamreplay.ReadFile(opts.DreamReplay)
			if err != nil {
				return report, fmt.Errorf("read dream snapshot: %w", err)
			}
			stats, err := dreamreplay.Apply(s, snap, func(key string) (int64, bool) {
				id, ok := mapper.sourceIDs[key]
				return id, ok
			}, opts.DreamOptions.ApplySupersession)
			if err != nil {
				return report, fmt.Errorf("replay dream: %w", err)
			}
			report.Dream = &DreamInfo{Source: "replay", SnapshotPath: opts.DreamReplay, Report: snap.Report, Apply: stats,
				CreatedFacts: stats.FactsCreated}
		}
		report.HookRan = true
		created, err := mapper.newIDs(s)
		if err != nil {
			return report, err
		}
		report.HookMemories = len(created)
		if opts.Mode == "hybrid" && len(created) > 0 {
			n, err := s.IndexEmbeddings(created)
			if err != nil || n != len(created) {
				return report, fmt.Errorf("indexed %d of %d hook memories: %v", n, len(created), err)
			}
			report.HookIndexed = n
		}
		if report.Dream != nil {
			report.Dream.Indexed = report.HookIndexed
		}
	}
	report.HookMs = msSince(hookStart)

	queryStart := time.Now()
	for _, q := range queries {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		row, err := evaluate(s, fixture.Project, mapper, q)
		if err != nil {
			return report, fmt.Errorf("query %s: %w", q.ID, err)
		}
		report.Queries = append(report.Queries, row)
	}
	report.QueryMs = msSince(queryStart)
	report.Aggregates = Summarize(report.Queries)
	return report, nil
}

func storeConfig(dataDir, mode string) (store.Config, EmbeddingInfo) {
	cfg := store.FallbackConfig(dataDir)
	cfg.NoJobWorker = true
	cfg.RetrievalMode = mode
	info := EmbeddingInfo{}
	if mode != "hybrid" {
		return cfg, info
	}
	embedenv.ConfigureHybrid(&cfg)
	info.Backend = cfg.EmbeddingBackend
	info.Model = cfg.EmbeddingModel
	info.Dim = cfg.EmbeddingDim
	info.Label = embedenv.HybridEmbedderLabel()
	return cfg, info
}

// keyMapper maps retrieved memories back to fixture keys.
type keyMapper struct {
	idToKey    map[int64]string
	sourceKeys map[int64]string
	sourceIDs  map[string]int64
}

// sourceIDFunc is the seam tests use to simulate derived memories.
var sourceIDFunc = sourceID

// sourceID returns the id of the memory an item was derived from, or its own
// id when it is not derived.
func sourceID(item store.MemoryItem) int64 {
	if item.DerivedFrom != nil {
		return *item.DerivedFrom
	}
	return item.ID
}

func (m keyMapper) key(item store.MemoryItem) string {
	if key, ok := m.idToKey[sourceIDFunc(item)]; ok {
		return key
	}
	return UnknownKey
}

// keys maps items to keys, keeping the first occurrence of each fixture key.
// Noise and unknown items are never collapsed so they keep occupying ranks.
func (m keyMapper) keys(items []store.MemoryItem) []string {
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		key := m.key(item)
		if key != NoiseKey && key != UnknownKey {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		out = append(out, key)
	}
	return out
}

// newIDs returns every memory id that was not seeded by the harness.
func (m keyMapper) newIDs(s *store.Store) ([]int64, error) {
	rows, err := s.Query(`SELECT id FROM memory_items ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if _, seeded := m.idToKey[id]; !seeded {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

func seed(s *store.Store, f Fixture, hybrid bool, report *Report) (keyMapper, error) {
	m := keyMapper{idToKey: map[int64]string{}, sourceKeys: map[int64]string{}, sourceIDs: map[string]int64{}}
	var ids []int64
	backdate := func(id int64, days int) error {
		ts := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
		_, err := s.Exec(`UPDATE memory_items SET updated_at = ?, created_at = ?, last_accessed = ? WHERE id = ?`, ts, ts, ts, id)
		return err
	}
	for _, mem := range f.Memories {
		id, err := s.AddMemory(store.AddMemoryParams{
			ProjectID:        f.Project,
			Kind:             mem.Kind,
			Classification:   mem.Classification,
			Title:            mem.Title,
			Body:             mem.Body,
			TriggerCondition: mem.TriggerCondition,
			SessionID:        mem.SessionID,
		})
		if err != nil {
			return m, fmt.Errorf("seed %s: %w", mem.Key, err)
		}
		if err := backdate(id, mem.UpdatedDaysAgo); err != nil {
			return m, fmt.Errorf("backdate %s: %w", mem.Key, err)
		}
		var stored string
		if err := s.QueryRow(`SELECT body FROM memory_items WHERE id = ?`, id).Scan(&stored); err != nil {
			return m, err
		}
		if stored != mem.Body {
			report.ModifiedOnInsert = append(report.ModifiedOnInsert, mem.Key)
		}
		m.idToKey[id] = mem.Key
		m.sourceKeys[id] = mem.Key
		m.sourceIDs[mem.Key] = id
		ids = append(ids, id)
	}
	report.SeededMemories = len(f.Memories)
	noise := f.Noise.NoiseMemories()
	if len(noise) > 0 && len(ids) == 0 {
		return m, fmt.Errorf("noise needs at least one fixture memory as a metadata reference")
	}
	params := make([]store.BulkSeedMemoryParams, 0, len(noise))
	for _, n := range noise {
		params = append(params, store.BulkSeedMemoryParams{
			ProjectID: f.Project, Kind: store.MemoryKindPattern, Title: n.Title, Body: n.Body,
		})
	}
	// AddMemory shells out to git for provenance on every call, which makes
	// seeding hundreds of filler rows slow; bulk-insert noise in one
	// transaction, then copy the provenance columns AddMemory produced for a
	// fixture row so noise and fixture memories score on equal terms.
	noiseIDs, err := s.BulkSeedMemories(params)
	if err != nil {
		return m, fmt.Errorf("seed noise: %w", err)
	}
	for i, id := range noiseIDs {
		if id != noiseIDs[0]+int64(i) {
			return m, fmt.Errorf("noise ids are not contiguous at %d", i)
		}
	}
	if len(noiseIDs) > 0 {
		if _, err := s.Exec(`
			UPDATE memory_items SET
				actor_id = ref.actor_id, source = ref.source, written_by = ref.written_by,
				trust_level = ref.trust_level, utility_weight = ref.utility_weight,
				related_json = ref.related_json, applies_to_json = ref.applies_to_json,
				classification = 'tactical',
				updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-' || ((memory_items.id - ?) % 365) || ' days'),
				created_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-' || ((memory_items.id - ?) % 365) || ' days'),
				last_accessed = strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-' || ((memory_items.id - ?) % 365) || ' days')
			FROM (SELECT actor_id, source, written_by, trust_level, utility_weight, related_json, applies_to_json
			      FROM memory_items WHERE id = ?) AS ref
			WHERE memory_items.id BETWEEN ? AND ?`,
			noiseIDs[0], noiseIDs[0], noiseIDs[0], ids[0], noiseIDs[0], noiseIDs[len(noiseIDs)-1]); err != nil {
			return m, fmt.Errorf("align noise: %w", err)
		}
	}
	for i, id := range noiseIDs {
		m.idToKey[id] = NoiseKey
		key := fmt.Sprintf("noise:%d", i)
		m.sourceKeys[id] = key
		m.sourceIDs[key] = id
		ids = append(ids, id)
	}
	report.NoiseMemories = len(noiseIDs)
	if hybrid {
		n, err := s.IndexEmbeddings(ids)
		if err != nil || n != len(ids) {
			return m, fmt.Errorf("indexed %d of %d seeded memories: %v", n, len(ids), err)
		}
	}
	return m, nil
}

func evaluate(s *store.Store, project string, m keyMapper, q QueryFixture) (QueryResult, error) {
	row := QueryResult{ID: q.ID, Split: q.Split, Track: q.Track, Query: q.Query, Gold: q.Gold, Stale: q.Stale}
	items, err := s.SearchMemories(q.Query, project, "", "", "", "", searchLimit, "")
	if err != nil {
		return row, fmt.Errorf("search: %w", err)
	}
	row.Ranked = m.keys(items)
	row.RankedIDs = itemIDs(items)
	pack, err := s.BuildPack(store.PackParams{ProjectID: project, Task: q.Query, BudgetTokens: packBudgetTokens})
	if err != nil {
		return row, fmt.Errorf("pack: %w", err)
	}
	row.Pack = m.keys(pack.MemoryItems)
	row.PackIDs = itemIDs(pack.MemoryItems)
	row.PackItems = pack.ItemCount
	row.PackTokens = pack.TokenCount
	scoreQuery(&row)
	return row, nil
}

// scoreQuery fills the metrics that apply to the row's track.
func scoreQuery(row *QueryResult) {
	if row.Track == TrackAbstention {
		row.EmptyPack = ptr(boolFloat(row.PackItems == 0))
		return
	}
	row.RecallAt1 = ptr(RecallAtK(row.Ranked, row.Gold, 1))
	row.RecallAt5 = ptr(RecallAtK(row.Ranked, row.Gold, recallTopK))
	row.MRR = ptr(MRRAtK(row.Ranked, row.Gold, searchLimit))
	row.PackRecall = ptr(PackRecall(row.Pack, row.Gold))
	if p, ok := PackPrecision(row.Pack, row.Gold); ok {
		row.PackPrecision = ptr(p)
	}
	if row.Track == TrackSupersession {
		row.CurrentFirst = ptr(boolFloat(CurrentFirst(row.Ranked, row.Gold, row.Stale, recallTopK)))
		row.StaleInPack = ptr(boolFloat(AnyIn(row.Pack, row.Stale)))
	}
}

// Summarize groups rows by (split, track), adds a positive track per split,
// and adds split "all" groups when more than one split is present.
func Summarize(rows []QueryResult) []Aggregate {
	splits := map[string]bool{}
	for _, r := range rows {
		splits[r.Split] = true
	}
	splitOrder := []string{}
	for _, sp := range []string{SplitDev, SplitTest} {
		if splits[sp] {
			splitOrder = append(splitOrder, sp)
		}
	}
	if len(splitOrder) > 1 {
		splitOrder = append(splitOrder, SplitAll)
	}
	var out []Aggregate
	for _, sp := range splitOrder {
		for _, track := range append(append([]string{}, Tracks...), TrackPositive) {
			var group []QueryResult
			for _, r := range rows {
				if sp != SplitAll && r.Split != sp {
					continue
				}
				if track == TrackPositive && r.Track == TrackAbstention {
					continue
				}
				if track != TrackPositive && r.Track != track {
					continue
				}
				group = append(group, r)
			}
			if len(group) > 0 {
				out = append(out, aggregate(sp, track, group))
			}
		}
	}
	return out
}

func aggregate(split, track string, rows []QueryResult) Aggregate {
	a := Aggregate{Split: split, Track: track, Queries: len(rows)}
	pick := func(get func(QueryResult) *float64) *float64 {
		sum, n := 0.0, 0
		for _, r := range rows {
			if v := get(r); v != nil {
				sum += *v
				n++
			}
		}
		if n == 0 {
			return nil
		}
		return ptr(sum / float64(n))
	}
	a.RecallAt1 = pick(func(r QueryResult) *float64 { return r.RecallAt1 })
	a.RecallAt5 = pick(func(r QueryResult) *float64 { return r.RecallAt5 })
	a.MRR = pick(func(r QueryResult) *float64 { return r.MRR })
	a.PackRecall = pick(func(r QueryResult) *float64 { return r.PackRecall })
	a.PackPrecision = pick(func(r QueryResult) *float64 { return r.PackPrecision })
	a.CurrentFirst = pick(func(r QueryResult) *float64 { return r.CurrentFirst })
	a.StaleInPack = pick(func(r QueryResult) *float64 { return r.StaleInPack })
	a.EmptyPack = pick(func(r QueryResult) *float64 { return r.EmptyPack })
	for _, r := range rows {
		if r.PackPrecision != nil {
			a.PrecisionCount++
		}
		if r.PackItems == 0 {
			a.EmptyPacks++
		}
	}
	return a
}

func itemIDs(items []store.MemoryItem) []int64 {
	out := make([]int64, 0, len(items))
	for _, item := range items {
		out = append(out, item.ID)
	}
	return out
}

func ptr(v float64) *float64 { return &v }

func msSince(t time.Time) float64 { return float64(time.Since(t)) / float64(time.Millisecond) }
