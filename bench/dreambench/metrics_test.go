package dreambench

import (
	"math"
	"reflect"
	"testing"

	"github.com/ashwnn/ohara/internal/store"
)

func approx(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestRecallAtK(t *testing.T) {
	ranked := []string{"noise", "a", "noise", "b", "c", "d"}
	approx(t, "r@1 miss", RecallAtK(ranked, []string{"a"}, 1), 0)
	approx(t, "r@5 single", RecallAtK(ranked, []string{"a"}, 5), 1)
	approx(t, "r@5 partial", RecallAtK(ranked, []string{"a", "d"}, 5), 0.5)
	approx(t, "r@5 both", RecallAtK(ranked, []string{"a", "c"}, 5), 1)
	approx(t, "k beyond len", RecallAtK([]string{"a"}, []string{"a", "b"}, 10), 0.5)
	approx(t, "empty ranked", RecallAtK(nil, []string{"a"}, 5), 0)
	approx(t, "empty gold", RecallAtK(ranked, nil, 5), 0)
}

func TestMRRAtK(t *testing.T) {
	approx(t, "first", MRRAtK([]string{"a", "b"}, []string{"a"}, 10), 1)
	approx(t, "third", MRRAtK([]string{"x", "noise", "a"}, []string{"a"}, 10), 1.0/3)
	approx(t, "first of several gold", MRRAtK([]string{"x", "b", "a"}, []string{"a", "b"}, 10), 0.5)
	approx(t, "beyond k", MRRAtK([]string{"x", "y", "a"}, []string{"a"}, 2), 0)
	approx(t, "absent", MRRAtK([]string{"x"}, []string{"a"}, 10), 0)
}

func TestPackRecallAndPrecision(t *testing.T) {
	approx(t, "pack recall", PackRecall([]string{"x", "a"}, []string{"a", "b"}), 0.5)
	approx(t, "pack recall empty", PackRecall(nil, []string{"a"}), 0)
	p, ok := PackPrecision([]string{"a", "noise", "noise", "x"}, []string{"a"})
	if !ok {
		t.Fatal("non-empty pack precision should be defined")
	}
	approx(t, "pack precision", p, 0.25)
	if _, ok := PackPrecision(nil, []string{"a"}); ok {
		t.Error("empty pack precision should be undefined")
	}
	if _, ok := PackPrecision([]string{}, nil); ok {
		t.Error("empty pack precision should be undefined")
	}
}

func TestCurrentFirst(t *testing.T) {
	gold, stale := []string{"new"}, []string{"old"}
	cases := []struct {
		name   string
		ranked []string
		want   bool
	}{
		{"gold above stale", []string{"x", "new", "old"}, true},
		{"stale above gold", []string{"old", "new"}, false},
		{"stale absent", []string{"x", "y", "new"}, true},
		{"gold absent", []string{"old", "x"}, false},
		{"neither", []string{"x"}, false},
		{"empty", nil, false},
		{"gold outside top 5", []string{"a", "b", "c", "d", "e", "new"}, false},
		{"gold at rank 5", []string{"a", "b", "c", "d", "new", "old"}, true},
	}
	for _, tc := range cases {
		if got := CurrentFirst(tc.ranked, gold, stale, 5); got != tc.want {
			t.Errorf("%s: CurrentFirst(%v) = %v, want %v", tc.name, tc.ranked, got, tc.want)
		}
	}
	if !AnyIn([]string{"a", "old"}, stale) || AnyIn([]string{"a"}, stale) || AnyIn(nil, stale) {
		t.Error("AnyIn mismatch")
	}
}

func TestKeyMapper(t *testing.T) {
	m := keyMapper{idToKey: map[int64]string{1: "m01", 2: "m02", 10: NoiseKey, 11: NoiseKey}}
	items := func(ids ...int64) []store.MemoryItem {
		out := make([]store.MemoryItem, 0, len(ids))
		for _, id := range ids {
			out = append(out, store.MemoryItem{ID: id})
		}
		return out
	}
	t.Run("seeded and noise", func(t *testing.T) {
		got := m.keys(items(10, 2, 11, 1))
		want := []string{NoiseKey, "m02", NoiseKey, "m01"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("keys = %v, want %v", got, want)
		}
	})
	t.Run("unmapped ids are unknown and keep their rank", func(t *testing.T) {
		got := m.keys(items(99, 98, 1))
		want := []string{UnknownKey, UnknownKey, "m01"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("keys = %v, want %v", got, want)
		}
	})
	t.Run("sourceID is the item id today", func(t *testing.T) {
		if got := sourceID(store.MemoryItem{ID: 42}); got != 42 {
			t.Errorf("sourceID = %d, want 42", got)
		}
	})
	t.Run("derived items map to their source and dedupe at first rank", func(t *testing.T) {
		withSourceIDs(t, map[int64]int64{50: 2, 51: 1})
		got := m.keys(items(50, 10, 2, 51, 1, 11))
		want := []string{"m02", NoiseKey, "m01", NoiseKey}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("keys = %v, want %v", got, want)
		}
	})
}

// withSourceIDs simulates derived memories by overriding sourceIDFunc.
func withSourceIDs(t *testing.T, derived map[int64]int64) {
	t.Helper()
	prev := sourceIDFunc
	sourceIDFunc = func(item store.MemoryItem) int64 {
		if src, ok := derived[item.ID]; ok {
			return src
		}
		return prev(item)
	}
	t.Cleanup(func() { sourceIDFunc = prev })
}

func TestScoreQuery(t *testing.T) {
	t.Run("paraphrase", func(t *testing.T) {
		row := QueryResult{Track: TrackParaphrase, Gold: []string{"a"}, Ranked: []string{"noise", "a"}, Pack: []string{"a", "x"}, PackItems: 2}
		scoreQuery(&row)
		approx(t, "r@1", *row.RecallAt1, 0)
		approx(t, "r@5", *row.RecallAt5, 1)
		approx(t, "mrr", *row.MRR, 0.5)
		approx(t, "pack recall", *row.PackRecall, 1)
		approx(t, "pack precision", *row.PackPrecision, 0.5)
		if row.CurrentFirst != nil || row.StaleInPack != nil || row.EmptyPack != nil {
			t.Error("track-specific metrics set on paraphrase row")
		}
	})
	t.Run("empty pack leaves precision undefined", func(t *testing.T) {
		row := QueryResult{Track: TrackBuried, Gold: []string{"a"}, Ranked: []string{"a"}}
		scoreQuery(&row)
		if row.PackPrecision != nil {
			t.Error("precision defined for empty pack")
		}
		approx(t, "pack recall", *row.PackRecall, 0)
	})
	t.Run("supersession", func(t *testing.T) {
		row := QueryResult{Track: TrackSupersession, Gold: []string{"new"}, Stale: []string{"old"}, Ranked: []string{"old", "new"}, Pack: []string{"old"}, PackItems: 1}
		scoreQuery(&row)
		approx(t, "current_first", *row.CurrentFirst, 0)
		approx(t, "stale_in_pack", *row.StaleInPack, 1)
	})
	t.Run("abstention", func(t *testing.T) {
		row := QueryResult{Track: TrackAbstention, Ranked: []string{"a"}}
		scoreQuery(&row)
		approx(t, "empty_pack", *row.EmptyPack, 1)
		if row.RecallAt1 != nil || row.MRR != nil || row.PackPrecision != nil {
			t.Error("abstention rows must not score search")
		}
		row = QueryResult{Track: TrackAbstention, Pack: []string{"a"}, PackItems: 1}
		scoreQuery(&row)
		approx(t, "empty_pack", *row.EmptyPack, 0)
	})
}

func TestSummarize(t *testing.T) {
	rows := []QueryResult{
		{Split: SplitDev, Track: TrackParaphrase, Gold: []string{"a"}, Ranked: []string{"a"}, Pack: []string{"a"}, PackItems: 1},
		{Split: SplitDev, Track: TrackParaphrase, Gold: []string{"b"}, Ranked: []string{"x", "b"}},
		{Split: SplitDev, Track: TrackSupersession, Gold: []string{"n"}, Stale: []string{"o"}, Ranked: []string{"n"}, Pack: []string{"o"}, PackItems: 1},
		{Split: SplitDev, Track: TrackAbstention},
		{Split: SplitTest, Track: TrackParaphrase, Gold: []string{"c"}},
	}
	for i := range rows {
		scoreQuery(&rows[i])
	}
	aggs := map[string]Aggregate{}
	for _, a := range Summarize(rows) {
		aggs[a.Split+"/"+a.Track] = a
	}
	para := aggs["dev/paraphrase"]
	if para.Queries != 2 || para.PrecisionCount != 1 || para.EmptyPacks != 1 {
		t.Fatalf("dev/paraphrase counts = %+v", para)
	}
	approx(t, "dev para r@1", *para.RecallAt1, 0.5)
	approx(t, "dev para mrr", *para.MRR, 0.75)
	approx(t, "dev para precision excludes empty pack", *para.PackPrecision, 1)
	if para.CurrentFirst != nil || para.EmptyPack != nil {
		t.Error("paraphrase aggregate has track-specific metrics")
	}
	pos := aggs["dev/positive"]
	if pos.Queries != 3 {
		t.Errorf("dev/positive queries = %d, want 3", pos.Queries)
	}
	approx(t, "dev positive current_first", *pos.CurrentFirst, 1)
	approx(t, "dev positive stale_in_pack", *pos.StaleInPack, 1)
	abst := aggs["dev/abstention"]
	if abst.RecallAt1 != nil || abst.EmptyPack == nil || *abst.EmptyPack != 1 {
		t.Errorf("dev/abstention = %+v", abst)
	}
	if aggs["all/paraphrase"].Queries != 3 {
		t.Errorf("all/paraphrase queries = %d, want 3", aggs["all/paraphrase"].Queries)
	}
	if _, ok := aggs["test/supersession"]; ok {
		t.Error("empty groups must be omitted")
	}
	if got := Summarize(rows[:1]); len(got) != 2 || got[0].Split != SplitDev {
		t.Errorf("single split should not add an all split: %+v", got)
	}
}
