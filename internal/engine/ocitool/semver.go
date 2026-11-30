package ocitool

import (
	"cmp"
	"strconv"
	"strings"
)

type parsedSemver struct {
	raw        string
	major      int
	minor      int
	patch      int
	prerelease []string
}

// parseSemverTag parses a semantic version tag with an optional leading "v"
// (for example "v1.4.0", "1.4.0-rc.1", or "v2.0.0+build.5").
func parseSemverTag(tag string) (parsedSemver, bool) {
	s := strings.TrimPrefix(tag, "v")
	if s == "" {
		return parsedSemver{}, false
	}

	// Strip optional +build metadata after validating it is non-empty if present.
	if core, build, hasBuild := strings.Cut(s, "+"); hasBuild {
		if build == "" || !validDotSeparatedIdentifiers(build, false) {
			return parsedSemver{}, false
		}
		s = core
	}

	var preParts []string
	if core, pre, hasPre := strings.Cut(s, "-"); hasPre {
		if pre == "" || !validDotSeparatedIdentifiers(pre, true) {
			return parsedSemver{}, false
		}
		preParts = strings.Split(pre, ".")
		s = core
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return parsedSemver{}, false
	}
	major, ok := parseNonNegativeDecimal(parts[0])
	if !ok {
		return parsedSemver{}, false
	}
	minor, ok := parseNonNegativeDecimal(parts[1])
	if !ok {
		return parsedSemver{}, false
	}
	patch, ok := parseNonNegativeDecimal(parts[2])
	if !ok {
		return parsedSemver{}, false
	}

	return parsedSemver{
		raw:        tag,
		major:      major,
		minor:      minor,
		patch:      patch,
		prerelease: preParts,
	}, true
}

func parseNonNegativeDecimal(s string) (int, bool) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func validDotSeparatedIdentifiers(s string, rejectLeadingZeroNumeric bool) bool {
	parts := strings.Split(s, ".")
	for _, part := range parts {
		if part == "" {
			return false
		}
		allDigits := true
		for i := 0; i < len(part); i++ {
			c := part[i]
			isDigit := c >= '0' && c <= '9'
			isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			if !isDigit {
				allDigits = false
			}
			if !isDigit && !isAlpha && c != '-' {
				return false
			}
		}
		if rejectLeadingZeroNumeric && allDigits && len(part) > 1 && part[0] == '0' {
			return false
		}
	}
	return true
}

// compareSemver compares a and b according to SemVer 2.0.0 precedence.
// Returns -1 if a < b, 0 if a == b, and +1 if a > b.
func compareSemver(a, b parsedSemver) int {
	if c := cmp.Compare(a.major, b.major); c != 0 {
		return c
	}
	if c := cmp.Compare(a.minor, b.minor); c != 0 {
		return c
	}
	if c := cmp.Compare(a.patch, b.patch); c != 0 {
		return c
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
		aNum, aIsNum := parseNonNegativeDecimal(ap)
		bNum, bIsNum := parseNonNegativeDecimal(bp)
		switch {
		case aIsNum && bIsNum:
			if c := cmp.Compare(aNum, bNum); c != 0 {
				return c
			}
		case aIsNum && !bIsNum:
			return -1
		case !aIsNum && bIsNum:
			return 1
		default:
			if c := cmp.Compare(ap, bp); c != 0 {
				return c
			}
		}
	}
	return cmp.Compare(len(a.prerelease), len(b.prerelease))
}
