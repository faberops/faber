package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

func memoryTierRank(tier MemoryTier) int {
	switch tier {
	case MemoryTierGold:
		return 3
	case MemoryTierSilver:
		return 2
	case MemoryTierBronze:
		return 1
	default:
		return 0
	}
}

func nullableParentID(parentID string) sql.NullString {
	p := strings.TrimSpace(parentID)
	if p == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: p, Valid: true}
}

func scanSQLiteMemoryEntry(scanner interface{ Scan(...any) error }) (MemoryEntry, error) {
	var (
		e          MemoryEntry
		tierRaw    string
		parentID   sql.NullString
		createdRaw string
		updatedRaw string
	)
	if err := scanner.Scan(
		&e.ID, &e.TenantNamespace, &e.AutomationName, &tierRaw, &e.Source,
		&e.Summary, &e.Content, &e.ReinforcementCount, &e.VerifiedRunID,
		&parentID, &e.Fingerprint, &createdRaw, &updatedRaw,
	); err != nil {
		return MemoryEntry{}, err
	}
	e.Tier = MemoryTier(tierRaw)
	if parentID.Valid {
		e.ParentID = parentID.String
	}
	createdAt, err := parseTime(createdRaw)
	if err != nil {
		return MemoryEntry{}, fmt.Errorf("store: parse memory created_at: %w", err)
	}
	updatedAt, err := parseTime(updatedRaw)
	if err != nil {
		return MemoryEntry{}, fmt.Errorf("store: parse memory updated_at: %w", err)
	}
	e.CreatedAt = createdAt
	e.UpdatedAt = updatedAt
	return e, nil
}

// PutMemoryEntry persists a tenant-partitioned memory entry in SQLite with FTS5 indexing.
func (s *SQLiteStore) PutMemoryEntry(ctx context.Context, entry *MemoryEntry) (err error) {
	if err := validateMemoryEntryForWrite(entry); err != nil {
		return err
	}
	now := time.Now().UTC()
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	} else {
		entry.CreatedAt = entry.CreatedAt.UTC()
	}
	if entry.UpdatedAt.IsZero() {
		entry.UpdatedAt = entry.CreatedAt
	} else {
		entry.UpdatedAt = entry.UpdatedAt.UTC()
	}
	if strings.TrimSpace(entry.ID) == "" {
		entry.ID = uuid.NewString()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin put memory entry: %w", err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	runKey := entry.VerifiedRunID
	if runKey == "" {
		runKey = entry.OriginRunID
	}

	if entry.Fingerprint != "" {
		row := tx.QueryRowContext(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE tenant_namespace = ? AND fingerprint = ?`,
			entry.TenantNamespace, entry.Fingerprint,
		)
		existing, scanErr := scanSQLiteMemoryEntry(row)
		if scanErr == nil {
			mergedTier := existing.Tier
			mergedSource := existing.Source
			mergedSummary := existing.Summary
			mergedContent := existing.Content
			if memoryTierRank(entry.Tier) > memoryTierRank(existing.Tier) {
				mergedTier = entry.Tier
				mergedSource = entry.Source
			}
			if entry.Summary != "" {
				mergedSummary = entry.Summary
			}
			if entry.Content != "" {
				mergedContent = entry.Content
			}
			mergedVerified := existing.VerifiedRunID
			if entry.VerifiedRunID != "" {
				mergedVerified = entry.VerifiedRunID
			}
			mergedCount := existing.ReinforcementCount
			if runKey != "" {
				inserted, insErr := recordSQLiteMemoryReinforcement(ctx, tx, existing.ID, runKey, entry.UpdatedAt)
				if insErr != nil {
					return insErr
				}
				if inserted && runKey != existing.VerifiedRunID {
					mergedCount++
				}
			}
			if _, updErr := tx.ExecContext(ctx, `
UPDATE memory_entries
SET tier = ?, source = ?, summary = ?, content = ?,
    reinforcement_count = ?, verified_run_id = ?, updated_at = ?
WHERE id = ?`,
				string(mergedTier), mergedSource, mergedSummary, mergedContent,
				mergedCount, mergedVerified, formatSortableTime(entry.UpdatedAt), existing.ID,
			); updErr != nil {
				return fmt.Errorf("store: update fingerprinted memory entry %q: %w", existing.ID, updErr)
			}
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("store: commit fingerprinted memory entry %q: %w", existing.ID, err)
			}
			entry.ID = existing.ID
			entry.Tier = mergedTier
			entry.Source = mergedSource
			entry.Summary = mergedSummary
			entry.Content = mergedContent
			entry.ReinforcementCount = mergedCount
			entry.VerifiedRunID = mergedVerified
			entry.CreatedAt = existing.CreatedAt
			return nil
		}
		if !errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("store: lookup memory fingerprint: %w", scanErr)
		}
	}

	const upsertQ = `
INSERT INTO memory_entries (
	id, tenant_namespace, automation_name, tier, source, summary, content,
	reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	automation_name = excluded.automation_name,
	tier = excluded.tier,
	source = excluded.source,
	summary = excluded.summary,
	content = excluded.content,
	reinforcement_count = excluded.reinforcement_count,
	verified_run_id = excluded.verified_run_id,
	parent_id = excluded.parent_id,
	fingerprint = excluded.fingerprint,
	updated_at = excluded.updated_at`

	if _, err := tx.ExecContext(ctx, upsertQ,
		entry.ID, entry.TenantNamespace, entry.AutomationName, string(entry.Tier), entry.Source,
		entry.Summary, entry.Content, entry.ReinforcementCount, entry.VerifiedRunID,
		nullableParentID(entry.ParentID), entry.Fingerprint,
		formatSortableTime(entry.CreatedAt), formatSortableTime(entry.UpdatedAt),
	); err != nil {
		return fmt.Errorf("store: upsert memory entry %q: %w", entry.ID, err)
	}
	if runKey != "" {
		if _, insErr := recordSQLiteMemoryReinforcement(ctx, tx, entry.ID, runKey, entry.UpdatedAt); insErr != nil {
			return insErr
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit put memory entry %q: %w", entry.ID, err)
	}
	return nil
}

func recordSQLiteMemoryReinforcement(ctx context.Context, tx *sql.Tx, memoryID, runID string, ts time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO memory_reinforcements (memory_id, run_id, created_at)
VALUES (?, ?, ?)`,
		memoryID, runID, formatSortableTime(ts.UTC()),
	)
	if err != nil {
		return false, fmt.Errorf("store: record memory reinforcement for %q: %w", memoryID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: memory reinforcement rows affected: %w", err)
	}
	return affected > 0, nil
}

// GetMemoryEntry fetches a single memory entry by ID.
func (s *SQLiteStore) GetMemoryEntry(ctx context.Context, id string) (*MemoryEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = ?`, id)
	entry, err := scanSQLiteMemoryEntry(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get memory entry %q: %w", id, err)
	}
	return &entry, nil
}

// ReinforceMemoryEntry increments reinforcement_count once per distinct run ID.
func (s *SQLiteStore) ReinforceMemoryEntry(ctx context.Context, id, verifiedRunID string, now time.Time) (out *MemoryEntry, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	verifiedRunID = strings.TrimSpace(verifiedRunID)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin reinforce memory entry %q: %w", id, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	row := tx.QueryRowContext(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = ?`, id)
	existing, scanErr := scanSQLiteMemoryEntry(row)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: load memory entry %q for reinforce: %w", id, scanErr)
	}

	runKey := verifiedRunID
	if runKey == "" {
		runKey = "human:" + uuid.NewString()
	} else if existing.VerifiedRunID == runKey {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("store: commit idempotent reinforce %q: %w", id, err)
		}
		return &existing, nil
	}

	inserted, insErr := recordSQLiteMemoryReinforcement(ctx, tx, id, runKey, now)
	if insErr != nil {
		return nil, insErr
	}
	if !inserted {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("store: commit idempotent reinforce %q: %w", id, err)
		}
		return &existing, nil
	}

	existing.ReinforcementCount++
	if verifiedRunID != "" {
		existing.VerifiedRunID = verifiedRunID
	}
	existing.UpdatedAt = now

	if _, updErr := tx.ExecContext(ctx, `
UPDATE memory_entries
SET reinforcement_count = ?, verified_run_id = ?, updated_at = ?
WHERE id = ?`,
		existing.ReinforcementCount, existing.VerifiedRunID, formatSortableTime(existing.UpdatedAt), id,
	); updErr != nil {
		return nil, fmt.Errorf("store: update reinforced memory entry %q: %w", id, updErr)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit reinforce memory entry %q: %w", id, err)
	}
	return &existing, nil
}

// PromoteMemoryEntry updates the tier of an existing memory entry (e.g. Gold pin).
func (s *SQLiteStore) PromoteMemoryEntry(ctx context.Context, id string, tier MemoryTier, now time.Time) (out *MemoryEntry, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	parsedTier, err := ParseMemoryTier(string(tier))
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin promote memory entry %q: %w", id, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	row := tx.QueryRowContext(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = ?`, id)
	existing, scanErr := scanSQLiteMemoryEntry(row)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: load memory entry %q for promote: %w", id, scanErr)
	}

	existing.Tier = parsedTier
	existing.UpdatedAt = now
	if _, updErr := tx.ExecContext(ctx, `
UPDATE memory_entries
SET tier = ?, updated_at = ?
WHERE id = ?`,
		string(existing.Tier), formatSortableTime(existing.UpdatedAt), id,
	); updErr != nil {
		return nil, fmt.Errorf("store: promote memory entry %q: %w", id, updErr)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit promote memory entry %q: %w", id, err)
	}
	return &existing, nil
}

// ForgetMemoryEntry performs a cascading delete of the memory entry, its
// reinforcement rows, all derived child entries, and their FTS5 index entries.
func (s *SQLiteStore) ForgetMemoryEntry(ctx context.Context, id string) (err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrNotFound
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin forget memory entry %q: %w", id, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, rbErr)
		}
	}()

	// Collect root and all descendant IDs deepest-first so explicit DELETE fires
	// AFTER DELETE FTS5 triggers for every row regardless of recursive_triggers.
	rows, err := tx.QueryContext(ctx, `
WITH RECURSIVE tree(id, depth) AS (
	SELECT id, 0 FROM memory_entries WHERE id = ?
	UNION ALL
	SELECT m.id, t.depth + 1
	FROM memory_entries m
	JOIN tree t ON m.parent_id = t.id
)
SELECT id FROM tree ORDER BY depth DESC`, id)
	if err != nil {
		return fmt.Errorf("store: resolve cascading forget tree for %q: %w", id, err)
	}
	var ids []string
	for rows.Next() {
		var curID string
		if scanErr := rows.Scan(&curID); scanErr != nil {
			return errors.Join(fmt.Errorf("store: scan forget tree id: %w", scanErr), rows.Close())
		}
		ids = append(ids, curID)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return fmt.Errorf("store: close forget tree rows: %w", closeErr)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return fmt.Errorf("store: iterate forget tree: %w", iterErr)
	}
	if len(ids) == 0 {
		return ErrNotFound
	}

	for _, delID := range ids {
		if _, delErr := tx.ExecContext(ctx, `DELETE FROM memory_reinforcements WHERE memory_id = ?`, delID); delErr != nil {
			return fmt.Errorf("store: delete memory reinforcements for %q: %w", delID, delErr)
		}
		if _, delErr := tx.ExecContext(ctx, `DELETE FROM memory_entries WHERE id = ?`, delID); delErr != nil {
			return fmt.Errorf("store: delete memory entry %q: %w", delID, delErr)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit forget memory entry %q: %w", id, err)
	}
	return nil
}

// SearchMemory runs FTS5 full-text search strictly scoped to filter.TenantNamespace.
func (s *SQLiteStore) SearchMemory(ctx context.Context, filter MemorySearchFilter) (out []MemoryEntry, err error) {
	tenantNS := strings.TrimSpace(filter.TenantNamespace)
	if tenantNS == "" {
		return nil, errors.New("store: tenant_namespace is required for memory search")
	}
	tiers, err := normalizeMemoryTiers(filter.Tiers)
	if err != nil {
		return nil, err
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultMemorySearchLimit
	}
	if limit > maxMemorySearchLimit {
		limit = maxMemorySearchLimit
	}

	ftsQuery := buildSQLiteFTS5Query(filter.Query)

	var (
		b       strings.Builder
		clauses []string
		args    []any
	)

	if ftsQuery != "" {
		b.WriteString(`SELECT m.id, m.tenant_namespace, m.automation_name, m.tier, m.source, m.summary, m.content,
       m.reinforcement_count, m.verified_run_id, m.parent_id, m.fingerprint, m.created_at, m.updated_at
FROM memory_entries m
JOIN memory_entries_fts f ON f.rowid = m.rowid`)
		clauses = append(clauses, "memory_entries_fts MATCH ?")
		args = append(args, ftsQuery)
	} else {
		b.WriteString(`SELECT m.id, m.tenant_namespace, m.automation_name, m.tier, m.source, m.summary, m.content,
       m.reinforcement_count, m.verified_run_id, m.parent_id, m.fingerprint, m.created_at, m.updated_at
FROM memory_entries m`)
	}

	clauses = append(clauses, "m.tenant_namespace = ?")
	args = append(args, tenantNS)

	if auto := strings.TrimSpace(filter.AutomationName); auto != "" {
		clauses = append(clauses, "m.automation_name = ?")
		args = append(args, auto)
	}
	if len(tiers) > 0 {
		placeholders := make([]string, len(tiers))
		for i, t := range tiers {
			placeholders[i] = "?"
			args = append(args, string(t))
		}
		clauses = append(clauses, "m.tier IN ("+strings.Join(placeholders, ",")+")")
	}
	if !filter.IncludeQuarantinedBronze {
		clauses = append(clauses, "(m.tier <> 'bronze' OR m.reinforcement_count >= ?)")
		args = append(args, MinBronzeReinforcements)
	}

	b.WriteString(" WHERE ")
	b.WriteString(strings.Join(clauses, " AND "))

	if ftsQuery != "" {
		b.WriteString(` ORDER BY CASE m.tier WHEN 'gold' THEN 0 WHEN 'silver' THEN 1 ELSE 2 END ASC,
         bm25(memory_entries_fts, 2.0, 1.0, 0.5) ASC,
         m.reinforcement_count DESC,
         m.updated_at DESC,
         m.id ASC LIMIT ?`)
	} else {
		b.WriteString(` ORDER BY CASE m.tier WHEN 'gold' THEN 0 WHEN 'silver' THEN 1 ELSE 2 END ASC,
         m.reinforcement_count DESC,
         m.updated_at DESC,
         m.id ASC LIMIT ?`)
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: search memory: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]MemoryEntry, 0)
	for rows.Next() {
		entry, scanErr := scanSQLiteMemoryEntry(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan memory search result: %w", scanErr)
		}
		out = append(out, entry)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate memory search results: %w", iterErr)
	}
	return out, nil
}

// ListMemoryEntries lists memory entries matching filter, ordered newest first.
func (s *SQLiteStore) ListMemoryEntries(ctx context.Context, filter MemoryListFilter) (out []MemoryEntry, err error) {
	var (
		clauses []string
		args    []any
	)
	if ns := strings.TrimSpace(filter.TenantNamespace); ns != "" {
		clauses = append(clauses, "tenant_namespace = ?")
		args = append(args, ns)
	}
	if namespaces := dedupeNonEmptyStrings(filter.Namespaces); len(namespaces) > 0 {
		placeholders := make([]string, len(namespaces))
		for i, ns := range namespaces {
			placeholders[i] = "?"
			args = append(args, ns)
		}
		clauses = append(clauses, "tenant_namespace IN ("+strings.Join(placeholders, ",")+")")
	}
	if auto := strings.TrimSpace(filter.AutomationName); auto != "" {
		clauses = append(clauses, "automation_name = ?")
		args = append(args, auto)
	}
	if strings.TrimSpace(string(filter.Tier)) != "" {
		tier, parseErr := ParseMemoryTier(string(filter.Tier))
		if parseErr != nil {
			return nil, parseErr
		}
		clauses = append(clauses, "tier = ?")
		args = append(args, string(tier))
	}
	if src := strings.TrimSpace(filter.Source); src != "" {
		clauses = append(clauses, "source = ?")
		args = append(args, src)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultMemoryListLimit
	}
	if limit > maxMemoryListLimit {
		limit = maxMemoryListLimit
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	var b strings.Builder
	b.WriteString(`SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries`)
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY updated_at DESC, created_at DESC, id DESC LIMIT ? OFFSET ?")
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list memory entries: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]MemoryEntry, 0)
	for rows.Next() {
		entry, scanErr := scanSQLiteMemoryEntry(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan memory entry: %w", scanErr)
		}
		out = append(out, entry)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, fmt.Errorf("store: iterate memory entries: %w", iterErr)
	}
	return out, nil
}
