package memory

import (
	"net/netip"
	"regexp"
	"strings"
)

// Redaction placeholder tokens substituted before operational memory persistence.
const (
	RedactedEmail      = "[REDACTED_EMAIL]"
	RedactedIPv4       = "[REDACTED_IPV4]"
	RedactedIPv6       = "[REDACTED_IPV6]"
	RedactedJWT        = "[REDACTED_JWT]"
	RedactedToken      = "[REDACTED_TOKEN]"       // #nosec G101 -- redaction placeholder literal, not a credential
	RedactedAPIKey     = "[REDACTED_API_KEY]"     // #nosec G101 -- redaction placeholder literal, not a credential
	RedactedPassword   = "[REDACTED_PASSWORD]"    // #nosec G101 -- redaction placeholder literal, not a credential
	RedactedPrivateKey = "[REDACTED_PRIVATE_KEY]" // #nosec G101 -- redaction placeholder literal, not a credential
	RedactedSecret     = "[REDACTED_SECRET]"      // #nosec G101 -- redaction placeholder literal, not a credential
)

var (
	rePEMPrivateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reJWT           = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	reBearerToken   = regexp.MustCompile(`(?i)(\b(?:authorization\s*[:=]\s*)?bearer\s+)([A-Za-z0-9._~+/=-]{8,})`)
	reBasicAuth     = regexp.MustCompile(`(?i)(\bauthorization\s*[:=]\s*basic\s+)([A-Za-z0-9+/=]{8,})`)
	reURLCreds      = regexp.MustCompile(`\b([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+:)([^/\s@]+)(@)`)
	reKnownAPIKey   = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-ant-[A-Za-z0-9_-]{16,}|sk-proj-[A-Za-z0-9_-]{16,}|sk-[A-Za-z0-9_-]{16,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{10,}|glpat-[A-Za-z0-9_-]{16,})\b`)
	rePasswordKV    = regexp.MustCompile(`(?i)(\b(?:password|passwd|pwd|db_pass|db_password|pgpassword|mysql_pwd)\s*[:=]\s*["']?)([^\s"';,]{3,})(["']?)`)
	reSecretKV      = regexp.MustCompile(`(?i)(\b(?:api[_-]?key|apikey|secret[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|auth[_-]?token|bearer[_-]?token|webhook[_-]?secret|signing[_-]?secret)\s*[:=]\s*["']?)([^\s"';,]{6,})(["']?)`)
	reEmail         = regexp.MustCompile(`\b[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}\b`)
	reIPv4Candidate = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reIPv6Candidate = regexp.MustCompile(`\[?[0-9a-fA-F:]{2,39}(?:\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})?(?:%[a-zA-Z0-9._-]+)?\]?`)
)

// Redact strips secrets and PII (PEM private keys, JWTs, bearer/basic tokens,
// URL credentials, API keys, passwords, emails, IPv4 and IPv6 addresses) from s
// before operational memory persistence. It returns the sanitized string and the
// total number of replacements applied.
func Redact(s string) (string, int) {
	if s == "" {
		return "", 0
	}
	total := 0
	out := s

	replaceAll := func(re *regexp.Regexp, repl string) {
		matches := re.FindAllStringIndex(out, -1)
		if len(matches) == 0 {
			return
		}
		total += len(matches)
		out = re.ReplaceAllString(out, repl)
	}

	replaceAllFunc := func(re *regexp.Regexp, fn func(string) (string, bool)) {
		out = re.ReplaceAllStringFunc(out, func(m string) string {
			replaced, changed := fn(m)
			if changed {
				total++
				return replaced
			}
			return m
		})
	}

	// 1. PEM private keys.
	replaceAll(rePEMPrivateKey, RedactedPrivateKey)

	// 2. JWTs before generic token patterns.
	replaceAll(reJWT, RedactedJWT)

	// 3. Bearer / Basic auth headers and embedded URL credentials.
	replaceAll(reBearerToken, "${1}"+RedactedToken)
	replaceAll(reBasicAuth, "${1}"+RedactedToken)
	replaceAll(reURLCreds, "${1}"+RedactedPassword+"${3}")

	// 4. Known provider API keys (GitHub, OpenAI, Anthropic, AWS, Slack, GitLab).
	replaceAll(reKnownAPIKey, RedactedAPIKey)

	// 5. Key-value passwords and generic API keys/secrets (skip already redacted tokens).
	out = replaceKVIfNotRedacted(out, rePasswordKV, RedactedPassword, &total)
	out = replaceKVIfNotRedacted(out, reSecretKV, RedactedSecret, &total)

	// 6. Emails (after URL creds so user:pass@host isn't misread as email).
	replaceAllFunc(reEmail, func(m string) (string, bool) {
		if strings.Contains(m, "[REDACTED_") {
			return m, false
		}
		return RedactedEmail, true
	})

	// 7. IPv6 addresses validated via netip.ParseAddr (runs before IPv4 so IPv4-mapped
	// IPv6 literals like ::ffff:192.0.2.128 are redacted cleanly as IPv6).
	replaceAllFunc(reIPv6Candidate, redactIPv6Token)

	// 8. IPv4 addresses validated via netip.ParseAddr.
	replaceAllFunc(reIPv4Candidate, func(m string) (string, bool) {
		addr, err := netip.ParseAddr(m)
		if err != nil || !addr.Is4() {
			return m, false
		}
		return RedactedIPv4, true
	})

	return out, total
}

func replaceKVIfNotRedacted(in string, re *regexp.Regexp, placeholder string, total *int) string {
	return re.ReplaceAllStringFunc(in, func(m string) string {
		parts := re.FindStringSubmatch(m)
		if len(parts) < 4 {
			return m
		}
		if strings.HasPrefix(parts[2], "[REDACTED_") {
			return m
		}
		*total++
		return parts[1] + placeholder + parts[3]
	})
}

func redactIPv6Token(m string) (string, bool) {
	// Require at least two colons to avoid plain words, hex IDs, or host:port.
	if strings.Count(m, ":") < 2 {
		return m, false
	}
	trimmed := m
	wrappedBrackets := false
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		wrappedBrackets = true
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	// Strip optional zone ID (for example fe80::1%eth0) for validation.
	addrPart := trimmed
	if idx := strings.IndexByte(addrPart, '%'); idx >= 0 {
		addrPart = addrPart[:idx]
	}
	// Reject HH:MM:SS timestamps (exact 2 colons without "::").
	if !strings.Contains(addrPart, "::") && strings.Count(addrPart, ":") < 3 {
		return m, false
	}
	addr, err := netip.ParseAddr(addrPart)
	if err != nil || !addr.Is6() {
		return m, false
	}
	if wrappedBrackets {
		return "[" + RedactedIPv6 + "]", true
	}
	return RedactedIPv6, true
}
