package store

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// MemoryTier classifies operational memory provenance and quarantine status.
type MemoryTier string

const (
	// MemoryTierGold holds human-authored facts, HITL rejections, explicit
	// /faber remember directives, pinned entries, and human-approved Verified runs.
	MemoryTierGold MemoryTier = "gold"
	// MemoryTierSilver holds automatically verified Verified run outcomes.
	MemoryTierSilver MemoryTier = "silver"
	// MemoryTierBronze holds quarantined model-authored observations (learnedFacts,
	// episodic summaries, dead-end hypotheses) excluded from turn-1 recall until
	// reinforced by a second independent run or a human.
	MemoryTierBronze MemoryTier = "bronze"
)

// MinBronzeReinforcements is the minimum number of independent reinforcements
// required before a Bronze memory entry leaves quarantine for turn-1 recall.
const MinBronzeReinforcements = 2

const (
	defaultMemorySearchLimit = 20
	maxMemorySearchLimit     = 200
	defaultMemoryListLimit   = 100
	maxMemoryListLimit       = 500
	maxSearchQueryTokens     = 16
)

// MemoryEntry is a single tenant-partitioned operational memory record.
// TenantNamespace is always the owning Automation namespace, never a target workload namespace.
type MemoryEntry struct {
	ID                 string     `json:"id"`
	TenantNamespace    string     `json:"tenantNamespace"`
	AutomationName     string     `json:"automationName,omitempty"`
	Tier               MemoryTier `json:"tier"`
	Source             string     `json:"source"`
	Summary            string     `json:"summary"`
	Content            string     `json:"content"`
	ReinforcementCount int        `json:"reinforcementCount"`
	VerifiedRunID      string     `json:"verifiedRunId,omitempty"`
	// OriginRunID optionally records the originating run that created an unverified
	// entry so the same run cannot reinforce its own Bronze entry twice.
	OriginRunID string    `json:"-"`
	ParentID    string    `json:"parentId,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// MemorySearchFilter restricts full-text memory searches.
type MemorySearchFilter struct {
	// TenantNamespace is required and enforces strict owning-Automation isolation.
	TenantNamespace string
	// Query is the natural-language query matched via SQLite FTS5 or Postgres tsvector.
	Query string
	// Tiers optionally restricts matches to specific tiers.
	Tiers []MemoryTier
	// IncludeQuarantinedBronze permits returning Bronze entries with
	// reinforcement_count < 2. Defaults to false (fail-closed quarantine).
	IncludeQuarantinedBronze bool
	// AutomationName optionally restricts matches to one Automation.
	AutomationName string
	// Limit caps returned entries (defaults to 20, max 200).
	Limit int
}

// MemoryListFilter restricts listing memory entries for API, CLI, and operator views.
type MemoryListFilter struct {
	TenantNamespace string
	Namespaces      []string
	AutomationName  string
	Tier            MemoryTier
	Source          string
	Limit           int
	Offset          int
}

// ParseMemoryTier validates and normalizes a MemoryTier string.
func ParseMemoryTier(raw string) (MemoryTier, error) {
	switch MemoryTier(strings.ToLower(strings.TrimSpace(raw))) {
	case MemoryTierGold:
		return MemoryTierGold, nil
	case MemoryTierSilver:
		return MemoryTierSilver, nil
	case MemoryTierBronze:
		return MemoryTierBronze, nil
	default:
		return "", fmt.Errorf("store: invalid memory tier %q (want gold, silver, or bronze)", raw)
	}
}

func validateMemoryEntryForWrite(entry *MemoryEntry) error {
	if entry == nil {
		return errors.New("store: memory entry is nil")
	}
	entry.TenantNamespace = strings.TrimSpace(entry.TenantNamespace)
	if entry.TenantNamespace == "" {
		return errors.New("store: memory entry tenant_namespace is required")
	}
	entry.AutomationName = strings.TrimSpace(entry.AutomationName)
	tier, err := ParseMemoryTier(string(entry.Tier))
	if err != nil {
		return err
	}
	entry.Tier = tier
	entry.Source = strings.TrimSpace(entry.Source)
	if entry.Source == "" {
		return errors.New("store: memory entry source is required")
	}
	entry.Summary = strings.TrimSpace(entry.Summary)
	entry.Content = strings.TrimSpace(entry.Content)
	if entry.Summary == "" && entry.Content == "" {
		return errors.New("store: memory entry summary or content is required")
	}
	entry.VerifiedRunID = strings.TrimSpace(entry.VerifiedRunID)
	entry.OriginRunID = strings.TrimSpace(entry.OriginRunID)
	entry.ParentID = strings.TrimSpace(entry.ParentID)
	entry.Fingerprint = strings.TrimSpace(entry.Fingerprint)
	if entry.ReinforcementCount <= 0 {
		entry.ReinforcementCount = 1
	}
	return nil
}

func normalizeMemoryTiers(tiers []MemoryTier) ([]MemoryTier, error) {
	if len(tiers) == 0 {
		return nil, nil
	}
	seen := make(map[MemoryTier]struct{}, len(tiers))
	out := make([]MemoryTier, 0, len(tiers))
	for _, raw := range tiers {
		t, err := ParseMemoryTier(string(raw))
		if err != nil {
			return nil, err
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out, nil
}

func extractSearchTokens(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var (
		tokens []string
		seen   = make(map[string]struct{})
		cur    strings.Builder
	)
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := strings.ToLower(cur.String())
		cur.Reset()
		if len(tok) < 2 {
			return
		}
		if _, dup := seen[tok]; dup {
			return
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
	}
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
			if len(tokens) >= maxSearchQueryTokens {
				break
			}
		}
	}
	if len(tokens) < maxSearchQueryTokens {
		flush()
	}
	return tokens
}

// buildSQLiteFTS5Query turns arbitrary text into an injection-safe FTS5 OR query
// using quoted tokens so punctuation or operators in logs never trigger FTS5 syntax errors.
func buildSQLiteFTS5Query(raw string) string {
	tokens := extractSearchTokens(raw)
	if len(tokens) == 0 {
		return ""
	}
	parts := make([]string, len(tokens))
	for i, tok := range tokens {
		parts[i] = `"` + tok + `"`
	}
	return strings.Join(parts, " OR ")
}

// buildPostgresTSQuery turns arbitrary text into an injection-safe tsquery string
// joining sanitized alphanumeric tokens with OR (|).
func buildPostgresTSQuery(raw string) string {
	tokens := extractSearchTokens(raw)
	if len(tokens) == 0 {
		return ""
	}
	return strings.Join(tokens, " | ")
}
