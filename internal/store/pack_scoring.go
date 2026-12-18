package store

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ashwnn/ohara/internal/token"
)

const (
	packGlobalCandidateLimit  = 80
	packProjectCandidateLimit = 140
	packSessionCandidateLimit = 60
)

type scoredPackCandidate struct {
	Item          MemoryItem
	Score         float64
	TokenEstimate int
	Components    map[string]float64
	Outcomes      struct{ Success, Failure, Unknown int }
}

func (c scoredPackCandidate) Explain(included bool, reason string) PackExplainEntry {
	return PackExplainEntry{
		MemoryID:        c.Item.ID,
		Title:           c.Item.Title,
		Kind:            c.Item.Kind,
		Scope:           c.Item.Scope,
		Classification:  c.Item.Classification,
		Score:           c.Score,
		ScoreComponents: c.Components,
		TokenEstimate:   c.TokenEstimate,
		Included:        included,
		Reason:          reason,
	}
}

func (s *Store) collectPackCandidates(p *PackParams) ([]MemoryItem, error) {
	merged := map[int64]MemoryItem{}
	hasTask := strings.TrimSpace(p.Task) != ""
	if !hasTask || p.Explain {
		if err := s.collectGeneralPackCandidates(p, merged); err != nil {
			return nil, err
		}
	}

	if hasTask {
		if err := s.collectTaskPackCandidates(p, merged); err != nil {
			return nil, err
		}
	}
	out := make([]MemoryItem, 0, len(merged))
	for _, item := range merged {
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	return out, nil
}

func (s *Store) collectGeneralPackCandidates(p *PackParams, merged map[int64]MemoryItem) error {
	scopes := []struct {
		scope string
		limit int
	}{}
	if !p.ExcludeGlobal {
		scopes = append(scopes, struct {
			scope string
			limit int
		}{MemoryScopeGlobal, packGlobalCandidateLimit})
	}
	if p.ProjectID != "" {
		scopes = append(scopes, struct {
			scope string
			limit int
		}{MemoryScopeProject, packProjectCandidateLimit})
	}
	for _, scope := range scopes {
		passes := []struct {
			filter string
			args   []any
			limit  int
		}{
			{"", nil, scope.limit},
			{" AND (classification = 'foundational' OR kind IN ('identity','decision','procedure'))", nil, 200},
		}
		if len(p.Files) > 0 {
			parts := make([]string, 0, len(p.Files))
			args := make([]any, 0, len(p.Files))
			for _, hint := range p.Files {
				if hint != "" {
					parts = append(parts, "applies_to_json LIKE ?")
					args = append(args, "%"+hint+"%")
				}
			}
			if len(parts) > 0 {
				passes = append(passes, struct {
					filter string
					args   []any
					limit  int
				}{" AND (" + strings.Join(parts, " OR ") + ")", args, 60})
			}
		}
		for _, pass := range passes {
			items, err := s.queryPackCandidates(*p, scope.scope, "", pass.filter, pass.args, pass.limit)
			if err != nil {
				return err
			}
			for _, item := range filterPackItems(items, "", p.Asof) {
				merged[item.ID] = item
			}
		}
	}

	if p.SessionID != "" {
		sessionItems, err := s.queryPackCandidates(*p, "", p.SessionID, "", nil, packSessionCandidateLimit)
		if err != nil {
			return err
		}
		for _, item := range filterPackItems(sessionItems, p.Domain, p.Asof) {
			merged[item.ID] = item
		}
	}

	return nil
}

func (s *Store) collectTaskPackCandidates(p *PackParams, merged map[int64]MemoryItem) error {
	var matches []MemoryItem
	options := SearchOptions{excludeGlobal: p.ExcludeGlobal}
	if !p.IncludeUntrusted {
		options.MinTrustLevel = "tool"
	}
	if p.ProjectID != "" {
		items, err := s.searchMemories(p.Task, p.ProjectID, "", "", p.Domain, MemoryStatusActive, 40, "", firstNonEmpty(p.Asof, "now"), false, options)
		if err != nil {
			return fmt.Errorf("search project task: %w", err)
		}
		projectID, _ := NormalizeProject(p.ProjectID)
		for _, item := range items {
			if item.ProjectID == projectID && taskCandidateEligible(item, *p) {
				matches = append(matches, item)
			}
		}
	}
	if !p.ExcludeGlobal {
		items, err := s.searchMemories(p.Task, "", MemoryScopeGlobal, "", p.Domain, MemoryStatusActive, 40, "", firstNonEmpty(p.Asof, "now"), false, options)
		if err != nil {
			return fmt.Errorf("search global task: %w", err)
		}
		for _, item := range items {
			if item.Scope == MemoryScopeGlobal && taskCandidateEligible(item, *p) {
				matches = append(matches, item)
			}
		}
	}
	activeIDs, err := s.activeTaskCandidateIDs(matches, firstNonEmpty(p.Asof, "now"))
	if err != nil {
		return fmt.Errorf("filter task candidates: %w", err)
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].RelevanceScore == matches[j].RelevanceScore {
			return matches[i].ID < matches[j].ID
		}
		return matches[i].RelevanceScore > matches[j].RelevanceScore
	})
	p.taskRanks = make(map[int64]int, len(matches))
	for _, item := range matches {
		if !activeIDs[item.ID] {
			continue
		}
		if _, ok := p.taskRanks[item.ID]; ok {
			continue
		}
		p.taskRanks[item.ID] = len(p.taskRanks)
		merged[item.ID] = item
	}
	return nil
}

func restrictTaskRanks(items []MemoryItem, p PackParams) {
	raw, _ := parseTemporalFilters(p.Task)
	terms := queryTerms(raw)
	minimum := min(2, len(terms))
	best := max(1, minimum)
	hits := make(map[int64]int, len(p.taskRanks))
	for _, item := range items {
		if _, ok := p.taskRanks[item.ID]; !ok {
			continue
		}
		hits[item.ID] = matchingTerms(item, terms)
		best = max(best, hits[item.ID])
	}
	cutoff := taskEvidenceThreshold(minimum, best)
	for id := range p.taskRanks {
		if hits[id] < cutoff {
			delete(p.taskRanks, id)
		}
	}
}

func taskEvidenceThreshold(minimum, best int) int {
	return max(minimum, (best+1)/2)
}

func taskCandidateEligible(item MemoryItem, p PackParams) bool {
	if item.Status != MemoryStatusActive || (item.SupersededBy != nil && *item.SupersededBy != 0) || (p.Domain != "" && item.Domain != p.Domain) {
		return false
	}
	if p.Asof != "" && !memoryActiveAsOf(item, p.Asof) {
		return false
	}
	if len(p.Kinds) > 0 {
		for _, kind := range p.Kinds {
			if item.Kind == kind {
				return true
			}
		}
		return false
	}
	return true
}

func (s *Store) activeTaskCandidateIDs(items []MemoryItem, asof string) (map[int64]bool, error) {
	active := make(map[int64]bool, len(items))
	if len(items) == 0 {
		return active, nil
	}
	args := make([]any, 0, len(items)+2)
	args = append(args, asof, asof)
	for _, item := range items {
		args = append(args, item.ID)
	}
	query := `SELECT id FROM memory_items WHERE status = 'active' AND revoked_at = '' AND (superseded_by IS NULL OR superseded_by = 0) AND ` +
		notExpiredSQL("") + " AND " + derivedSourceEligibleSQL("") + ` AND id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(items)), ",") + `)`
	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		active[id] = true
	}
	return active, rows.Err()
}

func (s *Store) queryPackCandidates(p PackParams, scope, sessionID, extra string, extraArgs []any, limit int) ([]MemoryItem, error) {
	query := `SELECT id, created_at, updated_at, project_id, actor_id, kind, scope,
		       title, body, tags, source, status, superseded_by, expires_at,
		       domain, evidence_json, applies_to_json, related_json, classification,
		       access_count, last_accessed, valid_from, valid_to, superseded_at, session_id, trust_level,
		       ingested_at, written_by, trigger_condition, utility_weight, consolidated_from, dream_keys, derived_from,
		       source_type, origin_revision, verified_at, verified_by, revoked_at, revoked_by, revocation_reason,
		       0 AS relevance_score
		FROM memory_items
		WHERE status = ?
		  AND ` + notExpiredSQL("") + " AND " + unreplacedSQL("") + " AND " + validAtSQL("") + " AND " + derivedSourceEligibleSQL("")
	asof := firstNonEmpty(p.Asof, "now")
	args := []any{MemoryStatusActive, asof, asof, asof, asof}
	if !p.IncludeUntrusted {
		query += " AND " + trustRankSQL("trust_level") + " > 0"
	}
	if p.ExcludeGlobal {
		query += " AND scope <> 'global'"
	}
	if scope != "" {
		query += ` AND scope = ?`
		args = append(args, scope)
	}
	if sessionID != "" {
		query += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	if p.ExcludeGlobal || (p.ProjectID != "" && (scope == MemoryScopeProject || sessionID != "")) {
		projectID, _ := NormalizeProject(p.ProjectID)
		query += ` AND project_id = ?`
		args = append(args, projectID)
	}
	if p.Domain != "" {
		query += ` AND domain = ?`
		args = append(args, p.Domain)
	}
	if len(p.Kinds) > 0 {
		query += ` AND kind IN (` + strings.TrimSuffix(strings.Repeat("?,", len(p.Kinds)), ",") + `)`
		for _, kind := range p.Kinds {
			args = append(args, kind)
		}
	}
	query += extra
	args = append(args, extraArgs...)
	query += ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.queryItHook(s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]MemoryItem, 0, limit)
	for rows.Next() {
		item, err := s.scanMemoryRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

func (s *Store) scorePackCandidates(items []MemoryItem, p PackParams) ([]scoredPackCandidate, error) {
	ids := make([]int64, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	structuralWeight, relationWeight, err := s.packStructuralSignals(ids)
	if err != nil {
		return nil, err
	}
	outcomes, err := s.GetMemoryOutcomesCountBatch(ids)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	scored := make([]scoredPackCandidate, 0, len(items))
	for _, item := range items {
		score, components := scorePackItem(item, p, structuralWeight[item.ID], relationWeight[item.ID], now)
		counts := outcomes[item.ID]
		outcomeWeight := clamp(0.03*float64(counts.Success)-0.05*float64(counts.Failure), -0.15, 0.12)
		components["outcome_weight"] = outcomeWeight
		score += outcomeWeight
		components["final_score"] = score
		scored = append(scored, scoredPackCandidate{
			Item:          item,
			Score:         score,
			TokenEstimate: token.Count(formatMemorySection(item)),
			Components:    components,
			Outcomes:      counts,
		})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].Score == scored[j].Score {
			if scored[i].Item.UpdatedAt == scored[j].Item.UpdatedAt {
				return scored[i].Item.ID < scored[j].Item.ID
			}
			return scored[i].Item.UpdatedAt > scored[j].Item.UpdatedAt
		}
		return scored[i].Score > scored[j].Score
	})
	return scored, nil
}

func scorePackItem(item MemoryItem, p PackParams, entityWeight, relationWeight float64, now time.Time) (float64, map[string]float64) {
	components := map[string]float64{
		"base_retrieval_score":   0,
		"rrf_score":              0,
		"project_relevance":      0,
		"session_relevance":      0,
		"domain_relevance":       0,
		"kind_priority":          0,
		"classification_weight":  0,
		"recency_boost":          0,
		"utility_weight":         0,
		"structural_weight":      0,
		"relation_weight":        0,
		"temporal_overlap_boost": 0,
		"usage_weight":           0,
		"stale_penalty":          0,
		"superseded_penalty":     0,
		"expiry_penalty":         0,
		"low_trust_penalty":      0,
		"file_relevance":         0,
		"task_relevance":         0,
		"outcome_weight":         0,
		"final_score":            0,
	}

	if p.ProjectID != "" {
		if item.ProjectID == p.ProjectID {
			components["project_relevance"] = 0.26
		} else if item.Scope == MemoryScopeGlobal {
			components["project_relevance"] = 0.14
		} else {
			components["project_relevance"] = -0.10
		}
	}

	if p.SessionID != "" && item.SessionID == p.SessionID {
		components["session_relevance"] = 0.36
	}
	if p.Domain != "" {
		if item.Domain == p.Domain {
			components["domain_relevance"] = 0.16
		} else if item.Domain != "" {
			components["domain_relevance"] = -0.06
		}
	}
	for _, hint := range p.Files {
		if hint != "" && strings.Contains(item.AppliesToJSON, hint) {
			components["file_relevance"] = 0.18
			break
		}
	}
	if strings.TrimSpace(p.Task) != "" {
		if rank, ok := p.taskRanks[item.ID]; ok {
			components["task_relevance"] = 0.30 * 10 / (10 + float64(rank))
		} else if item.Classification != "foundational" {
			components["task_relevance"] = -0.06
		}
	}

	components["kind_priority"] = packKindPriority(item.Kind)
	classificationWeight := packClassificationWeight(item.Classification)
	if p.SessionID != "" && item.SessionID == p.SessionID && item.Classification == "observational" {
		classificationWeight = 0
	}
	components["classification_weight"] = classificationWeight
	components["utility_weight"] = clamp(item.UtilityWeight*0.04, -0.06, 0.16)
	components["structural_weight"] = clamp(entityWeight, 0, 0.16)
	components["relation_weight"] = clamp(relationWeight, -0.06, 0.14)
	components["temporal_overlap_boost"] = temporalOverlapBoost(item, p.Asof)
	components["usage_weight"] = packUsageWeight(item, now)
	components["recency_boost"] = packRecencyBoost(item.UpdatedAt, now)
	components["stale_penalty"] = packStalePenalty(item.UpdatedAt, now)
	components["expiry_penalty"] = packExpiryPenalty(item, now)
	components["superseded_penalty"] = packSupersededPenalty(item)
	components["low_trust_penalty"] = packTrustPenalty(item.TrustLevel)
	components["base_retrieval_score"] = components["project_relevance"] + components["session_relevance"] + components["domain_relevance"]

	score := 0.0
	for key, value := range components {
		if key == "final_score" {
			continue
		}
		score += value
	}
	components["final_score"] = score
	return score, components
}

func packKindPriority(kind string) float64 {
	switch kind {
	case MemoryKindIdentity:
		return 0.26
	case MemoryKindDecision:
		return 0.24
	case MemoryKindProcedure:
		return 0.22
	case MemoryKindPattern:
		return 0.19
	case MemoryKindBugfix:
		return 0.17
	case MemoryKindConfig:
		return 0.15
	case MemoryKindUserPreference:
		return 0.14
	case MemoryKindGlossary:
		return 0.13
	case MemoryKindPostmortem:
		return 0.12
	case MemoryKindDiscovery:
		return 0.02
	default:
		return 0.05
	}
}

func packClassificationWeight(classification string) float64 {
	switch classification {
	case "foundational":
		return 0.16
	case "tactical":
		return 0.08
	case "observational":
		return -0.12
	default:
		return 0
	}
}

func packUsageWeight(item MemoryItem, now time.Time) float64 {
	weight := math.Log1p(float64(item.AccessCount)) * 0.015
	if item.LastAccessed != nil {
		if ts, ok := parseDBTime(*item.LastAccessed); ok {
			age := now.Sub(ts)
			if age <= 14*24*time.Hour {
				weight += 0.03
			} else if age > 120*24*time.Hour {
				weight -= 0.01
			}
		}
	}
	return clamp(weight, -0.04, 0.10)
}

func packRecencyBoost(updatedAt string, now time.Time) float64 {
	ts, ok := parseDBTime(updatedAt)
	if !ok {
		return 0
	}
	age := now.Sub(ts)
	switch {
	case age <= 7*24*time.Hour:
		return 0.08
	case age <= 30*24*time.Hour:
		return 0.05
	case age <= 90*24*time.Hour:
		return 0.02
	default:
		return 0
	}
}

func packStalePenalty(updatedAt string, now time.Time) float64 {
	ts, ok := parseDBTime(updatedAt)
	if !ok {
		return 0
	}
	age := now.Sub(ts)
	switch {
	case age > 365*24*time.Hour:
		return -0.08
	case age > 180*24*time.Hour:
		return -0.04
	default:
		return 0
	}
}

func packExpiryPenalty(item MemoryItem, now time.Time) float64 {
	if item.ExpiresAt != nil && *item.ExpiresAt != "" {
		if expires, ok := parseDBTime(*item.ExpiresAt); ok && !expires.After(now) {
			return -0.40
		}
	}
	return 0
}

func packSupersededPenalty(item MemoryItem) float64 {
	if item.Status == MemoryStatusSuperseded || item.Status == MemoryStatusArchived {
		return -0.30
	}
	if item.SupersededBy != nil && *item.SupersededBy != 0 {
		return -0.24
	}
	return 0
}

func packTrustPenalty(trustLevel string) float64 {
	if strings.EqualFold(strings.TrimSpace(trustLevel), "untrusted") {
		return -0.05
	}
	return 0
}

// temporalOverlapBoost computes an Allen-interval temporal overlap bonus for pack scoring (T2.4).
// When the query has a timeframe (asof), memories whose validity window overlaps the query point
// receive a boost. Non-temporal queries (asof empty) receive zero boost.
//
// The boost follows the Allen-interval "contains" relation: if the query point falls within
// the memory's [valid_from, valid_to) window, the memory gets a positive contribution.
// Memories with no temporal binding (no valid_from/valid_to) are neutral (zero bonus).
func temporalOverlapBoost(item MemoryItem, asof string) float64 {
	if asof == "" {
		return 0
	}
	asofTime, ok := parseDBTime(asof)
	if !ok {
		return 0
	}

	hasFrom := item.ValidFrom != nil && strings.TrimSpace(*item.ValidFrom) != ""
	hasTo := item.ValidTo != nil && strings.TrimSpace(*item.ValidTo) != ""

	if !hasFrom && !hasTo {
		return 0 // no temporal binding — neutral
	}

	fromOk := true
	toOk := true

	if hasFrom {
		fromTime, ok := parseDBTime(*item.ValidFrom)
		if !ok {
			return 0
		}
		fromOk = !fromTime.After(asofTime) // valid_from <= asof
	}

	if hasTo {
		toTime, ok := parseDBTime(*item.ValidTo)
		if !ok {
			return 0
		}
		toOk = toTime.After(asofTime) // asof < valid_to (exclusive)
	}

	if fromOk && toOk {
		// Allen overlap confirmed: query point is within the memory's validity window.
		return 0.07
	}
	// Temporal mismatch penalty: memory's validity window does not contain the query point.
	// This is a mild penalty (not exclusion) — the memory may still be relevant by other signals.
	return -0.03
}

func parseDBTime(ts string) (time.Time, bool) {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if parsed, err := time.Parse(layout, ts); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func (s *Store) packStructuralSignals(ids []int64) (map[int64]float64, map[int64]float64, error) {
	entity := map[int64]float64{}
	relation := map[int64]float64{}
	if len(ids) == 0 {
		return entity, relation, nil
	}
	idSet := make(map[int64]bool, len(ids))
	ph := make([]string, 0, len(ids))
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		idSet[id] = true
		ph = append(ph, "?")
		args = append(args, id)
	}

	entityQuery := `
		SELECT oe1.obs_id, COUNT(DISTINCT oe2.obs_id) AS co_count
		FROM obs_entities oe1
		JOIN obs_entities oe2 ON oe1.entity_id = oe2.entity_id AND oe1.obs_id <> oe2.obs_id
		JOIN memory_items m2 ON m2.id = oe2.obs_id
		WHERE oe1.obs_id IN (` + strings.Join(ph, ",") + `)
		  AND m2.status = ?
		  AND ` + notExpiredSQL("m2") + ` AND ` + derivedSourceEligibleSQL("m2") + `
		GROUP BY oe1.obs_id`
	entityArgs := append(append([]any{}, args...), MemoryStatusActive, "now", "now")
	rows, err := s.queryItHook(s.db, entityQuery, entityArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("pack structural entities: %w", err)
	}
	for rows.Next() {
		var obsID int64
		var coCount int
		if err := rows.Scan(&obsID, &coCount); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("pack structural entities scan: %w", err)
		}
		entity[obsID] = clamp(float64(coCount)*0.01, 0, 0.16)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("pack structural entities rows: %w", err)
	}
	rows.Close()

	relArgs := make([]any, 0, len(args)*2)
	relArgs = append(relArgs, args...)
	relArgs = append(relArgs, args...)
	relQuery := `
		SELECT from_obs_id, to_obs_id, relation
		FROM memory_relations
		WHERE from_obs_id IN (` + strings.Join(ph, ",") + `)
		   OR to_obs_id IN (` + strings.Join(ph, ",") + `)`
	rows, err = s.queryItHook(s.db, relQuery, relArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("pack structural relations: %w", err)
	}
	degree := make(map[int64]int)
	for rows.Next() {
		var fromID int64
		var toID int64
		var rel string
		if err := rows.Scan(&fromID, &toID, &rel); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("pack structural relations scan: %w", err)
		}
		w := relationTypeWeight(rel)
		if idSet[fromID] {
			relation[fromID] += w
			degree[fromID]++
		}
		if idSet[toID] {
			relation[toID] += w
			degree[toID]++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("pack structural relations rows: %w", err)
	}
	rows.Close()
	for id, d := range degree {
		relation[id] = clamp(relation[id]+float64(d)*0.008, -0.06, 0.14)
	}

	return entity, relation, nil
}

func relationTypeWeight(relation string) float64 {
	switch relation {
	case RelationSupersedes:
		return 0.032
	case RelationResolves:
		return 0.030
	case RelationImplements:
		return 0.026
	case RelationRelatedTo:
		return 0.020
	case RelationCaused:
		return 0.018
	case RelationContradicts:
		return 0.010
	default:
		return 0.012
	}
}

func clamp(v, minV, maxV float64) float64 {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}
