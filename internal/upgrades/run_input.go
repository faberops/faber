package upgrades

import (
	"encoding/json"
	"fmt"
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

// BranchDedupeKey returns the package-scoped dedupe key used for deterministic
// PR branch naming on upgrade runs so newer versions of the same package update
// an open PR in place instead of opening a duplicate conflicting PR.
func BranchDedupeKey(in *RunInput, fallback string) string {
	if in != nil {
		if slot := PackageSlotKey(in.Key); slot != "" {
			return "upgrade/" + slot
		}
	}
	return fallback
}
