package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/k8stool"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/operator/multicluster"
	"github.com/faberops/faber/internal/operator/ownership"
	gitopspolicy "github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/operator/trust"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
)

const (
	concurrencyRequeue     = 10 * time.Second
	maxStatusErrorLen      = 2000
	defaultReconcileWorker = 4
	maxCompletedKeyCache   = 4096
	defaultCancelPollEvery = 2 * time.Second
)

// LLMClientFactory constructs an llm.Client for a resolved llm Connector.
type LLMClientFactory func(cfg llm.ClientConfig) (llm.Client, error)

// AutomationRunReconciler orchestrates v1beta1 AutomationRun lifecycle transitions
// (Pending -> Settling -> Running -> Verifying -> WaitingApproval ->
// Succeeded/Failed/Skipped/Cancelled), wires runner batch compaction, seals
// AutomationRun.status.evidence via effective.ComputeVerdictDigest, enforces
// effective.ValidateEvidenceForMutation fail-closed before any mutating action,
// dispatches routes through action.Router (including server-side dryRun=All),
// and drives evidence-gated trust promotion and automatic demotion on
// Automation.status.trust[].
type AutomationRunReconciler struct {
	client.Client
	APIReader                   client.Reader
	Scheme                      *runtime.Scheme
	RESTMapper                  meta.RESTMapper
	DynamicClient               dynamic.Interface
	Clientset                   kubernetes.Interface
	RESTConfig                  *rest.Config
	K8sImpersonation            action.ImpersonationConfig
	LogFetcher                  k8stool.LogFetcher
	ClusterPool                 *multicluster.Pool
	Store                       store.Store
	Metrics                     *observability.Metrics
	Audit                       *observability.AuditLogger
	CEL                         *trigger.CELEvaluator
	Assembler                   *gitopscontext.Assembler
	CancelRegistry              *CancelRegistry
	SandboxProvider             runner.SandboxProvider
	SandboxFactory              SandboxProviderFactory
	SandboxEndpointResolver     sandbox.EndpointResolver
	DiffEvaluator               *gitopspolicy.Evaluator
	ForgeFactory                forge.Factory
	ReleaseNotesFetcher         func(ctx context.Context, req forge.ReleaseNotesRequest) (*forge.ReleaseNotes, error)
	UpstreamBriefBuilder        UpstreamBriefBuilder
	Attribution                 *forge.Attribution
	RouteExecutor               *RouteExecutor
	PreCheckEvaluator           *precheck.Evaluator
	OwnershipResolver           *ownership.Resolver
	K8sActionExecutor           *action.K8sActionExecutor
	WebhookExecutor             *action.WebhookExecutor
	PostCheckRunner             *action.PostCheckRunner
	Notifier                    EventNotifier
	LLMClientFactory            LLMClientFactory
	HTTPClient                  *http.Client
	CodeMode                    *runner.CodeModeConfig
	Compaction                  *runner.CompactionConfig
	WatchNamespaces             []string
	AllowCrossNamespaceRefs     bool
	AllowPrivateToolsForTesting bool
	LearningEnabled             bool
	MemoryEnabled               bool
	GlobalMaxCostUSD24h         float64
	NamespaceMaxCostUSD24h      float64
	GlobalCircuitAlertCooldown  time.Duration
	MaxConcurrentReconciles     int
	CancelPollInterval          time.Duration
	StartupSweepDone            <-chan struct{}
	Logger                      *slog.Logger
	Now                         func() time.Time

	execMu                   sync.Mutex
	activeKeys               map[string]struct{}
	completedKeys            map[string]struct{}
	completedRing            []string
	policyActiveSlots        map[string]map[string]struct{}
	reviewAnswers            *action.ReviewAnswerTracker
	spendMu                  sync.Mutex
	reservedGlobalCostUSD    float64
	reservedNamespaceCostUSD map[string]float64
	alertMu                  sync.Mutex
	circuitAlertSent         map[string]time.Time
}

// Reconcile drives one AutomationRun toward its terminal phase.
func (r *AutomationRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := r.reconcile(ctx, req)
	if conflictRes, ok := handleStatusConflict(err, r.logger(), "AutomationRun", req); ok {
		return conflictRes, nil
	}
	return res, err
}

// DemoteAutomationTrustOnPRRevert implements forge.PRFeedbackSyncerConfig.OnPRRevert,
// immediately demoting earned trust on Automation.status.trust[] and recording
// audit and circuit metrics when a merged pull request is reverted.
func (r *AutomationRunReconciler) DemoteAutomationTrustOnPRRevert(
	ctx context.Context,
	namespace, automationName string,
	prNumber int,
	detail string,
) error {
	err := DemoteAutomationTrustOnPRRevert(ctx, r.Client, r.Now, namespace, automationName, prNumber, detail)
	if err != nil {
		return err
	}
	if r.Metrics != nil {
		r.Metrics.IncCircuitBreakerTrip(automationName, observability.CircuitBreakerScopePolicy, "pr_revert")
	}
	if r.Audit != nil {
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventCircuitBreakerTripped,
			Namespace: namespace,
			Policy:    automationName,
			Outcome:   "demoted",
			Reason:    "pr_revert",
			Details: map[string]any{
				"prNumber": prNumber,
				"detail":   strings.TrimSpace(detail),
			},
		})
	}
	return nil
}

func (r *AutomationRunReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.StartupSweepDone != nil {
		select {
		case <-r.StartupSweepDone:
		case <-ctx.Done():
			return ctrl.Result{}, ctx.Err()
		}
	}

	var run faberv1beta1.AutomationRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if run.Status.Phase.IsTerminal() {
		return ctrl.Result{}, r.reconcileReviewAnswer(ctx, &run)
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	logger := r.logger()

	preRunID := resolveRunID(&run)
	execKey := runExecutionKey(&run, preRunID)
	if r.isCompletedKey(execKey) {
		return ctrl.Result{}, nil
	}
	if termRun, ok := r.findTerminalStoreRun(ctx, &run, preRunID); ok {
		if err := r.syncCRStatusFromStoreRun(ctx, &run, termRun, nil); err != nil {
			return ctrl.Result{}, err
		}
		r.markCompletedKey(execKey)
		return ctrl.Result{}, nil
	}
	if run.Status.Phase == faberv1beta1.RunPhaseWaitingApproval {
		return r.reconcileWaitingApproval(ctx, &run, preRunID, execKey, now)
	}
	if cpRunID, hasCP := r.resolveCheckpointRunID(ctx, &run, preRunID); hasCP {
		return r.reconcileWaitingApproval(ctx, &run, cpRunID, execKey, now)
	}
	if r.isCancellationRequested(&run, preRunID) {
		return ctrl.Result{}, r.cancelRun(ctx, &run, run.Spec.AutomationRef.Name, preRunID, now, now, 0, 0, nil)
	}

	var auto faberv1beta1.Automation
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AutomationRef.Name}, &auto); err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, nil, nil, preRunID, now, fmt.Errorf("load Automation %q: %w", run.Spec.AutomationRef.Name, err))
	}

	// 0. Enforce global kill switch before waking any LLM or sandbox.
	if paused, pauseMsg, err := r.checkSystemPaused(ctx); err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &auto, nil, preRunID, now, err)
	} else if paused {
		return ctrl.Result{}, r.skipRun(ctx, &run, &auto, preRunID, now, reasonSystemPaused, pauseMsg)
	}

	if auto.Spec.Suspended && !isInteractiveTrigger(run.Spec.TriggerSource) {
		return ctrl.Result{}, r.skipRun(ctx, &run, &auto, preRunID, now, "AutomationSuspended", "skipped because Automation is suspended")
	}

	// 1. Resolve Playbook, Connectors, Repositories, TargetClusters, TrustPolicy,
	//    and build the canonical EffectiveAutomation seam.
	resolved, err := ResolveAutomation(ctx, r.Client, &auto, ResolveOptions{
		Now: now,
	})
	if err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &auto, nil, preRunID, now, fmt.Errorf("resolve Automation %q: %w", auto.Name, err))
	}
	pb := resolved.Playbook
	repo := resolved.PrimaryRepo
	eff := resolved.Effective

	// 1a. Compute dedupe key via CEL override if spec.dedupeKey was omitted.
	effectiveDedupeKey := strings.TrimSpace(run.Spec.DedupeKey)
	if effectiveDedupeKey == "" && eff.DedupeKeyExpr != "" && run.Spec.Input != nil && len(run.Spec.Input.Raw) > 0 {
		celEval := r.CEL
		if celEval == nil {
			if created, cerr := trigger.NewCELEvaluator(); cerr == nil {
				celEval = created
			}
		}
		if celEval != nil {
			var inputMap map[string]any
			if json.Unmarshal(run.Spec.Input.Raw, &inputMap) == nil && inputMap != nil {
				if derived, derr := celEval.EvalDedupeKey(eff.DedupeKeyExpr, inputMap); derr == nil && strings.TrimSpace(derived) != "" {
					effectiveDedupeKey = strings.TrimSpace(derived)
				}
			}
		}
	}

	// 1b. Enforce PR settle debounce (AnnotationPRSettleUntil) or reactive
	//     settleWindow, unless bypassed by an explicit authorized PR comment command.
	if !hasPRCommandAnnotation(&run) {
		if prSettleUntil, ok := parsePRSettleUntil(&run); ok && now.Before(prSettleUntil) {
			if run.Status.Phase != faberv1beta1.RunPhaseSettling {
				run.Status.ObservedGeneration = run.Generation
				run.Status.Phase = faberv1beta1.RunPhaseSettling
				if preRunID != "" && run.Status.TranscriptRef == "" {
					run.Status.TranscriptRef = preRunID
				}
				meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
					Type:               conditionTypeReady,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: run.Generation,
					Reason:             "Settling",
					Message:            fmt.Sprintf("waiting for PR settle debounce until %s", prSettleUntil.UTC().Format(time.RFC3339)),
				})
				if err := r.updateRunStatus(ctx, &run); err != nil {
					return ctrl.Result{}, err
				}
			}
			return ctrl.Result{RequeueAfter: requeueDelayUntil(prSettleUntil, now)}, nil
		}

		if eff.Limits.SettleWindow > 0 && isReactiveEventTrigger(run.Spec.TriggerSource) {
			settleUntil := run.CreationTimestamp.Add(eff.Limits.SettleWindow)
			if !run.CreationTimestamp.IsZero() && now.Before(settleUntil) {
				if run.Status.Phase != faberv1beta1.RunPhaseSettling {
					run.Status.ObservedGeneration = run.Generation
					run.Status.Phase = faberv1beta1.RunPhaseSettling
					if preRunID != "" && run.Status.TranscriptRef == "" {
						run.Status.TranscriptRef = preRunID
					}
					meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
						Type:               conditionTypeReady,
						Status:             metav1.ConditionFalse,
						ObservedGeneration: run.Generation,
						Reason:             "Settling",
						Message:            fmt.Sprintf("waiting for settleWindow until %s", settleUntil.UTC().Format(time.RFC3339)),
					})
					if err := r.updateRunStatus(ctx, &run); err != nil {
						return ctrl.Result{}, err
					}
				}
				return ctrl.Result{RequeueAfter: requeueDelayUntil(settleUntil, now)}, nil
			}

			cleared, err := r.checkPostSettleCondition(ctx, &auto, pb, &run, preRunID, now)
			if err != nil {
				return ctrl.Result{}, err
			}
			if cleared {
				return ctrl.Result{}, nil
			}
		}
	}

	// 2. Enforce open-PR dedupe guard and cooldown window before calling any LLM.
	if skippedOpenPR, err := r.skipIfOpenPRExists(ctx, &auto, repo, &run, effectiveDedupeKey, preRunID, now); err != nil {
		return ctrl.Result{}, err
	} else if skippedOpenPR {
		return ctrl.Result{}, nil
	}

	if cooledDown, err := r.isCooledDown(ctx, &auto, eff.Limits, &run, effectiveDedupeKey, preRunID, now); err != nil {
		return ctrl.Result{}, err
	} else if cooledDown {
		return ctrl.Result{}, r.skipRun(ctx, &run, &auto, preRunID, now, "Cooldown", "skipped due to automation cooldown window")
	}

	// 2a. Deterministic $0.00 Ownership resolution BEFORE repo validation or any LLM call.
	var (
		ownershipResult ownership.Resolution
		ownershipDur    time.Duration
	)
	if wl, ok := ownership.ExtractWorkloadFromRun(&run); ok {
		ownStart := time.Now()
		ownRes, ownErr := r.resolveWorkloadOwnership(ctx, auto.Namespace, wl, resolved.Repositories, logger)
		ownershipDur = time.Since(ownStart)
		if ownErr != nil {
			logger.Warn("deterministic ownership resolution failed",
				slog.String("automation", auto.Name),
				slog.String("workload", wl.Name),
				slog.Any("error", ownErr),
			)
		} else if ownRes.Resolved {
			ownershipResult = ownRes
			if repo == nil && ownRes.Repository != nil {
				repo = ownRes.Repository
				resolved.PrimaryRepo = ownRes.Repository
			}
		}
	}

	// Validate cross-namespace sandbox template reference and repo requirements.
	if err := validateRepositorySandboxNamespace(run.Namespace, r.AllowCrossNamespaceRefs, repo); err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, preRunID, now, err)
	}
	tier1Cfg := resolveTier1Config(repo, &auto, pb)
	if repo == nil && (tier1Cfg.enabled || hasOpenPRPlaybookAction(pb)) {
		return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, preRunID, now, errors.New("spec.repositoryRefs is required when sandbox validation or pull request actions are enabled"))
	}

	// 2b. Enforce global 24h USD spend cap, namespace 24h cap, and consecutive-failure circuit breaker.
	tripped, releaseSpend, err := r.checkCircuitBreakers(ctx, &auto, resolved.Connectors, eff.Limits, &run, preRunID, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if tripped {
		return ctrl.Result{}, nil
	}
	defer releaseSpend()

	// 3. Atomically enforce maxConcurrent across concurrent reconcile workers.
	maxConcurrent := eff.Limits.EffectiveMaxConcurrent()
	slotClaimed, activeCount, err := r.tryClaimPolicySlot(ctx, run.Namespace, auto.Name, run.Name, maxConcurrent)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !slotClaimed {
		if run.Status.Phase == "" {
			run.Status.ObservedGeneration = run.Generation
			run.Status.Phase = faberv1beta1.RunPhasePending
			if preRunID != "" && run.Status.TranscriptRef == "" {
				run.Status.TranscriptRef = preRunID
			}
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               conditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: run.Generation,
				Reason:             "WaitingConcurrency",
				Message:            fmt.Sprintf("waiting for concurrency slot (%d/%d active)", activeCount, maxConcurrent),
			})
			if err := r.updateRunStatus(ctx, &run); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: concurrencyRequeue}, nil
	}
	defer r.releasePolicySlot(run.Namespace, auto.Name, run.Name)

	// 4. Transition to Running and persist initial store record.
	plannedTier := 0
	if tier1Cfg.enabled || r.SandboxProvider != nil {
		plannedTier = 1
	}

	runID := preRunID
	if runID == "" {
		runID = uuid.NewString()
	}

	if !r.tryClaimExecution(execKey) {
		return ctrl.Result{}, nil
	}
	defer r.releaseExecution(execKey)

	if r.isAlreadyTerminalInStore(ctx, &run, runID) {
		r.markCompletedKey(execKey)
		return ctrl.Result{}, nil
	}
	if r.isCancellationRequested(&run, runID) {
		return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, now, 0, plannedTier, nil)
	}

	startedAt := metav1.NewTime(now)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseRunning
	run.Status.StartedAt = &startedAt
	run.Status.TranscriptRef = runID
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "Running",
		Message:            "executing automation run",
	})
	if err := r.updateRunStatus(ctx, &run); err != nil {
		return ctrl.Result{}, err
	}
	r.reactRunStarted(ctx, resolved, &run)
	if strings.TrimSpace(run.Spec.DedupeKey) == "" && effectiveDedupeKey != "" {
		run.Spec.DedupeKey = effectiveDedupeKey
	}

	var inputRaw []byte
	if run.Spec.Input != nil {
		inputRaw = run.Spec.Input.Raw
	}

	repoName := ""
	if repo != nil {
		repoName = repo.Name
	}
	modelPrimary := eff.Model.Primary

	storeRun := &store.Run{
		ID:            runID,
		Namespace:     run.Namespace,
		Name:          run.Name,
		PolicyName:    auto.Name,
		RepoName:      repoName,
		DedupeKey:     run.Spec.DedupeKey,
		TriggerSource: run.Spec.TriggerSource,
		Phase:         string(faberv1beta1.RunPhaseRunning),
		Tier:          plannedTier,
		DryRun:        run.Spec.DryRun,
		TrustDecision: resolveStoreRunTrustDecision(&auto, resolved, &run),
		InputJSON:     string(inputRaw),
		ModelPrimary:  modelPrimary,
		StartedAt:     now,
	}
	if r.Store != nil {
		if err := r.Store.CreateRun(ctx, storeRun); err != nil {
			if updateErr := r.Store.UpdateRun(ctx, storeRun); updateErr != nil {
				return ctrl.Result{}, fmt.Errorf("controller: persist starting run: %w", err)
			}
		}
	}

	if r.Metrics != nil {
		r.Metrics.IncActiveRuns(auto.Name, plannedTier)
		defer r.Metrics.DecActiveRuns(auto.Name, plannedTier)
	}

	execCtx, execCancel := context.WithCancel(ctx)
	cancelWatcherDone := r.startRemoteCancelWatcher(execCtx, execCancel, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, runID)
	defer func() {
		execCancel()
		<-cancelWatcherDone
	}()
	if r.CancelRegistry != nil {
		r.CancelRegistry.Register(runID, execCancel)
		defer r.CancelRegistry.Unregister(runID)
	}

	var stepCounter atomic.Int64
	nextSeq := func() int {
		return int(stepCounter.Add(1))
	}

	// 4b. Deterministic $0.00 PreCheck before waking any LLM loop.
	preCheckShortCircuited, preCheckEvidence, preCheckErr := r.evaluateRunPreChecks(execCtx, &auto, pb, repo, &run, storeRun, runID, now, nextSeq, logger)
	if preCheckErr != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, preCheckErr)
	}
	if preCheckShortCircuited {
		r.reactRunSucceeded(ctx, resolved, &run, runSuccessOutcomeNothingToChange)
		r.markCompletedKey(execKey)
		return ctrl.Result{}, nil
	}

	// 4c. Record deterministic $0.00 ownership resolution step and prompt context before calling the LLM.
	var ownershipPrompt string
	if ownershipResult.Resolved {
		ownershipPrompt = ownership.FormatPromptContext(ownershipResult)
		appendStepAndPublish(execCtx, r.Store, logger, auto.Name, &store.RunStep{
			RunID: runID,
			Seq:   nextSeq(),
			Kind:  store.StepKindPreCheck,
			Name:  "ownership_resolve",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"workload":         ownershipResult.Workload,
				"repositoryName":   ownershipResult.RepositoryName,
				"deployRepoUrl":    ownershipResult.DeployRepoURL,
				"deployPath":       ownershipResult.DeployPath,
				"sourceRepoUrl":    ownershipResult.SourceRepoURL,
				"sourcePath":       ownershipResult.SourcePath,
				"commitSha":        ownershipResult.CommitSHA,
				"resolutionSource": ownershipResult.ResolutionSource,
				"gitopsTool":       ownershipResult.GitOpsTool,
				"gitopsResource":   ownershipResult.GitOpsResource,
				"durationMs":       ownershipDur.Milliseconds(),
			}),
			DurationMs: ownershipDur.Milliseconds(),
		})
	}

	// 5. Collect upstream code/OCI/changelog diff evidence BEFORE fast-path
	//    evaluation so both $0 fast-path and LLM upgrades share one fetch and
	//    upstream code/config/runtime changes gate fast-path escalation.
	upgradeInput, isUpgradeRun := upgrades.ParseRunInput(inputRaw)

	var (
		upstreamBrief     *upgrades.UpstreamBrief
		upstreamBriefMD   []byte
		upstreamPRSummary string
	)
	if isUpgradeRun {
		upstreamBrief, upstreamBriefMD = r.collectUpstreamDiffEvidence(execCtx, repo, &auto, pb, upgradeInput, runID, nextSeq, logger)
		if upstreamBrief != nil {
			upstreamPRSummary = upstreamBrief.RenderPRSummary()
		}
	}

	sandboxProvider, upstreamSummary, err := r.resolveSandboxProvider(execCtx, repo, &auto, pb, &run, runID, inputRaw, upstreamBriefMD, tier1Cfg, nextSeq, logger)
	if err != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, err)
	}

	var (
		tier1Res          *Tier1ExecutionResult
		res               *runner.RunResult
		runErr            error
		fastPathCompleted bool
		escalationNote    string
		fanOutMatrix      string
	)

	if isUpgradeRun && isFastPathUpgradeEligible(upgradeInput) {
		if needsEsc, escDetail := upstreamBriefRequiresEscalation(upstreamBrief); needsEsc {
			escalationNote = escDetail
			r.recordUpgradeEscalationStep(execCtx, auto.Name, runID, nextSeq, "upstream_code_changes_detected", escDetail, now, logger)
		} else {
			fastPathProvider := sandboxProvider
			if fastPathProvider == nil {
				fastPathProvider = r.fastPathForgeWorkspace(execCtx, repo, logger)
			}
			var fastErr error
			if fastPathProvider != nil {
				fastPathCompleted, res, tier1Res, escalationNote, fastErr = r.tryFastPathUpgrade(
					execCtx, fastPathProvider, upgradeInput, &auto, runID, tier1Cfg, nextSeq, logger,
				)
			}
			if fastErr != nil {
				if r.wasCancelled(ctx, execCtx, &run, runID) {
					return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
				}
				return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, fastErr)
			}
		}
	}

	var (
		assembled *gitopscontext.AssembledContext
		eng       *runner.Runner
		runGov    *governor.Governor
	)
	needLLMClient := !fastPathCompleted || (strings.TrimSpace(eff.Model.Verifier) != "" && auto.Spec.Trust != faberv1beta1.TrustLevelObserve)
	if needLLMClient {
		if !fastPathCompleted && resolved.LLMConnector != nil && strings.TrimSpace(eff.Model.Primary) == "" {
			return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, errors.New("run requires a model, but the effective primary model is empty (set spec.overrides.model or llm Connector spec.config.model)"))
		}
		llmClient, llmErr := r.buildLLMClient(execCtx, auto.Namespace, resolved.LLMConnector)
		if llmErr != nil {
			if !fastPathCompleted {
				if r.wasCancelled(ctx, execCtx, &run, runID) {
					return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
				}
				return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, llmErr)
			}
		} else {
			limitsSpec := limitsSpecFromEffective(eff.Limits)
			govCfg, govErr := governor.ConfigFromLimits(limitsSpec)
			if govErr != nil {
				return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, fmt.Errorf("build run governor: %w", govErr))
			}
			runGov = governor.New(govCfg)
			codeModeCfg := r.effectiveCodeModeConfig()
			compactionCfg := r.effectiveCompactionConfig()
			eng = &runner.Runner{
				LLM:        llmClient,
				Store:      r.Store,
				Metrics:    r.Metrics,
				Logger:     logger,
				CodeMode:   codeModeCfg,
				Compaction: compactionCfg,
			}
		}
	}

	asm := r.Assembler
	if asm == nil {
		asm = &gitopscontext.Assembler{
			K8sReader:       r.Client,
			Store:           r.Store,
			LearningEnabled: r.LearningEnabled,
			MemoryEnabled:   r.MemoryEnabled,
			RulesFetcher:    gitopscontext.NewForgeRulesFetcher(r.Client, r.HTTPClient, r.Metrics),
			Logger:          logger,
		}
	}
	assembled, err = asm.Assemble(execCtx, gitopscontext.AssembleRequest{
		Repository: repo,
		Automation: &auto,
		Playbook:   pb,
		Run:        &run,
	})
	if err != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, err)
	}
	if preCheckEvidence != "" {
		assembled.UserMessage += preCheckEvidence
	}
	if ownershipPrompt != "" {
		assembled.UserMessage += ownershipPrompt
	}

	if !fastPathCompleted {
		if isUpgradeRun {
			triagePrompt, matrix := r.runEscalatedFanOutTriage(execCtx, pb, upgradeInput, auto.Name, runID, escalationNote, nextSeq, logger)
			assembled.UserMessage += triagePrompt
			fanOutMatrix = matrix
		}

		tools, toolsErr := r.buildTools(execCtx, &auto, pb, resolved.Connectors, resolved.TargetClusters)
		if toolsErr != nil {
			if r.wasCancelled(ctx, execCtx, &run, runID) {
				return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
			}
			return ctrl.Result{}, r.failRun(ctx, &run, &auto, resolved.Connectors, runID, now, toolsErr)
		}

		var inputSchema []byte
		if pb.Spec.InputSchema != nil {
			inputSchema = pb.Spec.InputSchema.Raw
		}
		outputSchema := eff.OutputSchema

		beforeSandboxClose := func(hookCtx context.Context, sess runner.SandboxSession, _ *runner.RunResult) error {
			t1Sess, ok := sess.(sandbox.Tier1Session)
			if !ok {
				return nil
			}
			extractStart := time.Now()
			diff, diffErr := t1Sess.ExtractDiff(hookCtx)
			extractDur := time.Since(extractStart)
			if r.Metrics != nil {
				r.Metrics.ObserveExtractDiffDuration(auto.Name, extractDur)
			}
			filesChanged := 0
			linesChanged := 0
			if diff != nil {
				filesChanged = diff.ChangedFiles
				linesChanged = diff.ChangedLines
			}
			extractPayload := map[string]any{
				"filesChanged": filesChanged,
				"linesChanged": linesChanged,
				"durationMs":   extractDur.Milliseconds(),
			}
			if diffErr != nil {
				extractPayload["error"] = diffErr.Error()
			}
			appendStepAndPublish(hookCtx, r.Store, logger, auto.Name, &store.RunStep{
				RunID:       runID,
				Seq:         nextSeq(),
				Kind:        store.StepKindExtractDiff,
				Name:        "extract_diff",
				PayloadJSON: marshalJSONOrEmpty(extractPayload),
				DurationMs:  extractDur.Milliseconds(),
			})
			if diffErr != nil {
				t1Sess.SetOutcome("diff_failed")
				return fmt.Errorf("extract sandbox diff: %w", diffErr)
			}

			captured := &Tier1ExecutionResult{
				Diff:               diff,
				SandboxClass:       tier1Cfg.sandboxClass,
				ValidatorCommand:   strings.Join(tier1Cfg.validationCommands, " && "),
				FanOutImpactMatrix: fanOutMatrix,
			}
			shouldValidate := captured.HasChanges() || (hasReviewPRPlaybookAction(pb) && len(tier1Cfg.validationCommands) > 0)
			if shouldValidate {
				valRes, valErr := t1Sess.RunValidation(hookCtx, tier1Cfg.validationCommands)
				if valErr != nil {
					t1Sess.SetOutcome("validation_error")
					return fmt.Errorf("run sandbox validation: %w", valErr)
				}
				captured.Validation = valRes
				if !valRes.Passed {
					t1Sess.SetOutcome("validation_failed")
				}

				if r.Store != nil && runID != "" {
					if diff.UnifiedDiff != "" {
						diffArt := &store.Artifact{
							RunID:       runID,
							Kind:        store.ArtifactKindGitDiff,
							ContentType: "text/x-diff",
							Body:        []byte(diff.UnifiedDiff),
						}
						if putErr := r.Store.PutArtifact(hookCtx, diffArt); putErr != nil {
							logger.Warn("store git_diff artifact failed", slog.Any("error", putErr))
						} else {
							captured.DiffArtifactID = diffArt.ID
						}
					}
					if valRes != nil && valRes.Log != "" {
						valArt := &store.Artifact{
							RunID:       runID,
							Kind:        store.ArtifactKindValidationLog,
							ContentType: "text/plain",
							Body:        []byte(valRes.Log),
						}
						if putErr := r.Store.PutArtifact(hookCtx, valArt); putErr != nil {
							logger.Warn("store validation_log artifact failed", slog.Any("error", putErr))
						} else {
							captured.ValidationArtifactID = valArt.ID
						}
					}
				}
			}
			if isUpgradeRun {
				_, _, captured.RenderedDiffSummary = inspectRenderedDiffSafety(diff, captured.Validation, false)
			}
			tier1Res = captured
			return nil
		}

		var beforeLoop func(ctx context.Context, session runner.SandboxSession) (string, error)
		if tier1Cfg.enabled && hasReviewPRPlaybookAction(pb) && len(tier1Cfg.validationCommands) > 0 {
			beforeLoop = func(hookCtx context.Context, sess runner.SandboxSession) (string, error) {
				t1Sess, ok := sess.(*sandbox.Session)
				if !ok || t1Sess == nil {
					return "", nil
				}
				gatherStart := time.Now()
				valRes, valErr := t1Sess.RunValidation(hookCtx, tier1Cfg.validationCommands)
				gatherDur := time.Since(gatherStart)
				passed := valErr == nil && valRes != nil && valRes.Passed
				logSnippet := ""
				if valRes != nil {
					logSnippet = strings.TrimSpace(valRes.Log)
					if len(logSnippet) > 3000 {
						logSnippet = logSnippet[len(logSnippet)-3000:]
					}
				}
				appendStepAndPublish(hookCtx, r.Store, logger, auto.Name, &store.RunStep{
					RunID: runID,
					Seq:   nextSeq(),
					Kind:  store.StepKindSandboxExec,
					Name:  "gather_pr_checks",
					PayloadJSON: marshalJSONOrEmpty(map[string]any{
						"passed":     passed,
						"commands":   tier1Cfg.validationCommands,
						"durationMs": gatherDur.Milliseconds(),
						"error":      errStringOrEmpty(valErr),
						"output":     logSnippet,
					}),
					DurationMs: gatherDur.Milliseconds(),
				})
				if valErr != nil || valRes == nil {
					return "", valErr
				}
				var b strings.Builder
				b.WriteString("## Deterministic Gather Checks (Pre-Run)\n\n")
				if valRes.Passed {
					fmt.Fprintf(&b, "Offline PR validation (%s) PASSED before Turn 1. You do not need to re-run these checks unless you modify files.\n", strings.Join(tier1Cfg.validationCommands, " && "))
				} else {
					fmt.Fprintf(&b, "Offline PR validation (%s) REPORTED FINDINGS before Turn 1:\n\n%s\n", strings.Join(tier1Cfg.validationCommands, " && "), logSnippet)
				}
				return b.String(), nil
			}
		}

		var beforeSubmit func(ctx context.Context, output json.RawMessage, session runner.SandboxSession) (string, error)
		if tier1Cfg.enabled {
			beforeSubmit = func(hookCtx context.Context, _ json.RawMessage, sess runner.SandboxSession) (string, error) {
				if sess == nil {
					return "", nil
				}
				t1Sess, ok := sess.(*sandbox.Session)
				if !ok {
					return "", nil
				}
				diff, diffErr := t1Sess.ExtractDiff(hookCtx)
				if diffErr != nil {
					logger.Warn("in-loop beforeSubmit diff preview failed, deferring to post-run gate", slog.Any("error", diffErr))
					return "", nil
				}
				if !(&Tier1ExecutionResult{Diff: diff}).HasChanges() {
					return "", nil
				}
				var valRes *sandbox.ValidationResult
				if len(tier1Cfg.validationCommands) > 0 {
					var valErr error
					valRes, valErr = t1Sess.RunValidation(hookCtx, tier1Cfg.validationCommands)
					if valErr != nil {
						return fmt.Sprintf("- validator execution error: %v", valErr), nil
					}
				}
				// Use a metrics-free preview evaluator inside the in-loop check so
				// authoritative denial metrics are recorded once by the post-run gate.
				diffEval := gitopspolicy.NewEvaluator(nil)
				var protectedWorkloads []faberv1beta1.ProtectedWorkloadSelector
				if resolved.TrustPolicy != nil {
					protectedWorkloads = append(protectedWorkloads, resolved.TrustPolicy.Spec.ProtectedWorkloads...)
				}
				if repo != nil {
					protectedWorkloads = append(protectedWorkloads, repo.Spec.Guardrails.ProtectedWorkloads...)
				}
				evalRes := diffEval.Evaluate(gitopspolicy.EvalRequest{
					PolicyName:         auto.Name,
					Repository:         repo,
					Automation:         &auto,
					BlastRadius:        gitopspolicy.BlastRadiusForActions(pb.Spec.Actions),
					ProtectedWorkloads: protectedWorkloads,
					Diff:               diff,
					Validation:         valRes,
				})
				if evalRes.Allowed {
					return "", nil
				}
				var fb strings.Builder
				for _, v := range evalRes.Violations {
					if v.Path != "" {
						fmt.Fprintf(&fb, "- [%s] %s: %s\n", v.Reason, v.Path, v.Message)
					} else {
						fmt.Fprintf(&fb, "- [%s] %s\n", v.Reason, v.Message)
					}
				}
				if valRes != nil && !valRes.Passed && strings.TrimSpace(valRes.Log) != "" {
					logTail := strings.TrimSpace(valRes.Log)
					if len(logTail) > 800 {
						logTail = logTail[len(logTail)-800:]
					}
					fmt.Fprintf(&fb, "\nValidator output:\n%s\n", logTail)
				}
				return fb.String(), nil
			}
		}

		limitsSpec := limitsSpecFromEffective(eff.Limits)
		codeModeCfg := r.effectiveCodeModeConfig()
		compactionCfg := r.effectiveCompactionConfig()
		res, runErr = eng.Run(execCtx, runner.RunRequest{
			RunID:              runID,
			PolicyName:         auto.Name,
			DedupeKey:          run.Spec.DedupeKey,
			Model:              eff.Model.Primary,
			FallbackModel:      eff.Model.Fallback,
			MaxOutputTokens:    int(eff.Model.MaxOutputTokens),
			ReasoningEffort:    eff.Model.ReasoningEffort,
			RepoStandards:      assembled.RepoStandards,
			SystemPrompt:       assembled.SystemPrompt,
			UserMessage:        assembled.UserMessage,
			InputJSON:          inputRaw,
			InputSchema:        inputSchema,
			OutputSchema:       outputSchema,
			Limits:             limitsSpec,
			Governor:           runGov,
			CodeMode:           &codeModeCfg,
			Compaction:         &compactionCfg,
			Tools:              tools,
			Sandbox:            sandboxProvider,
			BeforeLoop:         beforeLoop,
			BeforeSubmit:       beforeSubmit,
			BeforeSandboxClose: beforeSandboxClose,
			NextSeq:            nextSeq,
		})
	}

	finishedAt := nowFn().UTC()
	finishedMeta := metav1.NewTime(finishedAt)
	run.Status.FinishedAt = &finishedMeta
	sandboxClaimName := ""
	actualTier := plannedTier
	if res != nil {
		run.Status.Steps = int32(res.Steps) // #nosec G115 -- step counts are bounded by governor maxSteps
		actualTier = res.Tier
		sandboxClaimName = res.SandboxClaimName
		run.Status.Usage = &faberv1beta1.TokenUsage{
			InputTokens:     res.Usage.InputTokens,
			CachedTokens:    res.Usage.CachedTokens,
			OutputTokens:    res.Usage.OutputTokens,
			ReasoningTokens: res.Usage.ReasoningTokens,
			CostUSD:         formatUSD(res.Usage.CostUSD),
		}
		storeRun.Steps = res.Steps
		storeRun.Tier = res.Tier
		storeRun.InputTokens = res.Usage.InputTokens
		storeRun.CachedTokens = res.Usage.CachedTokens
		storeRun.OutputTokens = res.Usage.OutputTokens
		storeRun.ReasoningTokens = res.Usage.ReasoningTokens
		storeRun.CostUSD = res.Usage.CostUSD
	}

	if r.wasCancelled(ctx, execCtx, &run, runID) {
		return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, finishedAt, int(run.Status.Steps), actualTier, storeRun)
	}

	if runErr != nil {
		run.Status.Phase = faberv1beta1.RunPhaseFailed
		run.Status.Error = truncateStatusText(runErr.Error())
		bindFailedReviewAnswer(&run, pb, &auto)
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             "Failed",
			Message:            run.Status.Error,
		})
		storeRun.Phase = string(faberv1beta1.RunPhaseFailed)
		storeRun.Error = runErr.Error()
		storeRun.FinishedAt = &finishedAt

		r.persistStoreRun(ctx, storeRun)
		releaseSpend()
		if err := r.updateRunStatus(ctx, &run); err != nil {
			return ctrl.Result{}, err
		}
		r.publishLifecycleEvent(ctx, runID, auto.Name, "run.updated", map[string]any{"phase": storeRun.Phase, "error": storeRun.Error})
		if r.Metrics != nil {
			r.Metrics.RecordRunCompleted(auto.Name, string(run.Status.Phase), actualTier, run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
		}
		r.reopenHalfOpenCircuit(ctx, &auto, resolved.Connectors, &run, runID, finishedAt)
		r.notifyRunFailed(ctx, &auto, resolved.Connectors, &run, runID, storeRun.Error)
		r.reactRunFailed(ctx, &auto, resolved.Repositories, resolved.Connectors, &run)
		r.markCompletedKey(execKey)
		if pubErr := r.reconcileReviewAnswer(ctx, &run); pubErr != nil {
			return ctrl.Result{}, pubErr
		}
		return ctrl.Result{}, nil
	}

	// Success path: record structured output, evaluate hard diff policy gate,
	// seal AutomationRun.status.evidence via effective.ComputeVerdictDigest,
	// run independent verifier when required, then route matched Playbook actions.
	run.Status.Phase = faberv1beta1.RunPhaseSucceeded
	if len(res.Output) > 0 {
		run.Status.Output = &apiextensionsv1.JSON{Raw: append([]byte(nil), res.Output...)}
		storeRun.OutputJSON = string(res.Output)
		extractOutputMetadata(res.Output, storeRun)
		if storeRun.SuggestedRule != "" {
			r.recordSuggestedRuleSignal(ctx, repo, auto.Name, storeRun.ID, storeRun.SuggestedRule, logger)
		}
		r.recordBronzeOutputMemory(ctx, &auto, runID, res.Output, logger)
	}

	inputsDigest := computeSHA256Digest(inputRaw)
	modelDigest := computeSHA256Digest([]byte(eff.Model.Primary + "\n" + assembled.SystemPrompt))
	egressHosts := collectEgressHosts(resolved.Connectors, repo)

	secretScanPassed := true
	var (
		evidenceInput  *effective.EvidenceInput
		evidenceStatus *faberv1beta1.EvidenceStatus
	)

	switch {
	case tier1Res.HasChanges():
		diffEval := r.DiffEvaluator
		if diffEval == nil {
			diffEval = gitopspolicy.NewEvaluator(r.Metrics)
		}
		var protectedWorkloads []faberv1beta1.ProtectedWorkloadSelector
		if resolved.TrustPolicy != nil {
			protectedWorkloads = append(protectedWorkloads, resolved.TrustPolicy.Spec.ProtectedWorkloads...)
		}
		if repo != nil {
			protectedWorkloads = append(protectedWorkloads, repo.Spec.Guardrails.ProtectedWorkloads...)
		}
		firstBlastRadius := gitopspolicy.BlastRadiusForActions(pb.Spec.Actions)
		gateStart := time.Now()
		evalRes := diffEval.Evaluate(gitopspolicy.EvalRequest{
			PolicyName:         auto.Name,
			Repository:         repo,
			Automation:         &auto,
			BlastRadius:        firstBlastRadius,
			ProtectedWorkloads: protectedWorkloads,
			Diff:               tier1Res.Diff,
			Validation:         tier1Res.Validation,
		})
		for _, v := range evalRes.Violations {
			if v.Reason == observability.DenialReasonSecretDetected {
				secretScanPassed = false
				break
			}
		}

		evidenceInput, evidenceStatus = buildTier1Evidence(
			inputsDigest,
			modelDigest,
			sandboxClaimName,
			egressHosts,
			tier1Res,
			secretScanPassed,
			nowFn().UTC(),
		)
		run.Status.Evidence = evidenceStatus

		appendStepAndPublish(ctx, r.Store, logger, auto.Name, &store.RunStep{
			RunID: runID,
			Seq:   nextSeq(),
			Kind:  store.StepKindDiffGate,
			Name:  "diff_policy_gate",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"allowed":              evalRes.Allowed,
				"changedFiles":         evalRes.ChangedFiles,
				"changedLines":         evalRes.ChangedLines,
				"violations":           evalRes.Violations,
				"verdictDigest":        evidenceStatus.VerdictDigest,
				"diffArtifactId":       tier1Res.DiffArtifactID,
				"validationArtifactId": tier1Res.ValidationArtifactID,
			}),
			RawBlobID:  tier1Res.DiffArtifactID,
			DurationMs: time.Since(gateStart).Milliseconds(),
		})
		gateOutcome := "allowed"
		gateReason := ""
		if !evalRes.Allowed {
			gateOutcome = "denied"
			if len(evalRes.Violations) > 0 {
				gateReason = string(evalRes.Violations[0].Reason)
			}
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventDiffGateEvaluated,
			Namespace: run.Namespace,
			Policy:    auto.Name,
			RunID:     runID,
			Outcome:   gateOutcome,
			Reason:    gateReason,
			CostUSD:   storeRun.CostUSD,
			Details: map[string]any{
				"changedFiles":  evalRes.ChangedFiles,
				"changedLines":  evalRes.ChangedLines,
				"violations":    len(evalRes.Violations),
				"verdictDigest": evidenceStatus.VerdictDigest,
			},
		})
		if !evalRes.Allowed {
			gateErr := evalRes.Err()
			finishedAt = nowFn().UTC()
			finishedMeta = metav1.NewTime(finishedAt)
			run.Status.FinishedAt = &finishedMeta
			run.Status.Phase = faberv1beta1.RunPhaseFailed
			run.Status.Error = truncateStatusText(gateErr.Error())
			bindFailedReviewAnswer(&run, pb, &auto)
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               conditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: run.Generation,
				Reason:             "PolicyDenied",
				Message:            run.Status.Error,
			})
			storeRun.Phase = string(faberv1beta1.RunPhaseFailed)
			storeRun.Error = gateErr.Error()
			storeRun.FinishedAt = &finishedAt

			if err := r.updateRunStatus(ctx, &run); err != nil {
				return ctrl.Result{}, err
			}
			r.persistStoreRun(ctx, storeRun)
			r.publishLifecycleEvent(ctx, runID, auto.Name, "run.updated", map[string]any{"phase": storeRun.Phase, "error": storeRun.Error})
			if r.Metrics != nil {
				r.Metrics.RecordRunCompleted(auto.Name, string(run.Status.Phase), actualTier, run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
			}
			r.reopenHalfOpenCircuit(ctx, &auto, resolved.Connectors, &run, runID, finishedAt)
			r.notifyRunFailed(ctx, &auto, resolved.Connectors, &run, runID, storeRun.Error)
			r.reactRunFailed(ctx, &auto, resolved.Repositories, resolved.Connectors, &run)
			r.markCompletedKey(execKey)
			if pubErr := r.reconcileReviewAnswer(ctx, &run); pubErr != nil {
				return ctrl.Result{}, pubErr
			}
			return ctrl.Result{}, nil
		}

		// Independent second-model verifier stage for Tier 1 diffs (skipped when the
		// post-PR cross-vendor AITL PR gatekeeper owns verification for AITL open_pr).
		if verifierModel := strings.TrimSpace(eff.Model.Verifier); verifierModel != "" && !fastPathCompleted && eng != nil && !r.automationTargetsAITLOpenPR(resolved, now) {
			if r.wasCancelled(ctx, execCtx, &run, runID) {
				return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), actualTier, storeRun)
			}

			run.Status.Phase = faberv1beta1.RunPhaseVerifying
			run.Status.FinishedAt = nil
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               conditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: run.Generation,
				Reason:             "Verifying",
				Message:            fmt.Sprintf("verifying proposed diff with %s", verifierModel),
			})
			if err := r.updateRunStatus(ctx, &run); err != nil {
				return ctrl.Result{}, err
			}
			storeRun.Phase = string(faberv1beta1.RunPhaseVerifying)
			storeRun.ModelVerifier = verifierModel
			r.persistStoreRun(ctx, storeRun)

			valPassed := tier1Res.Validation != nil && tier1Res.Validation.Passed
			valLog := ""
			if tier1Res.Validation != nil {
				valLog = tier1Res.Validation.Log
			}
			verRes, verErr := eng.Verify(execCtx, runner.VerifyRequest{
				RunID:            runID,
				PolicyName:       auto.Name,
				DedupeKey:        run.Spec.DedupeKey,
				Model:            verifierModel,
				MaxOutputTokens:  int(eff.Model.MaxOutputTokens),
				ReasoningEffort:  eff.Model.ReasoningEffort,
				RepoStandards:    assembled.RepoStandards,
				PolicyPrompt:     assembled.SystemPrompt,
				InputJSON:        inputRaw,
				PrimaryOutput:    res.Output,
				UnifiedDiff:      tier1Res.Diff.UnifiedDiff,
				ValidationPassed: valPassed,
				ValidationLog:    valLog,
				Governor:         runGov,
				NextSeq:          nextSeq,
			})
			if verRes != nil {
				if run.Status.Usage == nil {
					run.Status.Usage = &faberv1beta1.TokenUsage{}
				}
				run.Status.Usage.InputTokens += verRes.Usage.InputTokens
				run.Status.Usage.CachedTokens += verRes.Usage.CachedTokens
				run.Status.Usage.OutputTokens += verRes.Usage.OutputTokens
				run.Status.Usage.ReasoningTokens += verRes.Usage.ReasoningTokens
				storeRun.InputTokens += verRes.Usage.InputTokens
				storeRun.CachedTokens += verRes.Usage.CachedTokens
				storeRun.OutputTokens += verRes.Usage.OutputTokens
				storeRun.ReasoningTokens += verRes.Usage.ReasoningTokens
				storeRun.CostUSD += verRes.Usage.CostUSD
				run.Status.Usage.CostUSD = formatUSD(storeRun.CostUSD)
			}
			if r.wasCancelled(ctx, execCtx, &run, runID) {
				return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), actualTier, storeRun)
			}
			if verErr != nil || verRes == nil || !verRes.Approved {
				reason := "VerifierRejected"
				var errMsg string
				if verErr != nil {
					reason = "VerifierFailed"
					errMsg = verErr.Error()
				} else {
					errMsg = formatVerifierRejection(verRes)
				}
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventVerifierCompleted,
					Namespace: run.Namespace,
					Policy:    auto.Name,
					RunID:     runID,
					Outcome:   "rejected",
					Reason:    errMsg,
				})
				finishedAt = nowFn().UTC()
				finishedMeta = metav1.NewTime(finishedAt)
				run.Status.FinishedAt = &finishedMeta
				run.Status.Phase = faberv1beta1.RunPhaseFailed
				run.Status.Error = truncateStatusText(errMsg)
				bindFailedReviewAnswer(&run, pb, &auto)
				meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
					Type:               conditionTypeReady,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: run.Generation,
					Reason:             reason,
					Message:            run.Status.Error,
				})
				storeRun.Phase = string(faberv1beta1.RunPhaseFailed)
				storeRun.Error = errMsg
				storeRun.FinishedAt = &finishedAt

				if err := r.updateRunStatus(ctx, &run); err != nil {
					return ctrl.Result{}, err
				}
				r.persistStoreRun(ctx, storeRun)
				r.publishLifecycleEvent(ctx, runID, auto.Name, "run.updated", map[string]any{"phase": storeRun.Phase, "error": storeRun.Error})
				if r.Metrics != nil {
					r.Metrics.RecordRunCompleted(auto.Name, string(run.Status.Phase), actualTier, run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
				}
				r.reopenHalfOpenCircuit(ctx, &auto, resolved.Connectors, &run, runID, finishedAt)
				r.notifyRunFailed(ctx, &auto, resolved.Connectors, &run, runID, storeRun.Error)
				r.reactRunFailed(ctx, &auto, resolved.Repositories, resolved.Connectors, &run)
				r.markCompletedKey(execKey)
				if pubErr := r.reconcileReviewAnswer(ctx, &run); pubErr != nil {
					return ctrl.Result{}, pubErr
				}
				return ctrl.Result{}, nil
			}

			r.Audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventVerifierCompleted,
				Namespace: run.Namespace,
				Policy:    auto.Name,
				RunID:     runID,
				Outcome:   "approved",
				Reason:    verRes.Summary,
				CostUSD:   verRes.Usage.CostUSD,
				Details:   map[string]any{"model": verRes.Model},
			})
			tier1Res.VerifierSummary = verRes.Summary
			tier1Res.VerifierModel = verRes.Model
			run.Status.Phase = faberv1beta1.RunPhaseSucceeded
		}
	case tier1Res != nil && tier1Res.Validation != nil && hasReviewPRPlaybookAction(pb):
		secretScanPassed = !outputContainsSecretPattern(res.Output)
		evidenceInput, evidenceStatus = buildTier1Evidence(
			inputsDigest,
			modelDigest,
			sandboxClaimName,
			egressHosts,
			tier1Res,
			secretScanPassed,
			nowFn().UTC(),
		)
		run.Status.Evidence = evidenceStatus
	default:
		// Tier 0 (no sandbox diff): seal operator-level deterministic evidence
		// only when sandbox validation was NOT required; otherwise fail closed
		// by leaving ValidatorExitCode unset so mutating writes are blocked.
		evidenceInput, evidenceStatus = buildTier0Evidence(
			inputsDigest,
			modelDigest,
			egressHosts,
			tier1Cfg.enabled,
			res.Output,
			nowFn().UTC(),
		)
		if run.Status.Evidence == nil {
			run.Status.Evidence = evidenceStatus
		}
	}

	if r.wasCancelled(ctx, execCtx, &run, runID) {
		return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), actualTier, storeRun)
	}

	if tier1Res != nil {
		if strings.TrimSpace(upstreamPRSummary) != "" && strings.TrimSpace(tier1Res.UpstreamSummary) == "" {
			tier1Res.UpstreamSummary = upstreamPRSummary
		}
		if strings.TrimSpace(upstreamSummary) != "" && strings.TrimSpace(tier1Res.UpstreamDiffSummary) == "" {
			tier1Res.UpstreamDiffSummary = upstreamSummary
		}
	}

	routeExec := r.resolveRouteExecutor(tier1Cfg.enabled, logger)
	matchedRoutes, matchErr := EvaluateMatchingRoutes(routeExec.CEL, pb, res.Output)
	if matchErr != nil {
		return ctrl.Result{}, r.failPostRun(ctx, &run, resolved, storeRun, runID, now, actualTier, execKey, "RouteFailed", matchErr)
	}

	aitlOpenPRRoute, hasAITLOpenPR := r.findAITLOpenPRRoute(resolved, matchedRoutes, now)
	_, hasHITLOpenPR := r.findHITLAutoMergeOpenPRRoute(resolved, matchedRoutes, now)

	// Run independent AITL verifier when any matched route evaluates to AITL
	// or review_pr and a Tier 1 verifier did not already run (open_pr under AITL
	// runs the dedicated post-PR cross-vendor AITL PR gatekeeper below).
	verifierRan := tier1Res != nil && strings.TrimSpace(tier1Res.VerifierModel) != ""
	verifierApproved := verifierRan
	verifierReason := ""
	verifierModel := ""
	if tier1Res != nil {
		verifierReason = tier1Res.VerifierSummary
		verifierModel = tier1Res.VerifierModel
	}
	if !verifierRan && !run.Spec.DryRun && ((!hasAITLOpenPR && r.anyMatchedRouteUsesAITL(resolved, matchedRoutes, now)) || hasMatchedReviewPRRoute(matchedRoutes)) {
		if aitlVerifierModel := strings.TrimSpace(eff.Model.Verifier); aitlVerifierModel != "" && eng != nil {
			if r.wasCancelled(ctx, execCtx, &run, runID) {
				return ctrl.Result{}, r.cancelRun(ctx, &run, auto.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), actualTier, storeRun)
			}
			run.Status.Phase = faberv1beta1.RunPhaseVerifying
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               conditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: run.Generation,
				Reason:             "Verifying",
				Message:            fmt.Sprintf("verifying AITL action with %s", aitlVerifierModel),
			})
			if err := r.updateRunStatus(ctx, &run); err != nil {
				return ctrl.Result{}, err
			}
			storeRun.Phase = string(faberv1beta1.RunPhaseVerifying)
			storeRun.ModelVerifier = aitlVerifierModel
			r.persistStoreRun(ctx, storeRun)

			verRes, verErr := eng.Verify(execCtx, runner.VerifyRequest{
				RunID:           runID,
				PolicyName:      auto.Name,
				DedupeKey:       run.Spec.DedupeKey,
				Model:           aitlVerifierModel,
				MaxOutputTokens: int(eff.Model.MaxOutputTokens),
				ReasoningEffort: eff.Model.ReasoningEffort,
				RepoStandards:   assembled.RepoStandards,
				PolicyPrompt:    assembled.SystemPrompt,
				InputJSON:       inputRaw,
				PrimaryOutput:   res.Output,
				Governor:        runGov,
				NextSeq:         nextSeq,
			})
			if verRes != nil {
				if run.Status.Usage == nil {
					run.Status.Usage = &faberv1beta1.TokenUsage{}
				}
				run.Status.Usage.InputTokens += verRes.Usage.InputTokens
				run.Status.Usage.CachedTokens += verRes.Usage.CachedTokens
				run.Status.Usage.OutputTokens += verRes.Usage.OutputTokens
				run.Status.Usage.ReasoningTokens += verRes.Usage.ReasoningTokens
				storeRun.InputTokens += verRes.Usage.InputTokens
				storeRun.CachedTokens += verRes.Usage.CachedTokens
				storeRun.OutputTokens += verRes.Usage.OutputTokens
				storeRun.ReasoningTokens += verRes.Usage.ReasoningTokens
				storeRun.CostUSD += verRes.Usage.CostUSD
				run.Status.Usage.CostUSD = formatUSD(storeRun.CostUSD)
			}
			verifierRan = true
			verifierModel = aitlVerifierModel
			if verErr != nil {
				verifierApproved = false
				verifierReason = verErr.Error()
			} else if verRes != nil {
				verifierApproved = verRes.Approved
				verifierReason = verRes.Summary
				if verRes.Model != "" {
					verifierModel = verRes.Model
				}
				if !verRes.Approved {
					verifierReason = formatVerifierRejection(verRes)
				}
			}
			run.Status.Phase = faberv1beta1.RunPhaseSucceeded
		}
	}

	dispatchOpts := routeDispatchOptions{
		Resolved:             resolved,
		Run:                  &run,
		RunID:                runID,
		Output:               res.Output,
		Tier1:                tier1Res,
		EvidenceInput:        evidenceInput,
		MatchedRoutes:        matchedRoutes,
		RouteExec:            routeExec,
		VerifierRan:          verifierRan,
		VerifierApproved:     verifierApproved,
		VerifierReason:       verifierReason,
		VerifierModel:        verifierModel,
		DeferAITLOpenPRMerge: hasAITLOpenPR && !run.Spec.DryRun,
		DeferHITLOpenPRMerge: hasHITLOpenPR && !run.Spec.DryRun,
		NextSeq:              nextSeq,
		Logger:               logger,
	}

	// Check whether any matched route requires human approval under HITL.
	needsApproval, approvalCheckErr := r.evaluateRoutesApprovalNeed(execCtx, dispatchOpts)
	if approvalCheckErr != nil {
		return ctrl.Result{}, r.failPostRun(ctx, &run, resolved, storeRun, runID, now, actualTier, execKey, "RouteFailed", approvalCheckErr)
	}
	if needsApproval && !run.Spec.DryRun {
		return r.pauseForApproval(ctx, resolved, &run, storeRun, runID, res.Output, tier1Res, evidenceInput, matchedRoutes, now, nextSeq)
	}

	routeOutcome, err := r.executeMatchedRoutes(execCtx, dispatchOpts)
	if err != nil {
		return ctrl.Result{}, r.failPostRun(ctx, &run, resolved, storeRun, runID, now, actualTier, execKey, "RouteFailed", err)
	}

	// Phase 3 Independent Cross-Vendor AITL PR Gatekeeper:
	// After opening the real PR under effective trust AITL, check CI status + head SHA,
	// invoke Model B with ONLY hard artifacts, enforce all 6 Go hard-guards, and either
	// merge into PostMergeVerifier or fail closed to HITL (WaitingApproval).
	if hasAITLOpenPR && !run.Spec.DryRun && run.Status.PR != nil && run.Status.PR.Number > 0 && run.Status.PR.State == faberv1beta1.PullRequestStateOpen {
		escalatedToHITL, gateErr := r.executeAITLPRGatekeeper(
			execCtx,
			resolved,
			&run,
			storeRun,
			runID,
			aitlOpenPRRoute,
			tier1Res,
			evidenceInput,
			assembled,
			upgradeInput,
			fastPathCompleted,
			eng,
			nextSeq,
			logger,
		)
		if gateErr != nil {
			return ctrl.Result{}, r.failPostRun(ctx, &run, resolved, storeRun, runID, now, actualTier, execKey, "AITLGatekeeperFailed", gateErr)
		}
		if escalatedToHITL {
			if run.Status.PR != nil {
				storeRun.PRURL = run.Status.PR.URL
				storeRun.PRNumber = int(run.Status.PR.Number)
				storeRun.PRBranch = run.Status.PR.Branch
				storeRun.PRCommitSHA = run.Status.PR.CommitSHA
				storeRun.PRVerified = run.Status.PR.Verified
				storeRun.PRState = string(run.Status.PR.State)
			}
			if routeOutcome.OpenedPR {
				r.reactRunSucceeded(ctx, resolved, &run, runSuccessOutcomeOpenedPR)
			}
			return r.pauseForApproval(ctx, resolved, &run, storeRun, runID, res.Output, tier1Res, evidenceInput, matchedRoutes, now, nextSeq)
		}
	}

	// PR-review HITL: when open_pr has AutoMerge under HITL, the PR is now open
	// with full diff and risk proof attached. Pause in WaitingApproval so an
	// authorized human approval on the GitHub PR or in Proba triggers the merge
	// and hands off to PostMergeVerifier.
	if hasHITLOpenPR && !run.Spec.DryRun && run.Status.PR != nil && run.Status.PR.Number > 0 && run.Status.PR.State == faberv1beta1.PullRequestStateOpen {
		storeRun.PRURL = run.Status.PR.URL
		storeRun.PRNumber = int(run.Status.PR.Number)
		storeRun.PRBranch = run.Status.PR.Branch
		storeRun.PRCommitSHA = run.Status.PR.CommitSHA
		storeRun.PRVerified = run.Status.PR.Verified
		storeRun.PRState = string(run.Status.PR.State)
		if routeOutcome.OpenedPR {
			r.reactRunSucceeded(ctx, resolved, &run, runSuccessOutcomeOpenedPR)
		}
		return r.pauseForApproval(ctx, resolved, &run, storeRun, runID, res.Output, tier1Res, evidenceInput, matchedRoutes, now, nextSeq)
	}

	// Close stale open PRs when a follow-up run resolves to noop with zero diff.
	r.cleanupStalePRIfNeeded(execCtx, repo, &auto, eff.CloseStalePRs, &run, runID, res.Output, tier1Res, nextSeq, logger)

	if run.Status.PR != nil {
		storeRun.PRURL = run.Status.PR.URL
		storeRun.PRNumber = int(run.Status.PR.Number)
		storeRun.PRBranch = run.Status.PR.Branch
		storeRun.PRCommitSHA = run.Status.PR.CommitSHA
		storeRun.PRVerified = run.Status.PR.Verified
		storeRun.PRState = string(run.Status.PR.State)
	}

	finishedAt = nowFn().UTC()
	finishedMeta = metav1.NewTime(finishedAt)
	run.Status.FinishedAt = &finishedMeta
	run.Status.Phase = faberv1beta1.RunPhaseSucceeded
	run.Status.Error = ""
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             "Succeeded",
		Message:            "automation run completed successfully",
	})
	storeRun.Phase = string(faberv1beta1.RunPhaseSucceeded)
	storeRun.TrustDecision = resolveStoreRunTrustDecision(&auto, resolved, &run)
	storeRun.FinishedAt = &finishedAt
	bindNoFindingsAnswer(dispatchOpts)

	r.persistStoreRun(ctx, storeRun)
	releaseSpend()
	if err := r.updateRunStatus(ctx, &run); err != nil {
		return ctrl.Result{}, err
	}
	r.publishLifecycleEvent(ctx, runID, auto.Name, "run.updated", map[string]any{
		"phase":   storeRun.Phase,
		"steps":   storeRun.Steps,
		"costUsd": storeRun.CostUSD,
	})
	if r.Metrics != nil {
		r.Metrics.RecordRunCompleted(auto.Name, string(run.Status.Phase), actualTier, run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
	}
	r.notifyPROpened(ctx, &auto, resolved.Connectors, &run, runID)
	r.reactRunSucceeded(ctx, resolved, &run, classifySuccessOutcome(routeOutcome, tier1Res, res.Output))
	r.closeAutomationCircuitIfOpen(ctx, &auto, runID)
	if run.Status.Verification != nil && run.Status.Verification.State == faberv1beta1.VerificationStateVerified {
		r.refreshAutomationTrustStatus(ctx, &auto, pb, resolved.TrustPolicy, nowFn().UTC())
	}
	r.markCompletedKey(execKey)
	if pubErr := r.reconcileReviewAnswer(ctx, &run); pubErr != nil {
		return ctrl.Result{}, pubErr
	}
	return ctrl.Result{}, nil
}

func resolveStoreRunTrustDecision(auto *faberv1beta1.Automation, resolved *ResolvedAutomation, run *faberv1beta1.AutomationRun) string {
	if run != nil && run.Status.TrustDecision != nil && run.Status.TrustDecision.Effective != "" {
		return string(run.Status.TrustDecision.Effective)
	}
	if run != nil && run.Spec.DryRun {
		return string(faberv1beta1.TrustLevelObserve)
	}
	if resolved != nil && resolved.TrustPolicy != nil && (resolved.TrustPolicy.Spec.KillSwitch || resolved.TrustPolicy.Spec.DefaultCeiling == faberv1beta1.TrustLevelObserve) {
		return string(faberv1beta1.TrustLevelObserve)
	}
	if auto != nil && auto.Spec.Trust != "" {
		return string(auto.Spec.Trust)
	}
	return ""
}

func (r *AutomationRunReconciler) effectiveCodeModeConfig() runner.CodeModeConfig {
	if r.CodeMode != nil {
		return *r.CodeMode
	}
	return runner.DefaultCodeModeConfig()
}

func (r *AutomationRunReconciler) effectiveCompactionConfig() runner.CompactionConfig {
	if r.Compaction != nil {
		return *r.Compaction
	}
	return runner.CompactionConfig{
		Enabled:            true,
		MaxMessages:        runner.DefaultCompactionMaxMessages,
		MaxEstimatedTokens: runner.DefaultCompactionMaxEstimatedTokens,
		KeepRecentTurns:    runner.DefaultCompactionKeepRecentTurns,
		MaxSummaryBytes:    runner.DefaultCompactionMaxSummaryBytes,
	}
}

func buildTier1Evidence(
	inputsDigest, modelDigest, sandboxClaimName string,
	egressHosts []string,
	tier1Res *Tier1ExecutionResult,
	secretScanPassed bool,
	now time.Time,
) (*effective.EvidenceInput, *faberv1beta1.EvidenceStatus) {
	ts := metav1.NewTime(now.UTC())
	var (
		exitCodePtr *int32
		exitCodeVal int32 = -1
		diffFiles   int32
		diffLines   int32
		diffDigest  string
		sbClass     string
		valCmd      string
	)
	if tier1Res != nil {
		sbClass = tier1Res.SandboxClass
		valCmd = tier1Res.ValidatorCommand
		if tier1Res.Diff != nil {
			diffFiles = int32(tier1Res.Diff.ChangedFiles) // #nosec G115 -- bounded by diff gate
			diffLines = int32(tier1Res.Diff.ChangedLines) // #nosec G115 -- bounded by diff gate
			if tier1Res.Diff.UnifiedDiff != "" {
				diffDigest = computeSHA256Digest([]byte(tier1Res.Diff.UnifiedDiff))
			}
		}
		if tier1Res.Validation != nil {
			code := int32(0)
			if !tier1Res.Validation.Passed {
				code = 1
				for _, cmdRes := range tier1Res.Validation.Commands {
					if cmdRes.ExitCode != 0 {
						code = int32(cmdRes.ExitCode) // #nosec G115 -- POSIX exit code
						break
					}
				}
			}
			exitCodeVal = code
			exitCodePtr = &code
		}
	}

	evIn := effective.EvidenceInput{
		InputsDigest:      inputsDigest,
		ModelDigest:       modelDigest,
		SandboxClaimName:  sandboxClaimName,
		SandboxClass:      sbClass,
		EgressHosts:       append([]string(nil), egressHosts...),
		ValidatorCommand:  valCmd,
		ValidatorExitCode: exitCodeVal,
		DiffFiles:         diffFiles,
		DiffLines:         diffLines,
		SecretScanPassed:  secretScanPassed,
		DiffDigest:        diffDigest,
	}
	digest := effective.ComputeVerdictDigest(evIn)
	secPassed := secretScanPassed
	evStatus := &faberv1beta1.EvidenceStatus{
		VerdictDigest:     digest,
		InputsDigest:      inputsDigest,
		ModelDigest:       modelDigest,
		SandboxClaimName:  truncateTo(sandboxClaimName, 253),
		SandboxClass:      truncateTo(sbClass, 128),
		EgressHosts:       append([]string(nil), egressHosts...),
		ValidatorCommand:  truncateTo(valCmd, 1024),
		ValidatorExitCode: exitCodePtr,
		DiffFiles:         diffFiles,
		DiffLines:         diffLines,
		SecretScanPassed:  &secPassed,
		RecordedAt:        &ts,
	}
	return &evIn, evStatus
}

func buildTier0Evidence(
	inputsDigest, modelDigest string,
	egressHosts []string,
	sandboxValidatorRequired bool,
	output []byte,
	now time.Time,
) (*effective.EvidenceInput, *faberv1beta1.EvidenceStatus) {
	ts := metav1.NewTime(now.UTC())
	secPassed := !outputContainsSecretPattern(output)
	if sandboxValidatorRequired {
		// Validator was required by Playbook/Repository but no sandbox validation executed:
		// fail closed by omitting ValidatorExitCode and VerdictDigest so mutating writes are blocked.
		return nil, &faberv1beta1.EvidenceStatus{
			InputsDigest:     inputsDigest,
			ModelDigest:      modelDigest,
			EgressHosts:      append([]string(nil), egressHosts...),
			SecretScanPassed: &secPassed,
			RecordedAt:       &ts,
		}
	}

	zero := int32(0)
	evIn := effective.EvidenceInput{
		InputsDigest:      inputsDigest,
		ModelDigest:       modelDigest,
		SandboxClass:      "operator-deterministic",
		EgressHosts:       append([]string(nil), egressHosts...),
		ValidatorCommand:  "operator-schema-and-policy-check",
		ValidatorExitCode: zero,
		SecretScanPassed:  secPassed,
	}
	digest := effective.ComputeVerdictDigest(evIn)
	return &evIn, &faberv1beta1.EvidenceStatus{
		VerdictDigest:     digest,
		InputsDigest:      inputsDigest,
		ModelDigest:       modelDigest,
		SandboxClass:      "operator-deterministic",
		EgressHosts:       append([]string(nil), egressHosts...),
		ValidatorCommand:  "operator-schema-and-policy-check",
		ValidatorExitCode: &zero,
		SecretScanPassed:  &secPassed,
		RecordedAt:        &ts,
	}
}

func outputContainsSecretPattern(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	eval := gitopspolicy.NewEvaluator(nil)
	res := eval.Evaluate(gitopspolicy.EvalRequest{
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "output.json", Content: raw},
			},
		},
	})
	for _, v := range res.Violations {
		if v.Reason == observability.DenialReasonSecretDetected {
			return true
		}
	}
	return false
}

func (r *AutomationRunReconciler) failPostRun(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	resolved *ResolvedAutomation,
	storeRun *store.Run,
	runID string,
	startedAt time.Time,
	tier int,
	execKey string,
	reason string,
	err error,
) error {
	auto := resolved.Automation
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	finishedAt := nowFn().UTC()
	finishedMeta := metav1.NewTime(finishedAt)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseFailed
	run.Status.FinishedAt = &finishedMeta
	run.Status.Error = truncateStatusText(err.Error())
	bindFailedReviewAnswer(run, resolved.Playbook, auto)
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             reason,
		Message:            run.Status.Error,
	})
	if storeRun != nil {
		storeRun.Phase = string(faberv1beta1.RunPhaseFailed)
		storeRun.Error = err.Error()
		storeRun.FinishedAt = &finishedAt
		r.persistStoreRun(ctx, storeRun)
	}
	if uerr := r.updateRunStatus(ctx, run); uerr != nil {
		return uerr
	}
	autoName := ""
	if auto != nil {
		autoName = auto.Name
	}
	r.publishLifecycleEvent(ctx, runID, autoName, "run.updated", map[string]any{"phase": string(faberv1beta1.RunPhaseFailed), "error": err.Error()})
	if r.Metrics != nil && autoName != "" {
		r.Metrics.RecordRunCompleted(autoName, string(faberv1beta1.RunPhaseFailed), tier, run.Spec.TriggerSource, finishedAt.Sub(startedAt), int(run.Status.Steps))
	}
	r.reopenHalfOpenCircuit(ctx, auto, resolved.Connectors, run, runID, finishedAt)
	r.notifyRunFailed(ctx, auto, resolved.Connectors, run, runID, err.Error())
	r.reactRunFailed(ctx, auto, resolved.Repositories, resolved.Connectors, run)
	r.markCompletedKey(execKey)
	if pubErr := r.reconcileReviewAnswer(ctx, run); pubErr != nil {
		return pubErr
	}
	return nil
}

func (r *AutomationRunReconciler) refreshAutomationTrustStatus(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	tp *faberv1beta1.TrustPolicy,
	now time.Time,
) {
	if r.Client == nil || auto == nil || pb == nil {
		return
	}
	var runs faberv1beta1.AutomationRunList
	if err := r.List(ctx, &runs, client.InNamespace(auto.Namespace)); err != nil {
		return
	}
	for attempt := range 3 {
		var latest faberv1beta1.Automation
		if err := r.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}, &latest); err != nil {
			return
		}
		statuses, decisionSummary := evaluateAutomationTrustStatuses(&latest, pb, tp, runs.Items, false, now)
		latest.Status.Trust = statuses
		latest.Status.TrustDecision = decisionSummary
		if err := r.Status().Update(ctx, &latest); err != nil {
			if apierrors.IsConflict(err) && attempt < 2 {
				continue
			}
			return
		}
		auto.Status = latest.Status
		return
	}
}

func (r *AutomationRunReconciler) updateRunStatus(ctx context.Context, run *faberv1beta1.AutomationRun) error {
	if err := faberv1beta1.ValidateAutomationRunStatusSize(&run.Status); err != nil {
		r.logger().Warn("compacting oversized AutomationRun status.output to satisfy 64 KiB etcd budget",
			slog.String("run", run.Name),
			slog.Any("error", err),
		)
		summary, mErr := json.Marshal(map[string]any{
			"truncated":     true,
			"transcriptRef": run.Status.TranscriptRef,
		})
		if mErr != nil {
			summary = []byte(`{"truncated":true}`)
		}
		run.Status.Output = &apiextensionsv1.JSON{Raw: summary}
		if err2 := faberv1beta1.ValidateAutomationRunStatusSize(&run.Status); err2 != nil {
			run.Status.Output = nil
		}
	}
	desired := *run.Status.DeepCopy()
	err := r.Status().Update(ctx, run)
	for attempt := 0; attempt < 3 && apierrors.IsConflict(err); attempt++ {
		if r.Client == nil || run.Namespace == "" || run.Name == "" {
			break
		}
		var latest faberv1beta1.AutomationRun
		if getErr := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &latest); getErr != nil {
			return err
		}
		if latest.Status.Phase.IsTerminal() && !desired.Phase.IsTerminal() {
			run.ResourceVersion = latest.ResourceVersion
			run.Status = latest.Status
			return nil
		}
		latest.Status = *desired.DeepCopy()
		err = r.Status().Update(ctx, &latest)
		if err == nil {
			run.ResourceVersion = latest.ResourceVersion
			run.Status = latest.Status
			return nil
		}
	}
	return err
}

func (r *AutomationRunReconciler) cancelRun(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	automationName, runID string,
	startedAt, finishedAt time.Time,
	steps, tier int,
	storeRun *store.Run,
) error {
	finishedMeta := metav1.NewTime(finishedAt.UTC())
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseCancelled
	run.Status.Steps = int32(steps) // #nosec G115 -- bounded by governor maxSteps
	if run.Status.StartedAt == nil {
		s := metav1.NewTime(startedAt.UTC())
		run.Status.StartedAt = &s
	}
	run.Status.FinishedAt = &finishedMeta
	if runID != "" && run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = runID
	}
	run.Status.Error = "cancelled by operator"
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "Cancelled",
		Message:            "automation run cancelled",
	})

	if storeRun == nil && r.Store != nil && runID != "" {
		existing, err := r.Store.GetRun(ctx, runID)
		if err == nil {
			storeRun = existing
		} else if !errors.Is(err, store.ErrNotFound) {
			r.logger().Warn("load store run during cancellation", slog.String("run_id", runID), slog.Any("error", err))
		}
	}
	var repoName string
	if storeRun != nil {
		repoName = storeRun.RepoName
	}
	r.closeAbandonedUpgradePR(ctx, run, repoName, run.Status.Error)
	run.Status.PRMergeRetry = nil

	if r.Store != nil && runID != "" {
		if storeRun == nil {
			storeRun = &store.Run{
				ID:            runID,
				Namespace:     run.Namespace,
				Name:          run.Name,
				PolicyName:    automationName,
				DedupeKey:     run.Spec.DedupeKey,
				TriggerSource: run.Spec.TriggerSource,
				Tier:          tier,
				DryRun:        run.Spec.DryRun,
				StartedAt:     startedAt.UTC(),
			}
			if cErr := r.Store.CreateRun(ctx, storeRun); cErr != nil {
				r.logger().Debug("create cancelled store run failed", slog.String("run_id", runID), slog.Any("error", cErr))
			}
		}
		storeRun.Phase = string(faberv1beta1.RunPhaseCancelled)
		storeRun.Steps = steps
		storeRun.Error = "cancelled by operator"
		if run.Status.PR != nil {
			storeRun.PRState = string(run.Status.PR.State)
		}
		storeRun.FinishedAt = &finishedAt
		r.persistStoreRun(ctx, storeRun)
		r.publishLifecycleEvent(ctx, runID, automationName, "run.updated", map[string]any{"phase": storeRun.Phase})
	}
	if r.Metrics != nil && automationName != "" {
		r.Metrics.RecordRunCompleted(automationName, string(faberv1beta1.RunPhaseCancelled), tier, run.Spec.TriggerSource, finishedAt.Sub(startedAt), steps)
	}
	if err := r.updateRunStatus(ctx, run); err != nil {
		return err
	}
	r.markCompletedKey(runExecutionKey(run, runID))
	return nil
}

func (r *AutomationRunReconciler) failRun(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	runID string,
	now time.Time,
	err error,
) error {
	finishedMeta := metav1.NewTime(now.UTC())
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseFailed
	if run.Status.StartedAt == nil {
		run.Status.StartedAt = &finishedMeta
	}
	run.Status.FinishedAt = &finishedMeta
	if runID != "" && run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = runID
	}
	run.Status.Error = truncateStatusText(err.Error())
	bindFailedReviewAnswer(run, nil, nil)
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "Failed",
		Message:            run.Status.Error,
	})

	autoName := run.Spec.AutomationRef.Name
	if auto != nil && auto.Name != "" {
		autoName = auto.Name
	}

	if r.Store != nil {
		id := runID
		if id == "" {
			id = uuid.NewString()
			run.Status.TranscriptRef = id
		}
		stRun := &store.Run{
			ID:            id,
			Namespace:     run.Namespace,
			Name:          run.Name,
			PolicyName:    autoName,
			DedupeKey:     run.Spec.DedupeKey,
			TriggerSource: run.Spec.TriggerSource,
			Phase:         string(faberv1beta1.RunPhaseFailed),
			DryRun:        run.Spec.DryRun,
			Error:         err.Error(),
			StartedAt:     now.UTC(),
			FinishedAt:    &now,
		}
		if createErr := r.Store.CreateRun(ctx, stRun); createErr != nil {
			if uErr := r.Store.UpdateRun(ctx, stRun); uErr != nil {
				r.logger().Debug("update failed store run failed", slog.String("run_id", id), slog.Any("error", uErr))
			}
		}
		r.publishLifecycleEvent(ctx, id, autoName, "run.updated", map[string]any{"phase": stRun.Phase, "error": stRun.Error})
	}
	if r.Metrics != nil && autoName != "" {
		r.Metrics.RecordRunCompleted(autoName, string(faberv1beta1.RunPhaseFailed), 0, run.Spec.TriggerSource, 0, 0)
	}
	if uerr := r.updateRunStatus(ctx, run); uerr != nil {
		return uerr
	}
	r.reopenHalfOpenCircuit(ctx, auto, connectors, run, runID, now)
	r.notifyRunFailed(ctx, auto, connectors, run, runID, err.Error())
	r.reactRunFailed(ctx, auto, nil, connectors, run)
	r.markCompletedKey(runExecutionKey(run, runID))
	if pubErr := r.reconcileReviewAnswer(ctx, run); pubErr != nil {
		return pubErr
	}
	return nil
}

func (r *AutomationRunReconciler) skipRun(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	auto *faberv1beta1.Automation,
	runID string,
	now time.Time,
	reason, message string,
) error {
	finishedMeta := metav1.NewTime(now.UTC())
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseSkipped
	if run.Status.StartedAt == nil {
		run.Status.StartedAt = &finishedMeta
	}
	run.Status.FinishedAt = &finishedMeta
	if runID != "" && run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = runID
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             reason,
		Message:            truncateStatusText(message),
	})

	autoName := run.Spec.AutomationRef.Name
	if auto != nil && auto.Name != "" {
		autoName = auto.Name
	}
	if r.Store != nil && runID != "" {
		stRun := &store.Run{
			ID:            runID,
			Namespace:     run.Namespace,
			Name:          run.Name,
			PolicyName:    autoName,
			DedupeKey:     run.Spec.DedupeKey,
			TriggerSource: run.Spec.TriggerSource,
			Phase:         string(faberv1beta1.RunPhaseSkipped),
			DryRun:        run.Spec.DryRun,
			StartedAt:     now.UTC(),
			FinishedAt:    &now,
		}
		if createErr := r.Store.CreateRun(ctx, stRun); createErr != nil {
			if uErr := r.Store.UpdateRun(ctx, stRun); uErr != nil {
				r.logger().Debug("update skipped store run failed", slog.String("run_id", runID), slog.Any("error", uErr))
			}
		}
		r.publishLifecycleEvent(ctx, runID, autoName, "run.updated", map[string]any{"phase": stRun.Phase, "reason": reason})
	}
	if r.Metrics != nil && autoName != "" {
		r.Metrics.RecordRunCompleted(autoName, string(faberv1beta1.RunPhaseSkipped), 0, run.Spec.TriggerSource, 0, 0)
	}
	if err := r.updateRunStatus(ctx, run); err != nil {
		return err
	}
	r.markCompletedKey(runExecutionKey(run, runID))
	return nil
}

func (r *AutomationRunReconciler) buildLLMClient(
	ctx context.Context,
	namespace string,
	conn *faberv1beta1.Connector,
) (llm.Client, error) {
	if conn == nil {
		return nil, errors.New("run requires a model, but no llm Connector is bound to the Automation (set spec.overrides.modelConnectorRef, spec.connectorRefs, or a namespace default)")
	}
	var apiKey string
	if conn.Spec.SecretRef != nil {
		key, err := r.readSecretString(ctx, namespace, *conn.Spec.SecretRef)
		if err != nil {
			return nil, fmt.Errorf("read llm Connector %q API key: %w", conn.Name, err)
		}
		if key == "" {
			return nil, fmt.Errorf("llm Connector %q API key from secretRef is blank", conn.Name)
		}
		apiKey = key
	}
	var protocol, awsRegion string
	if conn.Spec.Config != nil {
		protocol = strings.TrimSpace(conn.Spec.Config["protocol"])
		awsRegion = strings.TrimSpace(conn.Spec.Config["region"])
		if awsRegion == "" {
			awsRegion = strings.TrimSpace(conn.Spec.Config["awsRegion"])
		}
	}
	factory := r.LLMClientFactory
	if factory == nil {
		factory = llm.NewClient
	}
	return factory(llm.ClientConfig{
		Protocol:   llm.Protocol(protocol),
		BaseURL:    strings.TrimSpace(conn.Spec.URL),
		APIKey:     apiKey,
		AWSRegion:  awsRegion,
		HTTPClient: r.HTTPClient,
	})
}

func (r *AutomationRunReconciler) buildTools(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	connectors []faberv1beta1.Connector,
	targetClusters []faberv1beta1.TargetCluster,
) ([]runner.Tool, error) {
	var tools []runner.Tool

	// 1. MCP tools from bound or default MCP Connectors.
	mcpConnectors := selectConnectorsForAutomation(auto, pb, connectors, faberv1beta1.ConnectorTypeMCP)
	for _, mcConn := range mcpConnectors {
		var bearer string
		if mcConn.Spec.SecretRef != nil {
			tok, err := r.readSecretString(ctx, auto.Namespace, *mcConn.Spec.SecretRef)
			if err != nil {
				return nil, fmt.Errorf("read MCP Connector %q auth secret: %w", mcConn.Name, err)
			}
			bearer = tok
		}
		mc, err := mcp.NewClient(mcp.Config{
			Name:        mcConn.Name,
			URL:         strings.TrimSpace(mcConn.Spec.URL),
			BearerToken: bearer,
			AllowTools:  mcConn.Spec.AllowedTools,
			HTTPClient:  r.HTTPClient,
		})
		if err != nil {
			return nil, err
		}
		mcpTools, err := runner.ToolsFromMCP(ctx, mc)
		if err != nil {
			return nil, err
		}
		tools = append(tools, mcpTools...)
	}

	// 2. Scoped read-only Kubernetes tools from Playbook.Spec.Requires.K8sReadScopes.
	if pb != nil && pb.Spec.Requires != nil && len(pb.Spec.Requires.K8sReadScopes) > 0 {
		clusterClients, err := r.buildRemoteClusterClients(ctx, targetClusters)
		if err != nil {
			return nil, err
		}
		var scopeNS []string
		if auto.Spec.Overrides != nil {
			scopeNS = auto.Spec.Overrides.Namespaces
		}
		tk, err := k8stool.NewToolkit(k8stool.Config{
			Scopes:         k8sScopesFromPlaybook(pb.Spec.Requires.K8sReadScopes, scopeNS),
			DynamicClient:  r.DynamicClient,
			Clientset:      r.Clientset,
			LogFetcher:     r.LogFetcher,
			ClusterClients: clusterClients,
		})
		if err != nil {
			return nil, err
		}
		tools = append(tools, runner.ToolsFromK8s(tk)...)
	}

	// 3. OCI registry tools from bound or default OCI Connectors.
	ociConnectors := selectConnectorsForAutomation(auto, pb, connectors, faberv1beta1.ConnectorTypeOCI)
	if len(ociConnectors) > 0 {
		ociTools, err := r.buildOCIToolsFromConnectors(ctx, auto.Namespace, ociConnectors)
		if err != nil {
			return nil, err
		}
		tools = append(tools, ociTools...)
	}

	// 4. On-demand memory_search tool when operational memory is enabled.
	if r.MemoryEnabled && auto != nil && auto.Spec.Memory && r.Store != nil && strings.TrimSpace(auto.Namespace) != "" {
		if memSvc, memErr := memory.NewService(memory.ServiceConfig{
			Store:  r.Store,
			Audit:  r.Audit,
			Logger: r.logger(),
			Now:    r.Now,
		}); memErr == nil {
			tools = append(tools, memory.NewSearchTool(memSvc, auto.Namespace))
		}
	}

	return tools, nil
}

func selectConnectorsForAutomation(
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	all []faberv1beta1.Connector,
	typ faberv1beta1.ConnectorType,
) []faberv1beta1.Connector {
	byName := make(map[string]faberv1beta1.Connector, len(all))
	for _, c := range all {
		byName[c.Name] = c
	}
	var out []faberv1beta1.Connector
	seen := make(map[string]bool)
	if auto != nil {
		for _, ref := range auto.Spec.ConnectorRefs {
			if c, ok := byName[strings.TrimSpace(ref.Name)]; ok && c.Spec.Type == typ && !seen[c.Name] {
				seen[c.Name] = true
				out = append(out, c)
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	// If the Playbook explicitly requires this connector type, bind the namespace default.
	if pb != nil && pb.Spec.Requires != nil {
		for _, reqType := range pb.Spec.Requires.Connectors {
			if reqType == typ {
				for _, c := range all {
					if c.Spec.Type == typ && c.Spec.Default && !seen[c.Name] {
						seen[c.Name] = true
						out = append(out, c)
					}
				}
				break
			}
		}
	}
	return out
}

func (r *AutomationRunReconciler) buildRemoteClusterClients(
	ctx context.Context,
	targetClusters []faberv1beta1.TargetCluster,
) (map[string]k8stool.ClusterClient, error) {
	if len(targetClusters) == 0 {
		return nil, nil
	}
	if r.ClusterPool == nil {
		return nil, errors.New("multi-cluster client pool is not configured for TargetClusters")
	}
	out := make(map[string]k8stool.ClusterClient, len(targetClusters))
	for i := range targetClusters {
		tc := &targetClusters[i]
		clients, err := r.ClusterPool.GetClients(ctx, tc)
		if err != nil {
			return nil, fmt.Errorf("resolve TargetCluster %s/%s clients: %w", tc.Namespace, tc.Name, err)
		}
		out[tc.Name] = k8stool.ClusterClient{
			DynamicClient:     clients.Dynamic,
			Clientset:         clients.Clientset,
			AllowedNamespaces: tc.Spec.AllowedNamespaces,
			DefaultNamespace:  tc.Spec.DefaultNamespace,
		}
	}
	return out, nil
}

func k8sScopesFromPlaybook(in []faberv1beta1.K8sReadScope, namespaces []string) []k8stool.Scope {
	out := make([]k8stool.Scope, len(in))
	for i, s := range in {
		verbs := make([]k8stool.ReadVerb, len(s.Verbs))
		for j, v := range s.Verbs {
			verbs[j] = k8stool.ReadVerb(v)
		}
		out[i] = k8stool.Scope{
			APIGroups:  s.APIGroups,
			Resources:  s.Resources,
			Namespaces: namespaces,
			Verbs:      verbs,
		}
	}
	return out
}

func (r *AutomationRunReconciler) readSecretString(ctx context.Context, namespace string, ref faberv1beta1.SecretKeyRef) (string, error) {
	var sec corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return "", err
	}
	val, ok := sec.Data[ref.Key]
	if !ok || len(val) == 0 {
		return "", fmt.Errorf("secret %s/%s missing key %q", namespace, ref.Name, ref.Key)
	}
	return strings.TrimSpace(string(val)), nil
}

func (r *AutomationRunReconciler) skipIfOpenPRExists(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	repo *faberv1beta1.Repository,
	run *faberv1beta1.AutomationRun,
	dedupeKey, runID string,
	now time.Time,
) (bool, error) {
	if r.Store == nil || auto == nil || repo == nil || run == nil {
		return false, nil
	}
	if run.Spec.DryRun || isInteractiveTrigger(run.Spec.TriggerSource) ||
		strings.EqualFold(strings.TrimSpace(run.Spec.TriggerSource), faberv1beta1.TriggerSourcePRFeedback) ||
		hasPRCommandAnnotation(run) {
		return false, nil
	}
	if strings.TrimSpace(dedupeKey) == "" {
		return false, nil
	}
	openRuns, err := r.Store.ListRuns(ctx, store.RunFilter{
		Namespaces: []string{run.Namespace},
		PolicyName: auto.Name,
		DedupeKey:  dedupeKey,
		PRState:    string(faberv1beta1.PullRequestStateOpen),
		Limit:      10,
	})
	if err != nil {
		return false, fmt.Errorf("controller: check open PRs for dedupe key %q: %w", dedupeKey, err)
	}
	for i := range openRuns {
		prev := openRuns[i]
		if prev.ID == runID || prev.PRNumber <= 0 {
			continue
		}
		if prev.RepoName != "" && prev.RepoName != repo.Name {
			continue
		}
		msg := fmt.Sprintf("skipped because PR #%d is already open for dedupeKey %q", prev.PRNumber, dedupeKey)
		if r.Metrics != nil {
			r.Metrics.IncTriggerDropped(auto.Name, observability.TriggerDropReasonOpenPRExists)
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: run.Namespace,
			Policy:    auto.Name,
			RunID:     runID,
			Outcome:   "dropped",
			Reason:    observability.TriggerDropReasonOpenPRExists,
			Details: map[string]any{
				"dedupeKey": dedupeKey,
				"prNumber":  prev.PRNumber,
				"prUrl":     prev.PRURL,
			},
		})
		if err := r.skipRun(ctx, run, auto, runID, now, "OpenPRExists", msg); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (r *AutomationRunReconciler) isCooledDown(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	limits effective.EffectiveLimits,
	run *faberv1beta1.AutomationRun,
	dedupeKey, runID string,
	now time.Time,
) (bool, error) {
	if hasPRCommandAnnotation(run) || strings.TrimSpace(dedupeKey) == "" || limits.Cooldown <= 0 {
		return false, nil
	}
	cutoff := now.Add(-limits.Cooldown)
	maxPerKey := int(limits.MaxRunsPerKey)
	if maxPerKey <= 0 {
		maxPerKey = 1
	}

	if r.Store != nil {
		records, err := r.Store.ListRecentByDedupeKey(ctx, auto.Name, dedupeKey, maxPerKey+5)
		if err != nil {
			return false, err
		}
		recent := 0
		for _, rec := range records {
			if rec.RunID == run.Status.TranscriptRef || (runID != "" && rec.RunID == runID) {
				continue
			}
			if rec.Phase == string(faberv1beta1.RunPhaseSkipped) || rec.Phase == string(faberv1beta1.RunPhaseCancelled) {
				continue
			}
			if !rec.FinishedAt.Before(cutoff) {
				recent++
			}
		}
		if recent >= maxPerKey {
			return true, nil
		}
	}

	var list faberv1beta1.AutomationRunList
	if err := r.List(ctx, &list, client.InNamespace(run.Namespace)); err != nil {
		return false, err
	}
	k8sRecent := 0
	for i := range list.Items {
		item := &list.Items[i]
		if item.Name == run.Name || item.Spec.AutomationRef.Name != auto.Name || item.Spec.DedupeKey != dedupeKey {
			continue
		}
		if item.Status.FinishedAt != nil && !item.Status.FinishedAt.Time.Before(cutoff) &&
			item.Status.Phase != faberv1beta1.RunPhaseSkipped &&
			item.Status.Phase != faberv1beta1.RunPhaseCancelled {
			k8sRecent++
		}
	}
	return k8sRecent >= maxPerKey, nil
}

func resolveRunID(run *faberv1beta1.AutomationRun) string {
	if run == nil {
		return ""
	}
	if id := strings.TrimSpace(run.Status.TranscriptRef); id != "" {
		return id
	}
	if run.Annotations != nil {
		if id := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationRunID]); id != "" {
			return id
		}
	}
	return ""
}

func isInteractiveTrigger(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "gui", "ui", "manual", "sync_api", "api", "cli", "mcp":
		return true
	default:
		return false
	}
}

func isReactiveEventTrigger(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "kubernetes", "webhook", "cloudevent":
		return true
	default:
		return false
	}
}

func hasCancelAnnotation(run *faberv1beta1.AutomationRun) bool {
	if run == nil || run.Annotations == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationCancelRequested]), "true")
}

func hasPRCommandAnnotation(run *faberv1beta1.AutomationRun) bool {
	if run == nil || run.Annotations == nil {
		return false
	}
	return strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationPRCommand]) != ""
}

func parsePRSettleUntil(run *faberv1beta1.AutomationRun) (time.Time, bool) {
	if run == nil || run.Annotations == nil {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationPRSettleUntil])
	if raw == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC(), true
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func (r *AutomationRunReconciler) isCancellationRequested(run *faberv1beta1.AutomationRun, runID string) bool {
	if hasCancelAnnotation(run) {
		return true
	}
	if r.CancelRegistry != nil && runID != "" && r.CancelRegistry.IsCancelled(runID) {
		return true
	}
	return false
}

func (r *AutomationRunReconciler) wasCancelled(parentCtx, execCtx context.Context, run *faberv1beta1.AutomationRun, runID string) bool {
	if r.isCancellationRequested(run, runID) {
		return true
	}
	if execCtx.Err() != nil && parentCtx.Err() == nil {
		return true
	}
	if run != nil && r.Client != nil {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 2*time.Second)
		defer cancel()
		var latest faberv1beta1.AutomationRun
		if err := r.Get(checkCtx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &latest); err == nil {
			if hasCancelAnnotation(&latest) {
				return true
			}
		}
	}
	return false
}

func (r *AutomationRunReconciler) publishLifecycleEvent(ctx context.Context, runID, automationName, eventType string, payload map[string]any) {
	if r.Store == nil || runID == "" {
		return
	}
	if _, err := r.Store.Publish(ctx, store.RunEvent{
		RunID:       runID,
		PolicyName:  automationName,
		Type:        eventType,
		PayloadJSON: marshalJSONOrEmpty(payload),
	}); err != nil {
		r.logger().Warn("publish run lifecycle event failed", slog.String("run_id", runID), slog.String("type", eventType), slog.Any("error", err))
	}
}

func (r *AutomationRunReconciler) persistStoreRun(ctx context.Context, run *store.Run) {
	if r.Store == nil || run == nil || run.ID == "" {
		return
	}
	if err := r.Store.UpdateRun(ctx, run); err != nil && !errors.Is(err, store.ErrNotFound) {
		r.logger().Warn("update store run failed", slog.String("run_id", run.ID), slog.Any("error", err))
	}
}

func (r *AutomationRunReconciler) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// SetupWithManager registers AutomationRunReconciler with the controller manager.
func (r *AutomationRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	workers := r.MaxConcurrentReconciles
	if workers <= 0 {
		workers = defaultReconcileWorker
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1beta1.AutomationRun{}).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: workers}).
		Complete(r)
}

func runExecutionKey(run *faberv1beta1.AutomationRun, runID string) string {
	if run == nil {
		return runID
	}
	if run.UID != "" {
		return "uid:" + string(run.UID)
	}
	if runID != "" {
		return "id:" + runID
	}
	return "ns:" + run.Namespace + "/" + run.Name
}

func (r *AutomationRunReconciler) isCompletedKey(key string) bool {
	if key == "" {
		return false
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	_, ok := r.completedKeys[key]
	return ok
}

func (r *AutomationRunReconciler) markCompletedKey(key string) {
	if key == "" {
		return
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	if r.completedKeys == nil {
		r.completedKeys = make(map[string]struct{})
	}
	if _, exists := r.completedKeys[key]; exists {
		return
	}
	r.completedKeys[key] = struct{}{}
	r.completedRing = append(r.completedRing, key)
	if len(r.completedRing) > maxCompletedKeyCache {
		evict := r.completedRing[0]
		r.completedRing = r.completedRing[1:]
		delete(r.completedKeys, evict)
	}
}

func (r *AutomationRunReconciler) tryClaimExecution(key string) bool {
	if key == "" {
		return true
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	if r.activeKeys == nil {
		r.activeKeys = make(map[string]struct{})
	}
	if _, exists := r.activeKeys[key]; exists {
		return false
	}
	r.activeKeys[key] = struct{}{}
	return true
}

func (r *AutomationRunReconciler) releaseExecution(key string) {
	if key == "" {
		return
	}
	r.execMu.Lock()
	delete(r.activeKeys, key)
	r.execMu.Unlock()
}

// IsRunActive reports whether the given AutomationRun or store runID currently
// holds an in-memory execution claim in this reconciler process.
func (r *AutomationRunReconciler) IsRunActive(run *faberv1beta1.AutomationRun, runID string) bool {
	if r == nil {
		return false
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	if key := runExecutionKey(run, runID); key != "" {
		if _, ok := r.activeKeys[key]; ok {
			return true
		}
	}
	if runID != "" {
		if _, ok := r.activeKeys["id:"+runID]; ok {
			return true
		}
	}
	return false
}

func (r *AutomationRunReconciler) tryClaimPolicySlot(
	ctx context.Context,
	namespace, automationName, runName string,
	maxConcurrent int,
) (bool, int, error) {
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	key := namespace + "/" + automationName

	r.execMu.Lock()
	defer r.execMu.Unlock()
	if r.policyActiveSlots == nil {
		r.policyActiveSlots = make(map[string]map[string]struct{})
	}
	slots := r.policyActiveSlots[key]
	if slots == nil {
		slots = make(map[string]struct{})
		r.policyActiveSlots[key] = slots
	}
	if _, already := slots[runName]; already {
		return true, len(slots), nil
	}

	var runs faberv1beta1.AutomationRunList
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.List(ctx, &runs, client.InNamespace(namespace)); err != nil {
		return false, 0, fmt.Errorf("controller: list AutomationRuns for concurrency check: %w", err)
	}
	activeSet := make(map[string]struct{}, len(slots)+len(runs.Items))
	for name := range slots {
		activeSet[name] = struct{}{}
	}
	for i := range runs.Items {
		item := &runs.Items[i]
		if item.Name == runName || item.Spec.AutomationRef.Name != automationName {
			continue
		}
		if item.Status.Phase == faberv1beta1.RunPhaseRunning || item.Status.Phase == faberv1beta1.RunPhaseVerifying {
			activeSet[item.Name] = struct{}{}
		}
	}
	if len(activeSet) >= maxConcurrent {
		return false, len(activeSet), nil
	}
	slots[runName] = struct{}{}
	return true, len(activeSet) + 1, nil
}

func (r *AutomationRunReconciler) releasePolicySlot(namespace, automationName, runName string) {
	key := namespace + "/" + automationName
	r.execMu.Lock()
	if slots := r.policyActiveSlots[key]; slots != nil {
		delete(slots, runName)
		if len(slots) == 0 {
			delete(r.policyActiveSlots, key)
		}
	}
	r.execMu.Unlock()
}

func (r *AutomationRunReconciler) startRemoteCancelWatcher(
	execCtx context.Context,
	execCancel context.CancelFunc,
	key types.NamespacedName,
	runID string,
) <-chan struct{} {
	done := make(chan struct{})
	if r.Client == nil {
		close(done)
		return done
	}
	interval := r.CancelPollInterval
	if interval <= 0 {
		interval = defaultCancelPollEvery
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-execCtx.Done():
				return
			case <-ticker.C:
				checkCtx, cancel := context.WithTimeout(execCtx, 2*time.Second)
				var latest faberv1beta1.AutomationRun
				err := r.Get(checkCtx, key, &latest)
				cancel()
				if err == nil && hasCancelAnnotation(&latest) {
					if r.CancelRegistry != nil && runID != "" {
						r.CancelRegistry.Cancel(runID)
					}
					execCancel()
					return
				}
			}
		}
	}()
	return done
}

func (r *AutomationRunReconciler) isAlreadyTerminalInStore(ctx context.Context, run *faberv1beta1.AutomationRun, runID string) bool {
	_, ok := r.findTerminalStoreRun(ctx, run, runID)
	return ok
}

func (r *AutomationRunReconciler) findTerminalStoreRun(ctx context.Context, run *faberv1beta1.AutomationRun, runID string) (*store.Run, bool) {
	if r.Store == nil || run == nil {
		return nil, false
	}
	if runID != "" {
		if existing, err := r.Store.GetRun(ctx, runID); err == nil && faberv1beta1.RunPhase(existing.Phase).IsTerminal() {
			return existing, true
		}
	}
	if existing, err := r.Store.GetRunByNamespacedName(ctx, run.Namespace, run.Name); err == nil && faberv1beta1.RunPhase(existing.Phase).IsTerminal() {
		if !run.CreationTimestamp.IsZero() && existing.StartedAt.Before(run.CreationTimestamp.Add(-5*time.Second)) {
			return nil, false
		}
		return existing, true
	}
	return nil, false
}

func (r *AutomationRunReconciler) syncCRStatusFromStoreRun(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	stRun *store.Run,
	cp *store.Checkpoint,
) error {
	if run == nil || stRun == nil {
		return nil
	}
	if cp == nil && r.Store != nil {
		var err error
		cp, err = r.Store.GetCheckpoint(ctx, stRun.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("controller: load approval checkpoint %q for status repair: %w", stRun.ID, err)
		}
	}
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhase(stRun.Phase)
	if run.Status.Phase == faberv1beta1.RunPhaseFailed && run.Status.ReviewAnswer == nil {
		bindFailedReviewAnswer(run, nil, nil)
	}
	run.Status.Steps = int32(stRun.Steps) // #nosec G115 -- bounded by governor maxSteps
	if !stRun.StartedAt.IsZero() {
		s := metav1.NewTime(stRun.StartedAt.UTC())
		run.Status.StartedAt = &s
	}
	if stRun.FinishedAt != nil && !stRun.FinishedAt.IsZero() {
		f := metav1.NewTime(stRun.FinishedAt.UTC())
		run.Status.FinishedAt = &f
	}
	run.Status.TranscriptRef = stRun.ID
	run.Status.Error = truncateStatusText(stRun.Error)
	if stRun.InputTokens > 0 || stRun.OutputTokens > 0 || stRun.CostUSD > 0 {
		run.Status.Usage = &faberv1beta1.TokenUsage{
			InputTokens:     stRun.InputTokens,
			CachedTokens:    stRun.CachedTokens,
			OutputTokens:    stRun.OutputTokens,
			ReasoningTokens: stRun.ReasoningTokens,
			CostUSD:         formatUSD(stRun.CostUSD),
		}
	}
	if stRun.OutputJSON != "" {
		run.Status.Output = &apiextensionsv1.JSON{Raw: []byte(stRun.OutputJSON)}
	}
	if stRun.PRURL != "" || stRun.PRNumber > 0 {
		run.Status.PR = &faberv1beta1.PullRequestStatus{
			URL:       stRun.PRURL,
			Number:    int32(stRun.PRNumber), // #nosec G115 -- PR numbers fit in int32
			Branch:    stRun.PRBranch,
			CommitSHA: stRun.PRCommitSHA,
			Verified:  stRun.PRVerified,
			State:     faberv1beta1.PullRequestState(stRun.PRState),
		}
	}
	if cp != nil {
		run.Status.Approval = buildApprovalStatus(cp)
	}
	statusCond := metav1.ConditionTrue
	if run.Status.Phase == faberv1beta1.RunPhaseFailed || run.Status.Phase == faberv1beta1.RunPhaseCancelled {
		statusCond = metav1.ConditionFalse
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             statusCond,
		ObservedGeneration: run.Generation,
		Reason:             string(run.Status.Phase),
		Message:            fmt.Sprintf("synced terminal phase %s from store", run.Status.Phase),
	})
	return r.updateRunStatus(ctx, run)
}

func formatVerifierRejection(res *runner.VerifyResult) string {
	if res == nil {
		return "verifier rejected proposed diff"
	}
	var parts []string
	if s := strings.TrimSpace(res.Summary); s != "" {
		parts = append(parts, s)
	}
	for _, issue := range res.Issues {
		if s := strings.TrimSpace(issue); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return "verifier rejected proposed diff"
	}
	return "verifier rejected: " + strings.Join(parts, "; ")
}

func extractOutputMetadata(raw []byte, stRun *store.Run) {
	if len(raw) == 0 || stRun == nil {
		return
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return
	}
	if v := firstNonEmptyString(stringFromMap(m, "targetPath"), stringFromMap(m, "target_path")); v != "" {
		stRun.TargetPath = v
	}
	if v := firstNonEmptyString(stringFromMap(m, "rootCause"), stringFromMap(m, "root_cause")); v != "" {
		stRun.RootCause = v
	}
	if v := stringFromMap(m, "lesson"); v != "" {
		stRun.Lesson = v
	}
	if v := firstNonEmptyString(stringFromMap(m, "suggestedRule"), stringFromMap(m, "suggested_rule")); v != "" {
		stRun.SuggestedRule = v
	}
}

func formatUSD(v float64) string {
	if v <= 0 {
		return "0.0000"
	}
	return fmt.Sprintf("%.4f", v)
}

func truncateStatusText(s string) string {
	return truncateTo(s, maxStatusErrorLen)
}

func (r *AutomationRunReconciler) recordBronzeOutputMemory(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	runID string,
	rawOutput []byte,
	logger *slog.Logger,
) {
	if !r.MemoryEnabled || r.Store == nil || auto == nil || !auto.Spec.Memory || len(rawOutput) == 0 {
		return
	}
	facts, episodic, deadEnds := extractBronzeMemoryFromOutput(rawOutput)
	if len(facts) == 0 && episodic == "" && len(deadEnds) == 0 {
		return
	}
	memSvc, err := memory.NewService(memory.ServiceConfig{
		Store:  r.Store,
		Audit:  r.Audit,
		Logger: logger,
		Now:    r.Now,
	})
	if err != nil {
		return
	}
	if _, err := memSvc.RecordLearnedFacts(ctx, memory.LearnedFactsInput{
		TenantNamespace: auto.Namespace,
		AutomationName:  auto.Name,
		RunID:           runID,
		LearnedFacts:    facts,
		EpisodicSummary: episodic,
		DeadEnds:        deadEnds,
	}); err != nil && logger != nil {
		logger.Warn("record Bronze operational memory failed",
			slog.String("namespace", auto.Namespace),
			slog.String("automation", auto.Name),
			slog.String("run_id", runID),
			slog.Any("error", err),
		)
	}
}

func extractBronzeMemoryFromOutput(raw []byte) (learnedFacts []string, episodic string, deadEnds []string) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, "", nil
	}
	learnedFacts = append(learnedFacts, stringSliceFromMap(m, "learnedFacts")...)
	learnedFacts = append(learnedFacts, stringSliceFromMap(m, "learned_facts")...)
	deadEnds = append(deadEnds, stringSliceFromMap(m, "deadEnds")...)
	deadEnds = append(deadEnds, stringSliceFromMap(m, "dead_ends")...)
	episodic = firstNonEmptyString(
		stringFromMap(m, "episodicSummary"),
		stringFromMap(m, "episodic_summary"),
		stringFromMap(m, "lesson"),
	)
	return learnedFacts, episodic, deadEnds
}

func stringSliceFromMap(m map[string]any, key string) []string {
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	default:
		return nil
	}
}

func (r *AutomationRunReconciler) recordHITLRejectionMemory(
	ctx context.Context,
	namespace, automationName, runID, actor, comment string,
	logger *slog.Logger,
) {
	if !r.MemoryEnabled || r.Store == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(comment) == "" {
		return
	}
	if r.Client != nil && strings.TrimSpace(automationName) != "" {
		var auto faberv1beta1.Automation
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: automationName}, &auto); err == nil {
			if !auto.Spec.Memory {
				return
			}
		}
	}
	memSvc, err := memory.NewService(memory.ServiceConfig{
		Store:  r.Store,
		Audit:  r.Audit,
		Logger: logger,
		Now:    r.Now,
	})
	if err != nil {
		return
	}
	if _, err := memSvc.RecordFromHITLRejection(ctx, memory.HITLRejectionInput{
		TenantNamespace: namespace,
		AutomationName:  automationName,
		RunID:           runID,
		Actor:           actor,
		Reason:          comment,
	}); err != nil && logger != nil {
		logger.Warn("record HITL rejection Gold memory failed",
			slog.String("namespace", namespace),
			slog.String("automation", automationName),
			slog.String("run_id", runID),
			slog.Any("error", err),
		)
	}
}

func (r *AutomationRunReconciler) recordSuggestedRuleSignal(
	ctx context.Context,
	repo *faberv1beta1.Repository,
	automationName, runID, suggestedRule string,
	logger *slog.Logger,
) {
	if !r.LearningEnabled || r.Store == nil || repo == nil {
		return
	}
	rule := strings.TrimSpace(suggestedRule)
	if rule == "" {
		return
	}
	if !repo.Spec.EffectiveLearning().Enabled {
		return
	}
	sig := &store.LearningSignal{
		ID:            uuid.NewString(),
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		PolicyName:    automationName,
		RunID:         runID,
		Source:        "run_suggested_rule",
		RuleCandidate: rule,
		Fingerprint:   controllerLearningFingerprint("run_suggested_rule", repo.Namespace, repo.Name, strings.ToLower(rule)),
	}
	r.recordLearningSignal(ctx, sig, logger)
}

func (r *AutomationRunReconciler) recordHITLRejectionSignal(
	ctx context.Context,
	repo *faberv1beta1.Repository,
	automationName, runID, actor, comment string,
	logger *slog.Logger,
) {
	if !r.LearningEnabled || r.Store == nil || repo == nil {
		return
	}
	note := strings.TrimSpace(comment)
	if note == "" {
		return
	}
	if !repo.Spec.EffectiveLearning().Enabled {
		return
	}
	sig := &store.LearningSignal{
		ID:            uuid.NewString(),
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		PolicyName:    automationName,
		RunID:         runID,
		Source:        "hitl_rejection",
		Summary:       fmt.Sprintf("HITL rejection by %s: %s", strings.TrimSpace(actor), note),
		RuleCandidate: note,
		Fingerprint:   controllerLearningFingerprint("hitl_rejection", repo.Namespace, repo.Name, runID, strings.ToLower(note)),
	}
	r.recordLearningSignal(ctx, sig, logger)
}

func (r *AutomationRunReconciler) recordLearningSignal(ctx context.Context, sig *store.LearningSignal, logger *slog.Logger) {
	if r.Store == nil || sig == nil {
		return
	}
	if _, err := r.Store.RecordLearningSignal(ctx, sig); err != nil && logger != nil {
		logger.Warn("record learning signal failed", slog.String("source", sig.Source), slog.Any("error", err))
	}
}

func controllerLearningFingerprint(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(strings.TrimSpace(p)))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (r *AutomationRunReconciler) resolveWorkloadOwnership(
	ctx context.Context,
	ownerNamespace string,
	wl ownership.WorkloadRef,
	candidateRepos []faberv1beta1.Repository,
	logger *slog.Logger,
) (ownership.Resolution, error) {
	resolver := r.OwnershipResolver
	if resolver == nil {
		resolver = ownership.NewResolver(ownership.ResolverConfig{
			K8sReader:     r.Client,
			DynamicClient: r.DynamicClient,
			Clientset:     r.Clientset,
			Logger:        logger,
		})
	}
	return resolver.Resolve(ctx, ownerNamespace, wl, candidateRepos)
}

var _ = trust.Evaluate
