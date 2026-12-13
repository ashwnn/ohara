package longmemeval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"

	"github.com/ashwnn/ohara/bench/dreamreplay"
	"github.com/ashwnn/ohara/internal/dream"
	"github.com/ashwnn/ohara/internal/store"
)

type questionContextKey struct{}

// dreamLogRecord stores one question's capture. Sessions contains only
// sessions whose configured operations all completed (or were inapplicable);
// Snapshot may still contain partial output for incomplete sessions.
type dreamLogRecord struct {
	Type       string                `json:"type"`
	QuestionID string                `json:"question_id,omitempty"`
	Sessions   []string              `json:"sessions,omitempty"`
	Snapshot   *dreamreplay.Snapshot `json:"snapshot,omitempty"`
	Options    *dreamLogOptions      `json:"options,omitempty"`
}

type dreamLogOptions struct {
	Model             string         `json:"model"`
	BaseURL           string         `json:"base_url"`
	Ops               []string       `json:"ops"`
	Versions          map[string]int `json:"prompt_versions"`
	ApplySupersession bool           `json:"apply_supersession"`
}

// DreamLog stores durable per-question JSONL records. Each record lists fully
// captured sessions and may also contain successful per-operation output for
// sessions that still need a later retry.
type DreamLog struct {
	mu       sync.Mutex
	path     string
	capture  bool
	opts     dream.Options
	records  []dreamLogRecord
	complete map[string]bool
}

func OpenDreamLog(path string, capture bool, opts dream.Options) (*DreamLog, error) {
	if path == "" {
		return nil, errors.New("dream log path is required")
	}
	log := &DreamLog{path: path, capture: capture, opts: opts, complete: map[string]bool{}}
	expected := &dreamLogOptions{Model: opts.Model, BaseURL: opts.BaseURL, Ops: dreamOps(opts),
		Versions: dream.PromptVersions(), ApplySupersession: opts.ApplySupersession}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && capture {
		if err := appendDreamRecord(path, dreamLogRecord{Type: "header", Options: expected}); err != nil {
			return nil, err
		}
		return log, nil
	}
	if err != nil {
		return nil, err
	}
	end := bytes.LastIndexByte(data, '\n')
	if end < 0 {
		return nil, errors.New("dream log has no complete header")
	}
	if end != len(data)-1 {
		if capture {
			if err := os.Truncate(path, int64(end+1)); err != nil {
				return nil, err
			}
		}
		data = data[:end+1]
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
	for i, line := range lines {
		var rec dreamLogRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("decode dream log line %d: %w", i+1, err)
		}
		if i == 0 {
			if rec.Type != "header" || rec.Options == nil {
				return nil, errors.New("invalid dream log header")
			}
			if capture && !reflect.DeepEqual(rec.Options, expected) {
				return nil, errors.New("dream log options differ from capture options")
			}
			continue
		}
		if rec.Type != "question" || rec.Snapshot == nil {
			return nil, fmt.Errorf("invalid dream log line %d", i+1)
		}
		log.records = append(log.records, rec)
		for _, key := range rec.Sessions {
			log.complete[key] = true
		}
	}
	return log, nil
}

func dreamOps(opts dream.Options) []string {
	if len(opts.Ops) == 0 {
		return []string{"cues", "facts", "supersede"}
	}
	return append([]string(nil), opts.Ops...)
}

func appendDreamRecord(path string, rec dreamLogRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func filterDreamSnapshot(snap *dreamreplay.Snapshot, present map[string]int64) *dreamreplay.Snapshot {
	out := *snap
	out.Cues, out.Facts, out.Supersessions = nil, nil, nil
	for _, cue := range snap.Cues {
		if _, ok := present[cue.SourceKey]; ok {
			out.Cues = append(out.Cues, cue)
		}
	}
	for _, fact := range snap.Facts {
		if _, ok := present[fact.SourceKey]; ok {
			out.Facts = append(out.Facts, fact)
		}
	}
	for _, p := range snap.Supersessions {
		if _, ok := present[p.OlderKey]; ok {
			if _, ok := present[p.NewerKey]; ok {
				out.Supersessions = append(out.Supersessions, p)
			}
		}
	}
	return &out
}

func dreamSessionCaptured(report *dream.Report, memoryID int64, ops []string) bool {
	for _, op := range ops {
		if !report.OperationComplete(memoryID, op) {
			return false
		}
	}
	return true
}

// filterCapturedDreamSnapshot keeps only newly captured entries whose owning
// operation completed exactly. Supersessions are relational, so both endpoint
// operations must be complete before the relationship is durable in the log.
func filterCapturedDreamSnapshot(snap *dreamreplay.Snapshot, newKeys map[string]bool, present map[string]int64) {
	cues := make([]dreamreplay.CueEntry, 0, len(snap.Cues))
	for _, cue := range snap.Cues {
		id, ok := present[cue.SourceKey]
		if ok && newKeys[cue.SourceKey] && snap.Report.OperationComplete(id, "cues") {
			cues = append(cues, cue)
		}
	}
	snap.Cues = cues
	facts := make([]dreamreplay.FactEntry, 0, len(snap.Facts))
	for _, fact := range snap.Facts {
		id, ok := present[fact.SourceKey]
		if ok && newKeys[fact.SourceKey] && snap.Report.OperationComplete(id, "facts") {
			facts = append(facts, fact)
		}
	}
	snap.Facts = facts
	supersessions := make([]dreamreplay.SupersessionEntry, 0, len(snap.Supersessions))
	for _, p := range snap.Supersessions {
		if !newKeys[p.OlderKey] && !newKeys[p.NewerKey] {
			continue
		}
		olderID, olderOK := present[p.OlderKey]
		newerID, newerOK := present[p.NewerKey]
		if olderOK && newerOK && snap.Report.OperationComplete(olderID, "supersede") &&
			snap.Report.OperationComplete(newerID, "supersede") {
			supersessions = append(supersessions, p)
		}
	}
	snap.Supersessions = supersessions
}

// Hook replays known sessions, captures new sessions once, and indexes derived facts.
func (log *DreamLog) Hook(ctx context.Context, s *store.Store, ids []int64) error {
	log.mu.Lock()
	defer log.mu.Unlock()
	present := make(map[string]int64, len(ids))
	keys := make(map[int64]string, len(ids))
	newKeys := map[string]bool{}
	for _, id := range ids {
		item, err := s.PeekMemory(id)
		if err != nil {
			return err
		}
		if item.SessionID == "" {
			return fmt.Errorf("memory %d has no session key", id)
		}
		present[item.SessionID], keys[id] = id, item.SessionID
		if !log.complete[item.SessionID] {
			newKeys[item.SessionID] = true
		}
	}
	lookup := func(key string) (int64, bool) { id, ok := present[key]; return id, ok }
	var existingFacts []int64
	for _, rec := range log.records {
		subset := filterDreamSnapshot(rec.Snapshot, present)
		stats, err := dreamreplay.Apply(s, subset, lookup, log.opts.ApplySupersession)
		if err != nil {
			return err
		}
		existingFacts = append(existingFacts, stats.FactIDs...)
	}
	if s.ResolvedRetrievalMode() == "hybrid" && len(existingFacts) > 0 {
		if n, err := s.IndexEmbeddings(existingFacts); err != nil || n != len(existingFacts) {
			return fmt.Errorf("index replayed facts: %d/%d: %v", n, len(existingFacts), err)
		}
	}
	if !log.capture {
		return nil
	}
	qid, _ := ctx.Value(questionContextKey{}).(string)
	snap := &dreamreplay.Snapshot{Model: log.opts.Model, BaseURL: log.opts.BaseURL,
		Ops: dreamOps(log.opts), PromptVersions: dream.PromptVersions()}
	if len(newKeys) > 0 {
		mark := func(id int64) error {
			item, err := s.PeekMemory(id)
			if err != nil {
				return err
			}
			for _, op := range dreamOps(log.opts) {
				version := snap.PromptVersions[op]
				stateOp := op
				if op == "supersede" && log.opts.ApplySupersession {
					stateOp = "supersede_apply"
				}
				if err := s.MarkDreamed(id, stateOp, version, item.UpdatedAt); err != nil {
					return err
				}
			}
			return nil
		}
		for key, id := range present {
			if !newKeys[key] {
				if err := mark(id); err != nil {
					return err
				}
			}
		}
		for _, id := range existingFacts {
			if err := mark(id); err != nil {
				return err
			}
		}
		var err error
		snap, err = dreamreplay.Capture(ctx, s, log.opts, func(item store.MemoryItem) (string, bool) {
			key, ok := keys[item.ID]
			return key, ok
		})
		if err != nil {
			return err
		}
		filterCapturedDreamSnapshot(snap, newKeys, present)
		if s.ResolvedRetrievalMode() == "hybrid" && len(snap.Facts) > 0 {
			rows, err := s.Query(`SELECT id FROM memory_items WHERE derived_from IS NOT NULL ORDER BY id`)
			if err != nil {
				return err
			}
			existing := map[int64]bool{}
			for _, id := range existingFacts {
				existing[id] = true
			}
			var newIDs []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return err
				}
				if !existing[id] {
					newIDs = append(newIDs, id)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if n, err := s.IndexEmbeddings(newIDs); err != nil || n != len(newIDs) {
				return fmt.Errorf("index captured facts: %d/%d: %v", n, len(newIDs), err)
			}
		}
	}
	ops := dreamOps(log.opts)
	var sessions []string
	for _, id := range ids {
		key := keys[id]
		if newKeys[key] && dreamSessionCaptured(&snap.Report, id, ops) {
			sessions = append(sessions, key)
			delete(newKeys, key)
		}
	}
	rec := dreamLogRecord{Type: "question", QuestionID: qid, Sessions: sessions, Snapshot: snap}
	if err := appendDreamRecord(log.path, rec); err != nil {
		return err
	}
	log.records = append(log.records, rec)
	for _, key := range sessions {
		log.complete[key] = true
	}
	fmt.Fprintf(os.Stderr, "[dream] question=%s new_sessions=%d ops=%s processed=%d tokens=%d/%d wall=%s errors=%d details=%+v\n",
		qid, len(sessions), strings.Join(snap.Ops, ","), snap.Report.Processed, snap.Report.PromptTokens,
		snap.Report.CompletionTokens, snap.Report.Wall, snap.Report.Errors, snap.Report.ErrorDetails)
	return nil
}
