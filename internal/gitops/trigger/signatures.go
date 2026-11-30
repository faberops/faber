package trigger

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

const (
	// SignaturePackDBPoolExhausted matches database connection pool exhaustion errors.
	SignaturePackDBPoolExhausted = "db-pool-exhausted"
	// SignaturePackTLSCertExpiredInMemory matches in-memory expired TLS certificate failures.
	SignaturePackTLSCertExpiredInMemory = "tls-cert-expired-in-memory"
	// SignaturePackRedisReadonlyFailover matches Redis replica failover read-only errors.
	SignaturePackRedisReadonlyFailover = "redis-readonly-failover"
	// SignaturePackSoftOOMHeap matches runtime heap exhaustion before kernel OOMKill.
	SignaturePackSoftOOMHeap = "soft-oom-heap"
	// SignaturePackDNSWedged matches wedged DNS resolver and lookup timeout failures.
	SignaturePackDNSWedged = "dns-wedged"

	maxCompiledPatterns = 64
	maxPatternLength    = 512
)

type signaturePackDef struct {
	patterns      []string
	queryFragment string
}

var curatedSignaturePacks = map[string]signaturePackDef{
	SignaturePackDBPoolExhausted: {
		patterns: []string{
			`(?i)SQLSTATE[\s:=]*(08006|53300)`,
			`(?i)connection pool exhausted`,
			`(?i)too many clients`,
			`(?i)HikariPool[^\n]*timeout`,
			`(?i)pgxpool[^\n]*acquire[^\n]*timeout`,
		},
		queryFragment: `("SQLSTATE 08006" OR "SQLSTATE 53300" OR "connection pool exhausted" OR "too many clients" OR "HikariPool" OR "pgxpool")`,
	},
	SignaturePackTLSCertExpiredInMemory: {
		patterns: []string{
			`(?i)x509:\s*certificate has expired`,
			`(?i)tls:\s*bad certificate`,
			`SSL_ERROR_EXPIRED_CERT`,
		},
		queryFragment: `("x509: certificate has expired" OR "tls: bad certificate" OR "SSL_ERROR_EXPIRED_CERT")`,
	},
	SignaturePackRedisReadonlyFailover: {
		patterns: []string{
			`(?i)READONLY You can not write against a read[- ]only replica`,
			`\bCLUSTERDOWN\b`,
			`\bMASTERDOWN\b`,
		},
		queryFragment: `("READONLY You can not write against a read" OR "CLUSTERDOWN" OR "MASTERDOWN")`,
	},
	SignaturePackSoftOOMHeap: {
		patterns: []string{
			`(?i)JavaScript heap out of memory`,
			`java\.lang\.OutOfMemoryError`,
			`\bMemoryError\b`,
			`(?i)GC overhead limit exceeded`,
		},
		queryFragment: `("JavaScript heap out of memory" OR "java.lang.OutOfMemoryError" OR "MemoryError" OR "GC overhead limit exceeded")`,
	},
	SignaturePackDNSWedged: {
		patterns: []string{
			`(?i)no such host`,
			`(?i)(:53[^\n]*i/o timeout|i/o timeout[^\n]*:53)`,
			`(?i)Temporary failure in name resolution`,
			`\bEAI_AGAIN\b`,
		},
		queryFragment: `("no such host" OR "i/o timeout" OR "Temporary failure in name resolution" OR "EAI_AGAIN")`,
	},
}

// KnownSignaturePacks returns the sorted names of all built-in failure-signature packs.
func KnownSignaturePacks() []string {
	out := make([]string, 0, len(curatedSignaturePacks))
	for name := range curatedSignaturePacks {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// LookupSignaturePack returns the safe RE2 patterns and default query fragment
// for a curated failure-signature pack name.
func LookupSignaturePack(name string) ([]string, string, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	def, ok := curatedSignaturePacks[key]
	if !ok {
		return nil, "", fmt.Errorf("trigger: unknown signaturePack %q", name)
	}
	patterns := make([]string, len(def.patterns))
	copy(patterns, def.patterns)
	return patterns, def.queryFragment, nil
}

// CompileSignaturePatterns resolves an optional signaturePack and merges extra
// RE2 patterns into a deduplicated, bounded slice of compiled Go RE2 regexes.
func CompileSignaturePatterns(packName string, extraPatterns []string) ([]*regexp.Regexp, error) {
	var raw []string
	if strings.TrimSpace(packName) != "" {
		packPatterns, _, err := LookupSignaturePack(packName)
		if err != nil {
			return nil, err
		}
		raw = append(raw, packPatterns...)
	}
	raw = append(raw, extraPatterns...)

	seen := make(map[string]struct{}, len(raw))
	compiled := make([]*regexp.Regexp, 0, len(raw))
	for _, expr := range raw {
		trimmed := strings.TrimSpace(expr)
		if trimmed == "" {
			continue
		}
		if len(trimmed) > maxPatternLength {
			return nil, fmt.Errorf("trigger: pattern exceeds maximum length %d", maxPatternLength)
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		if len(compiled) >= maxCompiledPatterns {
			return nil, fmt.Errorf("trigger: pattern count exceeds maximum %d", maxCompiledPatterns)
		}
		re, err := regexp.Compile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("trigger: invalid RE2 pattern %q: %w", trimmed, err)
		}
		compiled = append(compiled, re)
	}
	if len(compiled) == 0 {
		return nil, fmt.Errorf("trigger: at least one pattern or signaturePack is required")
	}
	return compiled, nil
}

// BuildLogQuery combines an optional user query and optional curated signaturePack
// into a backend-appropriate query string.
func BuildLogQuery(backend faberv1alpha1.LogQueryBackend, userQuery, packName string) (string, error) {
	q := strings.TrimSpace(userQuery)
	pack := strings.TrimSpace(packName)
	if q == "" && pack == "" {
		return "", fmt.Errorf("trigger: logQuery requires either query or signaturePack")
	}
	if pack == "" {
		return q, nil
	}

	patterns, fragment, err := LookupSignaturePack(pack)
	if err != nil {
		return "", err
	}

	switch backend {
	case faberv1alpha1.LogQueryBackendVictoriaLogs:
		if q == "" {
			return fragment, nil
		}
		return fmt.Sprintf("(%s) AND (%s)", q, fragment), nil
	case faberv1alpha1.LogQueryBackendLoki:
		reExpr := strings.Join(patterns, "|")
		escaped := strings.ReplaceAll(reExpr, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		base := q
		if base == "" {
			base = `{job=~".+"}`
		}
		return fmt.Sprintf(`%s |~ "%s"`, base, escaped), nil
	case faberv1alpha1.LogQueryBackendHTTP:
		if q != "" {
			return q, nil
		}
		return fragment, nil
	default:
		return "", fmt.Errorf("trigger: unsupported logQuery backend %q", backend)
	}
}

func matchesAnyPattern(line string, patterns []*regexp.Regexp) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, re := range patterns {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}
