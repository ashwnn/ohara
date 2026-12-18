package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/ashwnn/ohara/internal/auth"
	"github.com/ashwnn/ohara/internal/store"
)

type trustMutation struct {
	Actor  string `json:"actor"`
	Reason string `json:"reason"`
}

func trustPathID(w http.ResponseWriter, r *http.Request) int64 {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		jsonError(w, http.StatusBadRequest, "invalid id")
		return 0
	}
	return id
}

func trustAPIError(w http.ResponseWriter, err error, fallback int) {
	switch {
	case errors.Is(err, store.ErrTrustProjectNotAllowed):
		jsonError(w, http.StatusForbidden, "project not allowed")
	case errors.Is(err, sql.ErrNoRows):
		jsonError(w, http.StatusNotFound, "record not found")
	default:
		jsonError(w, fallback, err.Error())
	}
}

func (s *Server) handleRevokeMemory(w http.ResponseWriter, r *http.Request) {
	id := trustPathID(w, r)
	if id == 0 {
		return
	}
	body := struct {
		trustMutation
		Cascade bool `json:"cascade"`
	}{Cascade: true}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if strings.TrimSpace(body.Reason) == "" {
		jsonError(w, http.StatusBadRequest, "reason is required")
		return
	}
	result, err := s.store.RevokeMemory(store.RevokeRequest{MemoryID: id, Cascade: body.Cascade,
		Actor: auth.RequestActor(r.Context(), body.Actor, "http"), Reason: body.Reason, AllowedProjects: auth.ProjectAllowlist(r.Context())})
	if err != nil {
		trustAPIError(w, err, http.StatusBadRequest)
		return
	}
	s.notifyWrite()
	jsonResponse(w, http.StatusOK, result)
}

func (s *Server) handleVerifyMemory(w http.ResponseWriter, r *http.Request) {
	id := trustPathID(w, r)
	if id == 0 {
		return
	}
	var body trustMutation
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		jsonError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := s.store.VerifyMemoryScoped(id, auth.RequestActor(r.Context(), body.Actor, "http"), body.Reason, auth.ProjectAllowlist(r.Context())); err != nil {
		trustAPIError(w, err, http.StatusBadRequest)
		return
	}
	s.notifyWrite()
	item, err := s.store.PeekMemory(id)
	if err != nil {
		trustAPIError(w, err, http.StatusInternalServerError)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"id": item.ID, "verified_at": item.VerifiedAt, "verified_by": item.VerifiedBy})
}

func (s *Server) handleMemoryLineage(w http.ResponseWriter, r *http.Request) {
	id := trustPathID(w, r)
	if id == 0 {
		return
	}
	project, _ := store.NormalizeProject(r.URL.Query().Get("project"))
	graph, err := s.store.GetLineageScoped(id, project, auth.ProjectAllowlist(r.Context()), s.needsRedaction(r))
	if err != nil {
		trustAPIError(w, err, http.StatusInternalServerError)
		return
	}
	jsonResponse(w, http.StatusOK, graph)
}

func trustLimit(w http.ResponseWriter, r *http.Request, fallback int) int {
	value := r.URL.Query().Get("limit")
	if value == "" {
		return fallback
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 {
		jsonError(w, http.StatusBadRequest, "limit must be positive")
		return 0
	}
	return limit
}

func (s *Server) handleListConflicts(w http.ResponseWriter, r *http.Request) {
	limit := trustLimit(w, r, 50)
	if limit == 0 {
		return
	}
	q := r.URL.Query()
	status := q.Get("status")
	if status != "" && status != "open" && status != "resolved" {
		jsonError(w, http.StatusBadRequest, "status must be open or resolved")
		return
	}
	conflicts, err := s.store.ListConflictsScoped(q.Get("project"), status, limit, auth.ProjectAllowlist(r.Context()), s.needsRedaction(r))
	if err != nil {
		trustAPIError(w, err, http.StatusInternalServerError)
		return
	}
	jsonResponse(w, http.StatusOK, conflicts)
}

func (s *Server) handleResolveConflict(w http.ResponseWriter, r *http.Request) {
	id := trustPathID(w, r)
	if id == 0 {
		return
	}
	var body struct {
		trustMutation
		Action          string `json:"action"`
		WinningMemoryID int64  `json:"winning_memory_id"`
		MergedTitle     string `json:"merged_title"`
		MergedBody      string `json:"merged_body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	result, err := s.store.ResolveConflict(store.ResolveConflictRequest{ConflictID: id, Action: body.Action,
		WinningMemoryID: body.WinningMemoryID, MergedTitle: body.MergedTitle, MergedBody: body.MergedBody,
		Actor: auth.RequestActor(r.Context(), body.Actor, "http"), Reason: body.Reason, AllowedProjects: auth.ProjectAllowlist(r.Context())})
	if err != nil {
		trustAPIError(w, err, http.StatusBadRequest)
		return
	}
	s.notifyWrite()
	jsonResponse(w, http.StatusOK, result)
}

func (s *Server) handleVerifyAudit(w http.ResponseWriter, r *http.Request) {
	if len(auth.ProjectAllowlist(r.Context())) > 0 {
		jsonError(w, http.StatusForbidden, "audit chain requires access to all projects")
		return
	}
	result, err := s.store.VerifyAuditLog()
	if err != nil {
		trustAPIError(w, err, http.StatusInternalServerError)
		return
	}
	jsonResponse(w, http.StatusOK, result)
}

func (s *Server) handleGetAudit(w http.ResponseWriter, r *http.Request) {
	if len(auth.ProjectAllowlist(r.Context())) > 0 || s.needsRedaction(r) {
		jsonError(w, http.StatusForbidden, "audit entries require trusted access to all projects")
		return
	}
	limit := trustLimit(w, r, 50)
	if limit == 0 {
		return
	}
	q := r.URL.Query()
	var afterSeq int64
	if value := q.Get("after_seq"); value != "" {
		var err error
		afterSeq, err = strconv.ParseInt(value, 10, 64)
		if err != nil || afterSeq < 0 {
			jsonError(w, http.StatusBadRequest, "after_seq must be non-negative")
			return
		}
	}
	entries, err := s.store.GetAuditLog(store.AuditLogFilter{ObsID: q.Get("obs_id"), Action: q.Get("action"),
		ActorID: q.Get("actor_id"), SessionID: q.Get("session_id"), AfterSeq: afterSeq, Limit: limit, Recent: true})
	if err != nil {
		trustAPIError(w, err, http.StatusInternalServerError)
		return
	}
	jsonResponse(w, http.StatusOK, entries)
}
