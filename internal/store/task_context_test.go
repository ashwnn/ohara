package store

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/token"
)

func taskParams(t *testing.T, p PackParams, task string) PackParams {
	t.Helper()
	p.Task = task
	return p
}

func TestTaskPackExplanationDoesNotChangeSelection(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	for _, title := range []string{"webhook retry", "design palette"} {
		if _, err := s.AddMemory(AddMemoryParams{
			ProjectID: "parity", Kind: MemoryKindDecision, Title: title, Body: title,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		task string
		want int
	}{{"webhook retry", 1}, {"unrelated topic", 0}} {
		params := PackParams{ProjectID: "parity", Task: tc.task, ExcludeGlobal: true}
		plain, err := s.BuildPack(params)
		if err != nil {
			t.Fatal(err)
		}
		params.Explain = true
		explained, err := s.BuildPack(params)
		if err != nil {
			t.Fatal(err)
		}
		if plain.ItemCount != tc.want || plain.Pack != explained.Pack || plain.Truncated != explained.Truncated || plain.TokenCount != explained.TokenCount {
			t.Fatalf("task %q changed selection: plain=%+v explained=%+v", tc.task, plain, explained)
		}
		if len(plain.Explain) != 0 || len(explained.Explain) != 2 {
			t.Fatalf("task %q lost explanation rows: plain=%+v explained=%+v", tc.task, plain.Explain, explained.Explain)
		}
	}
}

func TestTaskContextSelectionAndSafety(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	add := func(title, body, classification, session, trust string) int64 {
		t.Helper()
		id, err := s.AddMemory(AddMemoryParams{
			ProjectID: "task-context", Scope: MemoryScopeProject, Kind: MemoryKindDecision,
			Title: title, Body: body, Classification: classification, SessionID: session, TrustLevel: trust,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	webhook := add("webhook retry backoff with jitter", "reliable delivery", "tactical", "", "tool")
	other := add("frontend button color tokens", "visual palette", "tactical", "", "tool")
	params := taskParams(t, PackParams{ProjectID: "task-context", Explain: true}, "implement durable webhook retries")
	initial, err := s.BuildPack(params)
	if err != nil || len(initial.Explain) != 2 {
		t.Fatalf("initial pack: %+v, %v", initial, err)
	}
	largest := 0
	for _, row := range initial.Explain {
		if row.TokenEstimate > largest {
			largest = row.TokenEstimate
		}
	}
	params.BudgetTokens = 20 + largest
	small, err := s.BuildPack(params)
	if err != nil {
		t.Fatal(err)
	}
	if small.ItemCount != 1 || small.MemoryItems[0].ID != webhook {
		t.Fatalf("task selection: %+v", small)
	}
	foundReason := false
	for _, row := range small.Explain {
		if row.MemoryID == webhook && row.Included && strings.Contains(row.Reason, "matched task (rank 1)") {
			foundReason = true
		}
	}
	if !foundReason {
		t.Errorf("missing task rank in explanation: %+v", small.Explain)
	}

	foundational := add("storage architecture", "stable database", "foundational", "", "tool")
	episode := add("webhook episode", "session-only webhook", "observational", "session-a", "tool")
	private := add("webhook private", "private webhook content", "tactical", "", "user")
	add("webhook redacted", strings.Repeat("public ", 40)+"HIDDEN-SUFFIX", "tactical", "", "untrusted")
	var accessBefore, usageBefore, auditBefore int
	var lastBefore string
	if err := s.db.QueryRow(`SELECT access_count, coalesce(last_accessed, '') FROM memory_items WHERE id = ?`, webhook).Scan(&accessBefore, &lastBefore); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM memory_usage").Scan(&usageBefore); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM audit_log").Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}
	params.BudgetTokens = 800
	params.SessionID = "session-b"
	params.LowTrust = true
	pack, err := s.BuildPack(params)
	if err != nil {
		t.Fatal(err)
	}
	scores := map[int64]float64{}
	for _, row := range pack.Explain {
		scores[row.MemoryID] = row.ScoreComponents["task_relevance"]
		if row.MemoryID == episode && row.Included {
			t.Error("included another session's episode")
		}
		if row.MemoryID == private {
			t.Error("private memory exposed in explain")
		}
	}
	if scores[webhook] <= 0 || scores[other] != -0.06 || scores[foundational] != 0 {
		t.Errorf("task scores: %+v", scores)
	}
	if strings.Contains(pack.Pack, "session-only") || strings.Contains(pack.Pack, "private") || strings.Contains(pack.Pack, "HIDDEN-SUFFIX") {
		t.Errorf("pack leaked protected content: %s", pack.Pack)
	}
	var accessAfter, usageAfter, auditAfter int
	var lastAfter string
	if err := s.db.QueryRow(`SELECT access_count, coalesce(last_accessed, '') FROM memory_items WHERE id = ?`, webhook).Scan(&accessAfter, &lastAfter); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM memory_usage").Scan(&usageAfter); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM audit_log").Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if accessBefore != accessAfter || lastBefore != lastAfter || usageBefore != usageAfter || auditBefore != auditAfter {
		t.Errorf("task search changed usage/audit: access %d/%d last %q/%q usage %d/%d audit %d/%d",
			accessBefore, accessAfter, lastBefore, lastAfter, usageBefore, usageAfter, auditBefore, auditAfter)
	}
}

func TestTaskPrimeRenderedCountsAndExplanations(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	if _, err := s.AddMemory(AddMemoryParams{
		ProjectID: "task-prime", Scope: MemoryScopeProject, Kind: MemoryKindDecision,
		Title: "webhook delivery", Body: "retry failed webhooks", Classification: "tactical",
	}); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"md", "json", "xml"} {
		t.Run(format, func(t *testing.T) {
			params := taskParams(t, PackParams{ProjectID: "task-prime", Explain: true}, "webhook")
			text, result, err := s.BuildPrime(params, format, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := token.Count(text); result.TokenCount != got {
				t.Errorf("rendered token count = %d, want %d", result.TokenCount, got)
			}
			switch format {
			case "md":
				footer := strings.LastIndex(text, "\n*")
				if footer < 0 || !strings.Contains(text, fmt.Sprintf("*%d tokens |", token.Count(text[:footer]))) {
					t.Errorf("footer count: %s", text)
				}
				if !strings.Contains(text, "[why:") || !strings.Contains(text, "task_relevance") {
					t.Errorf("missing explanation: %s", text)
				}
				start := strings.Index(text, "[why:")
				if start >= 0 {
					end := strings.Index(text[start:], "]")
					if end < 0 {
						t.Fatalf("unclosed explanation: %s", text)
					}
					why := text[start : start+end]
					if len(strings.Split(why, ", ")) > 3 || strings.Contains(why, "base_retrieval_score") || strings.Contains(why, "final_score") {
						t.Errorf("incorrect explanation components: %s", why)
					}
				}
			case "json":
				var data struct {
					Sections []struct {
						Items []struct {
							Why map[string]float64 `json:"why"`
						} `json:"items"`
					} `json:"sections"`
				}
				if err := json.Unmarshal([]byte(text), &data); err != nil || len(data.Sections) == 0 || len(data.Sections[0].Items) == 0 || data.Sections[0].Items[0].Why["task_relevance"] <= 0 {
					t.Errorf("json explanation: %s, %v", text, err)
				}
				if len(data.Sections) > 0 && len(data.Sections[0].Items) > 0 {
					for key, value := range data.Sections[0].Items[0].Why {
						if key == "final_score" || value == 0 {
							t.Errorf("unexpected JSON component %q=%v", key, value)
						}
					}
				}
			case "xml":
				var data struct{ XMLName xml.Name }
				if err := xml.Unmarshal([]byte(text), &data); err != nil || !strings.Contains(text, `why="`) || !strings.Contains(text, "task_relevance") {
					t.Errorf("xml explanation: %s, %v", text, err)
				}
			}
			params.Explain = false
			text, _, err = s.BuildPrime(params, format, false)
			if err != nil || strings.Contains(text, `"why"`) || strings.Contains(text, `why="`) || strings.Contains(text, "[why:") {
				t.Errorf("unexpected explanation: %s, %v", text, err)
			}
		})
	}
}

func TestDerivedFactContextProvenance(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	sourceID, err := s.AddMemory(AddMemoryParams{ProjectID: "ledger", Kind: MemoryKindDecision,
		Title: "Source decision", Body: "Repository owns storage."})
	if err != nil {
		t.Fatal(err)
	}
	source, err := s.PeekMemory(sourceID)
	if err != nil {
		t.Fatal(err)
	}
	factID, _, err := s.AddDreamFact(*source, "Repository owns storage.", "")
	if err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("(derived from #%d)", sourceID)
	pack, err := s.BuildPack(PackParams{ProjectID: "ledger", BudgetTokens: 800})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pack.Pack, marker) {
		t.Errorf("pack missing provenance: %+v", pack)
	}
	packJSON, err := json.Marshal(pack)
	if err != nil || !strings.Contains(string(packJSON), fmt.Sprintf(`"derived_from":%d`, sourceID)) {
		t.Fatalf("pack JSON=%s err=%v", packJSON, err)
	}
	fact, err := s.PeekMemory(factID)
	if err != nil {
		t.Fatal(err)
	}
	if got := formatMemorySectionWithBody(*fact, "Repository"); !strings.Contains(got, marker) {
		t.Errorf("truncated pack missing provenance: %s", got)
	}
	for _, format := range []string{"md", "json", "xml"} {
		t.Run(format, func(t *testing.T) {
			text, _, err := s.BuildPrime(PackParams{ProjectID: "ledger", BudgetTokens: 800}, format, false)
			if err != nil {
				t.Fatal(err)
			}
			switch format {
			case "md":
				if !strings.Contains(text, marker) {
					t.Fatalf("missing provenance: %s", text)
				}
			case "json":
				var result struct {
					Sections []struct {
						Items []struct {
							ID          int64  `json:"id"`
							DerivedFrom *int64 `json:"derived_from"`
						} `json:"items"`
					} `json:"sections"`
				}
				if err := json.Unmarshal([]byte(text), &result); err != nil {
					t.Fatal(err)
				}
				found := false
				for _, section := range result.Sections {
					for _, item := range section.Items {
						if item.ID == factID {
							found = item.DerivedFrom != nil && *item.DerivedFrom == sourceID
						}
					}
				}
				if !found {
					t.Fatalf("missing JSON provenance: %s", text)
				}
			case "xml":
				var result struct {
					Sections []struct {
						Items []struct {
							ID          int64  `xml:"id,attr"`
							DerivedFrom *int64 `xml:"derived_from,attr"`
						} `xml:"memory"`
					} `xml:"section"`
				}
				if err := xml.Unmarshal([]byte(text), &result); err != nil {
					t.Fatal(err)
				}
				found := false
				for _, section := range result.Sections {
					for _, item := range section.Items {
						if item.ID == factID {
							found = item.DerivedFrom != nil && *item.DerivedFrom == sourceID
						}
					}
				}
				if !found {
					t.Fatalf("missing XML provenance: %s", text)
				}
			}
		})
	}
}

func TestTaskCandidatePassFindsOlderTacticalMemory(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	seeds := []BulkSeedMemoryParams{{
		ProjectID: "task-pool", Kind: MemoryKindPattern, Title: "webhook resilience",
		Body: "retry webhook delivery",
	}}
	for i := 0; i < 150; i++ {
		seeds = append(seeds, BulkSeedMemoryParams{
			ProjectID: "task-pool", Kind: MemoryKindPattern, Title: fmt.Sprintf("new pattern %d", i), Body: "other",
		})
	}
	ids, err := s.BulkSeedMemories(seeds)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE memory_items SET updated_at = '2020-01-01T00:00:00' WHERE id = ?", ids[0]); err != nil {
		t.Fatal(err)
	}
	pack, err := s.BuildPack(taskParams(t, PackParams{ProjectID: "task-pool", Explain: true}, "webhook"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pack.Pack, "webhook resilience") {
		t.Errorf("task search did not recover old matching item: %s", pack.Pack)
	}
}

func TestTaskCandidatePassFiltersGraphExpansion(t *testing.T) {
	s := newTestStore(t)
	s.cfg.RetrievalMode = "fts5"
	s.cfg.PPRRerank = true
	add := func(project, title, kind string) int64 {
		t.Helper()
		id, err := s.AddMemory(AddMemoryParams{ProjectID: project, Scope: MemoryScopeProject, Kind: kind,
			Title: title, Body: "content", Classification: "tactical"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	seed := add("task-secure", "webhook one", MemoryKindDecision)
	add("task-secure", "webhook two", MemoryKindDecision)
	foreign := add("another-project", "foreign secret", MemoryKindDecision)
	archived := add("task-secure", "archived secret", MemoryKindDecision)
	expired := add("task-secure", "expired secret", MemoryKindDecision)
	wrongKind := add("task-secure", "wrong kind", MemoryKindPattern)
	for _, id := range []int64{foreign, archived, expired, wrongKind} {
		if err := s.AddRelation(seed, id, RelationRelatedTo); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec("UPDATE memory_items SET status = 'archived' WHERE id = ?", archived); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE memory_items SET expires_at = '2020-01-01' WHERE id = ?", expired); err != nil {
		t.Fatal(err)
	}
	raw, err := s.SearchMemories("webhook", "task-secure", "", "", "", MemoryStatusActive, 40, "")
	if err != nil {
		t.Fatal(err)
	}
	expanded := false
	for _, item := range raw {
		if item.ID == foreign || item.ID == archived || item.ID == expired {
			t.Errorf("ineligible graph neighbor %d", item.ID)
		}
		expanded = expanded || item.ID == wrongKind
	}
	if !expanded {
		t.Fatal("expected the active in-project neighbor before filtering by kind")
	}
	pack, err := s.BuildPack(taskParams(t, PackParams{ProjectID: "task-secure", Kinds: []string{MemoryKindDecision}, Explain: true}, "webhook"))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range pack.Explain {
		if row.MemoryID == foreign || row.MemoryID == archived || row.MemoryID == expired || row.MemoryID == wrongKind {
			t.Errorf("task pass included invalid graph neighbor: %+v", row)
		}
	}
}
