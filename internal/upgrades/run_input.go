package upgrades

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	// VerifiedUpgradeLabel is applied to Faber's own atomic upgrade pull requests.
	VerifiedUpgradeLabel = "faber-verified-upgrade"
)

var verifiedRunMarkerRe = regexp.MustCompile(`<!--\s*faber-verified-run:\s*([A-Za-z0-9._-]+)\s+digest=([A-Za-z0-9:_-]+)\s*-->`)

// PreflightSignals captures deterministic $0 cluster-aware pre-flight evaluation
// outcomes attached to a candidate upgrade or scan status.
type PreflightSignals struct {
	Healthy           bool     `json:"healthy"`
	Deferred          bool     `json:"deferred,omitempty"`
	DeferReason       string   `json:"deferReason,omitempty"`
	Workload          string   `json:"workload,omitempty"`
	WorkloadNamespace string   `json:"workloadNamespace,omitempty"`
	ExternallyExposed bool     `json:"externallyExposed,omitempty"`
	ExposureSources   []string `json:"exposureSources,omitempty"`
	ActiveCVEs        []string `json:"activeCves,omitempty"`
	PriorityBoost     int      `json:"priorityBoost,omitempty"`
	BypassSoak        bool     `json:"bypassSoak,omitempty"`
	BypassSoakReason  string   `json:"bypassSoakReason,omitempty"`
}

// FanOutInfo captures shared-chart / multi-release fan-out metadata for an upgrade run.
type FanOutInfo struct {
	Strategy         FanOutStrategy `json:"strategy,omitempty"`
	Threshold        int            `json:"threshold,omitempty"`
	AffectedReleases []string       `json:"affectedReleases,omitempty"`
}

// RunInput is the structured payload stored at AutomationRun.Spec.Input["upgrade"].
type RunInput struct {
	Repo              string           `json:"repo,omitempty"`
	Key               string           `json:"key"`
	Kind              UpgradeKind      `json:"kind"`
	GroupName         string           `json:"groupName,omitempty"`
	PackageName       string           `json:"packageName"`
	UpdateType        UpdateType       `json:"updateType"`
	Changes           []VersionChange  `json:"changes"`
	FastPathEligible  bool             `json:"fastPathEligible"`
	ProtectedPath     bool             `json:"protectedPath,omitempty"`
	RequiresHITL      bool             `json:"requiresHitl,omitempty"`
	SoakBypassed      bool             `json:"soakBypassed,omitempty"`
	BypassSoakReason  string           `json:"bypassSoakReason,omitempty"`
	ManualTrigger     bool             `json:"manualTrigger,omitempty"`
	FanOut            *FanOutInfo      `json:"fanOut,omitempty"`
	Wave              int              `json:"wave,omitempty"`
	WaveLabel         string           `json:"waveLabel,omitempty"`
	DeployedEnvKeys   []string         `json:"deployedEnvKeys,omitempty"`
	UpstreamRepoHints []string         `json:"upstreamRepoHints,omitempty"`
	PreflightSignals  PreflightSignals `json:"preflightSignals"`
}

// ParseRunInput extracts the structured RunInput from AutomationRun.Spec.Input JSON
// when the top-level "upgrade" key is present.
func ParseRunInput(raw []byte) (*RunInput, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var envelope struct {
		Upgrade json.RawMessage `json:"upgrade"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Upgrade) == 0 {
		return nil, false
	}
	trimmed := strings.TrimSpace(string(envelope.Upgrade))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return nil, false
	}
	var in RunInput
	if err := json.Unmarshal(envelope.Upgrade, &in); err != nil {
		return nil, false
	}
	if in.PackageName == "" && len(in.Changes) == 0 {
		return nil, false
	}
	return &in, true
}

// BuildRunInputMap wraps RunInput under the top-level "upgrade" key (alongside
// top-level convenience fields) for AutomationRun.Spec.Input.
func BuildRunInputMap(in RunInput) map[string]any {
	raw, err := json.Marshal(in)
	var upgradeObj any = in
	if err == nil {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			upgradeObj = m
		}
	}
	out := map[string]any{
		"upgrade":     upgradeObj,
		"packageName": in.PackageName,
		"updateType":  string(in.UpdateType),
		"upgradeKey":  in.Key,
	}
	if in.Repo != "" {
		out["repo"] = in.Repo
	}
	if len(in.Changes) > 0 {
		paths := make([]string, 0, len(in.Changes))
		seen := make(map[string]struct{}, len(in.Changes))
		for _, ch := range in.Changes {
			if p := strings.TrimSpace(ch.Dependency.File); p != "" {
				if _, ok := seen[p]; !ok {
					seen[p] = struct{}{}
					paths = append(paths, p)
				}
			}
		}
		if len(paths) > 0 {
			out["targetPath"] = paths[0]
			out["paths"] = paths
		}
	}
	return out
}

// TriageCategory classifies an affected application during $0 fan-out triage.
type TriageCategory string

const (
	// TriageCategoryClean indicates zero rendered breaks or schema failures.
	TriageCategoryClean TriageCategory = "Zero-diff / clean"
	// TriageCategoryMigrationNeeded indicates the app failed offline render/validation and needs migration.
	TriageCategoryMigrationNeeded TriageCategory = "Migration needed"
	// TriageCategoryProtected indicates the app touches a protected path or stateful workload.
	TriageCategoryProtected TriageCategory = "Protected / stateful"
)

// AppTriageResult summarizes deterministic $0 per-app triage for a shared-chart or fan-out upgrade.
type AppTriageResult struct {
	App      string         `json:"app"`
	Path     string         `json:"path,omitempty"`
	Category TriageCategory `json:"category"`
	Detail   string         `json:"detail,omitempty"`
}

// FormatFanOutImpactMatrix renders a deterministic Markdown table of per-app triage results.
func FormatFanOutImpactMatrix(items []AppTriageResult) string {
	if len(items) == 0 {
		return ""
	}
	sorted := make([]AppTriageResult, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].App != sorted[j].App {
			return sorted[i].App < sorted[j].App
		}
		return sorted[i].Path < sorted[j].Path
	})

	var b strings.Builder
	b.WriteString("| Application | Path | Impact | Notes |\n")
	b.WriteString("| --- | --- | --- | --- |\n")
	for _, it := range sorted {
		pathCol := it.Path
		if pathCol == "" {
			pathCol = "-"
		} else {
			pathCol = "`" + strings.ReplaceAll(pathCol, "|", "\\|") + "`"
		}
		detail := strings.TrimSpace(it.Detail)
		if detail == "" {
			detail = "-"
		} else {
			detail = strings.ReplaceAll(strings.ReplaceAll(detail, "\n", " "), "|", "\\|")
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n",
			strings.ReplaceAll(it.App, "|", "\\|"),
			pathCol,
			string(it.Category),
			detail,
		)
	}
	return b.String()
}

// NormalizeDigestHex normalizes a SHA-256 digest by stripping any optional "sha256:" prefix
// and lowercasing hex characters.
func NormalizeDigestHex(digest string) string {
	trimmed := strings.ToLower(strings.TrimSpace(digest))
	return strings.TrimPrefix(trimmed, "sha256:")
}

// FormatVerifiedRunMarker renders the structured HTML comment footer stamped onto
// Faber's own atomic upgrade pull requests for duplicate webhook review suppression.
func FormatVerifiedRunMarker(runName, verdictDigest string) string {
	rn := strings.TrimSpace(runName)
	dg := NormalizeDigestHex(verdictDigest)
	if rn == "" || dg == "" {
		return ""
	}
	return fmt.Sprintf("<!-- faber-verified-run: %s digest=%s -->", rn, dg)
}

// ParseVerifiedRunMarker extracts the run name and normalized digest from a PR body
// carrying Faber's verified-run marker.
func ParseVerifiedRunMarker(body string) (runName, digest string, ok bool) {
	m := verifiedRunMarkerRe.FindStringSubmatch(body)
	if len(m) != 3 {
		return "", "", false
	}
	rn := strings.TrimSpace(m[1])
	dg := NormalizeDigestHex(m[2])
	if rn == "" || dg == "" {
		return "", "", false
	}
	return rn, dg, true
}

// NormalizeUpgradeKey normalizes an upgrade key or dedupe key by stripping any
// leading "upgrade/" prefix and any trailing "#..." manual dedupe suffix.
func NormalizeUpgradeKey(raw string) string {
	k := strings.TrimSpace(raw)
	if k == "" {
		return ""
	}
	k = strings.TrimPrefix(k, "upgrade/")
	if idx := strings.IndexByte(k, '#'); idx >= 0 {
		k = k[:idx]
	}
	return strings.TrimSpace(k)
}

// PackageSlotKey extracts the stable package or group slot from an upgrade key
// by removing any target version or digest suffix ("@<version>") and any manual
// "#..." suffix while preserving lockstep "group:" keys and scoped package names
// such as "@types/node".
func PackageSlotKey(upgradeKey string) string {
	k := NormalizeUpgradeKey(upgradeKey)
	if k == "" || strings.HasPrefix(k, "group:") {
		return k
	}
	if at := strings.LastIndexByte(k, '@'); at > 0 && k[at-1] != ':' && k[at-1] != '/' {
		return k[:at]
	}
	return k
}

// BranchDedupeKey returns a short deterministic upgrade branch key of the form
// "deps/<pkg-short>-<ver>" so upgrade PRs use clean branch names such as
// "faber/deps/spegel-0.2.1".
func BranchDedupeKey(in *RunInput, fallback string) string {
	if in != nil {
		if slug := UpgradeBranchSlug(in); slug != "" {
			return "deps/" + slug
		}
		if slot := PackageSlotKey(in.Key); slot != "" {
			if pkg := ShortPackageName(slot); pkg != "" {
				return "deps/" + sanitizeUpgradeSlug(pkg)
			}
		}
	}
	return fallback
}

// ShortPackageName extracts a short, ASCII-only package display name with no
// registry host or path prefix (for example "ghcr.io/spegel-org/spegel" -> "spegel").
func ShortPackageName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, prefix := range []string{"oci://", "https://", "http://", "group:"} {
		s = strings.TrimPrefix(s, prefix)
	}
	if idx := strings.LastIndexByte(s, '@'); idx > 0 && s[idx-1] != '/' {
		s = s[:idx]
	}
	// If the string has file:package form, take the package side.
	if colon := strings.IndexByte(s, ':'); colon > 0 {
		left := s[:colon]
		right := s[colon+1:]
		if strings.Contains(left, "/") || strings.Contains(left, ".") {
			if strings.Contains(right, "/") || (!strings.Contains(left, "://") && strings.HasSuffix(left, ".yaml")) || strings.HasSuffix(left, ".yml") || strings.HasSuffix(left, ".json") {
				s = right
			} else {
				// Likely host:port/path or image:tag.
				if slash := strings.LastIndexByte(s, '/'); slash < colon {
					s = s[:colon]
				}
			}
		}
	}
	s = strings.Trim(s, "/")
	if s == "" {
		return ""
	}
	base := path.Base(s)
	if base == "" || base == "." || base == "/" {
		base = s
	}
	if colon := strings.IndexByte(base, ':'); colon > 0 {
		base = base[:colon]
	}
	return sanitizeASCIIInline(base)
}

// ShortDigest returns a 12-character hex digest formatted as "sha256:xxxxxxxxxxxx".
func ShortDigest(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return ""
	}
	hexPart := strings.TrimPrefix(trimmed, "sha256:")
	if len(hexPart) > 12 {
		hexPart = hexPart[:12]
	}
	if hexPart == "" {
		return ""
	}
	return "sha256:" + hexPart
}

// UpdateTypeLabel returns the forge-native semantic label for an UpdateType
// ("patch", "minor", "major", or "digest"), or empty string for unknown types.
func UpdateTypeLabel(t UpdateType) string {
	switch t {
	case UpdateTypePatch:
		return "patch"
	case UpdateTypeMinor:
		return "minor"
	case UpdateTypeMajor:
		return "major"
	case UpdateTypeDigest:
		return "digest"
	default:
		return ""
	}
}

// UpgradeBranchSlug returns the short "<pkg-short>-<ver>" branch slug for an
// upgrade RunInput.
func UpgradeBranchSlug(in *RunInput) string {
	if in == nil {
		return ""
	}
	pkgRaw := strings.TrimSpace(in.PackageName)
	if pkgRaw == "" && strings.TrimSpace(in.GroupName) != "" {
		pkgRaw = strings.TrimSpace(in.GroupName)
	}
	if pkgRaw == "" && len(in.Changes) > 0 {
		pkgRaw = strings.TrimSpace(in.Changes[0].Dependency.PackageName)
	}
	pkgShort := sanitizeUpgradeSlug(ShortPackageName(pkgRaw))
	if pkgShort == "" {
		return ""
	}

	targetVer := extractTargetVersionForSlug(in)
	if targetVer == "" {
		return pkgShort
	}
	verSlug := sanitizeUpgradeSlug(targetVer)
	if verSlug == "" {
		return pkgShort
	}
	slug := pkgShort + "-" + verSlug
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-.")
	}
	return slug
}

// FormatUpgradePRTitle deterministically formats an upgrade PR title following
// Faber's unified naming standard:
// "chore(deps): update <short-pkg> <from> to <to>" (using "chore(deps)!:" for
// major updates and 12-char "sha256:xxxxxxxxxxxx" for digest updates, ASCII only).
func FormatUpgradePRTitle(in *RunInput) string {
	if in == nil {
		return "chore(deps): update dependency"
	}
	pkgRaw := strings.TrimSpace(in.PackageName)
	if pkgRaw == "" && strings.TrimSpace(in.GroupName) != "" {
		pkgRaw = strings.TrimSpace(in.GroupName)
	}
	if pkgRaw == "" && len(in.Changes) > 0 {
		pkgRaw = strings.TrimSpace(in.Changes[0].Dependency.PackageName)
	}
	pkgShort := ShortPackageName(pkgRaw)
	if pkgShort == "" {
		pkgShort = "dependency"
	}

	fromVer, toVer := extractUpgradeVersions(in)
	prefix := "chore(deps)"
	if in.UpdateType == UpdateTypeMajor {
		prefix = "chore(deps)!"
	}

	var title string
	switch {
	case fromVer != "" && toVer != "":
		title = fmt.Sprintf("%s: update %s %s to %s", prefix, pkgShort, fromVer, toVer)
	case toVer != "":
		title = fmt.Sprintf("%s: update %s to %s", prefix, pkgShort, toVer)
	default:
		title = fmt.Sprintf("%s: update %s", prefix, pkgShort)
	}

	title = sanitizeASCIIInline(title)
	if len(title) > 100 {
		title = strings.TrimRight(title[:100], " -")
	}
	return title
}

func extractUpgradeVersions(in *RunInput) (fromVer, toVer string) {
	if in == nil {
		return "", ""
	}
	if len(in.Changes) > 0 {
		ch := in.Changes[0]
		curVal := strings.TrimSpace(ch.Dependency.CurrentValue)
		newVal := strings.TrimSpace(ch.NewVersion)
		curDig := strings.TrimSpace(ch.Dependency.CurrentDigest)
		newDig := strings.TrimSpace(ch.NewDigest)

		// Strip embedded @sha256:... when comparing version tags.
		curTag := curVal
		if idx := strings.Index(curTag, "@sha256:"); idx >= 0 {
			if curDig == "" {
				curDig = curTag[idx+1:]
			}
			curTag = curTag[:idx]
		}
		newTag := newVal
		if idx := strings.Index(newTag, "@sha256:"); idx >= 0 {
			if newDig == "" {
				newDig = newTag[idx+1:]
			}
			newTag = newTag[:idx]
		}

		isDigestOnly := in.UpdateType == UpdateTypeDigest ||
			((newTag == "" || newTag == curTag) && (curDig != "" || newDig != ""))
		if isDigestOnly {
			fromVer = ShortDigest(curDig)
			toVer = ShortDigest(newDig)
			if fromVer == "" && strings.HasPrefix(strings.ToLower(curVal), "sha256:") {
				fromVer = ShortDigest(curVal)
			}
			if toVer == "" && strings.HasPrefix(strings.ToLower(newVal), "sha256:") {
				toVer = ShortDigest(newVal)
			}
			return sanitizeASCIIInline(fromVer), sanitizeASCIIInline(toVer)
		}

		if strings.HasPrefix(strings.ToLower(curTag), "sha256:") {
			curTag = ShortDigest(curTag)
		}
		if strings.HasPrefix(strings.ToLower(newTag), "sha256:") {
			newTag = ShortDigest(newTag)
		}
		return sanitizeASCIIInline(curTag), sanitizeASCIIInline(newTag)
	}

	// Fallback to parsing "@<version>" from in.Key when Changes is empty.
	normKey := NormalizeUpgradeKey(in.Key)
	if at := strings.LastIndexByte(normKey, '@'); at > 0 && normKey[at-1] != ':' && normKey[at-1] != '/' {
		ver := strings.TrimSpace(normKey[at+1:])
		if strings.HasPrefix(strings.ToLower(ver), "sha256:") {
			ver = ShortDigest(ver)
		}
		return "", sanitizeASCIIInline(ver)
	}
	return "", ""
}

func extractTargetVersionForSlug(in *RunInput) string {
	_, toVer := extractUpgradeVersions(in)
	if toVer == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(toVer), "sha256:") {
		return strings.TrimPrefix(strings.ToLower(toVer), "sha256:")
	}
	return toVer
}

func sanitizeUpgradeSlug(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-.")
}

func sanitizeASCIIInline(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for _, r := range strings.TrimSpace(raw) {
		switch r {
		case '\u2192', '\u279c', '\u2794', '\u27f6', '\u21d2':
			b.WriteString(" to ")
			prevSpace = true
			continue
		case '\u2014', '\u2013', '\u2212':
			b.WriteByte('-')
			prevSpace = false
			continue
		case '\u2026':
			continue
		}
		if r < 0x20 || r > 0x7e {
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}
