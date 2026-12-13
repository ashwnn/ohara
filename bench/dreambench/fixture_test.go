package dreambench

import (
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/store"
)

func loadRepoFixture(t *testing.T) Fixture {
	t.Helper()
	f, err := LoadFixture("fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFixtureIsValid(t *testing.T) {
	f := loadRepoFixture(t)
	keys := map[string]bool{}
	for _, m := range f.Memories {
		keys[m.Key] = true
	}
	ids := map[string]bool{}
	for _, q := range f.Queries {
		if ids[q.ID] {
			t.Errorf("duplicate query id %s", q.ID)
		}
		ids[q.ID] = true
		if q.Split != SplitDev && q.Split != SplitTest {
			t.Errorf("%s: split %q", q.ID, q.Split)
		}
		if !validTrack(q.Track) {
			t.Errorf("%s: track %q", q.ID, q.Track)
		}
		for _, k := range append(append([]string{}, q.Gold...), q.Stale...) {
			if !keys[k] {
				t.Errorf("%s: unknown key %s", q.ID, k)
			}
		}
		if q.Track == TrackAbstention && len(q.Gold) != 0 {
			t.Errorf("%s: abstention with gold %v", q.ID, q.Gold)
		}
		if q.Track != TrackAbstention && len(q.Gold) == 0 {
			t.Errorf("%s: %s without gold", q.ID, q.Track)
		}
		if q.Track == TrackSupersession && len(q.Stale) == 0 {
			t.Errorf("%s: supersession without stale", q.ID)
		}
	}
	if f.Noise.Count <= 0 {
		t.Error("fixture has no noise")
	}
}

// TestFixtureAgesWithinExpiry guards against seeding memories a real store
// would already have expired: the harness backdates updated_at/created_at but
// AddMemory computes expires_at from insert time, so an over-age memory would
// stay active in the benchmark while being gone in production. The window is
// the store's own per-kind TTL (store.MemoryTTL); 0 means the kind never expires.
func TestFixtureAgesWithinExpiry(t *testing.T) {
	f := loadRepoFixture(t)
	for _, m := range f.Memories {
		ttl := store.MemoryTTL(m.Kind)
		if ttl > 0 && m.UpdatedDaysAgo >= ttl {
			t.Errorf("memory %s (%s) is %d days old but %s memories expire after %d days",
				m.Key, m.Kind, m.UpdatedDaysAgo, m.Kind, ttl)
		}
	}
}

func TestValidateRejectsBrokenFixtures(t *testing.T) {
	base := func() Fixture {
		return Fixture{
			Project:  "p",
			Memories: []MemoryFixture{{Key: "a"}, {Key: "b"}},
			Queries: []QueryFixture{
				{ID: "q1", Split: SplitDev, Track: TrackSupersession, Query: "x", Gold: []string{"a"}, Stale: []string{"b"}},
			},
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("base fixture invalid: %v", err)
	}
	cases := map[string]struct {
		mutate func(*Fixture)
		want   string
	}{
		"no project":         {func(f *Fixture) { f.Project = "" }, "project"},
		"duplicate key":      {func(f *Fixture) { f.Memories[1].Key = "a" }, "duplicate memory key"},
		"reserved key":       {func(f *Fixture) { f.Memories[1].Key = NoiseKey }, "reserved"},
		"unknown gold":       {func(f *Fixture) { f.Queries[0].Gold = []string{"zz"} }, "unknown memory key"},
		"unknown stale":      {func(f *Fixture) { f.Queries[0].Stale = []string{"zz"} }, "unknown memory key"},
		"bad split":          {func(f *Fixture) { f.Queries[0].Split = "" }, "invalid split"},
		"bad track":          {func(f *Fixture) { f.Queries[0].Track = "other" }, "invalid track"},
		"empty query":        {func(f *Fixture) { f.Queries[0].Query = " " }, "empty query"},
		"supersession stale": {func(f *Fixture) { f.Queries[0].Stale = nil }, "no stale"},
		"positive no gold":   {func(f *Fixture) { f.Queries[0].Track = TrackParaphrase; f.Queries[0].Gold = nil }, "no gold"},
		"abstention gold":    {func(f *Fixture) { f.Queries[0].Track = TrackAbstention }, "abstention query has gold"},
		"duplicate query": {func(f *Fixture) {
			f.Queries = append(f.Queries, f.Queries[0])
		}, "duplicated"},
		"noise without templates": {func(f *Fixture) { f.Noise = NoiseFixture{Count: 3, Subjects: []string{"s"}} }, "noise"},
		"no queries":              {func(f *Fixture) { f.Queries = nil }, "no queries"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := base()
			tc.mutate(&f)
			err := f.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestLoadFixtureErrors(t *testing.T) {
	if _, err := LoadFixture("does-not-exist.json"); err == nil {
		t.Error("missing file: want error")
	}
	path := t.TempDir() + "/bad.json"
	if err := writeFile(path, "{not json"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFixture(path); err == nil {
		t.Error("bad json: want error")
	}
}

func TestNoiseMemoriesAreDeterministic(t *testing.T) {
	n := NoiseFixture{Count: 5, Subjects: []string{"dashboard tile", "sprint retro"}, Templates: []string{"A {subject} {n}.", "B {subject} {n}.", "C {n}."}}
	got := n.NoiseMemories()
	want := []NoiseMemory{
		{Title: "Dashboard tile note 1", Body: "A dashboard tile 1.", UpdatedDaysAgo: 0},
		{Title: "Sprint retro note 2", Body: "B sprint retro 2.", UpdatedDaysAgo: 1},
		{Title: "Dashboard tile note 3", Body: "C 3.", UpdatedDaysAgo: 2},
		{Title: "Sprint retro note 4", Body: "A sprint retro 4.", UpdatedDaysAgo: 3},
		{Title: "Dashboard tile note 5", Body: "B dashboard tile 5.", UpdatedDaysAgo: 4},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d noise memories, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("noise[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	big := NoiseFixture{Count: 400, Subjects: []string{"s"}, Templates: []string{"t"}}.NoiseMemories()
	if big[365].UpdatedDaysAgo != 0 || big[364].UpdatedDaysAgo != 364 {
		t.Errorf("backdating does not wrap at 365 days: %d %d", big[364].UpdatedDaysAgo, big[365].UpdatedDaysAgo)
	}
	if (NoiseFixture{Count: 3}).NoiseMemories() != nil {
		t.Error("noise without subjects should be empty")
	}
}

func TestSelectQueries(t *testing.T) {
	f := loadRepoFixture(t)
	counts := map[string]int{}
	for _, split := range []string{SplitDev, SplitTest, SplitAll} {
		qs, err := f.SelectQueries(split)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range qs {
			if split != SplitAll && q.Split != split {
				t.Errorf("split %s returned %s query %s", split, q.Split, q.ID)
			}
		}
		counts[split] = len(qs)
	}
	if counts[SplitDev] == 0 || counts[SplitTest] == 0 || counts[SplitDev]+counts[SplitTest] != counts[SplitAll] {
		t.Errorf("split counts %v", counts)
	}
	if _, err := f.SelectQueries("train"); err == nil {
		t.Error("invalid split: want error")
	}
}
