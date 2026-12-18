package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/ashwnn/ohara/internal/redact"
)

func (s *Store) migrateMemFTSDreamKeys() error {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_xinfo('memory_items_fts') WHERE name = 'dream_keys'`).Scan(&count); err != nil {
		return fmt.Errorf("check dream fts column: %w", err)
	}
	if count > 0 {
		return nil
	}
	tx, err := s.beginTxHook()
	if err != nil {
		return fmt.Errorf("rebuild dream fts: begin: %w", err)
	}
	defer tx.Rollback()
	if _, err := s.execHook(tx, `
		DROP TRIGGER IF EXISTS mem_fts_insert;
		DROP TRIGGER IF EXISTS mem_fts_delete;
		DROP TRIGGER IF EXISTS mem_fts_update;
		DROP TABLE IF EXISTS memory_items_fts;
		CREATE VIRTUAL TABLE memory_items_fts USING fts5(
			title, body, tags, trigger_condition, dream_keys,
			content='memory_items', content_rowid='id', tokenize='porter unicode61'
		);
		INSERT INTO memory_items_fts(rowid, title, body, tags, trigger_condition, dream_keys)
			SELECT id, title, body, tags, trigger_condition, dream_keys FROM memory_items;
		CREATE TRIGGER mem_fts_insert AFTER INSERT ON memory_items BEGIN
			INSERT INTO memory_items_fts(rowid, title, body, tags, trigger_condition, dream_keys)
			VALUES (new.id, new.title, new.body, new.tags, new.trigger_condition, new.dream_keys);
		END;
		CREATE TRIGGER mem_fts_delete AFTER DELETE ON memory_items BEGIN
			INSERT INTO memory_items_fts(memory_items_fts, rowid, title, body, tags, trigger_condition, dream_keys)
			VALUES ('delete', old.id, old.title, old.body, old.tags, old.trigger_condition, old.dream_keys);
		END;
		CREATE TRIGGER mem_fts_update AFTER UPDATE ON memory_items BEGIN
			INSERT INTO memory_items_fts(memory_items_fts, rowid, title, body, tags, trigger_condition, dream_keys)
			VALUES ('delete', old.id, old.title, old.body, old.tags, old.trigger_condition, old.dream_keys);
			INSERT INTO memory_items_fts(rowid, title, body, tags, trigger_condition, dream_keys)
			VALUES (new.id, new.title, new.body, new.tags, new.trigger_condition, new.dream_keys);
		END;
	`); err != nil {
		return fmt.Errorf("rebuild dream fts: %w", err)
	}
	if err := s.commitHook(tx); err != nil {
		return fmt.Errorf("rebuild dream fts: commit: %w", err)
	}
	return nil
}

// SetDreamKeys stores search-only cues without changing the source timestamp.
func (s *Store) SetDreamKeys(id int64, keys string, version int) error {
	res, err := s.execHook(s.db, `UPDATE memory_items SET dream_keys = ?, dream_version = ? WHERE id = ?`,
		stripPrivateTags(redact.Redact(keys)), version, id)
	if err != nil {
		return fmt.Errorf("set dream keys: %w", err)
	}
	count, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set dream keys: %w", err)
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ListDreamSourceIDs returns active memory IDs visible to dreaming before
// operation-specific eligibility and progress filters are applied.
func (s *Store) ListDreamSourceIDs(project string) ([]int64, error) {
	query := `SELECT m.id FROM memory_items m
		WHERE m.status = 'active' AND m.revoked_at = '' AND ` + notExpiredSQL("m") + ` AND ` + unreplacedSQL("m") + ` AND ` + validAtSQL("m") + ` AND ` + derivedSourceEligibleSQL("m")
	args := []any{"now", "now", "now", "now"}
	if project != "" {
		project, _ = NormalizeProject(project)
		query += ` AND m.project_id = ?`
		args = append(args, project)
	}
	query += ` ORDER BY m.id ASC`
	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list dream sources: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan dream source: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read dream sources: %w", err)
	}
	return ids, nil
}

// ListDreamMemories returns active memories whose op or source has changed.
func (s *Store) ListDreamMemories(op, project string, version, limit int) ([]MemoryItem, error) {
	if op != "cues" && op != "facts" && op != "supersede" && op != "supersede_apply" {
		return nil, fmt.Errorf("invalid dream operation %q", op)
	}
	query := `SELECT m.id, m.created_at, m.updated_at, m.project_id, m.actor_id, m.kind, m.scope,
		m.title, m.body, m.tags, m.source, m.status, m.superseded_by, m.expires_at,
		m.domain, m.evidence_json, m.applies_to_json, m.related_json, m.classification,
		m.access_count, m.last_accessed, m.valid_from, m.valid_to, m.superseded_at, m.session_id, m.trust_level,
		m.ingested_at, m.written_by, m.trigger_condition, m.utility_weight, m.consolidated_from,
		m.dream_keys, m.derived_from,
		m.source_type, m.origin_revision, m.verified_at, m.verified_by, m.revoked_at, m.revoked_by, m.revocation_reason, 0 AS relevance_score
		FROM memory_items m LEFT JOIN dream_progress p ON p.memory_id = m.id AND p.op = ?
		WHERE m.status = 'active' AND m.revoked_at = '' AND ` + notExpiredSQL("m") + ` AND ` + unreplacedSQL("m") + ` AND ` + validAtSQL("m") + ` AND ` + derivedSourceEligibleSQL("m") + `
		AND (p.memory_id IS NULL OR p.prompt_version < ? OR p.source_updated_at <> m.updated_at`
	args := []any{op, "now", "now", "now", "now", version}
	if op == "cues" {
		query += ` OR m.dream_version < ?`
		args = append(args, version)
	}
	query += `)`
	if project != "" {
		project, _ = NormalizeProject(project)
		query += ` AND m.project_id = ?`
		args = append(args, project)
	}
	if strings.HasPrefix(op, "supersede") {
		query += ` AND m.kind IN ('decision', 'config', 'pattern')`
	}
	query += ` ORDER BY m.id ASC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list dream memories: %w", err)
	}
	defer rows.Close()
	var items []MemoryItem
	for rows.Next() {
		item, err := s.scanMemoryRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan dream memory: %w", err)
		}
		items = append(items, *item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read dream memories: %w", err)
	}
	return items, nil
}

// MarkDreamed records the source snapshot processed by one prompt version.
func (s *Store) MarkDreamed(id int64, op string, version int, sourceUpdatedAt string) error {
	if _, err := dreamJobType(op); err != nil {
		return err
	}
	err := s.withTx(func(tx *sql.Tx) error {
		if op == "cues" {
			if _, err := s.execHook(tx, `UPDATE memory_items SET dream_version = ? WHERE id = ?`, version, id); err != nil {
				return err
			}
		}
		_, err := s.execHook(tx, `INSERT INTO dream_progress(memory_id, op, prompt_version, source_updated_at)
			VALUES (?, ?, ?, ?) ON CONFLICT(memory_id, op) DO UPDATE SET
			prompt_version = excluded.prompt_version, source_updated_at = excluded.source_updated_at`,
			id, op, version, sourceUpdatedAt)
		return err
	})
	if err != nil {
		return fmt.Errorf("mark dream progress: %w", err)
	}
	return nil
}

func dreamJobType(op string) (string, error) {
	switch op {
	case "cues", "facts", "supersede", "supersede_apply":
		return "dream_" + op, nil
	default:
		return "", fmt.Errorf("invalid dream operation %q", op)
	}
}

// EnqueueDreamJob places work on the durable queue, separate from the default worker.
func (s *Store) EnqueueDreamJob(id int64, op string) error {
	jobType, err := dreamJobType(op)
	if err != nil {
		return err
	}
	_, err = s.execHook(s.db, `INSERT INTO memory_jobs(memory_id, job_type, status)
		VALUES (?, ?, 'pending')
		ON CONFLICT(memory_id, job_type) DO UPDATE SET
		status = CASE WHEN memory_jobs.status = 'running'
			AND julianday(memory_jobs.updated_at) > julianday('now', '-1 hour')
			THEN 'running' ELSE 'pending' END,
		last_error = CASE WHEN memory_jobs.status = 'running'
			AND julianday(memory_jobs.updated_at) > julianday('now', '-1 hour')
			THEN memory_jobs.last_error ELSE NULL END,
		updated_at = CASE WHEN memory_jobs.status = 'running'
			AND julianday(memory_jobs.updated_at) > julianday('now', '-1 hour')
			THEN memory_jobs.updated_at ELSE strftime('%Y-%m-%dT%H:%M:%f','now') END`,
		id, jobType)
	if err != nil {
		return fmt.Errorf("enqueue dream job: %w", err)
	}
	return nil
}

// ClaimDreamJob exclusively claims a queued dream operation.
func (s *Store) ClaimDreamJob(id int64, op string) (bool, error) {
	jobType, err := dreamJobType(op)
	if err != nil {
		return false, err
	}
	result, err := s.execHook(s.db, `UPDATE memory_jobs SET status = 'running', attempts = attempts + 1,
		updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')
		WHERE memory_id = ? AND job_type = ? AND status IN ('pending', 'retry')`, id, jobType)
	if err != nil {
		return false, fmt.Errorf("claim dream job: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim dream job: %w", err)
	}
	return n > 0, nil
}

// FinishDreamJob persists success progress or leaves failed work retryable.
func (s *Store) FinishDreamJob(id int64, op string, version int, sourceUpdatedAt string, runErr error) error {
	jobType, err := dreamJobType(op)
	if err != nil {
		return err
	}
	err = s.withTx(func(tx *sql.Tx) error {
		status := "done"
		var lastError any
		if runErr != nil {
			status = "retry"
			lastError = stripPrivateTags(redact.Redact(runErr.Error()))
		} else {
			if op == "cues" {
				if _, err := s.execHook(tx, `UPDATE memory_items SET dream_version = ? WHERE id = ?`, version, id); err != nil {
					return err
				}
			}
			if _, err := s.execHook(tx, `INSERT INTO dream_progress(memory_id, op, prompt_version, source_updated_at)
				VALUES (?, ?, ?, ?) ON CONFLICT(memory_id, op) DO UPDATE SET
				prompt_version = excluded.prompt_version, source_updated_at = excluded.source_updated_at`,
				id, op, version, sourceUpdatedAt); err != nil {
				return err
			}
		}
		result, err := s.execHook(tx, `UPDATE memory_jobs SET status = ?, last_error = ?,
			updated_at = strftime('%Y-%m-%dT%H:%M:%f','now')
			WHERE memory_id = ? AND job_type = ? AND status = 'running'`, status, lastError, id, jobType)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("finish dream job: %w", err)
	}
	return nil
}

// AddDreamFact creates an idempotent, source-scoped derived discovery.
func (s *Store) AddDreamFact(source MemoryItem, text, keys string) (int64, bool, error) {
	text = strings.TrimSpace(text)
	normalized := strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
	key := hashNormalized(fmt.Sprintf("dream fact %d %s", source.ID, normalized))
	find := func() (int64, error) {
		var id int64
		err := s.db.QueryRow(`SELECT id FROM memory_items WHERE derived_from = ? AND idempotency_key = ?`, source.ID, key).Scan(&id)
		return id, err
	}
	if id, err := find(); err == nil {
		return id, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("find dream fact: %w", err)
	}
	id, err := s.AddMemory(AddMemoryParams{
		ProjectID: source.ProjectID, SessionID: source.SessionID, Scope: source.Scope,
		Domain: source.Domain, TrustLevel: source.TrustLevel, Kind: MemoryKindDiscovery,
		Classification: source.Classification, Title: text, Body: text, Source: "dream", WrittenBy: "dream",
		IdempotencyKey: key,
		dreamKeys:      keys, derivedFrom: &source.ID, dreamExpiresAt: source.ExpiresAt, parentRevision: source.UpdatedAt,
	})
	if err != nil {
		if existing, findErr := find(); findErr == nil {
			return existing, false, nil
		}
		return 0, false, fmt.Errorf("add dream fact: %w", err)
	}
	return id, true, nil
}

// DreamRun is the durable summary of one explicit dream invocation.
type DreamRun struct {
	StartedAt, FinishedAt                             time.Time
	Model, PromptVersion, Ops                         string
	Processed, PromptTokens, CompletionTokens, Errors int
}

// RecordDreamRun persists a completed dream summary.
func (s *Store) RecordDreamRun(run DreamRun) error {
	_, err := s.execHook(s.db, `INSERT INTO dream_runs
		(started_at, finished_at, model, prompt_version, ops, processed, prompt_tokens, completion_tokens, errors)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.StartedAt.UTC().Format(time.RFC3339Nano), run.FinishedAt.UTC().Format(time.RFC3339Nano),
		run.Model, run.PromptVersion, run.Ops, run.Processed, run.PromptTokens, run.CompletionTokens, run.Errors)
	if err != nil {
		return fmt.Errorf("record dream run: %w", err)
	}
	return nil
}
