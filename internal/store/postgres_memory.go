package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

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

	be := s.backend()
	out := make([]MemoryEntry, 0)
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
