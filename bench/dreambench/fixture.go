// Package dreambench measures memory retrieval under vocabulary gaps,
// unretired contradictions, facts buried in long session notes, and
// out-of-domain requests. The fixture is hand-written and authoritative.
package dreambench

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Splits and tracks recognised by the fixture.
const (
	SplitDev  = "dev"
	SplitTest = "test"
	SplitAll  = "all"

	TrackParaphrase   = "paraphrase"
	TrackSupersession = "supersession"
	TrackBuried       = "buried"
	TrackAbstention   = "abstention"

	// TrackPositive aggregates every track that has gold memories.
	TrackPositive = "positive"

	// NoiseKey is the key every generated noise memory maps to.
	NoiseKey = "noise"
	// UnknownKey is the key for retrieved memories that are neither seeded
	// nor derived from a seeded memory.
	UnknownKey = "unknown"
)

// Tracks lists the fixture tracks in report order.
var Tracks = []string{TrackParaphrase, TrackSupersession, TrackBuried, TrackAbstention}

type Fixture struct {
	Description string          `json:"description"`
	Project     string          `json:"project"`
	Memories    []MemoryFixture `json:"memories"`
	Noise       NoiseFixture    `json:"noise"`
	Queries     []QueryFixture  `json:"queries"`
}

type MemoryFixture struct {
	Key              string `json:"key"`
	Kind             string `json:"kind"`
	Classification   string `json:"classification"`
	Title            string `json:"title"`
	Body             string `json:"body"`
	TriggerCondition string `json:"trigger_condition,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	UpdatedDaysAgo   int    `json:"updated_days_ago"`
}

type NoiseFixture struct {
	Count     int      `json:"count"`
	Subjects  []string `json:"subjects"`
	Templates []string `json:"templates"`
}

type QueryFixture struct {
	ID    string   `json:"id"`
	Split string   `json:"split"`
	Track string   `json:"track"`
	Query string   `json:"query"`
	Gold  []string `json:"gold"`
	Stale []string `json:"stale,omitempty"`
}

// LoadFixture reads and validates a DreamBench fixture.
func LoadFixture(path string) (Fixture, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Fixture{}, err
	}
	var f Fixture
	if err := json.Unmarshal(data, &f); err != nil {
		return Fixture{}, fmt.Errorf("parse fixture: %w", err)
	}
	if err := f.Validate(); err != nil {
		return Fixture{}, err
	}
	return f, nil
}

// Validate checks the structural invariants the harness relies on.
func (f Fixture) Validate() error {
	var errs []error
	if strings.TrimSpace(f.Project) == "" {
		errs = append(errs, errors.New("fixture project is empty"))
	}
	keys := map[string]bool{}
	for _, m := range f.Memories {
		switch {
		case m.Key == "":
			errs = append(errs, fmt.Errorf("memory %q has no key", m.Title))
		case m.Key == NoiseKey || m.Key == UnknownKey:
			errs = append(errs, fmt.Errorf("memory key %q is reserved", m.Key))
		case keys[m.Key]:
			errs = append(errs, fmt.Errorf("duplicate memory key %q", m.Key))
		}
		keys[m.Key] = true
	}
	if f.Noise.Count > 0 && (len(f.Noise.Subjects) == 0 || len(f.Noise.Templates) == 0) {
		errs = append(errs, errors.New("noise needs subjects and templates"))
	}
	if len(f.Queries) == 0 {
		errs = append(errs, errors.New("fixture has no queries"))
	}
	ids := map[string]bool{}
	for _, q := range f.Queries {
		if q.ID == "" || ids[q.ID] {
			errs = append(errs, fmt.Errorf("query id %q is empty or duplicated", q.ID))
		}
		ids[q.ID] = true
		if q.Split != SplitDev && q.Split != SplitTest {
			errs = append(errs, fmt.Errorf("query %s: invalid split %q", q.ID, q.Split))
		}
		if !validTrack(q.Track) {
			errs = append(errs, fmt.Errorf("query %s: invalid track %q", q.ID, q.Track))
		}
		if strings.TrimSpace(q.Query) == "" {
			errs = append(errs, fmt.Errorf("query %s: empty query text", q.ID))
		}
		for _, k := range append(append([]string{}, q.Gold...), q.Stale...) {
			if !keys[k] {
				errs = append(errs, fmt.Errorf("query %s: unknown memory key %q", q.ID, k))
			}
		}
		switch q.Track {
		case TrackAbstention:
			if len(q.Gold) != 0 {
				errs = append(errs, fmt.Errorf("query %s: abstention query has gold keys", q.ID))
			}
		default:
			if len(q.Gold) == 0 {
				errs = append(errs, fmt.Errorf("query %s: %s query has no gold keys", q.ID, q.Track))
			}
		}
		if q.Track == TrackSupersession && len(q.Stale) == 0 {
			errs = append(errs, fmt.Errorf("query %s: supersession query has no stale keys", q.ID))
		}
	}
	return errors.Join(errs...)
}

func validTrack(track string) bool {
	for _, t := range Tracks {
		if t == track {
			return true
		}
	}
	return false
}

// NoiseMemory is one deterministically generated filler memory.
type NoiseMemory struct {
	Title          string
	Body           string
	UpdatedDaysAgo int
}

// NoiseMemories expands the noise spec into Count memories.
func (n NoiseFixture) NoiseMemories() []NoiseMemory {
	if n.Count <= 0 || len(n.Subjects) == 0 || len(n.Templates) == 0 {
		return nil
	}
	out := make([]NoiseMemory, 0, n.Count)
	for i := 0; i < n.Count; i++ {
		subject := n.Subjects[i%len(n.Subjects)]
		num := fmt.Sprint(i + 1)
		body := strings.NewReplacer("{subject}", subject, "{n}", num).Replace(n.Templates[i%len(n.Templates)])
		out = append(out, NoiseMemory{
			Title:          capitalize(subject) + " note " + num,
			Body:           body,
			UpdatedDaysAgo: i % 365,
		})
	}
	return out
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// SelectQueries filters queries by split; "all" keeps every query.
func (f Fixture) SelectQueries(split string) ([]QueryFixture, error) {
	switch split {
	case SplitDev, SplitTest, SplitAll:
	default:
		return nil, fmt.Errorf("invalid split %q (want dev, test or all)", split)
	}
	out := make([]QueryFixture, 0, len(f.Queries))
	for _, q := range f.Queries {
		if split == SplitAll || q.Split == split {
			out = append(out, q)
		}
	}
	return out, nil
}
