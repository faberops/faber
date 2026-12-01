package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func scanPostgresMemoryEntry(scanner interface{ Scan(...any) error }) (MemoryEntry, error) {
	var (
		e         MemoryEntry
		tierRaw   string
		parentID  sql.NullString
		createdAt time.Time
		updatedAt time.Time
	)
	if err := scanner.Scan(
		&e.ID, &e.TenantNamespace, &e.AutomationName, &tierRaw, &e.Source,
		&e.Summary, &e.Content, &e.ReinforcementCount, &e.VerifiedRunID,
		&parentID, &e.Fingerprint, &createdAt, &updatedAt,
	); err != nil {
		return MemoryEntry{}, err
	}
	e.Tier = MemoryTier(tierRaw)
	if parentID.Valid {
		e.ParentID = parentID.String
	}
	e.CreatedAt = createdAt.UTC()
	e.UpdatedAt = updatedAt.UTC()
	return e, nil
}

// PutMemoryEntry persists a tenant-partitioned memory entry in PostgreSQL with tsvector indexing.
func (s *PostgresStore) PutMemoryEntry(ctx context.Context, entry *MemoryEntry) (err error) {
	if err := validateMemoryEntryForWrite(entry); err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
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

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin put memory entry: %w", err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	runKey := entry.VerifiedRunID
	if runKey == "" {
		runKey = entry.OriginRunID
	}

	if entry.Fingerprint != "" {
		row := tx.QueryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE tenant_namespace = $1 AND fingerprint = $2
FOR UPDATE`,
			entry.TenantNamespace, entry.Fingerprint,
		)
		existing, scanErr := scanPostgresMemoryEntry(row)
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
				inserted, insErr := recordPostgresMemoryReinforcement(ctx, tx, existing.ID, runKey, entry.UpdatedAt)
				if insErr != nil {
					return insErr
				}
				if inserted && runKey != existing.VerifiedRunID {
					mergedCount++
				}
			}
			if _, updErr := tx.Exec(ctx, `
UPDATE memory_entries
SET tier = $1, source = $2, summary = $3, content = $4,
    reinforcement_count = $5, verified_run_id = $6, updated_at = $7
WHERE id = $8`,
				string(mergedTier), mergedSource, mergedSummary, mergedContent,
				mergedCount, mergedVerified, entry.UpdatedAt, existing.ID,
			); updErr != nil {
				return fmt.Errorf("store: update fingerprinted memory entry %q: %w", existing.ID, updErr)
			}
			if err := tx.Commit(ctx); err != nil {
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
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			return fmt.Errorf("store: lookup memory fingerprint: %w", scanErr)
		}
	}

	const upsertQ = `
INSERT INTO memory_entries (
	id, tenant_namespace, automation_name, tier, source, summary, content,
	reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT(id) DO UPDATE SET
	automation_name = EXCLUDED.automation_name,
	tier = EXCLUDED.tier,
	source = EXCLUDED.source,
	summary = EXCLUDED.summary,
	content = EXCLUDED.content,
	reinforcement_count = EXCLUDED.reinforcement_count,
	verified_run_id = EXCLUDED.verified_run_id,
	parent_id = EXCLUDED.parent_id,
	fingerprint = EXCLUDED.fingerprint,
	updated_at = EXCLUDED.updated_at`

	if _, err := tx.Exec(ctx, upsertQ,
		entry.ID, entry.TenantNamespace, entry.AutomationName, string(entry.Tier), entry.Source,
		entry.Summary, entry.Content, entry.ReinforcementCount, entry.VerifiedRunID,
		nullableParentID(entry.ParentID), entry.Fingerprint,
		entry.CreatedAt, entry.UpdatedAt,
	); err != nil {
		return fmt.Errorf("store: upsert memory entry %q: %w", entry.ID, err)
	}
	if runKey != "" {
		if _, insErr := recordPostgresMemoryReinforcement(ctx, tx, entry.ID, runKey, entry.UpdatedAt); insErr != nil {
			return insErr
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit put memory entry %q: %w", entry.ID, err)
	}
	return nil
}

func recordPostgresMemoryReinforcement(ctx context.Context, tx pgx.Tx, memoryID, runID string, ts time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `
INSERT INTO memory_reinforcements (memory_id, run_id, created_at)
VALUES ($1, $2, $3)
ON CONFLICT (memory_id, run_id) DO NOTHING`,
		memoryID, runID, ts.UTC(),
	)
	if err != nil {
		return false, fmt.Errorf("store: record memory reinforcement for %q: %w", memoryID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// GetMemoryEntry fetches a single memory entry by ID.
func (s *PostgresStore) GetMemoryEntry(ctx context.Context, id string) (*MemoryEntry, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	row := s.pool.QueryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = $1`, id)
	entry, err := scanPostgresMemoryEntry(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get memory entry %q: %w", id, err)
	}
	return &entry, nil
}

// ReinforceMemoryEntry increments reinforcement_count once per distinct run ID.
func (s *PostgresStore) ReinforceMemoryEntry(ctx context.Context, id, verifiedRunID string, now time.Time) (out *MemoryEntry, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		now = now.UTC()
	}
	verifiedRunID = strings.TrimSpace(verifiedRunID)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("store: begin reinforce memory entry %q: %w", id, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	row := tx.QueryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = $1
FOR UPDATE`, id)
	existing, scanErr := scanPostgresMemoryEntry(row)
	if scanErr != nil {
		if errors.Is(scanErr, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: load memory entry %q for reinforce: %w", id, scanErr)
	}

	runKey := verifiedRunID
	if runKey == "" {
		runKey = "human:" + uuid.NewString()
	} else if existing.VerifiedRunID == runKey {
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("store: commit idempotent reinforce %q: %w", id, err)
		}
		return &existing, nil
	}

	inserted, insErr := recordPostgresMemoryReinforcement(ctx, tx, id, runKey, now)
	if insErr != nil {
		return nil, insErr
	}
	if !inserted {
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("store: commit idempotent reinforce %q: %w", id, err)
		}
		return &existing, nil
	}

	existing.ReinforcementCount++
	if verifiedRunID != "" {
		existing.VerifiedRunID = verifiedRunID
	}
	existing.UpdatedAt = now

	if _, updErr := tx.Exec(ctx, `
UPDATE memory_entries
SET reinforcement_count = $1, verified_run_id = $2, updated_at = $3
WHERE id = $4`,
		existing.ReinforcementCount, existing.VerifiedRunID, existing.UpdatedAt, id,
	); updErr != nil {
		return nil, fmt.Errorf("store: update reinforced memory entry %q: %w", id, updErr)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("store: commit reinforce memory entry %q: %w", id, err)
	}
	return &existing, nil
}

// PromoteMemoryEntry updates the tier of an existing memory entry (e.g. Gold pin).
func (s *PostgresStore) PromoteMemoryEntry(ctx context.Context, id string, tier MemoryTier, now time.Time) (out *MemoryEntry, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	parsedTier, err := ParseMemoryTier(string(tier))
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		now = now.UTC()
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("store: begin promote memory entry %q: %w", id, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	row := tx.QueryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = $1
FOR UPDATE`, id)
	existing, scanErr := scanPostgresMemoryEntry(row)
	if scanErr != nil {
		if errors.Is(scanErr, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: load memory entry %q for promote: %w", id, scanErr)
	}

	existing.Tier = parsedTier
	existing.UpdatedAt = now
	if _, updErr := tx.Exec(ctx, `
UPDATE memory_entries
SET tier = $1, updated_at = $2
WHERE id = $3`,
		string(existing.Tier), existing.UpdatedAt, id,
	); updErr != nil {
		return nil, fmt.Errorf("store: promote memory entry %q: %w", id, updErr)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("store: commit promote memory entry %q: %w", id, err)
	}
	return &existing, nil
}

// ForgetMemoryEntry performs a cascading delete of id, its reinforcement rows,
// and all derived child entries.
func (s *PostgresStore) ForgetMemoryEntry(ctx context.Context, id string) (err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrNotFound
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin forget memory entry %q: %w", id, err)
	}
	defer func() {
		if rbErr := rollbackPG(ctx, tx); rbErr != nil {
			err = errors.Join(err, rbErr)
		}
	}()

	rows, err := tx.Query(ctx, `
WITH RECURSIVE tree(id, depth) AS (
	SELECT id, 0 FROM memory_entries WHERE id = $1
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
			rows.Close()
			return fmt.Errorf("store: scan forget tree id: %w", scanErr)
		}
		ids = append(ids, curID)
	}
	rows.Close()
	if iterErr := rows.Err(); iterErr != nil {
		return fmt.Errorf("store: iterate forget tree: %w", iterErr)
	}
	if len(ids) == 0 {
		return ErrNotFound
	}

	for _, delID := range ids {
		if _, delErr := tx.Exec(ctx, `DELETE FROM memory_reinforcements WHERE memory_id = $1`, delID); delErr != nil {
			return fmt.Errorf("store: delete memory reinforcements for %q: %w", delID, delErr)
		}
		if _, delErr := tx.Exec(ctx, `DELETE FROM memory_entries WHERE id = $1`, delID); delErr != nil {
			return fmt.Errorf("store: delete memory entry %q: %w", delID, delErr)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit forget memory entry %q: %w", id, err)
	}
	return nil
}

// SearchMemory runs PostgreSQL tsvector full-text search strictly scoped to filter.TenantNamespace.
func (s *PostgresStore) SearchMemory(ctx context.Context, filter MemorySearchFilter) ([]MemoryEntry, error) {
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

	tsQuery := buildPostgresTSQuery(filter.Query)

	var (
		b       strings.Builder
		clauses []string
		args    []any
		argIdx  = 1
	)

	b.WriteString(`SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries`)

	var tsQueryArg int
	if tsQuery != "" {
		tsQueryArg = argIdx
		clauses = append(clauses, fmt.Sprintf("search_tsv @@ to_tsquery('english', $%d)", tsQueryArg))
		args = append(args, tsQuery)
		argIdx++
	}

	clauses = append(clauses, fmt.Sprintf("tenant_namespace = $%d", argIdx))
	args = append(args, tenantNS)
	argIdx++

	if auto := strings.TrimSpace(filter.AutomationName); auto != "" {
		clauses = append(clauses, fmt.Sprintf("automation_name = $%d", argIdx))
		args = append(args, auto)
		argIdx++
	}
	if len(tiers) > 0 {
		placeholders := make([]string, len(tiers))
		for i, t := range tiers {
			placeholders[i] = fmt.Sprintf("$%d", argIdx)
			args = append(args, string(t))
			argIdx++
		}
		clauses = append(clauses, "tier IN ("+strings.Join(placeholders, ",")+")")
	}
	if !filter.IncludeQuarantinedBronze {
		clauses = append(clauses, fmt.Sprintf("(tier <> 'bronze' OR reinforcement_count >= $%d)", argIdx))
		args = append(args, MinBronzeReinforcements)
		argIdx++
	}

	b.WriteString(" WHERE ")
	b.WriteString(strings.Join(clauses, " AND "))

	if tsQuery != "" {
		fmt.Fprintf(&b, ` ORDER BY CASE tier WHEN 'gold' THEN 0 WHEN 'silver' THEN 1 ELSE 2 END ASC,
         ts_rank_cd(search_tsv, to_tsquery('english', $%d)) DESC,
         reinforcement_count DESC,
         updated_at DESC,
         id ASC LIMIT $%d`, tsQueryArg, argIdx)
	} else {
		fmt.Fprintf(&b, ` ORDER BY CASE tier WHEN 'gold' THEN 0 WHEN 'silver' THEN 1 ELSE 2 END ASC,
         reinforcement_count DESC,
         updated_at DESC,
         id ASC LIMIT $%d`, argIdx)
	}
	args = append(args, limit)

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: search memory: %w", err)
	}
	defer rows.Close()

	out := make([]MemoryEntry, 0)
	for rows.Next() {
		entry, scanErr := scanPostgresMemoryEntry(rows)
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
func (s *PostgresStore) ListMemoryEntries(ctx context.Context, filter MemoryListFilter) ([]MemoryEntry, error) {
	var (
		clauses []string
		args    []any
		argIdx  = 1
	)
	if ns := strings.TrimSpace(filter.TenantNamespace); ns != "" {
		clauses = append(clauses, fmt.Sprintf("tenant_namespace = $%d", argIdx))
		args = append(args, ns)
		argIdx++
	}
	if namespaces := dedupeNonEmptyStrings(filter.Namespaces); len(namespaces) > 0 {
		placeholders := make([]string, len(namespaces))
		for i, ns := range namespaces {
			placeholders[i] = fmt.Sprintf("$%d", argIdx)
			args = append(args, ns)
			argIdx++
		}
		clauses = append(clauses, "tenant_namespace IN ("+strings.Join(placeholders, ",")+")")
	}
	if auto := strings.TrimSpace(filter.AutomationName); auto != "" {
		clauses = append(clauses, fmt.Sprintf("automation_name = $%d", argIdx))
		args = append(args, auto)
		argIdx++
	}
	if strings.TrimSpace(string(filter.Tier)) != "" {
		tier, parseErr := ParseMemoryTier(string(filter.Tier))
		if parseErr != nil {
			return nil, parseErr
		}
		clauses = append(clauses, fmt.Sprintf("tier = $%d", argIdx))
		args = append(args, string(tier))
		argIdx++
	}
	if src := strings.TrimSpace(filter.Source); src != "" {
		clauses = append(clauses, fmt.Sprintf("source = $%d", argIdx))
		args = append(args, src)
		argIdx++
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
	fmt.Fprintf(&b, " ORDER BY updated_at DESC, created_at DESC, id DESC LIMIT $%d OFFSET $%d", argIdx, argIdx+1)
	args = append(args, limit, offset)

	rows, err := s.pool.Query(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list memory entries: %w", err)
	}
	defer rows.Close()

	out := make([]MemoryEntry, 0)
	for rows.Next() {
		entry, scanErr := scanPostgresMemoryEntry(rows)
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
