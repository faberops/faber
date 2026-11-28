package runner

import (
	"fmt"
	"unicode/utf8"
)

// DefaultToolOutputBytes is the default inline cap for tool output before
// spilling raw stdout and stderr into internal/store as an artifact.
const DefaultToolOutputBytes = 16384

// TruncateToolOutput returns raw unchanged when its length is within limit.
// When raw exceeds limit, it returns a UTF-8 safe head+tail stub referencing
// artifactID whose byte length is at most limit.
func TruncateToolOutput(raw string, limit int, artifactID string) (string, bool) {
	if limit <= 0 {
		limit = DefaultToolOutputBytes
	}
	if len(raw) <= limit {
		return raw, false
	}

	marker := fmt.Sprintf("\n--- [truncated %d bytes total, full output stored in artifact %s] ---\n", len(raw), artifactID)
	if len(marker) >= limit {
		return sliceUTF8Prefix(raw, limit), true
	}

	budget := limit - len(marker)
	headBudget := (budget * 60) / 100
	tailBudget := budget - headBudget

	head := sliceUTF8Prefix(raw, headBudget)
	tail := sliceUTF8Suffix(raw, tailBudget)
	return head + marker + tail, true
}

func sliceUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func sliceUTF8Suffix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
