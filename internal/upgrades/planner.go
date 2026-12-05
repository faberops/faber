package upgrades

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/store"
)

// SkipReason explains why a candidate update was excluded from planning.
type SkipReason string

const (
	// SkipReasonNoChange indicates current and target version/digest match.
	SkipReasonNoChange SkipReason = "no_change"
	// SkipReasonIgnored indicates the package matched an ignorePatterns regex.
	SkipReasonIgnored SkipReason = "ignored"
	// SkipReasonQuarantined indicates the target version is actively quarantined in UpgradeStore.
	SkipReasonQuarantined SkipReason = "quarantined"
	// SkipReasonOutOfScope indicates the changed file is outside the owning
	// Automation policy allowPaths and can never pass the hard diff gate.
	SkipReasonOutOfScope SkipReason = "out_of_scope_path"
)

// UpgradeKind classifies the structure of a planned upgrade PR.
type UpgradeKind string

const (
	// UpgradeKindSingle represents a single standalone dependency bump.
	UpgradeKindSingle UpgradeKind = "single"
	// UpgradeKindLockstep represents an atomic multi-package lockstep group bump.
	UpgradeKindLockstep UpgradeKind = "lockstep"
	// UpgradeKindSharedOCIAtomic represents a shared Flux OCIRepository bump affecting multiple releases at once.
	UpgradeKindSharedOCIAtomic UpgradeKind = "shared_oci_atomic"
	// UpgradeKindFanOutWave represents one rollout wave (canary, bulk, or protected) of a per-app fan-out bump.
	UpgradeKindFanOutWave UpgradeKind = "fan_out_wave"
)

// FanOutStrategy describes how a multi-release shared chart or image bump is rolled out.
type FanOutStrategy string

const (
	// FanOutStrategyNone indicates no fan-out handling was needed.
	FanOutStrategyNone FanOutStrategy = ""
	// FanOutStrategyAtomicHITL indicates a single shared OCIRepository bump that atomically updates all consumers under HITL.
	FanOutStrategyAtomicHITL FanOutStrategy = "atomic_hitl"
	// FanOutStrategyWaves indicates per-app wave rollout (Wave 1 Canary, Wave 2 Bulk, Wave 3 Protected).
	FanOutStrategyWaves FanOutStrategy = "waves"
)

// UpdateCandidate pairs a scanned Dependency with an available upstream target release.
type UpdateCandidate struct {
	Dependency Dependency
	NewVersion string
	NewDigest  string
	// ReleasePublishedAt is the upstream release timestamp when known (otherwise first_seen_at is used).
	ReleasePublishedAt *time.Time
	// BypassSoak explicitly overrides minimumReleaseAge for urgent CVE or externally exposed updates.
	BypassSoak       bool
	BypassSoakReason string
}

// PlanRequest provides all inputs to PlanUpgrades.
type PlanRequest struct {
	TenantNamespace string
	Repo            string
	Trigger         *faberv1beta1.DependencyScanTrigger
	Store           store.UpgradeStore
	Now             time.Time
	OpenPRCount     int
	Candidates      []UpdateCandidate
	// AutomationName identifies the owning Automation for persisted observation metadata.
	AutomationName string
	// AllowPaths restricts proposed changes to repository path globs. It mirrors the
	// hard diff policy gate allowPaths, so an empty list allows every path.
	AllowPaths []string
	// DenyPaths forbids repository path globs, mirroring the hard diff policy gate.
	DenyPaths []string
}

// SkippedUpdate records a candidate excluded before planning.
type SkippedUpdate struct {
	Candidate UpdateCandidate `json:"candidate"`
	Reason    SkipReason      `json:"reason"`
	Detail    string          `json:"detail,omitempty"`
}

// SoakingUpdate records a candidate still inside its minimumReleaseAge soak window.
type SoakingUpdate struct {
	Candidate   UpdateCandidate `json:"candidate"`
	UpdateType  UpdateType      `json:"updateType"`
	RequiredAge time.Duration   `json:"requiredAge"`
	ObservedAt  time.Time       `json:"observedAt"`
	ReadyAt     time.Time       `json:"readyAt"`
	Remaining   time.Duration   `json:"remaining"`
}

// DeferredGroup records a lockstep group held back until minimumGroupSize members are eligible.
type DeferredGroup struct {
	GroupName        string            `json:"groupName"`
	MinimumGroupSize int32             `json:"minimumGroupSize"`
	EligibleCount    int               `json:"eligibleCount"`
	Members          []UpdateCandidate `json:"members"`
	Reason           string            `json:"reason"`
}

// PlannedUpgrade represents one deterministic PR proposal produced by the planner.
type PlannedUpgrade struct {
	Key              string          `json:"key"`
	Kind             UpgradeKind     `json:"kind"`
	GroupName        string          `json:"groupName,omitempty"`
	PackageName      string          `json:"packageName"`
	UpdateType       UpdateType      `json:"updateType"`
	Changes          []VersionChange `json:"changes"`
	ProtectedPath    bool            `json:"protectedPath,omitempty"`
	RequiresHITL     bool            `json:"requiresHitl,omitempty"`
	FastPathEligible bool            `json:"fastPathEligible,omitempty"`
	SoakBypassed     bool            `json:"soakBypassed,omitempty"`
	BypassSoakReason string          `json:"bypassSoakReason,omitempty"`
	FanOutStrategy   FanOutStrategy  `json:"fanOutStrategy,omitempty"`
	Wave             int             `json:"wave,omitempty"`
	WaveLabel        string          `json:"waveLabel,omitempty"`
	AffectedReleases []string        `json:"affectedReleases,omitempty"`
}

// PlanResult aggregates ready upgrades, soaking queue items, skipped items, and deferred items.
type PlanResult struct {
	Planned               []PlannedUpgrade `json:"planned,omitempty"`
	Soaking               []SoakingUpdate  `json:"soaking,omitempty"`
	Skipped               []SkippedUpdate  `json:"skipped,omitempty"`
	DeferredGroups        []DeferredGroup  `json:"deferredGroups,omitempty"`
	DeferredByConcurrency []PlannedUpgrade `json:"deferredByConcurrency,omitempty"`
}

type eligibleItem struct {
	candidate  UpdateCandidate
	updateType UpdateType
	protected  bool
}

type compiledGroup struct {
	def      faberv1beta1.DependencyGroup
	patterns []*regexp.Regexp
}

// PlanUpgrades deterministically evaluates ignore patterns, version quarantines,
// release-age soak timers, lockstep groups, protected paths, shared-chart fan-out waves,
// and concurrent PR caps without spending any LLM tokens.
func PlanUpgrades(ctx context.Context, req PlanRequest) (*PlanResult, error) {
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	trig := req.Trigger
	if trig == nil {
		trig = &faberv1beta1.DependencyScanTrigger{}
	}

	ignoreRes, err := compileRegexList(trig.IgnorePatterns, "ignorePatterns")
	if err != nil {
		return nil, err
	}
	groups, err := compileGroups(trig.Groups)
	if err != nil {
		return nil, err
	}

	result := &PlanResult{}
	var eligible []eligibleItem

	for _, cand := range req.Candidates {
		dep := cand.Dependency
		// Drop changes the owning Automation is not allowed to make before they
		// become an observation, a plan entry or an AutomationRun. The path scope
		// uses the same matching as the hard diff policy gate.
		if !policy.PathInScope(req.AllowPaths, req.DenyPaths, dep.File) {
			result.Skipped = append(result.Skipped, SkippedUpdate{
				Candidate: cand,
				Reason:    SkipReasonOutOfScope,
				Detail:    "file is outside the automation policy allowPaths",
			})
			continue
		}
		if matchesAnyRegex(ignoreRes, dep.PackageName) {
			result.Skipped = append(result.Skipped, SkippedUpdate{
				Candidate: cand,
				Reason:    SkipReasonIgnored,
				Detail:    "package matched ignorePatterns",
			})
			continue
		}

		updateType := ClassifyUpdate(dep.CurrentValue, dep.CurrentDigest, cand.NewVersion, cand.NewDigest, dep.Versioning)
		if updateType == UpdateTypeNone {
			result.Skipped = append(result.Skipped, SkippedUpdate{
				Candidate: cand,
				Reason:    SkipReasonNoChange,
			})
			continue
		}

		targetVer := strings.TrimSpace(cand.NewVersion)
		if targetVer == "" {
			targetVer = strings.TrimSpace(cand.NewDigest)
		}

		// 1. Check version quarantine (by version and by digest when present).
		if req.Store != nil && strings.TrimSpace(req.TenantNamespace) != "" {
			quarantined, qRec, err := checkCandidateQuarantined(ctx, req.Store, req.TenantNamespace, req.Repo, dep.PackageName, targetVer, cand.NewDigest, now)
			if err != nil {
				return nil, fmt.Errorf("upgrades: check quarantine for %s@%s: %w", dep.PackageName, targetVer, err)
			}
			if quarantined {
				detail := "version quarantined"
				if qRec != nil && qRec.Reason != "" {
					detail = qRec.Reason
				}
				result.Skipped = append(result.Skipped, SkippedUpdate{
					Candidate: cand,
					Reason:    SkipReasonQuarantined,
					Detail:    detail,
				})
				continue
			}
		}

		// 2. Resolve the observation anchor (earliest first_seen_at or upstream release date).
		observedAt := now
		if cand.ReleasePublishedAt != nil && !cand.ReleasePublishedAt.IsZero() {
			observedAt = cand.ReleasePublishedAt.UTC()
		}
		var existing *store.PackageObservation
		if req.Store != nil && strings.TrimSpace(req.TenantNamespace) != "" && strings.TrimSpace(req.Repo) != "" {
			obs, getErr := req.Store.GetPackageObservation(ctx, req.TenantNamespace, req.Repo, string(dep.Manager), dep.PackageName, targetVer)
			if getErr != nil && !errors.Is(getErr, store.ErrNotFound) {
				return nil, fmt.Errorf("upgrades: get observation for %s@%s: %w", dep.PackageName, targetVer, getErr)
			}
			if obs != nil {
				existing = obs
				if obs.ReleasePublishedAt != nil && !obs.ReleasePublishedAt.IsZero() {
					observedAt = obs.ReleasePublishedAt.UTC()
				} else {
					observedAt = obs.FirstSeenAt.UTC()
				}
			}
		}

		// 3. Enforce minimumReleaseAge soak timer (unless explicitly bypassed for CVE/external exposure).
		requiredAge := trig.MinimumReleaseAge.EffectiveForUpdateType(string(updateType))
		var readyAt *time.Time
		if !cand.BypassSoak {
			deadline := observedAt.Add(requiredAge)
			readyAt = &deadline
		}

		// 4. Persist the observation with the resolved soak deadline so an entry
		// never claims to be ready without a known soakReadyAt.
		if req.Store != nil && strings.TrimSpace(req.TenantNamespace) != "" && strings.TrimSpace(req.Repo) != "" {
			if _, obsErr := req.Store.RecordPackageObservation(ctx, &store.PackageObservation{
				TenantNamespace:    req.TenantNamespace,
				Repo:               req.Repo,
				Manager:            string(dep.Manager),
				PackageName:        dep.PackageName,
				Version:            targetVer,
				Digest:             strings.TrimSpace(cand.NewDigest),
				FirstSeenAt:        now,
				ReleasePublishedAt: cand.ReleasePublishedAt,
				UpdatedAt:          now,
				Metadata:           observationMetadata(existing, req.AutomationName, dep.CurrentValue, updateType, cand, readyAt),
			}); obsErr != nil {
				return nil, fmt.Errorf("upgrades: record observation for %s@%s: %w", dep.PackageName, targetVer, obsErr)
			}
		}

		if requiredAge > 0 && !cand.BypassSoak {
			deadline := observedAt.Add(requiredAge)
			if now.Before(deadline) {
				result.Soaking = append(result.Soaking, SoakingUpdate{
					Candidate:   cand,
					UpdateType:  updateType,
					RequiredAge: requiredAge,
					ObservedAt:  observedAt,
					ReadyAt:     deadline,
					Remaining:   deadline.Sub(now),
				})
				continue
			}
		}

		protected := matchesAnyGlob(trig.ProtectedPaths, dep.File)
		eligible = append(eligible, eligibleItem{
			candidate:  cand,
			updateType: updateType,
			protected:  protected,
		})
	}

	// 5. Partition eligible updates into lockstep groups vs ungrouped updates.
	grouped := make(map[string][]eligibleItem)
	groupOrder := make(map[string]compiledGroup)
	var ungrouped []eligibleItem

	for _, item := range eligible {
		if g, matched := matchDependencyGroup(groups, item.candidate.Dependency.PackageName); matched {
			grouped[g.def.Name] = append(grouped[g.def.Name], item)
			groupOrder[g.def.Name] = g
			continue
		}
		ungrouped = append(ungrouped, item)
	}

	var allProposals []PlannedUpgrade

	// Emit lockstep groups or defer groups below minimumGroupSize.
	groupNames := make([]string, 0, len(grouped))
	for name := range grouped {
		groupNames = append(groupNames, name)
	}
	sort.Strings(groupNames)

	for _, name := range groupNames {
		items := grouped[name]
		g := groupOrder[name]
		minSize := g.def.EffectiveMinimumGroupSize()

		uniquePkgs := make(map[string]struct{}, len(items))
		for _, it := range items {
			uniquePkgs[it.candidate.Dependency.PackageName] = struct{}{}
		}
		if minSize > 0 && len(uniquePkgs) < int(minSize) {
			members := make([]UpdateCandidate, len(items))
			for i, it := range items {
				members[i] = it.candidate
			}
			result.DeferredGroups = append(result.DeferredGroups, DeferredGroup{
				GroupName:        name,
				MinimumGroupSize: minSize,
				EligibleCount:    len(uniquePkgs),
				Members:          members,
				Reason:           "below_minimum_group_size",
			})
			continue
		}
		allProposals = append(allProposals, buildLockstepUpgrade(name, items))
	}

	// 6. Evaluate shared-chart / shared-OCI fan-out vs standalone updates on ungrouped items.
	fanOutThreshold := int(trig.EffectiveFanOutThreshold())
	canaryCount := int(trig.EffectiveCanaryCount())

	// Group ungrouped items by (PackageName, targetVersion) to detect per-app fan-out.
	byPkgVer := make(map[string][]eligibleItem)
	for _, item := range ungrouped {
		target := item.candidate.NewVersion
		if target == "" {
			target = item.candidate.NewDigest
		}
		key := item.candidate.Dependency.PackageName + "@" + target
		byPkgVer[key] = append(byPkgVer[key], item)
	}
	pkgVerKeys := make([]string, 0, len(byPkgVer))
	for k := range byPkgVer {
		pkgVerKeys = append(pkgVerKeys, k)
	}
	sort.Strings(pkgVerKeys)

	for _, pvKey := range pkgVerKeys {
		items := byPkgVer[pvKey]
		sort.Slice(items, func(i, j int) bool {
			if items[i].candidate.Dependency.File != items[j].candidate.Dependency.File {
				return items[i].candidate.Dependency.File < items[j].candidate.Dependency.File
			}
			return items[i].candidate.Dependency.Line < items[j].candidate.Dependency.Line
		})

		// Case A: Single Flux OCIRepository shared by >= fanOutThreshold HelmReleases -> Atomic HITL.
		if len(items) == 1 &&
			items[0].candidate.Dependency.Manager == faberv1beta1.DependencyManagerFluxOCI &&
			fanOutThreshold > 0 &&
			len(items[0].candidate.Dependency.AffectedReleases) >= fanOutThreshold {
			allProposals = append(allProposals, buildSharedOCIAtomicUpgrade(items[0]))
			continue
		}

		// Case B: Multiple independent files/apps bumping the same package/chart -> Canary / Bulk / Protected waves.
		if fanOutThreshold > 0 && len(items) >= fanOutThreshold {
			allProposals = append(allProposals, buildFanOutWaves(pvKey, items, canaryCount)...)
			continue
		}

		// Standard standalone upgrades.
		for _, item := range items {
			allProposals = append(allProposals, buildSingleUpgrade(item))
		}
	}

	// 7. Deterministic priority sort and MaxConcurrentPRs enforcement.
	sort.Slice(allProposals, func(i, j int) bool {
		a, b := allProposals[i], allProposals[j]
		if a.SoakBypassed != b.SoakBypassed {
			return a.SoakBypassed
		}
		wa, wb := effectiveSortWave(a), effectiveSortWave(b)
		if wa != wb {
			return wa < wb
		}
		ra, rb := updateTypeRank(a.UpdateType), updateTypeRank(b.UpdateType)
		if ra != rb {
			return ra < rb
		}
		return a.Key < b.Key
	})

	maxPRs := int(trig.EffectiveMaxConcurrentPRs())
	if maxPRs > 0 {
		slots := max(0, maxPRs-max(0, req.OpenPRCount))
		if len(allProposals) > slots {
			result.Planned = allProposals[:slots]
			result.DeferredByConcurrency = allProposals[slots:]
			return result, nil
		}
	}
	result.Planned = allProposals
	return result, nil
}

// observationMetadata merges the scan metadata of an existing observation with the
// planner outcome so a persisted observation always carries the current version,
// the update type and the resolved soak deadline.
func observationMetadata(
	existing *store.PackageObservation,
	automationName, currentVersion string,
	updateType UpdateType,
	cand UpdateCandidate,
	readyAt *time.Time,
) *store.PackageObservationMetadata {
	meta := &store.PackageObservationMetadata{}
	if existing != nil && existing.Metadata != nil {
		*meta = *existing.Metadata
		meta.ActiveCVEs = append([]string(nil), existing.Metadata.ActiveCVEs...)
	}
	if trimmed := strings.TrimSpace(automationName); trimmed != "" {
		meta.AutomationName = trimmed
	}
	if trimmed := strings.TrimSpace(currentVersion); trimmed != "" {
		meta.CurrentVersion = trimmed
	}
	if updateType != UpdateTypeNone {
		meta.UpdateType = string(updateType)
	}
	meta.SoakReadyAt = nil
	if readyAt != nil && !readyAt.IsZero() {
		t := readyAt.UTC()
		meta.SoakReadyAt = &t
	}
	meta.BypassSoak = cand.BypassSoak
	meta.BypassSoakReason = strings.TrimSpace(cand.BypassSoakReason)
	return meta
}

func checkCandidateQuarantined(
	ctx context.Context,
	st store.UpgradeStore,
	tenant, repo, pkg, targetVer, newDigest string,
	now time.Time,
) (bool, *store.VersionQuarantine, error) {
	if targetVer != "" {
		ok, q, err := st.IsVersionQuarantined(ctx, tenant, repo, pkg, targetVer, now)
		if err != nil || ok {
			return ok, q, err
		}
	}
	if newDigest != "" && newDigest != targetVer {
		return st.IsVersionQuarantined(ctx, tenant, repo, pkg, newDigest, now)
	}
	return false, nil, nil
}

func buildSingleUpgrade(item eligibleItem) PlannedUpgrade {
	dep := item.candidate.Dependency
	target := item.candidate.NewVersion
	if target == "" {
		target = item.candidate.NewDigest
	}
	fastPath := isFastPathEligible(item.updateType, item.protected, false)
	return PlannedUpgrade{
		Key:              fmt.Sprintf("%s:%s@%s", dep.File, dep.PackageName, target),
		Kind:             UpgradeKindSingle,
		PackageName:      dep.PackageName,
		UpdateType:       item.updateType,
		Changes:          []VersionChange{{Dependency: dep, NewVersion: item.candidate.NewVersion, NewDigest: item.candidate.NewDigest}},
		ProtectedPath:    item.protected,
		RequiresHITL:     item.protected || item.updateType == UpdateTypeMajor,
		FastPathEligible: fastPath,
		SoakBypassed:     item.candidate.BypassSoak,
		BypassSoakReason: item.candidate.BypassSoakReason,
	}
}

func buildSharedOCIAtomicUpgrade(item eligibleItem) PlannedUpgrade {
	dep := item.candidate.Dependency
	target := item.candidate.NewVersion
	if target == "" {
		target = item.candidate.NewDigest
	}
	return PlannedUpgrade{
		Key:              fmt.Sprintf("shared-oci:%s@%s", dep.PackageName, target),
		Kind:             UpgradeKindSharedOCIAtomic,
		PackageName:      dep.PackageName,
		UpdateType:       item.updateType,
		Changes:          []VersionChange{{Dependency: dep, NewVersion: item.candidate.NewVersion, NewDigest: item.candidate.NewDigest}},
		ProtectedPath:    item.protected,
		RequiresHITL:     true,
		FastPathEligible: false,
		SoakBypassed:     item.candidate.BypassSoak,
		BypassSoakReason: item.candidate.BypassSoakReason,
		FanOutStrategy:   FanOutStrategyAtomicHITL,
		AffectedReleases: append([]string(nil), dep.AffectedReleases...),
	}
}

func buildLockstepUpgrade(groupName string, items []eligibleItem) PlannedUpgrade {
	sort.Slice(items, func(i, j int) bool {
		if items[i].candidate.Dependency.File != items[j].candidate.Dependency.File {
			return items[i].candidate.Dependency.File < items[j].candidate.Dependency.File
		}
		return items[i].candidate.Dependency.Line < items[j].candidate.Dependency.Line
	})
	changes := make([]VersionChange, 0, len(items))
	maxType := UpdateTypeDigest
	anyProtected := false
	anyBypassed := false
	bypassReason := ""
	for _, it := range items {
		changes = append(changes, VersionChange{
			Dependency: it.candidate.Dependency,
			NewVersion: it.candidate.NewVersion,
			NewDigest:  it.candidate.NewDigest,
		})
		if updateTypeRank(it.updateType) > updateTypeRank(maxType) {
			maxType = it.updateType
		}
		if it.protected {
			anyProtected = true
		}
		if it.candidate.BypassSoak {
			anyBypassed = true
			if bypassReason == "" {
				bypassReason = it.candidate.BypassSoakReason
			}
		}
	}
	return PlannedUpgrade{
		Key:              "group:" + groupName,
		Kind:             UpgradeKindLockstep,
		GroupName:        groupName,
		PackageName:      groupName,
		UpdateType:       maxType,
		Changes:          changes,
		ProtectedPath:    anyProtected,
		RequiresHITL:     anyProtected || maxType == UpdateTypeMajor,
		FastPathEligible: isFastPathEligible(maxType, anyProtected, false),
		SoakBypassed:     anyBypassed,
		BypassSoakReason: bypassReason,
	}
}

func buildFanOutWaves(pvKey string, items []eligibleItem, canaryCount int) []PlannedUpgrade {
	var regular, protected []eligibleItem
	for _, it := range items {
		if it.protected {
			protected = append(protected, it)
		} else {
			regular = append(regular, it)
		}
	}

	var waves []PlannedUpgrade
	pkgName := items[0].candidate.Dependency.PackageName
	ut := items[0].updateType

	makeWave := func(waveNum int, label string, subset []eligibleItem, isProtected bool) PlannedUpgrade {
		changes := make([]VersionChange, 0, len(subset))
		releases := make([]string, 0, len(subset))
		anyBypassed := false
		bypassReason := ""
		for _, it := range subset {
			changes = append(changes, VersionChange{
				Dependency: it.candidate.Dependency,
				NewVersion: it.candidate.NewVersion,
				NewDigest:  it.candidate.NewDigest,
			})
			rel := it.candidate.Dependency.WorkloadName
			if rel == "" {
				rel = it.candidate.Dependency.File
			}
			releases = append(releases, rel)
			if it.candidate.BypassSoak {
				anyBypassed = true
				if bypassReason == "" {
					bypassReason = it.candidate.BypassSoakReason
				}
			}
		}
		return PlannedUpgrade{
			Key:              fmt.Sprintf("wave%d-%s:%s", waveNum, label, pvKey),
			Kind:             UpgradeKindFanOutWave,
			PackageName:      pkgName,
			UpdateType:       ut,
			Changes:          changes,
			ProtectedPath:    isProtected,
			RequiresHITL:     isProtected || ut == UpdateTypeMajor,
			FastPathEligible: isFastPathEligible(ut, isProtected, false),
			SoakBypassed:     anyBypassed,
			BypassSoakReason: bypassReason,
			FanOutStrategy:   FanOutStrategyWaves,
			Wave:             waveNum,
			WaveLabel:        label,
			AffectedReleases: releases,
		}
	}

	if len(regular) > 0 {
		switch {
		case canaryCount > 0 && canaryCount < len(regular):
			waves = append(waves, makeWave(1, "canary", regular[:canaryCount], false))
			waves = append(waves, makeWave(2, "bulk", regular[canaryCount:], false))
		case canaryCount >= len(regular):
			waves = append(waves, makeWave(1, "canary", regular, false))
		default:
			waves = append(waves, makeWave(2, "bulk", regular, false))
		}
	}
	if len(protected) > 0 {
		waves = append(waves, makeWave(3, "protected", protected, true))
	}
	return waves
}

func isFastPathEligible(ut UpdateType, protected, sharedAtomic bool) bool {
	if protected || sharedAtomic {
		return false
	}
	return ut == UpdateTypeDigest || ut == UpdateTypePatch
}

func effectiveSortWave(p PlannedUpgrade) int {
	if p.Wave > 0 {
		return p.Wave
	}
	return 1
}

func updateTypeRank(ut UpdateType) int {
	switch ut {
	case UpdateTypeDigest:
		return 1
	case UpdateTypePatch:
		return 2
	case UpdateTypeMinor:
		return 3
	case UpdateTypeMajor:
		return 4
	default:
		return 5
	}
}

func compileRegexList(patterns []string, field string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		re, err := regexp.Compile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("upgrades: invalid %s regex %q: %w", field, trimmed, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func compileGroups(defs []faberv1beta1.DependencyGroup) ([]compiledGroup, error) {
	out := make([]compiledGroup, 0, len(defs))
	for _, d := range defs {
		if strings.TrimSpace(d.Name) == "" {
			return nil, errors.New("upgrades: dependency group name is required")
		}
		res, err := compileRegexList(d.Patterns, "groups["+d.Name+"].patterns")
		if err != nil {
			return nil, err
		}
		out = append(out, compiledGroup{def: d, patterns: res})
	}
	return out, nil
}

func matchDependencyGroup(groups []compiledGroup, pkg string) (compiledGroup, bool) {
	for _, g := range groups {
		for _, m := range g.def.MatchPackages {
			if m == pkg {
				return g, true
			}
			if ok, err := doublestar.Match(m, pkg); err == nil && ok {
				return g, true
			}
		}
		if matchesAnyRegex(g.patterns, pkg) {
			return g, true
		}
	}
	return compiledGroup{}, false
}

func matchesAnyRegex(res []*regexp.Regexp, value string) bool {
	for _, re := range res {
		if re.MatchString(value) {
			return true
		}
	}
	return false
}

func matchesAnyGlob(globs []string, path string) bool {
	for _, g := range globs {
		if ok, err := doublestar.Match(g, path); err == nil && ok {
			return true
		}
	}
	return false
}
