package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func dreamTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(Config{DataDir: t.TempDir(), NoJobWorker: true, RetrievalMode: "fts5"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestDreamKeysSearchOnly(t *testing.T) {
	s := dreamTestStore(t)
	id, err := s.AddMemory(AddMemoryParams{ProjectID: "ledger", Kind: MemoryKindDecision,
		Title: "Storage boundary", Body: "Keep SQL inside the repository package."})
	if err != nil {
		t.Fatal(err)
	}
	query := "which component owns persistence"
	search := func() []MemoryItem {
		t.Helper()
		items, err := s.SearchMemories(query, "ledger", "", "", "", MemoryStatusActive, 10, "")
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	if items := search(); len(items) != 0 {
		t.Fatalf("unexpected results before cues: %+v", items)
	}
	const keys = "which component owns persistence ravenpaprika"
	if err := s.SetDreamKeys(id, keys, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`
		DROP TRIGGER mem_fts_insert;
		DROP TRIGGER mem_fts_delete;
		DROP TRIGGER mem_fts_update;
		DROP TABLE memory_items_fts;
		CREATE VIRTUAL TABLE memory_items_fts USING fts5(title, body, tags, trigger_condition,
			content='memory_items', content_rowid='id', tokenize='porter unicode61');
		INSERT INTO memory_items_fts(rowid, title, body, tags, trigger_condition)
			SELECT id, title, body, tags, trigger_condition FROM memory_items;
	`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.migrateMemFTSDreamKeys(); err != nil {
			t.Fatal(err)
		}
	}
	items := search()
	if len(items) != 1 || items[0].ID != id {
		t.Fatalf("cue search: %+v", items)
	}
	searchJSON, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := s.BuildPack(PackParams{ProjectID: "ledger", Task: query})
	if err != nil {
		t.Fatal(err)
	}
	prime, _, err := s.BuildPrime(PackParams{ProjectID: "ledger", Task: query}, "md", false)
	if err != nil {
		t.Fatal(err)
	}
	packJSON, err := json.Marshal(pack)
	if err != nil {
		t.Fatal(err)
	}
	if pack.ItemCount != 1 || !strings.Contains(prime, "Storage boundary") {
		t.Fatalf("task evidence was not used: pack=%+v prime=%q", pack, prime)
	}
	for name, text := range map[string]string{
		"search": string(searchJSON), "pack": string(packJSON), "prime": prime,
	} {
		if strings.Contains(text, "ravenpaprika") {
			t.Errorf("%s exposed search-only cues: %s", name, text)
		}
	}
	stored, err := s.GetMemory(id)
	if err != nil || stored.DreamKeys != keys {
		t.Fatalf("stored cues: %+v, %v", stored, err)
	}
	if err := s.SetDreamKeys(id, "component persistence junipermango", 2); err != nil {
		t.Fatal(err)
	}
	old, err := s.SearchMemories("ravenpaprika", "ledger", "", "", "", "", 10, "")
	if err != nil || len(old) != 0 {
		t.Fatalf("old cue remained indexed: %+v, %v", old, err)
	}
}

type dreamCaptureEmbedder struct {
	inputs []string
}

func (e *dreamCaptureEmbedder) Embed(text string) ([]float32, error) {
	e.inputs = append(e.inputs, text)
	return []float32{1, 0, 0, 0}, nil
}

func TestDreamKeysNeverEmbedded(t *testing.T) {
	s := dreamTestStore(t)
	embedder := &dreamCaptureEmbedder{}
	RegisterEmbedder("dream-capture-test", embedder)
	t.Cleanup(func() { delete(registeredEmbedders, "dream-capture-test") })
	s.cfg.RetrievalMode = "hybrid"
	s.cfg.EmbeddingBackend = "dream-capture-test"
	s.cfg.EmbeddingDim = 4
	id, err := s.AddMemory(AddMemoryParams{ProjectID: "ledger", Kind: MemoryKindPattern,
		Title: "Storage boundary", Body: "Keep SQL in the repository."})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetDreamKeys(id, "inventedcuetext", 1); err != nil {
		t.Fatal(err)
	}
	source, err := s.PeekMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddDreamFact(*source, "SQL is in the repository.", "inventedfactkeyword"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunJobsOnce(100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IndexEmbeddings([]int64{id}); err != nil {
		t.Fatal(err)
	}
	if len(embedder.inputs) != 3 {
		t.Fatalf("expected two job embeddings and one manual embedding, got %q", embedder.inputs)
	}
	for _, input := range embedder.inputs {
		if strings.Contains(input, "inventedcuetext") || strings.Contains(input, "inventedfactkeyword") {
			t.Errorf("search-only cue appeared in embedding: %q", input)
		}
	}
}

func TestDreamProgressAndDerivedFact(t *testing.T) {
	s := dreamTestStore(t)
	id, err := s.AddMemory(AddMemoryParams{ProjectID: "ledger", Kind: MemoryKindPattern,
		Title: "Transcript", Body: "Repository layer owns persistence.", SessionID: "session-a", TrustLevel: "tool"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AddMemory(AddMemoryParams{ProjectID: "other", Kind: MemoryKindPattern,
		Title: "Other", Body: "Unrelated."})
	if err != nil {
		t.Fatal(err)
	}
	invalid, err := s.AddMemory(AddMemoryParams{ProjectID: "ledger", Kind: MemoryKindPattern,
		Title: "Invalidated", Body: "Old note."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE memory_items SET valid_to = '2000-01-01T00:00:00Z' WHERE id = ?`, invalid); err != nil {
		t.Fatal(err)
	}
	source, err := s.GetMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	list := func(op string, version, limit int) []MemoryItem {
		t.Helper()
		items, err := s.ListDreamMemories(op, "ledger", version, limit)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	if items := list("cues", 1, 1); len(items) != 1 || items[0].ID != id {
		t.Fatalf("initial pending: %+v", items)
	}
	if err := s.MarkDreamed(id, "cues", 1, source.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if items := list("cues", 1, 0); len(items) != 0 {
		t.Fatalf("already dreamed: %+v", items)
	}
	if items := list("facts", 1, 0); len(items) != 1 {
		t.Fatalf("other op must remain pending: %+v", items)
	}
	if items := list("cues", 2, 0); len(items) != 1 {
		t.Fatalf("new prompt version must invalidate: %+v", items)
	}
	if _, err := s.db.Exec(`UPDATE memory_items SET dream_version = 0 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if items := list("cues", 1, 0); len(items) != 1 {
		t.Fatalf("older dream version must invalidate: %+v", items)
	}
	if _, err := s.db.Exec(`UPDATE memory_items SET updated_at = '2099-01-01T00:00:00.000' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if items := list("cues", 1, 0); len(items) != 1 {
		t.Fatalf("updated source must invalidate: %+v", items)
	}
	factID, created, err := s.AddDreamFact(*source, "Repository layer owns persistence.", "database storage")
	if err != nil || !created {
		t.Fatalf("first fact: created=%t err=%v", created, err)
	}
	again, created, err := s.AddDreamFact(*source, "repository layer owns persistence!", "database storage")
	if err != nil || again != factID || created {
		t.Fatalf("duplicate fact: id=%d again=%d created=%t err=%v", factID, again, created, err)
	}
	fact, err := s.GetMemory(factID)
	if err != nil {
		t.Fatal(err)
	}
	if fact.DerivedFrom == nil || *fact.DerivedFrom != id || fact.ProjectID != source.ProjectID ||
		fact.SessionID != source.SessionID || fact.Scope != source.Scope || fact.TrustLevel != source.TrustLevel ||
		fact.Kind != MemoryKindDiscovery || fact.Classification != "tactical" || fact.Source != "dream" ||
		fact.WrittenBy != "dream" || fact.DreamKeys != "database storage" {
		t.Fatalf("wrong derived fact: %+v", fact)
	}
}

func TestRecordDreamRun(t *testing.T) {
	s := dreamTestStore(t)
	now := time.Now()
	run := DreamRun{StartedAt: now, FinishedAt: now.Add(time.Second), Model: "local",
		PromptVersion: "cues=1", Ops: "cues", Processed: 2, PromptTokens: 10, CompletionTokens: 3, Errors: 1}
	if err := s.RecordDreamRun(run); err != nil {
		t.Fatal(err)
	}
	var model, ops string
	var processed, prompt, completion, failures int
	err := s.db.QueryRow(`SELECT model, ops, processed, prompt_tokens, completion_tokens, errors FROM dream_runs`).
		Scan(&model, &ops, &processed, &prompt, &completion, &failures)
	if err != nil || model != "local" || ops != "cues" || processed != 2 || prompt != 10 || completion != 3 || failures != 1 {
		t.Fatalf("run model=%s ops=%s counts=%d/%d/%d/%d err=%v", model, ops, processed, prompt, completion, failures, err)
	}
}

func TestDreamFactIndexUpgrade(t *testing.T) {
	s := dreamTestStore(t)
	if _, err := s.db.Exec(`DROP INDEX idx_dream_fact_key; DELETE FROM schema_version WHERE version = 34`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_dream_fact_key'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("index count=%d err=%v", count, err)
	}
}

func TestDreamJobsAreExplicitAndRetryable(t *testing.T) {
	s := dreamTestStore(t)
	id, err := s.AddMemory(AddMemoryParams{ProjectID: "ledger", Kind: MemoryKindPattern, Title: "Queue", Body: "Queued note."})
	if err != nil {
		t.Fatal(err)
	}
	item, err := s.GetMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueDreamJob(id, "cues"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunJobsOnce(100); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM memory_jobs WHERE memory_id = ? AND job_type = 'dream_cues'`, id).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("default worker touched dream job: status=%q err=%v", status, err)
	}
	if claimed, err := s.ClaimDreamJob(id, "cues"); err != nil || !claimed {
		t.Fatalf("claim: %t %v", claimed, err)
	}
	if claimed, err := s.ClaimDreamJob(id, "cues"); err != nil || claimed {
		t.Fatalf("duplicate claim: %t %v", claimed, err)
	}
	if err := s.FinishDreamJob(id, "cues", 1, item.UpdatedAt, sql.ErrConnDone); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.ListDreamMemories("cues", "ledger", 1, 0); err != nil || len(pending) != 1 {
		t.Fatalf("failed job not retryable: %+v %v", pending, err)
	}
	if claimed, err := s.ClaimDreamJob(id, "cues"); err != nil || !claimed {
		t.Fatalf("retry claim: %t %v", claimed, err)
	}
	if err := s.FinishDreamJob(id, "cues", 1, item.UpdatedAt, nil); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.ListDreamMemories("cues", "ledger", 1, 0); err != nil || len(pending) != 0 {
		t.Fatalf("completed job remains pending: %+v %v", pending, err)
	}
}
