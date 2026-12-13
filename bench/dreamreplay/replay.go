// Package dreamreplay captures and replays offline dream output using stable keys.
package dreamreplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

type Snapshot struct {
	Model            string              `json:"model"`
	BaseURL          string              `json:"base_url"`
	Ops              []string            `json:"ops"`
	PromptVersions   map[string]int      `json:"prompt_versions"`
	CreatedAt        string              `json:"created_at"`
	Report           dream.Report        `json:"report"`
	SkippedSources   int                 `json:"skipped_sources"`
	SkippedProposals int                 `json:"skipped_proposals"`
	Cues             []CueEntry          `json:"cues"`
	Facts            []FactEntry         `json:"facts"`
	Supersessions    []SupersessionEntry `json:"supersessions"`
}

type CueEntry struct {
	SourceKey string `json:"source_key"`
	Keys      string `json:"keys"`
}

type FactEntry struct {
	SourceKey string `json:"source_key"`
	Text      string `json:"text"`
	Keys      string `json:"keys"`
}

type SupersessionEntry struct {
	OlderKey   string  `json:"older_key"`
	NewerKey   string  `json:"newer_key"`
	Relation   string  `json:"relation"`
	Confidence float64 `json:"confidence"`
	Applied    bool    `json:"applied"`
}

type ApplyStats struct {
	CuesWritten           int     `json:"cues_written"`
	FactsCreated          int     `json:"facts_created"`
	FactsExisting         int     `json:"facts_existing"`
	SupersessionsProposed int     `json:"supersessions_proposed"`
	SupersessionsApplied  int     `json:"supersessions_applied"`
	UnknownKeys           int     `json:"unknown_keys"`
	FactIDs               []int64 `json:"fact_ids,omitempty"`
}

func memoryIDs(s *store.Store) ([]int64, error) {
	rows, err := s.Query(`SELECT id FROM memory_items ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Capture executes the offline run and translates all source references to caller keys.
func Capture(ctx context.Context, s *store.Store, opts dream.Options, keyOf func(store.MemoryItem) (string, bool)) (*Snapshot, error) {
	if s == nil || keyOf == nil {
		return nil, errors.New("store and key mapper are required")
	}
	ids, err := memoryIDs(s)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	keys := make(map[int64]string, len(ids))
	seen := map[string]bool{}
	snap := &Snapshot{Model: opts.Model, BaseURL: opts.BaseURL, Ops: append([]string(nil), opts.Ops...),
		PromptVersions: dream.PromptVersions(), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if len(snap.Ops) == 0 {
		snap.Ops = []string{"cues", "facts", "supersede"}
	}
	for _, id := range ids {
		item, err := s.PeekMemory(id)
		if err != nil {
			return nil, fmt.Errorf("read source %d: %w", id, err)
		}
		if item.DerivedFrom != nil {
			continue
		}
		key, ok := keyOf(*item)
		if !ok || strings.TrimSpace(key) == "" {
			snap.SkippedSources++
			continue
		}
		if seen[key] {
			return nil, fmt.Errorf("duplicate source key %q", key)
		}
		seen[key] = true
		keys[id] = key
	}
	report, err := dream.Run(ctx, s, opts)
	if report != nil {
		snap.Report = *report
		snap.Report.Proposals = nil
	}
	if err != nil {
		return snap, fmt.Errorf("dream: %w", err)
	}
	for _, id := range ids {
		if key, ok := keys[id]; ok {
			item, err := s.PeekMemory(id)
			if err != nil {
				return snap, err
			}
			if item.DreamKeys != "" {
				snap.Cues = append(snap.Cues, CueEntry{SourceKey: key, Keys: item.DreamKeys})
			}
		}
	}
	allIDs, err := memoryIDs(s)
	if err != nil {
		return snap, err
	}
	for _, id := range allIDs {
		item, err := s.PeekMemory(id)
		if err != nil {
			return snap, err
		}
		if item.DerivedFrom == nil {
			continue
		}
		if key, ok := keys[*item.DerivedFrom]; ok {
			snap.Facts = append(snap.Facts, FactEntry{SourceKey: key, Text: item.Body, Keys: item.DreamKeys})
		}
	}
	for _, p := range report.Proposals {
		older, oldOK := keys[p.OlderID]
		newer, newOK := keys[p.NewerID]
		if !oldOK || !newOK {
			snap.SkippedProposals++
			continue
		}
		snap.Supersessions = append(snap.Supersessions, SupersessionEntry{
			OlderKey: older, NewerKey: newer, Relation: p.Relation, Confidence: p.Confidence, Applied: p.Applied,
		})
	}
	return snap, nil
}

// Apply recreates a snapshot without model calls. Missing source keys are counted.
func Apply(s *store.Store, snap *Snapshot, idOf func(string) (int64, bool), applySupersession bool) (ApplyStats, error) {
	var stats ApplyStats
	if s == nil || snap == nil || idOf == nil {
		return stats, errors.New("store, snapshot and key mapper are required")
	}
	resolve := func(key string) (int64, bool) {
		id, ok := idOf(key)
		if !ok || id <= 0 {
			stats.UnknownKeys++
			return 0, false
		}
		return id, true
	}
	version := snap.PromptVersions["cues"]
	if version <= 0 {
		version = dream.PromptVersions()["cues"]
	}
	for _, cue := range snap.Cues {
		id, ok := resolve(cue.SourceKey)
		if !ok {
			continue
		}
		if err := s.SetDreamKeys(id, cue.Keys, version); err != nil {
			return stats, fmt.Errorf("apply cue %q: %w", cue.SourceKey, err)
		}
		stats.CuesWritten++
	}
	for _, fact := range snap.Facts {
		id, ok := resolve(fact.SourceKey)
		if !ok {
			continue
		}
		source, err := s.PeekMemory(id)
		if err != nil {
			return stats, fmt.Errorf("load fact source %q: %w", fact.SourceKey, err)
		}
		factID, created, err := s.AddDreamFact(*source, fact.Text, fact.Keys)
		if err != nil {
			return stats, fmt.Errorf("apply fact %q: %w", fact.SourceKey, err)
		}
		if created {
			stats.FactsCreated++
			stats.FactIDs = append(stats.FactIDs, factID)
		} else {
			stats.FactsExisting++
		}
	}
	for _, p := range snap.Supersessions {
		old, oldOK := resolve(p.OlderKey)
		newer, newOK := resolve(p.NewerKey)
		if !oldOK || !newOK {
			continue
		}
		if p.Relation != store.RelationSupersedes {
			return stats, fmt.Errorf("unsupported proposal relation %q", p.Relation)
		}
		if err := s.AddRelation(newer, old, p.Relation); err != nil {
			return stats, fmt.Errorf("apply relation %q -> %q: %w", p.NewerKey, p.OlderKey, err)
		}
		stats.SupersessionsProposed++
		if applySupersession {
			source, err := s.PeekMemory(old)
			if err != nil {
				return stats, err
			}
			if source.Status != store.MemoryStatusActive || (source.SupersededBy != nil && *source.SupersededBy != 0) {
				continue
			}
			if _, err := s.UpdateMemory(old, store.UpdateMemoryParams{SupersededBy: &newer}); err != nil {
				return stats, fmt.Errorf("apply supersession %q: %w", p.OlderKey, err)
			}
			stats.SupersessionsApplied++
		}
	}
	return stats, nil
}

func ReadFile(path string) (*Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	return &snap, nil
}

func WriteFile(path string, snap *Snapshot) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dream-snapshot-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
