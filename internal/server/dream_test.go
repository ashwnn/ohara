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

func TestHTTPDreamCuesAreSearchOnly(t *testing.T) {
	s := newServerTestStore(t)
	id, err := s.AddMemory(store.AddMemoryParams{ProjectID: "ledger", Kind: store.MemoryKindDecision,
		Title: "Storage boundary", Body: "Keep SQL in the repository package.",
		TrustLevel: "tool", AppliesToJSON: `{"path":"internal/repository.go"}`})
	if err != nil {
		t.Fatal(err)
	}
	const cue = "persistencesentinel"
	if err := s.SetDreamKeys(id, cue, 1); err != nil {
		t.Fatal(err)
	}
	h := New(s, 0).Handler()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/memories?project_id=ledger", ""},
		{"GET", fmt.Sprintf("/memories/%d", id), ""},
		{"GET", fmt.Sprintf("/memories/%d/timeline", id), ""},
		{"GET", "/memories/search?project_id=ledger&q=" + cue, ""},
		{"GET", "/files/history?project=ledger&path=internal/repository.go", ""},
		{"POST", "/files/context", `{"project":"ledger","path":"internal/repository.go"}`},
		{"POST", "/pack", `{"project_id":"ledger","task":"persistencesentinel"}`},
	} {
		for _, lowTrust := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s %s lowTrust=%t", tc.method, tc.path, lowTrust), func(t *testing.T) {
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				if lowTrust {
					req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{Roles: []auth.Role{auth.RoleRead}}))
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				body := rec.Body.String()
				if rec.Code != http.StatusOK || !strings.Contains(body, "Storage boundary") {
					t.Fatalf("status=%d body=%s", rec.Code, body)
				}
				if strings.Contains(body, cue) || strings.Contains(body, `"dream_keys"`) {
					t.Fatalf("search-only cue leaked: %s", body)
				}
			})
		}
	}
}
