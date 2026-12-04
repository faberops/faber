package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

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

	be := s.backend()
	out = make([]MemoryEntry, 0)
	for rows.Next() {
		entry, scanErr := scanMemoryEntryWith(be, rows)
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
