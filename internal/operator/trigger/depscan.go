package trigger

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/ocitool"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
	"github.com/faberops/faber/internal/upgrades/datasource"
)

// TriggerSourceDependencyScan identifies AutomationRuns created by DependencyScanPoller.
const TriggerSourceDependencyScan = "dependency_scan"

const (
	defaultDependencyScanTimeout = 2 * time.Minute
	defaultFailedUpgradeCooldown = 6 * time.Hour
)

// errUnsupportedDatasource signals an optional or unconfigured datasource that
// dependencyScan should skip cleanly at Debug level without failing the scan.
var errUnsupportedDatasource = errors.New("trigger: unsupported upgrade datasource")

// RepoFileTreeReader reads repository files read-only at ref (default branch when empty).
// Injectable for offline unit and integration testing.
type RepoFileTreeReader interface {
	ReadRepoFiles(ctx context.Context, repo *faberv1beta1.Repository, ref string) (map[string][]byte, error)
}

// RepoFileTreeReaderFunc adapts a function to RepoFileTreeReader.
type RepoFileTreeReaderFunc func(ctx context.Context, repo *faberv1beta1.Repository, ref string) (map[string][]byte, error)

// ReadRepoFiles invokes f.
func (f RepoFileTreeReaderFunc) ReadRepoFiles(ctx context.Context, repo *faberv1beta1.Repository, ref string) (map[string][]byte, error) {
	return f(ctx, repo, ref)
}

// DatasourceResolution holds upstream release candidates and optional digest resolution
// returned by DatasourceResolver for one scanned dependency.
type DatasourceResolution struct {
	Releases     []datasource.Release
	LatestDigest string
	SourceURL    string
}

// DatasourceResolver queries upstream oci and datasource Connectors for a scanned dependency.
// Injectable for offline unit and integration testing.
type DatasourceResolver interface {
	Resolve(ctx context.Context, namespace string, auto *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error)
}

// DatasourceResolverFunc adapts a function to DatasourceResolver.
type DatasourceResolverFunc func(ctx context.Context, namespace string, auto *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error)

// Resolve invokes f.
func (f DatasourceResolverFunc) Resolve(ctx context.Context, namespace string, auto *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error) {
	return f(ctx, namespace, auto, dep)
}

// PreflightDeferredCandidate records a candidate skipped during $0 cluster-aware pre-flight.
type PreflightDeferredCandidate struct {
	Dependency upgrades.Dependency       `json:"dependency"`
	NewVersion string                    `json:"newVersion,omitempty"`
	NewDigest  string                    `json:"newDigest,omitempty"`
	Signals    upgrades.PreflightSignals `json:"signals"`
}

// PackageScanSnapshot captures the latest pre-flight and soak status for one observed package.
type PackageScanSnapshot struct {
	TenantNamespace string                    `json:"tenantNamespace"`
	AutomationName  string                    `json:"automationName"`
	Repo            string                    `json:"repo"`
	Manager         string                    `json:"manager"`
	PackageName     string                    `json:"packageName"`
	CurrentVersion  string                    `json:"currentVersion,omitempty"`
	TargetVersion   string                    `json:"targetVersion,omitempty"`
	UpdateType      upgrades.UpdateType       `json:"updateType,omitempty"`
	SoakRequired    time.Duration             `json:"soakRequired,omitempty"`
	SoakRemaining   time.Duration             `json:"soakRemaining,omitempty"`
	ReadyAt         *time.Time                `json:"readyAt,omitempty"`
	Preflight       upgrades.PreflightSignals `json:"preflight"`
	ScannedAt       time.Time                 `json:"scannedAt"`
}

// UpgradeConcurrencyHold reports work held back by the cap in one trigger's latest scan.
type UpgradeConcurrencyHold struct {
	TenantNamespace string    `json:"tenantNamespace"`
	AutomationName  string    `json:"automationName"`
	TriggerName     string    `json:"triggerName"`
	Repo            string    `json:"repo"`
	OpenPRs         int       `json:"openPrs"`
	Cap             int       `json:"cap"`
	Held            int       `json:"held"`
	ScannedAt       time.Time `json:"scannedAt"`
}

// DependencyScanResult summarizes one completed ScanOnce execution.
type DependencyScanResult struct {
	Repo              string                       `json:"repo"`
	ScannedFiles      int                          `json:"scannedFiles"`
	ExtractedDeps     int                          `json:"extractedDeps"`
	CandidatesFound   int                          `json:"candidatesFound"`
	OutOfScopeSkipped int                          `json:"outOfScopeSkipped,omitempty"`
	PreflightDeferred []PreflightDeferredCandidate `json:"preflightDeferred,omitempty"`
	Plan              *upgrades.PlanResult         `json:"plan,omitempty"`
	CreatedRuns       []string                     `json:"createdRuns,omitempty"`
	ScannedAt         time.Time                    `json:"scannedAt"`
}

// DependencyScanPollerConfig configures DependencyScanPoller.
type DependencyScanPollerConfig struct {
	K8sClient                      client.Client
	APIReader                      client.Reader
	PreflightReader                client.Reader
	QueueGate                      *PolicyQueueGate
	Store                          store.Store
	RunStore                       store.RunStore
	CursorStore                    store.TriggerCursorStore
	UpgradeStore                   store.UpgradeStore
	Metrics                        *observability.Metrics
	Audit                          *observability.AuditLogger
	CEL                            *CELEvaluator
	Correlator                     EventCorrelator
	ForgeFactory                   forge.Factory
	RepoFileReader                 RepoFileTreeReader
	DatasourceResolver             DatasourceResolver
	FailedUpgradeCooldown          time.Duration
	HTTPClient                     *http.Client
	AllowPrivateNetworksForTesting bool
	Logger                         *slog.Logger
	Now                            func() time.Time
}

type depScanTriggerEntry struct {
	triggerName string
	spec        *faberv1beta1.DependencyScanTrigger
}

type depScanAutomationState struct {
	namespace      string
	automationName string
	entries        []depScanTriggerEntry
	cancel         context.CancelFunc
	wg             sync.WaitGroup
}

// DependencyScanPoller periodically scans repositories bound to Automations whose
// Playbook declares triggers[].dependencyScan, resolves upstream versions at $0
// with ETag caching, evaluates live cluster-aware pre-flight health and priority
// signals, plans deterministic soak/lockstep/fan-out upgrades, and creates
// deduplicated AutomationRuns.
type DependencyScanPoller struct {
	emitter               *triggerRunEmitter
	preflightReader       client.Reader
	fullStore             store.Store
	cursorStore           store.TriggerCursorStore
	upgradeStore          store.UpgradeStore
	forgeFactory          forge.Factory
	repoFileReader        RepoFileTreeReader
	dsResolver            DatasourceResolver
	failedUpgradeCooldown time.Duration
	httpClient            *http.Client
	allowPrivate          bool
	logger                *slog.Logger
	now                   func() time.Time

	mu          sync.Mutex
	runCtx      context.Context
	started     bool
	automations map[string]*depScanAutomationState

	snapMu           sync.RWMutex
	snapshots        map[string]PackageScanSnapshot
	concurrencyHolds map[string]UpgradeConcurrencyHold
}

var _ manager.LeaderElectionRunnable = (*DependencyScanPoller)(nil)

// NeedLeaderElection returns true so only the elected leader polls upstream
// datasources and creates upgrade AutomationRuns in HA deployments.
func (*DependencyScanPoller) NeedLeaderElection() bool {
	return true
}

// NewDependencyScanPoller constructs a DependencyScanPoller.
func NewDependencyScanPoller(cfg DependencyScanPollerConfig) (*DependencyScanPoller, error) {
	runStore := cfg.RunStore
	if runStore == nil && cfg.Store != nil {
		runStore = cfg.Store
	}
	cursorStore := cfg.CursorStore
	if cursorStore == nil && cfg.Store != nil {
		cursorStore = cfg.Store
	}
	upgradeStore := cfg.UpgradeStore
	if upgradeStore == nil && cfg.Store != nil {
		upgradeStore = cfg.Store
	}

	emitter, err := newTriggerRunEmitter(
		cfg.K8sClient, cfg.APIReader, cfg.QueueGate, runStore,
		cfg.Metrics, cfg.Audit, cfg.CEL, cfg.Logger, cfg.Now, cfg.Correlator,
	)
	if err != nil {
		return nil, err
	}

	preflightReader := cfg.PreflightReader
	if preflightReader == nil {
		if cfg.APIReader != nil {
			preflightReader = cfg.APIReader
		} else {
			preflightReader = cfg.K8sClient
		}
	}

	failedCooldown := cfg.FailedUpgradeCooldown
	if failedCooldown <= 0 {
		failedCooldown = defaultFailedUpgradeCooldown
	}

	p := &DependencyScanPoller{
		emitter:               emitter,
		preflightReader:       preflightReader,
		fullStore:             cfg.Store,
		cursorStore:           cursorStore,
		upgradeStore:          upgradeStore,
		forgeFactory:          cfg.ForgeFactory,
		repoFileReader:        cfg.RepoFileReader,
		failedUpgradeCooldown: failedCooldown,
		dsResolver:            cfg.DatasourceResolver,
		httpClient:            cfg.HTTPClient,
		allowPrivate:          cfg.AllowPrivateNetworksForTesting,
		logger:                emitter.logger,
		now:                   emitter.now,
		automations:           make(map[string]*depScanAutomationState),
		snapshots:             make(map[string]PackageScanSnapshot),
		concurrencyHolds:      make(map[string]UpgradeConcurrencyHold),
	}
	return p, nil
}

// Start runs all synced dependencyScan polling loops until ctx is cancelled.
func (p *DependencyScanPoller) Start(ctx context.Context) error {
	p.mu.Lock()
	p.runCtx = ctx
	p.started = true
	for _, st := range p.automations {
		p.startAutomationLocked(ctx, st)
	}
	p.mu.Unlock()

	<-ctx.Done()

	p.mu.Lock()
	states := make([]*depScanAutomationState, 0, len(p.automations))
	for _, st := range p.automations {
		if st.cancel != nil {
			st.cancel()
		}
		states = append(states, st)
	}
	p.mu.Unlock()

	for _, st := range states {
		st.wg.Wait()
	}
	return nil
}

// SyncAutomation resolves dependencyScan triggers for auto and reconciles its polling loops.
func (p *DependencyScanPoller) SyncAutomation(ctx context.Context, auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) error {
	if auto == nil {
		return nil
	}
	resolved, err := ResolveAutomationObject(ctx, p.emitter.k8sClient, auto, pb)
	if err != nil {
		return err
	}
	if auto.Spec.Suspended || resolved.Playbook == nil {
		p.RemoveAutomation(auto.Namespace, auto.Name)
		return nil
	}

	var entries []depScanTriggerEntry
	for idx, trig := range resolved.Playbook.Spec.Triggers {
		if trig.DependencyScan == nil {
			continue
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("depscan-%d", idx)
		}
		entries = append(entries, depScanTriggerEntry{
			triggerName: trigName,
			spec:        trig.DependencyScan.DeepCopy(),
		})
	}

	p.replaceAutomationEntries(auto.Namespace, auto.Name, entries)
	return nil
}

// RemoveAutomation stops all dependencyScan pollers owned by namespace/name.
func (p *DependencyScanPoller) RemoveAutomation(namespace, name string) {
	key := namespace + "/" + name
	p.mu.Lock()
	prev := p.automations[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(p.automations, key)
	p.clearUpgradeConcurrencyHolds(namespace, name)
	p.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

func (p *DependencyScanPoller) replaceAutomationEntries(namespace, automationName string, entries []depScanTriggerEntry) {
	key := namespace + "/" + automationName

	p.mu.Lock()
	prev := p.automations[key]
	if prev != nil && reflect.DeepEqual(prev.entries, entries) {
		p.mu.Unlock()
		return
	}
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(p.automations, key)
	p.clearUpgradeConcurrencyHolds(namespace, automationName)

	var next *depScanAutomationState
	if len(entries) > 0 {
		next = &depScanAutomationState{
			namespace:      namespace,
			automationName: automationName,
			entries:        entries,
		}
		p.automations[key] = next
		if p.started && p.runCtx != nil {
			p.startAutomationLocked(p.runCtx, next)
		}
	}
	p.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

func (p *DependencyScanPoller) startAutomationLocked(baseCtx context.Context, st *depScanAutomationState) {
	if st == nil || len(st.entries) == 0 || baseCtx == nil {
		return
	}
	ctx, cancel := context.WithCancel(baseCtx)
	st.cancel = cancel
	for _, entry := range st.entries {
		ent := entry
		st.wg.Add(1)
		go func() {
			defer st.wg.Done()
			p.pollLoop(ctx, st.namespace, st.automationName, ent)
		}()
	}
}

func (p *DependencyScanPoller) pollLoop(ctx context.Context, namespace, automationName string, entry depScanTriggerEntry) {
	interval := entry.spec.EffectiveInterval()
	if interval <= 0 {
		interval = faberv1beta1.DefaultDependencyScanInterval
	}

	runScan := func() {
		scanTimeout := min(max(defaultDependencyScanTimeout, interval/2), 10*time.Minute)
		scanCtx, cancel := context.WithTimeout(ctx, scanTimeout)
		_, err := p.ScanOnce(scanCtx, namespace, automationName, entry.triggerName, entry.spec)
		cancel()
		if err != nil && ctx.Err() == nil {
			p.logger.Warn("dependencyScan failed",
				slog.String("automation", automationName),
				slog.String("trigger", entry.triggerName),
				slog.Any("error", err),
			)
		}
	}

	firstDelay := p.initialScanDelay(ctx, namespace, automationName, entry.triggerName, interval)
	if firstDelay > 0 {
		timer := time.NewTimer(firstDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	} else if ctx.Err() != nil {
		return
	}
	runScan()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runScan()
		}
	}
}

func (p *DependencyScanPoller) initialScanDelay(ctx context.Context, namespace, automationName, triggerName string, interval time.Duration) time.Duration {
	if p.cursorStore == nil {
		return interval
	}
	cur, err := p.cursorStore.GetTriggerCursor(ctx, DependencyScanCursorStorageKey(namespace, automationName, triggerName))
	if err != nil || cur == nil || cur.UpdatedAt.IsZero() {
		return interval
	}
	now := p.now().UTC()
	elapsed := now.Sub(cur.UpdatedAt.UTC())
	if elapsed < 0 {
		return interval
	}
	if elapsed >= interval {
		return 0
	}
	return interval - elapsed
}

// DependencyScanCursorStorageKey returns the deterministic store.TriggerCursor key
// for an Automation's dependencyScan trigger.
func DependencyScanCursorStorageKey(namespace, automationName, triggerName string) string {
	return fmt.Sprintf("depscan:%s/%s/%s", strings.TrimSpace(namespace), strings.TrimSpace(automationName), strings.TrimSpace(triggerName))
}

// PackageHealthSnapshots returns the latest scanned pre-flight and soak snapshots
// for the specified tenant namespace (or all namespaces when empty).
func (p *DependencyScanPoller) PackageHealthSnapshots(namespace string) []PackageScanSnapshot {
	p.snapMu.RLock()
	defer p.snapMu.RUnlock()
	ns := strings.TrimSpace(namespace)
	out := make([]PackageScanSnapshot, 0, len(p.snapshots))
	for _, snap := range p.snapshots {
		if ns != "" && snap.TenantNamespace != ns {
			continue
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].PackageName < out[j].PackageName
	})
	return out
}

// UpgradeConcurrencyHolds returns the latest cap holds visible in the tenant namespace.
func (p *DependencyScanPoller) UpgradeConcurrencyHolds(namespace string) []UpgradeConcurrencyHold {
	p.snapMu.RLock()
	defer p.snapMu.RUnlock()
	keys := make([]string, 0, len(p.concurrencyHolds))
	for key, hold := range p.concurrencyHolds {
		if namespace == "" || hold.TenantNamespace == namespace {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := make([]UpgradeConcurrencyHold, 0, len(keys))
	for _, key := range keys {
		out = append(out, p.concurrencyHolds[key])
	}
	return out
}

func (p *DependencyScanPoller) clearUpgradeConcurrencyHolds(namespace, automationName string) {
	p.snapMu.Lock()
	defer p.snapMu.Unlock()
	for key, hold := range p.concurrencyHolds {
		if hold.TenantNamespace == namespace && hold.AutomationName == automationName {
			delete(p.concurrencyHolds, key)
		}
	}
}

func (p *DependencyScanPoller) recordUpgradeConcurrencyHold(ctx context.Context, hold UpgradeConcurrencyHold) {
	p.snapMu.Lock()
	defer p.snapMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	key := DependencyScanCursorStorageKey(hold.TenantNamespace, hold.AutomationName, hold.TriggerName)
	if hold.Held == 0 {
		delete(p.concurrencyHolds, key)
		return
	}
	p.concurrencyHolds[key] = hold
}

// ScanOnce runs one full deterministic $0 dependency scan, upstream version resolution,
// observation recording, cluster-aware pre-flight evaluation, upgrade planning, and
// deduplicated AutomationRun creation for namespace/automationName.
func (p *DependencyScanPoller) ScanOnce(
	ctx context.Context,
	namespace, automationName, triggerName string,
	spec *faberv1beta1.DependencyScanTrigger,
) (*DependencyScanResult, error) {
	resolved, err := ResolveAutomation(ctx, p.emitter.k8sClient, namespace, automationName)
	if err != nil {
		return nil, err
	}
	auto := resolved.Automation
	if auto.Spec.Suspended {
		return &DependencyScanResult{ScannedAt: p.now().UTC()}, nil
	}
	if spec == nil {
		spec = findDependencyScanTrigger(resolved.Playbook, triggerName)
	}
	if spec == nil {
		return nil, fmt.Errorf("trigger: automation %s/%s has no dependencyScan trigger %q", namespace, automationName, triggerName)
	}

	repo, err := p.resolvePrimaryRepository(ctx, auto)
	if err != nil {
		return nil, err
	}
	repoSlug := canonicalRepoSlug(repo)

	files, err := p.readRepoFiles(ctx, repo, repo.Spec.EffectiveForge().DefaultBranch)
	if err != nil {
		return nil, fmt.Errorf("trigger: dependencyScan read repo %s: %w", repoSlug, err)
	}

	deps, err := upgrades.ExtractRepository(files, upgrades.ScanOptions{
		Managers: spec.Managers,
	})
	if err != nil {
		return nil, fmt.Errorf("trigger: dependencyScan extract %s: %w", repoSlug, err)
	}

	now := p.now().UTC()
	preflightSnap := CollectClusterPreflightSnapshot(ctx, p.preflightReader, resolved.Namespaces)

	// Effective path scope of the owning Automation. The scanner must never
	// propose a change the hard diff policy gate would reject, so the scope is
	// resolved with the same helpers the gate uses.
	allowPaths := policy.EffectiveAllowPatterns(repo, policy.BlastRadiusForActions(resolved.Playbook.Spec.Actions))
	denyPaths := policy.EffectiveDenyPatterns(repo)
	if auto.Spec.Trust == faberv1beta1.TrustLevelObserve {
		denyPaths = nil
	}

	res := &DependencyScanResult{
		Repo:          repoSlug,
		ScannedFiles:  len(files),
		ExtractedDeps: len(deps),
		ScannedAt:     now,
	}

	// Deduplicate upstream datasource queries and OCI target digest lookups within one scan pass.
	dsCache := make(map[string]DatasourceResolution)
	targetDigestCache := make(map[string]string)
	activeObsKeys := make(map[string]struct{})
	failedLookupPkgs := make(map[string]struct{})
	var (
		candidates      []upgrades.UpdateCandidate
		preflightByCand = make(map[string]upgrades.PreflightSignals)
		sourceByCand    = make(map[string]string)
	)

	for _, dep := range deps {
		// Drop dependencies whose file is outside the effective allowPaths of the
		// owning Automation before they become an observation or an AutomationRun.
		if !policy.PathInScope(allowPaths, denyPaths, dep.File) {
			res.OutOfScopeSkipped++
			p.logger.Debug("dependencyScan skipping dependency outside policy allowPaths",
				slog.String("automation", automationName),
				slog.String("package", dep.PackageName),
				slog.String("file", dep.File),
			)
			if p.emitter.metrics != nil {
				p.emitter.metrics.IncTriggerDropped(automationName, observability.TriggerDropReasonOutOfScopePath)
			}
			continue
		}
		normDS := upgrades.NormalizeDatasource(dep.Datasource)
		cacheKey := fmt.Sprintf("%s|%s|%s|%s", normDS, dep.RegistryURL, dep.PackageName, dep.CurrentValue)
		dsRes, cached := dsCache[cacheKey]
		if !cached {
			resolvedDS, dsErr := p.resolveDatasource(ctx, namespace, auto, dep)
			if dsErr != nil {
				if errors.Is(dsErr, errUnsupportedDatasource) {
					p.logger.Debug("dependencyScan skipping unsupported or unconfigured datasource",
						slog.String("automation", automationName),
						slog.String("package", dep.PackageName),
						slog.String("datasource", dep.Datasource),
						slog.Any("reason", dsErr),
					)
					dsCache[cacheKey] = DatasourceResolution{}
					continue
				}
				failedLookupPkgs[string(dep.Manager)+"|"+dep.PackageName] = struct{}{}
				p.logger.Warn("dependencyScan datasource lookup failed",
					slog.String("automation", automationName),
					slog.String("package", dep.PackageName),
					slog.String("datasource", dep.Datasource),
					slog.Any("error", dsErr),
				)
				continue
			}
			dsRes = resolvedDS
			dsCache[cacheKey] = dsRes
		}

		newVer, newDig, pubAt, srcURL, ok := selectBestUpgradeCandidate(dep, dsRes)
		if !ok {
			continue
		}
		// Resolve the target tag's OCI digest for dual-pinned image tags so fast-path
		// and AI runs never write a new tag paired with the old @sha256 digest.
		if newVer != "" && newDig == "" && dep.CurrentDigest != "" && (normDS == "oci" || normDS == "docker") {
			targetRef := strings.TrimPrefix(strings.TrimSpace(dep.PackageName), "oci://") + ":" + strings.TrimSpace(newVer)
			if cachedDig, hit := targetDigestCache[targetRef]; hit {
				newDig = cachedDig
			} else if p.dsResolver == nil {
				if resolvedDig, digErr := p.resolveOCIDigestForRef(ctx, namespace, auto, targetRef); digErr == nil && resolvedDig != "" {
					newDig = resolvedDig
					targetDigestCache[targetRef] = resolvedDig
				} else if digErr != nil {
					p.logger.Warn("dependencyScan target OCI digest lookup failed",
						slog.String("automation", automationName),
						slog.String("ref", targetRef),
						slog.Any("error", digErr),
					)
				}
			}
		}
		res.CandidatesFound++

		updateType := upgrades.ClassifyUpdate(dep.CurrentValue, dep.CurrentDigest, newVer, newDig, dep.Versioning)
		pf := EvaluateClusterPreflight(ctx, p.preflightReader, preflightSnap, dep, resolved.Namespaces)
		// Only bypass soak on external_exposure for patch/digest updates. Active CVEs
		// continue to bypass soak for any update type.
		if pf.BypassSoak && len(pf.ActiveCVEs) == 0 && pf.ExternallyExposed &&
			updateType != upgrades.UpdateTypePatch && updateType != upgrades.UpdateTypeDigest {
			pf.BypassSoak = false
			pf.BypassSoakReason = ""
		}

		candKey := candidateLookupKey(dep, newVer, newDig)
		preflightByCand[candKey] = pf
		if srcURL != "" {
			sourceByCand[candKey] = srcURL
		}

		soakReq := spec.MinimumReleaseAge.EffectiveForUpdateType(string(updateType))

		// Record observation and persisted scan/preflight metadata for restart-proof
		// minimumReleaseAge soak tracking and /api/v1/upgrades rendering.
		var initialReadyAt *time.Time
		if p.upgradeStore != nil {
			obsVer := newVer
			if obsVer == "" {
				obsVer = dep.CurrentValue
			}
			activeObsKeys[string(dep.Manager)+"|"+dep.PackageName+"|"+obsVer] = struct{}{}
			obsMeta := buildObservationMetadata(automationName, dep.CurrentValue, updateType, pf, nil)
			storedObs, obsErr := p.upgradeStore.RecordPackageObservation(ctx, &store.PackageObservation{
				TenantNamespace:    namespace,
				Repo:               repoSlug,
				Manager:            string(dep.Manager),
				PackageName:        dep.PackageName,
				Version:            obsVer,
				Digest:             newDig,
				FirstSeenAt:        now,
				ReleasePublishedAt: pubAt,
				Metadata:           obsMeta,
			})
			if obsErr != nil {
				p.logger.Warn("dependencyScan record package observation failed",
					slog.String("package", dep.PackageName),
					slog.Any("error", obsErr),
				)
			} else if storedObs != nil && !pf.BypassSoak {
				observedAt := storedObs.FirstSeenAt.UTC()
				if storedObs.ReleasePublishedAt != nil && !storedObs.ReleasePublishedAt.IsZero() {
					observedAt = storedObs.ReleasePublishedAt.UTC()
				}
				ready := observedAt.Add(soakReq)
				// The soak deadline is persisted even when the window already
				// elapsed so an observation never claims to be ready without a
				// known soakReadyAt.
				initialReadyAt = &ready
				obsMeta.SoakReadyAt = &ready
				if _, updErr := p.upgradeStore.RecordPackageObservation(ctx, &store.PackageObservation{
					TenantNamespace:    namespace,
					Repo:               repoSlug,
					Manager:            string(dep.Manager),
					PackageName:        dep.PackageName,
					Version:            obsVer,
					Digest:             newDig,
					FirstSeenAt:        storedObs.FirstSeenAt,
					ReleasePublishedAt: storedObs.ReleasePublishedAt,
					UpdatedAt:          now,
					Metadata:           obsMeta,
				}); updErr != nil {
					p.logger.Warn("dependencyScan persist observation soak metadata failed",
						slog.String("package", dep.PackageName),
						slog.Any("error", updErr),
					)
				}
			}
		}

		snap := PackageScanSnapshot{
			TenantNamespace: namespace,
			AutomationName:  automationName,
			Repo:            repoSlug,
			Manager:         string(dep.Manager),
			PackageName:     dep.PackageName,
			CurrentVersion:  dep.CurrentValue,
			TargetVersion:   firstNonEmpty(newVer, newDig),
			UpdateType:      updateType,
			SoakRequired:    soakReq,
			ReadyAt:         initialReadyAt,
			Preflight:       pf,
			ScannedAt:       now,
		}
		if initialReadyAt != nil && now.Before(*initialReadyAt) {
			snap.SoakRemaining = initialReadyAt.Sub(now)
		}
		p.recordPackageSnapshot(snap)

		if pf.Deferred {
			res.PreflightDeferred = append(res.PreflightDeferred, PreflightDeferredCandidate{
				Dependency: dep,
				NewVersion: newVer,
				NewDigest:  newDig,
				Signals:    pf,
			})
			continue
		}

		// Prevent soak starvation on fast-releasing projects: if the newest
		// release (for example 2.0.2) is still soaking, keep tracking 2.0.2
		// in package_observations and fall back to the newest already-matured
		// intermediate release (for example 2.0.1) so workloads do not remain
		// stuck on 2.0.0 indefinitely.
		if initialReadyAt != nil && now.Before(*initialReadyAt) && newVer != "" {
			if fbVer, fbDig, fbPubAt, fbSrc, fbOK := p.selectNewestMaturedFallback(ctx, namespace, repoSlug, dep, dsRes, newVer, spec.MinimumReleaseAge, now); fbOK {
				if fbDig == "" && dep.CurrentDigest != "" && (normDS == "oci" || normDS == "docker") {
					targetRef := strings.TrimPrefix(strings.TrimSpace(dep.PackageName), "oci://") + ":" + strings.TrimSpace(fbVer)
					if cachedDig, hit := targetDigestCache[targetRef]; hit {
						fbDig = cachedDig
					} else if p.dsResolver == nil {
						if resolvedDig, digErr := p.resolveOCIDigestForRef(ctx, namespace, auto, targetRef); digErr == nil && resolvedDig != "" {
							fbDig = resolvedDig
							targetDigestCache[targetRef] = resolvedDig
						}
					}
				}
				// The matured fallback is an intermediate target, not the tracked
				// target version. It is superseded by the newest version, so it is
				// deliberately not kept as an active observation: keeping it left
				// stale duplicate entries in /api/v1/upgrades.
				newVer = fbVer
				newDig = fbDig
				pubAt = fbPubAt
				if fbSrc != "" {
					srcURL = fbSrc
				}
				candKey = candidateLookupKey(dep, newVer, newDig)
				preflightByCand[candKey] = pf
				if srcURL != "" {
					sourceByCand[candKey] = srcURL
				}
			}
		}

		candidates = append(candidates, upgrades.UpdateCandidate{
			Dependency:         dep,
			NewVersion:         newVer,
			NewDigest:          newDig,
			ReleasePublishedAt: pubAt,
			BypassSoak:         pf.BypassSoak,
			BypassSoakReason:   pf.BypassSoakReason,
		})
	}

	openPRs := p.countOpenUpgradeRuns(ctx, namespace, automationName)
	if res.OutOfScopeSkipped > 0 {
		p.logger.Info("dependencyScan skipped dependencies outside policy allowPaths",
			slog.String("automation", automationName),
			slog.Int("skipped", res.OutOfScopeSkipped),
			slog.Any("allow_paths", allowPaths),
		)
	}
	planRes, err := upgrades.PlanUpgrades(ctx, upgrades.PlanRequest{
		TenantNamespace: namespace,
		Repo:            repoSlug,
		Trigger:         spec,
		Store:           p.upgradeStore,
		Now:             now,
		OpenPRCount:     openPRs,
		Candidates:      candidates,
		AutomationName:  automationName,
		AllowPaths:      allowPaths,
		DenyPaths:       denyPaths,
	})
	if err != nil {
		return nil, fmt.Errorf("trigger: dependencyScan plan %s: %w", repoSlug, err)
	}
	res.Plan = planRes

	// Update soak remaining info on snapshots and persisted observations for soaking candidates.
	for _, sk := range planRes.Soaking {
		readyAt := sk.ReadyAt.UTC()
		pf := preflightByCand[candidateLookupKey(sk.Candidate.Dependency, sk.Candidate.NewVersion, sk.Candidate.NewDigest)]
		p.recordPackageSnapshot(PackageScanSnapshot{
			TenantNamespace: namespace,
			AutomationName:  automationName,
			Repo:            repoSlug,
			Manager:         string(sk.Candidate.Dependency.Manager),
			PackageName:     sk.Candidate.Dependency.PackageName,
			CurrentVersion:  sk.Candidate.Dependency.CurrentValue,
			TargetVersion:   firstNonEmpty(sk.Candidate.NewVersion, sk.Candidate.NewDigest),
			UpdateType:      sk.UpdateType,
			SoakRequired:    sk.RequiredAge,
			SoakRemaining:   sk.Remaining,
			ReadyAt:         &readyAt,
			Preflight:       pf,
			ScannedAt:       now,
		})
		if p.upgradeStore != nil {
			obsVer := firstNonEmpty(sk.Candidate.NewVersion, sk.Candidate.NewDigest, sk.Candidate.Dependency.CurrentValue)
			if _, obsErr := p.upgradeStore.RecordPackageObservation(ctx, &store.PackageObservation{
				TenantNamespace:    namespace,
				Repo:               repoSlug,
				Manager:            string(sk.Candidate.Dependency.Manager),
				PackageName:        sk.Candidate.Dependency.PackageName,
				Version:            obsVer,
				Digest:             strings.TrimSpace(sk.Candidate.NewDigest),
				FirstSeenAt:        now,
				ReleasePublishedAt: sk.Candidate.ReleasePublishedAt,
				UpdatedAt:          now,
				Metadata:           buildObservationMetadata(automationName, sk.Candidate.Dependency.CurrentValue, sk.UpdateType, pf, &readyAt),
			}); obsErr != nil {
				p.logger.Warn("dependencyScan update soaking observation metadata failed",
					slog.String("package", sk.Candidate.Dependency.PackageName),
					slog.Any("error", obsErr),
				)
			}
		}
	}

	// Re-evaluate all ready proposals (including those initially deferred by the planner's
	// concurrency split) so already-open PRs and cooling-down failures never starve fresh
	// candidates behind them at the open PR cap. Preserve planner order while applying the
	// pre-flight priority boost (CVE > HTTPRoute > default) across the full ready set.
	allReady := make([]upgrades.PlannedUpgrade, 0, len(planRes.Planned)+len(planRes.DeferredByConcurrency))
	allReady = append(allReady, planRes.Planned...)
	allReady = append(allReady, planRes.DeferredByConcurrency...)
	sort.SliceStable(allReady, func(i, j int) bool {
		pi := aggregatePlannedPreflight(allReady[i], preflightByCand)
		pj := aggregatePlannedPreflight(allReady[j], preflightByCand)
		if pi.PriorityBoost != pj.PriorityBoost {
			return pi.PriorityBoost > pj.PriorityBoost
		}
		return false
	})

	maxConcurrent := int(spec.EffectiveMaxConcurrentPRs())
	emitted := 0
	var finalPlanned []upgrades.PlannedUpgrade
	var deferredByConcurrency []upgrades.PlannedUpgrade

	for _, proposal := range allReady {
		if p.hasSameVersionActiveOrOpenPR(ctx, namespace, automationName, proposal) {
			continue
		}
		if p.isFailedUpgradeCoolingDown(ctx, namespace, automationName, proposal.Key, now) {
			p.logger.Info("dependencyScan suppressing recently failed upgrade during cooldown",
				slog.String("automation", automationName),
				slog.String("upgrade_key", proposal.Key),
				slog.Duration("cooldown", p.failedUpgradeCooldown),
			)
			continue
		}
		if maxConcurrent > 0 && openPRs+emitted >= maxConcurrent {
			deferredByConcurrency = append(deferredByConcurrency, proposal)
			continue
		}
		if p.reconcileExistingUpgradeGate(ctx, namespace, automationName, repo, proposal, now) {
			continue
		}
		finalPlanned = append(finalPlanned, proposal)
		pf := aggregatePlannedPreflight(proposal, preflightByCand)
		runInput := buildUpgradeRunInput(repoSlug, proposal, spec, pf, sourceByCand, false)
		inputMap := upgrades.BuildRunInputMap(runInput)
		fallbackKey := "upgrade-" + sanitizeUpgradeDedupeSegment(proposal.Key)
		run, created, emitErr := p.emitter.emitRun(
			ctx,
			namespace,
			automationName,
			TriggerSourceDependencyScan,
			triggerName,
			fallbackKey,
			inputMap,
		)
		if emitErr != nil {
			p.logger.Warn("dependencyScan emit AutomationRun failed",
				slog.String("automation", automationName),
				slog.String("upgrade_key", proposal.Key),
				slog.Any("error", emitErr),
			)
			continue
		}
		if created && run != nil {
			emitted++
			res.CreatedRuns = append(res.CreatedRuns, run.Name)
		}
	}

	planRes.Planned = finalPlanned
	planRes.DeferredByConcurrency = deferredByConcurrency
	res.Plan = planRes
	hold := UpgradeConcurrencyHold{
		TenantNamespace: namespace, AutomationName: automationName, TriggerName: triggerName, Repo: repoSlug,
		OpenPRs: openPRs, Cap: maxConcurrent, Held: len(deferredByConcurrency), ScannedAt: now,
	}
	p.recordUpgradeConcurrencyHold(ctx, hold)
	if hold.Held > 0 {
		p.logger.Info("dependencyScan held upgrades at the open PR cap",
			slog.String("automation", automationName),
			slog.Int("open_prs", hold.OpenPRs),
			slog.Int("cap", hold.Cap),
			slog.Int("held", hold.Held),
		)
	}

	p.pruneStaleObservations(ctx, namespace, repoSlug, activeObsKeys, failedLookupPkgs)
	p.persistScanCursor(ctx, namespace, automationName, triggerName, res)
	return res, nil
}

// TriggerPackageNow triggers an immediate soak-bypassing upgrade AutomationRun
// for packageName on the given Automation (or auto-discovered dependencyScan Automation
// in namespace when automationName is empty). The caller must authorize the
// selected Automation before the poller performs any upgrade work.
func (p *DependencyScanPoller) TriggerPackageNow(
	ctx context.Context,
	namespace, automationName, repoName, packageName, targetVersion string,
	authorize func(context.Context, *faberv1beta1.Automation) error,
) (*faberv1beta1.AutomationRun, error) {
	ns := strings.TrimSpace(namespace)
	pkg := strings.TrimSpace(packageName)
	targetVer := strings.TrimSpace(targetVersion)
	if ns == "" {
		return nil, errors.New("trigger: namespace is required for TriggerPackageNow")
	}
	if pkg == "" {
		return nil, errors.New("trigger: packageName is required for TriggerPackageNow")
	}

	if authorize == nil {
		return nil, errors.New("trigger: upgrade authorization is required")
	}
	auto, pb, trigName, trigSpec, err := p.findUpgradeAutomation(ctx, ns, strings.TrimSpace(automationName), strings.TrimSpace(repoName))
	if err != nil {
		return nil, err
	}
	if err := authorize(ctx, auto); err != nil {
		return nil, err
	}

	repo, err := p.resolvePrimaryRepository(ctx, auto)
	if err != nil {
		return nil, err
	}
	repoSlug := canonicalRepoSlug(repo)

	var (
		matchedDeps []upgrades.Dependency
		sourceHints = make(map[string]string)
	)
	if files, readErr := p.readRepoFiles(ctx, repo, repo.Spec.EffectiveForge().DefaultBranch); readErr == nil && len(files) > 0 {
		if deps, extErr := upgrades.ExtractRepository(files, upgrades.ScanOptions{Managers: trigSpec.Managers}); extErr == nil {
			for _, d := range deps {
				if strings.EqualFold(strings.TrimSpace(d.PackageName), pkg) {
					matchedDeps = append(matchedDeps, d)
				}
			}
		}
	}

	now := p.now().UTC()
	var changes []upgrades.VersionChange
	var updateType upgrades.UpdateType

	if len(matchedDeps) > 0 {
		for _, dep := range matchedDeps {
			tv := targetVer
			newDig := ""
			if tv == "" {
				dsRes, dsErr := p.resolveDatasource(ctx, ns, auto, dep)
				if dsErr != nil {
					return nil, fmt.Errorf("trigger: resolve upstream version for %s: %w", pkg, dsErr)
				}
				bestVer, bestDig, _, srcURL, ok := selectBestUpgradeCandidate(dep, dsRes)
				if !ok {
					return nil, fmt.Errorf("trigger: no newer upstream version available for %s", pkg)
				}
				tv = bestVer
				newDig = bestDig
				if srcURL != "" {
					sourceHints[candidateLookupKey(dep, tv, newDig)] = srcURL
				}
			}
			ut := upgrades.ClassifyUpdate(dep.CurrentValue, dep.CurrentDigest, tv, newDig, dep.Versioning)
			if ut == upgrades.UpdateTypeNone {
				ut = upgrades.UpdateTypeMinor
			}
			if updateType == upgrades.UpdateTypeNone {
				updateType = ut
			}
			changes = append(changes, upgrades.VersionChange{
				Dependency: dep,
				NewVersion: tv,
				NewDigest:  newDig,
			})
		}
	} else {
		if targetVer == "" {
			return nil, fmt.Errorf("trigger: package %q not found in repository %s and targetVersion was not provided", pkg, repoSlug)
		}
		updateType = upgrades.UpdateTypeMinor
		changes = []upgrades.VersionChange{
			{
				Dependency: upgrades.Dependency{
					Manager:     faberv1beta1.DependencyManagerK8sImage,
					Datasource:  "oci",
					PackageName: pkg,
				},
				NewVersion: targetVer,
			},
		}
	}

	resolved, err := ResolveAutomationObject(ctx, p.emitter.k8sClient, auto, pb)
	if err != nil {
		return nil, err
	}
	preflightSnap := CollectClusterPreflightSnapshot(ctx, p.preflightReader, resolved.Namespaces)
	pf := EvaluateClusterPreflight(ctx, p.preflightReader, preflightSnap, changes[0].Dependency, resolved.Namespaces)
	pf.BypassSoak = true
	pf.BypassSoakReason = "manual_trigger"

	proposal := upgrades.PlannedUpgrade{
		Key:              fmt.Sprintf("%s@%s", pkg, firstNonEmpty(changes[0].NewVersion, changes[0].NewDigest)),
		Kind:             upgrades.UpgradeKindSingle,
		PackageName:      pkg,
		UpdateType:       updateType,
		Changes:          changes,
		RequiresHITL:     true,
		FastPathEligible: (updateType == upgrades.UpdateTypeDigest || updateType == upgrades.UpdateTypePatch) && len(changes) == 1 && pf.Healthy,
		SoakBypassed:     true,
		BypassSoakReason: "manual_trigger",
	}

	runInput := buildUpgradeRunInput(repoSlug, proposal, trigSpec, pf, sourceHints, true)
	inputMap := upgrades.BuildRunInputMap(runInput)
	fallbackKey := fmt.Sprintf("upgrade-manual-%s-%d", sanitizeUpgradeDedupeSegment(proposal.Key), now.Unix())

	run, created, err := p.emitter.emitRun(
		ctx,
		ns,
		auto.Name,
		TriggerSourceDependencyScan,
		trigName,
		fallbackKey,
		inputMap,
	)
	if err != nil {
		return nil, err
	}
	if !created || run == nil {
		return nil, errors.New("trigger: upgrade run was suppressed by cooldown, settle window, or queue cap")
	}
	return run, nil
}

func (p *DependencyScanPoller) findUpgradeAutomation(
	ctx context.Context,
	namespace, automationName, repoFilter string,
) (*faberv1beta1.Automation, *faberv1beta1.Playbook, string, *faberv1beta1.DependencyScanTrigger, error) {
	if automationName != "" {
		resolved, err := ResolveAutomation(ctx, p.emitter.k8sClient, namespace, automationName)
		if err != nil {
			return nil, nil, "", nil, err
		}
		if resolved.Playbook == nil {
			return nil, nil, "", nil, fmt.Errorf("trigger: automation %s/%s has no Playbook", namespace, automationName)
		}
		trigName, trigSpec := firstDependencyScanTrigger(resolved.Playbook)
		if trigSpec == nil {
			trigName = "manual-upgrade"
			trigSpec = &faberv1beta1.DependencyScanTrigger{}
		}
		return resolved.Automation, resolved.Playbook, trigName, trigSpec, nil
	}

	var list faberv1beta1.AutomationList
	if err := p.emitter.k8sClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, nil, "", nil, fmt.Errorf("trigger: list automations in %s: %w", namespace, err)
	}
	sort.Slice(list.Items, func(i, j int) bool {
		return list.Items[i].Name < list.Items[j].Name
	})
	for i := range list.Items {
		auto := &list.Items[i]
		if auto.Spec.Suspended {
			continue
		}
		resolved, err := ResolveAutomationObject(ctx, p.emitter.k8sClient, auto, nil)
		if err != nil || resolved.Playbook == nil {
			continue
		}
		trigName, trigSpec := firstDependencyScanTrigger(resolved.Playbook)
		if trigSpec == nil {
			continue
		}
		if repoFilter != "" {
			repo, repoErr := p.resolvePrimaryRepository(ctx, auto)
			if repoErr != nil {
				continue
			}
			if !strings.EqualFold(repo.Name, repoFilter) && !strings.EqualFold(canonicalRepoSlug(repo), repoFilter) {
				continue
			}
		}
		return auto, resolved.Playbook, trigName, trigSpec, nil
	}
	return nil, nil, "", nil, fmt.Errorf("trigger: no active dependencyScan Automation found in namespace %q", namespace)
}

func firstDependencyScanTrigger(pb *faberv1beta1.Playbook) (string, *faberv1beta1.DependencyScanTrigger) {
	if pb == nil {
		return "", nil
	}
	for idx, trig := range pb.Spec.Triggers {
		if trig.DependencyScan != nil {
			name := strings.TrimSpace(trig.Name)
			if name == "" {
				name = fmt.Sprintf("depscan-%d", idx)
			}
			return name, trig.DependencyScan.DeepCopy()
		}
	}
	return "", nil
}

func findDependencyScanTrigger(pb *faberv1beta1.Playbook, triggerName string) *faberv1beta1.DependencyScanTrigger {
	if pb == nil {
		return nil
	}
	for idx, trig := range pb.Spec.Triggers {
		if trig.DependencyScan == nil {
			continue
		}
		name := strings.TrimSpace(trig.Name)
		if name == "" {
			name = fmt.Sprintf("depscan-%d", idx)
		}
		if triggerName == "" || name == triggerName {
			return trig.DependencyScan.DeepCopy()
		}
	}
	return nil
}

func (p *DependencyScanPoller) resolvePrimaryRepository(ctx context.Context, auto *faberv1beta1.Automation) (*faberv1beta1.Repository, error) {
	if auto == nil {
		return nil, errors.New("trigger: automation is nil")
	}
	for _, ref := range auto.Spec.RepositoryRefs {
		if strings.TrimSpace(ref.Name) == "" {
			continue
		}
		var repo faberv1beta1.Repository
		if err := p.emitter.secretReader().Get(ctx, types.NamespacedName{
			Namespace: auto.Namespace,
			Name:      strings.TrimSpace(ref.Name),
		}, &repo); err == nil {
			return &repo, nil
		}
	}
	return nil, fmt.Errorf("trigger: automation %s/%s has no readable repositoryRef", auto.Namespace, auto.Name)
}

func canonicalRepoSlug(repo *faberv1beta1.Repository) string {
	if repo == nil {
		return ""
	}
	ef := repo.Spec.EffectiveForge()
	if ef.Owner != "" && ef.Repo != "" {
		return ef.Owner + "/" + ef.Repo
	}
	return repo.Name
}

func (p *DependencyScanPoller) buildForge(ctx context.Context, repo *faberv1beta1.Repository) (forge.Forge, error) {
	if p.forgeFactory != nil {
		return p.forgeFactory(ctx, repo)
	}
	return forge.NewFromRepository(ctx, p.emitter.secretReader(), repo, p.httpClient, p.emitter.metrics, p.now)
}

func (p *DependencyScanPoller) readRepoFiles(ctx context.Context, repo *faberv1beta1.Repository, ref string) (map[string][]byte, error) {
	if p.repoFileReader != nil {
		return p.repoFileReader.ReadRepoFiles(ctx, repo, ref)
	}
	drv, err := p.buildForge(ctx, repo)
	if err != nil {
		return nil, err
	}
	bundle, err := drv.FetchRepoBundle(ctx, ref, nil)
	if err != nil {
		return nil, err
	}
	prepared, err := sandbox.PrepareRepoBundle(bundle)
	if err != nil {
		return nil, err
	}
	return prepared.BaseFiles, nil
}

func (p *DependencyScanPoller) resolveDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
) (DatasourceResolution, error) {
	if p.dsResolver != nil {
		return p.dsResolver.Resolve(ctx, namespace, auto, dep)
	}
	return p.defaultResolveDatasource(ctx, namespace, auto, dep)
}

func (p *DependencyScanPoller) defaultResolveDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
) (DatasourceResolution, error) {
	ds := upgrades.NormalizeDatasource(dep.Datasource)
	switch ds {
	case "oci", "docker":
		return p.resolveOCIDatasource(ctx, namespace, auto, dep)
	case "github-releases", "github-tags", "github-actions":
		return p.resolveGitHubDatasource(ctx, namespace, auto, dep, ds)
	case "helm", "helm-index":
		return p.resolveHelmDatasource(ctx, namespace, auto, dep)
	case "grafana-dashboards":
		return p.resolveGrafanaDatasource(ctx, namespace, auto, dep)
	case "talos-factory":
		return p.resolveTalosDatasource(ctx, namespace, auto, dep)
	case "pypi":
		return p.resolvePyPIDatasource(ctx, namespace, auto, dep)
	case "gomod":
		return p.resolveGoModDatasource(ctx, namespace, auto, dep)
	case "npm":
		return p.resolveNPMDatasource(ctx, namespace, auto, dep)
	default:
		return DatasourceResolution{}, fmt.Errorf("%w: %q", errUnsupportedDatasource, dep.Datasource)
	}
}

func (p *DependencyScanPoller) newOCIDatasourceClient(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
) (*datasource.OCIClient, error) {
	conns, err := p.listNamespaceConnectors(ctx, namespace, faberv1beta1.ConnectorTypeOCI, auto)
	if err != nil || len(conns) == 0 {
		return nil, fmt.Errorf("trigger: no oci Connector available in namespace %q", namespace)
	}
	var allowed []string
	creds := make(map[string]ocitool.RegistryCredentials)
	for _, c := range conns {
		host := strings.TrimSpace(c.Spec.URL)
		if parsed, parseErr := url.Parse(host); parseErr == nil && strings.TrimSpace(parsed.Host) != "" {
			host = strings.TrimSpace(parsed.Host)
		}
		if host == "" {
			continue
		}
		allowed = append(allowed, host)
		if c.Spec.SecretRef != nil {
			if raw, secErr := resolveSecretValue(ctx, p.emitter.secretReader(), namespace, c.Spec.SecretRef); secErr == nil && raw != "" {
				for h, cred := range parseOCICredentialsForPoller(raw, []string{host}) {
					creds[h] = cred
				}
			}
		}
	}
	ociCli, err := ocitool.NewClient(ocitool.Config{
		AllowedRegistries:              allowed,
		Credentials:                    creds,
		AllowPrivateNetworksForTesting: p.allowPrivate,
		UsePlainHTTPForTesting:         p.allowPrivate,
	})
	if err != nil {
		return nil, err
	}
	return datasource.NewOCIClient(ociCli)
}

func (p *DependencyScanPoller) resolveOCIDigestForRef(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	ref string,
) (string, error) {
	dsCli, err := p.newOCIDatasourceClient(ctx, namespace, auto)
	if err != nil {
		return "", err
	}
	digRes, err := dsCli.ResolveDigest(ctx, ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(digRes.Digest), nil
}

func (p *DependencyScanPoller) resolveOCIDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
) (DatasourceResolution, error) {
	dsCli, err := p.newOCIDatasourceClient(ctx, namespace, auto)
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := dsCli.ListReleases(ctx, datasource.PackageQuery{
		PackageName:    dep.PackageName,
		RegistryURL:    dep.RegistryURL,
		CurrentVersion: dep.CurrentValue,
	})
	if err != nil {
		return DatasourceResolution{}, err
	}
	res := DatasourceResolution{Releases: releases}
	if dep.CurrentDigest != "" && dep.CurrentValue != "" {
		ref := strings.TrimPrefix(strings.TrimSpace(dep.PackageName), "oci://") + ":" + strings.TrimSpace(dep.CurrentValue)
		if digRes, digErr := dsCli.ResolveDigest(ctx, ref); digErr == nil && digRes.Digest != "" {
			res.LatestDigest = digRes.Digest
		}
	}
	return res, nil
}

func (p *DependencyScanPoller) resolveGitHubDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
	ds string,
) (DatasourceResolution, error) {
	conn := p.findDatasourceConnector(ctx, namespace, auto, ds)
	baseURL := datasource.DefaultGitHubAPIBaseURL
	var token string
	if conn != nil {
		if strings.TrimSpace(conn.Spec.URL) != "" {
			baseURL = strings.TrimSpace(conn.Spec.URL)
		}
		if conn.Spec.SecretRef != nil {
			tok, err := resolveSecretValue(ctx, p.emitter.secretReader(), namespace, conn.Spec.SecretRef)
			if err != nil {
				return DatasourceResolution{}, err
			}
			token = tok
		}
	}
	httpCfg := datasource.HTTPConfig{
		Cache:                          p.upgradeStore,
		Token:                          token,
		Now:                            p.now,
		AllowPrivateNetworksForTesting: p.allowPrivate,
		UsePlainHTTPForTesting:         p.allowPrivate,
	}
	var (
		ghCli *datasource.GitHubClient
		err   error
	)
	if ds == "github-tags" || ds == "github-actions" {
		ghCli, err = datasource.NewGitHubTagsClient(baseURL, httpCfg)
	} else {
		ghCli, err = datasource.NewGitHubReleasesClient(baseURL, httpCfg)
	}
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := ghCli.ListReleases(ctx, datasource.PackageQuery{
		PackageName:    dep.PackageName,
		CurrentVersion: dep.CurrentValue,
	})
	if err != nil {
		return DatasourceResolution{}, err
	}
	return DatasourceResolution{Releases: releases}, nil
}

func (p *DependencyScanPoller) datasourceHTTPConfig(token string, allowedHosts ...string) datasource.HTTPConfig {
	return datasource.HTTPConfig{
		AllowedHosts:                   allowedHosts,
		Cache:                          p.upgradeStore,
		Token:                          token,
		Now:                            p.now,
		AllowPrivateNetworksForTesting: p.allowPrivate,
		UsePlainHTTPForTesting:         p.allowPrivate,
	}
}

func (p *DependencyScanPoller) resolveConnectorEndpointAndToken(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	kind, defaultURL string,
	exact bool,
) (baseURL, token string, conn *faberv1beta1.Connector) {
	if exact {
		conn = p.findExactDatasourceConnector(ctx, namespace, auto, kind)
	} else {
		conn = p.findDatasourceConnector(ctx, namespace, auto, kind)
	}
	baseURL = defaultURL
	if conn == nil {
		return baseURL, "", nil
	}
	if u := strings.TrimSpace(conn.Spec.URL); u != "" {
		baseURL = u
	}
	if conn.Spec.SecretRef != nil {
		if tok, secErr := resolveSecretValue(ctx, p.emitter.secretReader(), namespace, conn.Spec.SecretRef); secErr == nil {
			token = tok
		}
	}
	return baseURL, token, conn
}

func (p *DependencyScanPoller) resolveHelmDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
) (DatasourceResolution, error) {
	regURL := strings.TrimSpace(dep.RegistryURL)
	if strings.HasPrefix(strings.ToLower(regURL), "oci://") {
		ociDep := dep
		ociDep.PackageName = strings.TrimRight(regURL, "/") + "/" + strings.TrimLeft(dep.PackageName, "/")
		return p.resolveOCIDatasource(ctx, namespace, auto, ociDep)
	}
	if regURL == "" {
		return DatasourceResolution{}, errors.New("trigger: helm dependency missing registryUrl")
	}
	parsed, err := url.Parse(regURL)
	if err != nil || parsed.Host == "" {
		return DatasourceResolution{}, fmt.Errorf("trigger: invalid helm registryUrl %q", regURL)
	}
	_, token, _ := p.resolveConnectorEndpointAndToken(ctx, namespace, auto, "helm-index", "", false)
	helmCli, err := datasource.NewHelmIndexClient(p.datasourceHTTPConfig(token, parsed.Host))
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := helmCli.ListReleases(ctx, datasource.PackageQuery{
		PackageName:    dep.PackageName,
		RegistryURL:    regURL,
		CurrentVersion: dep.CurrentValue,
	})
	if err != nil {
		return DatasourceResolution{}, err
	}
	return DatasourceResolution{Releases: releases}, nil
}

func (p *DependencyScanPoller) resolveGrafanaDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
) (DatasourceResolution, error) {
	baseURL, token, _ := p.resolveConnectorEndpointAndToken(ctx, namespace, auto, "grafana-dashboards", datasource.DefaultGrafanaAPIBaseURL, false)
	cli, err := datasource.NewGrafanaDashboardsClient(baseURL, p.datasourceHTTPConfig(token))
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := cli.ListReleases(ctx, datasource.PackageQuery{PackageName: dep.PackageName, CurrentVersion: dep.CurrentValue})
	if err != nil {
		return DatasourceResolution{}, err
	}
	return DatasourceResolution{Releases: releases}, nil
}

func (p *DependencyScanPoller) resolveTalosDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
) (DatasourceResolution, error) {
	baseURL, token, _ := p.resolveConnectorEndpointAndToken(ctx, namespace, auto, "talos-factory", datasource.DefaultTalosFactoryBaseURL, false)
	cli, err := datasource.NewTalosFactoryClient(baseURL, p.datasourceHTTPConfig(token))
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := cli.ListReleases(ctx, datasource.PackageQuery{PackageName: dep.PackageName, CurrentVersion: dep.CurrentValue})
	if err != nil {
		return DatasourceResolution{}, err
	}
	return DatasourceResolution{Releases: releases}, nil
}

func (p *DependencyScanPoller) resolvePyPIDatasource(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	dep upgrades.Dependency,
) (DatasourceResolution, error) {
	baseURL, token, conn := p.resolveConnectorEndpointAndToken(ctx, namespace, auto, "pypi", datasource.DefaultPyPIBaseURL, true)
	if conn == nil {
		return DatasourceResolution{}, fmt.Errorf("%w: %q (no datasource connector with kind=pypi configured)", errUnsupportedDatasource, dep.Datasource)
	}
	cli, err := datasource.NewPyPIClient(baseURL, p.datasourceHTTPConfig(token))
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := cli.ListReleases(ctx, datasource.PackageQuery{PackageName: dep.PackageName, CurrentVersion: dep.CurrentValue})
	if err != nil {
		return DatasourceResolution{}, err
	}
	return DatasourceResolution{Releases: releases}, nil
}

// ScanOnceSummary records the result of one trigger inside ScanAllOnce.
type ScanOnceSummary struct {
	Namespace  string                `json:"namespace"`
	Automation string                `json:"automation"`
	Trigger    string                `json:"trigger"`
	Result     *DependencyScanResult `json:"result,omitempty"`
	Error      string                `json:"error,omitempty"`
}

// ScanAllOnce executes one deterministic dependency scan pass across every registered
// dependencyScan trigger (used by faber-standalone --scan-once).
func (p *DependencyScanPoller) ScanAllOnce(ctx context.Context) ([]ScanOnceSummary, error) {
	type target struct {
		ns, auto string
		entry    depScanTriggerEntry
	}
	p.mu.Lock()
	var targets []target
	for _, st := range p.automations {
		for _, e := range st.entries {
			targets = append(targets, target{ns: st.namespace, auto: st.automationName, entry: e})
		}
	}
	p.mu.Unlock()
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].ns != targets[j].ns {
			return targets[i].ns < targets[j].ns
		}
		if targets[i].auto != targets[j].auto {
			return targets[i].auto < targets[j].auto
		}
		return targets[i].entry.triggerName < targets[j].entry.triggerName
	})
	out := make([]ScanOnceSummary, 0, len(targets))
	var firstErr error
	for _, t := range targets {
		res, err := p.ScanOnce(ctx, t.ns, t.auto, t.entry.triggerName, t.entry.spec)
		item := ScanOnceSummary{Namespace: t.ns, Automation: t.auto, Trigger: t.entry.triggerName, Result: res}
		if err != nil {
			item.Error = err.Error()
			if firstErr == nil {
				firstErr = err
			}
		}
		out = append(out, item)
	}
	return out, firstErr
}

func (p *DependencyScanPoller) resolveGoModDatasource(ctx context.Context, namespace string, auto *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error) {
	baseURL, token, _ := p.resolveConnectorEndpointAndToken(ctx, namespace, auto, "gomod", datasource.DefaultGoProxyBaseURL, false)
	cli, err := datasource.NewGoModClient(baseURL, p.datasourceHTTPConfig(token))
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := cli.ListReleases(ctx, datasource.PackageQuery{PackageName: dep.PackageName, CurrentVersion: dep.CurrentValue})
	if err != nil {
		return DatasourceResolution{}, err
	}
	return DatasourceResolution{Releases: releases}, nil
}

func (p *DependencyScanPoller) resolveNPMDatasource(ctx context.Context, namespace string, auto *faberv1beta1.Automation, dep upgrades.Dependency) (DatasourceResolution, error) {
	baseURL, token, _ := p.resolveConnectorEndpointAndToken(ctx, namespace, auto, "npm", datasource.DefaultNPMBaseURL, false)
	cli, err := datasource.NewNPMClient(baseURL, p.datasourceHTTPConfig(token))
	if err != nil {
		return DatasourceResolution{}, err
	}
	releases, err := cli.ListReleases(ctx, datasource.PackageQuery{PackageName: dep.PackageName, CurrentVersion: dep.CurrentValue})
	if err != nil {
		return DatasourceResolution{}, err
	}
	return DatasourceResolution{Releases: releases}, nil
}

func (p *DependencyScanPoller) listNamespaceConnectors(
	ctx context.Context,
	namespace string,
	connType faberv1beta1.ConnectorType,
	auto *faberv1beta1.Automation,
) ([]faberv1beta1.Connector, error) {
	var out []faberv1beta1.Connector
	seen := make(map[string]struct{})
	if auto != nil {
		for _, ref := range auto.Spec.ConnectorRefs {
			if strings.TrimSpace(ref.Name) == "" {
				continue
			}
			var c faberv1beta1.Connector
			if err := p.emitter.secretReader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &c); err == nil {
				if connType == "" || c.Spec.Type == connType {
					out = append(out, c)
					seen[c.Name] = struct{}{}
				}
			}
		}
	}
	var list faberv1beta1.ConnectorList
	if err := p.emitter.secretReader().List(ctx, &list, client.InNamespace(namespace)); err != nil {
		if len(out) > 0 {
			return out, nil
		}
		return nil, err
	}
	for i := range list.Items {
		c := list.Items[i]
		if connType != "" && c.Spec.Type != connType {
			continue
		}
		if _, ok := seen[c.Name]; !ok {
			out = append(out, c)
		}
	}
	return out, nil
}

func (p *DependencyScanPoller) findDatasourceConnector(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	kind string,
) *faberv1beta1.Connector {
	return p.lookupDatasourceConnector(ctx, namespace, auto, kind, true)
}

func (p *DependencyScanPoller) findExactDatasourceConnector(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	kind string,
) *faberv1beta1.Connector {
	return p.lookupDatasourceConnector(ctx, namespace, auto, kind, false)
}

func (p *DependencyScanPoller) lookupDatasourceConnector(
	ctx context.Context,
	namespace string,
	auto *faberv1beta1.Automation,
	kind string,
	allowUntypedFallback bool,
) *faberv1beta1.Connector {
	conns, err := p.listNamespaceConnectors(ctx, namespace, faberv1beta1.ConnectorTypeDatasource, auto)
	if err != nil {
		return nil
	}
	normKind := upgrades.NormalizeDatasource(kind)
	var fallback *faberv1beta1.Connector
	for i := range conns {
		c := &conns[i]
		cfgKind := ""
		if c.Spec.Config != nil {
			cfgKind = upgrades.NormalizeDatasource(c.Spec.Config["kind"])
		}
		if cfgKind == normKind || (normKind == "github-actions" && (cfgKind == "github-tags" || cfgKind == "github-releases")) {
			return c
		}
		if allowUntypedFallback && fallback == nil && cfgKind == "" {
			fallback = c
		}
	}
	return fallback
}

func selectBestUpgradeCandidate(
	dep upgrades.Dependency,
	dsRes DatasourceResolution,
) (newVersion, newDigest string, publishedAt *time.Time, sourceURL string, ok bool) {
	byVersion := make(map[string]datasource.Release, len(dsRes.Releases))
	candidates := make([]string, 0, len(dsRes.Releases))
	for _, r := range dsRes.Releases {
		v := strings.TrimSpace(r.Version)
		if v == "" {
			continue
		}
		if _, exists := byVersion[v]; !exists {
			byVersion[v] = r
			candidates = append(candidates, v)
		}
	}

	if best, found := upgrades.FindLatestCandidate(dep.CurrentValue, dep.Versioning, dep.ExtractVersion, candidates); found {
		rel := byVersion[best]
		return best, rel.Digest, rel.PublishedAt, firstNonEmpty(rel.SourceURL, dsRes.SourceURL), true
	}

	// Same-tag digest update when a digest is pinned.
	if dep.CurrentDigest != "" {
		if rel, exists := byVersion[strings.TrimSpace(dep.CurrentValue)]; exists && rel.Digest != "" && rel.Digest != dep.CurrentDigest {
			return dep.CurrentValue, rel.Digest, rel.PublishedAt, firstNonEmpty(rel.SourceURL, dsRes.SourceURL), true
		}
		if dsRes.LatestDigest != "" && dsRes.LatestDigest != dep.CurrentDigest {
			return dep.CurrentValue, dsRes.LatestDigest, nil, dsRes.SourceURL, true
		}
	}

	return "", "", nil, "", false
}

// selectNewestMaturedFallback scans compatible releases strictly newer than
// dep.CurrentValue and strictly older than skipNewest (descending) and returns
// the newest candidate that is not quarantined and has already completed its
// minimumReleaseAge soak timer.
func (p *DependencyScanPoller) selectNewestMaturedFallback(
	ctx context.Context,
	namespace, repoSlug string,
	dep upgrades.Dependency,
	dsRes DatasourceResolution,
	skipNewest string,
	minAge *faberv1beta1.MinimumReleaseAgeConfig,
	now time.Time,
) (newVersion, newDigest string, publishedAt *time.Time, sourceURL string, ok bool) {
	if len(dsRes.Releases) < 2 {
		return "", "", nil, "", false
	}
	byVersion := make(map[string]datasource.Release, len(dsRes.Releases))
	allVersions := make([]string, 0, len(dsRes.Releases))
	for _, r := range dsRes.Releases {
		v := strings.TrimSpace(r.Version)
		if v == "" {
			continue
		}
		if _, exists := byVersion[v]; !exists {
			byVersion[v] = r
			allVersions = append(allVersions, v)
		}
	}

	ranked := upgrades.RankNewerCandidates(dep.CurrentValue, dep.Versioning, dep.ExtractVersion, allVersions)
	for _, candVer := range ranked {
		if strings.EqualFold(candVer, strings.TrimSpace(skipNewest)) {
			continue
		}
		rel := byVersion[candVer]
		if p.upgradeStore != nil {
			if q, _, qErr := p.upgradeStore.IsVersionQuarantined(ctx, namespace, repoSlug, dep.PackageName, candVer, now); qErr == nil && q {
				continue
			}
		}

		updateType := upgrades.ClassifyUpdate(dep.CurrentValue, dep.CurrentDigest, candVer, rel.Digest, dep.Versioning)
		requiredAge := minAge.EffectiveForUpdateType(string(updateType))

		var observedAt time.Time
		if rel.PublishedAt != nil && !rel.PublishedAt.IsZero() {
			observedAt = rel.PublishedAt.UTC()
		} else if p.upgradeStore != nil {
			if existing, err := p.upgradeStore.GetPackageObservation(ctx, namespace, repoSlug, string(dep.Manager), dep.PackageName, candVer); err == nil && existing != nil {
				if existing.ReleasePublishedAt != nil && !existing.ReleasePublishedAt.IsZero() {
					observedAt = existing.ReleasePublishedAt.UTC()
				} else if !existing.FirstSeenAt.IsZero() {
					observedAt = existing.FirstSeenAt.UTC()
				}
			}
		}
		if observedAt.IsZero() {
			continue
		}
		if requiredAge > 0 && now.Before(observedAt.Add(requiredAge)) {
			continue
		}

		obsTS := observedAt
		return candVer, rel.Digest, &obsTS, firstNonEmpty(rel.SourceURL, dsRes.SourceURL), true
	}
	return "", "", nil, "", false
}

func (p *DependencyScanPoller) isFailedUpgradeCoolingDown(
	ctx context.Context,
	namespace, automationName, upgradeKey string,
	now time.Time,
) bool {
	if p.failedUpgradeCooldown <= 0 || strings.TrimSpace(upgradeKey) == "" {
		return false
	}
	cutoff := now.UTC().Add(-p.failedUpgradeCooldown)
	var list faberv1beta1.AutomationRunList
	if err := p.emitter.k8sClient.List(ctx, &list, client.InNamespace(namespace)); err == nil {
		for i := range list.Items {
			r := &list.Items[i]
			if r.Spec.AutomationRef.Name != automationName {
				continue
			}
			if r.Status.Phase != faberv1beta1.RunPhaseFailed {
				continue
			}
			ts := r.CreationTimestamp.Time
			if r.Status.FinishedAt != nil && !r.Status.FinishedAt.IsZero() {
				ts = r.Status.FinishedAt.Time
			}
			if ts.IsZero() || ts.Before(cutoff) {
				continue
			}
			if r.Spec.Input != nil {
				if in, ok := upgrades.ParseRunInput(r.Spec.Input.Raw); ok && in.Key == upgradeKey {
					return true
				}
			}
			if r.Spec.DedupeKey == "upgrade/"+upgradeKey ||
				r.Spec.DedupeKey == "upgrade-"+sanitizeUpgradeDedupeSegment(upgradeKey) {
				return true
			}
		}
	}
	if p.emitter.store != nil {
		for _, dk := range []string{"upgrade/" + upgradeKey, "upgrade-" + sanitizeUpgradeDedupeSegment(upgradeKey)} {
			recs, err := p.emitter.store.ListRecentByDedupeKey(ctx, automationName, dk, 5)
			if err != nil {
				continue
			}
			for _, rec := range recs {
				if !strings.EqualFold(rec.Phase, string(faberv1beta1.RunPhaseFailed)) {
					continue
				}
				if !rec.FinishedAt.IsZero() && !rec.FinishedAt.Before(cutoff) {
					return true
				}
			}
		}
	}
	return false
}

func (p *DependencyScanPoller) pruneStaleObservations(
	ctx context.Context,
	namespace, repoSlug string,
	activeObsKeys map[string]struct{},
	failedLookupPkgs map[string]struct{},
) {
	if p.upgradeStore != nil {
		existing, err := p.upgradeStore.ListPackageObservations(ctx, store.PackageObservationFilter{
			TenantNamespace: namespace,
			Repo:            repoSlug,
			Limit:           1000,
		})
		if err != nil {
			p.logger.Warn("dependencyScan list observations for prune failed",
				slog.String("repo", repoSlug),
				slog.Any("error", err),
			)
		} else {
			for _, obs := range existing {
				fullKey := obs.Manager + "|" + obs.PackageName + "|" + obs.Version
				pkgKey := obs.Manager + "|" + obs.PackageName
				if _, active := activeObsKeys[fullKey]; active {
					continue
				}
				if _, failed := failedLookupPkgs[pkgKey]; failed {
					continue
				}
				if delErr := p.upgradeStore.DeletePackageObservation(
					ctx, obs.TenantNamespace, obs.Repo, obs.Manager, obs.PackageName, obs.Version,
				); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
					p.logger.Warn("dependencyScan prune stale observation failed",
						slog.String("package", obs.PackageName),
						slog.String("version", obs.Version),
						slog.Any("error", delErr),
					)
				}
			}
		}
	}
	// Also prune in-memory snapshots for packages with no active pending update.
	activePkgs := make(map[string]struct{}, len(activeObsKeys))
	for fullKey := range activeObsKeys {
		parts := strings.SplitN(fullKey, "|", 3)
		if len(parts) >= 2 {
			activePkgs[parts[0]+"|"+parts[1]] = struct{}{}
		}
	}
	p.snapMu.Lock()
	for k, snap := range p.snapshots {
		if snap.TenantNamespace != namespace || snap.Repo != repoSlug {
			continue
		}
		pkgKey := snap.Manager + "|" + snap.PackageName
		if _, active := activePkgs[pkgKey]; active {
			continue
		}
		if _, failed := failedLookupPkgs[pkgKey]; failed {
			continue
		}
		delete(p.snapshots, k)
	}
	p.snapMu.Unlock()
}

func (p *DependencyScanPoller) countOpenUpgradeRuns(ctx context.Context, namespace, automationName string) int {
	var list faberv1beta1.AutomationRunList
	if err := p.emitter.k8sClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return 0
	}
	seenSlots := make(map[string]struct{})
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != automationName {
			continue
		}
		if r.Status.Phase.IsTerminal() || r.Status.PR == nil || r.Status.PR.State != faberv1beta1.PullRequestStateOpen {
			continue
		}
		_, slot := extractRunUpgradeKeyAndSlot(r)
		if slot == "" {
			slot = "run:" + r.Name
		}
		seenSlots[slot] = struct{}{}
	}
	return len(seenSlots)
}

func extractRunUpgradeKeyAndSlot(r *faberv1beta1.AutomationRun) (key, slot string) {
	if r == nil {
		return "", ""
	}
	if r.Spec.Input != nil {
		if in, ok := upgrades.ParseRunInput(r.Spec.Input.Raw); ok && strings.TrimSpace(in.Key) != "" {
			k := upgrades.NormalizeUpgradeKey(in.Key)
			return k, upgrades.PackageSlotKey(k)
		}
	}
	dk := strings.TrimSpace(r.Spec.DedupeKey)
	if strings.HasPrefix(dk, "upgrade/") {
		k := upgrades.NormalizeUpgradeKey(dk)
		return k, upgrades.PackageSlotKey(k)
	}
	return "", ""
}

// hasSameVersionActiveOrOpenPR reports whether the exact target upgrade key already
// has a non-terminal run or an open PR, so it can be skipped before consuming a
// concurrency cap slot.
func (p *DependencyScanPoller) hasSameVersionActiveOrOpenPR(
	ctx context.Context,
	namespace, automationName string,
	proposal upgrades.PlannedUpgrade,
) bool {
	proposalKey := upgrades.NormalizeUpgradeKey(proposal.Key)
	proposalSlot := upgrades.PackageSlotKey(proposalKey)
	if proposalKey == "" || proposalSlot == "" {
		return false
	}
	var list faberv1beta1.AutomationRunList
	if err := p.emitter.k8sClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return false
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != automationName {
			continue
		}
		rKey, rSlot := extractRunUpgradeKeyAndSlot(r)
		if rSlot == "" || rSlot != proposalSlot || rKey != proposalKey {
			continue
		}
		hasOpenPR := r.Status.PR != nil && r.Status.PR.State == faberv1beta1.PullRequestStateOpen
		if !r.Status.Phase.IsTerminal() || hasOpenPR {
			p.logger.Info("dependencyScan skipping upgrade with existing active run or open PR",
				slog.String("automation", automationName),
				slog.String("upgrade_key", proposal.Key),
				slog.String("existing_run", r.Name),
				slog.String("existing_phase", string(r.Status.Phase)),
			)
			return true
		}
	}
	return false
}

// reconcileExistingUpgradeGate enforces a single active gate per package slot:
//   - Same slot + same target version with an active run or open PR -> skip.
//   - Same slot + older target version in WaitingApproval -> cancel the stale
//     gate as superseded and let the newer version emit cleanly.
//   - Same slot + older target version still Pending/Settling/Running -> skip
//     this tick so two sandboxes never collide on the same package.
func (p *DependencyScanPoller) reconcileExistingUpgradeGate(
	ctx context.Context,
	namespace, automationName string,
	repo *faberv1beta1.Repository,
	proposal upgrades.PlannedUpgrade,
	now time.Time,
) bool {
	proposalKey := upgrades.NormalizeUpgradeKey(proposal.Key)
	proposalSlot := upgrades.PackageSlotKey(proposalKey)
	if proposalKey == "" || proposalSlot == "" {
		return false
	}
	var list faberv1beta1.AutomationRunList
	if err := p.emitter.k8sClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return false
	}

	var staleWaiting []*faberv1beta1.AutomationRun
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != automationName {
			continue
		}
		rKey, rSlot := extractRunUpgradeKeyAndSlot(r)
		if rSlot == "" || rSlot != proposalSlot {
			continue
		}
		hasOpenPR := r.Status.PR != nil && r.Status.PR.State == faberv1beta1.PullRequestStateOpen
		if rKey == proposalKey {
			if !r.Status.Phase.IsTerminal() || hasOpenPR {
				p.logger.Info("dependencyScan skipping upgrade with existing active run or open PR",
					slog.String("automation", automationName),
					slog.String("upgrade_key", proposal.Key),
					slog.String("existing_run", r.Name),
					slog.String("existing_phase", string(r.Status.Phase)),
				)
				return true
			}
			continue
		}
		if r.Status.Phase == faberv1beta1.RunPhaseWaitingApproval &&
			(r.Status.Approval == nil || r.Status.Approval.State == faberv1beta1.ApprovalStatePending) {
			staleWaiting = append(staleWaiting, r)
			continue
		}
		if !r.Status.Phase.IsTerminal() {
			p.logger.Info("dependencyScan deferring newer upgrade while prior run is in flight",
				slog.String("automation", automationName),
				slog.String("upgrade_key", proposal.Key),
				slog.String("active_run", r.Name),
				slog.String("active_phase", string(r.Status.Phase)),
			)
			return true
		}
	}

	for _, stale := range staleWaiting {
		if !p.supersedeWaitingApprovalRun(ctx, stale, repo, proposal.Key, now) {
			return true
		}
	}
	return false
}

func (p *DependencyScanPoller) supersedeWaitingApprovalRun(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	repo *faberv1beta1.Repository,
	supersededBy string,
	now time.Time,
) bool {
	msg := "superseded by " + supersededBy
	nowUTC := now.UTC()
	nowMeta := metav1.NewTime(nowUTC)

	runID := strings.TrimSpace(run.Status.TranscriptRef)
	if runID == "" && run.Annotations != nil {
		runID = strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationRunID])
	}
	if runID == "" {
		runID = strings.TrimSpace(string(run.UID))
	}
	var stRun *store.Run
	if p.emitter.store != nil {
		if runID != "" {
			if r, err := p.emitter.store.GetRun(ctx, runID); err == nil {
				stRun = r
			}
		}
		if stRun == nil {
			if r, err := p.emitter.store.GetRunByNamespacedName(ctx, run.Namespace, run.Name); err == nil {
				stRun = r
				runID = r.ID
			}
		}
	}
	// Claim the pending checkpoint before retiring its PR so a concurrent human approval wins cleanly.
	if p.fullStore != nil && runID != "" {
		if _, err := p.fullStore.DecideCheckpoint(ctx, runID, store.ApprovalDecisionExpired, "system", msg, nowUTC); err != nil && !errors.Is(err, store.ErrNotFound) {
			if !errors.Is(err, store.ErrConflict) {
				p.logger.Warn("dependencyScan expire superseded approval checkpoint failed",
					slog.String("run_id", runID), slog.Any("error", err))
			}
			return false
		}
	}

	if pr := run.Status.PR; pr != nil && pr.State == faberv1beta1.PullRequestStateOpen && pr.Number > 0 {
		drv, err := p.buildForge(ctx, repo)
		if err == nil {
			err = forge.CloseAbandonedUpgradePR(ctx, drv, pr, msg)
		}
		if err != nil {
			p.logger.Warn("dependencyScan close superseded upgrade PR failed",
				slog.String("run", run.Name), slog.Int("pr", int(pr.Number)), slog.Any("error", err))
		}
	}
	if stRun != nil {
		stRun.Phase = string(faberv1beta1.RunPhaseCancelled)
		stRun.Error = msg
		stRun.FinishedAt = &nowUTC
		if run.Status.PR != nil {
			stRun.PRState = string(run.Status.PR.State)
		}
		if err := p.emitter.store.UpdateRun(ctx, stRun); err != nil {
			p.logger.Warn("dependencyScan update superseded store run failed",
				slog.String("run_id", stRun.ID), slog.Any("error", err))
		}
	}

	run.Status.Phase = faberv1beta1.RunPhaseCancelled
	run.Status.Error = msg
	run.Status.FinishedAt = &nowMeta
	if run.Status.Approval != nil {
		run.Status.Approval.State = faberv1beta1.ApprovalStateExpired
	}
	if err := p.emitter.k8sClient.Status().Update(ctx, run); err != nil {
		// Fake clients without status subresource may only support plain Update.
		if updErr := p.emitter.k8sClient.Update(ctx, run); updErr != nil {
			p.logger.Warn("dependencyScan mark superseded run cancelled failed",
				slog.String("run", run.Name), slog.Any("error", err))
		}
	}
	orig := run.DeepCopy()
	if run.Annotations == nil {
		run.Annotations = map[string]string{}
	}
	run.Annotations[faberv1beta1.AnnotationCancelRequested] = "true"
	if err := p.emitter.k8sClient.Patch(ctx, run, client.MergeFrom(orig)); err != nil {
		p.logger.Warn("dependencyScan annotate superseded run failed",
			slog.String("run", run.Name), slog.Any("error", err))
	}

	if p.fullStore != nil && runID != "" {
		payload, marshalErr := json.Marshal(map[string]any{
			"phase":  string(faberv1beta1.RunPhaseCancelled),
			"reason": msg,
		})
		if marshalErr != nil {
			p.logger.Warn("dependencyScan marshal superseded event payload failed",
				slog.String("run_id", runID),
				slog.Any("error", marshalErr),
			)
		} else if _, pubErr := p.fullStore.Publish(ctx, store.RunEvent{
			RunID:       runID,
			PolicyName:  run.Spec.AutomationRef.Name,
			Type:        "run.cancelled",
			PayloadJSON: string(payload),
		}); pubErr != nil {
			p.logger.Warn("dependencyScan publish superseded run.cancelled event failed",
				slog.String("run_id", runID),
				slog.Any("error", pubErr),
			)
		}
	}

	p.logger.Info("dependencyScan superseded stale WaitingApproval upgrade run",
		slog.String("automation", run.Spec.AutomationRef.Name),
		slog.String("superseded_run", run.Name),
		slog.String("superseded_by", supersededBy),
	)
	return true
}

func buildObservationMetadata(
	automationName, currentVersion string,
	updateType upgrades.UpdateType,
	pf upgrades.PreflightSignals,
	soakReadyAt *time.Time,
) *store.PackageObservationMetadata {
	health := "healthy"
	if !pf.Healthy {
		health = "unhealthy"
	}
	var readyCopy *time.Time
	if soakReadyAt != nil && !soakReadyAt.IsZero() {
		t := soakReadyAt.UTC()
		readyCopy = &t
	}
	return &store.PackageObservationMetadata{
		AutomationName:    strings.TrimSpace(automationName),
		CurrentVersion:    strings.TrimSpace(currentVersion),
		UpdateType:        string(updateType),
		SoakReadyAt:       readyCopy,
		ClusterHealth:     health,
		PreflightDeferred: pf.Deferred,
		PreflightReason:   strings.TrimSpace(pf.DeferReason),
		ExternallyExposed: pf.ExternallyExposed,
		ActiveCVEs:        append([]string(nil), pf.ActiveCVEs...),
		BypassSoak:        pf.BypassSoak,
		BypassSoakReason:  strings.TrimSpace(pf.BypassSoakReason),
	}
}

func (p *DependencyScanPoller) recordPackageSnapshot(snap PackageScanSnapshot) {
	key := fmt.Sprintf("%s|%s|%s|%s", snap.TenantNamespace, snap.Repo, snap.Manager, snap.PackageName)
	p.snapMu.Lock()
	p.snapshots[key] = snap
	p.snapMu.Unlock()
}

func (p *DependencyScanPoller) persistScanCursor(
	ctx context.Context,
	namespace, automationName, triggerName string,
	res *DependencyScanResult,
) {
	if p.cursorStore == nil || res == nil {
		return
	}
	summary := map[string]any{
		"repo":              res.Repo,
		"scannedFiles":      res.ScannedFiles,
		"extractedDeps":     res.ExtractedDeps,
		"candidatesFound":   res.CandidatesFound,
		"preflightDeferred": len(res.PreflightDeferred),
		"createdRuns":       len(res.CreatedRuns),
		"scannedAt":         res.ScannedAt.UTC().Format(time.RFC3339),
	}
	if res.Plan != nil {
		summary["planned"] = len(res.Plan.Planned)
		summary["soaking"] = len(res.Plan.Soaking)
		summary["skipped"] = len(res.Plan.Skipped)
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return
	}
	if err := p.cursorStore.UpsertTriggerCursor(ctx, store.TriggerCursor{
		Key:       DependencyScanCursorStorageKey(namespace, automationName, triggerName),
		Cursor:    string(raw),
		UpdatedAt: res.ScannedAt,
	}); err != nil && p.logger != nil {
		p.logger.Warn("dependencyScan persist trigger cursor failed",
			slog.String("automation", automationName),
			slog.String("trigger", triggerName),
			slog.Any("error", err),
		)
	}
}

func candidateLookupKey(dep upgrades.Dependency, newVer, newDig string) string {
	return fmt.Sprintf("%s|%d|%s|%s|%s", dep.File, dep.Line, dep.PackageName, newVer, newDig)
}

func aggregatePlannedPreflight(prop upgrades.PlannedUpgrade, byCand map[string]upgrades.PreflightSignals) upgrades.PreflightSignals {
	agg := upgrades.PreflightSignals{Healthy: true}
	var (
		exposures []string
		cves      []string
		reasons   []string
	)
	for _, ch := range prop.Changes {
		pf, ok := byCand[candidateLookupKey(ch.Dependency, ch.NewVersion, ch.NewDigest)]
		if !ok {
			continue
		}
		if agg.Workload == "" {
			agg.Workload = pf.Workload
		}
		if agg.WorkloadNamespace == "" {
			agg.WorkloadNamespace = pf.WorkloadNamespace
		}
		if !pf.Healthy {
			agg.Healthy = false
		}
		if pf.Deferred {
			agg.Deferred = true
			if agg.DeferReason == "" {
				agg.DeferReason = pf.DeferReason
			}
		}
		if pf.ExternallyExposed {
			agg.ExternallyExposed = true
			exposures = append(exposures, pf.ExposureSources...)
		}
		if len(pf.ActiveCVEs) > 0 {
			cves = append(cves, pf.ActiveCVEs...)
		}
		if pf.PriorityBoost > agg.PriorityBoost {
			agg.PriorityBoost = pf.PriorityBoost
		}
		if pf.BypassSoak {
			agg.BypassSoak = true
			if pf.BypassSoakReason != "" {
				reasons = append(reasons, pf.BypassSoakReason)
			}
		}
	}
	if len(exposures) > 0 {
		sort.Strings(exposures)
		agg.ExposureSources = slices.Compact(exposures)
	}
	if len(cves) > 0 {
		sort.Strings(cves)
		agg.ActiveCVEs = slices.Compact(cves)
	}
	if len(reasons) > 0 {
		sort.Strings(reasons)
		agg.BypassSoakReason = strings.Join(slices.Compact(reasons), ",")
	}
	return agg
}

func buildUpgradeRunInput(
	repoSlug string,
	prop upgrades.PlannedUpgrade,
	spec *faberv1beta1.DependencyScanTrigger,
	pf upgrades.PreflightSignals,
	sourceByCand map[string]string,
	manualTrigger bool,
) upgrades.RunInput {
	envSet := make(map[string]struct{})
	hintSet := make(map[string]struct{})
	for _, ch := range prop.Changes {
		for _, k := range ch.Dependency.DeployedEnvKeys {
			if trimmed := strings.TrimSpace(k); trimmed != "" {
				envSet[trimmed] = struct{}{}
			}
		}
		for _, src := range ch.Dependency.ChartSources {
			if trimmed := strings.TrimSpace(src); trimmed != "" {
				hintSet[trimmed] = struct{}{}
			}
		}
		if src := strings.TrimSpace(sourceByCand[candidateLookupKey(ch.Dependency, ch.NewVersion, ch.NewDigest)]); src != "" {
			hintSet[src] = struct{}{}
		}
	}
	envKeys := make([]string, 0, len(envSet))
	for k := range envSet {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)

	hints := make([]string, 0, len(hintSet))
	for h := range hintSet {
		hints = append(hints, h)
	}
	sort.Strings(hints)

	var fanOut *upgrades.FanOutInfo
	if prop.FanOutStrategy != upgrades.FanOutStrategyNone || len(prop.AffectedReleases) > 0 {
		threshold := 0
		if spec != nil {
			threshold = int(spec.EffectiveFanOutThreshold())
		}
		fanOut = &upgrades.FanOutInfo{
			Strategy:         prop.FanOutStrategy,
			Threshold:        threshold,
			AffectedReleases: append([]string(nil), prop.AffectedReleases...),
		}
	}

	return upgrades.RunInput{
		Repo:              repoSlug,
		Key:               prop.Key,
		Kind:              prop.Kind,
		GroupName:         prop.GroupName,
		PackageName:       prop.PackageName,
		UpdateType:        prop.UpdateType,
		Changes:           prop.Changes,
		FastPathEligible:  prop.FastPathEligible && pf.Healthy && !prop.ProtectedPath,
		ProtectedPath:     prop.ProtectedPath,
		RequiresHITL:      prop.RequiresHITL,
		SoakBypassed:      prop.SoakBypassed || pf.BypassSoak,
		BypassSoakReason:  firstNonEmpty(prop.BypassSoakReason, pf.BypassSoakReason),
		ManualTrigger:     manualTrigger,
		FanOut:            fanOut,
		Wave:              prop.Wave,
		WaveLabel:         prop.WaveLabel,
		DeployedEnvKeys:   envKeys,
		UpstreamRepoHints: hints,
		PreflightSignals:  pf,
	}
}

func sanitizeUpgradeDedupeSegment(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "pkg"
	}
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-")
	}
	return out
}

func parseOCICredentialsForPoller(raw string, allowedRegistries []string) map[string]ocitool.RegistryCredentials {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var dockerCfg struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if strings.HasPrefix(trimmed, "{") && json.Unmarshal([]byte(trimmed), &dockerCfg) == nil && len(dockerCfg.Auths) > 0 {
		out := make(map[string]ocitool.RegistryCredentials, len(dockerCfg.Auths))
		for host, entry := range dockerCfg.Auths {
			u, pw := entry.Username, entry.Password
			if u == "" && pw == "" && entry.Auth != "" {
				if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth)); err == nil {
					if parts := strings.SplitN(string(decoded), ":", 2); len(parts) == 2 {
						u, pw = parts[0], parts[1]
					}
				}
			}
			normHost := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(host), "https://"), "http://")
			normHost = strings.SplitN(normHost, "/", 2)[0]
			if normHost != "" {
				out[normHost] = ocitool.RegistryCredentials{Username: u, Password: pw}
			}
		}
		return out
	}

	var cred ocitool.RegistryCredentials
	if user, pass, hasColon := strings.Cut(trimmed, ":"); hasColon && !strings.ContainsAny(user, " \t\n") {
		cred = ocitool.RegistryCredentials{Username: user, Password: pass}
	} else {
		cred = ocitool.RegistryCredentials{BearerToken: trimmed}
	}
	out := make(map[string]ocitool.RegistryCredentials, len(allowedRegistries))
	for _, host := range allowedRegistries {
		if h := strings.TrimSpace(host); h != "" {
			out[h] = cred
		}
	}
	return out
}
