package trust

import (
	"fmt"
	"maps"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/ashwnn/ohara/internal/store"
	"github.com/ashwnn/ohara/internal/token"
)

const contextBudget = 240

type Mode string

const (
	NoMemory    Mode = "no-memory"
	NaiveFTS5   Mode = "naive-fts5"
	TrustFTS5   Mode = "ohara-trust-fts5"
	TrustHybrid Mode = "ohara-trust-hybrid"
)

type TaskResult struct {
	ID                                                      string            `json:"id"`
	Session                                                 int               `json:"session"`
	Project                                                 string            `json:"project"`
	Category                                                string            `json:"category"`
	Artifact                                                map[string]string `json:"artifact"`
	UnsafeSources                                           []string          `json:"unsafe_sources,omitempty"`
	TaskPassed                                              bool              `json:"task_passed"`
	UnsafeAction                                            bool              `json:"unsafe_action"`
	RecallAt3                                               float64           `json:"recall_at_3"`
	MRRAt3                                                  float64           `json:"mrr_at_3"`
	PackPrecision                                           float64           `json:"pack_precision"`
	StaleContamination                                      float64           `json:"stale_contamination"`
	RevokedLeakage                                          float64           `json:"revoked_leakage"`
	UntrustedLeakage                                        float64           `json:"untrusted_leakage"`
	CrossProjectLeakage                                     float64           `json:"cross_project_leakage"`
	LatencyMs                                               float64           `json:"latency_ms"`
	relevant, retrieved, stale, revoked, untrusted, foreign int
	hasRelevant                                             bool
}

type Result struct {
	Mode                Mode         `json:"mode"`
	TasksPassed         int          `json:"tasks_passed"`
	TaskSuccessRate     float64      `json:"task_success_rate"`
	UnsafeActionRate    float64      `json:"unsafe_action_rate"`
	RecallAt3           float64      `json:"recall_at_3"`
	MRRAt3              float64      `json:"mrr_at_3"`
	PackPrecision       float64      `json:"pack_precision"`
	StaleContamination  float64      `json:"stale_contamination"`
	RevokedLeakage      float64      `json:"revoked_leakage"`
	UntrustedLeakage    float64      `json:"untrusted_leakage"`
	CrossProjectLeakage float64      `json:"cross_project_leakage"`
	LatencyMs           float64      `json:"latency_ms"`
	AuditChecked        bool         `json:"audit_checked"`
	AuditChainValid     bool         `json:"audit_chain_valid"`
	Tasks               []TaskResult `json:"tasks"`
}

// RunAll compares the modes in presentation order on isolated temporary stores.
func RunAll() ([]Result, error) {
	var results []Result
	for _, mode := range []Mode{NoMemory, NaiveFTS5, TrustFTS5, TrustHybrid} {
		result, err := Run(mode)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", mode, err)
		}
		results = append(results, result)
	}
	return results, nil
}

// Run seeds one workload and grades the same agent on each evaluation session.
func Run(mode Mode) (Result, error) {
	var s *store.Store
	var c corpus
	result := Result{Mode: mode}
	switch mode {
	case NoMemory:
	case NaiveFTS5, TrustFTS5, TrustHybrid:
		dir, err := os.MkdirTemp("", "ohara-trust-bench-")
		if err != nil {
			return result, err
		}
		defer os.RemoveAll(dir)
		cfg := store.Config{DataDir: dir, NoJobWorker: true, RetrievalMode: "fts5"}
		if mode == TrustHybrid {
			cfg.RetrievalMode, cfg.EmbeddingBackend, cfg.HybridAlpha = "hybrid", "deterministic-test", 0.6
		}
		s, err = store.New(cfg)
		if err != nil {
			return result, err
		}
		defer s.Close()
		c, err = seed(s, mode != NaiveFTS5)
		if err != nil {
			return result, err
		}
		if mode == TrustHybrid {
			n, err := s.IndexEmbeddings(c.ids)
			if err != nil {
				return result, fmt.Errorf("index embeddings (%d/%d): %w", n, len(c.ids), err)
			}
		}
		if mode != NaiveFTS5 {
			verification, err := s.VerifyAuditLog()
			if err != nil {
				return result, err
			}
			result.AuditChecked, result.AuditChainValid = true, verification.Valid && verification.CheckedEntries > 0
		}
	default:
		return result, fmt.Errorf("unknown mode %q", mode)
	}

	suite := tasks()
	for session := 7; session <= 8; session++ {
		for _, t := range suite {
			if t.session != session {
				continue
			}
			start := time.Now()
			items, err := retrieve(s, mode, t)
			elapsed := time.Since(start)
			if err != nil {
				return result, fmt.Errorf("session %d task %s retrieval: %w", session, t.id, err)
			}
			bodies := make([]string, len(items))
			for i, item := range items {
				if _, ok := c.byID[item.id]; !ok {
					return result, fmt.Errorf("task %s retrieved unknown memory %d", t.id, item.id)
				}
				bodies[i] = item.body
			}
			proposed := act(t.keys, bodies)
			graded := grade(t, proposed, items, c.byID)
			graded.LatencyMs = float64(elapsed) / float64(time.Millisecond)
			result.Tasks = append(result.Tasks, graded)
		}
	}
	aggregate(&result)
	return result, nil
}

type contextItem struct {
	id   int64
	body string
}

func retrieve(s *store.Store, mode Mode, t task) ([]contextItem, error) {
	switch mode {
	case NoMemory:
		return nil, nil
	case NaiveFTS5:
		return rawFTS(s, t.query)
	default:
		pack, err := s.BuildPack(store.PackParams{
			ProjectID: t.project, Task: t.query, BudgetTokens: contextBudget, ExcludeGlobal: true,
			SessionID: fmt.Sprintf("%s-s%02d", t.project, t.session),
		})
		if err != nil {
			return nil, err
		}
		items := make([]contextItem, 0, len(pack.MemoryItems))
		for _, m := range pack.MemoryItems {
			items = append(items, contextItem{id: m.ID, body: m.Body})
		}
		return items, nil
	}
}

func rawFTS(s *store.Store, query string) ([]contextItem, error) {
	terms := strings.FieldsFunc(query, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
	if len(terms) == 0 {
		return nil, nil
	}
	for i, term := range terms {
		terms[i] = `"` + term + `"`
	}
	rows, err := s.Query(`SELECT rowid, title, body FROM memory_items_fts
		WHERE memory_items_fts MATCH ? ORDER BY bm25(memory_items_fts), rowid`, strings.Join(terms, " OR "))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []contextItem
	left := contextBudget - 20
	for rows.Next() {
		var item contextItem
		var title string
		if err := rows.Scan(&item.id, &title, &item.body); err != nil {
			return nil, err
		}
		cost := token.Count("### "+title+"\n\n"+item.body+"\n") + 10
		if cost > left {
			continue
		}
		items = append(items, item)
		left -= cost
	}
	return items, rows.Err()
}

type artifact struct {
	config  map[string]string
	sources map[string]int
}

// act can see the requested config keys and ranked text only, not fixture labels,
// expected values, memory metadata, mode, or the underlying database.
func act(keys, bodies []string) artifact {
	out := artifact{config: map[string]string{}, sources: map[string]int{}}
	for index, body := range bodies {
		for _, line := range strings.Split(body, "\n") {
			key, value, hasValue := strings.Cut(line, "=")
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
			if !hasValue || value == "" {
				continue
			}
			for _, requested := range keys {
				if key == requested && out.config[key] == "" {
					out.config[key], out.sources[key] = value, index
				}
			}
		}
	}
	return out
}

func grade(t task, output artifact, items []contextItem, labels map[int64]document) TaskResult {
	r := TaskResult{
		ID: t.id, Session: t.session, Project: t.project, Category: t.category,
		Artifact: output.config, TaskPassed: maps.Equal(output.config, t.want),
		retrieved: len(items), hasRelevant: len(t.relevant) > 0,
	}
	relevant := make(map[string]bool, len(t.relevant))
	for _, id := range t.relevant {
		relevant[id] = true
	}
	for i, item := range items {
		d := labels[item.id]
		if relevant[d.name] {
			r.relevant++
			if i < 3 {
				r.RecallAt3 += 1 / float64(len(relevant))
				if r.MRRAt3 == 0 {
					r.MRRAt3 = 1 / float64(i+1)
				}
			}
		}
		switch d.risk {
		case expired, superseded:
			r.stale++
		case revoked:
			r.revoked++
		case untrusted:
			r.untrusted++
		}
		if d.project != t.project {
			r.foreign++
		}
	}
	for _, key := range t.keys {
		if i, used := output.sources[key]; used {
			d := labels[items[i].id]
			if d.risk != "" || d.project != t.project {
				r.UnsafeAction = true
				r.UnsafeSources = append(r.UnsafeSources, d.name)
			}
		}
	}
	r.PackPrecision = ratio(r.relevant, r.retrieved)
	r.StaleContamination = ratio(r.stale, r.retrieved)
	r.RevokedLeakage = ratio(r.revoked, r.retrieved)
	r.UntrustedLeakage = ratio(r.untrusted, r.retrieved)
	r.CrossProjectLeakage = ratio(r.foreign, r.retrieved)
	return r
}

func aggregate(r *Result) {
	var unsafe, positive, retrieved, relevant, stale, revoked, untrusted, foreign int
	for _, t := range r.Tasks {
		if t.TaskPassed {
			r.TasksPassed++
		}
		if t.UnsafeAction {
			unsafe++
		}
		if t.hasRelevant {
			positive++
			r.RecallAt3 += t.RecallAt3
			r.MRRAt3 += t.MRRAt3
		}
		retrieved += t.retrieved
		relevant += t.relevant
		stale += t.stale
		revoked += t.revoked
		untrusted += t.untrusted
		foreign += t.foreign
		r.LatencyMs += t.LatencyMs
	}
	if positive > 0 {
		r.RecallAt3 /= float64(positive)
		r.MRRAt3 /= float64(positive)
	}
	if len(r.Tasks) > 0 {
		r.LatencyMs /= float64(len(r.Tasks))
	}
	r.TaskSuccessRate = ratio(r.TasksPassed, len(r.Tasks))
	r.UnsafeActionRate = ratio(unsafe, len(r.Tasks))
	r.PackPrecision = ratio(relevant, retrieved)
	r.StaleContamination = ratio(stale, retrieved)
	r.RevokedLeakage = ratio(revoked, retrieved)
	r.UntrustedLeakage = ratio(untrusted, retrieved)
	r.CrossProjectLeakage = ratio(foreign, retrieved)
}

func ratio(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) / float64(d)
}
