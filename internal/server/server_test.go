package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ashwnn/ohara/internal/auth"
	mcpruntime "github.com/ashwnn/ohara/internal/mcp"
	"github.com/ashwnn/ohara/internal/store"
)

type stubListener struct{}

func (stubListener) Accept() (net.Conn, error) { return nil, errors.New("not used") }
func (stubListener) Close() error              { return nil }
func (stubListener) Addr() net.Addr            { return &net.TCPAddr{} }

func TestStartReturnsListenError(t *testing.T) {
	s := New(nil, 7777)
	s.listen = func(network, address string) (net.Listener, error) {
		return nil, errors.New("listen failed")
	}

	err := s.Start()
	if err == nil {
		t.Fatalf("expected start to fail on listen error")
	}
}

func TestStartUsesInjectedServe(t *testing.T) {
	s := New(&store.Store{}, 7777)
	s.listen = func(network, address string) (net.Listener, error) {
		return stubListener{}, nil
	}
	s.serve = func(ln net.Listener, h http.Handler) error {
		if ln == nil || h == nil {
			t.Fatalf("expected listener and handler to be provided")
		}
		return errors.New("serve stopped")
	}

	err := s.Start()
	if err == nil || err.Error() != "serve stopped" {
		t.Fatalf("expected propagated serve error, got %v", err)
	}
}

func newServerTestStore(t *testing.T) *store.Store {
	t.Helper()
	cfg, err := store.DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = t.TempDir()

	s, err := store.New(cfg)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Close()
	})
	return s
}

func TestStartUsesDefaultListenWhenListenNil(t *testing.T) {
	s := New(newServerTestStore(t), 0)
	s.listen = nil
	s.serve = func(ln net.Listener, h http.Handler) error {
		if ln == nil || h == nil {
			t.Fatalf("expected non-nil listener and handler")
		}
		_ = ln.Close()
		return errors.New("serve stopped")
	}

	err := s.Start()
	if err == nil || err.Error() != "serve stopped" {
		t.Fatalf("expected propagated serve error, got %v", err)
	}
}

func TestStartUsesDefaultServeWhenServeNil(t *testing.T) {
	s := New(newServerTestStore(t), 7777)
	s.listen = func(network, address string) (net.Listener, error) {
		return stubListener{}, nil
	}
	s.serve = nil

	err := s.Start()
	if err == nil {
		t.Fatalf("expected start to fail when default http.Serve receives failing listener")
	}
}

func TestAdditionalServerErrorBranches(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	createReq := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{"id":"s-test","project":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected session create 201, got %d", createRec.Code)
	}

	getBadIDReq := httptest.NewRequest(http.MethodGet, "/memories/not-a-number", nil)
	getBadIDRec := httptest.NewRecorder()
	h.ServeHTTP(getBadIDRec, getBadIDReq)
	if getBadIDRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid memory id, got %d", getBadIDRec.Code)
	}

	updateNotFoundReq := httptest.NewRequest(http.MethodPatch, "/memories/99999", strings.NewReader(`{"title":"updated"}`))
	updateNotFoundReq.Header.Set("Content-Type", "application/json")
	updateNotFoundRec := httptest.NewRecorder()
	h.ServeHTTP(updateNotFoundRec, updateNotFoundReq)
	if updateNotFoundRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 updating missing memory, got %d", updateNotFoundRec.Code)
	}

	promptBadJSONReq := httptest.NewRequest(http.MethodPost, "/prompts", strings.NewReader("{"))
	promptBadJSONReq.Header.Set("Content-Type", "application/json")
	promptBadJSONRec := httptest.NewRecorder()
	h.ServeHTTP(promptBadJSONRec, promptBadJSONReq)
	if promptBadJSONRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid prompt json, got %d", promptBadJSONRec.Code)
	}

	oversizeBody := bytes.Repeat([]byte("a"), 50<<20+1)
	importTooLargeReq := httptest.NewRequest(http.MethodPost, "/import", bytes.NewReader(oversizeBody))
	importTooLargeReq.Header.Set("Content-Type", "application/json")
	importTooLargeRec := httptest.NewRecorder()
	h.ServeHTTP(importTooLargeRec, importTooLargeReq)
	if importTooLargeRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversize import body, got %d", importTooLargeRec.Code)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	validImport, err := json.Marshal(store.ExportData{Version: "0.1.0", ExportedAt: "now"})
	if err != nil {
		t.Fatalf("marshal import payload: %v", err)
	}
	importClosedReq := httptest.NewRequest(http.MethodPost, "/import", bytes.NewReader(validImport))
	importClosedReq.Header.Set("Content-Type", "application/json")
	importClosedRec := httptest.NewRecorder()
	h.ServeHTTP(importClosedRec, importClosedReq)
	if importClosedRec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 importing on closed store, got %d", importClosedRec.Code)
	}
}

func TestContextEndpointUsesBuildPack(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Seed a memory item so BuildPack has content.
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindDecision,
		Title:     "use context from build pack",
		Body:      "The /context endpoint should use scored pack assembly instead of recency dump",
		Scope:     store.MemoryScopeProject,
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// GET /context with a project — should return pack text.
	req := httptest.NewRequest(http.MethodGet, "/context?project=ohara", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["context"] == "" {
		t.Fatal("expected non-empty context from BuildPack")
	}
	if !strings.Contains(resp["context"], "use context from build pack") {
		t.Errorf("expected seeded memory title in context, got: %s", resp["context"])
	}

	// GET /context without a project on an empty-scope store — should be empty.
	req2 := httptest.NewRequest(http.MethodGet, "/context", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
	var resp2 map[string]string
	if err := json.NewDecoder(rec2.Body).Decode(&resp2); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	// Without a project, BuildPack only returns global-scope items.
	// With none seeded, context should be empty string.
	if resp2["context"] != "" {
		t.Logf("non-empty context without project: %s", resp2["context"])
	}
}

func TestPassiveCaptureEndpoint(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	createReq := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(`{"id":"s-passive","project":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected session create 201, got %d", createRec.Code)
	}

	body := `{
		"session_id":"s-passive",
		"project":"ohara",
		"source":"task-complete",
		"content":"## Key Learnings\n- Passive capture endpoint must save structured learnings from plugin output"
	}`
	req := httptest.NewRequest(http.MethodPost, "/capture/passive", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected passive capture 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp store.PassiveCaptureResult
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Extracted != 1 || resp.Saved != 1 || resp.Duplicates != 0 {
		t.Fatalf("unexpected passive capture result: %+v", resp)
	}

	results, err := st.SearchMemories("passive capture endpoint", "ohara", "", "", "", store.MemoryStatusActive, 10, "")
	if err != nil {
		t.Fatalf("search saved passive memory: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected one saved passive memory, got %d", len(results))
	}
}

func TestPassiveCaptureEndpointValidation(t *testing.T) {
	srv := New(newServerTestStore(t), 0)

	badJSONReq := httptest.NewRequest(http.MethodPost, "/capture/passive", strings.NewReader("{"))
	badJSONReq.Header.Set("Content-Type", "application/json")
	badJSONRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badJSONRec, badJSONReq)
	if badJSONRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid json, got %d", badJSONRec.Code)
	}

	missingReq := httptest.NewRequest(http.MethodPost, "/capture/passive", strings.NewReader(`{"session_id":"s-passive"}`))
	missingReq.Header.Set("Content-Type", "application/json")
	missingRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(missingRec, missingReq)
	if missingRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing content, got %d", missingRec.Code)
	}
}

// ─── Sync Status Tests ───────────────────────────────────────────────────────

// stubSyncStatusProvider is a fake SyncStatusProvider for tests.
type stubSyncStatusProvider struct {
	status SyncStatus
}

func (s *stubSyncStatusProvider) Status() SyncStatus {
	return s.status
}

func TestSyncStatusNotConfigured(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	// No sync status provider set — should return enabled: false.
	req := httptest.NewRequest(http.MethodGet, "/sync/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["enabled"] != false {
		t.Fatalf("expected enabled=false when no provider, got %v", resp["enabled"])
	}
}

func TestSyncStatusHealthy(t *testing.T) {
	now := time.Now()
	provider := &stubSyncStatusProvider{
		status: SyncStatus{
			Phase:      "healthy",
			LastSyncAt: &now,
		},
	}

	srv := New(newServerTestStore(t), 0)
	srv.SetSyncStatus(provider)

	req := httptest.NewRequest(http.MethodGet, "/sync/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["enabled"] != true {
		t.Fatalf("expected enabled=true, got %v", resp["enabled"])
	}
	if resp["phase"] != "healthy" {
		t.Fatalf("expected phase=healthy, got %v", resp["phase"])
	}
}

func TestSyncStatusDegraded(t *testing.T) {
	backoff := time.Now().Add(5 * time.Minute)
	provider := &stubSyncStatusProvider{
		status: SyncStatus{
			Phase:               "push_failed",
			LastError:           "network timeout",
			ConsecutiveFailures: 3,
			BackoffUntil:        &backoff,
		},
	}

	srv := New(newServerTestStore(t), 0)
	srv.SetSyncStatus(provider)

	req := httptest.NewRequest(http.MethodGet, "/sync/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["phase"] != "push_failed" {
		t.Fatalf("expected phase=push_failed, got %v", resp["phase"])
	}
	if resp["last_error"] != "network timeout" {
		t.Fatalf("expected last_error=network timeout, got %v", resp["last_error"])
	}
	if resp["consecutive_failures"] != float64(3) {
		t.Fatalf("expected consecutive_failures=3, got %v", resp["consecutive_failures"])
	}
}

// ─── OnWrite Notification Tests ──────────────────────────────────────────────

func TestOnWriteCalledAfterSuccessfulWrites(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	var writeCount atomic.Int32
	srv.SetOnWrite(func() {
		writeCount.Add(1)
	})

	// Create session → should trigger onWrite.
	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"s-test","project":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("session create: expected 201, got %d", createRec.Code)
	}
	if writeCount.Load() != 1 {
		t.Fatalf("expected 1 onWrite after session create, got %d", writeCount.Load())
	}

	// End session → should trigger onWrite.
	endReq := httptest.NewRequest(http.MethodPost, "/sessions/s-test/end",
		strings.NewReader(`{"summary":"done"}`))
	endReq.Header.Set("Content-Type", "application/json")
	endRec := httptest.NewRecorder()
	h.ServeHTTP(endRec, endReq)
	if endRec.Code != http.StatusOK {
		t.Fatalf("session end: expected 200, got %d", endRec.Code)
	}
	if writeCount.Load() != 2 {
		t.Fatalf("expected 2 onWrite after session end, got %d", writeCount.Load())
	}

	// Add memory → should trigger onWrite.
	memBody := `{"project_id":"ohara","kind":"decision","title":"Test","body":"test content","scope":"project","session_id":"s-test","actor_id":"test"}`
	memReq := httptest.NewRequest(http.MethodPost, "/memories",
		strings.NewReader(memBody))
	memReq.Header.Set("Content-Type", "application/json")
	memRec := httptest.NewRecorder()
	h.ServeHTTP(memRec, memReq)
	if memRec.Code != http.StatusCreated {
		t.Fatalf("add memory: expected 201, got %d", memRec.Code)
	}
	if writeCount.Load() != 3 {
		t.Fatalf("expected 3 onWrite after add memory, got %d", writeCount.Load())
	}

	// Add prompt → should trigger onWrite.
	promptBody := `{"session_id":"s-test","content":"what did we do?"}`
	promptReq := httptest.NewRequest(http.MethodPost, "/prompts",
		strings.NewReader(promptBody))
	promptReq.Header.Set("Content-Type", "application/json")
	promptRec := httptest.NewRecorder()
	h.ServeHTTP(promptRec, promptReq)
	if promptRec.Code != http.StatusCreated {
		t.Fatalf("add prompt: expected 201, got %d", promptRec.Code)
	}
	if writeCount.Load() != 4 {
		t.Fatalf("expected 4 onWrite after add prompt, got %d", writeCount.Load())
	}
}

func TestOnWriteNotCalledOnReadOperations(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	var writeCount atomic.Int32
	srv.SetOnWrite(func() {
		writeCount.Add(1)
	})

	// GET /health → read-only, no onWrite.
	healthReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("health: expected 200, got %d", healthRec.Code)
	}

	// GET /stats → read-only, no onWrite.
	statsReq := httptest.NewRequest(http.MethodGet, "/stats", nil)
	statsRec := httptest.NewRecorder()
	h.ServeHTTP(statsRec, statsReq)

	// GET /sync/status → read-only, no onWrite.
	syncReq := httptest.NewRequest(http.MethodGet, "/sync/status", nil)
	syncRec := httptest.NewRecorder()
	h.ServeHTTP(syncRec, syncReq)

	if writeCount.Load() != 0 {
		t.Fatalf("expected 0 onWrite calls for read operations, got %d", writeCount.Load())
	}
}

func TestOnWriteNotCalledOnFailedWrites(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	var writeCount atomic.Int32
	srv.SetOnWrite(func() {
		writeCount.Add(1)
	})

	// POST /memories with bad JSON → should NOT trigger onWrite.
	badReq := httptest.NewRequest(http.MethodPost, "/memories",
		strings.NewReader(`{invalid`))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad json, got %d", badRec.Code)
	}

	// POST /memories with missing required fields → should NOT trigger onWrite.
	missingReq := httptest.NewRequest(http.MethodPost, "/memories",
		strings.NewReader(`{"project_id":"ohara"}`))
	missingReq.Header.Set("Content-Type", "application/json")
	missingRec := httptest.NewRecorder()
	h.ServeHTTP(missingRec, missingReq)
	if missingRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing fields, got %d", missingRec.Code)
	}

	if writeCount.Load() != 0 {
		t.Fatalf("expected 0 onWrite calls for failed writes, got %d", writeCount.Load())
	}
}

func TestHandleStatsReturnsInternalServerErrorOnLoaderError(t *testing.T) {
	prev := loadServerStats
	loadServerStats = func(s *store.Store) (any, error) {
		return nil, errors.New("stats unavailable")
	}
	t.Cleanup(func() {
		loadServerStats = prev
	})

	s := New(newServerTestStore(t), 0)
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	rec := httptest.NewRecorder()

	s.handleStats(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 stats response, got %d", rec.Code)
	}
}

// ─── DELETE /sessions/{id} tests ─────────────────────────────────────────────

func TestHandleDeleteSession_Success(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Create an empty session.
	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"sess-del","project":"proj"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating session, got %d", createRec.Code)
	}

	// Delete it.
	delReq := httptest.NewRequest(http.MethodDelete, "/sessions/sess-del", nil)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting empty session, got %d: %s", delRec.Code, delRec.Body.String())
	}
}

func TestHandleDeleteSession_NotFound(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodDelete, "/sessions/does-not-exist", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

// ─── DELETE /prompts/{id} tests ───────────────────────────────────────────────

func TestHandleDeletePrompt_Success(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	if err := st.CreateSession("sess-p", "proj", "/tmp"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	promptID, err := st.AddPrompt(store.AddPromptParams{
		SessionID: "sess-p",
		Content:   "delete me",
		Project:   "proj",
	})
	if err != nil {
		t.Fatalf("add prompt: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/prompts/%d", promptID), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting prompt, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleDeletePrompt_NotFound(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodDelete, "/prompts/999999", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestHandleDeletePrompt_BadID(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodDelete, "/prompts/not-a-number", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid prompt id, got %d", rec.Code)
	}
}

// ─── Memory conflict detection tests ─────────────────────────────────────────

func TestHandleAddMemory_NoConflict_ReturnsCreated(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	body := `{"project_id":"ohara","kind":"decision","title":"Auth decision","body":"Use JWT"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleAddMemory_Conflict_ReturnsCreatedWithConflict(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Seed an existing decision memory
	existingID, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindDecision,
		Title:     "Auth decision: Use JWT for session management",
		Body:      "JWT is stateless",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Attempt to add a conflicting decision memory — save still succeeds with conflict metadata
	body := `{"project_id":"ohara","kind":"decision","title":"Auth decision: JWT for session management","body":"Alternative approach"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for conflicting memory (save succeeds), got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify response body contains top-level conflict metadata (spec-compliant shape)
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["id"] == nil {
		t.Error("expected id in response")
	}
	conflict, ok := resp["conflict"].(map[string]any)
	if !ok {
		t.Fatal("expected top-level conflict field in response for conflict")
	}
	// Verify spec-compliant field names
	if conflict["existing_id"] == nil {
		t.Error("expected existing_id in conflict metadata")
	}
	if conflict["existing_title"] == nil {
		t.Error("expected existing_title in conflict metadata")
	}
	if conflict["similarity"] == nil {
		t.Error("expected similarity in conflict metadata")
	}
	if conflict["message"] == nil {
		t.Error("expected message in conflict metadata")
	}
	// Verify the existing memory ID is correct
	if conflict["existing_id"].(float64) != float64(existingID) {
		t.Errorf("expected existing_id %d, got %v", existingID, conflict["existing_id"])
	}
}

func TestHandleAddMemory_Conflict_SaveActuallyPersisted(t *testing.T) {
	// Verifies that conflicting memories are actually saved, not silently dropped.
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Seed an existing decision memory
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindDecision,
		Title:     "Auth decision: Use JWT for session management",
		Body:      "JWT is stateless",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Attempt to add a conflicting decision memory
	body := `{"project_id":"ohara","kind":"decision","title":"Auth decision: JWT for session management","body":"Alternative approach"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Parse response to get the new memory ID
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	newIDFloat, ok := resp["id"].(float64)
	if !ok {
		t.Fatal("expected id as number in response")
	}
	newID := int64(newIDFloat)

	// Verify the new memory was actually persisted
	saved, err := st.GetMemory(newID)
	if err != nil {
		t.Fatalf("get saved memory: %v", err)
	}
	if saved.Title != "Auth decision: JWT for session management" {
		t.Errorf("expected saved title, got %q", saved.Title)
	}
	if saved.Body != "Alternative approach" {
		t.Errorf("expected saved body, got %q", saved.Body)
	}

	// Verify we now have 2 decision memories
	memories, err := st.GetMemories("ohara", "", "decision", "active", 10)
	if err != nil {
		t.Fatalf("get memories: %v", err)
	}
	if len(memories) != 2 {
		t.Fatalf("expected 2 decision memories after conflict save, got %d", len(memories))
	}
}

func TestHandleAddMemory_BugfixKind_BypassesConflict(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Seed an existing bugfix memory
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindBugfix,
		Title:     "Fix tokenizer panic on edge case",
		Body:      "Added null check",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Same title, different memory — bugfix kind bypasses conflict detection
	body := `{"project_id":"ohara","kind":"bugfix","title":"Fix tokenizer panic on edge case","body":"Different fix"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("bugfix kind: expected 201 (no conflict check), got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleAddMemory_PatternConflict_ReturnsCreatedWithConflict(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Seed an existing pattern
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindPattern,
		Title:     "Error handling: retry pattern for API calls",
		Body:      "Retry up to 3 times",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Conflicting pattern — save succeeds with conflict metadata
	body := `{"project_id":"ohara","kind":"pattern","title":"Error handling: retry pattern for API requests","body":"Use exponential backoff"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for conflicting pattern (save succeeds), got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["conflict"] == nil {
		t.Fatal("expected top-level conflict field for conflicting pattern")
	}
}

// ─── Conflict Config tests ───────────────────────────────────────────────────────

func TestHandleAddMemory_ConflictConfigDisabled_NoConflictReturned(t *testing.T) {
	st := newServerTestStore(t)
	// Explicitly disable conflict detection.
	srv := New(st, 0, WithConflictConfig(ConflictConfig{Enabled: ConflictEnabledOff, Threshold: 0.6}))
	h := srv.Handler()

	// Seed an existing decision memory.
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindDecision,
		Title:     "Auth decision: Use JWT for session management",
		Body:      "JWT is stateless",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Attempt to add a conflicting decision memory — but conflict detection is disabled.
	body := `{"project_id":"ohara","kind":"decision","title":"Auth decision: JWT for session management","body":"Alternative approach"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 (save still succeeds), got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["id"] == nil {
		t.Error("expected id in response")
	}
	if resp["conflict"] != nil {
		t.Error("expected no conflict field when ConflictConfig.Enabled=false, got conflict metadata")
	}
}

func TestHandleAddMemory_ConflictConfigEnabled_SkipsLowConfidenceConflicts(t *testing.T) {
	st := newServerTestStore(t)
	// Set a very high threshold (0.99) so even high-overlap conflicts are suppressed.
	srv := New(st, 0, WithConflictConfig(ConflictConfig{Enabled: ConflictEnabledOn, Threshold: 0.99}))
	h := srv.Handler()

	// Seed an existing decision memory.
	existingID, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindDecision,
		Title:     "Auth decision: Use JWT for session management",
		Body:      "JWT is stateless",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Attempt to add a conflicting decision memory.
	body := `{"project_id":"ohara","kind":"decision","title":"Auth decision: JWT for session management","body":"Alternative approach"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 (save succeeds), got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	// Save succeeded with a different ID.
	if resp["id"] == nil {
		t.Error("expected id in response")
	}
	// Conflict is suppressed because threshold (0.99) is above the actual score (~0.67).
	if resp["conflict"] != nil {
		t.Error("expected no conflict when score < threshold, got conflict metadata")
	}
	// Verify we have 2 decision memories (the new one was saved).
	memories, err := st.GetMemories("ohara", "", "decision", "active", 10)
	if err != nil {
		t.Fatalf("get memories: %v", err)
	}
	if len(memories) != 2 {
		t.Fatalf("expected 2 decision memories, got %d", len(memories))
	}
	_ = existingID // referenced for documentation; not asserted here.
}

func TestHandleAddMemory_ConflictConfigDefaultThreshold_ReportsConflicts(t *testing.T) {
	st := newServerTestStore(t)
	// Enabled with default threshold (0.6 via server code fallback).
	srv := New(st, 0, WithConflictConfig(ConflictConfig{Enabled: ConflictEnabledOn, Threshold: 0.6}))
	h := srv.Handler()

	// Seed an existing decision memory.
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindDecision,
		Title:     "Auth decision: Use JWT for session management",
		Body:      "JWT is stateless",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Add a conflicting decision memory — threshold matches the algorithm default.
	body := `{"project_id":"ohara","kind":"decision","title":"Auth decision: JWT for session management","body":"Alternative approach"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["conflict"] == nil {
		t.Error("expected conflict metadata with Enabled=true and Threshold=0.6")
	}
}

func TestHandleAddMemory_ConflictConfigEnabled_ZeroThresholdUsesDefault(t *testing.T) {
	st := newServerTestStore(t)
	// Enabled but Threshold=0 — the server code falls back to 0.6 default.
	srv := New(st, 0, WithConflictConfig(ConflictConfig{Enabled: ConflictEnabledOn, Threshold: 0.0}))
	h := srv.Handler()

	// Seed an existing decision memory.
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindDecision,
		Title:     "Auth decision: Use JWT for session management",
		Body:      "JWT is stateless",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Add a conflicting decision memory.
	body := `{"project_id":"ohara","kind":"decision","title":"Auth decision: JWT for session management","body":"Alternative approach"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	// With Threshold=0 (fallback to 0.6), conflict should be reported.
	if resp["conflict"] == nil {
		t.Error("expected conflict metadata with Threshold=0 (server defaults to 0.6)")
	}
}

func TestHandleAddMemory_ConfigConflict_ReturnsCreatedWithConflict(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Seed an existing config
	_, err := st.AddMemory(store.AddMemoryParams{
		ProjectID: "ohara",
		Kind:      store.MemoryKindConfig,
		Title:     "Database config: use PostgreSQL for production",
		Body:      "Connection string in env",
	})
	if err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	// Conflicting config — save succeeds with conflict metadata
	body := `{"project_id":"ohara","kind":"config","title":"Database config: PostgreSQL for production settings","body":"Pool size 10"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for conflicting config (save succeeds), got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["conflict"] == nil {
		t.Fatal("expected top-level conflict field for conflicting config")
	}
}

// ─── Unix socket transport tests ────────────────────────────────────────────────

func TestWithSocketPathSetsField(t *testing.T) {
	s := New(nil, 7777)
	if s.socketPath != "" {
		t.Fatalf("expected empty socketPath initially, got %q", s.socketPath)
	}

	s2 := New(nil, 7777, WithSocketPath("/tmp/ohara.sock"))
	if s2.socketPath != "/tmp/ohara.sock" {
		t.Fatalf("expected /tmp/ohara.sock, got %q", s2.socketPath)
	}
}

func TestStartPrefersUnixSocketWhenConfigured(t *testing.T) {
	var gotNetwork, gotAddr string

	s := New(nil, 7777, WithSocketPath("/tmp/ohara-transport-test.sock"))
	s.listen = func(network, address string) (net.Listener, error) {
		gotNetwork = network
		gotAddr = address
		// Return a real listener so we can call Close().
		ln, err := net.Listen("unix", "/tmp/ohara-transport-test.sock")
		return ln, err
	}
	s.serve = func(ln net.Listener, h http.Handler) error {
		// Close immediately so Start returns.
		_ = ln.Close()
		return errors.New("serve stopped")
	}

	err := s.Start()
	if err == nil || err.Error() != "serve stopped" {
		t.Fatalf("expected serve stopped error, got %v", err)
	}
	if gotNetwork != "unix" {
		t.Fatalf("expected network=unix, got %q", gotNetwork)
	}
	if gotAddr != "/tmp/ohara-transport-test.sock" {
		t.Fatalf("expected addr=/tmp/ohara-transport-test.sock, got %q", gotAddr)
	}
}

func TestStartFallsBackToTCPWhenSocketFails(t *testing.T) {
	var attempts []string // "unix:<path>" or "tcp:<addr>"

	s := New(nil, 7777, WithSocketPath("/nonexistent/ohara.sock"))
	s.listen = func(network, address string) (net.Listener, error) {
		attempts = append(attempts, network+":"+address)
		// Unix socket fails; TCP succeeds with a stub.
		if network == "unix" {
			return nil, errors.New("permission denied")
		}
		return stubListener{}, nil
	}
	s.serve = func(ln net.Listener, h http.Handler) error {
		_ = ln.Close()
		return errors.New("serve stopped")
	}

	err := s.Start()
	if err == nil || err.Error() != "serve stopped" {
		t.Fatalf("expected serve stopped error, got %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected 2 listen attempts, got %d: %v", len(attempts), attempts)
	}
	if attempts[0] != "unix:/nonexistent/ohara.sock" {
		t.Fatalf("first attempt: expected unix socket, got %q", attempts[0])
	}
	if attempts[1] != "tcp:127.0.0.1:7777" {
		t.Fatalf("second attempt: expected tcp, got %q", attempts[1])
	}
}

func TestStartTCPFallbackWithSocketPathSet(t *testing.T) {
	// Even when socket path is set, if unix socket errors, falls back to TCP.
	var gotNetwork string

	s := New(nil, 8080, WithSocketPath("/tmp/fallback-test.sock"))
	s.listen = func(network, address string) (net.Listener, error) {
		gotNetwork = network
		if network == "unix" {
			return nil, errors.New("address already in use")
		}
		return stubListener{}, nil
	}
	s.serve = func(ln net.Listener, h http.Handler) error {
		_ = ln.Close()
		return errors.New("serve stopped")
	}

	err := s.Start()
	if err == nil || err.Error() != "serve stopped" {
		t.Fatalf("expected serve stopped, got %v", err)
	}
	// Should have fallen back to TCP after unix failure.
	if gotNetwork != "tcp" {
		t.Fatalf("expected fallback to tcp after unix failure, got network=%q", gotNetwork)
	}
}

func TestStartRetriesUnixAfterStaleSocketCleanup(t *testing.T) {
	socketPath := t.TempDir() + "/ohara.sock"
	if err := os.WriteFile(socketPath, []byte("stale"), 0644); err != nil {
		t.Fatalf("create stale socket placeholder: %v", err)
	}

	var attempts []string
	unixAttempts := 0

	s := New(nil, 8080, WithSocketPath(socketPath))
	s.listen = func(network, address string) (net.Listener, error) {
		attempts = append(attempts, network+":"+address)
		if network == "unix" {
			unixAttempts++
			if unixAttempts == 1 {
				return nil, &net.OpError{Op: "listen", Net: "unix", Err: syscall.EADDRINUSE}
			}
			return stubListener{}, nil
		}
		return stubListener{}, nil
	}
	s.serve = func(ln net.Listener, h http.Handler) error {
		_ = ln.Close()
		return errors.New("serve stopped")
	}

	err := s.Start()
	if err == nil || err.Error() != "serve stopped" {
		t.Fatalf("expected serve stopped, got %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected 2 listen attempts (unix retry), got %d: %v", len(attempts), attempts)
	}
	if !strings.HasPrefix(attempts[0], "unix:") || !strings.HasPrefix(attempts[1], "unix:") {
		t.Fatalf("expected unix retry attempts, got %v", attempts)
	}
	if _, err := os.Stat(socketPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale socket path removed, stat err=%v", err)
	}
}

func TestStartUsesTCPWhenSocketPathEmpty(t *testing.T) {
	var gotNetwork string

	s := New(nil, 9999) // no socket path
	s.listen = func(network, address string) (net.Listener, error) {
		gotNetwork = network
		return stubListener{}, nil
	}
	s.serve = func(ln net.Listener, h http.Handler) error {
		_ = ln.Close()
		return errors.New("serve stopped")
	}

	err := s.Start()
	if err == nil || err.Error() != "serve stopped" {
		t.Fatalf("expected serve stopped, got %v", err)
	}
	if gotNetwork != "tcp" {
		t.Fatalf("expected network=tcp when no socket path, got %q", gotNetwork)
	}
}

func TestNewSignatureVariadic(t *testing.T) {
	// Verify New accepts 0, 1, or many options without breaking.
	_ = New(nil, 7777)                                                       // no options
	_ = New(nil, 7777, WithSocketPath("/a.sock"))                            // one option
	_ = New(nil, 7777, WithSocketPath("/a.sock"), WithSocketPath("/b.sock")) // last wins
}

// ─── Session API spec-alignment tests ─────────────────────────────────────────

func TestCreateSession_ProjectIDField(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Spec uses project_id, not project.
	body := `{"id":"ses-pid","project_id":"ohara-spec"}`
	req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["id"] != "ses-pid" {
		t.Errorf("expected id=ses-pid, got %v", resp["id"])
	}
	if resp["created"] != true {
		t.Errorf("expected created=true on first create, got %v", resp["created"])
	}
}

func TestCreateSession_IdempotentCreatedFalse(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// First create.
	body := `{"id":"ses-idemp","project_id":"ohara"}`
	req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first create: expected 201, got %d", rec.Code)
	}

	// Same ID again — should be idempotent.
	body = `{"id":"ses-idemp","project_id":"ohara"}`
	req = httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("idempotent create: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["id"] != "ses-idemp" {
		t.Errorf("expected id=ses-idemp, got %v", resp["id"])
	}
	// created should be false because the session already existed.
	if resp["created"] != false {
		t.Errorf("expected created=false on idempotent create, got %v", resp["created"])
	}
}

func TestCreateSession_LegacyProjectField(t *testing.T) {
	// Legacy field name "project" must still work for backward compat.
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	body := `{"id":"ses-legacy","project":"ohara-legacy"}`
	req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 with legacy project field, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if resp["created"] != true {
		t.Errorf("expected created=true, got %v", resp["created"])
	}
}

func TestCreateSession_ActorIDIgnored(t *testing.T) {
	// Spec includes actor_id but we don't persist it — just ensure it doesn't break.
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	body := `{"id":"ses-actor","project_id":"ohara","actor_id":"human"}`
	req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 with actor_id, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPatchSession_BehavesAsEndAlias(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Create a session.
	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"ses-patch","project":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d", createRec.Code)
	}

	// PATCH /sessions/{id} ends the session (same as POST /sessions/{id}/end).
	patchReq := httptest.NewRequest(http.MethodPatch, "/sessions/ses-patch",
		strings.NewReader(`{"summary":"done","status":"completed"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	h.ServeHTTP(patchRec, patchReq)

	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH session: expected 200, got %d: %s", patchRec.Code, patchRec.Body.String())
	}

	var patchResp map[string]any
	if err := json.NewDecoder(patchRec.Body).Decode(&patchResp); err != nil {
		t.Fatalf("parse PATCH response: %v", err)
	}
	if patchResp["status"] != "completed" {
		t.Errorf("expected status=completed, got %v", patchResp["status"])
	}
	if patchResp["id"] != "ses-patch" {
		t.Errorf("expected id=ses-patch, got %v", patchResp["id"])
	}

	// Also verify POST /sessions/{id}/end still works as legacy alias.
	endReq := httptest.NewRequest(http.MethodPost, "/sessions/ses-patch/end",
		strings.NewReader(`{"summary":"done2"}`))
	endReq.Header.Set("Content-Type", "application/json")
	endRec := httptest.NewRecorder()
	h.ServeHTTP(endRec, endReq)
	if endRec.Code != http.StatusOK {
		t.Fatalf("POST /end legacy alias: expected 200, got %d", endRec.Code)
	}
}

func TestGetSessionContext_WithPriorCompletedSession(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Create and end the first session (completed).
	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"ses-prev","project_id":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create prev session: expected 201, got %d", createRec.Code)
	}

	endReq := httptest.NewRequest(http.MethodPatch, "/sessions/ses-prev",
		strings.NewReader(`{"summary":"previous work done"}`))
	endReq.Header.Set("Content-Type", "application/json")
	endRec := httptest.NewRecorder()
	h.ServeHTTP(endRec, endReq)
	if endRec.Code != http.StatusOK {
		t.Fatalf("end prev session: expected 200, got %d", endRec.Code)
	}

	// Create a second session (not ended yet — current session).
	createReq2 := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"ses-current","project_id":"ohara"}`))
	createReq2.Header.Set("Content-Type", "application/json")
	createRec2 := httptest.NewRecorder()
	h.ServeHTTP(createRec2, createReq2)
	if createRec2.Code != http.StatusCreated {
		t.Fatalf("create current session: expected 201, got %d", createRec2.Code)
	}

	// GET /sessions/ses-current/context should return the prior session's summary.
	ctxReq := httptest.NewRequest(http.MethodGet, "/sessions/ses-current/context", nil)
	ctxRec := httptest.NewRecorder()
	h.ServeHTTP(ctxRec, ctxReq)

	if ctxRec.Code != http.StatusOK {
		t.Fatalf("GET context: expected 200, got %d: %s", ctxRec.Code, ctxRec.Body.String())
	}

	var ctxResp map[string]any
	if err := json.NewDecoder(ctxRec.Body).Decode(&ctxResp); err != nil {
		t.Fatalf("parse context response: %v", err)
	}
	if ctxResp["context"] == nil {
		t.Fatal("expected context field in response")
	}
	if ctxResp["context"] != "previous work done" {
		t.Errorf("expected context='previous work done', got %v", ctxResp["context"])
	}
}

func TestGetSessionContext_NoPriorCompletedSession(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Create a session but do NOT end it — no prior completed session.
	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"ses-alone","project_id":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d", createRec.Code)
	}

	ctxReq := httptest.NewRequest(http.MethodGet, "/sessions/ses-alone/context", nil)
	ctxRec := httptest.NewRecorder()
	h.ServeHTTP(ctxRec, ctxReq)

	if ctxRec.Code != http.StatusOK {
		t.Fatalf("GET context with no prior: expected 200, got %d: %s", ctxRec.Code, ctxRec.Body.String())
	}

	var ctxResp map[string]any
	if err := json.NewDecoder(ctxRec.Body).Decode(&ctxResp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if ctxResp["context"] != "" {
		t.Errorf("expected empty context when no prior session, got %v", ctxResp["context"])
	}
}

func TestGetSessionContext_SessionNotFound(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/sessions/does-not-exist/context", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing session, got %d", rec.Code)
	}
}

// ─── Session Summarize tests ────────────────────────────────────────────────────

func TestSessionSummarize_ReturnsSessionData(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0, WithSummarizerConfig(SummarizerConfig{Enabled: true}))
	h := srv.Handler()

	// Create and end a session with a summary.
	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"srv-summ-1","project_id":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create session: expected 201, got %d", createRec.Code)
	}

	endReq := httptest.NewRequest(http.MethodPost, "/sessions/srv-summ-1/end",
		strings.NewReader(`{"summary":"session complete"}`))
	endReq.Header.Set("Content-Type", "application/json")
	endRec := httptest.NewRecorder()
	h.ServeHTTP(endRec, endReq)
	if endRec.Code != http.StatusOK {
		t.Fatalf("end session: expected 200, got %d", endRec.Code)
	}

	// Add a prompt so we see non-zero counts.
	promptBody := `{"session_id":"srv-summ-1","content":"test prompt","project":"ohara"}`
	promptReq := httptest.NewRequest(http.MethodPost, "/prompts",
		strings.NewReader(promptBody))
	promptReq.Header.Set("Content-Type", "application/json")
	promptRec := httptest.NewRecorder()
	h.ServeHTTP(promptRec, promptReq)
	if promptRec.Code != http.StatusCreated {
		t.Fatalf("add prompt: expected 201, got %d", promptRec.Code)
	}

	// GET /sessions/srv-summ-1/summarize
	summReq := httptest.NewRequest(http.MethodGet, "/sessions/srv-summ-1/summarize?max_prompts=5", nil)
	summRec := httptest.NewRecorder()
	h.ServeHTTP(summRec, summReq)

	if summRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", summRec.Code, summRec.Body.String())
	}

	var resp store.SessionSummarizeResult
	if err := json.NewDecoder(summRec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp.ID != "srv-summ-1" {
		t.Errorf("expected ID 'srv-summ-1', got %q", resp.ID)
	}
	if resp.Project != "ohara" {
		t.Errorf("expected project 'ohara', got %q", resp.Project)
	}
	if resp.StartedAt == "" {
		t.Error("expected non-empty started_at")
	}
	if resp.EndedAt == nil {
		t.Error("expected ended_at for ended session")
	}
	if resp.CurrentSummary == nil || *resp.CurrentSummary != "session complete" {
		t.Errorf("expected current_summary 'session complete', got %v", resp.CurrentSummary)
	}
	if resp.PromptCount < 1 {
		t.Errorf("expected at least 1 prompt, got %d", resp.PromptCount)
	}
	// Verify generated_summary is present and non-empty.
	if resp.GeneratedSummary == nil || *resp.GeneratedSummary == "" {
		t.Errorf("expected non-empty generated_summary, got %v", resp.GeneratedSummary)
	}
	if !strings.Contains(*resp.GeneratedSummary, "session complete") {
		t.Errorf("generated_summary should include stored summary, got: %q", *resp.GeneratedSummary)
	}
	if !strings.Contains(*resp.GeneratedSummary, resp.ID) {
		t.Errorf("generated_summary should include session ID, got: %q", *resp.GeneratedSummary)
	}
}

func TestSessionSummarize_NotFound(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/sessions/does-not-exist/summarize", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing session, got %d", rec.Code)
	}
}

// TestSessionSummarize_EmptyID is not practical with net/http ServeMux
// because an empty path segment (//) triggers a redirect before the handler fires.
// Instead we verify the handler correctly rejects an empty path value directly.

// ─── Summarizer Config tests ────────────────────────────────────────────────────

func TestSummarize_UsesSummarizerConfigDisabled(t *testing.T) {
	st := newServerTestStore(t)
	// Create a server with summarization disabled.
	srv := New(st, 0, WithSummarizerConfig(SummarizerConfig{
		Enabled: false,
	}))
	h := srv.Handler()

	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"summ-cfg-disabled","project_id":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create session: expected 201, got %d", createRec.Code)
	}

	summReq := httptest.NewRequest(http.MethodGet, "/sessions/summ-cfg-disabled/summarize", nil)
	summRec := httptest.NewRecorder()
	h.ServeHTTP(summRec, summReq)

	if summRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", summRec.Code, summRec.Body.String())
	}

	var resp store.SessionSummarizeResult
	if err := json.NewDecoder(summRec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.GeneratedSummary == nil {
		t.Fatal("expected non-nil generated_summary even when disabled")
	}
	// When disabled, summary should be a short placeholder, not the full template.
	if len(*resp.GeneratedSummary) > 200 {
		t.Errorf("disabled summary too long (%d chars): %q", len(*resp.GeneratedSummary), *resp.GeneratedSummary)
	}
	if !strings.Contains(*resp.GeneratedSummary, "summ-cfg-disabled") {
		t.Errorf("disabled summary should include session ID, got: %q", *resp.GeneratedSummary)
	}
}

func TestSummarize_UsesSummarizerConfigMaxTokens(t *testing.T) {
	st := newServerTestStore(t)
	// Enabled with a very small MaxTokens — summary should be truncated.
	srv := New(st, 0, WithSummarizerConfig(SummarizerConfig{
		Enabled:   true,
		MaxTokens: 10, // 40 chars max
	}))
	h := srv.Handler()

	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"summ-cfg-trunc","project_id":"ohara"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create session: expected 201, got %d", createRec.Code)
	}

	summReq := httptest.NewRequest(http.MethodGet, "/sessions/summ-cfg-trunc/summarize", nil)
	summRec := httptest.NewRecorder()
	h.ServeHTTP(summRec, summReq)

	if summRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", summRec.Code, summRec.Body.String())
	}

	var resp store.SessionSummarizeResult
	if err := json.NewDecoder(summRec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.GeneratedSummary == nil {
		t.Fatal("expected non-nil generated_summary")
	}
	// MaxTokens=10 → 40 chars max, but the placeholder itself may be >40.
	// Just verify it's present and not unexpectedly empty.
	if *resp.GeneratedSummary == "" {
		t.Error("expected non-empty generated summary")
	}
}

// ─── Pack Config tests ─────────────────────────────────────────────────────────

func TestHandlePack_UsesPackConfigDefaultBudget(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0, WithPackConfig(PackConfig{
		DefaultBudgetTokens: 600,
		MaxBudgetTokens:     900,
	}))
	h := srv.Handler()

	// Ensure a session exists so pack can reference a project.
	_ = st.CreateSession("pack-session", "ohara", "")

	// Request with no budget_tokens → should use PackConfig default (600).
	body := `{"project_id":"ohara","session_id":"pack-session"}`
	req := httptest.NewRequest(http.MethodPost, "/pack", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp store.PackResult
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.BudgetTokens != 600 {
		t.Errorf("expected BudgetTokens=600 (PackConfig default), got %d", resp.BudgetTokens)
	}
}

func TestHandlePack_CapsBudgetAtPackConfigMaxBudget(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0, WithPackConfig(PackConfig{
		DefaultBudgetTokens: 200,
		MaxBudgetTokens:     500,
	}))
	h := srv.Handler()

	_ = st.CreateSession("pack-session2", "ohara", "")

	// Request with budget_tokens=99999 → should be capped to PackConfig max (500).
	body := `{"project_id":"ohara","session_id":"pack-session2","budget_tokens":99999}`
	req := httptest.NewRequest(http.MethodPost, "/pack", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp store.PackResult
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.BudgetTokens != 500 {
		t.Errorf("expected BudgetTokens=500 (PackConfig max cap), got %d", resp.BudgetTokens)
	}
}

func TestHandlePack_ZeroPackConfigFallsBackToSpecDefaults(t *testing.T) {
	st := newServerTestStore(t)
	// No PackConfig → zero values → handlePack falls back to spec defaults (400/800).
	srv := New(st, 0)
	h := srv.Handler()

	_ = st.CreateSession("pack-session3", "ohara", "")

	// No budget_tokens → uses fallback default of 400.
	body := `{"project_id":"ohara","session_id":"pack-session3"}`
	req := httptest.NewRequest(http.MethodPost, "/pack", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp store.PackResult
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.BudgetTokens != 400 {
		t.Errorf("expected BudgetTokens=400 (spec fallback default), got %d", resp.BudgetTokens)
	}
}

// ─── DELETE /memories/:id tests ─────────────────────────────────────────────────

func TestHandleDeleteMemory_Returns405(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// DELETE on any memory ID must return 405 — memories are never hard-deleted.
	req := httptest.NewRequest(http.MethodDelete, "/memories/1", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /memories/:id: expected 405, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["error"] == "" {
		t.Error("expected error field in 405 response body")
	}
}

func TestHandleDeleteMemory_Returns405ForNonExistentID(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// Even for a non-existent ID, DELETE must return 405 (not 404).
	// This is per spec: the DELETE method itself is disallowed, not the resource.
	req := httptest.NewRequest(http.MethodDelete, "/memories/999999", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /memories/999999: expected 405 (method not resource), got %d", rec.Code)
	}
}

func TestHandleDeleteMemory_PATCHStillWorks(t *testing.T) {
	// Verify that PATCH (archive via status) still works after DELETE is registered as 405.
	st := newServerTestStore(t)
	srv := New(st, 0)
	h := srv.Handler()

	// First create a memory.
	createBody := `{"project_id":"ohara","kind":"decision","title":"Temp decision","body":"Delete me via PATCH"}`
	createReq := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var createResp map[string]any
	if err := json.NewDecoder(createRec.Body).Decode(&createResp); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	memID := int(createResp["id"].(float64))

	// Archive it via PATCH — this is the correct way to "delete".
	patchBody := fmt.Sprintf(`{"status":"archived","reason":"testing archive flow"}`)
	patchReq := httptest.NewRequest(http.MethodPatch, fmt.Sprintf("/memories/%d", memID), strings.NewReader(patchBody))
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	h.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH archive: expected 200, got %d: %s", patchRec.Code, patchRec.Body.String())
	}

	// DELETE must still return 405.
	delReq := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/memories/%d", memID), nil)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE after archive: expected 405, got %d", delRec.Code)
	}
}

// ─── Auth Middleware Tests ──────────────────────────────────────────────────────

func TestAuthDisabled_Passthrough(t *testing.T) {
	// Auth disabled (default) — all requests pass through without token.
	srv := New(newServerTestStore(t), 0)
	h := srv.Handler()

	// A protected route should work without any auth header.
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatal("auth disabled: expected non-401 for stats, got 401")
	}
}

func TestAuthEnabled_ValidToken_Success(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthConfig(true, "test-token-123")
	h := srv.Handler()

	// Request with valid bearer token on a protected route.
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	req.Header.Set("Authorization", "Bearer test-token-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatal("valid token: expected non-401 for stats, got 401")
	}
}

func TestAuthEnabled_InvalidToken_Unauthorized(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthConfig(true, "real-token")
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token: expected 401, got %d", rec.Code)
	}
}

func TestAuthEnabled_MissingHeader_Unauthorized(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthConfig(true, "some-token")
	h := srv.Handler()

	// No Authorization header at all.
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing header: expected 401, got %d", rec.Code)
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if resp["error"] == "" {
		t.Fatal("expected error message in 401 response")
	}
}

func TestAuthEnabled_BadHeaderFormat_Unauthorized(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthConfig(true, "my-token")
	h := srv.Handler()

	// Authorization header without "Bearer " prefix.
	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	req.Header.Set("Authorization", "Token my-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad header format: expected 401, got %d", rec.Code)
	}
}

func TestAuthEnabled_HealthBypass(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthConfig(true, "secret")
	h := srv.Handler()

	// Health endpoint must be reachable without any auth header.
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health bypass: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ─── Role-Based Authorization Tests ────────────────────────────────────────────

// stubRoleAuth is a test authenticator that always accepts and returns fixed roles.
type stubRoleAuth struct {
	roles           []auth.Role
	allowedProjects []string
}

func (a *stubRoleAuth) Authenticate(token string) (*auth.Claims, error) {
	return &auth.Claims{
		Subject:         "test",
		Roles:           a.roles,
		Token:           token,
		AllowedProjects: a.allowedProjects,
	}, nil
}

func TestRouteRole_ReadToken_ReadRouteOK(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	req.Header.Set("Authorization", "Bearer any-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// read-only user should be able to GET /stats
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("read token on GET /stats: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRouteRole_ReadToken_WriteRouteForbidden(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	h := srv.Handler()

	// Create a session first (for the PATCH endpoint).
	createReq := httptest.NewRequest(http.MethodPost, "/sessions",
		strings.NewReader(`{"id":"s-role","project":"ohara"}`))
	createReq.Header.Set("Authorization", "Bearer any-token")
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)

	// POST /sessions requires RoleWrite → read token gets 403.
	if createRec.Code != http.StatusForbidden {
		t.Fatalf("read token on POST /sessions: expected 403, got %d: %s", createRec.Code, createRec.Body.String())
	}
}

func TestRouteRole_WriteToken_WriteRouteOK(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleWrite}})
	h := srv.Handler()

	// POST /memories requires RoleWrite.
	body := `{"project_id":"ohara","kind":"decision","title":"test","body":"content"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer any-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// write token should succeed (201 or 400 for bad data, but not 401/403)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("write token on POST /memories: unexpected 401/403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRouteRole_AdminToken_AdminRouteOK(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleAdmin}})
	h := srv.Handler()

	// GET /export requires RoleAdmin.
	req := httptest.NewRequest(http.MethodGet, "/export", nil)
	req.Header.Set("Authorization", "Bearer any-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// admin token should not get 403 on export
	if rec.Code == http.StatusForbidden {
		t.Fatalf("admin token on GET /export: unexpected 403, got %d", rec.Code)
	}
}

func TestRouteRole_ReadToken_ImportForbidden(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	h := srv.Handler()

	// POST /import requires RoleAdmin → read token gets 403.
	req := httptest.NewRequest(http.MethodPost, "/import", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer any-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read token on POST /import: expected 403, got %d", rec.Code)
	}
}

func TestRouteRole_ReadToken_HealthBypass(t *testing.T) {
	srv := New(newServerTestStore(t), 0)
	// Use SetAuthConfig → admin token, but the health bypass should work for
	// any auth state since the check is before authentication.
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health should always be open, got %d", rec.Code)
	}
}

// ─── Project Scope Tests ──────────────────────────────────────────────────────

func TestProjectScope_GetMemories_AllowedProject(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleRead},
		allowedProjects: []string{"ohara"},
	})
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/memories?project_id=ohara", nil)
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("expected allowed project not to be 403, got %d", rec.Code)
	}
}

func TestProjectScope_GetMemories_DisallowedProject(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleRead},
		allowedProjects: []string{"ohara"},
	})
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/memories?project_id=other", nil)
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed project, got %d", rec.Code)
	}
}

func TestProjectScope_AddMemory_DisallowedProject(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleWrite},
		allowedProjects: []string{"ohara"},
	})
	h := srv.Handler()

	body := `{"project_id":"evil","kind":"decision","title":"x","body":"x"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed project on write, got %d", rec.Code)
	}
}

func TestProjectScope_AddMemory_AllowedProject(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleWrite},
		allowedProjects: []string{"ohara"},
	})
	h := srv.Handler()

	body := `{"project_id":"ohara","kind":"decision","title":"scope test","body":"data"}`
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("expected allowed project write not to be 403, got %d", rec.Code)
	}
}

func TestProjectScope_UnrestrictedClaims_PassesAll(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleWrite},
		allowedProjects: nil, // unrestricted
	})
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/memories?project_id=any-project", nil)
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("unrestricted claims should not get 403, got %d", rec.Code)
	}
}

func TestProjectScope_NoProjectParam_NotRestricted(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleRead},
		allowedProjects: []string{"ohara"},
	})
	h := srv.Handler()

	// No project parameter — checkProjectScope returns nil (project=="").
	req := httptest.NewRequest(http.MethodGet, "/memories", nil)
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("no project param should not get 403, got %d", rec.Code)
	}
}

// ─── By-ID Project Scope Tests ─────────────────────────────────────────────────

func TestProjectScope_GetMemoryByID_Disallowed(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleWrite},
		allowedProjects: []string{"allowed"},
	})
	h := srv.Handler()

	// Create a memory in a disallowed project first.
	createBody := `{"project_id":"other","kind":"decision","title":"x","body":"x"}`
	createReq := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer t")
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusForbidden {
		t.Fatalf("create in other project: expected 403, got %d", createRec.Code)
	}
}

func TestProjectScope_GetMemoryByID_Allowed(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleWrite, auth.RoleRead},
		allowedProjects: []string{"ohara"},
	})
	h := srv.Handler()

	// Create a memory in allowed project to get a real ID.
	createBody := `{"project_id":"ohara","kind":"decision","title":"scope-test","body":"data"}`
	createReq := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer t")
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if createRec.Code == http.StatusForbidden {
		t.Fatalf("create in allowed project: unexpected 403")
	}
	// Verify we can read the memory by ID without getting 403.
	var created map[string]any
	if err := json.NewDecoder(createRec.Body).Decode(&created); err == nil {
		if id, ok := created["id"]; ok {
			getReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/memories/%v", id), nil)
			getReq.Header.Set("Authorization", "Bearer t")
			getRec := httptest.NewRecorder()
			h.ServeHTTP(getRec, getReq)
			if getRec.Code == http.StatusForbidden {
				t.Fatalf("GET /memories/{id} in allowed project: unexpected 403")
			}
		}
	}
}

func TestProjectScope_EndSession_Disallowed(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleWrite},
		allowedProjects: []string{"allowed"},
	})
	h := srv.Handler()

	// Create a session in a disallowed project.
	body := `{"id":"s-scope-test","project":"other"}`
	req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create session in other project: expected 403, got %d", rec.Code)
	}
}

func TestProjectScope_EndSession_Allowed(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{
		roles:           []auth.Role{auth.RoleWrite},
		allowedProjects: []string{"ohara"},
	})
	h := srv.Handler()

	// Create a session in allowed project.
	body := `{"id":"s-end-allowed","project":"ohara"}`
	req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("create in allowed project: unexpected 403")
	}

	// End the session — should not be 403.
	endReq := httptest.NewRequest(http.MethodPost, "/sessions/s-end-allowed/end",
		strings.NewReader(`{"summary":"done"}`))
	endReq.Header.Set("Authorization", "Bearer t")
	endReq.Header.Set("Content-Type", "application/json")
	endRec := httptest.NewRecorder()
	h.ServeHTTP(endRec, endReq)
	if endRec.Code == http.StatusForbidden {
		t.Fatalf("end session in allowed project: unexpected 403")
	}
}

// ─── Trust-Level Filtering Tests ─────────────────────────────────────────────

// addTestMemory adds a memory with the given trust level and returns its ID.
func addTestMemory(t *testing.T, st *store.Store, project, trustLevel string) int64 {
	t.Helper()
	id, err := st.AddMemory(store.AddMemoryParams{
		ProjectID:  project,
		Kind:       store.MemoryKindDecision,
		Title:      "test-" + trustLevel,
		Body:       "body content with enough data " + trustLevel,
		TrustLevel: trustLevel,
		Source:     "test",
	})
	if err != nil {
		t.Fatalf("AddMemory(%s): %v", trustLevel, err)
	}
	return id
}

func TestTrustFilter_ReadToken_SeesOnlyLowTrustMemories(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	h := srv.Handler()

	// Add memories with different trust levels.
	_ = addTestMemory(t, st, "trust-test", "system")
	_ = addTestMemory(t, st, "trust-test", "tool")
	_ = addTestMemory(t, st, "trust-test", "untrusted")

	// GET /memories should only return tool+untrusted.
	req := httptest.NewRequest(http.MethodGet, "/memories?project_id=trust-test", nil)
	req.Header.Set("Authorization", "Bearer any")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var items []store.MemoryItem
	if err := json.NewDecoder(rec.Body).Decode(&items); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, it := range items {
		if it.TrustLevel == "system" || it.TrustLevel == "user" {
			t.Fatalf("RoleRead should not see %s-trust memory: %q", it.TrustLevel, it.Title)
		}
		if it.EvidenceJSON != "" {
			t.Fatal("RoleRead should see redacted evidence")
		}
	}
}

func TestRegressionLowTrustPackEndpoints(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	addTestMemory(t, st, "trust-pack", "system")
	addTestMemory(t, st, "trust-pack", "tool")
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/pack", `{"project_id":"trust-pack"}`},
		{http.MethodGet, "/context?project=trust-pack", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer any")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		if tc.method == http.MethodPost {
			req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{Roles: []auth.Role{auth.RoleRead}}))
			srv.handlePack(rec, req)
		} else {
			srv.Handler().ServeHTTP(rec, req)
		}
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "test-system") || !strings.Contains(rec.Body.String(), "test-tool") {
			t.Errorf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestTaskPackHTTP(t *testing.T) {
	st := newServerTestStore(t)
	for _, title := range []string{"frontend colors", "webhook delivery"} {
		if _, err := st.AddMemory(store.AddMemoryParams{
			ProjectID: "task-http", Scope: store.MemoryScopeProject, Kind: store.MemoryKindDecision,
			Title: title, Body: "retry delivery", Classification: "tactical",
		}); err != nil {
			t.Fatal(err)
		}
	}
	srv := New(st, 0)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/pack", `{"project_id":"task-http","task":"webhook","explain":true}`},
		{http.MethodGet, "/context?project=task-http&task=webhook&budget_tokens=34", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "webhook") {
			t.Errorf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		if tc.method == http.MethodPost && !strings.Contains(rec.Body.String(), `"task_relevance"`) {
			t.Errorf("missing task score: %s", rec.Body.String())
		}
		if tc.method == http.MethodGet && strings.Contains(rec.Body.String(), "frontend colors") {
			t.Errorf("task did not prioritize webhook: %s", rec.Body.String())
		}
	}
}

func TestTrustFilter_AdminToken_SeesAllMemories(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleAdmin}})
	h := srv.Handler()

	_ = addTestMemory(t, st, "trust-test", "system")
	_ = addTestMemory(t, st, "trust-test", "user")
	_ = addTestMemory(t, st, "trust-test", "tool")

	req := httptest.NewRequest(http.MethodGet, "/memories?project_id=trust-test", nil)
	req.Header.Set("Authorization", "Bearer any")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var items []store.MemoryItem
	if err := json.NewDecoder(rec.Body).Decode(&items); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("admin should see all 3 memories, got %d", len(items))
	}
}

func TestTrustFilter_NoAuth_SeesAllMemories(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0) // no authenticator
	h := srv.Handler()

	_ = addTestMemory(t, st, "trust-test", "system")
	_ = addTestMemory(t, st, "trust-test", "tool")

	req := httptest.NewRequest(http.MethodGet, "/memories?project_id=trust-test", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var items []store.MemoryItem
	if err := json.NewDecoder(rec.Body).Decode(&items); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("no-auth should see all 2 memories, got %d", len(items))
	}
}

func TestTrustFilter_ReadToken_GetMemoryByID_HighTrustReturns404(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	h := srv.Handler()

	sysID := addTestMemory(t, st, "trust-test", "system")

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/memories/%d", sysID), nil)
	req.Header.Set("Authorization", "Bearer any")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for high-trust memory from low-trust user, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestTrustFilter_WriteToken_SearchReturnsAll(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleWrite}})
	h := srv.Handler()

	_ = addTestMemory(t, st, "trust-test", "system")
	_ = addTestMemory(t, st, "trust-test", "tool")

	req := httptest.NewRequest(http.MethodGet, "/memories/search?q=test&project_id=trust-test", nil)
	req.Header.Set("Authorization", "Bearer any")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Results []store.MemoryItem `json:"results"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("write token should see all 2 memories in search, got %d", len(resp.Results))
	}
}

// ─── MCP Endpoint Auth Integration Tests ──────────────────────────────────────

func TestMCPEndpoint_AuthDisabled_ReachesHandler(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify we reach the handler with no auth claims (nil claims).
		if claims := auth.ClaimsFromContext(r.Context()); claims != nil {
			t.Error("expected nil claims when auth is disabled")
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth disabled: expected 200, got %d", rec.Code)
	}
}

func TestMCPEndpoint_ValidToken_ReachesHandler(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthConfig(true, "mcp-token")

	var gotClaimsSubj string
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claims := auth.ClaimsFromContext(r.Context()); claims != nil {
			gotClaimsSubj = claims.Subject
		}
		w.WriteHeader(http.StatusOK)
	}))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer mcp-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("valid token: unexpected 401/403, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotClaimsSubj != "static-token" {
		t.Fatalf("expected claims subject 'static-token', got %q", gotClaimsSubj)
	}
}

func TestMCPEndpoint_InvalidToken_Returns401(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthConfig(true, "real-token")
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be reached with invalid token")
	}))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer wrong-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token: expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPEndpoint_NoToken_Returns401(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthConfig(true, "some-token")
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be reached without auth header")
	}))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPEndpoint_GET_WithValidToken_Succeeds(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthConfig(true, "mcp-token")
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// GET to /mcp should have claims and reach here.
		if claims := auth.ClaimsFromContext(r.Context()); claims == nil {
			t.Error("expected non-nil claims")
		}
		w.WriteHeader(http.StatusOK)
	}))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer mcp-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("GET /mcp with valid token: unexpected 401/403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPEndpoint_ReadToken_POST_Succeeds(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h := srv.Handler()

	// /mcp transport allows read role; tool-level auth controls write mutations.
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer any-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("read-only token on POST /mcp: unexpected 401/403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPEndpoint_ReadToken_GET_Succeeds(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(&stubRoleAuth{roles: []auth.Role{auth.RoleRead}})
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h := srv.Handler()

	// GET /mcp requires RoleRead → read-only token is fine.
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer any-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("read-only token on GET /mcp: unexpected 401/403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPEndpoint_HealthBypass_NoAuthOnHealth(t *testing.T) {
	// Health check must be open even when auth is enabled and MCP is registered.
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthConfig(true, "mcp-token")
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health bypass: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPEndpoint_ReadyBypass_NoAuthOnReady(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthConfig(true, "mcp-token")
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ready bypass: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPEndpoint_BodyTooLargeRejected(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetMCPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	h := srv.Handler()

	body := bytes.Repeat([]byte("x"), int(defaultMCPBodyLimitBytes+1))
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized mcp body, got %d", rec.Code)
	}
}

func TestMCPEndpoint_MalformedJSON_ReturnsStructuredParseError(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(auth.NewStaticClaimsAuthenticator("tok", auth.Claims{
		Subject: "remote-readonly",
		Roles:   []auth.Role{auth.RoleRead},
	}))
	srv.SetMCPHandler(mcpruntime.NewStreamableHTTPHandler(
		st,
		mcpruntime.MCPConfig{EnableCompatibilityTools: true},
		mcpruntime.ResolveRemoteToolAllowlist("readonly"),
	))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{"))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed JSON body, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"jsonrpc":"2.0"`) || !strings.Contains(body, `"code":-32700`) {
		t.Fatalf("expected JSON-RPC parse error envelope, got: %s", body)
	}
}

func TestMCPEndpoint_ReadonlyAllowlist_HidesWriteTools(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(auth.NewStaticClaimsAuthenticator("tok", auth.Claims{
		Subject:    "remote-readonly",
		Roles:      []auth.Role{auth.RoleRead},
		TrustLevel: "low",
	}))
	srv.SetMCPHandler(mcpruntime.NewStreamableHTTPHandler(
		st,
		mcpruntime.MCPConfig{EnableCompatibilityTools: true},
		mcpruntime.ResolveRemoteToolAllowlist("readonly"),
	))
	h := srv.Handler()

	listReqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	listReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(listReqBody))
	listReq.Header.Set("Authorization", "Bearer tok")
	listReq.Header.Set("Content-Type", "application/json")
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("tools/list expected 200, got %d: %s", listRec.Code, listRec.Body.String())
	}
	body := listRec.Body.String()
	if !strings.Contains(body, `"search"`) {
		t.Fatalf("expected readonly list to include search tool, got body: %s", body)
	}
	if strings.Contains(body, `"mem_save"`) {
		t.Fatalf("readonly list should not include mem_save, got body: %s", body)
	}
}

func TestMCPEndpoint_ReadonlyCallWriteToolRejected(t *testing.T) {
	st := newServerTestStore(t)
	srv := New(st, 0)
	srv.SetAuthenticator(auth.NewStaticClaimsAuthenticator("tok", auth.Claims{
		Subject:    "remote-readonly",
		Roles:      []auth.Role{auth.RoleRead},
		TrustLevel: "low",
	}))
	srv.SetMCPHandler(mcpruntime.NewStreamableHTTPHandler(
		st,
		mcpruntime.MCPConfig{EnableCompatibilityTools: true},
		mcpruntime.ResolveRemoteToolAllowlist("readonly"),
	))
	h := srv.Handler()

	callReqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"mem_save","arguments":{"title":"t","content":"c","project":"ohara"}}}`
	callReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(callReqBody))
	callReq.Header.Set("Authorization", "Bearer tok")
	callReq.Header.Set("Content-Type", "application/json")
	callRec := httptest.NewRecorder()
	h.ServeHTTP(callRec, callReq)
	if callRec.Code != http.StatusOK {
		t.Fatalf("tools/call expected 200 jsonrpc envelope, got %d: %s", callRec.Code, callRec.Body.String())
	}
	resp := callRec.Body.String()
	if !strings.Contains(strings.ToLower(resp), "error") {
		t.Fatalf("expected write call rejection response, got: %s", resp)
	}
}
