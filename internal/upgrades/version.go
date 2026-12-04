package upgrades

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"
)

var jsNamedGroupRe = regexp.MustCompile(`\(\?<([A-Za-z_][A-Za-z0-9_]*)>`)

// NormalizeExtractRegex converts JavaScript/Renovate named capture syntax (?<version>...)
// into Go RE2 named capture syntax (?P<version>...).
func NormalizeExtractRegex(pattern string) string {
	return jsNamedGroupRe.ReplaceAllString(pattern, `(?P<$1>`)
}

// ExtractVersionValue applies extractPattern (if non-empty) to raw and returns the
// extracted version string. When extractPattern is empty, raw is returned unchanged.
func ExtractVersionValue(raw, extractPattern string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	pattern := strings.TrimSpace(extractPattern)
	if pattern == "" {
		return raw, true
	}
	re, err := regexp.Compile(NormalizeExtractRegex(pattern))
	if err != nil {
		return "", false
	}
	matches := re.FindStringSubmatch(raw)
	if matches == nil {
		return "", false
	}
	if idx := re.SubexpIndex("version"); idx >= 0 && idx < len(matches) {
		val := strings.TrimSpace(matches[idx])
		return val, val != ""
	}
	if len(matches) > 1 {
		val := strings.TrimSpace(matches[1])
		return val, val != ""
	}
	val := strings.TrimSpace(matches[0])
	return val, val != ""
}

type parsedVersion struct {
	raw        string
	major      int
	minor      int
	patch      int
	parts      []int
	prerelease []string
	suffix     string // docker flavor suffix such as "-alpine"
	hasVPrefix bool
}

// parseComparableVersion parses v under versioning ("semver", "semver-coerced", "docker", "loose", "integer").
func parseComparableVersion(v, versioning string) (parsedVersion, bool) {
	raw := strings.TrimSpace(v)
	if raw == "" {
		return parsedVersion{}, false
	}
	scheme := strings.ToLower(strings.TrimSpace(versioning))
	if scheme == "" {
		scheme = "semver"
	}

	switch scheme {
	case "integer", "revision":
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return parsedVersion{}, false
		}
		return parsedVersion{raw: raw, major: 0, minor: 0, patch: n, parts: []int{n}}, true
	case "docker":
		return parseDockerVersion(raw)
	case "loose":
		return parseLooseVersion(raw)
	case "semver-coerced":
		return parseSemverVersion(raw, true)
	default:
		return parseSemverVersion(raw, false)
	}
}

func parseDockerVersion(raw string) (parsedVersion, bool) {
	s := raw
	hasV := strings.HasPrefix(s, "v")
	if hasV {
		s = s[1:]
	}
	// Strip +build metadata if present.
	if core, _, ok := strings.Cut(s, "+"); ok {
		s = core
	}
	var suffix string
	if core, rest, hasDash := strings.Cut(s, "-"); hasDash {
		// Treat prerelease tokens (alpha, beta, rc, dev, preview, nightly) as prerelease,
		// and other suffixes (alpine, bookworm, distroless, debian) as image flavor suffix.
		lowerRest := strings.ToLower(rest)
		if isPrereleaseTag(lowerRest) {
			pv, ok := parseSemverVersion(raw, true)
			return pv, ok
		}
		suffix = "-" + rest
		s = core
	}
	pv, ok := parseSemverVersion(s, true)
	if !ok {
		return parsedVersion{}, false
	}
	pv.raw = raw
	pv.hasVPrefix = hasV
	pv.suffix = suffix
	return pv, true
}

func isPrereleaseTag(lower string) bool {
	for _, marker := range []string{"alpha", "beta", "rc", "dev", "preview", "nightly", "canary", "snapshot", "pre"} {
		if strings.HasPrefix(lower, marker) {
			return true
		}
	}
	return false
}

func parseSemverVersion(raw string, coerce bool) (parsedVersion, bool) {
	s := raw
	hasV := strings.HasPrefix(s, "v")
	if hasV {
		s = s[1:]
	}
	if s == "" {
		return parsedVersion{}, false
	}
	if core, _, ok := strings.Cut(s, "+"); ok {
		s = core
	}
	var pre []string
	if core, rest, ok := strings.Cut(s, "-"); ok {
		if rest == "" {
			return parsedVersion{}, false
		}
		pre = strings.Split(rest, ".")
		s = core
	}
	segs := strings.Split(s, ".")
	if !coerce && len(segs) != 3 {
		return parsedVersion{}, false
	}
	if len(segs) < 1 || len(segs) > 4 {
		return parsedVersion{}, false
	}
	nums := make([]int, len(segs))
	for i, seg := range segs {
		if seg == "" {
			return parsedVersion{}, false
		}
		if !coerce && len(seg) > 1 && seg[0] == '0' {
			return parsedVersion{}, false
		}
		n, err := strconv.Atoi(seg)
		if err != nil || n < 0 {
			return parsedVersion{}, false
		}
		nums[i] = n
	}
	var maj, minV, pat int
	maj = nums[0]
	if len(nums) > 1 {
		minV = nums[1]
	}
	if len(nums) > 2 {
		pat = nums[2]
	}
	return parsedVersion{
		raw:        raw,
		major:      maj,
		minor:      minV,
		patch:      pat,
		parts:      nums,
		prerelease: pre,
		hasVPrefix: hasV,
	}, true
}

func parseLooseVersion(raw string) (parsedVersion, bool) {
	s := strings.TrimPrefix(raw, "v")
	if s == "" {
		return parsedVersion{}, false
	}
	if core, _, ok := strings.Cut(s, "+"); ok {
		s = core
	}
	var pre []string
	if core, rest, ok := strings.Cut(s, "-"); ok {
		pre = strings.Split(rest, ".")
		s = core
	}
	segs := strings.Split(s, ".")
	nums := make([]int, 0, len(segs))
	for _, seg := range segs {
		n, err := strconv.Atoi(seg)
		if err != nil || n < 0 {
			return parsedVersion{}, false
		}
		nums = append(nums, n)
	}
	if len(nums) == 0 {
		return parsedVersion{}, false
	}
	pv := parsedVersion{
		raw:        raw,
		major:      nums[0],
		parts:      nums,
		prerelease: pre,
		hasVPrefix: strings.HasPrefix(raw, "v"),
	}
	if len(nums) > 1 {
		pv.minor = nums[1]
	}
	if len(nums) > 2 {
		pv.patch = nums[2]
	}
	return pv, true
}

func compareParsedVersions(a, b parsedVersion) int {
	maxParts := max(len(a.parts), len(b.parts))
	for i := 0; i < maxParts; i++ {
		av, bv := 0, 0
		if i < len(a.parts) {
			av = a.parts[i]
		}
		if i < len(b.parts) {
			bv = b.parts[i]
		}
		if c := cmp.Compare(av, bv); c != 0 {
			return c
		}
	}
	aPre, bPre := len(a.prerelease) > 0, len(b.prerelease) > 0
	switch {
	case !aPre && !bPre:
		return 0
	case !aPre && bPre:
		return 1
	case aPre && !bPre:
		return -1
	}
	minLen := min(len(a.prerelease), len(b.prerelease))
	for i := 0; i < minLen; i++ {
		ap, bp := a.prerelease[i], b.prerelease[i]
		if ap == bp {
			continue
		}
		an, aErr := strconv.Atoi(ap)
		bn, bErr := strconv.Atoi(bp)
		switch {
		case aErr == nil && bErr == nil:
			if c := cmp.Compare(an, bn); c != 0 {
				return c
			}
		case aErr == nil:
			return -1
		case bErr == nil:
			return 1
		default:
			if c := cmp.Compare(ap, bp); c != 0 {
				return c
			}
		}
	}
	return cmp.Compare(len(a.prerelease), len(b.prerelease))
}

// CompareVersions compares two version strings under versioning.
// Returns -1 if a < b, 0 if equal, +1 if a > b.
func CompareVersions(a, b, versioning string) int {
	pa, okA := parseComparableVersion(a, versioning)
	pb, okB := parseComparableVersion(b, versioning)
	if okA && okB {
		return compareParsedVersions(pa, pb)
	}
	return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
}

// ClassifyUpdate determines whether moving from (currentVersion, currentDigest) to
// (newVersion, newDigest) is a digest, patch, minor, or major update.
func ClassifyUpdate(currentVersion, currentDigest, newVersion, newDigest, versioning string) UpdateType {
	curV := strings.TrimSpace(currentVersion)
	newV := strings.TrimSpace(newVersion)
	curD := strings.TrimSpace(currentDigest)
	newD := strings.TrimSpace(newDigest)

	if newV == "" || newV == curV {
		if newD != "" && newD != curD {
			return UpdateTypeDigest
		}
		return UpdateTypeNone
	}

	scheme := strings.ToLower(strings.TrimSpace(versioning))
	if scheme == "integer" || scheme == "revision" {
		pa, okA := parseComparableVersion(curV, scheme)
		pb, okB := parseComparableVersion(newV, scheme)
		if okA && okB && pb.patch > pa.patch {
			return UpdateTypePatch
		}
		return UpdateTypeNone
	}

	pa, okA := parseComparableVersion(curV, scheme)
	pb, okB := parseComparableVersion(newV, scheme)
	if !okA || !okB {
		// Fall back to semver-coerced when comparing mixed formats (for example "v1.2" -> "v1.2.3").
		pa, okA = parseComparableVersion(curV, "semver-coerced")
		pb, okB = parseComparableVersion(newV, "semver-coerced")
	}
	if !okA || !okB {
		if newV != curV {
			return UpdateTypeMinor
		}
		return UpdateTypeNone
	}
	if compareParsedVersions(pb, pa) <= 0 {
		if newD != "" && newD != curD && newV == curV {
			return UpdateTypeDigest
		}
		return UpdateTypeNone
	}
	if pb.major > pa.major {
		return UpdateTypeMajor
	}
	if pb.minor > pa.minor {
		return UpdateTypeMinor
	}
	return UpdateTypePatch
}

// RankNewerCandidates returns all compatible strictly newer candidate tags from
// candidates sorted descending (newest first). Prerelease candidates are skipped
// unless current itself is a prerelease. Under docker versioning, only candidates
// with the exact same image flavor suffix match.
func RankNewerCandidates(current, versioning, extractPattern string, candidates []string) []string {
	curExtracted, ok := ExtractVersionValue(current, extractPattern)
	if !ok {
		return nil
	}
	scheme := strings.ToLower(strings.TrimSpace(versioning))
	if scheme == "" {
		scheme = "semver"
	}
	curParsed, curOK := parseComparableVersion(curExtracted, scheme)
	if !curOK {
		return nil
	}
	allowPrerelease := len(curParsed.prerelease) > 0
	enforceSegmentPrecision := scheme != "integer" && scheme != "revision" && len(curParsed.parts) >= 2

	type ranked struct {
		raw    string
		parsed parsedVersion
	}
	byOrder := make([]ranked, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, cand := range candidates {
		trimmed := strings.TrimSpace(cand)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		ext, extOK := ExtractVersionValue(trimmed, extractPattern)
		if !extOK {
			continue
		}
		parsed, pOK := parseComparableVersion(ext, scheme)
		if !pOK {
			continue
		}
		if enforceSegmentPrecision && len(parsed.parts) != len(curParsed.parts) {
			continue
		}
		if len(parsed.prerelease) > 0 && !allowPrerelease {
			continue
		}
		if scheme == "docker" && parsed.suffix != curParsed.suffix {
			continue
		}
		if compareParsedVersions(parsed, curParsed) <= 0 {
			continue
		}
		seen[trimmed] = struct{}{}
		byOrder = append(byOrder, ranked{raw: trimmed, parsed: parsed})
	}
	if len(byOrder) == 0 {
		return nil
	}

	// Insertion sort descending keeps code zero-dependency and deterministic.
	for i := 1; i < len(byOrder); i++ {
		cur := byOrder[i]
		j := i - 1
		for j >= 0 {
			c := compareParsedVersions(cur.parsed, byOrder[j].parsed)
			better := c > 0 || (c == 0 && cur.parsed.hasVPrefix == curParsed.hasVPrefix && byOrder[j].parsed.hasVPrefix != curParsed.hasVPrefix)
			if !better {
				break
			}
			byOrder[j+1] = byOrder[j]
			j--
		}
		byOrder[j+1] = cur
	}

	out := make([]string, len(byOrder))
	for i, item := range byOrder {
		out[i] = item.raw
	}
	return out
}

// FindLatestCandidate selects the highest strictly newer candidate tag from candidates
// compatible with current under versioning and extractPattern.
// Prerelease candidates are skipped unless current itself is a prerelease.
// Under docker versioning, only candidates with the exact same image flavor suffix match.
func FindLatestCandidate(current, versioning, extractPattern string, candidates []string) (string, bool) {
	ranked := RankNewerCandidates(current, versioning, extractPattern, candidates)
	if len(ranked) == 0 {
		return "", false
	}
	return ranked[0], true
}
