package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/ashwnn/ohara/internal/auth"
	"github.com/ashwnn/ohara/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerTrustTools(srv *server.MCPServer, s *store.Store, allowlist map[string]bool) {
	tools := []struct {
		tool    mcp.Tool
		handler server.ToolHandlerFunc
	}{
		{mcp.NewTool("mem_revoke",
			mcp.WithDescription("Revoke a memory and optionally its descendants."),
			mcp.WithDeferLoading(true),
			mcp.WithTitleAnnotation("Revoke Memory"),
			mcp.WithReadOnlyHintAnnotation(false),
			mcp.WithDestructiveHintAnnotation(true),
			mcp.WithNumber("id", mcp.Required()),
			mcp.WithString("reason", mcp.Required()),
			mcp.WithBoolean("cascade", mcp.DefaultBool(true)),
			mcp.WithString("actor"),
		), handleRevoke(s)},
		{mcp.NewTool("mem_verify",
			mcp.WithDescription("Record that a memory was verified."),
			mcp.WithDeferLoading(true),
			mcp.WithTitleAnnotation("Verify Memory"),
			mcp.WithReadOnlyHintAnnotation(false),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithNumber("id", mcp.Required()),
			mcp.WithString("reason"),
			mcp.WithString("actor"),
		), handleVerify(s)},
		{mcp.NewTool("mem_conflicts",
			mcp.WithDescription("List recorded memory conflicts in a project."),
			mcp.WithDeferLoading(true),
			mcp.WithTitleAnnotation("List Memory Conflicts"),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithString("project", mcp.Required()),
			mcp.WithString("status", mcp.Enum("open", "resolved")),
			mcp.WithNumber("limit"),
		), handleConflicts(s)},
		{mcp.NewTool("mem_audit_verify",
			mcp.WithDescription("Verify the local audit chain; optionally include recent audit entries."),
			mcp.WithDeferLoading(true),
			mcp.WithTitleAnnotation("Verify Memory Audit Log"),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithBoolean("include_recent"),
			mcp.WithNumber("limit", mcp.Description("Number of recent entries to include")),
		), handleAuditVerify(s)},
	}
	for _, tool := range tools {
		if shouldRegister(tool.tool.Name, allowlist) {
			srv.AddTool(tool.tool, wrapToolHandler(tool.tool.Name, tool.handler))
		}
	}
}

func trustID(req mcp.CallToolRequest, key string) int64 {
	v, _ := req.GetArguments()[key].(float64)
	id := int64(v)
	if id <= 0 || float64(id) != v {
		return 0
	}
	return id
}

func trustActor(ctx context.Context, req mcp.CallToolRequest) string {
	actor, _ := req.GetArguments()["actor"].(string)
	return auth.RequestActor(ctx, actor, "agent")
}

func handleRevoke(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id := trustID(req, "id")
		reason, _ := req.GetArguments()["reason"].(string)
		if id == 0 || strings.TrimSpace(reason) == "" {
			return mcp.NewToolResultError("id and reason are required"), nil
		}
		result, err := s.RevokeMemory(store.RevokeRequest{MemoryID: id, Reason: reason, Actor: trustActor(ctx, req),
			Cascade: boolArg(req, "cascade", true), AllowedProjects: auth.ProjectAllowlist(ctx)})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultStructuredOnly(result), nil
	}
}

func handleVerify(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id := trustID(req, "id")
		if id == 0 {
			return mcp.NewToolResultError("id is required"), nil
		}
		reason, _ := req.GetArguments()["reason"].(string)
		if err := s.VerifyMemoryScoped(id, trustActor(ctx, req), reason, auth.ProjectAllowlist(ctx)); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		item, err := s.PeekMemory(id)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultStructuredOnly(map[string]any{"id": id, "verified_at": item.VerifiedAt, "verified_by": item.VerifiedBy}), nil
	}
}

func handleConflicts(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		project, _ := req.GetArguments()["project"].(string)
		project, _ = store.NormalizeProject(project)
		if project == "" {
			return mcp.NewToolResultError("project is required"), nil
		}
		status, _ := req.GetArguments()["status"].(string)
		if status != "" && status != "open" && status != "resolved" {
			return mcp.NewToolResultError("status must be open or resolved"), nil
		}
		conflicts, err := s.ListConflictsScoped(project, status, intArg(req, "limit", 50), auth.ProjectAllowlist(ctx), isLowTrustCtx(ctx))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultStructuredOnly(map[string]any{"conflicts": conflicts}), nil
	}
}

func handleResolveConflict(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		action, _ := req.GetArguments()["action"].(string)
		body, _ := req.GetArguments()["merged_body"].(string)
		if body == "" {
			body, _ = req.GetArguments()["merged_content"].(string)
		}
		reason, _ := req.GetArguments()["reason"].(string)
		params := store.ResolveConflictRequest{ConflictID: trustID(req, "conflict_id"), Action: action,
			WinningMemoryID: trustID(req, "winning_memory_id"), MergedBody: body,
			Reason: reason, Actor: trustActor(ctx, req), AllowedProjects: auth.ProjectAllowlist(ctx)}
		var conflict *store.MemoryConflict
		var err error
		if params.ConflictID > 0 {
			conflict, err = s.ResolveConflict(params)
		} else {
			a, b := trustID(req, "obs_id_a"), trustID(req, "obs_id_b")
			if a == 0 || b == 0 {
				return mcp.NewToolResultError("conflict_id or both obs_id_a and obs_id_b are required"), nil
			}
			if action == "add" {
				params.Action = "coexist"
			}
			relation, _ := req.GetArguments()["relation_type"].(string)
			conflict, err = s.ResolveConflictPair(params, a, b, relation)
		}
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultStructured(conflict, fmt.Sprintf("Conflict %d resolved with %s.", conflict.ID, conflict.ResolutionAction)), nil
	}
}

func memoryLineageResult(ctx context.Context, s *store.Store, id int64, project string) (*mcp.CallToolResult, error) {
	graph, err := s.GetLineageScoped(id, project, auth.ProjectAllowlist(ctx), isLowTrustCtx(ctx))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultStructuredOnly(graph), nil
}

func handleAuditVerify(s *store.Store) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if len(auth.ProjectAllowlist(ctx)) > 0 {
			return mcp.NewToolResultError("audit chain requires access to all projects"), nil
		}
		_, hasLimit := req.GetArguments()["limit"]
		includeRecent := hasLimit || boolArg(req, "include_recent", false)
		if includeRecent && isLowTrustCtx(ctx) {
			return mcp.NewToolResultError("audit entries require trusted access"), nil
		}
		result, err := s.VerifyAuditLog()
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !includeRecent {
			return mcp.NewToolResultStructuredOnly(result), nil
		}
		limit := intArg(req, "limit", 20)
		if limit <= 0 {
			return mcp.NewToolResultError("limit must be positive"), nil
		}
		entries, err := s.GetAuditLog(store.AuditLogFilter{Limit: limit, Recent: true})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultStructuredOnly(struct {
			*store.AuditVerificationResult
			Entries []store.AuditLogEntry `json:"entries"`
		}{result, entries}), nil
	}
}
