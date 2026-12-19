package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/auth"
	"github.com/ashwnn/ohara/internal/store"
)

func trustRequest(t *testing.T, h http.Handler, method, path, body string, code int) string {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != code {
		t.Fatalf("%s %s: got %d %s; want %d", method, path, rec.Code, rec.Body.String(), code)
	}
	return rec.Body.String()
}

func TestTrustMemoryRoutes(t *testing.T) {
	st := newServerTestStore(t)
	a := addTestMemory(t, st, "ledger", "system")
	b := addTestMemory(t, st, "ledger", "system")
	other := addTestMemory(t, st, "foreign", "system")
	if err := st.RecordLineage(b, a, "derived_from", "revision-1"); err != nil {
		t.Fatal(err)
	}
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleWrite}, allowedProjects: []string{"ledger"}})
	h := srv.Handler()
	trustRequest(t, h, "GET", fmt.Sprintf("/memories/%d", a), "", 200)
	path := func(id int64, action string) string { return fmt.Sprintf("/api/memories/%d/%s", id, action) }
	if got := trustRequest(t, h, "POST", path(a, "verify"), `{"actor":"spoofed"}`, 200); !strings.Contains(got, `"verified_by":"test"`) {
		t.Fatalf("unexpected verification: %s", got)
	}
	if got := trustRequest(t, h, "GET", path(a, "lineage"), "", 200); !strings.Contains(got, `"parent_revision":"revision-1"`) {
		t.Fatalf("unexpected lineage: %s", got)
	}
	if got := trustRequest(t, h, "GET", path(b, "lineage")+"?project=foreign", "", 403); !strings.Contains(got, "project not allowed") {
		t.Fatalf("unexpected scope error: %s", got)
	}
	trustRequest(t, h, "GET", path(other, "lineage"), "", 403)
	trustRequest(t, h, "POST", path(other, "verify"), "", 403)
	trustRequest(t, h, "POST", path(other, "revoke"), `{"reason":"withdrawn"}`, 403)
	trustRequest(t, h, "POST", path(a, "verify"), "{", 400)
	trustRequest(t, h, "POST", path(a, "revoke"), "{}", 400)
	trustRequest(t, h, "GET", "/api/memories/bad/lineage", "", 400)
	trustRequest(t, h, "GET", path(999, "lineage"), "", 404)
	if _, err := st.Exec("UPDATE memory_items SET derived_from = ? WHERE id = ?", a, other); err != nil {
		t.Fatal(err)
	}
	trustRequest(t, h, "POST", path(a, "revoke"), `{"reason":"cross-project cascade"}`, 403)
	item, err := st.PeekMemory(a)
	if err != nil || item.Status != store.MemoryStatusActive {
		t.Fatalf("scope failure did not roll back: %+v %v", item, err)
	}
	if _, err := st.Exec("UPDATE memory_items SET derived_from = NULL WHERE id = ?", other); err != nil {
		t.Fatal(err)
	}
	if got := trustRequest(t, h, "POST", path(a, "revoke"), `{"reason":"withdrawn"}`, 200); !strings.Contains(got, fmt.Sprintf(`"cascaded_ids":[%d]`, b)) {
		t.Fatalf("unexpected cascade: %s", got)
	}
	trustRequest(t, h, "GET", fmt.Sprintf("/memories/%d", a), "", 404)
}

func TestTrustConflictAndAuditRoutes(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	role := &stubRoleAuth{roles: []auth.Role{auth.RoleWrite}, allowedProjects: []string{"ledger"}}
	srv.SetAuthenticator(role)
	h := srv.Handler()
	if got := trustRequest(t, h, "GET", "/api/conflicts", "", 200); strings.TrimSpace(got) != "[]" {
		t.Fatalf("expected no conflicts: %s", got)
	}
	for _, retries := range []int{2, 3} {
		trustRequest(t, h, "POST", "/memories", fmt.Sprintf(`{"project_id":"ledger","title":"Retry configuration","kind":"config","body":"Retries = %d"}`, retries), 201)
	}
	conflicts, err := st.ListConflicts("ledger", "open", 10)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("expected stored HTTP conflict: %+v %v", conflicts, err)
	}
	a := addTestMemory(t, st, "foreign", "system")
	b := addTestMemory(t, st, "foreign", "system")
	if err := st.AddRelation(a, b, store.RelationContradicts); err != nil {
		t.Fatal(err)
	}
	otherConflicts, err := st.DetectAndRecordConflicts("foreign", a)
	if err != nil || len(otherConflicts) != 1 {
		t.Fatalf("foreign conflicts: %+v %v", otherConflicts, err)
	}
	if got := trustRequest(t, h, "GET", "/api/conflicts?status=open", "", 200); !strings.Contains(got, "ledger") || strings.Contains(got, "foreign") {
		t.Fatalf("scoped conflicts: %s", got)
	}
	trustRequest(t, h, "GET", "/api/conflicts?project=foreign", "", 403)
	trustRequest(t, h, "GET", "/api/conflicts?status=typo", "", 400)
	trustRequest(t, h, "POST", fmt.Sprintf("/api/conflicts/%d/resolve", otherConflicts[0].ID), `{"action":"keep_both"}`, 403)
	path := fmt.Sprintf("/api/conflicts/%d/resolve", conflicts[0].ID)
	trustRequest(t, h, "POST", path, `{"action":"typo"}`, 400)
	if got := trustRequest(t, h, "POST", path, `{"action":"keep_both"}`, 200); !strings.Contains(got, `"status":"resolved"`) {
		t.Fatalf("resolve result: %s", got)
	}
	trustRequest(t, h, "GET", "/api/audit", "", 403)
	trustRequest(t, h, "GET", "/api/audit/verify", "", 403)
	role.allowedProjects = nil
	trustRequest(t, h, "GET", "/api/audit?limit=0", "", 400)
	if got := trustRequest(t, h, "GET", "/api/audit?limit=1&action=resolve_conflict", "", 200); !strings.Contains(got, "resolve_conflict") {
		t.Fatalf("audit log: %s", got)
	}
	if got := trustRequest(t, h, "GET", "/api/audit/verify", "", 200); !strings.Contains(got, `"valid":true`) {
		t.Fatalf("audit verify: %s", got)
	}
	role.roles = []auth.Role{auth.RoleRead}
	trustRequest(t, h, "GET", "/api/audit", "", 403)
	trustRequest(t, h, "POST", path, `{"action":"keep_both"}`, 403)
}
