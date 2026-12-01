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
	"strconv"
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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/k8stool"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/mcp"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/multicluster"
	gitopspolicy "github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const (
	maxStatusTextBytes             = 2000
	concurrencyRequeue             = 5 * time.Second
	maxCompletedKeyMemory          = 4096
	defaultMaxConcurrentReconciles = 8
	defaultCancelPollInterval      = 2 * time.Second
)

// LLMClientFactory constructs an llm.Client for a MaintenancePolicy endpoint.
type LLMClientFactory func(cfg llm.ClientConfig) (llm.Client, error)

// RemediationRunReconciler orchestrates RemediationRun lifecycle transitions
// (Settling -> Running -> Succeeded/Failed/Skipped), enforces maxConcurrent and
// etcd 64 KiB status hygiene, runs the Tier 0 engine loop and executes CEL routes.
type RemediationRunReconciler struct {
	client.Client
	APIReader                   client.Reader
	Scheme                      *runtime.Scheme
	RESTMapper                  meta.RESTMapper
	DynamicClient               dynamic.Interface
	Clientset                   kubernetes.Interface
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
	GitHubClientFactory         GitHubClientFactory
	Attribution                 *forge.Attribution
	RouteExecutor               *RouteExecutor
	PreCheckEvaluator           *precheck.Evaluator
	K8sActionExecutor           *action.K8sActionExecutor
	WebhookExecutor             *action.WebhookExecutor
	PostCheckRunner             *action.PostCheckRunner
	Notifier                    EventNotifier
	LLMClientFactory            LLMClientFactory
	HTTPClient                  *http.Client
	WatchNamespaces             []string
	AllowCrossNamespaceRefs     bool
	AllowPrivateToolsForTesting bool
	LearningEnabled             bool
	GlobalMaxCostUSD24h         float64
	NamespaceMaxCostUSD24h      float64
	GlobalCircuitAlertCooldown  time.Duration
	MaxConcurrentReconciles     int
	CancelPollInterval          time.Duration
	Logger                      *slog.Logger
	Now                         func() time.Time

	execMu                   sync.Mutex
	activeKeys               map[string]struct{}
	completedKeys            map[string]struct{}
	completedRing            []string
	policyActiveSlots        map[string]map[string]struct{}
	spendMu                  sync.Mutex
	reservedGlobalCostUSD    float64
	reservedNamespaceCostUSD map[string]float64
	alertMu                  sync.Mutex
	circuitAlertSent         map[string]time.Time
}

// Reconcile drives one RemediationRun toward its terminal phase.
func (r *RemediationRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := r.reconcile(ctx, req)
	if conflictRes, ok := handleStatusConflict(err, r.logger(), "RemediationRun", req); ok {
		return conflictRes, nil
	}
	return res, err
}

func (r *RemediationRunReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var run faberv1alpha1.RemediationRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if run.Status.Phase.IsTerminal() {
		return ctrl.Result{}, nil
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
	if run.Status.Phase == faberv1alpha1.RunPhaseWaitingApproval {
		return r.reconcileWaitingApproval(ctx, &run, preRunID, execKey, now)
	}
	if cpRunID, hasCP := r.resolveCheckpointRunID(ctx, &run, preRunID); hasCP {
		return r.reconcileWaitingApproval(ctx, &run, cpRunID, execKey, now)
	}
	if r.isCancellationRequested(&run, preRunID) {
		return ctrl.Result{}, r.cancelRun(ctx, &run, run.Spec.PolicyRef.Name, preRunID, now, now, 0, int(run.Status.Tier), nil)
	}

	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.PolicyRef.Name}, &rawPolicy); err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, nil, preRunID, now, fmt.Errorf("load MaintenancePolicy %q: %w", run.Spec.PolicyRef.Name, err))
	}
	expandedPolicy, expandedTmpl, err := presets.ResolvePolicy(ctx, r.Client, &rawPolicy)
	if err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &rawPolicy, preRunID, now, fmt.Errorf("resolve MaintenancePolicy %q: %w", rawPolicy.Name, err))
	}
	policy := *expandedPolicy

	var repo *faberv1alpha1.GitOpsRepository
	if repoName := strings.TrimSpace(policy.Spec.RepositoryRef.Name); repoName != "" {
		var loaded faberv1alpha1.GitOpsRepository
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: repoName}, &loaded); err != nil {
			return ctrl.Result{}, r.failRun(ctx, &run, &policy, preRunID, now, fmt.Errorf("load GitOpsRepository %q: %w", repoName, err))
		}
		repo = &loaded
	}
	if resolvedNotifs, nerr := resolvePolicyNotifications(ctx, r.Client, repo, expandedTmpl, &rawPolicy); nerr == nil {
		policy.Spec.Notifications = resolvedNotifs.Targets
	}

	// Derive smart default dedupeKey in memory if the RemediationRun omitted one.
	effectiveDedupeKey := strings.TrimSpace(run.Spec.DedupeKey)
	if effectiveDedupeKey == "" {
		var inputMap map[string]any
		if run.Spec.Input != nil && len(run.Spec.Input.Raw) > 0 {
			if err := json.Unmarshal(run.Spec.Input.Raw, &inputMap); err != nil {
				inputMap = nil
			}
		}
		if expr := strings.TrimSpace(policy.Spec.Policy.DedupeKey); expr != "" {
			celEval := r.CEL
			if celEval == nil {
				if created, err := trigger.NewCELEvaluator(); err == nil {
					celEval = created
				}
			}
			if celEval != nil {
				if derived, derr := celEval.EvalDedupeKey(expr, inputMap); derr == nil && derived != "" {
					effectiveDedupeKey = derived
				}
			}
		}
		if effectiveDedupeKey == "" {
			effectiveDedupeKey = trigger.DefaultDedupeKey(policy.Name, inputMap)
		}
		run.Spec.DedupeKey = effectiveDedupeKey
	}

	// 0. Check Global Kill Switch before doing any work (zero LLM calls, zero mutations).
	if paused, pauseMsg, pauseErr := r.checkSystemPaused(ctx); pauseErr != nil {
		return ctrl.Result{}, pauseErr
	} else if paused {
		return ctrl.Result{}, r.skipRun(ctx, &run, &policy, preRunID, now, reasonSystemPaused, pauseMsg)
	}

	// 0b. Enforce same-namespace isolation for sandbox template references unless explicitly allowed.
	if err := validateSandboxTemplateNamespace(run.Namespace, r.AllowCrossNamespaceRefs, repo, &policy); err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, preRunID, now, err)
	}

	// 1. Enforce settleWindow (Pending -> Settling -> Running), skipped for
	//    explicit interactive triggers (gui, manual, sync_api, mcp).
	if !isInteractiveTrigger(run.Spec.TriggerSource) && policy.Spec.Policy.SettleWindow != nil && policy.Spec.Policy.SettleWindow.Duration > 0 {
		baseTime := run.CreationTimestamp.Time
		if baseTime.IsZero() {
			baseTime = now
		}
		settleUntil := baseTime.Add(policy.Spec.Policy.SettleWindow.Duration)
		if now.Before(settleUntil) {
			if run.Status.Phase != faberv1alpha1.RunPhaseSettling {
				run.Status.ObservedGeneration = run.Generation
				run.Status.Phase = faberv1alpha1.RunPhaseSettling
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
				if r.Store != nil && preRunID != "" {
					if existing, err := r.Store.GetRun(ctx, preRunID); err == nil {
						existing.Phase = string(faberv1alpha1.RunPhaseSettling)
						r.persistStoreRun(ctx, existing)
					}
				}
			}
			return ctrl.Result{RequeueAfter: settleUntil.Sub(now)}, nil
		}
	}

	// 1b. Post-settle live object CEL re-check (Watch Storm Guard Layer 1):
	//     verify the triggering Kubernetes object still exists and still matches
	//     the policy trigger Match CEL expression before any LLM or sandbox work.
	if cleared, err := r.checkPostSettleCondition(ctx, &policy, &run, preRunID, now); err != nil {
		return ctrl.Result{}, err
	} else if cleared {
		return ctrl.Result{}, nil
	}

	// 1c. Skip automatic re-triggers when an open pull request already exists
	//     for this policy and dedupe key so repeated watch retries do not push
	//     duplicate commits while a human reviews the open PR.
	if skipped, err := r.checkExistingOpenPR(ctx, repo, &policy, &run, preRunID, now); err != nil {
		return ctrl.Result{}, err
	} else if skipped {
		return ctrl.Result{}, nil
	}

	// 2. Enforce cooldown and maxRunsPerKey before starting execution.
	if cooledDown, err := r.isCooledDown(ctx, &policy, &run, preRunID, now); err != nil {
		return ctrl.Result{}, err
	} else if cooledDown {
		return ctrl.Result{}, r.skipRun(ctx, &run, &policy, preRunID, now, "Cooldown", "skipped due to policy cooldown window")
	}

	// 2a. Resolve effective PolicyTemplate, ModelProfile, ToolProfiles, NotificationProfiles,
	//     governor limits and default schema/routes.
	effective, err := ResolveEffectivePolicyConfig(ctx, r.Client, repo, &rawPolicy)
	if err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, preRunID, now, fmt.Errorf("resolve effective policy configuration: %w", err))
	}
	policy = *effective.Policy
	if err := validateSandboxTemplateNamespace(run.Namespace, r.AllowCrossNamespaceRefs, repo, &policy, effective.ToolProfiles...); err != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, preRunID, now, err)
	}
	if repo == nil {
		sandboxEnabled := policy.Spec.Tools.Sandbox != nil && policy.Spec.Tools.Sandbox.Enabled
		if sandboxEnabled || hasOpenPRRoute(effective.Routes) {
			return ctrl.Result{}, r.failRun(ctx, &run, &policy, preRunID, now, errors.New("repositoryRef.name is required when sandbox execution or OpenPR routes are enabled"))
		}
	}

	// 2b. Enforce global 24h USD spend cap and per-policy consecutive-failure
	//     circuit breaker before calling any LLM or creating any sandbox.
	tripped, releaseSpend, err := r.checkCircuitBreakers(ctx, &policy, effective.Limits, &run, preRunID, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if tripped {
		return ctrl.Result{}, nil
	}
	defer releaseSpend()

	// 3. Atomically enforce maxConcurrent across concurrent reconcile workers.
	maxConcurrent := int(policy.Spec.Policy.MaxConcurrent)
	if effective.Automation != nil {
		maxConcurrent = effective.Automation.Limits.EffectiveMaxConcurrent()
	} else if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	slotClaimed, activeCount, err := r.tryClaimPolicySlot(ctx, run.Namespace, policy.Name, run.Name, maxConcurrent)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !slotClaimed {
		if run.Status.Phase == "" {
			run.Status.ObservedGeneration = run.Generation
			run.Status.Phase = faberv1alpha1.RunPhasePending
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
	defer r.releasePolicySlot(run.Namespace, policy.Name, run.Name)

	// 4. Transition to Running and create store record using the planned tier
	//    consistently for status, store and faber_active_runs.
	tier1Cfg := resolveTier1Config(repo, &policy, effective.ToolProfiles...)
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
		return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, now, 0, plannedTier, nil)
	}

	startedAt := metav1.NewTime(now)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhaseRunning
	run.Status.Tier = int32(plannedTier) // #nosec G115 -- tier is 0 or 1
	run.Status.StartedAt = &startedAt
	run.Status.TranscriptRef = runID
	hydrateCorrelationStatus(&run)
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "Running",
		Message:            "executing remediation run",
	})
	if err := r.updateRunStatus(ctx, &run); err != nil {
		return ctrl.Result{}, err
	}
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
	modelPrimary := effective.Model.Primary
	if effective.Automation != nil && effective.Automation.Model.Primary != "" {
		modelPrimary = effective.Automation.Model.Primary
	}
	storeRun := &store.Run{
		ID:            runID,
		Namespace:     run.Namespace,
		Name:          run.Name,
		PolicyName:    policy.Name,
		RepoName:      repoName,
		DedupeKey:     run.Spec.DedupeKey,
		TriggerSource: run.Spec.TriggerSource,
		Phase:         string(faberv1alpha1.RunPhaseRunning),
		Tier:          plannedTier,
		DryRun:        run.Spec.DryRun,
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
		r.Metrics.IncActiveRuns(policy.Name, plannedTier)
		defer r.Metrics.DecActiveRuns(policy.Name, plannedTier)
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
	preCheckShortCircuited, preCheckEvidence, preCheckErr := r.evaluateRunPreChecks(execCtx, &policy, &run, storeRun, runID, now, nextSeq, logger)
	if preCheckErr != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, preCheckErr)
	}
	if preCheckShortCircuited {
		return ctrl.Result{}, nil
	}

	// 5. Build LLM client, three-layer context and scoped tools.
	llmClient, err := r.buildLLMClient(execCtx, policy.Namespace, effective.Model.Endpoint)
	if err != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, err)
	}

	asm := r.Assembler
	if asm == nil {
		asm = &gitopscontext.Assembler{
			K8sReader:       r.Client,
			Store:           r.Store,
			LearningEnabled: r.LearningEnabled,
			RulesFetcher:    gitopscontext.NewForgeRulesFetcher(r.Client, r.HTTPClient, r.Metrics),
			Logger:          logger,
		}
	}
	assembled, err := asm.Assemble(execCtx, gitopscontext.AssembleRequest{
		Repository: repo,
		Policy:     &policy,
		Run:        &run,
	})
	if err != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, err)
	}
	if preCheckEvidence != "" {
		assembled.UserMessage += preCheckEvidence
	}

	tools, err := r.buildTools(execCtx, policy.Namespace, effective.Tools, effective.TargetClusterRefs)
	if err != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, err)
	}

	var inputSchema []byte
	if policy.Spec.InputSchema != nil {
		inputSchema = policy.Spec.InputSchema.Raw
	}
	outputSchema := effective.OutputSchema

	sandboxProvider, err := r.resolveSandboxProvider(execCtx, repo, &policy, &run, runID, inputRaw, tier1Cfg, nextSeq, logger)
	if err != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), 0, plannedTier, storeRun)
		}
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, err)
	}

	var tier1Res *Tier1ExecutionResult
	beforeSandboxClose := func(hookCtx context.Context, sess runner.SandboxSession, _ *runner.RunResult) error {
		t1Sess, ok := sess.(sandbox.Tier1Session)
		if !ok {
			return nil
		}
		extractStart := time.Now()
		diff, diffErr := t1Sess.ExtractDiff(hookCtx)
		extractDur := time.Since(extractStart)
		if r.Metrics != nil {
			r.Metrics.ObserveExtractDiffDuration(policy.Name, extractDur)
		}
		filesChanged := 0
		linesChanged := 0
		if diff != nil {
			filesChanged = diff.ChangedFiles
			linesChanged = diff.ChangedLines
		}
		logger.Info("extracted sandbox diff",
			slog.String("runId", runID),
			slog.String("policy", policy.Name),
			slog.Int64("durationMs", extractDur.Milliseconds()),
			slog.Int("filesChanged", filesChanged),
			slog.Int("linesChanged", linesChanged),
		)
		extractPayload := map[string]any{
			"filesChanged": filesChanged,
			"linesChanged": linesChanged,
			"durationMs":   extractDur.Milliseconds(),
		}
		if diffErr != nil {
			extractPayload["error"] = diffErr.Error()
		}
		appendStepAndPublish(hookCtx, r.Store, logger, policy.Name, &store.RunStep{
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
		captured := &Tier1ExecutionResult{Diff: diff}
		if captured.HasChanges() {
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
		tier1Res = captured
		return nil
	}

	limitsSpec := limitsSpecFromRunLimits(effective.Limits)
	govCfg, govErr := governor.ConfigFromLimits(limitsSpec)
	if govErr != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, fmt.Errorf("build run governor: %w", govErr))
	}
	runGov := governor.New(govCfg)

	eng := &runner.Runner{
		LLM:     llmClient,
		Store:   r.Store,
		Metrics: r.Metrics,
		Logger:  logger,
	}
	res, runErr := eng.Run(execCtx, runner.RunRequest{
		RunID:              runID,
		PolicyName:         policy.Name,
		DedupeKey:          run.Spec.DedupeKey,
		Model:              effective.Model.Primary,
		FallbackModel:      effective.Model.Fallback,
		MaxOutputTokens:    int(effective.Model.MaxOutputTokens),
		ReasoningEffort:    effective.Model.ReasoningEffort,
		RepoStandards:      assembled.RepoStandards,
		SystemPrompt:       assembled.SystemPrompt,
		UserMessage:        assembled.UserMessage,
		InputJSON:          inputRaw,
		InputSchema:        inputSchema,
		OutputSchema:       outputSchema,
		Limits:             limitsSpec,
		Governor:           runGov,
		CodeMode:           codeModeConfigFromCRD(effective.Tools.CodeMode),
		Tools:              tools,
		Sandbox:            sandboxProvider,
		BeforeSandboxClose: beforeSandboxClose,
		NextSeq:            nextSeq,
	})

	finishedAt := nowFn().UTC()
	finishedMeta := metav1.NewTime(finishedAt)
	run.Status.FinishedAt = &finishedMeta
	if res != nil {
		run.Status.Steps = int32(res.Steps) // #nosec G115 -- step counts are bounded by governor maxSteps
		run.Status.Tier = int32(res.Tier)   // #nosec G115 -- tier is 0 or 1
		run.Status.SandboxClaimName = res.SandboxClaimName
		run.Status.Usage = &faberv1alpha1.TokenUsage{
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
		return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, finishedAt, int(run.Status.Steps), int(run.Status.Tier), storeRun)
	}

	if runErr != nil {
		run.Status.Phase = faberv1alpha1.RunPhaseFailed
		run.Status.Error = truncateStatusText(runErr.Error())
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             "Failed",
			Message:            run.Status.Error,
		})
		storeRun.Phase = string(faberv1alpha1.RunPhaseFailed)
		storeRun.Error = runErr.Error()
		storeRun.FinishedAt = &finishedAt

		r.persistStoreRun(ctx, storeRun)
		releaseSpend()
		if err := r.updateRunStatus(ctx, &run); err != nil {
			return ctrl.Result{}, err
		}
		r.publishLifecycleEvent(ctx, runID, policy.Name, "run.updated", map[string]any{"phase": storeRun.Phase, "error": storeRun.Error})
		if r.Metrics != nil {
			r.Metrics.RecordRunCompleted(policy.Name, string(run.Status.Phase), int(run.Status.Tier), run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
		}
		r.notifyRunFailed(ctx, &policy, &run, runID, storeRun.Error)
		return ctrl.Result{}, nil
	}

	// Success path: record structured output, evaluate hard diff policy gate
	// unconditionally before any GitHub mutation, then execute CEL routes.
	run.Status.Phase = faberv1alpha1.RunPhaseSucceeded
	if len(res.Output) > 0 {
		run.Status.Output = &apiextensionsv1.JSON{Raw: append([]byte(nil), res.Output...)}
		storeRun.OutputJSON = string(res.Output)
		extractOutputMetadata(res.Output, &run, storeRun)
		if storeRun.SuggestedRule != "" {
			r.recordSuggestedRuleSignal(ctx, repo, policy.Name, storeRun.ID, storeRun.SuggestedRule, logger)
		}
	}

	if tier1Res.HasChanges() {
		diffEval := r.DiffEvaluator
		if diffEval == nil {
			diffEval = gitopspolicy.NewEvaluator(r.Metrics)
		}
		gateStart := time.Now()
		evalRes := diffEval.Evaluate(gitopspolicy.EvalRequest{
			PolicyName: policy.Name,
			Repository: repo,
			Policy:     &policy,
			Diff:       tier1Res.Diff,
			Validation: tier1Res.Validation,
		})
		appendStepAndPublish(ctx, r.Store, logger, policy.Name, &store.RunStep{
			RunID: runID,
			Seq:   nextSeq(),
			Kind:  store.StepKindDiffGate,
			Name:  "diff_policy_gate",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"allowed":              evalRes.Allowed,
				"changedFiles":         evalRes.ChangedFiles,
				"changedLines":         evalRes.ChangedLines,
				"violations":           evalRes.Violations,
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
			Policy:    policy.Name,
			RunID:     runID,
			Outcome:   gateOutcome,
			Reason:    gateReason,
			CostUSD:   storeRun.CostUSD,
			Details: map[string]any{
				"changedFiles": evalRes.ChangedFiles,
				"changedLines": evalRes.ChangedLines,
				"violations":   len(evalRes.Violations),
			},
		})
		if !evalRes.Allowed {
			gateErr := evalRes.Err()
			finishedAt = nowFn().UTC()
			finishedMeta = metav1.NewTime(finishedAt)
			run.Status.FinishedAt = &finishedMeta
			run.Status.Phase = faberv1alpha1.RunPhaseFailed
			run.Status.Error = truncateStatusText(gateErr.Error())
			meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
				Type:               conditionTypeReady,
				Status:             metav1.ConditionFalse,
				ObservedGeneration: run.Generation,
				Reason:             "PolicyDenied",
				Message:            run.Status.Error,
			})
			storeRun.Phase = string(faberv1alpha1.RunPhaseFailed)
			storeRun.Error = gateErr.Error()
			storeRun.FinishedAt = &finishedAt

			if err := r.updateRunStatus(ctx, &run); err != nil {
				return ctrl.Result{}, err
			}
			r.persistStoreRun(ctx, storeRun)
			r.publishLifecycleEvent(ctx, runID, policy.Name, "run.updated", map[string]any{"phase": storeRun.Phase, "error": storeRun.Error})
			if r.Metrics != nil {
				r.Metrics.RecordRunCompleted(policy.Name, string(run.Status.Phase), int(run.Status.Tier), run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
			}
			r.notifyRunFailed(ctx, &policy, &run, runID, storeRun.Error)
			return ctrl.Result{}, nil
		}

		// Two-model independent verifier stage (Stage 4a): runs after hard diff gate
		// passes whenever an effective verifier model is configured.
		if verifierModel := strings.TrimSpace(effective.Model.Verifier); verifierModel != "" {
			if r.wasCancelled(ctx, execCtx, &run, runID) {
				return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), int(run.Status.Tier), storeRun)
			}

			run.Status.Phase = faberv1alpha1.RunPhaseVerifying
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
			storeRun.Phase = string(faberv1alpha1.RunPhaseVerifying)
			storeRun.ModelVerifier = verifierModel
			r.persistStoreRun(ctx, storeRun)

			var valPassed bool
			var valLog string
			if tier1Res.Validation != nil {
				valPassed = tier1Res.Validation.Passed
				valLog = tier1Res.Validation.Log
			}

			verStart := time.Now()
			verRes, verErr := eng.Verify(execCtx, runner.VerifyRequest{
				RunID:            runID,
				PolicyName:       policy.Name,
				DedupeKey:        run.Spec.DedupeKey,
				Model:            verifierModel,
				MaxOutputTokens:  int(effective.Model.MaxOutputTokens),
				ReasoningEffort:  effective.Model.ReasoningEffort,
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
			verDur := time.Since(verStart)
			verdictLog := observability.VerifierVerdictError
			verLogModel := verifierModel
			if verRes != nil {
				if strings.TrimSpace(verRes.Model) != "" {
					verLogModel = verRes.Model
				}
				if verRes.Duration > 0 {
					verDur = verRes.Duration
				}
			}
			if verErr == nil && verRes != nil {
				if verRes.Approved {
					verdictLog = observability.VerifierVerdictApproved
				} else {
					verdictLog = observability.VerifierVerdictRejected
				}
			}
			logger.Info("verifier completed",
				slog.String("runId", runID),
				slog.String("policy", policy.Name),
				slog.String("verifierModel", verLogModel),
				slog.String("verdict", verdictLog),
				slog.Int64("durationMs", verDur.Milliseconds()),
			)
			if verRes != nil {
				if verRes.Model != "" {
					storeRun.ModelVerifier = verRes.Model
				}
				storeRun.InputTokens += verRes.Usage.InputTokens
				storeRun.CachedTokens += verRes.Usage.CachedTokens
				storeRun.OutputTokens += verRes.Usage.OutputTokens
				storeRun.ReasoningTokens += verRes.Usage.ReasoningTokens
				storeRun.CostUSD += verRes.Usage.CostUSD
				if run.Status.Usage == nil {
					run.Status.Usage = &faberv1alpha1.TokenUsage{}
				}
				run.Status.Usage.InputTokens = storeRun.InputTokens
				run.Status.Usage.CachedTokens = storeRun.CachedTokens
				run.Status.Usage.OutputTokens = storeRun.OutputTokens
				run.Status.Usage.ReasoningTokens = storeRun.ReasoningTokens
				run.Status.Usage.CostUSD = formatUSD(storeRun.CostUSD)
			}

			if r.wasCancelled(ctx, execCtx, &run, runID) {
				return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), int(run.Status.Tier), storeRun)
			}

			if verErr != nil || verRes == nil || !verRes.Approved {
				verOutcome := "rejected"
				verReason := ""
				verCost := 0.0
				verUsedModel := verifierModel
				if verErr != nil {
					verOutcome = "failed"
					verReason = verErr.Error()
				} else if verRes != nil {
					verReason = verRes.Summary
					verCost = verRes.Usage.CostUSD
					if verRes.Model != "" {
						verUsedModel = verRes.Model
					}
				}
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventVerifierCompleted,
					Namespace: run.Namespace,
					Policy:    policy.Name,
					RunID:     runID,
					Outcome:   verOutcome,
					Reason:    verReason,
					CostUSD:   verCost,
					Details: map[string]any{
						"model": verUsedModel,
					},
				})
				finishedAt = nowFn().UTC()
				finishedMeta = metav1.NewTime(finishedAt)
				run.Status.FinishedAt = &finishedMeta
				run.Status.Phase = faberv1alpha1.RunPhaseFailed

				reason := "VerifierFailed"
				var errMsg string
				if verErr != nil {
					errMsg = fmt.Sprintf("independent verifier failed: %v", verErr)
				} else {
					reason = "VerifierRejected"
					if r.Metrics != nil {
						r.Metrics.IncPolicyDenial(policy.Name, observability.DenialVerifierRejected)
					}
					errMsg = formatVerifierRejection(verRes)
				}
				run.Status.Error = truncateStatusText(errMsg)
				meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
					Type:               conditionTypeReady,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: run.Generation,
					Reason:             reason,
					Message:            run.Status.Error,
				})
				storeRun.Phase = string(faberv1alpha1.RunPhaseFailed)
				storeRun.Error = errMsg
				storeRun.FinishedAt = &finishedAt

				if err := r.updateRunStatus(ctx, &run); err != nil {
					return ctrl.Result{}, err
				}
				r.persistStoreRun(ctx, storeRun)
				r.publishLifecycleEvent(ctx, runID, policy.Name, "run.updated", map[string]any{"phase": storeRun.Phase, "error": storeRun.Error})
				if r.Metrics != nil {
					r.Metrics.RecordRunCompleted(policy.Name, string(run.Status.Phase), int(run.Status.Tier), run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
				}
				r.notifyRunFailed(ctx, &policy, &run, runID, storeRun.Error)
				return ctrl.Result{}, nil
			}

			r.Audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventVerifierCompleted,
				Namespace: run.Namespace,
				Policy:    policy.Name,
				RunID:     runID,
				Outcome:   "approved",
				Reason:    verRes.Summary,
				CostUSD:   verRes.Usage.CostUSD,
				Details: map[string]any{
					"model": verRes.Model,
				},
			})
			tier1Res.VerifierSummary = verRes.Summary
			tier1Res.VerifierModel = verRes.Model
			run.Status.Phase = faberv1alpha1.RunPhaseSucceeded
		}
	}

	if r.wasCancelled(ctx, execCtx, &run, runID) {
		return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), int(run.Status.Tier), storeRun)
	}

	routeExec := r.resolveRouteExecutor(tier1Cfg.enabled, logger)

	matchedRoutes, matchErr := EvaluateMatchingRoutes(routeExec.CEL, &policy, res.Output)
	if matchErr != nil {
		run.Status.Phase = faberv1alpha1.RunPhaseFailed
		run.Status.Error = truncateStatusText(matchErr.Error())
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             "RouteFailed",
			Message:            run.Status.Error,
		})
		storeRun.Phase = string(faberv1alpha1.RunPhaseFailed)
		storeRun.Error = matchErr.Error()
		finishedAt = nowFn().UTC()
		finishedMeta = metav1.NewTime(finishedAt)
		run.Status.FinishedAt = &finishedMeta
		storeRun.FinishedAt = &finishedAt
		if err := r.updateRunStatus(ctx, &run); err != nil {
			return ctrl.Result{}, err
		}
		r.persistStoreRun(ctx, storeRun)
		r.publishLifecycleEvent(ctx, runID, policy.Name, "run.updated", map[string]any{"phase": storeRun.Phase, "error": storeRun.Error})
		if r.Metrics != nil {
			r.Metrics.RecordRunCompleted(policy.Name, string(run.Status.Phase), int(run.Status.Tier), run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
		}
		r.notifyRunFailed(ctx, &policy, &run, runID, storeRun.Error)
		return ctrl.Result{}, nil
	}

	// Check whether any matched route requires an independent AITL verifier even
	// when no Tier 1 sandbox diff was produced (for example k8s_action or webhook).
	verifierRan := tier1Res != nil && strings.TrimSpace(tier1Res.VerifierModel) != ""
	verifierApproved := verifierRan
	verifierReason := ""
	if tier1Res != nil {
		verifierReason = tier1Res.VerifierSummary
	}
	if !verifierRan && !run.Spec.DryRun && r.anyMatchedRouteUsesAITL(ctx, effective, &policy, matchedRoutes) {
		aitlVerifierModel := resolvePolicyVerifierModel(&policy, effective.ModelProfile)
		if aitlVerifierModel != "" {
			if r.wasCancelled(ctx, execCtx, &run, runID) {
				return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), int(run.Status.Tier), storeRun)
			}
			run.Status.Phase = faberv1alpha1.RunPhaseVerifying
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
			storeRun.Phase = string(faberv1alpha1.RunPhaseVerifying)
			storeRun.ModelVerifier = aitlVerifierModel
			r.persistStoreRun(ctx, storeRun)

			verRes, verErr := eng.Verify(execCtx, runner.VerifyRequest{
				RunID:           runID,
				PolicyName:      policy.Name,
				DedupeKey:       run.Spec.DedupeKey,
				Model:           aitlVerifierModel,
				MaxOutputTokens: int(effective.Model.MaxOutputTokens),
				ReasoningEffort: effective.Model.ReasoningEffort,
				RepoStandards:   assembled.RepoStandards,
				PolicyPrompt:    assembled.SystemPrompt,
				InputJSON:       inputRaw,
				PrimaryOutput:   res.Output,
				Governor:        runGov,
				NextSeq:         nextSeq,
			})
			if verRes != nil {
				if verRes.Model != "" {
					storeRun.ModelVerifier = verRes.Model
				}
				storeRun.InputTokens += verRes.Usage.InputTokens
				storeRun.CachedTokens += verRes.Usage.CachedTokens
				storeRun.OutputTokens += verRes.Usage.OutputTokens
				storeRun.ReasoningTokens += verRes.Usage.ReasoningTokens
				storeRun.CostUSD += verRes.Usage.CostUSD
				if run.Status.Usage == nil {
					run.Status.Usage = &faberv1alpha1.TokenUsage{}
				}
				run.Status.Usage.InputTokens = storeRun.InputTokens
				run.Status.Usage.CachedTokens = storeRun.CachedTokens
				run.Status.Usage.OutputTokens = storeRun.OutputTokens
				run.Status.Usage.ReasoningTokens = storeRun.ReasoningTokens
				run.Status.Usage.CostUSD = formatUSD(storeRun.CostUSD)
			}
			verifierRan = true
			if verErr != nil || verRes == nil || !verRes.Approved {
				verifierApproved = false
				if verErr != nil {
					verifierReason = verErr.Error()
				} else if verRes != nil {
					verifierReason = formatVerifierRejection(verRes)
				}
			} else {
				verifierApproved = true
				verifierReason = verRes.Summary
				if tier1Res == nil {
					tier1Res = &Tier1ExecutionResult{}
				}
				tier1Res.VerifierSummary = verRes.Summary
				tier1Res.VerifierModel = verRes.Model
			}
			run.Status.Phase = faberv1alpha1.RunPhaseSucceeded
		}
	}

	dispatchOpts := routeDispatchOptions{
		Effective:        effective,
		Repo:             repo,
		Policy:           &policy,
		Run:              &run,
		RunID:            runID,
		Output:           res.Output,
		Tier1:            tier1Res,
		MatchedRoutes:    matchedRoutes,
		RouteExec:        routeExec,
		VerifierRan:      verifierRan,
		VerifierApproved: verifierApproved,
		VerifierReason:   verifierReason,
		NextSeq:          nextSeq,
		Logger:           logger,
	}

	// Stage 5a / v1.4.0 HITL: if not dry-run and any matching route requires human
	// approval (via requireApproval or ActionProfile HITL/change-freeze/demotion),
	// checkpoint validated post-sandbox state and pause in WaitingApproval.
	needsApproval, approvalEvalErr := r.evaluateRoutesApprovalNeed(execCtx, dispatchOpts)
	if approvalEvalErr != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, approvalEvalErr)
	}
	if needsApproval {
		return r.pauseForApproval(ctx, repo, &policy, &run, storeRun, runID, res.Output, tier1Res, matchedRoutes, now, nextSeq)
	}

	// Re-check Global Kill Switch right before executing mutating route actions.
	if paused, pauseMsg, pauseErr := r.checkSystemPaused(execCtx); pauseErr != nil {
		return ctrl.Result{}, r.failRun(ctx, &run, &policy, runID, now, pauseErr)
	} else if paused {
		return ctrl.Result{}, r.skipRun(ctx, &run, &policy, runID, nowFn().UTC(), reasonSystemPaused, pauseMsg)
	}

	if routeErr := r.executeMatchedRoutes(execCtx, dispatchOpts); routeErr != nil {
		if r.wasCancelled(ctx, execCtx, &run, runID) {
			return ctrl.Result{}, r.cancelRun(ctx, &run, policy.Name, runID, now, nowFn().UTC(), int(run.Status.Steps), int(run.Status.Tier), storeRun)
		}
		run.Status.Phase = faberv1alpha1.RunPhaseFailed
		run.Status.Error = truncateStatusText(routeErr.Error())
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: run.Generation,
			Reason:             "RouteFailed",
			Message:            run.Status.Error,
		})
		storeRun.Phase = string(faberv1alpha1.RunPhaseFailed)
		storeRun.Error = routeErr.Error()
	} else {
		r.cleanupStalePRIfNeeded(execCtx, repo, &policy, &run, runID, res.Output, tier1Res, nextSeq, logger)
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: run.Generation,
			Reason:             "Succeeded",
			Message:            "remediation run completed",
		})
		storeRun.Phase = string(faberv1alpha1.RunPhaseSucceeded)
	}

	finishedAt = nowFn().UTC()
	finishedMeta = metav1.NewTime(finishedAt)
	run.Status.FinishedAt = &finishedMeta
	if run.Status.PR != nil {
		storeRun.PRURL = run.Status.PR.URL
		storeRun.PRNumber = int(run.Status.PR.Number)
		storeRun.PRBranch = run.Status.PR.Branch
		storeRun.PRCommitSHA = run.Status.PR.CommitSHA
		storeRun.PRVerified = run.Status.PR.Verified
		storeRun.PRState = string(run.Status.PR.State)
	}
	storeRun.FinishedAt = &finishedAt

	// Persist terminal store state BEFORE updating Kubernetes CR status so a
	// transient API status update error never re-executes external routes on retry.
	r.persistStoreRun(ctx, storeRun)
	releaseSpend()
	if err := r.updateRunStatus(ctx, &run); err != nil {
		return ctrl.Result{}, err
	}
	r.publishLifecycleEvent(ctx, runID, policy.Name, "run.updated", map[string]any{
		"phase":   storeRun.Phase,
		"steps":   storeRun.Steps,
		"costUsd": storeRun.CostUSD,
	})
	if r.Metrics != nil {
		r.Metrics.RecordRunCompleted(policy.Name, string(run.Status.Phase), int(run.Status.Tier), run.Spec.TriggerSource, finishedAt.Sub(now), int(run.Status.Steps))
	}
	switch run.Status.Phase {
	case faberv1alpha1.RunPhaseSucceeded:
		r.closePolicyCircuitIfOpen(ctx, &policy, runID)
		r.notifyPROpened(ctx, &policy, &run, runID)
	case faberv1alpha1.RunPhaseFailed:
		r.notifyRunFailed(ctx, &policy, &run, runID, storeRun.Error)
	}
	return ctrl.Result{}, nil
}

func (r *RemediationRunReconciler) updateRunStatus(ctx context.Context, run *faberv1alpha1.RemediationRun) error {
	if err := faberv1alpha1.ValidateStatusSize(&run.Status); err != nil {
		// Compact oversized Output off-etcd while preserving full output in internal/store.
		compact, marshalErr := json.Marshal(map[string]any{
			"compacted":     true,
			"transcriptRef": run.Status.TranscriptRef,
			"reason":        "output exceeded 64 KiB etcd status budget; full output stored in internal/store",
		})
		if marshalErr != nil {
			return fmt.Errorf("controller: compact oversized status: %w", err)
		}
		run.Status.Output = &apiextensionsv1.JSON{Raw: compact}
		run.Status.Error = truncateStatusText(run.Status.Error)
		run.Status.SuggestedRule = truncateStatusText(run.Status.SuggestedRule)
		if err2 := faberv1alpha1.ValidateStatusSize(&run.Status); err2 != nil {
			return fmt.Errorf("controller: status still exceeds etcd cap after compaction: %w", err2)
		}
	}
	err := r.Status().Update(ctx, run)
	if apierrors.IsConflict(err) {
		var latest faberv1alpha1.RemediationRun
		if getErr := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &latest); getErr == nil {
			latest.Status = run.Status
			err = r.Status().Update(ctx, &latest)
			if err == nil {
				*run = latest
			}
		}
	}
	if err != nil {
		return fmt.Errorf("controller: update RemediationRun status: %w", err)
	}
	if run.Status.Phase.IsTerminal() {
		r.markCompletedKey(runExecutionKey(run, resolveRunID(run)))
	}
	return nil
}

func (r *RemediationRunReconciler) cancelRun(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	policyName string,
	runID string,
	startedAt time.Time,
	finishedAt time.Time,
	steps int,
	tier int,
	storeRun *store.Run,
) error {
	statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	finishedMeta := metav1.NewTime(finishedAt)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhaseCancelled
	run.Status.FinishedAt = &finishedMeta
	if runID != "" && run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = runID
	}
	const cancelMsg = "remediation run cancelled"
	run.Status.Error = cancelMsg
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             "Cancelled",
		Message:            cancelMsg,
	})
	if err := r.updateRunStatus(statusCtx, run); err != nil {
		return err
	}

	if r.Store != nil && runID != "" {
		if storeRun != nil {
			storeRun.Phase = string(faberv1alpha1.RunPhaseCancelled)
			storeRun.Error = cancelMsg
			storeRun.FinishedAt = &finishedAt
			r.persistStoreRun(statusCtx, storeRun)
		} else if existing, err := r.Store.GetRun(statusCtx, runID); err == nil {
			existing.Phase = string(faberv1alpha1.RunPhaseCancelled)
			existing.Error = cancelMsg
			existing.FinishedAt = &finishedAt
			r.persistStoreRun(statusCtx, existing)
		}
		r.publishLifecycleEvent(statusCtx, runID, policyName, "run.cancelled", map[string]any{
			"phase":  string(faberv1alpha1.RunPhaseCancelled),
			"reason": cancelMsg,
		})
	}
	if r.Metrics != nil && policyName != "" {
		dur := finishedAt.Sub(startedAt)
		if dur < 0 {
			dur = 0
		}
		r.Metrics.RecordRunCompleted(policyName, string(faberv1alpha1.RunPhaseCancelled), tier, run.Spec.TriggerSource, dur, steps)
	}
	return nil
}

func (r *RemediationRunReconciler) failRun(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	policy *faberv1alpha1.MaintenancePolicy,
	runID string,
	startedAt time.Time,
	cause error,
) error {
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	finished := nowFn().UTC()
	finishedMeta := metav1.NewTime(finished)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhaseFailed
	run.Status.FinishedAt = &finishedMeta
	if runID != "" && run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = runID
	}
	run.Status.Error = truncateStatusText(cause.Error())
	failReason := "Failed"
	var crossNSErr *crossNamespaceRefError
	if errors.As(cause, &crossNSErr) {
		failReason = reasonCrossNamespaceRefDenied
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: run.Generation,
		Reason:             failReason,
		Message:            run.Status.Error,
	})
	if err := r.updateRunStatus(ctx, run); err != nil {
		return err
	}
	policyName := run.Spec.PolicyRef.Name
	if policy != nil {
		policyName = policy.Name
	}
	if r.Store != nil && runID != "" {
		if existing, err := r.Store.GetRun(ctx, runID); err == nil {
			existing.Phase = string(faberv1alpha1.RunPhaseFailed)
			existing.Error = cause.Error()
			existing.FinishedAt = &finished
			r.persistStoreRun(ctx, existing)
		}
		r.publishLifecycleEvent(ctx, runID, policyName, "run.failed", map[string]any{
			"phase": string(faberv1alpha1.RunPhaseFailed),
			"error": cause.Error(),
		})
	}
	if r.Metrics != nil && policy != nil {
		r.Metrics.RecordRunCompleted(policy.Name, string(faberv1alpha1.RunPhaseFailed), int(run.Status.Tier), run.Spec.TriggerSource, finished.Sub(startedAt), int(run.Status.Steps))
	}
	if policy != nil {
		r.notifyRunFailed(ctx, policy, run, runID, cause.Error())
	}
	return nil
}

func (r *RemediationRunReconciler) skipRun(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	policy *faberv1alpha1.MaintenancePolicy,
	runID string,
	now time.Time,
	reason, message string,
) error {
	if runID == "" && r.Store != nil {
		runID = uuid.NewString()
	}
	finishedMeta := metav1.NewTime(now)
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhaseSkipped
	run.Status.FinishedAt = &finishedMeta
	if runID != "" && run.Status.TranscriptRef == "" {
		run.Status.TranscriptRef = runID
	}
	condStatus := metav1.ConditionTrue
	if reason == reasonCircuitOpen || reason == reasonNamespaceCostCapExceeded || reason == reasonSystemPaused {
		condStatus = metav1.ConditionFalse
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             condStatus,
		ObservedGeneration: run.Generation,
		Reason:             reason,
		Message:            message,
	})
	if err := r.updateRunStatus(ctx, run); err != nil {
		return err
	}
	policyName := run.Spec.PolicyRef.Name
	if policy != nil {
		policyName = policy.Name
	}
	if r.Store != nil && runID != "" {
		if existing, err := r.Store.GetRun(ctx, runID); err == nil {
			existing.Phase = string(faberv1alpha1.RunPhaseSkipped)
			existing.Error = message
			existing.FinishedAt = &now
			r.persistStoreRun(ctx, existing)
		} else if errors.Is(err, store.ErrNotFound) {
			var inputRaw []byte
			if run.Spec.Input != nil {
				inputRaw = run.Spec.Input.Raw
			}
			repoName := ""
			modelPrimary := ""
			if policy != nil {
				repoName = policy.Spec.RepositoryRef.Name
				modelPrimary = strings.TrimSpace(policy.Status.EffectiveModel)
				if modelPrimary == "" {
					modelPrimary = strings.TrimSpace(policy.Spec.Model.Primary)
				}
			}
			skippedRun := &store.Run{
				ID:            runID,
				Namespace:     run.Namespace,
				Name:          run.Name,
				PolicyName:    policyName,
				RepoName:      repoName,
				DedupeKey:     run.Spec.DedupeKey,
				TriggerSource: run.Spec.TriggerSource,
				Phase:         string(faberv1alpha1.RunPhaseSkipped),
				Tier:          0,
				DryRun:        run.Spec.DryRun,
				InputJSON:     string(inputRaw),
				ModelPrimary:  modelPrimary,
				Error:         message,
				StartedAt:     now,
				FinishedAt:    &now,
			}
			if createErr := r.Store.CreateRun(ctx, skippedRun); createErr != nil {
				r.logger().Warn("create skipped store run failed", slog.String("run_id", runID), slog.Any("error", createErr))
			}
		}
		r.publishLifecycleEvent(ctx, runID, policyName, "run.skipped", map[string]any{
			"phase":   string(faberv1alpha1.RunPhaseSkipped),
			"reason":  reason,
			"message": message,
		})
	}
	if r.Metrics != nil && policy != nil {
		r.Metrics.RecordRunCompleted(policy.Name, string(faberv1alpha1.RunPhaseSkipped), 0, run.Spec.TriggerSource, 0, 0)
	}
	return nil
}

func (r *RemediationRunReconciler) buildLLMClient(ctx context.Context, namespace string, ep faberv1alpha1.ModelEndpointConfig) (llm.Client, error) {
	apiKey, err := r.readSecretString(ctx, namespace, ep.APIKeySecretRef)
	if err != nil {
		return nil, fmt.Errorf("read model API key: %w", err)
	}
	factory := r.LLMClientFactory
	if factory == nil {
		factory = llm.NewClient
	}
	return factory(llm.ClientConfig{
		Protocol:   llm.Protocol(ep.Protocol),
		BaseURL:    ep.BaseURL,
		APIKey:     apiKey,
		HTTPClient: r.HTTPClient,
	})
}

func (r *RemediationRunReconciler) buildTools(
	ctx context.Context,
	namespace string,
	resolved faberv1alpha1.ResolvedTools,
	targetClusterRefs []faberv1alpha1.ObjectRef,
) ([]runner.Tool, error) {
	var tools []runner.Tool

	for _, mcpCfg := range resolved.MCP {
		var bearer string
		if mcpCfg.AuthSecretRef != nil {
			tok, err := r.readSecretString(ctx, namespace, *mcpCfg.AuthSecretRef)
			if err != nil {
				return nil, fmt.Errorf("read MCP %q auth secret: %w", mcpCfg.Name, err)
			}
			bearer = tok
		}
		mc, err := mcp.NewClient(mcp.Config{
			Name:        mcpCfg.Name,
			URL:         mcpCfg.URL,
			BearerToken: bearer,
			AllowTools:  mcpCfg.AllowTools,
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

	if len(resolved.Kubernetes) > 0 {
		clusterClients, err := r.buildRemoteClusterClients(ctx, namespace, targetClusterRefs, resolved.Kubernetes)
		if err != nil {
			return nil, err
		}
		tk, err := k8stool.NewToolkit(k8stool.Config{
			Scopes:         k8sScopesFromCRD(resolved.Kubernetes),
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

	ociTools, err := r.buildOCITools(ctx, namespace, resolved.OCI)
	if err != nil {
		return nil, err
	}
	tools = append(tools, ociTools...)

	httpTools, err := r.buildHTTPFetchTools(resolved.HTTPFetch)
	if err != nil {
		return nil, err
	}
	tools = append(tools, httpTools...)

	return tools, nil
}

func limitsSpecFromRunLimits(limits faberv1alpha1.RunLimits) governor.LimitsSpec {
	spec := governor.LimitsSpec{
		MaxSteps:        limits.MaxSteps,
		MaxInputTokens:  limits.MaxInputTokens,
		MaxOutputTokens: limits.MaxOutputTokens,
		MaxCostUSD:      limits.MaxCostUSD,
		ToolOutputBytes: limits.ToolOutputBytes,
	}
	if limits.Timeout != nil {
		spec.Timeout = limits.Timeout.Duration
	}
	return spec
}

func (r *RemediationRunReconciler) buildRemoteClusterClients(
	ctx context.Context,
	policyNamespace string,
	refs []faberv1alpha1.ObjectRef,
	scopes []faberv1alpha1.K8sToolScope,
) (map[string]k8stool.ClusterClient, error) {
	allRefs := collectTargetClusterRefs(policyNamespace, refs, scopes)
	if len(allRefs) == 0 {
		return nil, nil
	}
	if r.ClusterPool == nil {
		return nil, errors.New("multi-cluster client pool is not configured for TargetClusterRefs")
	}

	out := make(map[string]k8stool.ClusterClient, len(allRefs))
	for _, ref := range allRefs {
		ns := strings.TrimSpace(ref.Namespace)
		if ns == "" {
			ns = policyNamespace
		}
		if ns != policyNamespace && !r.AllowCrossNamespaceRefs {
			return nil, &crossNamespaceRefError{
				msg: fmt.Sprintf("cross-namespace TargetCluster %s/%s denied for namespace %q", ns, ref.Name, policyNamespace),
			}
		}
		var tc faberv1alpha1.TargetCluster
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, &tc); err != nil {
			return nil, fmt.Errorf("load TargetCluster %s/%s: %w", ns, ref.Name, err)
		}
		clients, err := r.ClusterPool.GetClients(ctx, &tc)
		if err != nil {
			return nil, fmt.Errorf("resolve TargetCluster %s/%s clients: %w", ns, ref.Name, err)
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

func k8sScopesFromCRD(in []faberv1alpha1.K8sToolScope) []k8stool.Scope {
	out := make([]k8stool.Scope, len(in))
	for i, s := range in {
		verbs := make([]k8stool.ReadVerb, len(s.Verbs))
		for j, v := range s.Verbs {
			verbs[j] = k8stool.ReadVerb(v)
		}
		out[i] = k8stool.Scope{
			Cluster:    strings.TrimSpace(s.Cluster),
			APIGroups:  s.APIGroups,
			Resources:  s.Resources,
			Namespaces: s.Namespaces,
			Verbs:      verbs,
		}
	}
	return out
}

func (r *RemediationRunReconciler) readSecretString(ctx context.Context, namespace string, ref faberv1alpha1.SecretKeyRef) (string, error) {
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

func (r *RemediationRunReconciler) checkExistingOpenPR(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	now time.Time,
) (bool, error) {
	if r.Store == nil || policy == nil || run == nil {
		return false, nil
	}
	if run.Spec.DryRun || policy.Spec.Policy.CloseStalePRs {
		return false, nil
	}
	if !isReactiveEventTrigger(run.Spec.TriggerSource) {
		return false, nil
	}
	dedupeKey := strings.TrimSpace(run.Spec.DedupeKey)
	if dedupeKey == "" {
		return false, nil
	}

	openRuns, err := r.Store.ListRuns(ctx, store.RunFilter{
		PolicyName: policy.Name,
		DedupeKey:  dedupeKey,
		PRState:    string(faberv1alpha1.PullRequestStateOpen),
		Limit:      20,
	})
	if err != nil {
		return false, fmt.Errorf("controller: check existing open PR: %w", err)
	}
	for i := range openRuns {
		candidate := openRuns[i]
		if candidate.PRNumber <= 0 {
			continue
		}
		if candidate.ID == run.Status.TranscriptRef || (runID != "" && candidate.ID == runID) {
			continue
		}
		if repo != nil && candidate.RepoName != "" && candidate.RepoName != repo.Name {
			continue
		}
		msg := fmt.Sprintf("Skipped because open PR #%d already exists for key %s", candidate.PRNumber, dedupeKey)
		r.logger().Info("existing open pull request found for dedupe key, skipping automatic re-trigger",
			slog.String("run", run.Name),
			slog.String("policy", policy.Name),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("pr_number", candidate.PRNumber),
			slog.String("trigger_source", run.Spec.TriggerSource),
		)
		if r.Metrics != nil {
			r.Metrics.IncTriggerDropped(policy.Name, observability.TriggerDropReasonOpenPRExists)
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: run.Namespace,
			Policy:    policy.Name,
			RunID:     runID,
			Actor:     run.Spec.TriggerSource,
			Outcome:   "dropped",
			Reason:    observability.TriggerDropReasonOpenPRExists,
			Details: map[string]any{
				"runName":   run.Name,
				"dedupeKey": dedupeKey,
				"prNumber":  candidate.PRNumber,
				"prUrl":     candidate.PRURL,
			},
		})
		if err := r.skipRun(ctx, run, policy, runID, now, "OpenPRExists", msg); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func (r *RemediationRunReconciler) isCooledDown(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, run *faberv1alpha1.RemediationRun, runID string, now time.Time) (bool, error) {
	if run.Spec.DedupeKey == "" || policy.Spec.Policy.Cooldown == nil || policy.Spec.Policy.Cooldown.Duration <= 0 {
		return false, nil
	}
	cutoff := now.Add(-policy.Spec.Policy.Cooldown.Duration)
	maxPerKey := int(policy.Spec.Policy.MaxRunsPerKey)
	if maxPerKey <= 0 {
		maxPerKey = 1
	}

	if r.Store != nil {
		records, err := r.Store.ListRecentByDedupeKey(ctx, policy.Name, run.Spec.DedupeKey, maxPerKey+5)
		if err != nil {
			return false, err
		}
		recent := 0
		for _, rec := range records {
			if rec.RunID == run.Status.TranscriptRef || (runID != "" && rec.RunID == runID) {
				continue
			}
			if rec.Phase == string(faberv1alpha1.RunPhaseSkipped) || rec.Phase == string(faberv1alpha1.RunPhaseCancelled) {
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

	var list faberv1alpha1.RemediationRunList
	if err := r.List(ctx, &list, client.InNamespace(run.Namespace)); err != nil {
		return false, err
	}
	k8sRecent := 0
	for i := range list.Items {
		item := &list.Items[i]
		if item.Name == run.Name || item.Spec.PolicyRef.Name != policy.Name || item.Spec.DedupeKey != run.Spec.DedupeKey {
			continue
		}
		if item.Status.FinishedAt != nil && !item.Status.FinishedAt.Time.Before(cutoff) &&
			item.Status.Phase != faberv1alpha1.RunPhaseSkipped &&
			item.Status.Phase != faberv1alpha1.RunPhaseCancelled {
			k8sRecent++
		}
	}
	return k8sRecent >= maxPerKey, nil
}

func resolveRunID(run *faberv1alpha1.RemediationRun) string {
	if run == nil {
		return ""
	}
	if id := strings.TrimSpace(run.Status.TranscriptRef); id != "" {
		return id
	}
	if run.Annotations != nil {
		if id := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationRunID]); id != "" {
			return id
		}
	}
	return ""
}

func isInteractiveTrigger(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "gui", "manual", "sync_api", "mcp":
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

func hasCancelAnnotation(run *faberv1alpha1.RemediationRun) bool {
	if run == nil || run.Annotations == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationCancelRequested]), "true")
}

func (r *RemediationRunReconciler) isCancellationRequested(run *faberv1alpha1.RemediationRun, runID string) bool {
	if hasCancelAnnotation(run) {
		return true
	}
	if r.CancelRegistry != nil && runID != "" && r.CancelRegistry.IsCancelled(runID) {
		return true
	}
	return false
}

func (r *RemediationRunReconciler) wasCancelled(parentCtx, execCtx context.Context, run *faberv1alpha1.RemediationRun, runID string) bool {
	if r.isCancellationRequested(run, runID) {
		return true
	}
	if execCtx.Err() != nil && parentCtx.Err() == nil {
		return true
	}
	if run != nil && r.Client != nil {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 2*time.Second)
		defer cancel()
		var latest faberv1alpha1.RemediationRun
		if err := r.Get(checkCtx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &latest); err == nil {
			if hasCancelAnnotation(&latest) {
				return true
			}
		}
	}
	return false
}

func (r *RemediationRunReconciler) publishLifecycleEvent(ctx context.Context, runID, policyName, eventType string, payload map[string]any) {
	if r.Store == nil || runID == "" {
		return
	}
	if _, err := r.Store.Publish(ctx, store.RunEvent{
		RunID:       runID,
		PolicyName:  policyName,
		Type:        eventType,
		PayloadJSON: marshalJSONOrEmpty(payload),
	}); err != nil {
		r.logger().Warn("publish run lifecycle event failed", slog.String("run_id", runID), slog.String("type", eventType), slog.Any("error", err))
	}
}

func (r *RemediationRunReconciler) persistStoreRun(ctx context.Context, run *store.Run) {
	if r.Store == nil || run == nil || run.ID == "" {
		return
	}
	if err := r.Store.UpdateRun(ctx, run); err != nil && !errors.Is(err, store.ErrNotFound) {
		r.logger().Warn("update store run failed", slog.String("run_id", run.ID), slog.Any("error", err))
	}
}

func (r *RemediationRunReconciler) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// SetupWithManager registers RemediationRunReconciler with the controller manager.
func (r *RemediationRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	workers := r.MaxConcurrentReconciles
	if workers <= 0 {
		workers = defaultMaxConcurrentReconciles
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.RemediationRun{}).
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: workers}).
		WithEventFilter(remediationRunEventPredicate()).
		Complete(r)
}

func remediationRunEventPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(_ event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			oldAnn := e.ObjectOld.GetAnnotations()
			newAnn := e.ObjectNew.GetAnnotations()
			if oldAnn[faberv1alpha1.AnnotationCancelRequested] != newAnn[faberv1alpha1.AnnotationCancelRequested] {
				return true
			}
			if oldAnn[faberv1alpha1.AnnotationApprovalDecision] != newAnn[faberv1alpha1.AnnotationApprovalDecision] {
				return true
			}
			if oldAnn[faberv1alpha1.AnnotationRunID] != newAnn[faberv1alpha1.AnnotationRunID] {
				return true
			}
			return false
		},
		DeleteFunc: func(_ event.DeleteEvent) bool {
			return false
		},
		GenericFunc: func(_ event.GenericEvent) bool {
			return true
		},
	}
}

func runExecutionKey(run *faberv1alpha1.RemediationRun, runID string) string {
	if run == nil {
		return runID
	}
	if uid := strings.TrimSpace(string(run.UID)); uid != "" {
		return "uid:" + uid
	}
	if runID != "" {
		return "run:" + runID
	}
	return "cr:" + run.Namespace + "/" + run.Name
}

func (r *RemediationRunReconciler) isCompletedKey(key string) bool {
	if key == "" {
		return false
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	_, ok := r.completedKeys[key]
	return ok
}

func (r *RemediationRunReconciler) markCompletedKey(key string) {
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
	if len(r.completedRing) >= maxCompletedKeyMemory {
		oldest := r.completedRing[0]
		delete(r.completedKeys, oldest)
		r.completedRing = r.completedRing[1:]
	}
	r.completedKeys[key] = struct{}{}
	r.completedRing = append(r.completedRing, key)
}

func (r *RemediationRunReconciler) tryClaimExecution(key string) bool {
	if key == "" {
		return true
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	if _, done := r.completedKeys[key]; done {
		return false
	}
	if r.activeKeys == nil {
		r.activeKeys = make(map[string]struct{})
	}
	if _, active := r.activeKeys[key]; active {
		return false
	}
	r.activeKeys[key] = struct{}{}
	return true
}

func (r *RemediationRunReconciler) releaseExecution(key string) {
	if key == "" {
		return
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	delete(r.activeKeys, key)
}

// IsRunActive reports whether this controller process is currently executing the
// specified RemediationRun or run ID.
func (r *RemediationRunReconciler) IsRunActive(run *faberv1alpha1.RemediationRun, runID string) bool {
	if r == nil {
		return false
	}
	key := runExecutionKey(run, runID)
	r.execMu.Lock()
	_, active := r.activeKeys[key]
	if !active && runID != "" {
		_, active = r.activeKeys["run:"+runID]
	}
	r.execMu.Unlock()
	return active
}

func (r *RemediationRunReconciler) tryClaimPolicySlot(
	ctx context.Context,
	namespace, policyName, runName string,
	maxConcurrent int,
) (bool, int, error) {
	key := namespace + "/" + policyName
	r.execMu.Lock()
	defer r.execMu.Unlock()

	var list faberv1alpha1.RemediationRunList
	if err := r.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return false, 0, fmt.Errorf("controller: list active runs: %w", err)
	}
	activeSet := make(map[string]struct{})
	for i := range list.Items {
		item := &list.Items[i]
		if item.Name == runName || item.Spec.PolicyRef.Name != policyName {
			continue
		}
		if item.Status.Phase == faberv1alpha1.RunPhaseRunning || item.Status.Phase == faberv1alpha1.RunPhaseVerifying {
			activeSet[item.Name] = struct{}{}
		}
	}
	for name := range r.policyActiveSlots[key] {
		if name != runName {
			activeSet[name] = struct{}{}
		}
	}
	if len(activeSet) >= maxConcurrent {
		return false, len(activeSet), nil
	}
	if r.policyActiveSlots == nil {
		r.policyActiveSlots = make(map[string]map[string]struct{})
	}
	if r.policyActiveSlots[key] == nil {
		r.policyActiveSlots[key] = make(map[string]struct{})
	}
	r.policyActiveSlots[key][runName] = struct{}{}
	return true, len(activeSet) + 1, nil
}

func (r *RemediationRunReconciler) releasePolicySlot(namespace, policyName, runName string) {
	key := namespace + "/" + policyName
	r.execMu.Lock()
	if slots := r.policyActiveSlots[key]; slots != nil {
		delete(slots, runName)
		if len(slots) == 0 {
			delete(r.policyActiveSlots, key)
		}
	}
	r.execMu.Unlock()
}

func (r *RemediationRunReconciler) startRemoteCancelWatcher(
	execCtx context.Context,
	execCancel context.CancelFunc,
	key types.NamespacedName,
	runID string,
) <-chan struct{} {
	done := make(chan struct{})
	interval := r.CancelPollInterval
	if interval <= 0 {
		interval = defaultCancelPollInterval
	}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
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
				if reader != nil {
					var latest faberv1alpha1.RemediationRun
					if err := reader.Get(execCtx, key, &latest); err == nil {
						if r.isCancellationRequested(&latest, runID) {
							execCancel()
							return
						}
					}
				}
				if r.Store != nil && runID != "" {
					if stRun, err := r.Store.GetRun(execCtx, runID); err == nil &&
						faberv1alpha1.RunPhase(stRun.Phase) == faberv1alpha1.RunPhaseCancelled {
						execCancel()
						return
					}
				}
			}
		}
	}()
	return done
}

func (r *RemediationRunReconciler) isAlreadyTerminalInStore(ctx context.Context, run *faberv1alpha1.RemediationRun, runID string) bool {
	_, ok := r.findTerminalStoreRun(ctx, run, runID)
	return ok
}

func (r *RemediationRunReconciler) findTerminalStoreRun(ctx context.Context, run *faberv1alpha1.RemediationRun, runID string) (*store.Run, bool) {
	if r.Store == nil || run == nil {
		return nil, false
	}
	if runID != "" {
		if existing, err := r.Store.GetRun(ctx, runID); err == nil && faberv1alpha1.RunPhase(existing.Phase).IsTerminal() {
			return existing, true
		}
	}
	existing, err := r.Store.GetRunByNamespacedName(ctx, run.Namespace, run.Name)
	if err != nil {
		return nil, false
	}
	if !faberv1alpha1.RunPhase(existing.Phase).IsTerminal() {
		return nil, false
	}
	if !run.CreationTimestamp.IsZero() && existing.StartedAt.Before(run.CreationTimestamp.Add(-5*time.Second)) {
		return nil, false
	}
	return existing, true
}

func (r *RemediationRunReconciler) syncCRStatusFromStoreRun(
	ctx context.Context,
	run *faberv1alpha1.RemediationRun,
	storeRun *store.Run,
	cp *store.Checkpoint,
) error {
	if run == nil || storeRun == nil || run.Status.Phase.IsTerminal() {
		return nil
	}
	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhase(storeRun.Phase)
	if storeRun.ID != "" {
		run.Status.TranscriptRef = storeRun.ID
	}
	run.Status.Steps = int32(storeRun.Steps) // #nosec G115 -- step counts are bounded by governor maxSteps
	run.Status.Tier = int32(storeRun.Tier)   // #nosec G115 -- tier is 0 or 1
	if storeRun.Error != "" {
		run.Status.Error = truncateStatusText(storeRun.Error)
	}
	if storeRun.FinishedAt != nil {
		fm := metav1.NewTime(*storeRun.FinishedAt)
		run.Status.FinishedAt = &fm
	}
	if storeRun.PRURL != "" || storeRun.PRNumber > 0 {
		run.Status.PR = &faberv1alpha1.PullRequestStatus{
			URL:       storeRun.PRURL,
			Number:    int32(storeRun.PRNumber), // #nosec G115 -- PR numbers fit int32
			Branch:    storeRun.PRBranch,
			CommitSHA: storeRun.PRCommitSHA,
			Verified:  storeRun.PRVerified,
			State:     faberv1alpha1.PullRequestState(storeRun.PRState),
		}
	}
	if cp != nil {
		run.Status.Approval = buildApprovalStatus(cp)
	}
	condStatus := metav1.ConditionFalse
	condReason := string(run.Status.Phase)
	condMsg := run.Status.Error
	if run.Status.Phase == faberv1alpha1.RunPhaseSucceeded {
		condStatus = metav1.ConditionTrue
		condReason = "Succeeded"
		if condMsg == "" {
			condMsg = "remediation run completed"
		}
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             condStatus,
		ObservedGeneration: run.Generation,
		Reason:             condReason,
		Message:            condMsg,
	})
	return r.updateRunStatus(ctx, run)
}

func formatVerifierRejection(res *runner.VerifyResult) string {
	if res == nil {
		return "verifier rejected diff"
	}
	summary := strings.TrimSpace(res.Summary)
	if summary == "" {
		summary = "no summary provided"
	}
	if len(res.Issues) > 0 {
		return fmt.Sprintf("verifier rejected diff: %s (issues: %s)", summary, strings.Join(res.Issues, "; "))
	}
	return fmt.Sprintf("verifier rejected diff: %s", summary)
}

func extractOutputMetadata(raw []byte, run *faberv1alpha1.RemediationRun, stRun *store.Run) {
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return
	}
	if s, ok := parsed["suggestedRule"].(string); ok && strings.TrimSpace(s) != "" {
		trimmed := truncateStatusText(strings.TrimSpace(s))
		run.Status.SuggestedRule = trimmed
		stRun.SuggestedRule = trimmed
	}
	if s, ok := parsed["lesson"].(string); ok {
		stRun.Lesson = strings.TrimSpace(s)
	}
	if s, ok := parsed["rootCause"].(string); ok {
		stRun.RootCause = strings.TrimSpace(s)
	}
	if s, ok := parsed["targetPath"].(string); ok {
		stRun.TargetPath = strings.TrimSpace(s)
	}
}

func formatUSD(v float64) string {
	if v <= 0 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', 6, 64)
}

func truncateStatusText(s string) string {
	if len(s) <= maxStatusTextBytes {
		return s
	}
	return s[:maxStatusTextBytes]
}

func hydrateCorrelationStatus(run *faberv1alpha1.RemediationRun) {
	if run == nil || run.Status.Correlation != nil || run.Spec.Input == nil || len(run.Spec.Input.Raw) == 0 {
		return
	}
	var wrapper struct {
		Correlation *struct {
			GroupID           string   `json:"groupId"`
			GroupBy           string   `json:"groupBy"`
			AbsorbedCount     int32    `json:"absorbedCount"`
			AffectedWorkloads []string `json:"affectedWorkloads"`
			Summary           string   `json:"summary"`
			WindowStartedAt   string   `json:"windowStartedAt"`
			WindowClosedAt    string   `json:"windowClosedAt"`
		} `json:"correlation"`
	}
	if err := json.Unmarshal(run.Spec.Input.Raw, &wrapper); err != nil || wrapper.Correlation == nil {
		return
	}
	c := wrapper.Correlation
	if strings.TrimSpace(c.GroupID) == "" && c.AbsorbedCount == 0 && len(c.AffectedWorkloads) == 0 && strings.TrimSpace(c.Summary) == "" {
		return
	}
	status := &faberv1alpha1.CorrelationStatus{
		GroupID:       strings.TrimSpace(c.GroupID),
		GroupBy:       strings.TrimSpace(c.GroupBy),
		AbsorbedCount: max(int32(0), c.AbsorbedCount),
		Summary:       strings.TrimSpace(c.Summary),
	}
	if len(status.GroupID) > 128 {
		status.GroupID = status.GroupID[:128]
	}
	if len(status.Summary) > 1024 {
		status.Summary = status.Summary[:1024]
	}
	for _, wl := range c.AffectedWorkloads {
		if trimmed := strings.TrimSpace(wl); trimmed != "" {
			if len(trimmed) > 256 {
				trimmed = trimmed[:256]
			}
			status.AffectedWorkloads = append(status.AffectedWorkloads, trimmed)
		}
		if len(status.AffectedWorkloads) >= 50 {
			break
		}
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(c.WindowStartedAt)); err == nil {
		mt := metav1.NewTime(ts.UTC())
		status.WindowStartedAt = &mt
	}
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(c.WindowClosedAt)); err == nil {
		mt := metav1.NewTime(ts.UTC())
		status.WindowClosedAt = &mt
	}
	run.Status.Correlation = status
}

func (r *RemediationRunReconciler) recordSuggestedRuleSignal(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policyName, runID, suggestedRule string,
	logger *slog.Logger,
) {
	if !r.LearningEnabled || r.Store == nil || repo == nil || !repo.Spec.EffectiveLearning().Enabled {
		return
	}
	candidate := strings.TrimSpace(suggestedRule)
	if candidate == "" {
		return
	}
	r.recordLearningSignal(ctx, &store.LearningSignal{
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		PolicyName:    policyName,
		RunID:         runID,
		Source:        store.LearningSignalSourceSuggestedRule,
		Actor:         "faber",
		Summary:       fmt.Sprintf("Agent suggested rule during %s run", policyName),
		RuleCandidate: candidate,
		Fingerprint:   controllerLearningFingerprint(store.LearningSignalSourceSuggestedRule, repo.Namespace, repo.Name, runID, candidate),
	}, logger)
}

func (r *RemediationRunReconciler) recordHITLRejectionSignal(
	ctx context.Context,
	storeRun *store.Run,
	cp *store.Checkpoint,
	logger *slog.Logger,
) {
	if !r.LearningEnabled || r.Store == nil || cp == nil || cp.Decision != store.ApprovalDecisionRejected {
		return
	}
	comment := strings.TrimSpace(cp.Comment)
	if comment == "" {
		return
	}

	var repo *faberv1alpha1.GitOpsRepository
	repoNS := ""
	repoName := ""
	if storeRun != nil {
		repoNS = strings.TrimSpace(storeRun.Namespace)
		repoName = strings.TrimSpace(storeRun.RepoName)
	}
	if repoName == "" && repoNS != "" && strings.TrimSpace(cp.PolicyName) != "" && r.Client != nil {
		var pol faberv1alpha1.MaintenancePolicy
		if err := r.Get(ctx, types.NamespacedName{Namespace: repoNS, Name: cp.PolicyName}, &pol); err == nil {
			repoName = strings.TrimSpace(pol.Spec.RepositoryRef.Name)
		}
	}
	if repoNS == "" || repoName == "" {
		return
	}
	if r.Client != nil {
		var fetched faberv1alpha1.GitOpsRepository
		if err := r.Get(ctx, types.NamespacedName{Namespace: repoNS, Name: repoName}, &fetched); err == nil {
			repo = &fetched
		}
	}
	if repo != nil && !repo.Spec.EffectiveLearning().Enabled {
		return
	}

	r.recordLearningSignal(ctx, &store.LearningSignal{
		RepoNamespace: repoNS,
		RepoName:      repoName,
		PolicyName:    cp.PolicyName,
		RunID:         cp.RunID,
		Source:        store.LearningSignalSourceHITLRejection,
		Actor:         strings.TrimSpace(cp.DecidedBy),
		Summary:       fmt.Sprintf("HITL approval rejected for policy %s", cp.PolicyName),
		RuleCandidate: comment,
		Fingerprint:   controllerLearningFingerprint(store.LearningSignalSourceHITLRejection, repoNS, repoName, cp.RunID, comment),
	}, logger)
}

func (r *RemediationRunReconciler) recordLearningSignal(ctx context.Context, sig *store.LearningSignal, logger *slog.Logger) {
	if r.Store == nil || sig == nil {
		return
	}
	if sig.ID == "" {
		sig.ID = uuid.NewString()
	}
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if sig.CreatedAt.IsZero() {
		sig.CreatedAt = nowFn().UTC()
	}
	created, err := r.Store.RecordLearningSignal(ctx, sig)
	if err != nil {
		if logger != nil {
			logger.Warn("record learning signal failed",
				slog.String("source", sig.Source),
				slog.String("repo", sig.RepoNamespace+"/"+sig.RepoName),
				slog.String("run_id", sig.RunID),
				slog.Any("error", err),
			)
		}
		return
	}
	if created && r.Metrics != nil {
		r.Metrics.IncLearningSignal(sig.Source)
	}
}

func controllerLearningFingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:16])
}
