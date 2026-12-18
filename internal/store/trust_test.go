package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func trustAdd(t *testing.T, s *Store, p AddMemoryParams) int64 {
	t.Helper()
	if p.ProjectID == "" {
		p.ProjectID = "ledger"
	}
	if p.Kind == "" {
		p.Kind = MemoryKindDecision
	}
	if p.Body == "" {
		p.Body = p.Title
	}
	id, err := s.AddMemory(p)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func trustPeek(t *testing.T, s *Store, id int64) *MemoryItem {
	t.Helper()
	m, err := s.PeekMemory(id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTrustProvenanceAndLineage(t *testing.T) {
	s := dreamTestStore(t)
	id := trustAdd(t, s, AddMemoryParams{Title: "Repository revision", Source: "tool", OriginRevision: "abc", TrustLevel: "system",
		EvidenceJSON: `{"commit":"abc","evidence":{"git_commit":"abc","file_path":"db.go"}}`})
	parent := trustPeek(t, s, id)
	var envelope struct {
		Source   map[string]any
		Evidence map[string]any
	}
	if err := json.Unmarshal([]byte(parent.EvidenceJSON), &envelope); err != nil || envelope.Source == nil ||
		envelope.Evidence["git_commit"] != "abc" || envelope.Evidence["file_path"] != "db.go" ||
		parent.SourceType != "tool" || parent.OriginRevision != "abc" || parent.TrustLevel != "tool" {
		t.Fatalf("provenance not preserved: %+v (%v)", parent, err)
	}
	graph, err := s.GetLineage(id)
	if err != nil || len(graph.Edges) != 0 {
		t.Fatalf("initial lineage: %+v, %v", graph, err)
	}
	child, _, err := s.AddDreamFact(*parent, "Repository revisions identify a transaction", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordLineage(child, id, "derived_from", "new"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordLineage(child, child, "derived_from", ""); err == nil {
		t.Fatal("self-lineage accepted")
	}
	graph, err = s.GetLineage(child)
	if err != nil || len(graph.Edges) != 1 || graph.Edges[0].ParentRevision != parent.UpdatedAt ||
		graph.Edges[0].ParentID != id || trustPeek(t, s, child).TrustLevel != "tool" {
		t.Fatalf("incorrect derived lineage or trust: %+v, %v", graph, err)
	}
}

func TestTrustMigration35LegacyAudit(t *testing.T) {
	s := dreamTestStore(t)
	if _, err := s.db.Exec(`DROP INDEX idx_audit_seq;
		ALTER TABLE audit_log DROP COLUMN seq;
		ALTER TABLE audit_log DROP COLUMN prev_hash;
		ALTER TABLE audit_log DROP COLUMN entry_hash;
		ALTER TABLE audit_log DROP COLUMN reason;
		INSERT INTO audit_log (obs_id, action) VALUES ('legacy', 'create');
		DELETE FROM schema_version WHERE version = 35;`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM schema_version WHERE version = 35"); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	trustAdd(t, s, AddMemoryParams{Title: "Chained audit"})
	result, err := s.VerifyAuditLog()
	if err != nil || !result.Valid || result.LegacyEntries != 1 || result.CheckedEntries != 1 {
		t.Fatalf("audit after v35 migration: %+v, %v", result, err)
	}
}

func TestTrustQuarantineAndPromotion(t *testing.T) {
	s := dreamTestStore(t)
	for rank, level := range []string{"untrusted", "tool", "agent", "user", "system"} {
		if TrustRank(level) != rank {
			t.Fatalf("wrong rank for %s", level)
		}
	}
	const marker = "quarantinecobalt"
	id := trustAdd(t, s, AddMemoryParams{Title: marker, Source: "external", TrustLevel: "system"})
	for _, task := range []string{"", marker} {
		for _, include := range []bool{false, true} {
			p := PackParams{ProjectID: "ledger", Task: task, IncludeUntrusted: include}
			pack, err := s.BuildPack(p)
			if err != nil {
				t.Fatal(err)
			}
			prime, _, err := s.BuildPrime(p, "md", false)
			if err != nil || strings.Contains(pack.Pack, marker) != include || strings.Contains(prime, marker) != include {
				t.Fatalf("include=%v task=%q pack=%q prime=%q err=%v", include, task, pack.Pack, prime, err)
			}
		}
	}
	search := func(want int) {
		t.Helper()
		items, err := s.SearchMemories(marker, "ledger", "", "", "", "", 10, "", SearchOptions{MinTrustLevel: "agent"})
		if err != nil || len(items) != want {
			t.Fatalf("trust-filtered search: %+v, %v", items, err)
		}
	}
	search(0)
	if err := s.PromoteMemoryTrust(id, "user", "", ""); err == nil {
		t.Fatal("promotion without actor and reason succeeded")
	}
	if err := s.PromoteMemoryTrust(id, "user", "reviewer", "checked source"); err != nil {
		t.Fatal(err)
	}
	search(1)
}

func TestTrustConflictResolution(t *testing.T) {
	for _, action := range []string{"supersede", "invalidate", "merge", "coexist", "suppress", "keep_both"} {
		t.Run(action, func(t *testing.T) {
			s := dreamTestStore(t)
			a := trustAdd(t, s, AddMemoryParams{Title: "Retry threshold", Body: "Retries = 2"})
			if rows, err := s.DetectAndRecordConflicts("ledger", a); err != nil || len(rows) != 0 {
				t.Fatalf("unexpected initial conflicts: %+v, %v", rows, err)
			}
			b := trustAdd(t, s, AddMemoryParams{Title: "Retry threshold", Body: "Retries = 3"})
			rows, err := s.DetectAndRecordConflicts("ledger", b)
			if err != nil || len(rows) != 1 || rows[0].ConflictType != "value_divergence" {
				t.Fatalf("conflicts: %+v, %v", rows, err)
			}
			if err := s.AddRelation(a, b, "contradicts"); err != nil {
				t.Fatal(err)
			}
			req := ResolveConflictRequest{ConflictID: rows[0].ID, WinningMemoryID: b, Action: action,
				Actor: "reviewer", Reason: "Next release policy", MergedBody: "Retries = 4"}
			if _, err := s.db.Exec(`CREATE TRIGGER reject_conflict_audit BEFORE INSERT ON audit_log
				WHEN NEW.action = 'resolve_conflict' BEGIN SELECT RAISE(ABORT, 'audit blocked'); END`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ResolveConflict(req); err == nil || !strings.Contains(err.Error(), "audit blocked") {
				t.Fatalf("expected audit error: %v", err)
			}
			open, err := s.ListConflicts("ledger", "open", 10)
			if err != nil || len(open) != 1 || trustPeek(t, s, a).SupersededBy != nil {
				t.Fatalf("partial conflict resolution: %+v, %v", open, err)
			}
			var count int
			if err := s.db.QueryRow("SELECT count(*) FROM memory_relations WHERE relation = 'contradicts'").Scan(&count); err != nil || count != 1 {
				t.Fatalf("relation was not rolled back: %d, %v", count, err)
			}
			if _, err := s.db.Exec("DROP TRIGGER reject_conflict_audit"); err != nil {
				t.Fatal(err)
			}
			resolved, err := s.ResolveConflict(req)
			if err != nil || resolved.Status != "resolved" || resolved.ResolutionAction != action {
				t.Fatalf("resolve: %+v, %v", resolved, err)
			}
			loser := trustPeek(t, s, a)
			switch action {
			case "supersede", "invalidate", "merge":
				if loser.SupersededBy == nil || resolved.WinningMemoryID == nil ||
					*loser.SupersededBy != *resolved.WinningMemoryID || loser.ValidTo == nil || loser.SupersededAt == nil {
					t.Fatalf("replacement not applied: %+v", loser)
				}
			default:
				if loser.SupersededBy != nil || resolved.WinningMemoryID != nil {
					t.Fatalf("non-destructive resolution replaced memory: %+v", resolved)
				}
			}
		})
	}
}

func TestTrustConflictDetection(t *testing.T) {
	s := dreamTestStore(t)
	a := trustAdd(t, s, AddMemoryParams{Title: "Webhook policy", Body: "Webhooks are signed."})
	b := trustAdd(t, s, AddMemoryParams{Title: "Webhook policy", Body: "Webhooks are not signed."})
	c := trustAdd(t, s, AddMemoryParams{Title: "Custom routing", Kind: MemoryKindPattern, Domain: "routing"})
	d := trustAdd(t, s, AddMemoryParams{ProjectID: "other", Title: "Webhook policy", Body: "Webhooks are not signed."})
	for _, id := range []int64{c, d} {
		if err := s.AddRelation(a, id, RelationContradicts); err != nil {
			t.Fatal(err)
		}
	}
	results, err := s.DetectAndRecordConflicts("ledger", a)
	if err != nil || len(results) != 2 || results[0].MemoryBID != b || results[0].ConflictType != "opposing_polarity" ||
		results[1].MemoryBID != c || results[1].ConflictType != "explicit_contradiction" {
		t.Fatalf("conflict detection: %+v, %v", results, err)
	}
	if _, err := s.DetectAndRecordConflicts("other", a); err == nil {
		t.Fatal("accepted conflict anchor from outside project")
	}
}

func TestTrustGraphIsolationAndVerification(t *testing.T) {
	s := dreamTestStore(t)
	local := trustAdd(t, s, AddMemoryParams{Title: "localcobalt"})
	other := trustAdd(t, s, AddMemoryParams{ProjectID: "other", Title: "foreigncobalt"})
	global := trustAdd(t, s, AddMemoryParams{Scope: MemoryScopeGlobal, Title: "globalcobalt"})
	expired := trustAdd(t, s, AddMemoryParams{Title: "expiredcobalt", ExpiresAt: "2000-01-01"})
	entity, err := s.UpsertEntity("repository", "component", "ledger")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{local, other, expired} {
		if err := s.LinkMemoryEntity(id, entity); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.GetMemoryScoped(other, "ledger"); err == nil {
		t.Fatal("scoped read leaked another project")
	}
	if _, err := s.GetMemoryScoped(global, "other"); err != nil {
		t.Fatal(err)
	}
	graph := func(want int) {
		t.Helper()
		items, err := s.GraphContext("ledger", "repository", 10)
		if err != nil || len(items) != want || (want > 0 && items[0].ID != local) {
			t.Fatalf("unexpected graph results: %+v, %v", items, err)
		}
	}
	graph(1)
	p := PackParams{ProjectID: "ledger", ExcludeGlobal: true}
	pack, err := s.BuildPack(p)
	if err != nil {
		t.Fatal(err)
	}
	prime, _, err := s.BuildPrime(p, "md", false)
	if err != nil || strings.Contains(pack.Pack+prime, "globalcobalt") || !strings.Contains(pack.Pack, "localcobalt") {
		t.Fatalf("strict isolation: pack=%q prime=%q, %v", pack.Pack, prime, err)
	}
	for _, actor := range []string{"reviewer-one", "reviewer-two"} {
		if err := s.VerifyMemory(local, actor, "reviewed source"); err != nil {
			t.Fatal(err)
		}
		item := trustPeek(t, s, local)
		if item.VerifiedBy != actor || item.VerifiedAt == "" {
			t.Fatalf("verification fields not updated: %+v", item)
		}
	}
	verified, err := s.GetAuditLog(AuditLogFilter{Action: "verify"})
	if err != nil || len(verified) != 2 || verified[1].ActorID != "reviewer-two" || verified[1].Reason != "reviewed source" {
		t.Fatalf("verification audit: %+v, %v", verified, err)
	}
	if err := s.InvalidateMemory(local, "source changed"); err != nil {
		t.Fatal(err)
	}
	graph(0)
}

func TestTrustTransitiveRevocation(t *testing.T) {
	s := dreamTestStore(t)
	root := trustAdd(t, s, AddMemoryParams{Title: "cascadecobalt root"})
	child := trustAdd(t, s, AddMemoryParams{Title: "cascadecobalt child"})
	grandchild := trustAdd(t, s, AddMemoryParams{Title: "cascadecobalt grandchild", derivedFrom: &child})
	leaf := trustAdd(t, s, AddMemoryParams{Title: "cascadecobalt leaf", ConsolidatedFrom: fmt.Sprint(grandchild)})
	if err := s.RecordLineage(child, root, "derived_from", "original"); err != nil {
		t.Fatal(err)
	}
	// Remove automatically recorded edges to exercise the two legacy columns.
	if _, err := s.db.Exec("DELETE FROM memory_lineage WHERE child_id IN (?, ?)", grandchild, leaf); err != nil {
		t.Fatal(err)
	}
	entity, err := s.UpsertEntity("cascade", "component", "ledger")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.LinkMemoryEntity(root, entity); err != nil {
		t.Fatal(err)
	}
	req := RevokeRequest{MemoryID: root, Cascade: true, Actor: "reviewer", Reason: "source withdrawn"}
	result, err := s.RevokeMemory(req)
	if err != nil || !reflect.DeepEqual(result.CascadedIDs, []int64{child, grandchild, leaf}) {
		t.Fatalf("cascade: %+v, %v", result, err)
	}
	for _, id := range []int64{root, child, grandchild, leaf} {
		m := trustPeek(t, s, id)
		if m.Status != MemoryStatusRevoked || m.RevokedBy != req.Actor || m.RevocationReason != req.Reason || m.RevokedAt == "" || m.ValidTo == nil {
			t.Fatalf("incomplete revocation: %+v", m)
		}
	}
	if rows, err := s.SearchMemories("cascadecobalt", "ledger", "", "", "", MemoryStatusRevoked, 10, ""); err != nil || len(rows) != 0 {
		t.Fatalf("search returned revoked rows: %+v, %v", rows, err)
	}
	if ids, err := s.ListDreamSourceIDs("ledger"); err != nil || len(ids) != 0 {
		t.Fatalf("dream returned revoked rows: %+v, %v", ids, err)
	}
	if rows, err := s.GetMemories("ledger", "", "", MemoryStatusRevoked, 10); err != nil || len(rows) != 0 {
		t.Fatalf("list returned revoked rows: %+v, %v", rows, err)
	}
	if rows, err := s.GraphContext("ledger", "cascade", 10); err != nil || len(rows) != 0 {
		t.Fatalf("graph returned revoked rows: %+v, %v", rows, err)
	}
	p := PackParams{ProjectID: "ledger", Task: "cascadecobalt", IncludeUntrusted: true}
	if pack, err := s.BuildPack(p); err != nil || pack.ItemCount != 0 {
		t.Fatalf("pack included revoked rows: %+v, %v", pack, err)
	}
	if _, prime, err := s.BuildPrime(p, "md", false); err != nil || prime.ItemCount != 0 {
		t.Fatalf("prime included revoked rows: %+v, %v", prime, err)
	}
	if err := s.VerifyMemory(root, req.Actor, req.Reason); err == nil {
		t.Fatal("verified revoked memory")
	}
}

func TestTrustAuditChain(t *testing.T) {
	s := dreamTestStore(t)
	check := func(want bool, n int) {
		t.Helper()
		info, err := s.VerifyAuditLog()
		if err != nil || info.Valid != want || info.CheckedEntries != n {
			t.Fatalf("audit chain: %+v, %v", info, err)
		}
	}
	check(true, 0)
	a := trustAdd(t, s, AddMemoryParams{Title: "Original"})
	b := trustAdd(t, s, AddMemoryParams{Title: "Related"})
	body := "Reviewed record"
	if _, err := s.UpdateMemory(b, UpdateMemoryParams{Body: &body, Reason: "clarification"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddRelation(a, b, "references"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveRelation(a, b, "references"); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetMemory(a, "obsolete record", "reviewer"); err != nil {
		t.Fatal(err)
	}
	check(true, 6)
	entries, err := s.GetAuditLog(AuditLogFilter{ObsID: fmt.Sprintf("mem-%d", a), AfterSeq: 1})
	if err != nil || len(entries) != 1 || entries[0].Reason != "obsolete record" || entries[0].Seq != 6 {
		t.Fatalf("audit filter: %+v, %v", entries, err)
	}
	if _, err := s.db.Exec("UPDATE audit_log SET reason = 'tampered' WHERE seq = 2"); err != nil {
		t.Fatal(err)
	}
	check(false, 1)
}
