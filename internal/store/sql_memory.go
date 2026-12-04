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
	if strings.TrimSpace(parentID) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: strings.TrimSpace(parentID), Valid: true}
}

func scanMemoryEntryWith(b sqlBackend, scanner sqlScanner) (MemoryEntry, error) {
	var (
		entry    MemoryEntry
		tierRaw  string
		parentNS sql.NullString
	)
	createdDest, parseCreated := b.newTimeDest()
	updatedDest, parseUpdated := b.newTimeDest()
	if err := scanner.Scan(
		&entry.ID,
		&entry.TenantNamespace,
		&entry.AutomationName,
		&tierRaw,
		&entry.Source,
		&entry.Summary,
		&entry.Content,
		&entry.ReinforcementCount,
		&entry.VerifiedRunID,
		&parentNS,
		&entry.Fingerprint,
		createdDest,
		updatedDest,
	); err != nil {
		return MemoryEntry{}, err
	}
	entry.Tier = MemoryTier(tierRaw)
	if parentNS.Valid {
		entry.ParentID = parentNS.String
	}
	var err error
	if entry.CreatedAt, err = parseCreated(); err != nil {
		return MemoryEntry{}, fmt.Errorf("store: parse memory created_at: %w", err)
	}
	if entry.UpdatedAt, err = parseUpdated(); err != nil {
		return MemoryEntry{}, fmt.Errorf("store: parse memory updated_at: %w", err)
	}
	return entry, nil
}

// PutMemoryEntry persists a tenant-partitioned memory entry in SQLite.
func (s *sqlStore) PutMemoryEntry(ctx context.Context, entry *MemoryEntry) error {
	b := s.b
	if err := validateMemoryEntryForWrite(entry); err != nil {
		return err
	}
	now := b.now()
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

	runKey := entry.VerifiedRunID
	if runKey == "" {
		runKey = entry.OriginRunID
	}

	return b.withTx(ctx, func(tx sqlBackend) error {
		if entry.Fingerprint != "" {
			row := tx.queryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE tenant_namespace = ? AND fingerprint = ?`,
				entry.TenantNamespace, entry.Fingerprint,
			)
			existing, scanErr := scanMemoryEntryWith(tx, row)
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
					inserted, insErr := recordMemoryReinforcementWith(ctx, tx, existing.ID, runKey, entry.UpdatedAt)
					if insErr != nil {
						return insErr
					}
					if inserted && runKey != existing.VerifiedRunID {
						mergedCount++
					}
				}
				if _, updErr := tx.exec(ctx, `
UPDATE memory_entries
SET tier = ?, source = ?, summary = ?, content = ?,
    reinforcement_count = ?, verified_run_id = ?, updated_at = ?
WHERE id = ?`,
					string(mergedTier), mergedSource, mergedSummary, mergedContent,
					mergedCount, mergedVerified, tx.encodeSortableTime(entry.UpdatedAt), existing.ID,
				); updErr != nil {
					return fmt.Errorf("store: update fingerprinted memory entry %q: %w", existing.ID, updErr)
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
			if !tx.isNoRows(scanErr) {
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

		if _, err := tx.exec(ctx, upsertQ,
			entry.ID, entry.TenantNamespace, entry.AutomationName, string(entry.Tier), entry.Source,
			entry.Summary, entry.Content, entry.ReinforcementCount, entry.VerifiedRunID,
			nullableParentID(entry.ParentID), entry.Fingerprint,
			tx.encodeSortableTime(entry.CreatedAt), tx.encodeSortableTime(entry.UpdatedAt),
		); err != nil {
			return fmt.Errorf("store: upsert memory entry %q: %w", entry.ID, err)
		}
		if runKey != "" {
			if _, insErr := recordMemoryReinforcementWith(ctx, tx, entry.ID, runKey, entry.UpdatedAt); insErr != nil {
				return insErr
			}
		}
		return nil
	})
}

func recordMemoryReinforcementWith(ctx context.Context, tx sqlBackend, memoryID, runID string, ts time.Time) (bool, error) {
	affected, err := tx.exec(ctx, `
INSERT INTO memory_reinforcements (memory_id, run_id, created_at)
VALUES (?, ?, ?)
ON CONFLICT (memory_id, run_id) DO NOTHING`,
		memoryID, runID, tx.encodeSortableTime(ts),
	)
	if err != nil {
		return false, fmt.Errorf("store: record memory reinforcement for %q: %w", memoryID, err)
	}
	return affected > 0, nil
}

// GetMemoryEntry fetches a single memory entry by ID.
func (s *sqlStore) GetMemoryEntry(ctx context.Context, id string) (*MemoryEntry, error) {
	b := s.b
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	row := b.queryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = ?`, id)
	entry, err := scanMemoryEntryWith(b, row)
	if err != nil {
		if b.isNoRows(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get memory entry %q: %w", id, err)
	}
	return &entry, nil
}

// ReinforceMemoryEntry increments reinforcement_count once per distinct run ID.
func (s *sqlStore) ReinforceMemoryEntry(ctx context.Context, id, verifiedRunID string, now time.Time) (*MemoryEntry, error) {
	b := s.b
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	if now.IsZero() {
		now = b.now()
	} else {
		now = now.UTC()
	}
	verifiedRunID = strings.TrimSpace(verifiedRunID)

	var out MemoryEntry
	if err := b.withTx(ctx, func(tx sqlBackend) error {
		row := tx.queryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = ?`, id)
		existing, scanErr := scanMemoryEntryWith(tx, row)
		if scanErr != nil {
			if tx.isNoRows(scanErr) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load memory entry %q for reinforce: %w", id, scanErr)
		}

		runKey := verifiedRunID
		if runKey == "" {
			runKey = "human:" + uuid.NewString()
		} else if existing.VerifiedRunID == runKey {
			out = existing
			return nil
		}

		inserted, insErr := recordMemoryReinforcementWith(ctx, tx, id, runKey, now)
		if insErr != nil {
			return insErr
		}
		if !inserted {
			out = existing
			return nil
		}

		existing.ReinforcementCount++
		if verifiedRunID != "" {
			existing.VerifiedRunID = verifiedRunID
		}
		existing.UpdatedAt = now

		if _, updErr := tx.exec(ctx, `
UPDATE memory_entries
SET reinforcement_count = ?, verified_run_id = ?, updated_at = ?
WHERE id = ?`,
			existing.ReinforcementCount, existing.VerifiedRunID, tx.encodeSortableTime(existing.UpdatedAt), id,
		); updErr != nil {
			return fmt.Errorf("store: update reinforced memory entry %q: %w", id, updErr)
		}
		out = existing
		return nil
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

// PromoteMemoryEntry updates the tier of an existing memory entry (e.g. Gold pin).
func (s *sqlStore) PromoteMemoryEntry(ctx context.Context, id string, tier MemoryTier, now time.Time) (*MemoryEntry, error) {
	b := s.b
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	parsedTier, err := ParseMemoryTier(string(tier))
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = b.now()
	} else {
		now = now.UTC()
	}

	var out MemoryEntry
	if err := b.withTx(ctx, func(tx sqlBackend) error {
		row := tx.queryRow(ctx, `
SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries
WHERE id = ?`, id)
		existing, scanErr := scanMemoryEntryWith(tx, row)
		if scanErr != nil {
			if tx.isNoRows(scanErr) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load memory entry %q for promote: %w", id, scanErr)
		}

		existing.Tier = parsedTier
		existing.UpdatedAt = now
		if _, updErr := tx.exec(ctx, `
UPDATE memory_entries
SET tier = ?, updated_at = ?
WHERE id = ?`,
			string(existing.Tier), tx.encodeSortableTime(existing.UpdatedAt), id,
		); updErr != nil {
			return fmt.Errorf("store: promote memory entry %q: %w", id, updErr)
		}
		out = existing
		return nil
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

// ForgetMemoryEntry performs a cascading delete of the memory entry, its
// reinforcement rows, and all derived child entries.
func (s *sqlStore) ForgetMemoryEntry(ctx context.Context, id string) error {
	b := s.b
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrNotFound
	}

	return b.withTx(ctx, func(tx sqlBackend) error {
		rows, err := tx.query(ctx, `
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
			if _, delErr := tx.exec(ctx, `DELETE FROM memory_reinforcements WHERE memory_id = ?`, delID); delErr != nil {
				return fmt.Errorf("store: delete memory reinforcements for %q: %w", delID, delErr)
			}
			if _, delErr := tx.exec(ctx, `DELETE FROM memory_entries WHERE id = ?`, delID); delErr != nil {
				return fmt.Errorf("store: delete memory entry %q: %w", delID, delErr)
			}
		}
		return nil
	})
}

// ListMemoryEntries lists memory entries matching filter, ordered newest first.
func (s *sqlStore) ListMemoryEntries(ctx context.Context, filter MemoryListFilter) (out []MemoryEntry, err error) {
	b := s.b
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

	var q strings.Builder
	q.WriteString(`SELECT id, tenant_namespace, automation_name, tier, source, summary, content,
       reinforcement_count, verified_run_id, parent_id, fingerprint, created_at, updated_at
FROM memory_entries`)
	if len(clauses) > 0 {
		q.WriteString(" WHERE ")
		q.WriteString(strings.Join(clauses, " AND "))
	}
	q.WriteString(" ORDER BY updated_at DESC, created_at DESC, id DESC LIMIT ? OFFSET ?")
	args = append(args, limit, offset)

	rows, err := b.query(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list memory entries: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	out = make([]MemoryEntry, 0)
	for rows.Next() {
		entry, scanErr := scanMemoryEntryWith(b, rows)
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
