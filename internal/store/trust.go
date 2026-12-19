package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var ErrTrustProjectNotAllowed = errors.New("project not allowed")

func checkTrustProject(allowed []string, project string) error {
	if len(allowed) > 0 && !slices.Contains(allowed, project) {
		return ErrTrustProjectNotAllowed
	}
	return nil
}

func (s *Store) ensureAuditTable() error {
	_, err := s.execHook(s.db, `
		CREATE TABLE IF NOT EXISTS audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			obs_id TEXT NOT NULL,
			action TEXT NOT NULL,
			actor_id TEXT,
			session_id TEXT,
			trust_level TEXT,
			ts TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f','now')),
			snapshot TEXT
		);
		CREATE INDEX IF NOT EXISTS idx_audit_obs ON audit_log(obs_id);
		CREATE INDEX IF NOT EXISTS idx_audit_session ON audit_log(session_id)
	`)
	return err
}

// GetMemoryScoped reads a memory only if it belongs to the project or is global.
func (s *Store) GetMemoryScoped(id int64, projectID string) (*MemoryItem, error) {
	item, err := s.PeekMemory(id)
	if err != nil {
		return nil, err
	}
	project, _ := NormalizeProject(projectID)
	if item.Status == MemoryStatusRevoked || item.RevokedAt != "" ||
		(item.Scope != MemoryScopeGlobal && (project == "" || project != item.ProjectID)) {
		return nil, sql.ErrNoRows
	}
	_ = s.logAccessStats(id)
	return item, nil
}

func trustTimestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000")
}

func mutableMemory(item *MemoryItem) error {
	if item.Status == MemoryStatusRevoked || item.RevokedAt != "" {
		return fmt.Errorf("memory %d is revoked", item.ID)
	}
	return nil
}

// PromoteMemoryTrust records an explicit increase in trust with its author and reason.
func (s *Store) PromoteMemoryTrust(id int64, newTrust, actor, reason string) error {
	level := normalizeTrust(newTrust)
	if TrustRank(level) == 0 || strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" {
		return fmt.Errorf("higher trust level, actor and reason are required")
	}
	return s.withTx(func(tx *sql.Tx) error {
		item, err := s.getMemoryTx(tx, id)
		if err != nil {
			return err
		}
		if err := mutableMemory(item); err != nil {
			return err
		}
		if TrustRank(level) <= TrustRank(item.TrustLevel) {
			return fmt.Errorf("trust must increase")
		}
		if _, err := tx.Exec(`UPDATE memory_items SET trust_level = ?, updated_at = ? WHERE id = ?`, level, trustTimestamp(), id); err != nil {
			return err
		}
		snapshot, _ := json.Marshal(map[string]string{"old_trust": item.TrustLevel, "new_trust": level})
		return appendAuditLogTx(tx, AuditLogEntry{ObsID: fmt.Sprintf("mem-%d", id), Action: "promote_trust", ActorID: actor,
			SessionID: item.SessionID, TrustLevel: level, Reason: reason, Snapshot: string(snapshot)})
	})
}

// VerifyMemory records a verification without changing expiry or validity.
func (s *Store) VerifyMemory(id int64, actor, reason string) error {
	return s.VerifyMemoryScoped(id, actor, reason, nil)
}

func (s *Store) VerifyMemoryScoped(id int64, actor, reason string, allowedProjects []string) error {
	if strings.TrimSpace(actor) == "" {
		return fmt.Errorf("verification actor is required")
	}
	return s.withTx(func(tx *sql.Tx) error {
		item, err := s.getMemoryTx(tx, id)
		if err != nil {
			return err
		}
		if err := checkTrustProject(allowedProjects, item.ProjectID); err != nil {
			return err
		}
		if err := mutableMemory(item); err != nil {
			return err
		}
		now := trustTimestamp()
		if _, err := tx.Exec(`UPDATE memory_items SET verified_at = ?, verified_by = ? WHERE id = ?`, now, actor, id); err != nil {
			return err
		}
		snapshot, _ := json.Marshal(map[string]string{"verified_at": now, "previous_verified_at": item.VerifiedAt})
		return appendAuditLogTx(tx, AuditLogEntry{ObsID: fmt.Sprintf("mem-%d", id), Action: "verify", ActorID: actor,
			SessionID: item.SessionID, TrustLevel: item.TrustLevel, Reason: reason, Snapshot: string(snapshot)})
	})
}

type RevokeRequest struct {
	MemoryID        int64
	Actor           string
	Reason          string
	Cascade         bool
	AllowedProjects []string
}

type RevokeResult struct {
	MemoryID    int64   `json:"memory_id"`
	CascadedIDs []int64 `json:"cascaded_ids"`
}

// RevokeMemory withdraws the specified memory and optionally every derivation.
func (s *Store) RevokeMemory(req RevokeRequest) (*RevokeResult, error) {
	if req.MemoryID <= 0 || strings.TrimSpace(req.Actor) == "" || strings.TrimSpace(req.Reason) == "" {
		return nil, fmt.Errorf("memory, revocation actor and reason are required")
	}
	result := &RevokeResult{MemoryID: req.MemoryID, CascadedIDs: []int64{}}
	err := s.withTx(func(tx *sql.Tx) error {
		now := trustTimestamp()
		if _, err := s.revokeMemoryTx(tx, req.MemoryID, req, now); err != nil {
			return err
		}
		if !req.Cascade {
			return nil
		}
		ids, err := descendantIDs(tx, req.MemoryID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			changed, err := s.revokeMemoryTx(tx, id, req, now)
			if err != nil {
				return err
			}
			if changed {
				result.CascadedIDs = append(result.CascadedIDs, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func descendantIDs(tx *sql.Tx, root int64) ([]int64, error) {
	rows, err := tx.Query(`
		WITH RECURSIVE descendants(id) AS (
			SELECT ?
			UNION SELECT l.child_id FROM memory_lineage l JOIN descendants d ON l.parent_id = d.id
			UNION SELECT m.id FROM memory_items m JOIN descendants d ON m.derived_from = d.id
			UNION SELECT m.id FROM memory_items m JOIN descendants d
			  ON instr(',' || replace(m.consolidated_from, ' ', '') || ',', ',' || d.id || ',') > 0
		)
		SELECT id FROM descendants WHERE id <> ? ORDER BY id`, root, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) revokeMemoryTx(tx *sql.Tx, id int64, req RevokeRequest, now string) (bool, error) {
	item, err := s.getMemoryTx(tx, id)
	if err != nil {
		return false, err
	}
	if err := checkTrustProject(req.AllowedProjects, item.ProjectID); err != nil {
		return false, err
	}
	if item.Status == MemoryStatusRevoked || item.RevokedAt != "" {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE memory_items SET status = ?, revoked_at = ?, revoked_by = ?,
		revocation_reason = ?, valid_to = ?, updated_at = ? WHERE id = ?`, MemoryStatusRevoked, now, req.Actor, req.Reason, now, now, id); err != nil {
		return false, err
	}
	if err := retireMemoryConflicts(tx, id, 0, req.Actor, now, "endpoint revoked"); err != nil {
		return false, err
	}
	snapshot, _ := json.Marshal(map[string]any{"root_id": req.MemoryID, "previous_status": item.Status})
	err = appendAuditLogTx(tx, AuditLogEntry{ObsID: fmt.Sprintf("mem-%d", id), Action: "revoke", ActorID: req.Actor,
		SessionID: item.SessionID, TrustLevel: item.TrustLevel, Reason: req.Reason, Snapshot: string(snapshot)})
	return err == nil, err
}

type MemoryConflict struct {
	ID               int64  `json:"id"`
	ProjectID        string `json:"project_id"`
	MemoryAID        int64  `json:"memory_a_id"`
	MemoryBID        int64  `json:"memory_b_id"`
	ConflictType     string `json:"conflict_type"`
	Status           string `json:"status"`
	ResolutionAction string `json:"resolution_action,omitempty"`
	ResolvedBy       string `json:"resolved_by,omitempty"`
	ResolvedAt       string `json:"resolved_at,omitempty"`
	WinningMemoryID  *int64 `json:"winning_memory_id,omitempty"`
	Reason           string `json:"reason,omitempty"`
	CreatedAt        string `json:"created_at"`
}

type ResolveConflictRequest struct {
	ConflictID      int64
	Action          string
	Actor           string
	Reason          string
	WinningMemoryID int64
	MergedTitle     string
	MergedBody      string
	AllowedProjects []string
}

const conflictSelect = `SELECT id, project_id, memory_a_id, memory_b_id, conflict_type, status, resolution_action,
	resolved_by, resolved_at, winning_memory_id, reason, created_at FROM memory_conflicts`

func scanConflict(row interface{ Scan(...any) error }) (MemoryConflict, error) {
	var c MemoryConflict
	err := row.Scan(&c.ID, &c.ProjectID, &c.MemoryAID, &c.MemoryBID, &c.ConflictType, &c.Status, &c.ResolutionAction,
		&c.ResolvedBy, &c.ResolvedAt, &c.WinningMemoryID, &c.Reason, &c.CreatedAt)
	return c, err
}

// ListConflicts lists durable conflict decisions, optionally restricted to a project or status.
func (s *Store) ListConflicts(projectID, status string, limit int) ([]MemoryConflict, error) {
	return s.ListConflictsScoped(projectID, status, limit, nil, false)
}

func (s *Store) ListConflictsScoped(projectID, status string, limit int, allowed []string, lowTrust bool) ([]MemoryConflict, error) {
	project, _ := NormalizeProject(projectID)
	if limit <= 0 {
		limit = 50
	}
	query := conflictSelect + " WHERE (? = '' OR status = ?)"
	args := []any{status, status}
	if project != "" {
		if err := checkTrustProject(allowed, project); err != nil {
			return nil, err
		}
		query += " AND project_id = ?"
		args = append(args, project)
	} else if len(allowed) > 0 {
		query += " AND project_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(allowed)), ",") + ")"
		for _, p := range allowed {
			args = append(args, p)
		}
	}
	query += ` AND EXISTS (SELECT 1 FROM memory_items a JOIN memory_items b ON b.id = memory_b_id
		WHERE a.id = memory_a_id AND a.project_id = memory_conflicts.project_id AND b.project_id = memory_conflicts.project_id`
	if lowTrust {
		query += " AND a.trust_level IN ('tool', 'untrusted') AND b.trust_level IN ('tool', 'untrusted')"
	}
	query += ") ORDER BY id DESC LIMIT ?"
	rows, err := s.db.Query(query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	conflicts := []MemoryConflict{}
	for rows.Next() {
		c, err := scanConflict(rows)
		if err != nil {
			return nil, err
		}
		if lowTrust {
			c.Reason, c.ResolvedBy = "", ""
			c.WinningMemoryID = nil
		}
		conflicts = append(conflicts, c)
	}
	return conflicts, rows.Err()
}

var conflictValue = regexp.MustCompile(`(?i)^\s*([a-z0-9_. /-]+?)\s*(?:=|:|\bis\b|\buses?\b)\s+(.+?)\s*$|^\s*([a-z0-9_. /-]+?)\s*[=:]\s*(.+?)\s*$`)
var conflictPolarity = regexp.MustCompile(`\b(?:not|never|no)\b`)

func detectDivergence(title, body, otherTitle, otherBody string) string {
	normalized := func(t string) string { return strings.Join(strings.Fields(strings.ToLower(t)), " ") }
	for _, pair := range [][2]string{{title, otherTitle}, {body, otherBody}} {
		a, b := normalized(pair[0]), normalized(pair[1])
		positive := func(v string) string { return normalized(conflictPolarity.ReplaceAllString(v, "")) }
		if a != b && positive(a) != "" && positive(a) == positive(b) &&
			conflictPolarity.MatchString(a) != conflictPolarity.MatchString(b) {
			return "opposing_polarity"
		}
	}
	values := func(text string) map[string]string {
		out := make(map[string]string)
		for _, line := range strings.Split(text, "\n") {
			m := conflictValue.FindStringSubmatch(line)
			if len(m) > 0 {
				out[normalized(firstNonEmpty(m[1], m[3]))] = strings.Trim(strings.Join(strings.Fields(firstNonEmpty(m[2], m[4])), " "), ".")
			}
		}
		return out
	}
	a, b := values(title+"\n"+body), values(otherTitle+"\n"+otherBody)
	for key, value := range a {
		if other, ok := b[key]; ok && value != other {
			return "value_divergence"
		}
	}
	return ""
}

// DetectAndRecordConflicts records explicit contradictions and simple polarity or value divergences.
func (s *Store) DetectAndRecordConflicts(projectID string, memID int64) ([]MemoryConflict, error) {
	project, _ := NormalizeProject(projectID)
	result := []MemoryConflict{}
	err := s.withTx(func(tx *sql.Tx) error {
		item, err := s.getMemoryTx(tx, memID)
		if err != nil {
			return err
		}
		if project == "" || item.ProjectID != project || item.Status != MemoryStatusActive || item.RevokedAt != "" {
			return fmt.Errorf("memory %d is not active in project %q", memID, project)
		}
		rows, err := tx.Query(`
			SELECT m.id, m.title, m.body, EXISTS (
				SELECT 1 FROM memory_relations r WHERE r.relation = 'contradicts'
				AND ((r.from_obs_id = m.id AND r.to_obs_id = ?) OR (r.to_obs_id = m.id AND r.from_obs_id = ?))
			) AS explicit FROM memory_items m
			WHERE m.id <> ? AND m.project_id = ? AND m.status = 'active' AND m.revoked_at = ''
			  AND `+notExpiredSQL("m")+` AND `+unreplacedSQL("m")+` AND `+validAtSQL("m")+`
			  AND (explicit OR (m.kind = ? AND m.domain = ?)) ORDER BY m.id`,
			memID, memID, memID, project, "now", "now", item.Kind, item.Domain)
		if err != nil {
			return err
		}
		defer rows.Close()
		type match struct {
			id   int64
			kind string
		}
		var matches []match
		for rows.Next() {
			var id int64
			var title, body string
			var explicit bool
			if err := rows.Scan(&id, &title, &body, &explicit); err != nil {
				return err
			}
			kind := "explicit_contradiction"
			if !explicit {
				kind = detectDivergence(item.Title, item.Body, title, body)
			}
			if kind != "" {
				matches = append(matches, match{id, kind})
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range matches {
			a, b := memID, m.id
			if a > b {
				a, b = b, a
			}
			if _, err := tx.Exec(`INSERT INTO memory_conflicts (project_id, memory_a_id, memory_b_id, conflict_type)
				VALUES (?, ?, ?, ?) ON CONFLICT(memory_a_id, memory_b_id) DO NOTHING`, project, a, b, m.kind); err != nil {
				return err
			}
			c, err := scanConflict(tx.QueryRow(conflictSelect+" WHERE memory_a_id = ? AND memory_b_id = ?", a, b))
			if err != nil {
				return err
			}
			if c.Status == "open" {
				result = append(result, c)
			}
		}
		return nil
	})
	return result, err
}

// ResolveConflict commits a conflict decision, its memory mutations and audit entry together.
func (s *Store) ResolveConflict(req ResolveConflictRequest) (*MemoryConflict, error) {
	return s.resolveConflict(req, 0, 0, "")
}

// ResolveConflictPair accepts the original memory-pair form used by MCP clients.
func (s *Store) ResolveConflictPair(req ResolveConflictRequest, a, b int64, relation string) (*MemoryConflict, error) {
	if a <= 0 || b <= 0 || a == b {
		return nil, fmt.Errorf("two distinct memory IDs are required")
	}
	return s.resolveConflict(req, a, b, relation)
}

func (s *Store) resolveConflict(req ResolveConflictRequest, pairA, pairB int64, relation string) (*MemoryConflict, error) {
	if strings.TrimSpace(req.Actor) == "" {
		return nil, fmt.Errorf("resolution actor is required")
	}
	var result MemoryConflict
	err := s.withTx(func(tx *sql.Tx) error {
		if pairA != 0 {
			a, err := s.getMemoryTx(tx, pairA)
			if err != nil {
				return err
			}
			b, err := s.getMemoryTx(tx, pairB)
			if err != nil {
				return err
			}
			if a.ProjectID != b.ProjectID {
				return ErrTrustProjectNotAllowed
			}
			if err := checkTrustProject(req.AllowedProjects, a.ProjectID); err != nil {
				return err
			}
			if req.Action == "invalidate" && req.WinningMemoryID == 0 {
				req.WinningMemoryID = a.ID
				if a.CreatedAt < b.CreatedAt {
					req.WinningMemoryID = b.ID
				}
			}
			if req.Action == "merge" && req.MergedTitle == "" {
				req.MergedTitle = TruncateSearchDisplay(a.Title+" + "+b.Title, 200)
			}
			if pairA > pairB {
				pairA, pairB = pairB, pairA
			}
			if _, err := tx.Exec(`INSERT INTO memory_conflicts (project_id, memory_a_id, memory_b_id, conflict_type)
				VALUES (?, ?, ?, 'explicit_contradiction') ON CONFLICT(memory_a_id, memory_b_id) DO NOTHING`, a.ProjectID, pairA, pairB); err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT id FROM memory_conflicts WHERE memory_a_id = ? AND memory_b_id = ?`, pairA, pairB).Scan(&req.ConflictID); err != nil {
				return err
			}
		}
		c, err := scanConflict(tx.QueryRow(conflictSelect+" WHERE id = ?", req.ConflictID))
		if err != nil {
			return err
		}
		if err := checkTrustProject(req.AllowedProjects, c.ProjectID); err != nil {
			return err
		}
		if c.Status != "open" {
			return fmt.Errorf("conflict %d is already resolved", c.ID)
		}
		a, err := s.getMemoryTx(tx, c.MemoryAID)
		if err != nil {
			return err
		}
		b, err := s.getMemoryTx(tx, c.MemoryBID)
		if err != nil {
			return err
		}
		if a.ProjectID != c.ProjectID || b.ProjectID != c.ProjectID || mutableMemory(a) != nil || mutableMemory(b) != nil {
			return fmt.Errorf("conflict %d has revoked or out-of-project endpoints", c.ID)
		}
		now := trustTimestamp()
		winner, err := s.applyConflictResolution(tx, req, a, b, now, relation)
		if err != nil {
			return err
		}
		c.Status, c.ResolutionAction, c.ResolvedBy, c.ResolvedAt, c.Reason = "resolved", req.Action, req.Actor, now, req.Reason
		c.WinningMemoryID = winner
		if _, err := tx.Exec(`UPDATE memory_conflicts SET status = ?, resolution_action = ?, resolved_by = ?,
			resolved_at = ?, winning_memory_id = ?, reason = ? WHERE id = ?`,
			c.Status, c.ResolutionAction, c.ResolvedBy, c.ResolvedAt, c.WinningMemoryID, c.Reason, c.ID); err != nil {
			return err
		}
		snapshot, _ := json.Marshal(c)
		if err := appendAuditLogTx(tx, AuditLogEntry{ObsID: fmt.Sprintf("conflict-%d", c.ID), Action: "resolve_conflict",
			ActorID: req.Actor, Reason: req.Reason, Snapshot: string(snapshot)}); err != nil {
			return err
		}
		result = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func retireMemoryConflicts(tx *sql.Tx, id, exceptID int64, actor, now, reason string) error {
	_, err := tx.Exec(`UPDATE memory_conflicts SET status = 'resolved', resolution_action = 'retired',
		resolved_by = ?, resolved_at = ?, reason = ?
		WHERE status = 'open' AND id <> ? AND (memory_a_id = ? OR memory_b_id = ?)`,
		actor, now, reason, exceptID, id, id)
	return err
}

func (s *Store) applyConflictResolution(tx *sql.Tx, req ResolveConflictRequest, a, b *MemoryItem, now, relation string) (*int64, error) {
	switch req.Action {
	case "supersede", "invalidate", "merge":
		var eligible int
		if err := tx.QueryRow(`SELECT count(*) FROM memory_items
			WHERE id IN (?, ?) AND status = 'active' AND `+notExpiredSQL("")+` AND `+unreplacedSQL("")+` AND `+validAtSQL("")+`
			AND `+derivedSourceEligibleSQL(""), a.ID, b.ID, now, now, now, now).Scan(&eligible); err != nil {
			return nil, err
		}
		if eligible != 2 {
			return nil, fmt.Errorf("conflict replacement requires two active, eligible memories")
		}
	}
	var winner int64
	var replaced []int64
	switch req.Action {
	case "supersede", "invalidate":
		winner = req.WinningMemoryID
		switch winner {
		case a.ID:
			replaced = []int64{b.ID}
		case b.ID:
			replaced = []int64{a.ID}
		default:
			return nil, fmt.Errorf("winner must be one of the conflicting memories")
		}
	case "merge":
		scope := a.Scope
		if scope != b.Scope {
			scope = MemoryScopeProject
		}
		var classification, session string
		for _, endpoint := range []*MemoryItem{a, b} {
			if endpoint.Classification != "observational" {
				continue
			}
			if classification != "" && session != endpoint.SessionID {
				return nil, fmt.Errorf("cannot merge observational memories from different sessions")
			}
			classification, session = "observational", endpoint.SessionID
		}
		var err error
		winner, err = s.addMemory(AddMemoryParams{ProjectID: a.ProjectID, Kind: a.Kind, Scope: scope, Domain: a.Domain,
			Title: firstNonEmpty(req.MergedTitle, a.Title), Body: req.MergedBody, Source: "consolidation",
			Classification: classification, SessionID: session,
			ActorID: req.Actor, TrustLevel: "agent", ConsolidatedFrom: int64sToCommaString([]int64{a.ID, b.ID})}, tx)
		if err != nil {
			return nil, err
		}
		replaced = []int64{a.ID, b.ID}
	case "coexist", "suppress", "keep_both":
	case "relate":
		if relation == "" {
			return nil, fmt.Errorf("relation_type is required for relate action")
		}
	default:
		return nil, fmt.Errorf("unsupported resolution action %q", req.Action)
	}
	if _, err := tx.Exec(`DELETE FROM memory_relations WHERE relation = 'contradicts' AND
		((from_obs_id = ? AND to_obs_id = ?) OR (from_obs_id = ? AND to_obs_id = ?))`, a.ID, b.ID, b.ID, a.ID); err != nil {
		return nil, err
	}
	if req.Action == "relate" {
		if _, err := tx.Exec(`INSERT INTO memory_relations (from_obs_id, to_obs_id, relation, valid_from)
			VALUES (?, ?, ?, ?) ON CONFLICT(from_obs_id, to_obs_id, relation) DO NOTHING`, a.ID, b.ID, relation, now); err != nil {
			return nil, err
		}
		for _, pair := range [][2]int64{{a.ID, b.ID}, {b.ID, a.ID}} {
			related, _ := json.Marshal(map[string]any{"relation_type": relation, "related_id": pair[1]})
			if _, err := tx.Exec(`UPDATE memory_items SET related_json = ?, updated_at = ? WHERE id = ?`, string(related), now, pair[0]); err != nil {
				return nil, err
			}
		}
	}
	if winner == 0 {
		return nil, nil
	}
	for _, id := range replaced {
		if _, err := tx.Exec(`UPDATE memory_items SET status = 'superseded', superseded_by = ?, superseded_at = ?,
			valid_to = ?, updated_at = ? WHERE id = ?`, winner, now, now, now, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO memory_relations (from_obs_id, to_obs_id, relation, valid_from)
			VALUES (?, ?, ?, ?) ON CONFLICT(from_obs_id, to_obs_id, relation) DO NOTHING`, winner, id, RelationSupersedes, now); err != nil {
			return nil, err
		}
		if err := retireMemoryConflicts(tx, id, req.ConflictID, req.Actor, now, "endpoint superseded"); err != nil {
			return nil, err
		}
	}
	return &winner, nil
}

// TrustRank orders the supported trust levels from untrusted to system.
func TrustRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "system":
		return 4
	case "user":
		return 3
	case "agent":
		return 2
	case "tool":
		return 1
	default:
		return 0
	}
}

func normalizeTrust(level string) string {
	level = strings.ToLower(strings.TrimSpace(level))
	if TrustRank(level) == 0 {
		return "untrusted"
	}
	return level
}

func trustRankSQL(column string) string {
	return "CASE lower(trim(" + column + ")) WHEN 'system' THEN 4 WHEN 'user' THEN 3 WHEN 'agent' THEN 2 WHEN 'tool' THEN 1 ELSE 0 END"
}

// EnforceWriteTrustPolicy caps trust for sources that cannot assert authority.
func EnforceWriteTrustPolicy(sourceType, requestedTrust string) string {
	var ceiling string
	switch strings.ToLower(strings.TrimSpace(sourceType)) {
	case "external", "import":
		return "untrusted"
	case "tool", "passive":
		ceiling = "tool"
	case "dream", "consolidation":
		ceiling = "agent"
	default:
		return requestedTrust
	}
	if requestedTrust == "" || TrustRank(requestedTrust) > TrustRank(ceiling) {
		return ceiling
	}
	return normalizeTrust(requestedTrust)
}

func inferSourceType(explicit, source, writtenBy string) string {
	explicit = strings.ToLower(strings.TrimSpace(explicit))
	source = strings.ToLower(strings.TrimSpace(source))
	writtenBy = strings.ToLower(strings.TrimSpace(writtenBy))
	for _, restricted := range []string{"external", "import", "tool", "dream", "consolidation"} {
		if explicit == restricted || source == restricted || writtenBy == restricted || (restricted == "tool" && source == "passive") {
			return restricted
		}
	}
	return firstNonEmpty(explicit, source, writtenBy, "agent")
}

func consolidatedParentIDs(value string) ([]int64, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var ids []int64
	for _, part := range strings.Split(value, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid consolidated parent ID %q", part)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (s *Store) derivationParents(tx *sql.Tx, project string, derived *int64, consolidated string) ([]MemoryItem, error) {
	ids, err := consolidatedParentIDs(consolidated)
	if err != nil {
		return nil, err
	}
	if derived != nil {
		ids = append(ids, *derived)
	}
	var parents []MemoryItem
	for _, id := range ids {
		parent, err := s.getMemoryTx(tx, id)
		if err != nil {
			return nil, err
		}
		if parent.ProjectID != project || parent.Status == MemoryStatusRevoked || parent.RevokedAt != "" {
			return nil, fmt.Errorf("parent memory %d is revoked or outside the project", id)
		}
		parents = append(parents, *parent)
	}
	return parents, nil
}

// LineageEdge records the parent revision used to derive a child.
type LineageEdge struct {
	ID             int64  `json:"id"`
	ChildID        int64  `json:"child_id"`
	ParentID       int64  `json:"parent_id"`
	RelationType   string `json:"relation_type"`
	ParentRevision string `json:"parent_revision"`
	CreatedAt      string `json:"created_at"`
}

// LineageGraph contains the ancestor and descendant edges of a memory.
type LineageGraph struct {
	MemoryID int64         `json:"memory_id"`
	Edges    []LineageEdge `json:"edges"`
}

// RecordLineage records a derivation without rewriting a previously recorded parent revision.
func (s *Store) RecordLineage(childID, parentID int64, relationType, parentRevision string) error {
	return s.withTx(func(tx *sql.Tx) error {
		return s.recordLineageTx(tx, childID, parentID, relationType, parentRevision)
	})
}

func (s *Store) recordLineageTx(tx *sql.Tx, childID, parentID int64, relationType, parentRevision string) error {
	relationType = strings.TrimSpace(relationType)
	if childID <= 0 || parentID <= 0 || childID == parentID || relationType == "" {
		return fmt.Errorf("invalid lineage edge")
	}
	result, err := s.execHook(tx, `
		INSERT INTO memory_lineage (child_id, parent_id, relation_type, parent_revision)
		SELECT c.id, p.id, ?, ? FROM memory_items c JOIN memory_items p
		  ON c.project_id = p.project_id
		WHERE c.id = ? AND p.id = ?
		ON CONFLICT(child_id, parent_id, relation_type) DO NOTHING`,
		relationType, parentRevision, childID, parentID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var id int64
	if err := tx.QueryRow(`SELECT id FROM memory_lineage WHERE child_id = ? AND parent_id = ? AND relation_type = ?`,
		childID, parentID, relationType).Scan(&id); err != nil {
		return fmt.Errorf("lineage endpoints must exist in the same project: %w", err)
	}
	return nil
}

// GetLineage returns the transitive ancestry and descendants of a memory.
func (s *Store) GetLineage(memoryID int64) (*LineageGraph, error) {
	return s.GetLineageScoped(memoryID, "", nil, false)
}

func (s *Store) GetLineageScoped(memoryID int64, project string, allowed []string, lowTrust bool) (*LineageGraph, error) {
	memory, err := s.PeekMemory(memoryID)
	if err != nil {
		return nil, err
	}
	if project != "" && memory.ProjectID != project {
		return nil, ErrTrustProjectNotAllowed
	}
	if err := checkTrustProject(allowed, memory.ProjectID); err != nil {
		return nil, err
	}
	if lowTrust && !VisibleTrustLevelsForLowTrust[memory.TrustLevel] {
		return nil, sql.ErrNoRows
	}
	rows, err := s.db.Query(`
		WITH RECURSIVE edges AS (
			SELECT l.* FROM memory_lineage l
			JOIN memory_items c ON c.id = l.child_id
			JOIN memory_items p ON p.id = l.parent_id
			WHERE c.project_id = ? AND p.project_id = ?
			AND (NOT ? OR (c.trust_level IN ('tool', 'untrusted') AND p.trust_level IN ('tool', 'untrusted')))
		), ancestors(id) AS (
			SELECT ? UNION SELECT l.parent_id FROM edges l JOIN ancestors a ON l.child_id = a.id
		), descendants(id) AS (
			SELECT ? UNION SELECT l.child_id FROM edges l JOIN descendants d ON l.parent_id = d.id
		)
		SELECT id, child_id, parent_id, relation_type, parent_revision, created_at FROM edges
		WHERE child_id IN (SELECT id FROM ancestors) OR parent_id IN (SELECT id FROM descendants)
		ORDER BY id`, memory.ProjectID, memory.ProjectID, lowTrust, memoryID, memoryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	graph := &LineageGraph{MemoryID: memoryID, Edges: []LineageEdge{}}
	for rows.Next() {
		var edge LineageEdge
		if err := rows.Scan(&edge.ID, &edge.ChildID, &edge.ParentID, &edge.RelationType, &edge.ParentRevision, &edge.CreatedAt); err != nil {
			return nil, err
		}
		graph.Edges = append(graph.Edges, edge)
	}
	return graph, rows.Err()
}

type AuditLogEntry struct {
	ID         int64  `json:"id"`
	Seq        int64  `json:"seq"`
	PrevHash   string `json:"prev_hash"`
	EntryHash  string `json:"entry_hash"`
	TS         string `json:"ts"`
	Action     string `json:"action"`
	ObsID      string `json:"obs_id"`
	ActorID    string `json:"actor_id"`
	SessionID  string `json:"session_id,omitempty"`
	TrustLevel string `json:"trust_level"`
	Reason     string `json:"reason"`
	Snapshot   string `json:"snapshot"`
}

type AuditLogFilter struct {
	ObsID, Action, ActorID, SessionID string
	AfterSeq                          int64
	Limit                             int
	Recent                            bool
}

type AuditVerificationResult struct {
	Valid          bool   `json:"valid"`
	CheckedEntries int    `json:"checked_entries"`
	LegacyEntries  int    `json:"legacy_entries"`
	LegacyHashes   int    `json:"legacy_hashes,omitempty"`
	InvalidSeq     int64  `json:"invalid_seq,omitempty"`
	Error          string `json:"error,omitempty"`
}

func legacyAuditHash(e AuditLogEntry) string {
	data := strings.Join([]string{strconv.FormatInt(e.Seq, 10), e.PrevHash, e.TS, e.Action,
		e.ObsID, e.ActorID, e.TrustLevel, e.Reason, e.Snapshot}, "|")
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}

const auditHashV2Prefix = "v2:"

func auditHash(e AuditLogEntry) string {
	data, _ := json.Marshal([]string{strconv.FormatInt(e.Seq, 10), e.PrevHash, e.TS, e.Action,
		e.ObsID, e.ActorID, e.SessionID, e.TrustLevel, e.Reason, e.Snapshot})
	hash := sha256.Sum256(data)
	return auditHashV2Prefix + hex.EncodeToString(hash[:])
}

func appendAuditLogTx(tx *sql.Tx, entry AuditLogEntry) error {
	if entry.TS == "" {
		entry.TS = Now()
	}
	err := tx.QueryRow(`
		INSERT INTO audit_log (seq, prev_hash, ts, action, obs_id, actor_id, session_id, trust_level, reason, snapshot)
		SELECT COALESCE(seq, 0) + 1, COALESCE(entry_hash, ''), ?, ?, ?, ?, ?, ?, ?, ?
		FROM (SELECT 1) LEFT JOIN audit_log ON audit_log.id = (
			SELECT id FROM audit_log WHERE seq > 0 ORDER BY seq DESC LIMIT 1
		)
		RETURNING id, seq, prev_hash`, entry.TS, entry.Action, entry.ObsID, nullableString(entry.ActorID),
		nullableString(entry.SessionID), nullableString(entry.TrustLevel), entry.Reason, entry.Snapshot,
	).Scan(&entry.ID, &entry.Seq, &entry.PrevHash)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE audit_log SET entry_hash = ? WHERE id = ?`, auditHash(entry), entry.ID)
	return err
}

const auditSelect = `SELECT id, seq, prev_hash, entry_hash, ts, action, obs_id,
	COALESCE(actor_id, ''), COALESCE(session_id, ''), COALESCE(trust_level, ''), reason, COALESCE(snapshot, '') FROM audit_log`

func scanAuditEntry(rows *sql.Rows) (AuditLogEntry, error) {
	var e AuditLogEntry
	err := rows.Scan(&e.ID, &e.Seq, &e.PrevHash, &e.EntryHash, &e.TS, &e.Action, &e.ObsID,
		&e.ActorID, &e.SessionID, &e.TrustLevel, &e.Reason, &e.Snapshot)
	return e, err
}

// GetAuditLog returns matching entries, oldest first unless Recent is set.
func (s *Store) GetAuditLog(filter AuditLogFilter) ([]AuditLogEntry, error) {
	query := auditSelect + " WHERE 1=1"
	var args []any
	for _, f := range []struct{ column, value string }{
		{"obs_id", filter.ObsID}, {"action", filter.Action}, {"actor_id", filter.ActorID}, {"session_id", filter.SessionID},
	} {
		if f.value != "" {
			query += " AND " + f.column + " = ?"
			args = append(args, f.value)
		}
	}
	if filter.AfterSeq > 0 {
		query += " AND seq > ?"
		args = append(args, filter.AfterSeq)
	}
	query += " ORDER BY id"
	if filter.Recent {
		query += " DESC"
	}
	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []AuditLogEntry{}
	for rows.Next() {
		entry, err := scanAuditEntry(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// VerifyAuditLog checks the chained suffix; pre-v35 entries cannot be verified.
func (s *Store) VerifyAuditLog() (*AuditVerificationResult, error) {
	rows, err := s.db.Query(auditSelect + " ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := &AuditVerificationResult{Valid: true}
	prevHash := ""
	seenV2 := false
	for rows.Next() {
		e, err := scanAuditEntry(rows)
		if err != nil {
			return nil, err
		}
		if result.CheckedEntries == 0 && e.Seq == 0 && e.PrevHash == "" && e.EntryHash == "" {
			result.LegacyEntries++
			continue
		}
		v2 := strings.HasPrefix(e.EntryHash, auditHashV2Prefix)
		expected := ""
		if v2 {
			expected = auditHash(e)
		} else if !seenV2 {
			expected = legacyAuditHash(e)
		}
		if e.Seq != int64(result.CheckedEntries)+1 || e.PrevHash != prevHash || expected == "" || e.EntryHash != expected {
			result.Valid = false
			result.InvalidSeq = e.Seq
			result.Error = fmt.Sprintf("invalid chain at audit row %d", e.ID)
			return result, nil
		}
		seenV2 = seenV2 || v2
		if !v2 {
			result.LegacyHashes++
		}
		result.CheckedEntries++
		prevHash = e.EntryHash
	}
	return result, rows.Err()
}
