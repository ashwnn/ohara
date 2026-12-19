package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ashwnn/ohara/internal/auth"
	"github.com/ashwnn/ohara/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func invokeTrust(t *testing.T, ctx context.Context, handler server.ToolHandlerFunc, args map[string]any, wantError bool) string {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Arguments = args
	res, err := handler(ctx, req)
	if err != nil || res == nil || res.IsError != wantError {
		t.Fatalf("args=%#v result=%+v err=%v; want tool error=%v", args, res, err, wantError)
	}
	if len(res.Content) == 0 {
		t.Fatal("empty result")
	}
	return res.Content[0].(mcp.TextContent).Text
}

func TestMCPTrustTools(t *testing.T) {
	s := newMCPTestStore(t)
	id := createTestMemoryWithProject(t, s, "ledger")
	child := createTestMemoryWithProject(t, s, "ledger")
	other := createTestMemoryWithProject(t, s, "foreign")
	if err := s.RecordLineage(child, id, "derived_from", "r1"); err != nil {
		t.Fatal(err)
	}
	ctx := auth.ContextWithClaims(context.Background(), &auth.Claims{
		Subject: "reviewer", Roles: []auth.Role{auth.RoleWrite}, AllowedProjects: []string{"ledger"},
	})
	idArgs := map[string]any{"id": float64(id), "actor": "spoofed"}
	if got := invokeTrust(t, ctx, handleVerify(s), idArgs, false); !strings.Contains(got, `"verified_by":"reviewer"`) {
		t.Fatalf("verify result: %s", got)
	}
	if got := invokeTrust(t, ctx, handleLineage(s), idArgs, false); !strings.Contains(got, `"parent_revision":"r1"`) {
		t.Fatalf("lineage result: %s", got)
	}
	for _, handler := range []server.ToolHandlerFunc{handleVerify(s), handleLineage(s), handleRevoke(s)} {
		invokeTrust(t, ctx, handler, map[string]any{"id": float64(other), "reason": "reviewed"}, true)
		invokeTrust(t, ctx, handler, map[string]any{}, true)
	}
	idArgs["reason"] = "withdrawn"
	if got := invokeTrust(t, ctx, handleRevoke(s), idArgs, false); !strings.Contains(got, fmt.Sprintf(`"cascaded_ids":[%d]`, child)) {
		t.Fatalf("revoke result: %s", got)
	}
	invokeTrust(t, ctx, handleAuditVerify(s), nil, true)
	if got := invokeTrust(t, context.Background(), handleAuditVerify(s), map[string]any{"limit": float64(1)}, false); !strings.Contains(got, `"action":"revoke"`) {
		t.Fatalf("audit result: %s", got)
	}
	reader := auth.ContextWithClaims(context.Background(), &auth.Claims{Roles: []auth.Role{auth.RoleRead}})
	invokeTrust(t, reader, wrapToolHandler("mem_revoke", handleRevoke(s)), idArgs, true)
	invokeTrust(t, reader, handleAuditVerify(s), map[string]any{"include_recent": true}, true)
	invokeTrust(t, reader, handleAuditVerify(s), nil, false)
}

func TestCompatFetchHidesRevokedContent(t *testing.T) {
	s := newMCPTestStore(t)
	id, err := s.AddMemory(store.AddMemoryParams{ProjectID: "ledger", Kind: store.MemoryKindDecision,
		Title: "Withdrawn policy", Body: "Policy text", TrustLevel: "tool"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.ContextWithClaims(context.Background(), &auth.Claims{Roles: []auth.Role{auth.RoleRead}})
	var req mcp.CallToolRequest
	req.Params.Arguments = map[string]any{"id": float64(id)}
	fetch := handleCompatFetch(s, MCPConfig{})
	if got, err := fetch(ctx, req); err != nil || got == nil || got.IsError || got.StructuredContent == nil {
		t.Fatalf("active policy fetch: %+v, %v", got, err)
	}
	if _, err := s.RevokeMemory(store.RevokeRequest{MemoryID: id, Actor: "reviewer", Reason: "withdrawn"}); err != nil {
		t.Fatal(err)
	}
	invokeTrust(t, ctx, fetch, req.GetArguments(), true)
}

func TestMCPTrustConflicts(t *testing.T) {
	s := newMCPTestStore(t)
	a := createTestMemoryWithProject(t, s, "ledger")
	b := createTestMemoryWithProject(t, s, "ledger")
	ctx := context.Background()
	args := map[string]any{"project": "ledger", "status": "open"}
	if got := invokeTrust(t, ctx, handleConflicts(s), args, false); !strings.Contains(got, `"conflicts":[]`) {
		t.Fatalf("empty conflicts: %s", got)
	}
	different := auth.ContextWithClaims(ctx, &auth.Claims{Roles: []auth.Role{auth.RoleWrite}, AllowedProjects: []string{"elsewhere"}})
	invokeTrust(t, different, handleConflicts(s), args, true)
	if err := s.AddRelation(a, b, store.RelationContradicts); err != nil {
		t.Fatal(err)
	}
	conflicts, err := s.DetectAndRecordConflicts("ledger", a)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("conflicts=%+v err=%v", conflicts, err)
	}
	resolve := map[string]any{"conflict_id": float64(conflicts[0].ID), "action": "supersede", "winning_memory_id": float64(b)}
	invokeTrust(t, different, handleResolveConflict(s), resolve, true)
	invokeTrust(t, ctx, handleResolveConflict(s), resolve, false)
	invokeTrust(t, ctx, handleResolveConflict(s), resolve, true)
	c := createTestMemoryWithProject(t, s, "ledger")
	if got := invokeTrust(t, ctx, handleResolveConflict(s), map[string]any{"obs_id_a": float64(b), "obs_id_b": float64(c), "action": "add"}, false); !strings.Contains(got, "coexist") {
		t.Fatalf("legacy result: %s", got)
	}
}

func TestMCPTrustRetrievalOptions(t *testing.T) {
	s := newMCPTestStore(t)
	ctx := context.Background()
	cfg := MCPConfig{DefaultProject: "ledger"}
	activity := NewSessionActivity(0)
	save := map[string]any{"type": "decision", "title": "cobaltquarantine", "content": "cobaltquarantine", "source_type": "external"}
	invokeTrust(t, ctx, handleSave(s, cfg, activity), save, false)
	search := map[string]any{"query": "cobaltquarantine", "min_trust_level": "tool"}
	if got := invokeTrust(t, ctx, handleSearch(s, cfg, activity), search, false); !strings.Contains(got, "No memories found") {
		t.Fatalf("search ignored trust filter: %s", got)
	}
	pack := map[string]any{"project_id": "ledger", "task": "cobaltquarantine"}
	if got := invokeTrust(t, ctx, handlePack(s), pack, false); strings.Contains(got, "cobaltquarantine") {
		t.Fatalf("pack included quarantined memory: %s", got)
	}
	pack["include_untrusted"] = true
	if got := invokeTrust(t, ctx, handlePack(s), pack, false); !strings.Contains(got, "cobaltquarantine") {
		t.Fatalf("pack ignored opt-in: %s", got)
	}
	if _, err := s.AddMemory(store.AddMemoryParams{ProjectID: "other", Scope: store.MemoryScopeGlobal,
		Kind: store.MemoryKindDecision, Title: "globalcobalt", Body: "globalcobalt"}); err != nil {
		t.Fatal(err)
	}
	pack["task"], pack["exclude_global"] = "globalcobalt", true
	if got := invokeTrust(t, ctx, handlePack(s), pack, false); strings.Contains(got, "globalcobalt") {
		t.Fatalf("strict pack included global memory: %s", got)
	}
	restricted := auth.ContextWithClaims(ctx, &auth.Claims{AllowedProjects: []string{"other"}})
	invokeTrust(t, restricted, handleSave(s, cfg, activity), save, true)
	invokeTrust(t, restricted, handleSearch(s, cfg, activity), search, true)
}
