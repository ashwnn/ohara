// Package store implements the persistent memory engine for Ohara.
// memories.go contains the CRUD operations for memory_items (Ohara v2 spec).
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ashwnn/ohara/internal/redact"
)

func notExpiredSQL(alias string) string {
	if alias != "" {
		alias += "."
	}
	col := alias + "expires_at"
	return "(" + col + " IS NULL OR " + col + " = '' OR julianday(" + col + ") IS NULL OR julianday(" + col + ") > julianday('now'))"
}

func validAtSQL(alias string) string {
	if alias != "" {
		alias += "."
	}
	return fmt.Sprintf(`(%[1]svalid_from IS NULL OR %[1]svalid_from = '' OR julianday(%[1]svalid_from) <= julianday(?))
 AND (%[1]svalid_to IS NULL OR %[1]svalid_to = '' OR julianday(%[1]svalid_to) > julianday(?))`, alias)
}

func unreplacedSQL(alias string) string {
	if alias != "" {
		alias += "."
	}
	return "(" + alias + "superseded_by IS NULL OR " + alias + "superseded_by = 0)"
}

func derivedSourceEligibleSQL(alias string) string {
	if alias == "" {
		alias = "memory_items"
	}
	return fmt.Sprintf(`%[1]s.status <> 'revoked' AND %[1]s.revoked_at = '' AND (%[1]s.derived_from IS NULL OR EXISTS (
		SELECT 1 FROM memory_items dream_source
		WHERE dream_source.id = %[1]s.derived_from AND dream_source.status = 'active' AND dream_source.revoked_at = ''
		  AND %[2]s AND %[3]s AND %[4]s
		  AND (dream_source.superseded_at IS NULL OR dream_source.superseded_at = '')
	))`, alias, notExpiredSQL("dream_source"), unreplacedSQL("dream_source"), validAtSQL("dream_source"))
}

// memoryAuditAction values for audit_log.action.
const (
	auditActionCreate  = "create"
	auditActionUpdate  = "update"
	auditActionArchive = "archive"
)

// logMemoryAudit writes an audit log entry for a memory operation.
// It runs inside the same transaction as the triggering write so the audit
// record and the memory change are atomic.
func (s *Store) logMemoryAudit(tx *sql.Tx, memoryID int64, action, actorID, sessionID, trustLevel, reason string) error {
	snapshot, _ := json.Marshal(map[string]any{
		"id":    memoryID,
		"actor": actorID,
		"kind":  action, // action is also stored in snapshot for post-hoc analysis
	})
	return appendAuditLogTx(tx, AuditLogEntry{ObsID: fmt.Sprintf("mem-%d", memoryID),
		Action: action, ActorID: actorID, SessionID: sessionID, TrustLevel: trustLevel,
		Reason: reason, Snapshot: string(snapshot)})
}

// LogAudit records a handler-level audit log entry for a non-memory mutation.
// It is called from HTTP and MCP handlers after successful mutations.
// The snapshot includes project context for cross-reference.
func (s *Store) LogAudit(obsID, action, actorID, sessionID, project string) error {
	snapshot, _ := json.Marshal(map[string]string{
		"project": project,
		"action":  action,
	})
	return s.withTx(func(tx *sql.Tx) error {
		return appendAuditLogTx(tx, AuditLogEntry{ObsID: obsID, Action: action, ActorID: actorID,
			SessionID: sessionID, Snapshot: string(snapshot)})
	})
}

// AddMemory creates a new memory item and returns its ID.
// It enforces body size limits per kind and records the initial revision.
func (s *Store) AddMemory(p AddMemoryParams) (int64, error) {
	return s.addMemory(p, nil)
}

func (s *Store) addMemory(p AddMemoryParams, existingTx *sql.Tx) (int64, error) {
	if _, err := applyEnvelopeDefaults(&p); err != nil {
		return 0, err
	}
	p.SourceType = inferSourceType(p.SourceType, p.Source, p.WrittenBy)

	// Validate kind
	if !ValidMemoryKinds[p.Kind] {
		return 0, fmt.Errorf("invalid memory kind %q", p.Kind)
	}

	// Normalize project
	projectID, _ := NormalizeProject(p.ProjectID)

	// Strip <private>...</private> tags before persisting anything.
	// This is the binary-side enforcement: the plugin also strips these tags,
	// but we need a second layer so no private content ever hits the DB.
	// Apply regex-based secret redaction first (GitHub tokens, OpenAI keys, etc.),
	// then strip private tags as the final layer.
	// Enforce body size limit per kind using token-based truncation.
	title := stripPrivateTags(redact.Redact(p.Title))
	body := TruncateBodyToTokenLimit(stripPrivateTags(redact.Redact(p.Body)), p.Kind)

	// Normalize scope
	scope := normalizeScopeAlias(p.Scope)
	if scope == "" {
		if isGlobalKind(p.Kind) {
			scope = MemoryScopeGlobal
		} else {
			scope = MemoryScopeProject
		}
	}

	// Set defaults
	if p.Source == "" {
		p.Source = "agent"
	}
	if p.ActorID == "" {
		p.ActorID = "agent"
	}
	if p.Classification == "" {
		p.Classification = defaultClassificationForKind(p.Kind)
	}
	if p.WrittenBy == "" {
		switch p.Source {
		case "import":
			p.WrittenBy = "import"
		case "consolidation":
			p.WrittenBy = "consolidation"
		default:
			if strings.EqualFold(p.ActorID, "user") {
				p.WrittenBy = "user"
			} else {
				p.WrittenBy = "agent"
			}
		}
	}
	if p.TrustLevel == "" {
		p.TrustLevel = "system"
	}
	p.TrustLevel = EnforceWriteTrustPolicy(p.SourceType, p.TrustLevel)
	if p.ConsolidatedFrom != "" {
		p.TrustLevel = EnforceWriteTrustPolicy("consolidation", p.TrustLevel)
	}
	if p.initialStatus == "" && existingTx == nil && p.IdempotencyKey == "" && strings.EqualFold(strings.TrimSpace(os.Getenv("OHARA_WRITE_MODE")), "idempotent") {
		commit := ""
		var env MemoryEnvelope
		if json.Unmarshal([]byte(p.EvidenceJSON), &env) == nil {
			commit = env.Evidence.GitCommit
		}
		base := strings.Join([]string{projectID, scope, p.Title, hashNormalized(body), commit, p.SessionID}, "|")
		p.IdempotencyKey = hashNormalized(base)
	}

	tagsJSON := "[]"
	if len(p.Tags) > 0 {
		if data, err := json.Marshal(p.Tags); err == nil {
			tagsJSON = string(data)
		}
	}

	// Auto-assign expires_at for discovery and postmortem memory kinds.
	expiresAt := MemoryExpiresAt(p.Kind)
	if p.initialStatus == MemoryStatusCandidate {
		expiresAt = nil
	} else if p.derivedFrom != nil {
		expiresAt = p.dreamExpiresAt
	} else if p.ExpiresAt != "" {
		expiresAt = &p.ExpiresAt
	}

	if strings.TrimSpace(p.IdempotencyKey) != "" {
		var existingID int64
		q := s.db.QueryRow
		if existingTx != nil {
			q = existingTx.QueryRow
		}
		err := q(`SELECT id FROM memory_items WHERE project_id = ? AND idempotency_key = ? AND derived_from IS ? ORDER BY id DESC LIMIT 1`,
			projectID, p.IdempotencyKey, p.derivedFrom).Scan(&existingID)
		if err == nil && existingID > 0 {
			return existingID, nil
		}
	}

	var memoryID int64
	write := func(tx *sql.Tx) error {
		parents, err := s.derivationParents(tx, projectID, p.derivedFrom, p.ConsolidatedFrom)
		if err != nil {
			return err
		}
		for _, parent := range parents {
			if TrustRank(parent.TrustLevel) < TrustRank(p.TrustLevel) {
				p.TrustLevel = normalizeTrust(parent.TrustLevel)
			}
		}
		res, err := s.execHook(tx,
			`INSERT INTO memory_items (project_id, actor_id, kind, scope, title, body, tags, source, status, expires_at,
			 domain, evidence_json, applies_to_json, related_json, session_id, trust_level,
			 classification, written_by, trigger_condition, utility_weight, consolidated_from, idempotency_key, dream_keys, derived_from, source_type, origin_revision)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			projectID, p.ActorID, p.Kind, scope, title, body, tagsJSON, p.Source, firstNonEmpty(p.initialStatus, MemoryStatusActive), expiresAt,
			p.Domain, p.EvidenceJSON, p.AppliesToJSON, p.RelatedJSON, p.SessionID, p.TrustLevel,
			p.Classification, p.WrittenBy, p.TriggerCondition, p.UtilityWeight, p.ConsolidatedFrom, p.IdempotencyKey,
			stripPrivateTags(redact.Redact(p.dreamKeys)), p.derivedFrom, p.SourceType, p.OriginRevision,
		)
		if err != nil {
			return err
		}
		memoryID, err = res.LastInsertId()
		if err != nil {
			return err
		}
		for _, parent := range parents {
			revision := parent.UpdatedAt
			relation := "consolidated_from"
			if p.derivedFrom != nil && *p.derivedFrom == parent.ID {
				relation = "derived_from"
				revision = firstNonEmpty(p.parentRevision, revision)
			}
			if err := s.recordLineageTx(tx, memoryID, parent.ID, relation, revision); err != nil {
				return err
			}
		}

		// Record initial revision
		titleJSON, _ := json.Marshal(title)
		bodyJSON, _ := json.Marshal(body)
		_, err = s.execHook(tx,
			`INSERT INTO memory_revisions (memory_id, actor_id, field, old_value, new_value, reason)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			memoryID, p.ActorID, "_created", nil, string(titleJSON), "Initial creation",
		)
		if err != nil {
			return err
		}
		_, err = s.execHook(tx,
			`INSERT INTO memory_revisions (memory_id, actor_id, field, old_value, new_value, reason)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			memoryID, p.ActorID, "body", nil, string(bodyJSON), "Initial creation",
		)
		if err != nil {
			return err
		}
		// Write audit log entry for initial creation.
		if err := s.logMemoryAudit(tx, memoryID, auditActionCreate, p.ActorID, p.SessionID, p.TrustLevel, ""); err != nil {
			return err
		}
		if p.initialStatus != MemoryStatusCandidate {
			return s.enqueueDerivedJobsTx(tx, memoryID)
		}
		return nil
	}
	var err error
	if existingTx != nil {
		err = write(existingTx)
	} else {
		err = s.withTx(write)
	}
	if err != nil {
		return 0, err
	}
	return memoryID, nil
}

// GetMemory retrieves a single memory item by ID.
func (s *Store) GetMemory(id int64) (*MemoryItem, error) {
	item, err := s.PeekMemory(id)
	if err != nil {
		return nil, err
	}
	if item.Status == MemoryStatusRevoked || item.RevokedAt != "" {
		return nil, sql.ErrNoRows
	}

	// Update access stats for this retrieval (non-fatal, best-effort).
	// Synchronous to avoid SQLITE_BUSY races in tests.
	_ = s.logAccessStats(id)

	return item, nil
}

// PeekMemory retrieves a memory without recording an access.
func (s *Store) PeekMemory(id int64) (*MemoryItem, error) {
	row := s.db.QueryRow(
		`SELECT id, created_at, updated_at, project_id, actor_id, kind, scope, title, body, tags,
		        source, status, superseded_by, expires_at,
		        domain, evidence_json, applies_to_json, related_json, classification,
		        access_count, last_accessed, valid_from, valid_to, superseded_at, session_id, trust_level,
		        ingested_at, written_by,
		        trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		        source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
		        0 AS relevance_score
		 FROM memory_items WHERE id = ?`,
		id,
	)
	return s.scanMemoryItem(row)
}

// logAccessStats updates access_count and last_accessed for a memory item.
// This is non-fatal - errors are logged but not returned.
func (s *Store) logAccessStats(id int64) error {
	_, err := s.db.Exec(
		`UPDATE memory_items SET access_count = access_count + 1,
		 last_accessed = strftime('%Y-%m-%dT%H:%M:%f','now') WHERE id = ?`,
		id,
	)
	return err
}

// GetMemories retrieves memory items matching the given filters.
// By default (status="" or status="active"), it excludes items that have expired
// (expires_at < now). When status is explicitly set to a non-active value (e.g.,
// "archived"), expired items ARE included so they remain retrievable for explicit queries.
func (s *Store) GetMemories(projectID, scope, kind, status string, limit int) ([]MemoryItem, error) {
	if limit <= 0 {
		limit = 20
	}
	if projectID != "" {
		projectID, _ = NormalizeProject(projectID)
	}

	// Preserve original status to determine if expires_at filter should apply.
	// The expires_at filter only applies when status is implicitly or explicitly "active".
	// When status is explicitly non-active (e.g., "archived"), expired items are included.
	originalStatus := status
	if status == "" {
		status = MemoryStatusActive
	}

	query := `
		SELECT id, created_at, updated_at, project_id, actor_id, kind, scope, title, body, tags,
		       source, status, superseded_by, expires_at,
		       domain, evidence_json, applies_to_json, related_json, classification,
		       access_count, last_accessed, valid_from, valid_to, superseded_at, session_id, trust_level,
		       ingested_at, written_by,
		       trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		       source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
		       0 AS relevance_score
		FROM memory_items
		WHERE status = ?`
	args := []any{status}

	// Only filter by expires_at when querying active items.
	// Explicit non-active queries (e.g., archived) should return all matching items.
	if originalStatus == "" || originalStatus == MemoryStatusActive {
		query += " AND " + notExpiredSQL("") + " AND " + unreplacedSQL("") + " AND " + validAtSQL("")
		args = append(args, "now", "now")
	}
	query += " AND " + derivedSourceEligibleSQL("")
	args = append(args, "now", "now")

	if projectID != "" {
		query += " AND project_id = ?"
		args = append(args, projectID)
	}
	if scope != "" {
		query += " AND scope = ?"
		args = append(args, scope)
	}
	if kind != "" {
		query += " AND kind = ?"
		args = append(args, kind)
	}

	query += " ORDER BY updated_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []MemoryItem
	for rows.Next() {
		item, err := s.scanMemoryRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// UpdateMemory updates a memory item and records a revision entry.
func (s *Store) UpdateMemory(id int64, p UpdateMemoryParams) (*MemoryItem, error) {
	var updated *MemoryItem
	reindexEmbedding := false
	err := s.withTx(func(tx *sql.Tx) error {
		existing, err := s.getMemoryTx(tx, id)
		if err != nil {
			return err
		}
		if err := mutableMemory(existing); err != nil {
			return err
		}
		if p.Status != nil && *p.Status == MemoryStatusRevoked {
			return fmt.Errorf("use RevokeMemory to revoke a memory")
		}

		actorID := p.ActorID
		if actorID == "" {
			actorID = "agent"
		}

		// Build dynamic UPDATE
		setParts := []string{}
		setArgs := []any{}
		if p.Title != nil || p.Body != nil {
			setParts = append(setParts, "verified_at = ''", "verified_by = ''")
		}

		if p.Title != nil {
			reindexEmbedding = true
			title := stripPrivateTags(redact.Redact(*p.Title))
			oldJSON, _ := json.Marshal(existing.Title)
			newJSON, _ := json.Marshal(title)
			_, err := s.execHook(tx,
				`INSERT INTO memory_revisions (memory_id, actor_id, field, old_value, new_value, reason) VALUES (?, ?, ?, ?, ?, ?)`,
				id, actorID, "title", string(oldJSON), string(newJSON), nullableString(p.Reason),
			)
			if err != nil {
				return err
			}
			setParts = append(setParts, "title = ?")
			setArgs = append(setArgs, title)
		}

		if p.Body != nil {
			reindexEmbedding = true
			// Apply regex redaction before stripping private tags, then enforce body limit.
			body := TruncateBodyToTokenLimit(stripPrivateTags(redact.Redact(*p.Body)), existing.Kind)
			oldJSON, _ := json.Marshal(existing.Body)
			newJSON, _ := json.Marshal(body)
			_, err := s.execHook(tx,
				`INSERT INTO memory_revisions (memory_id, actor_id, field, old_value, new_value, reason) VALUES (?, ?, ?, ?, ?, ?)`,
				id, actorID, "body", string(oldJSON), string(newJSON), nullableString(p.Reason),
			)
			if err != nil {
				return err
			}
			setParts = append(setParts, "body = ?")
			setArgs = append(setArgs, body)
		}

		if p.Tags != nil {
			tagsJSON, _ := json.Marshal(p.Tags)
			setParts = append(setParts, "tags = ?")
			setArgs = append(setArgs, string(tagsJSON))
		}

		if p.Status != nil {
			setParts = append(setParts, "status = ?")
			setArgs = append(setArgs, *p.Status)
		}

		// Track whether this update will archive the memory (for audit logging below).
		statusWasArchived := p.Status != nil && *p.Status == MemoryStatusArchived && existing.Status != MemoryStatusArchived

		if p.SupersededBy != nil {
			setParts = append(setParts, "superseded_by = ?")
			setArgs = append(setArgs, *p.SupersededBy)
		}

		if p.Domain != nil {
			setParts = append(setParts, "domain = ?")
			setArgs = append(setArgs, *p.Domain)
		}
		if p.EvidenceJSON != nil {
			setParts = append(setParts, "evidence_json = ?")
			setArgs = append(setArgs, *p.EvidenceJSON)
		}
		if p.AppliesToJSON != nil {
			setParts = append(setParts, "applies_to_json = ?")
			setArgs = append(setArgs, *p.AppliesToJSON)
		}
		if p.RelatedJSON != nil {
			setParts = append(setParts, "related_json = ?")
			setArgs = append(setArgs, *p.RelatedJSON)
		}
		if p.Classification != nil {
			setParts = append(setParts, "classification = ?")
			setArgs = append(setArgs, *p.Classification)
		}
		if p.SessionID != nil {
			setParts = append(setParts, "session_id = ?")
			setArgs = append(setArgs, *p.SessionID)
		}
		if p.TrustLevel != nil {
			if TrustRank(*p.TrustLevel) > TrustRank(existing.TrustLevel) {
				return fmt.Errorf("use PromoteMemoryTrust to increase trust")
			}
			setParts = append(setParts, "trust_level = ?")
			setArgs = append(setArgs, normalizeTrust(*p.TrustLevel))
		}
		if p.WrittenBy != nil {
			setParts = append(setParts, "written_by = ?")
			setArgs = append(setArgs, *p.WrittenBy)
		}
		if p.ExpiresAt != nil {
			setParts = append(setParts, "expires_at = ?")
			setArgs = append(setArgs, *p.ExpiresAt)
		}
		if p.TriggerCondition != nil {
			setParts = append(setParts, "trigger_condition = ?")
			setArgs = append(setArgs, *p.TriggerCondition)
		}
		if p.UtilityWeight != nil {
			setParts = append(setParts, "utility_weight = ?")
			setArgs = append(setArgs, *p.UtilityWeight)
		}

		if len(setParts) == 0 {
			// No changes
			updated = existing
			return nil
		}

		setParts = append(setParts, "updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')")
		setArgs = append(setArgs, id)

		query := "UPDATE memory_items SET " + strings.Join(setParts, ", ") + " WHERE id = ?"
		if _, err := s.execHook(tx, query, setArgs...); err != nil {
			return err
		}

		updated, err = s.getMemoryTx(tx, id)
		if err != nil {
			return err
		}

		// Log 'update' audit entry for any field change.
		if err := s.logMemoryAudit(tx, id, auditActionUpdate, actorID,
			updated.SessionID, updated.TrustLevel, p.Reason); err != nil {
			return err
		}

		// If the memory was just archived, emit a separate 'archive' audit event.
		if statusWasArchived {
			if err := s.logMemoryAudit(tx, id, auditActionArchive, actorID,
				updated.SessionID, updated.TrustLevel, p.Reason); err != nil {
				return err
			}
		}

		if reindexEmbedding {
			if _, qErr := s.execHook(tx,
				`INSERT INTO memory_jobs (memory_id, job_type, status, attempts, last_error, available_at, updated_at)
				 VALUES (?, ?, ?, 0, NULL, strftime('%Y-%m-%dT%H:%M:%f','now'), strftime('%Y-%m-%dT%H:%M:%f','now'))
				 ON CONFLICT(memory_id, job_type) DO UPDATE SET
				   status=excluded.status,
				   attempts=0,
				   last_error=NULL,
				   available_at=excluded.available_at,
				   updated_at=excluded.updated_at`,
				id, JobTypeEmbedMemory, jobStatusPending,
			); qErr != nil {
				return qErr
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// temporalFilters holds parsed temporal filter operators from the query string.
type temporalFilters struct {
	asof         string // asof:<ISO_timestamp> - valid at a point in time
	since        string // since:<ISO_timestamp> - created/updated after
	ingestedAsof string // ingested_asof:<ISO_timestamp> - existed in DB at point in time
	sessionID    string // session:<session_id> - from specific session
	file         string // file:<path> - applies_to_json file match
	path         string // path:<path> - applies_to_json path match
}

// parseTemporalFilters extracts temporal operators from the query string.
// Operators: asof:<ts>, since:<ts>, ingested_asof:<ts>, session:<id>
// These are stripped from the returned ftsQuery after parsing.
func parseTemporalFilters(query string) (ftsQuery string, filters temporalFilters) {
	ftsQuery = query

	// Parse asof:<timestamp>
	if idx := strings.Index(ftsQuery, "asof:"); idx >= 0 {
		end := idx + len("asof:")
		if end < len(ftsQuery) {
			rest := ftsQuery[end:]
			spaceIdx := strings.Index(rest, " ")
			var ts string
			if spaceIdx >= 0 {
				ts = rest[:spaceIdx]
				ftsQuery = ftsQuery[:idx] + strings.TrimSpace(ftsQuery[end+spaceIdx:])
			} else {
				ts = rest
				ftsQuery = ftsQuery[:idx]
			}
			filters.asof = ts
		}
	}

	// Parse since:<timestamp>
	if idx := strings.Index(ftsQuery, "since:"); idx >= 0 {
		end := idx + len("since:")
		if end < len(ftsQuery) {
			rest := ftsQuery[end:]
			spaceIdx := strings.Index(rest, " ")
			var ts string
			if spaceIdx >= 0 {
				ts = rest[:spaceIdx]
				ftsQuery = ftsQuery[:idx] + strings.TrimSpace(ftsQuery[end+spaceIdx:])
			} else {
				ts = rest
				ftsQuery = ftsQuery[:idx]
			}
			filters.since = ts
		}
	}

	// Parse ingested_asof:<timestamp>
	if idx := strings.Index(ftsQuery, "ingested_asof:"); idx >= 0 {
		end := idx + len("ingested_asof:")
		if end < len(ftsQuery) {
			rest := ftsQuery[end:]
			spaceIdx := strings.Index(rest, " ")
			var ts string
			if spaceIdx >= 0 {
				ts = rest[:spaceIdx]
				ftsQuery = ftsQuery[:idx] + strings.TrimSpace(ftsQuery[end+spaceIdx:])
			} else {
				ts = rest
				ftsQuery = ftsQuery[:idx]
			}
			filters.ingestedAsof = ts
		}
	}

	// Parse session:<session_id>
	if idx := strings.Index(ftsQuery, "session:"); idx >= 0 {
		end := idx + len("session:")
		if end < len(ftsQuery) {
			rest := ftsQuery[end:]
			spaceIdx := strings.Index(rest, " ")
			var sid string
			if spaceIdx >= 0 {
				sid = rest[:spaceIdx]
				ftsQuery = ftsQuery[:idx] + strings.TrimSpace(ftsQuery[end+spaceIdx:])
			} else {
				sid = rest
				ftsQuery = ftsQuery[:idx]
			}
			filters.sessionID = sid
		}
	}

	// Parse file:<path>
	if idx := strings.Index(ftsQuery, "file:"); idx >= 0 {
		end := idx + len("file:")
		if end < len(ftsQuery) {
			rest := ftsQuery[end:]
			spaceIdx := strings.Index(rest, " ")
			var fp string
			if spaceIdx >= 0 {
				fp = rest[:spaceIdx]
				ftsQuery = strings.TrimSpace(ftsQuery[:idx] + " " + strings.TrimSpace(ftsQuery[end+spaceIdx:]))
			} else {
				fp = rest
				ftsQuery = strings.TrimSpace(ftsQuery[:idx])
			}
			filters.file = fp
		}
	}

	// Parse path:<path>
	if idx := strings.Index(ftsQuery, "path:"); idx >= 0 {
		end := idx + len("path:")
		if end < len(ftsQuery) {
			rest := ftsQuery[end:]
			spaceIdx := strings.Index(rest, " ")
			var pp string
			if spaceIdx >= 0 {
				pp = rest[:spaceIdx]
				ftsQuery = strings.TrimSpace(ftsQuery[:idx] + " " + strings.TrimSpace(ftsQuery[end+spaceIdx:]))
			} else {
				pp = rest
				ftsQuery = strings.TrimSpace(ftsQuery[:idx])
			}
			filters.path = pp
		}
	}

	ftsQuery = strings.TrimSpace(ftsQuery)
	return
}

type memoryFilter struct {
	where string
	args  []any
}

func searchFilter(projectID, scope, kind, domain, status, writtenBy string, filters temporalFilters) memoryFilter {
	// Preserve original status to determine if expires_at filter should apply.
	// The expires_at filter only applies when status is implicitly or explicitly "active".
	// When status is explicitly non-active (e.g., "archived"), expired items are included.
	originalStatus := status
	if status == "" {
		status = MemoryStatusActive
	}

	sqlQ := "mi.status = ?"
	args := []any{status}

	// Only filter by expires_at when querying active items.
	// Explicit non-active queries (e.g., archived) should return all matching items.
	if originalStatus == "" || originalStatus == MemoryStatusActive {
		sqlQ += " AND " + notExpiredSQL("mi")
		sqlQ += " AND " + unreplacedSQL("mi")
		if filters.asof == "" {
			filters.asof = "now"
		}
	}
	sqlQ += " AND " + derivedSourceEligibleSQL("mi")
	sourceAsOf := firstNonEmpty(filters.asof, "now")
	args = append(args, sourceAsOf, sourceAsOf)

	if projectID != "" {
		sqlQ += " AND mi.project_id = ?"
		args = append(args, projectID)
	}
	if scope != "" {
		sqlQ += " AND mi.scope = ?"
		args = append(args, scope)
	}
	if kind != "" {
		sqlQ += " AND mi.kind = ?"
		args = append(args, kind)
	}
	if domain != "" {
		sqlQ += " AND mi.domain = ?"
		args = append(args, domain)
	}

	// Temporal filters
	if filters.asof != "" {
		sqlQ += " AND " + validAtSQL("mi")
		args = append(args, filters.asof, filters.asof)
	}
	if filters.since != "" {
		sqlQ += " AND julianday(mi.updated_at) >= julianday(?)"
		args = append(args, filters.since)
	}
	if filters.ingestedAsof != "" {
		sqlQ += " AND julianday(mi.ingested_at) <= julianday(?)"
		args = append(args, filters.ingestedAsof)
	}
	if filters.sessionID != "" {
		sqlQ += " AND mi.session_id = ?"
		args = append(args, filters.sessionID)
	}
	if filters.file != "" {
		sqlQ += " AND mi.applies_to_json LIKE ?"
		args = append(args, "%"+filters.file+"%")
	}
	if filters.path != "" {
		sqlQ += " AND mi.applies_to_json LIKE ?"
		args = append(args, "%"+filters.path+"%")
	}
	if writtenBy != "" {
		sqlQ += " AND mi.written_by = ?"
		args = append(args, writtenBy)
	}

	return memoryFilter{sqlQ, args}
}

// SearchMemories performs FTS5 search over memory items with kind and recency boosts.
// By default (status="" or status="active"), it excludes items that have expired
// (expires_at < now). When status is explicitly set to a non-active value (e.g.,
// "archived"), expired items ARE included so they remain searchable for explicit queries.
//
// Query string can contain temporal operators that are parsed and stripped before FTS:
//   - asof:<ISO_timestamp> — filter valid_from <= ts < valid_to
//   - since:<ISO_timestamp> — filter updated_at >= ts
//   - ingested_asof:<ISO_timestamp> — filter ingested_at <= ts
//   - session:<session_id> — filter session_id = X
//
// When the strict (AND) query matches fewer than limit memories, the result is
// topped up with partial (OR) matches ranked after every strict match.
func (s *Store) SearchMemories(query string, projectID, scope, kind, domain string, status string, limit int, writtenBy string, options ...SearchOptions) ([]MemoryItem, error) {
	items, err := s.searchMemories(query, projectID, scope, kind, domain, status, limit, writtenBy, "", true, options...)
	for i := range items {
		items[i].DreamKeys = ""
	}
	return items, err
}

// searchMemories is the shared FTS/hybrid search. topUp enables partial-match
// top-up for explicit search; task-context selection (packs/prime) passes
// false so its candidate set stays as selective as the strict query.
func (s *Store) searchMemories(query string, projectID, scope, kind, domain string, status string, limit int, writtenBy, asof string, topUp bool, options ...SearchOptions) ([]MemoryItem, error) {
	if limit <= 0 {
		limit = 10
	}
	if projectID != "" {
		projectID, _ = NormalizeProject(projectID)
	}

	// Parse temporal operators from query string before FTS sanitization.
	rawFTSQuery, filters := parseTemporalFilters(query)
	ftsQuery := sanitizeFTSAnd(rawFTSQuery)
	fallbackTerms := buildFallbackTerms(rawFTSQuery)
	ftsFallbackQuery := sanitizeFTSOR(strings.Join(fallbackTerms, " "))

	if asof != "" {
		filters.asof = asof
	}
	filter := searchFilter(projectID, scope, kind, domain, status, writtenBy, filters)
	for _, opt := range options {
		if rank := TrustRank(opt.MinTrustLevel); rank > 0 {
			filter.where += " AND " + trustRankSQL("mi.trust_level") + " >= ?"
			filter.args = append(filter.args, rank)
		}
		if opt.excludeGlobal {
			filter.where += " AND mi.scope <> 'global'"
		}
	}
	outcomeBoostExpr := "1.0"
	if s.tableExists("memory_outcomes") {
		outcomeBoostExpr = `max(0.1,
				1.0
				+ 0.2 * (SELECT COUNT(*) FROM memory_outcomes mo WHERE mo.memory_id = mi.id AND mo.status = 'success')
				- 0.3 * (SELECT COUNT(*) FROM memory_outcomes mo WHERE mo.memory_id = mi.id AND mo.status = 'failure')
			 )`
	}

	// Composite ranking: FTS relevance * kind_boost * recency_boost
	// - Kind boost prioritizes durable guidance over scratch notes.
	// - Recency boost (Ohara v2 spec): 1.15x within 7 days, 1.05x within 30 days, 1.0 beyond 30 days
	sqlQ := `
		SELECT mi.id, mi.created_at, mi.updated_at, mi.project_id, mi.actor_id, mi.kind, mi.scope,
		       mi.title, mi.body, mi.tags, mi.source, mi.status, mi.superseded_by, mi.expires_at,
		       mi.domain, mi.evidence_json, mi.applies_to_json, mi.related_json, mi.classification,
		       mi.access_count, mi.last_accessed, mi.valid_from, mi.valid_to, mi.superseded_at, mi.session_id, mi.trust_level,
		       mi.ingested_at, mi.written_by,
		       mi.trigger_condition, mi.utility_weight, mi.consolidated_from, mi.dream_keys, mi.derived_from,
		       mi.source_type, mi.origin_revision, mi.verified_at, mi.verified_by, mi.revoked_at, mi.revoked_by, mi.revocation_reason,
		       (1.0 - fts.rank)
		       * CASE mi.kind
				WHEN 'decision' THEN 1.5
				WHEN 'procedure' THEN 1.4
				WHEN 'bugfix' THEN 1.3
				WHEN 'pattern' THEN 1.2
				WHEN 'config' THEN 1.1
				WHEN 'postmortem' THEN 1.05
				WHEN 'discovery' THEN 0.85
				ELSE 1.0
			 END
		       * CASE mi.classification
				WHEN 'foundational' THEN 1.10
				WHEN 'tactical' THEN 1.03
				WHEN 'observational' THEN 0.84
				ELSE 1.0
			 END
		       * CASE
				WHEN CAST(julianday('now') - julianday(mi.updated_at) AS REAL) <= 7.0 THEN 1.15
				WHEN CAST(julianday('now') - julianday(mi.updated_at) AS REAL) <= 30.0 THEN 1.05
				ELSE 1.0
			 END
		       * ` + outcomeBoostExpr + `
		       * CASE
				WHEN mi.utility_weight > 0 THEN mi.utility_weight
				ELSE 1.0
			 END
		       AS relevance_score
		FROM memory_items_fts fts
		JOIN memory_items mi ON mi.id = fts.rowid
		WHERE memory_items_fts MATCH ? AND ` + filter.where
	args := filter.args
	// Order by the pre-computed relevance_score
	sqlQ += ` ORDER BY relevance_score DESC LIMIT ?`
	args = append(args, limit)

	runFTS := func(matchQuery string, queryLimit int) ([]MemoryItem, error) {
		if queryLimit <= 0 {
			queryLimit = limit
		}
		qArgs := make([]any, 0, len(args)+1)
		qArgs = append(qArgs, matchQuery)
		qArgs = append(qArgs, args...)
		qArgs[len(qArgs)-1] = queryLimit
		rows, err := s.queryItHook(s.db, sqlQ, qArgs...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()

		var runItems []MemoryItem
		for rows.Next() {
			item, err := s.scanMemoryRow(rows)
			if err != nil {
				return nil, err
			}
			runItems = append(runItems, *item)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return runItems, nil
	}

	items, err := runFTS(ftsQuery, limit)
	if err != nil {
		return nil, err
	}
	var fallbackStrength map[int64]float64
	canFallback := ftsFallbackQuery != "" && ftsFallbackQuery != ftsQuery
	if len(items) == 0 && canFallback {
		fallbackItems, fallbackErr := runFTS(ftsFallbackQuery, max(30, limit*6))
		if fallbackErr == nil {
			items, fallbackStrength = rankFallbackCandidates(fallbackItems, fallbackTerms)
			if len(items) > limit {
				items = items[:limit]
			}
		}
	}

	// Explicit search is best-effort: a handful of strict (AND) matches must
	// not hide memories that share most of the query. Collect OR-query
	// candidates now (same filter, so project/session/expiry/supersession/kind
	// constraints hold) and append them after every strict or fused result.
	var topUpItems []MemoryItem
	if topUp && len(items) > 0 && len(items) < limit && canFallback {
		topUpItems = s.topUpCandidates(runFTS, ftsFallbackQuery, fallbackTerms, rawFTSQuery, items, limit)
	}

	fused := false
	if s.hybridEnabled() {
		qVec, err := s.embedQuery(s.queryEmbeddingText(rawFTSQuery, ftsQuery))
		if err == nil {
			vectorItems, vectorErr := s.vectorSearchMemories(qVec, filter, limit*2)
			if vectorErr == nil && len(vectorItems) > 0 {
				items = s.fuseHybridRRF(items, vectorItems, 60, fallbackStrength)
				if len(items) > limit {
					items = items[:limit]
				}
				fused = true
			}
		}
	}
	items = appendTopUp(items, topUpItems, limit, fused)

	// Apply RetrievalMinScore threshold if set (> 0).
	if s.cfg.RetrievalMinScore > 0 && len(items) > 0 {
		filtered := make([]MemoryItem, 0, len(items))
		for _, item := range items {
			if item.RelevanceScore >= s.cfg.RetrievalMinScore {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}

	// Phase 3: graph-aware Personalized PageRank reranker.
	// Off by default; flag-gated behind cfg.PPRRerank.
	// Reorders candidates using the existing relation graph to improve
	// multi-hop recall without hot-path LLM calls.
	if s.cfg.PPRRerank && len(items) > 1 && strings.TrimSpace(query) != "" {
		items = s.pprRerank(query, items, filter)
	}

	if len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// topUpCandidates runs the OR form of an explicit search whose strict query
// matched fewer than limit memories and returns partial matches ranked like
// the zero-match fallback, excluding the strict matches. Candidates need the
// same two-term evidence floor that task context uses, so a single shared word
// never pads the result list.
func (s *Store) topUpCandidates(runFTS func(string, int) ([]MemoryItem, error), orQuery string, fallbackTerms []string, rawQuery string, strict []MemoryItem, limit int) []MemoryItem {
	candidates, err := runFTS(orQuery, max(30, limit*6))
	if err != nil {
		return nil
	}
	ranked, _ := rankFallbackCandidates(candidates, fallbackTerms)
	terms := queryTerms(rawQuery)
	minHits := min(2, len(terms))
	strictIDs := make(map[int64]struct{}, len(strict))
	for _, item := range strict {
		strictIDs[item.ID] = struct{}{}
	}
	out := make([]MemoryItem, 0, limit)
	for _, item := range ranked {
		if len(out) >= limit {
			break
		}
		if _, dup := strictIDs[item.ID]; dup {
			continue
		}
		if matchingTerms(item, terms) < minHits {
			continue
		}
		out = append(out, item)
	}
	return out
}

// appendTopUp fills items up to limit with top-up candidates not already
// present, preserving the order of the existing results. After hybrid fusion
// the existing scores live on the RRF scale, so (rrfScale) each appended item
// gets the lexical-rank RRF contribution alone, capped just below the
// previous result so scores keep descending in list order.
func appendTopUp(items, topUp []MemoryItem, limit int, rrfScale bool) []MemoryItem {
	if len(topUp) == 0 || len(items) >= limit {
		return items
	}
	seen := make(map[int64]struct{}, len(items))
	for _, item := range items {
		seen[item.ID] = struct{}{}
	}
	for _, item := range topUp {
		if len(items) >= limit {
			break
		}
		if _, dup := seen[item.ID]; dup {
			continue
		}
		seen[item.ID] = struct{}{}
		if rrfScale {
			item.RelevanceScore = 1.0 / float64(60+len(items)+1)
			if n := len(items); n > 0 && item.RelevanceScore >= items[n-1].RelevanceScore {
				item.RelevanceScore = items[n-1].RelevanceScore - 1e-6
			}
		}
		items = append(items, item)
	}
	return items
}

// rankFallbackCandidates scores OR-query candidates by IDF-weighted query-term
// overlap, drops candidates below the minimum term-hit floor, and returns them
// best-first together with each candidate's strength relative to the best one
// (used to scale the lexical bonus during hybrid fusion).
func rankFallbackCandidates(fallbackItems []MemoryItem, fallbackTerms []string) ([]MemoryItem, map[int64]float64) {
	minTermHits := 1
	if len(fallbackTerms) >= 12 {
		minTermHits = 2
	}
	type scoredFallback struct {
		item    MemoryItem
		overlap int
		score   float64
	}
	scored := make([]scoredFallback, 0, len(fallbackItems))
	// For small candidate sets (≤ 5), IDF weighting provides negligible
	// differentiation — use flat overlap to avoid the extra DF pass.
	useWeighted := len(fallbackItems) > 5 && len(fallbackTerms) > 0
	if useWeighted {
		// Single pass: pre-compute lowercased text and term DF.
		nCandidates := len(fallbackItems)
		fallbackTexts := make([]string, nCandidates)
		termDF := make(map[string]int, len(fallbackTerms))
		for i, item := range fallbackItems {
			fallbackTexts[i] = strings.ToLower(item.Title + " " + item.Body + " " + strings.Join(item.Tags, " ") + " " + item.DreamKeys)
			for _, term := range fallbackTerms {
				if strings.Contains(fallbackTexts[i], term) {
					termDF[term]++
				}
			}
		}
		nCandidatesF := float64(nCandidates)
		termIDF := make(map[string]float64, len(fallbackTerms))
		for _, term := range fallbackTerms {
			termIDF[term] = math.Log(1.0 + nCandidatesF/(1.0+float64(termDF[term])))
		}
		for i, item := range fallbackItems {
			text := fallbackTexts[i]
			overlap := 0
			score := 0.0
			for _, term := range fallbackTerms {
				if strings.Contains(text, term) {
					overlap++
					score += termIDF[term]
				}
			}
			if overlap < minTermHits {
				continue
			}
			scored = append(scored, scoredFallback{item: item, overlap: overlap, score: score})
		}
	} else {
		for _, item := range fallbackItems {
			overlap := fallbackTermOverlap(item, fallbackTerms)
			if overlap < minTermHits {
				continue
			}
			scored = append(scored, scoredFallback{item: item, overlap: overlap, score: float64(overlap)})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score == scored[j].score {
			if scored[i].item.RelevanceScore == scored[j].item.RelevanceScore {
				return scored[i].item.ID < scored[j].item.ID
			}
			return scored[i].item.RelevanceScore > scored[j].item.RelevanceScore
		}
		return scored[i].score > scored[j].score
	})
	items := make([]MemoryItem, 0, len(scored))
	strength := make(map[int64]float64, len(scored))
	for _, score := range scored {
		strength[score.item.ID] = score.score / scored[0].score
		items = append(items, score.item)
	}
	return items, strength
}

var ftsFallbackStopWords = map[string]struct{}{
	"the": {}, "and": {}, "or": {}, "for": {}, "with": {}, "from": {}, "into": {},
	"this": {}, "that": {}, "what": {}, "when": {}, "where": {}, "which": {}, "who": {},
	"is": {}, "are": {}, "was": {}, "were": {}, "be": {}, "been": {}, "being": {},
	"should": {}, "must": {}, "can": {}, "could": {}, "would": {}, "will": {},
	"how": {}, "why": {}, "before": {}, "after": {}, "then": {}, "current": {},
	"did": {}, "does": {}, "has": {}, "had": {},
}

// sanitizeFTSAnd builds the primary FTS5 AND query for memory search. Unlike the
// generic sanitizeFTS (which quotes every word, including ultra-common stopwords),
// this drops stopwords and sub-3-character tokens before quoting. Ultra-common
// words like "i", "did", "what", "with" have posting lists spanning nearly the
// entire corpus; ANDing them forces FTS5 to read enormous payloads to intersect,
// which dominated query latency on large datasets. Requiring only discriminative
// terms keeps the AND query both fast and more likely to match.
//
// If filtering removes every term (e.g. an all-stopword query), it falls back to
// the generic sanitizeFTS so behaviour is preserved for such inputs.
func sanitizeFTSAnd(raw string) string {
	parts := strings.Fields(strings.ToLower(raw))
	terms := make([]string, 0, len(parts))
	seen := map[string]struct{}{}
	for _, part := range parts {
		token := strings.Trim(part, `"'.,;:!?()[]{}<>`)
		if len(token) < 3 {
			continue
		}
		if _, skip := ftsFallbackStopWords[token]; skip {
			continue
		}
		if _, dup := seen[token]; dup {
			continue
		}
		seen[token] = struct{}{}
		terms = append(terms, `"`+token+`"`)
	}
	if len(terms) == 0 {
		return sanitizeFTS(raw)
	}
	return strings.Join(terms, " ")
}

func taskWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func queryTerms(raw string) map[string][]string {
	terms := map[string][]string{}
	for _, word := range taskWords(raw) {
		if _, skip := ftsFallbackStopWords[word]; skip || len(word) < 2 {
			continue
		}
		variants := buildFallbackTerms(word)
		if len(variants) == 0 {
			variants = []string{word}
		}
		terms[word] = variants
	}
	return terms
}

func matchingTerms(item MemoryItem, terms map[string][]string) int {
	hits := 0
	words := map[string]bool{}
	for _, word := range taskWords(item.Title + " " + item.Body + " " + strings.Join(item.Tags, " ") + " " + item.TriggerCondition + " " + item.DreamKeys) {
		words[word] = true
	}
	for _, variants := range terms {
		for _, variant := range variants {
			if words[variant] {
				hits++
				break
			}
		}
	}
	return hits
}

func buildFallbackTerms(raw string) []string {
	parts := strings.Fields(strings.ToLower(raw))
	if len(parts) == 0 {
		return nil
	}
	terms := make([]string, 0, len(parts))
	seen := map[string]struct{}{}
	for _, part := range parts {
		token := strings.Trim(part, `"'.,;:!?()[]{}<>`)
		if len(token) < 3 {
			continue
		}
		if _, skip := ftsFallbackStopWords[token]; skip {
			continue
		}
		candidates := []string{token}
		if strings.HasSuffix(token, "ies") && len(token) > 4 {
			candidates = append(candidates, token[:len(token)-3]+"y")
		} else if strings.HasSuffix(token, "es") && len(token) > 4 {
			candidates = append(candidates, token[:len(token)-2])
		} else if strings.HasSuffix(token, "s") && len(token) > 3 {
			candidates = append(candidates, token[:len(token)-1])
		}
		for _, candidate := range candidates {
			if len(candidate) < 3 {
				continue
			}
			if _, exists := seen[candidate]; exists {
				continue
			}
			seen[candidate] = struct{}{}
			terms = append(terms, candidate)
		}
	}
	return terms
}

// fallbackTermOverlap counts how many query terms appear as substrings in the
// memory item's text. It is used for the min-term-hits filter, not for ranking.
func fallbackTermOverlap(item MemoryItem, terms []string) int {
	if len(terms) == 0 {
		return 0
	}
	text := strings.ToLower(item.Title + " " + item.Body + " " + strings.Join(item.Tags, " ") + " " + item.DreamKeys)
	hits := 0
	for _, term := range terms {
		if strings.Contains(text, term) {
			hits++
		}
	}
	return hits
}

// GetMemoryRevisions returns all revision entries for a memory item.
func (s *Store) GetMemoryRevisions(memoryID int64) ([]MemoryRevision, error) {
	rows, err := s.queryItHook(s.db,
		`SELECT id, memory_id, ts, actor_id, field, old_value, new_value, reason
		 FROM memory_revisions WHERE memory_id = ? ORDER BY ts ASC`,
		memoryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var revisions []MemoryRevision
	for rows.Next() {
		var r MemoryRevision
		if err := rows.Scan(&r.ID, &r.MemoryID, &r.TS, &r.ActorID, &r.Field, &r.OldValue, &r.NewValue, &r.Reason); err != nil {
			return nil, err
		}
		revisions = append(revisions, r)
	}
	return revisions, rows.Err()
}

// getMemoryTx retrieves a memory item within a transaction.
func (s *Store) getMemoryTx(tx *sql.Tx, id int64) (*MemoryItem, error) {
	row := tx.QueryRow(
		`SELECT id, created_at, updated_at, project_id, actor_id, kind, scope, title, body, tags,
		        source, status, superseded_by, expires_at,
		        domain, evidence_json, applies_to_json, related_json, classification,
		        access_count, last_accessed, valid_from, valid_to, superseded_at, session_id, trust_level,
		        ingested_at, written_by,
		        trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		        source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
		        0 AS relevance_score
		 FROM memory_items WHERE id = ?`,
		id,
	)
	return s.scanMemoryItem(row)
}

// scanMemoryItem scans a memory item from a QueryRow.
func (s *Store) scanMemoryItem(row *sql.Row) (*MemoryItem, error) {
	var m MemoryItem
	var tagsJSON string
	if err := row.Scan(
		&m.ID, &m.CreatedAt, &m.UpdatedAt, &m.ProjectID, &m.ActorID, &m.Kind, &m.Scope,
		&m.Title, &m.Body, &tagsJSON, &m.Source, &m.Status, &m.SupersededBy, &m.ExpiresAt,
		&m.Domain, &m.EvidenceJSON, &m.AppliesToJSON, &m.RelatedJSON, &m.Classification,
		&m.AccessCount, &m.LastAccessed, &m.ValidFrom, &m.ValidTo, &m.SupersededAt, &m.SessionID, &m.TrustLevel,
		&m.IngestedAt, &m.WrittenBy,
		&m.TriggerCondition, &m.UtilityWeight, &m.ConsolidatedFrom,
		&m.DreamKeys, &m.DerivedFrom,
		&m.SourceType, &m.OriginRevision, &m.VerifiedAt, &m.VerifiedBy, &m.RevokedAt, &m.RevokedBy, &m.RevocationReason,
		&m.RelevanceScore,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(tagsJSON), &m.Tags); err != nil {
		m.Tags = []string{}
	}
	return &m, nil
}

// scanMemoryRow scans a memory item from a Query results iterator.
func (s *Store) scanMemoryRow(rows rowScanner) (*MemoryItem, error) {
	var m MemoryItem
	var tagsJSON string
	if err := rows.Scan(
		&m.ID, &m.CreatedAt, &m.UpdatedAt, &m.ProjectID, &m.ActorID, &m.Kind, &m.Scope,
		&m.Title, &m.Body, &tagsJSON, &m.Source, &m.Status, &m.SupersededBy, &m.ExpiresAt,
		&m.Domain, &m.EvidenceJSON, &m.AppliesToJSON, &m.RelatedJSON, &m.Classification,
		&m.AccessCount, &m.LastAccessed, &m.ValidFrom, &m.ValidTo, &m.SupersededAt, &m.SessionID, &m.TrustLevel,
		&m.IngestedAt, &m.WrittenBy,
		&m.TriggerCondition, &m.UtilityWeight, &m.ConsolidatedFrom,
		&m.DreamKeys, &m.DerivedFrom,
		&m.SourceType, &m.OriginRevision, &m.VerifiedAt, &m.VerifiedBy, &m.RevokedAt, &m.RevokedBy, &m.RevocationReason,
		&m.RelevanceScore,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(tagsJSON), &m.Tags); err != nil {
		m.Tags = []string{}
	}
	return &m, nil
}

// ConflictInfo describes a detected contradiction.
type ConflictInfo struct {
	ExistingMemory *MemoryItem `json:"existing_memory"`
	ConflictType   string      `json:"conflict_type"` // "title_overlap" | "body_similar" | "semantic_contradiction"
	OverlapScore   float64     `json:"overlap_score"`
	Message        string      `json:"message"`
}

// kindsForConflictDetection returns true if the kind benefits from contradiction checking.
func kindsForConflictDetection(kind string) bool {
	return kind == MemoryKindDecision || kind == MemoryKindPattern || kind == MemoryKindConfig
}

// DetectConflict checks whether the proposed memory contradicts an existing one.
// Detection runs in two phases:
//  1. Title overlap: Jaccard similarity of keyword sets (>0.6 threshold).
//  2. Body similarity: TF-IDF cosine similarity of title+body text (>0.3 threshold).
//     When hybrid embeddings are enabled, body similarity uses embedding cosine similarity instead.
// Only applies to decision, pattern, and config kinds. Returns nil if no conflict.
func (s *Store) DetectConflict(p AddMemoryParams) (*ConflictInfo, error) {
	if !kindsForConflictDetection(p.Kind) {
		return nil, nil
	}

	projectID, _ := NormalizeProject(p.ProjectID)
	existing, err := s.GetMemories(projectID, "", p.Kind, MemoryStatusActive, 50)
	if err != nil {
		return nil, fmt.Errorf("detect conflict: %w", err)
	}

	newWords := significantWords(p.Title)
	if len(newWords) == 0 {
		return nil, nil
	}

	var best *ConflictInfo

	// Phase 1: Title keyword overlap (fast, always available).
	for i := range existing {
		existingWords := significantWords(existing[i].Title)
		score := keywordOverlap(newWords, existingWords)
		if score > 0.6 {
			ci := &ConflictInfo{
				ExistingMemory: &existing[i],
				ConflictType:   "title_overlap",
				OverlapScore:   score,
				Message: fmt.Sprintf(
					"existing %s memory %q has %d%% keyword overlap with new title %q",
					p.Kind, existing[i].Title, int(score*100), p.Title,
				),
			}
			if best == nil || score > best.OverlapScore {
				best = ci
			}
		}
	}

	// If we already found a strong title match, return it.
	if best != nil && best.OverlapScore >= 0.85 {
		return best, nil
	}

	// Phase 2: Body semantic similarity (title + body combined).
	// Uses embeddings when hybrid is enabled, otherwise TF-IDF.
	newBody := p.Title + " " + p.Body
	newBodyWords := significantWords(newBody)
	if len(newBodyWords) == 0 {
		return best, nil
	}

	bestBodyScore := 0.0
	var bestBodyMatch *ConflictInfo
	hybrid := s.hybridEnabled()
	var newVec []float32
	vectors := map[int64][]float32{}
	if hybrid && len(existing) > 0 {
		newVec, err = s.embedText(newBody)
		if err != nil {
			return best, nil
		}
		placeholders := make([]string, len(existing))
		args := make([]any, len(existing))
		for i, item := range existing {
			placeholders[i] = "?"
			args[i] = item.ID
		}
		rows, err := s.db.Query("SELECT obs_id, embedding FROM obs_embeddings WHERE obs_id IN ("+strings.Join(placeholders, ",")+")", args...)
		if err != nil {
			return nil, fmt.Errorf("detect conflict: load embeddings: %w", err)
		}
		for rows.Next() {
			var id int64
			var blob []byte
			if err := rows.Scan(&id, &blob); err != nil {
				rows.Close()
				return nil, fmt.Errorf("detect conflict: scan embedding: %w", err)
			}
			if vec, err := bytesToFloats(blob); err == nil && len(vec) > 0 {
				vectors[id] = vec
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("detect conflict: read embeddings: %w", err)
		}
	}

	for i := range existing {
		existingBody := existing[i].Title + " " + existing[i].Body
		var score float64

		if hybrid {
			// Use embedding cosine similarity for semantic comparison.
			existingVec, ok := vectors[existing[i].ID]
			if !ok {
				existingVec, err = s.embedText(existingBody)
				if err != nil {
					continue
				}
			}
			score = cosineSimilarity(newVec, existingVec)
		} else {
			// Fall back to TF-IDF body comparison.
			newVec, docVecs := computeTFIDF(newBody, []string{existingBody})
			if len(docVecs) > 0 {
				score = cosineTFIDF(newVec, docVecs[0])
			}
		}

		if score > 0.3 {
			ci := &ConflictInfo{
				ExistingMemory: &existing[i],
				ConflictType:   "body_similar",
				OverlapScore:   score,
				Message: fmt.Sprintf(
					"existing %s memory %q has %.0f%% body similarity with new entry",
					p.Kind, existing[i].Title, score*100,
				),
			}
			if score > bestBodyScore {
				bestBodyScore = score
				bestBodyMatch = ci
			}
		}
	}

	// Return body match only if title didn't already find something better.
	if bestBodyMatch != nil && (best == nil || bestBodyScore > best.OverlapScore+0.1) {
		return bestBodyMatch, nil
	}

	return best, nil
}

// significantWords extracts lowercase words with 3+ chars, excluding common stopwords.
func significantWords(text string) []string {
	stopwords := map[string]bool{
		"the": true, "and": true, "for": true, "are": true, "but": true,
		"not": true, "you": true, "all": true, "can": true, "had": true,
		"her": true, "was": true, "one": true, "our": true, "out": true,
		"has": true, "have": true, "been": true, "were": true, "they": true,
		"this": true, "that": true, "with": true, "from": true, "will": true,
		"would": true, "there": true, "their": true, "what": true, "when": true,
		"which": true, "your": true, "also": true, "into": true, "more": true,
		"some": true, "them": true, "than": true, "then": true, "these": true,
		"just": true, "like": true, "using": true, "used": true, "need": true,
		"make": true, "made": true, "new": true, "via": true, "how": true,
		"why": true, "who": true, "where": true, "both": true, "each": true,
		"only": true, "over": true, "such": true, "any": true, "about": true,
	}
	var words []string
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return r == ' ' || r == '-' || r == '_' || r == '/' || r == '(' || r == ')' || r == ':' || r == ','
	}) {
		if len(w) >= 3 && !stopwords[w] {
			words = append(words, w)
		}
	}
	return words
}

// keywordOverlap computes the Jaccard similarity between two word sets.
func keywordOverlap(a, b []string) float64 {
	setA := make(map[string]bool)
	setB := make(map[string]bool)
	for _, w := range a {
		setA[w] = true
	}
	for _, w := range b {
		setB[w] = true
	}
	if len(setA) == 0 || len(setB) == 0 {
		return 0
	}
	var intersection int
	for w := range setA {
		if setB[w] {
			intersection++
		}
	}
	union := len(setA) + len(setB) - intersection
	if union == 0 {
		return 0
	}
	return float64(intersection) / float64(union)
}

// isGlobalKind returns true if the kind is a global-scope kind.
func isGlobalKind(kind string) bool {
	return kind == MemoryKindIdentity || kind == MemoryKindUserPreference || kind == MemoryKindGlossary
}

func defaultClassificationForKind(kind string) string {
	switch kind {
	case MemoryKindDecision, MemoryKindProcedure:
		return "foundational"
	case MemoryKindDiscovery:
		return "observational"
	default:
		return "tactical"
	}
}

func (s *Store) tableExists(name string) bool {
	var c int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, name).Scan(&c)
	return err == nil && c > 0
}

// MemoryTimelineResult holds the result of a memory timeline query.
type MemoryTimelineResult struct {
	Anchor       MemoryItem   `json:"anchor"`
	Before       []MemoryItem `json:"before"`
	After        []MemoryItem `json:"after"`
	TotalInRange int          `json:"total_in_range"`
}

// MemoryTimeline returns memories near a specific memory item in time, within the same project.
func (s *Store) MemoryTimeline(memoryID int64, count int) (*MemoryTimelineResult, error) {
	if count <= 0 {
		count = 3
	}

	anchor, err := s.GetMemory(memoryID)
	if err != nil {
		return nil, fmt.Errorf("timeline: memory #%d not found: %w", memoryID, err)
	}

	// Get memories before the anchor (same project, older by updated_at, using id as tiebreaker)
	beforeRows, err := s.queryItHook(s.db, `
		SELECT id, created_at, updated_at, project_id, actor_id, kind, scope, title, body, tags,
		       source, status, superseded_by, expires_at,
		       domain, evidence_json, applies_to_json, related_json, classification,
		       access_count, last_accessed, valid_from, valid_to, superseded_at, session_id, trust_level,
		       ingested_at, written_by,
		       trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		       source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
		       0 AS relevance_score
		FROM memory_items
		WHERE project_id = ? AND (julianday(updated_at) < julianday(?) OR (julianday(updated_at) = julianday(?) AND id < ?)) AND status = 'active'
		  AND `+derivedSourceEligibleSQL("")+`
		ORDER BY julianday(updated_at) DESC, id DESC
		LIMIT ?`,
		anchor.ProjectID, anchor.UpdatedAt, anchor.UpdatedAt, anchor.ID, "now", "now", count,
	)
	if err != nil {
		return nil, fmt.Errorf("timeline: before query: %w", err)
	}
	defer beforeRows.Close()

	var before []MemoryItem
	for beforeRows.Next() {
		item, err := s.scanMemoryRow(beforeRows)
		if err != nil {
			return nil, err
		}
		before = append(before, *item)
	}
	if err := beforeRows.Err(); err != nil {
		return nil, err
	}
	// Reverse to chronological order (oldest first)
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}

	// Get memories after the anchor (same project, newer by updated_at, using id as tiebreaker)
	afterRows, err := s.queryItHook(s.db, `
		SELECT id, created_at, updated_at, project_id, actor_id, kind, scope, title, body, tags,
		       source, status, superseded_by, expires_at,
		       domain, evidence_json, applies_to_json, related_json, classification,
		       access_count, last_accessed, valid_from, valid_to, superseded_at, session_id, trust_level,
		       ingested_at, written_by,
		       trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		       source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
		       0 AS relevance_score
		FROM memory_items
		WHERE project_id = ? AND (julianday(updated_at) > julianday(?) OR (julianday(updated_at) = julianday(?) AND id > ?)) AND status = 'active'
		  AND `+derivedSourceEligibleSQL("")+`
		ORDER BY julianday(updated_at) ASC, id ASC
		LIMIT ?`,
		anchor.ProjectID, anchor.UpdatedAt, anchor.UpdatedAt, anchor.ID, "now", "now", count,
	)
	if err != nil {
		return nil, fmt.Errorf("timeline: after query: %w", err)
	}
	defer afterRows.Close()

	var after []MemoryItem
	for afterRows.Next() {
		item, err := s.scanMemoryRow(afterRows)
		if err != nil {
			return nil, err
		}
		after = append(after, *item)
	}
	if err := afterRows.Err(); err != nil {
		return nil, err
	}

	// Count total in range for context
	var total int
	s.db.QueryRow(
		`SELECT COUNT(*) FROM memory_items WHERE project_id = ? AND status = 'active' AND `+derivedSourceEligibleSQL(""),
		anchor.ProjectID, "now", "now",
	).Scan(&total)

	return &MemoryTimelineResult{
		Anchor:       *anchor,
		Before:       before,
		After:        after,
		TotalInRange: total,
	}, nil
}

// ForgetMemory archives a memory with a documented reason.
// Sets status='archived', valid_to=now, and writes an audit log entry.
// The memory remains retrievable but is excluded from default active queries.
func (s *Store) ForgetMemory(id int64, reason, actorID string) error {
	return s.withTx(func(tx *sql.Tx) error {
		existing, err := s.getMemoryTx(tx, id)
		if err != nil {
			return err
		}
		if err := mutableMemory(existing); err != nil {
			return err
		}

		// Archive the memory
		_, err = s.execHook(tx,
			`UPDATE memory_items SET status = 'archived',
			 valid_to = strftime('%Y-%m-%dT%H:%M:%f','now'),
			 updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')
			 WHERE id = ?`, id)
		if err != nil {
			return err
		}

		// Write audit log
		if err := s.logMemoryAudit(tx, id, auditActionArchive, actorID, existing.SessionID, existing.TrustLevel, reason); err != nil {
			return err
		}

		return nil
	})
}

// InvalidateMemory marks a memory as temporally expired by setting valid_to=now.
// Unlike ForgetMemory, the status remains active — the memory is still a valid
// record of what was believed to be true, but temporal filters (asof:) will
// exclude it from current-knowledge queries.
//
// This implements bi-temporal invalidation: the memory's valid_to is set to the
// current time, while ingested_at remains its original ingestion timestamp.
// Queries with asof:<past_timestamp> can still retrieve the memory as it was
// known at that point in time.
func (s *Store) InvalidateMemory(id int64, reason string) error {
	return s.withTx(func(tx *sql.Tx) error {
		item, err := s.getMemoryTx(tx, id)
		if err != nil {
			return fmt.Errorf("invalidate memory %d: %w", id, err)
		}
		if err := mutableMemory(item); err != nil {
			return err
		}
		_, err = s.execHook(tx,
			`UPDATE memory_items SET
			 valid_to = strftime('%Y-%m-%dT%H:%M:%f','now'),
			 updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')
			 WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("invalidate memory %d: %w", id, err)
		}
		return s.logMemoryAudit(tx, id, "invalidate", item.ActorID, item.SessionID, item.TrustLevel, reason)
	})
}

// AddRelation creates a typed relation between two memory items.
func (s *Store) AddRelation(fromID, toID int64, relation string) error {
	return s.changeRelation(fromID, toID, relation, "add_relation",
		`INSERT OR IGNORE INTO memory_relations (from_obs_id, to_obs_id, relation) VALUES (?, ?, ?)`)
}

// RemoveRelation removes a relation between two memory items.
func (s *Store) RemoveRelation(fromID, toID int64, relation string) error {
	return s.changeRelation(fromID, toID, relation, "remove_relation",
		`DELETE FROM memory_relations WHERE from_obs_id = ? AND to_obs_id = ? AND relation = ?`)
}

func (s *Store) changeRelation(fromID, toID int64, relation, action, query string) error {
	return s.withTx(func(tx *sql.Tx) error {
		res, err := s.execHook(tx, query, fromID, toID, relation)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		snapshot, _ := json.Marshal(map[string]any{"from_id": fromID, "to_id": toID, "relation": relation})
		return appendAuditLogTx(tx, AuditLogEntry{ObsID: fmt.Sprintf("rel-%d-%d", fromID, toID),
			Action: action, Snapshot: string(snapshot)})
	})
}

// GetRelated returns memory items related to the given ID.
func (s *Store) GetRelated(id int64, relation string) ([]MemoryItem, error) {
	query := `SELECT m.id, m.created_at, m.updated_at, m.project_id, m.actor_id, m.kind, m.scope, m.title, m.body, m.tags,
	          m.source, m.status, m.superseded_by, m.expires_at,
	          m.domain, m.evidence_json, m.applies_to_json, m.related_json, m.classification,
	          m.access_count, m.last_accessed, m.valid_from, m.valid_to, m.superseded_at, m.session_id, m.trust_level,
	          ingested_at, written_by,
	          trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
	          source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
	          0 AS relevance_score
	          FROM memory_items m
	          JOIN memory_relations r ON (r.to_obs_id = m.id OR r.from_obs_id = m.id)
	          WHERE (r.from_obs_id = ? OR r.to_obs_id = ?) AND ` + derivedSourceEligibleSQL("m")
	args := []any{id, id, "now", "now"}
	if relation != "" {
		query += ` AND r.relation = ?`
		args = append(args, relation)
	}
	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MemoryItem
	for rows.Next() {
		item, err := s.scanMemoryRow(rows)
		if err == nil {
			if item.ID != id {
				items = append(items, *item)
			}
		}
	}
	return items, nil
}

// GetTemporalState returns memory_items about the named entity that were
// active at the given asof timestamp (bi-temporal query — T2.3).
func (s *Store) GetTemporalState(entity, asof, project string) ([]MemoryItem, error) {
	if strings.TrimSpace(entity) == "" {
		return nil, fmt.Errorf("entity is required")
	}
	asofTime, err := parseISOTime(asof)
	if err != nil {
		return nil, fmt.Errorf("invalid asof timestamp: %w", err)
	}
	asofStr := asofTime.Format(time.RFC3339Nano)

	query := `SELECT m.id, m.created_at, m.updated_at, m.project_id, m.actor_id, m.kind, m.scope, m.title, m.body, m.tags,
		     source, status, superseded_by, expires_at,
		     domain, evidence_json, applies_to_json, related_json, classification,
		     access_count, last_accessed, valid_from, valid_to, superseded_at, session_id, trust_level,
		     ingested_at, written_by,
		     trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		     source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
		     0 AS relevance_score
		 FROM memory_items m
		 JOIN obs_entities oe ON oe.obs_id = m.id
		 JOIN entities e ON e.id = oe.entity_id
		 WHERE lower(e.name) = lower(?)
		   AND m.status = ?
		   AND (m.valid_from IS NULL OR m.valid_from = '' OR julianday(m.valid_from) <= julianday(?))
		   AND (m.valid_to IS NULL OR m.valid_to = '' OR julianday(m.valid_to) > julianday(?))
		   AND ` + derivedSourceEligibleSQL("m")
	args := []any{entity, MemoryStatusActive, asofStr, asofStr, asofStr, asofStr}
	if strings.TrimSpace(project) != "" {
		query += ` AND e.project_key = ?`
		args = append(args, project)
	}
	query += ` ORDER BY m.updated_at DESC`

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MemoryItem
	for rows.Next() {
		item, err := s.scanMemoryRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

// GetLineage traces the evolution of a topic_key by following supersedes chains
// from the most recent memory backwards through all predecessors (T2.3).
func (s *Store) GetTopicLineage(topicKey string) ([]MemoryItem, error) {
	if strings.TrimSpace(topicKey) == "" {
		return nil, fmt.Errorf("topic_key is required")
	}
	query := `SELECT m.id, m.created_at, m.updated_at, m.project_id, m.actor_id, m.kind, m.scope, m.title, m.body, m.tags,
		     m.source, m.status, m.superseded_by, m.expires_at,
		     m.domain, m.evidence_json, m.applies_to_json, m.related_json, m.classification,
		     m.access_count, m.last_accessed, m.valid_from, m.valid_to, m.superseded_at, m.session_id, m.trust_level,
		     m.ingested_at, m.written_by,
		     m.trigger_condition, m.utility_weight, m.consolidated_from, m.dream_keys, m.derived_from,
		     m.source_type, m.origin_revision, m.verified_at, m.verified_by, m.revoked_at, m.revoked_by, m.revocation_reason,
		     0 AS relevance_score
		 FROM memory_items m
		 JOIN memory_relations r ON r.to_obs_id = m.id
		 WHERE r.relation = ?
		   AND r.from_obs_id IN (
		     SELECT from_obs_id FROM memory_relations r2
		     JOIN memory_items m2 ON m2.id = r2.from_obs_id OR m2.id = r2.to_obs_id
		     WHERE m2.title LIKE ? AND r2.relation = ?
		   )
		   AND m.status = ?
		   AND ` + derivedSourceEligibleSQL("m") + `
		 ORDER BY m.updated_at DESC`

	pattern := "%" + topicKey + "%"
	rows, err := s.queryItHook(s.db, query, RelationSupersedes, pattern, RelationSupersedes, MemoryStatusActive, "now", "now")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MemoryItem
	for rows.Next() {
		item, err := s.scanMemoryRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

// GetSupersededBy returns memories that supersede the given memory (T2.3).
// Follows the relation chain forward: which memories replaced this one?
func (s *Store) GetSupersededBy(obsID int64) ([]MemoryItem, error) {
	if obsID <= 0 {
		return nil, fmt.Errorf("obs_id is required")
	}
	query := `SELECT m.id, m.created_at, m.updated_at, m.project_id, m.actor_id, m.kind, m.scope, m.title, m.body, m.tags,
		     m.source, m.status, m.superseded_by, m.expires_at,
		     m.domain, m.evidence_json, m.applies_to_json, m.related_json, m.classification,
		     m.access_count, m.last_accessed, m.valid_from, m.valid_to, m.superseded_at, m.session_id, m.trust_level,
		     m.ingested_at, m.written_by,
		     m.trigger_condition, m.utility_weight, m.consolidated_from, m.dream_keys, m.derived_from,
		     m.source_type, m.origin_revision, m.verified_at, m.verified_by, m.revoked_at, m.revoked_by, m.revocation_reason,
		     0 AS relevance_score
		 FROM memory_items m
		 WHERE m.id IN (
		     SELECT from_obs_id FROM memory_relations WHERE to_obs_id = ? AND relation = ?
		     UNION
		     SELECT to_obs_id FROM memory_relations WHERE from_obs_id = ? AND relation = ?
		 )
		   AND m.status = ?
		   AND ` + derivedSourceEligibleSQL("m") + `
		 ORDER BY m.updated_at DESC`

	rows, err := s.queryItHook(s.db, query, obsID, RelationSupersedes, obsID, RelationSupersedes, MemoryStatusActive, "now", "now")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MemoryItem
	for rows.Next() {
		item, err := s.scanMemoryRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

// parseISOTime parses common ISO timestamp formats and returns UTC time.
func parseISOTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, f := range formats {
		if t, err := time.Parse(f, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp format: %q", s)
}

// CandidateGroup holds a group of source memories that can be consolidated.
type CandidateGroup struct {
	ProjectID    string
	Domain       string
	Kind         string
	SourceIDs    []int64
	SourceTitles []string
}

// int64sToCommaString converts a slice of int64 to a comma-separated string.
func int64sToCommaString(ids []int64) string {
	var sb strings.Builder
	for i, id := range ids {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(fmt.Sprintf("%d", id))
	}
	return sb.String()
}

// GenerateConsolidationCandidates finds groups of observational memories (≥3 per
// project+domain+kind) and creates candidate memories for review. When dryRun is
// true, no writes are performed. Returns the number of candidates created (0 if
// dryRun) and summaries describing each candidate.
func (s *Store) GenerateConsolidationCandidates(project, domain string, dryRun bool) (int, []string, error) {
	// Query observational, active memories.
	query := `
		SELECT id, title, project_id, COALESCE(domain, '') AS dom, kind, trust_level
		FROM memory_items
		WHERE status = 'active' AND revoked_at = '' AND classification = 'observational'`
	args := []any{}
	if project != "" {
		query += ` AND project_id = ?`
		args = append(args, project)
	}
	if domain != "" {
		query += ` AND domain = ?`
		args = append(args, domain)
	}
	query += ` ORDER BY project_id, dom, kind, updated_at DESC`

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return 0, nil, fmt.Errorf("consolidation query: %w", err)
	}
	defer rows.Close()

	type groupKey struct {
		projectID, dom, kind string
		visibleToLowTrust    bool
	}
	groups := make(map[groupKey]*CandidateGroup)

	for rows.Next() {
		var id int64
		var title, proj, dom, kind, trust string
		if err := rows.Scan(&id, &title, &proj, &dom, &kind, &trust); err != nil {
			return 0, nil, fmt.Errorf("scan row: %w", err)
		}
		k := groupKey{projectID: proj, dom: dom, kind: kind, visibleToLowTrust: VisibleTrustLevelsForLowTrust[trust]}
		g, ok := groups[k]
		if !ok {
			g = &CandidateGroup{ProjectID: proj, Domain: dom, Kind: kind}
			groups[k] = g
		}
		g.SourceIDs = append(g.SourceIDs, id)
		g.SourceTitles = append(g.SourceTitles, title)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("rows iteration: %w", err)
	}

	var candidates []*CandidateGroup
	for _, g := range groups {
		if len(g.SourceIDs) >= 3 {
			candidates = append(candidates, g)
		}
	}

	var summaries []string
	created := 0
	for _, g := range candidates {
		idsStr := int64sToCommaString(g.SourceIDs)

		// Duplicate avoidance: skip if a candidate with the same consolidated_from already exists.
		var existing int
		_ = s.db.QueryRow(
			`SELECT COUNT(*) FROM memory_items WHERE source = 'consolidation' AND consolidated_from = ?`,
			idsStr,
		).Scan(&existing)
		if existing > 0 {
			continue
		}

		// Build candidate content.
		domainPrefix := g.Domain
		if domainPrefix == "" {
			domainPrefix = g.ProjectID
		}
		candTitle := fmt.Sprintf("Consolidation candidate: %s/%s", domainPrefix, g.Kind)
		candBody := strings.Join(g.SourceTitles, "\n")

		if dryRun {
			summaries = append(summaries, fmt.Sprintf(
				"[dry-run] would create: %s (%d sources: %s)",
				candTitle, len(g.SourceIDs), strings.Join(g.SourceTitles, " | "),
			))
			continue
		}

		_, err := s.AddMemory(AddMemoryParams{ProjectID: g.ProjectID, Kind: g.Kind, Scope: MemoryScopeProject,
			Title: candTitle, Body: candBody, Source: "consolidation", Domain: g.Domain,
			Classification: "tactical", TrustLevel: "agent", ConsolidatedFrom: idsStr, initialStatus: MemoryStatusCandidate})
		if err != nil {
			return created, summaries, fmt.Errorf("insert candidate %s: %w", candTitle, err)
		}
		created++
		summaries = append(summaries, fmt.Sprintf("created: %s (%d sources)", candTitle, len(g.SourceIDs)))
	}

	return created, summaries, nil
}

// CountCandidates returns the number of candidate-status memories for a project
// (or all projects if project is empty).
func (s *Store) CountCandidates(project string) (int, error) {
	query := `SELECT COUNT(*) FROM memory_items WHERE status = ?`
	args := []any{MemoryStatusCandidate}
	if project != "" {
		query += ` AND project_id = ?`
		args = append(args, project)
	}
	var count int
	if err := s.db.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count candidates: %w", err)
	}
	return count, nil
}

// ConsolidationCandidateGroup represents one candidate plus the episodic source
// memories it was built from. The calling agent synthesizes the semantic summary.
type ConsolidationCandidateGroup struct {
	Candidate MemoryItem
	Sources   []MemoryItem
}

// GetConsolidationCandidates returns candidate groups for agent review. Each
// group includes the candidate record plus the underlying episodic source
// memories referenced by consolidated_from.
func (s *Store) GetConsolidationCandidates(project, domain string) ([]ConsolidationCandidateGroup, error) {
	query := `
		SELECT id, created_at, updated_at, project_id, actor_id, kind, scope,
		       title, body, tags, source, status, superseded_by, expires_at,
		       domain, evidence_json, applies_to_json, related_json, classification,
		       access_count, last_accessed, valid_from, valid_to, superseded_at,
		       session_id, trust_level, ingested_at, written_by,
		       trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		       source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason, 0 AS relevance_score
		FROM memory_items
		WHERE status = ?`
	args := []any{MemoryStatusCandidate}
	if project != "" {
		query += ` AND project_id = ?`
		args = append(args, project)
	}
	if domain != "" {
		query += ` AND domain = ?`
		args = append(args, domain)
	}
	query += ` ORDER BY domain, kind, updated_at DESC`

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get consolidation candidates: %w", err)
	}
	defer rows.Close()

	var groups []ConsolidationCandidateGroup
	for rows.Next() {
		candidate, err := s.scanMemoryRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan candidate: %w", err)
		}

		sourceIDs := strings.Split(candidate.ConsolidatedFrom, ",")
		sources := make([]MemoryItem, 0, len(sourceIDs))
		for _, sidStr := range sourceIDs {
			sidStr = strings.TrimSpace(sidStr)
			if sidStr == "" {
				continue
			}
			sid, err := strconv.ParseInt(sidStr, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("parse consolidated_from %q: %w", sidStr, err)
			}
			source, err := s.GetMemory(sid)
			if err != nil {
				return nil, fmt.Errorf("load source memory %d: %w", sid, err)
			}
			sources = append(sources, *source)
		}

		groups = append(groups, ConsolidationCandidateGroup{
			Candidate: *candidate,
			Sources:   sources,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration: %w", err)
	}
	return groups, nil
}

// MarkConsolidated archives a reviewed candidate and its source episodic
// memories after the agent has saved a semantic consolidation memory.
func (s *Store) MarkConsolidated(candidateID, consolidatedMemoryID int64) error {
	return s.withTx(func(tx *sql.Tx) error {
		candidate, err := s.getMemoryTx(tx, candidateID)
		if err != nil {
			return fmt.Errorf("get candidate: %w", err)
		}
		if candidate.Status != MemoryStatusCandidate {
			return fmt.Errorf("memory %d is not a candidate (status=%s)", candidateID, candidate.Status)
		}

		consolidated, err := s.getMemoryTx(tx, consolidatedMemoryID)
		if err != nil {
			return fmt.Errorf("get consolidated memory: %w", err)
		}
		if consolidated.Source != "consolidation" {
			return fmt.Errorf("memory %d must have source='consolidation'", consolidatedMemoryID)
		}
		if err := mutableMemory(consolidated); err != nil {
			return err
		}
		if err := s.recordLineageTx(tx, consolidatedMemoryID, candidateID, "consolidated_from", candidate.UpdatedAt); err != nil {
			return fmt.Errorf("record candidate lineage: %w", err)
		}

		nowExpr := `strftime('%Y-%m-%dT%H:%M:%f','now')`
		_, err = s.execHook(tx,
			`UPDATE memory_items
			 SET status = 'archived', superseded_by = ?, superseded_at = `+nowExpr+`, updated_at = `+nowExpr+`
			 WHERE id = ?`,
			consolidatedMemoryID, candidateID,
		)
		if err != nil {
			return fmt.Errorf("archive candidate: %w", err)
		}

		sourceIDs := strings.Split(candidate.ConsolidatedFrom, ",")
		for _, sidStr := range sourceIDs {
			sidStr = strings.TrimSpace(sidStr)
			if sidStr == "" {
				continue
			}
			sid, err := strconv.ParseInt(sidStr, 10, 64)
			if err != nil {
				return fmt.Errorf("parse source id %q: %w", sidStr, err)
			}
			source, err := s.getMemoryTx(tx, sid)
			if err != nil {
				return fmt.Errorf("get source memory %d: %w", sid, err)
			}
			if err := mutableMemory(source); err != nil {
				return err
			}
			if VisibleTrustLevelsForLowTrust[consolidated.TrustLevel] && !VisibleTrustLevelsForLowTrust[source.TrustLevel] {
				return fmt.Errorf("consolidated memory cannot expose protected source %d", sid)
			}
			if err := s.recordLineageTx(tx, consolidatedMemoryID, sid, "consolidated_from", source.UpdatedAt); err != nil {
				return fmt.Errorf("record source lineage: %w", err)
			}
			_, err = s.execHook(tx,
				`UPDATE memory_items
				 SET status = 'archived', superseded_by = ?, superseded_at = `+nowExpr+`, updated_at = `+nowExpr+`, written_by = 'consolidation'
				 WHERE id = ? AND status <> 'revoked' AND revoked_at = ''`,
				consolidatedMemoryID, sid,
			)
			if err != nil {
				return fmt.Errorf("archive source memory %d: %w", sid, err)
			}
			_, err = s.execHook(tx,
				`INSERT OR IGNORE INTO memory_relations (from_obs_id, to_obs_id, relation) VALUES (?, ?, ?)`,
				consolidatedMemoryID, sid, RelationSupersedes,
			)
			if err != nil {
				return fmt.Errorf("link consolidated memory %d to source %d: %w", consolidatedMemoryID, sid, err)
			}
		}

		_, err = s.execHook(tx,
			`INSERT OR IGNORE INTO memory_relations (from_obs_id, to_obs_id, relation) VALUES (?, ?, ?)`,
			consolidatedMemoryID, candidateID, RelationImplements,
		)
		if err != nil {
			return fmt.Errorf("link consolidated memory %d to candidate %d: %w", consolidatedMemoryID, candidateID, err)
		}
		return nil
	})
}

// ─── Lifecycle/Decay Primitives ──────────────────────────────────────────────────

// LifecycleDecayConfig controls how DecayMemories operates.
type LifecycleDecayConfig struct {
	// MaxAgeDays: memories older than this (by updated_at) are eligible for decay.
	// 0 = default (90 days).
	MaxAgeDays int
	// DecayFactor: multiplier applied to utility_weight per decay pass (0.0-1.0).
	// 0.0 = default (0.9). Lower = more aggressive decay.
	DecayFactor float64
	// MinUtilityWeight: floor below which memories become stale candidates for archive.
	// 0.0 = default (0.1).
	MinUtilityWeight float64
	// DryRun: report counts without making changes.
	DryRun bool
}

// DefaultLifecycleDecayConfig returns a LifecycleDecayConfig with sensible defaults.
func DefaultLifecycleDecayConfig() LifecycleDecayConfig {
	return LifecycleDecayConfig{
		MaxAgeDays:       90,
		DecayFactor:      0.9,
		MinUtilityWeight: 0.1,
		DryRun:           false,
	}
}

// DecayMemories reduces utility_weight for old, unaccessed memories.
// Foundational-classification memories are always protected from decay.
// Returns (decayedCount, staleCount) — staleCount is the number of memories
// whose utility_weight fell below MinUtilityWeight as a result of this pass.
func (s *Store) DecayMemories(cfg LifecycleDecayConfig) (int, int, error) {
	if cfg.MaxAgeDays <= 0 {
		cfg.MaxAgeDays = 90
	}
	if cfg.DecayFactor <= 0 || cfg.DecayFactor > 1 {
		cfg.DecayFactor = 0.9
	}
	if cfg.MinUtilityWeight <= 0 {
		cfg.MinUtilityWeight = 0.1
	}

	if cfg.DryRun {
		// Count decayable memories (active, non-foundational, older than maxAgeDays, utility_weight > 0).
		var decayable int
		err := s.db.QueryRow(
			`SELECT COUNT(*) FROM memory_items
			 WHERE status = 'active'
			   AND classification != 'foundational'
			   AND utility_weight > 0
			   AND datetime(updated_at) < datetime('now', ?)`,
			fmt.Sprintf("-%d days", cfg.MaxAgeDays),
		).Scan(&decayable)
		if err != nil {
			return 0, 0, fmt.Errorf("decay dry-run count: %w", err)
		}

		// Count how many would fall below MinUtilityWeight after decay.
		var stale int
		err = s.db.QueryRow(
			`SELECT COUNT(*) FROM memory_items
			 WHERE status = 'active'
			   AND classification != 'foundational'
			   AND utility_weight > 0
			   AND utility_weight * ? < ?
			   AND datetime(updated_at) < datetime('now', ?)`,
			cfg.DecayFactor, cfg.MinUtilityWeight,
			fmt.Sprintf("-%d days", cfg.MaxAgeDays),
		).Scan(&stale)
		if err != nil {
			return 0, 0, fmt.Errorf("decay stale dry-run count: %w", err)
		}
		return decayable, stale, nil
	}

	// Apply decay: utility_weight = utility_weight * DecayFactor.
	res, err := s.db.Exec(
		`UPDATE memory_items
		 SET utility_weight = ROUND(utility_weight * ?, 4),
		     updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')
		 WHERE status = 'active'
		   AND classification != 'foundational'
		   AND utility_weight > 0
		   AND datetime(updated_at) < datetime('now', ?)`,
		cfg.DecayFactor,
		fmt.Sprintf("-%d days", cfg.MaxAgeDays),
	)
	if err != nil {
		return 0, 0, fmt.Errorf("decay memories: %w", err)
	}
	decayed, _ := res.RowsAffected()

	// Count how many became stale (now below min utility weight).
	var stale int
	err = s.db.QueryRow(
		`SELECT COUNT(*) FROM memory_items
		 WHERE status = 'active'
		   AND classification != 'foundational'
		   AND utility_weight > 0
		   AND utility_weight < ?`,
		cfg.MinUtilityWeight,
	).Scan(&stale)
	if err != nil {
		return int(decayed), 0, fmt.Errorf("stale count: %w", err)
	}

	return int(decayed), stale, nil
}

// ArchiveStaleCandidates archives candidate-status memories older than maxAgeDays.
// Candidate memories that were never promoted to active by agent review are
// auto-archived to prevent accumulation of unreviewed candidate noise.
// Skips if DryRun is set. Returns count of archived candidates.
func (s *Store) ArchiveStaleCandidates(maxAgeDays int, dryRun bool) (int, error) {
	if maxAgeDays <= 0 {
		maxAgeDays = 30
	}

	ageExpr := fmt.Sprintf("-%d days", maxAgeDays)

	if dryRun {
		var count int
		err := s.db.QueryRow(
			`SELECT COUNT(*) FROM memory_items
			 WHERE status = 'candidate'
			   AND datetime(updated_at) < datetime('now', ?)`,
			ageExpr,
		).Scan(&count)
		return count, err
	}

	res, err := s.db.Exec(
		`UPDATE memory_items
		 SET status = 'archived',
		     updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')
		 WHERE status = 'candidate'
		   AND datetime(updated_at) < datetime('now', ?)`,
		ageExpr,
	)
	if err != nil {
		return 0, fmt.Errorf("archive stale candidates: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ArchiveLowUtilityMemories archives active memories whose utility_weight has
// decayed below minWeight. Foundational memories are always protected.
// Returns the count of archived memories.
func (s *Store) ArchiveLowUtilityMemories(minWeight float64, dryRun bool) (int, error) {
	if minWeight <= 0 {
		minWeight = 0.05
	}

	if dryRun {
		var count int
		err := s.db.QueryRow(
			`SELECT COUNT(*) FROM memory_items
			 WHERE status = 'active'
			   AND classification != 'foundational'
			   AND utility_weight > 0
			   AND utility_weight < ?`,
			minWeight,
		).Scan(&count)
		return count, err
	}

	res, err := s.db.Exec(
		`UPDATE memory_items
		 SET status = 'archived',
		     updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')
		 WHERE status = 'active'
		   AND classification != 'foundational'
		   AND utility_weight > 0
		   AND utility_weight < ?`,
		minWeight,
	)
	if err != nil {
		return 0, fmt.Errorf("archive low utility memories: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// BulkSeedMemoryParams is a lean parameter set for bulk benchmark seeding.
// It omits fields that are irrelevant during seeding (tags, evidence, applies-to,
// idempotency keys, etc.) to minimise per-row overhead.
type BulkSeedMemoryParams struct {
	ProjectID string
	Kind      string
	Title     string
	Body      string
	Domain    string
	SessionID string
}

// BulkSeedMemories inserts all params in a single SQLite transaction using a
// prepared statement, returning the assigned IDs in the same order.
//
// It intentionally skips:
//   - memory_revisions entries (audit trail not needed for benchmarks)
//   - audit log entries
//   - derived-job enqueueing
//   - body token-limit truncation (benchmarks want the full haystack content)
//
// FTS5 triggers (mem_fts_insert) still fire per-row inside the transaction,
// so the search index is fully populated when the call returns.
// This path is not intended for production writes.
func (s *Store) BulkSeedMemories(params []BulkSeedMemoryParams) ([]int64, error) {
	if len(params) == 0 {
		return nil, nil
	}

	ids := make([]int64, 0, len(params))
	err := s.withTx(func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`
			INSERT INTO memory_items
				(project_id, actor_id, kind, scope, title, body, tags, source, status, expires_at,
				 domain, evidence_json, applies_to_json, related_json, session_id, trust_level,
				 classification, written_by, trigger_condition, utility_weight, consolidated_from, idempotency_key)
			VALUES (?, 'bench', ?, ?, ?, ?, '[]', 'bench', ?, ?,
			        ?, '{}', '[]', '[]', ?, 'system',
			        ?, 'bench', '', 1.0, '', '')`)
		if err != nil {
			return fmt.Errorf("BulkSeedMemories prepare: %w", err)
		}
		defer stmt.Close()

		for _, p := range params {
			projectID, _ := NormalizeProject(p.ProjectID)
			kind := p.Kind
			if !ValidMemoryKinds[kind] {
				kind = MemoryKindDiscovery
			}
			scope := MemoryScopeProject
			if isGlobalKind(kind) {
				scope = MemoryScopeGlobal
			}
			title := stripPrivateTags(p.Title)
			body := stripPrivateTags(p.Body)
			expiresAt := MemoryExpiresAt(kind)
			classification := defaultClassificationForKind(kind)

			res, err := stmt.Exec(
				projectID, kind, scope, title, body,
				MemoryStatusActive, expiresAt,
				p.Domain, p.SessionID,
				classification,
			)
			if err != nil {
				return fmt.Errorf("BulkSeedMemories insert %q: %w", p.Title, err)
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}
