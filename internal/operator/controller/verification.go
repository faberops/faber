package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/operator/ownership"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/operator/trust"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultVerificationInterval is the default polling period for PostMergeVerifier.
	DefaultVerificationInterval = time.Minute
	// DefaultVerificationWindow is the default observation window before marking a
	// merged PR or completed mutating run as Verified.
	DefaultVerificationWindow = 15 * time.Minute

	// AnnotationPRReverted marks an AutomationRun whose merged PR was detected as reverted.
	AnnotationPRReverted = "faberops.dev/pr-reverted"
	// AnnotationVerificationStartedAt records the RFC3339 start timestamp of a post-merge verification window.
	AnnotationVerificationStartedAt = "faberops.dev/verification-started-at"
)

// HubbleClientFactory builds a read-only Cilium Hubble Relay client for a hubble Connector.
type HubbleClientFactory func(ctx context.Context, conn *faberv1beta1.Connector, token string) (connector.HubbleClient, error)

// RevertChecker inspects whether a merged PR or change for run has been reverted.
type RevertChecker func(ctx context.Context, run *faberv1beta1.AutomationRun, auto *faberv1beta1.Automation) (reverted bool, reason string, err error)

// PostMergeVerifierConfig configures the PostMergeVerifier background runner.
type PostMergeVerifierConfig struct {
	K8sClient           client.Client
	APIReader           client.Reader
	Clientset           kubernetes.Interface
	DynamicClient       dynamic.Interface
	RESTMapper          meta.RESTMapper
	HTTPClient          *http.Client
	Store               store.Store
	PreCheckEvaluator   *precheck.Evaluator
	HubbleClientFactory HubbleClientFactory
	RevertChecker       RevertChecker
	WatchNamespaces     []string
	Interval            time.Duration
	VerificationWindow  time.Duration
	MemoryEnabled       bool
	Metrics             *observability.Metrics
	Audit               *observability.AuditLogger
	Now                 func() time.Time
	Logger              *slog.Logger
}

// PostMergeVerifier watches merged pull requests and completed mutating
// AutomationRuns over a verification window, checks target workload rollout,
// playbook preChecks, and Cilium Hubble flow health, transitions
// AutomationRun.status.verification (Pending -> Verified | Reverted | Failed),
// and feeds verified, reverted, or failed outcomes into Automation.status.trust[]
// via internal/operator/trust (auto-demoting on Reverted or Failed).
type PostMergeVerifier struct {
	k8sClient           client.Client
	apiReader           client.Reader
	clientset           kubernetes.Interface
	dynamicClient       dynamic.Interface
	restMapper          meta.RESTMapper
	httpClient          *http.Client
	store               store.Store
	preCheckEvaluator   *precheck.Evaluator
	hubbleClientFactory HubbleClientFactory
	revertChecker       RevertChecker
	watchNamespaces     []string
	interval            time.Duration
	window              time.Duration
	memoryEnabled       bool
	metrics             *observability.Metrics
	audit               *observability.AuditLogger
	now                 func() time.Time
	logger              *slog.Logger
}

// NewPostMergeVerifier constructs a validated PostMergeVerifier.
func NewPostMergeVerifier(cfg PostMergeVerifierConfig) (*PostMergeVerifier, error) {
	if cfg.K8sClient == nil {
		return nil, errors.New("controller: k8s client is required for PostMergeVerifier")
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultVerificationInterval
	}
	window := cfg.VerificationWindow
	if window <= 0 {
		window = DefaultVerificationWindow
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	hubbleFactory := cfg.HubbleClientFactory
	if hubbleFactory == nil {
		hubbleFactory = defaultHubbleClientFactory
	}

	return &PostMergeVerifier{
		k8sClient:           cfg.K8sClient,
		apiReader:           cfg.APIReader,
		clientset:           cfg.Clientset,
		dynamicClient:       cfg.DynamicClient,
		restMapper:          cfg.RESTMapper,
		httpClient:          cfg.HTTPClient,
		store:               cfg.Store,
		preCheckEvaluator:   cfg.PreCheckEvaluator,
		hubbleClientFactory: hubbleFactory,
		revertChecker:       cfg.RevertChecker,
		watchNamespaces:     append([]string(nil), cfg.WatchNamespaces...),
		interval:            interval,
		window:              window,
		memoryEnabled:       cfg.MemoryEnabled,
		metrics:             cfg.Metrics,
		audit:               cfg.Audit,
		now:                 nowFn,
		logger:              logger,
	}, nil
}

// NeedLeaderElection returns true so only the active leader verifies runs and updates CR status.
func (*PostMergeVerifier) NeedLeaderElection() bool {
	return true
}

// Start runs the periodic post-merge verification loop until ctx is cancelled.
func (v *PostMergeVerifier) Start(ctx context.Context) error {
	ticker := time.NewTicker(v.interval)
	defer ticker.Stop()

	if err := v.VerifyOnce(ctx); err != nil && ctx.Err() == nil {
		v.logger.Warn("initial post-merge verification sweep failed", slog.Any("error", err))
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := v.VerifyOnce(ctx); err != nil && ctx.Err() == nil {
				v.logger.Warn("post-merge verification sweep failed", slog.Any("error", err))
			}
		}
	}
}

// VerifyOnce scans all eligible succeeded AutomationRuns across watched namespaces
// and evaluates post-merge verification state transitions.
func (v *PostMergeVerifier) VerifyOnce(ctx context.Context) error {
	namespaces := v.watchNamespaces
	if len(namespaces) == 0 {
		namespaces = []string{""}
	}

	var errs []error
	for _, ns := range namespaces {
		var list faberv1beta1.AutomationRunList
		var listOpts []client.ListOption
		if strings.TrimSpace(ns) != "" {
			listOpts = append(listOpts, client.InNamespace(strings.TrimSpace(ns)))
		}
		if err := v.k8sClient.List(ctx, &list, listOpts...); err != nil {
			errs = append(errs, fmt.Errorf("list AutomationRuns in %q: %w", ns, err))
			continue
		}
		for i := range list.Items {
			run := &list.Items[i]
			if _, err := v.VerifyRun(ctx, run); err != nil {
				errs = append(errs, fmt.Errorf("verify run %s/%s: %w", run.Namespace, run.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// VerifyRun evaluates post-merge verification for a single AutomationRun,
// updating AutomationRun.status.verification and feeding final outcomes into
// Automation.status.trust[] via internal/operator/trust.
func (v *PostMergeVerifier) VerifyRun(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
) (*faberv1beta1.VerificationStatus, error) {
	if run == nil {
		return nil, nil
	}
	if run.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		return run.Status.Verification, nil
	}
	if run.Status.Verification != nil &&
		run.Status.Verification.State != "" &&
		run.Status.Verification.State != faberv1beta1.VerificationStatePending {
		return run.Status.Verification, nil
	}

	// Sync PR state from store if PRFeedbackSyncer already observed a merge or close.
	v.syncPRStateFromStore(ctx, run)

	if run.Status.PR != nil {
		switch run.Status.PR.State {
		case faberv1beta1.PullRequestStateOpen:
			return run.Status.Verification, nil
		case faberv1beta1.PullRequestStateClosed:
			return v.finalizeVerification(ctx, run, nil, faberv1beta1.VerificationStateSkipped, "pull request closed without merge")
		case faberv1beta1.PullRequestStateMerged:
			// Eligible for post-merge verification.
		default:
			if !hasMutatingSucceededAction(run) {
				return run.Status.Verification, nil
			}
		}
	} else if !hasMutatingSucceededAction(run) {
		return run.Status.Verification, nil
	}

	var auto faberv1beta1.Automation
	if err := v.k8sClient.Get(ctx, types.NamespacedName{
		Namespace: run.Namespace,
		Name:      run.Spec.AutomationRef.Name,
	}, &auto); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("load Automation %s/%s: %w", run.Namespace, run.Spec.AutomationRef.Name, err)
	}

	now := v.now().UTC()
	windowStart := resolveVerificationWindowStart(run, now)
	effectiveWindow := v.resolveWindowForAutomation(&auto)

	// 1. Check for PR revert first (immediate Reverted + auto-demotion).
	if reverted, reason, err := v.checkRevert(ctx, run, &auto); err != nil {
		v.logger.Warn("post-merge revert check failed",
			slog.String("run", run.Name),
			slog.Any("error", err),
		)
	} else if reverted {
		msg := strings.TrimSpace(reason)
		if msg == "" {
			msg = "merged change was reverted during verification window"
		}
		return v.finalizeVerification(ctx, run, &auto, faberv1beta1.VerificationStateReverted, msg)
	}

	// 2. Check target Kubernetes workload rollout health.
	wl, hasWL := extractTargetWorkloadForVerification(run)
	if hasWL {
		if healthy, msg, err := v.checkWorkloadRolloutHealth(ctx, wl); err != nil {
			v.logger.Warn("post-merge workload health check error",
				slog.String("run", run.Name),
				slog.String("workload", wl.Name),
				slog.Any("error", err),
			)
		} else if !healthy {
			return v.finalizeVerification(ctx, run, &auto, faberv1beta1.VerificationStateFailed, msg)
		}
	}

	// 3. Re-evaluate Playbook PreChecks if configured and evaluator/dynamic client available.
	resolved, resolveErr := ResolveAutomation(ctx, v.k8sClient, &auto, ResolveOptions{Now: now})
	if resolveErr == nil && resolved != nil && resolved.Playbook != nil && len(resolved.Playbook.Spec.PreChecks) > 0 {
		if healthy, msg, err := v.checkPlaybookPreChecks(ctx, &auto, resolved.Playbook); err != nil {
			v.logger.Warn("post-merge preCheck re-evaluation error",
				slog.String("run", run.Name),
				slog.Any("error", err),
			)
		} else if !healthy {
			return v.finalizeVerification(ctx, run, &auto, faberv1beta1.VerificationStateFailed, msg)
		}
	}

	// 4. Check Cilium Hubble flow health when a hubble Connector exists in the namespace.
	if resolveErr == nil && resolved != nil {
		if hubbleConn := findHubbleConnector(resolved.Connectors, auto.Spec.ConnectorRefs); hubbleConn != nil {
			healthy, msg, err := v.checkHubbleFlowHealth(ctx, hubbleConn, wl, hasWL, windowStart)
			if err != nil {
				v.logger.Warn("post-merge Hubble flow check error",
					slog.String("run", run.Name),
					slog.String("connector", hubbleConn.Name),
					slog.Any("error", err),
				)
			} else if !healthy {
				return v.finalizeVerification(ctx, run, &auto, faberv1beta1.VerificationStateFailed, msg)
			}
		}
	}

	// 5. All checks passed. Stay Pending until verification window elapses, then Verified.
	elapsed := now.Sub(windowStart)
	if elapsed < effectiveWindow {
		remaining := (effectiveWindow - elapsed).Truncate(time.Second)
		msg := fmt.Sprintf("post-merge health checks passing (%s remaining in verification window)", remaining)
		return v.recordPendingVerification(ctx, run, now, msg)
	}

	summary := "post-merge workload rollout and network flow health checks verified"
	if hasWL {
		summary = fmt.Sprintf("post-merge health verified for %s/%s/%s over %s window",
			wl.Kind, wl.Namespace, wl.Name, effectiveWindow.Truncate(time.Second))
	}
	return v.finalizeVerification(ctx, run, &auto, faberv1beta1.VerificationStateVerified, summary)
}

func (v *PostMergeVerifier) syncPRStateFromStore(ctx context.Context, run *faberv1beta1.AutomationRun) {
	if v.store == nil || run == nil || run.Status.PR == nil || run.Status.PR.State != faberv1beta1.PullRequestStateOpen {
		return
	}
	rec, err := v.store.GetRunByNamespacedName(ctx, run.Namespace, run.Name)
	if err != nil || rec == nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(rec.PRState)) {
	case string(faberv1beta1.PullRequestStateMerged):
		run.Status.PR.State = faberv1beta1.PullRequestStateMerged
	case string(faberv1beta1.PullRequestStateClosed):
		run.Status.PR.State = faberv1beta1.PullRequestStateClosed
	}
}

func (v *PostMergeVerifier) checkRevert(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	auto *faberv1beta1.Automation,
) (bool, string, error) {
	if strings.EqualFold(strings.TrimSpace(run.Annotations[AnnotationPRReverted]), "true") {
		return true, fmt.Sprintf("PR #%d marked reverted via annotation", prNumberOrZero(run)), nil
	}
	if v.revertChecker != nil {
		return v.revertChecker(ctx, run, auto)
	}
	return false, "", nil
}

func (v *PostMergeVerifier) checkWorkloadRolloutHealth(
	ctx context.Context,
	wl ownership.WorkloadRef,
) (bool, string, error) {
	if v.clientset == nil || strings.TrimSpace(wl.Name) == "" {
		return true, "", nil
	}
	ns := strings.TrimSpace(wl.Namespace)
	switch wl.Kind {
	case "Deployment":
		dep, err := v.clientset.AppsV1().Deployments(ns).Get(ctx, wl.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			return false, "", err
		}
		return evaluateDeploymentHealth(dep)
	case "StatefulSet":
		sts, err := v.clientset.AppsV1().StatefulSets(ns).Get(ctx, wl.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			return false, "", err
		}
		return evaluateStatefulSetHealth(sts)
	case "DaemonSet":
		ds, err := v.clientset.AppsV1().DaemonSets(ns).Get(ctx, wl.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			return false, "", err
		}
		return evaluateDaemonSetHealth(ds)
	case "Pod":
		pod, err := v.clientset.CoreV1().Pods(ns).Get(ctx, wl.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			return false, "", err
		}
		return evaluatePodHealth(pod)
	default:
		return true, "", nil
	}
}

func evaluateDeploymentHealth(dep *appsv1.Deployment) (bool, string, error) {
	for _, cond := range dep.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && cond.Status == corev1.ConditionFalse && cond.Reason == "ProgressDeadlineExceeded" {
			return false, fmt.Sprintf("deployment %s/%s rollout exceeded progress deadline: %s", dep.Namespace, dep.Name, cond.Message), nil
		}
		if cond.Type == appsv1.DeploymentAvailable && cond.Status == corev1.ConditionFalse {
			return false, fmt.Sprintf("deployment %s/%s is unavailable: %s", dep.Namespace, dep.Name, cond.Message), nil
		}
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	if dep.Generation > 0 && dep.Status.ObservedGeneration < dep.Generation {
		return false, fmt.Sprintf("deployment %s/%s observedGeneration %d behind generation %d", dep.Namespace, dep.Name, dep.Status.ObservedGeneration, dep.Generation), nil
	}
	if dep.Status.UnavailableReplicas > 0 || dep.Status.AvailableReplicas < desired {
		return false, fmt.Sprintf("deployment %s/%s unhealthy: available=%d/%d unavailable=%d", dep.Namespace, dep.Name, dep.Status.AvailableReplicas, desired, dep.Status.UnavailableReplicas), nil
	}
	return true, "", nil
}

func evaluateStatefulSetHealth(sts *appsv1.StatefulSet) (bool, string, error) {
	desired := int32(1)
	if sts.Spec.Replicas != nil {
		desired = *sts.Spec.Replicas
	}
	if sts.Generation > 0 && sts.Status.ObservedGeneration < sts.Generation {
		return false, fmt.Sprintf("statefulset %s/%s observedGeneration %d behind generation %d", sts.Namespace, sts.Name, sts.Status.ObservedGeneration, sts.Generation), nil
	}
	if sts.Status.ReadyReplicas < desired {
		return false, fmt.Sprintf("statefulset %s/%s unhealthy: ready=%d/%d", sts.Namespace, sts.Name, sts.Status.ReadyReplicas, desired), nil
	}
	return true, "", nil
}

func evaluateDaemonSetHealth(ds *appsv1.DaemonSet) (bool, string, error) {
	if ds.Status.NumberUnavailable > 0 || ds.Status.NumberReady < ds.Status.DesiredNumberScheduled {
		return false, fmt.Sprintf("daemonset %s/%s unhealthy: ready=%d/%d unavailable=%d", ds.Namespace, ds.Name, ds.Status.NumberReady, ds.Status.DesiredNumberScheduled, ds.Status.NumberUnavailable), nil
	}
	return true, "", nil
}

func evaluatePodHealth(pod *corev1.Pod) (bool, string, error) {
	if pod.Status.Phase == corev1.PodFailed {
		return false, fmt.Sprintf("pod %s/%s is in Failed phase (%s)", pod.Namespace, pod.Name, pod.Status.Reason), nil
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil && (cs.State.Waiting.Reason == "CrashLoopBackOff" || cs.State.Waiting.Reason == "ImagePullBackOff" || cs.State.Waiting.Reason == "ErrImagePull") {
			return false, fmt.Sprintf("pod %s/%s container %s waiting: %s", pod.Namespace, pod.Name, cs.Name, cs.State.Waiting.Reason), nil
		}
		if cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.Reason == "OOMKilled" && !cs.Ready {
			return false, fmt.Sprintf("pod %s/%s container %s OOMKilled and not ready", pod.Namespace, pod.Name, cs.Name), nil
		}
		if !cs.Ready {
			return false, fmt.Sprintf("pod %s/%s container %s is not ready", pod.Namespace, pod.Name, cs.Name), nil
		}
	}
	if pod.Status.Phase != corev1.PodRunning && pod.Status.Phase != corev1.PodSucceeded {
		return false, fmt.Sprintf("pod %s/%s phase is %s", pod.Namespace, pod.Name, pod.Status.Phase), nil
	}
	return true, "", nil
}

func (v *PostMergeVerifier) checkPlaybookPreChecks(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
) (bool, string, error) {
	eval := v.preCheckEvaluator
	if eval == nil {
		if v.dynamicClient == nil {
			return true, "", nil
		}
		var err error
		eval, err = precheck.NewEvaluator(precheck.EvaluatorConfig{
			K8sClient:       v.k8sClient,
			APIReader:       v.apiReader,
			DynamicClient:   v.dynamicClient,
			RESTMapper:      v.restMapper,
			WatchNamespaces: v.watchNamespaces,
			HTTPClient:      v.httpClient,
			Logger:          v.logger,
		})
		if err != nil {
			return false, "", err
		}
	}
	res, err := eval.EvaluatePlaybook(ctx, auto.Namespace, pb, auto.Spec.ConnectorRefs)
	if err != nil {
		return false, "", err
	}
	if !res.Passed {
		return false, fmt.Sprintf("post-merge preCheck regression: %s", res.Summary), nil
	}
	return true, "", nil
}

func (v *PostMergeVerifier) checkHubbleFlowHealth(
	ctx context.Context,
	conn *faberv1beta1.Connector,
	wl ownership.WorkloadRef,
	hasWL bool,
	windowStart time.Time,
) (bool, string, error) {
	var token string
	if conn.Spec.SecretRef != nil {
		reader := v.apiReader
		if reader == nil {
			reader = v.k8sClient
		}
		var sec corev1.Secret
		if err := reader.Get(ctx, types.NamespacedName{Namespace: conn.Namespace, Name: conn.Spec.SecretRef.Name}, &sec); err == nil {
			token = strings.TrimSpace(string(sec.Data[conn.Spec.SecretRef.Key]))
		}
	}

	hc, err := v.hubbleClientFactory(ctx, conn, token)
	if err != nil {
		return false, "", err
	}
	defer func() {
		if closeErr := hc.Close(); closeErr != nil {
			v.logger.Debug("close hubble client failed", slog.Any("error", closeErr))
		}
	}()

	filter := connector.FlowFilter{
		Since: windowStart,
		Limit: 200,
	}
	if hasWL {
		if wl.Namespace != "" {
			filter.Namespaces = []string{wl.Namespace}
		}
		if wl.Name != "" {
			filter.Workloads = []string{wl.Name}
		}
	}

	report, err := hc.VerifyFlowHealth(ctx, filter)
	if err != nil {
		return false, "", err
	}
	if !report.Healthy {
		return false, report.Summary, nil
	}
	return true, "", nil
}

func (v *PostMergeVerifier) recordPendingVerification(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	now time.Time,
	message string,
) (*faberv1beta1.VerificationStatus, error) {
	ts := metav1.NewTime(now)
	status := &faberv1beta1.VerificationStatus{
		State:     faberv1beta1.VerificationStatePending,
		CheckedAt: &ts,
		Message:   truncateTo(message, 1024),
		CommitSHA: commitSHAFromRun(run),
	}
	if run.Annotations == nil || strings.TrimSpace(run.Annotations[AnnotationVerificationStartedAt]) == "" {
		base := run.DeepCopy()
		if run.Annotations == nil {
			run.Annotations = map[string]string{}
		}
		run.Annotations[AnnotationVerificationStartedAt] = resolveVerificationWindowStart(run, now).Format(time.RFC3339)
		if patchErr := v.k8sClient.Patch(ctx, run, client.MergeFrom(base)); patchErr != nil {
			v.logger.Warn("patch verification start annotation failed", slog.Any("error", patchErr))
		}
	}
	if err := v.persistRunVerification(ctx, run, status); err != nil {
		return nil, err
	}
	return status, nil
}

func (v *PostMergeVerifier) finalizeVerification(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	auto *faberv1beta1.Automation,
	state faberv1beta1.VerificationState,
	message string,
) (*faberv1beta1.VerificationStatus, error) {
	now := v.now().UTC()
	ts := metav1.NewTime(now)
	status := &faberv1beta1.VerificationStatus{
		State:     state,
		CheckedAt: &ts,
		Message:   truncateTo(message, 1024),
		CommitSHA: commitSHAFromRun(run),
	}
	if err := v.persistRunVerification(ctx, run, status); err != nil {
		return nil, err
	}

	if auto != nil {
		actionNames := actionNamesFromRun(run)
		switch state {
		case faberv1beta1.VerificationStateVerified:
			if err := v.recomputeAutomationTrustAfterVerification(ctx, auto.Namespace, auto.Name, now); err != nil {
				return status, err
			}
			v.recordVerifiedRunMemory(ctx, run, auto, status)
		case faberv1beta1.VerificationStateReverted:
			if err := applyAutomationTrustDemotion(
				ctx,
				v.k8sClient,
				v.now,
				auto.Namespace,
				auto.Name,
				actionNames,
				trust.DemotionTriggerRevert,
				message,
			); err != nil {
				return status, err
			}
			if v.metrics != nil {
				v.metrics.IncCircuitBreakerTrip(auto.Name, observability.CircuitBreakerScopePolicy, "post_merge_revert")
			}
		case faberv1beta1.VerificationStateFailed:
			if err := applyAutomationTrustDemotion(
				ctx,
				v.k8sClient,
				v.now,
				auto.Namespace,
				auto.Name,
				actionNames,
				trust.DemotionTriggerPostCheckFailure,
				message,
			); err != nil {
				return status, err
			}
			if v.metrics != nil {
				v.metrics.IncCircuitBreakerTrip(auto.Name, observability.CircuitBreakerScopePolicy, "post_merge_failed")
			}
		}
	}

	if v.audit != nil {
		v.audit.Record(observability.AuditEvent{
			EventType: "verification.completed",
			Namespace: run.Namespace,
			Policy:    run.Spec.AutomationRef.Name,
			RunID:     resolveRunID(run),
			Outcome:   string(state),
			Reason:    truncateTo(message, 512),
			CommitSHA: status.CommitSHA,
			Details: map[string]any{
				"runName": run.Name,
				"state":   string(state),
			},
		})
	}
	return status, nil
}

func (v *PostMergeVerifier) recordVerifiedRunMemory(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	auto *faberv1beta1.Automation,
	status *faberv1beta1.VerificationStatus,
) {
	if !v.memoryEnabled || v.store == nil || run == nil || auto == nil || !auto.Spec.Memory {
		return
	}
	runID := resolveRunID(run)
	humanApproved := run.Status.Approval != nil &&
		(run.Status.Approval.State == faberv1beta1.ApprovalStateApproved || len(run.Status.Approval.Approvals) > 0)
	if !humanApproved && runID != "" {
		if cp, err := v.store.GetCheckpoint(ctx, runID); err == nil && cp != nil && cp.Decision == store.ApprovalDecisionApproved {
			humanApproved = true
		}
	}

	var details []string
	if status != nil && strings.TrimSpace(status.Message) != "" {
		details = append(details, strings.TrimSpace(status.Message))
	}
	if runID != "" {
		if rec, err := v.store.GetRun(ctx, runID); err == nil && rec != nil {
			if strings.TrimSpace(rec.RootCause) != "" {
				details = append(details, "rootCause: "+strings.TrimSpace(rec.RootCause))
			}
			if strings.TrimSpace(rec.TargetPath) != "" {
				details = append(details, "targetPath: "+strings.TrimSpace(rec.TargetPath))
			}
		}
	}
	if run.Status.PR != nil && run.Status.PR.Number > 0 {
		details = append(details, fmt.Sprintf("PR #%d", run.Status.PR.Number))
	}
	summary := fmt.Sprintf("Verified %s run %s", auto.Name, run.Name)
	if run.Spec.DedupeKey != "" {
		summary = fmt.Sprintf("Verified %s for %s", auto.Name, run.Spec.DedupeKey)
	}
	content := strings.Join(details, " | ")
	if content == "" {
		content = summary
	}

	memSvc, err := memory.NewService(memory.ServiceConfig{
		Store:  v.store,
		Audit:  v.audit,
		Logger: v.logger,
		Now:    v.now,
	})
	if err != nil {
		return
	}
	if _, err := memSvc.RecordFromVerifiedRun(ctx, memory.VerifiedRunInput{
		TenantNamespace: auto.Namespace,
		AutomationName:  auto.Name,
		RunID:           runID,
		HumanApproved:   humanApproved,
		Summary:         summary,
		Content:         content,
	}); err != nil {
		v.logger.Warn("record verified run operational memory failed",
			slog.String("namespace", auto.Namespace),
			slog.String("automation", auto.Name),
			slog.String("run", run.Name),
			slog.Any("error", err),
		)
	}
}

func (v *PostMergeVerifier) persistRunVerification(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	status *faberv1beta1.VerificationStatus,
) error {
	for attempt := range 3 {
		var latest faberv1beta1.AutomationRun
		if err := v.k8sClient.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if run.Status.PR != nil && latest.Status.PR != nil && latest.Status.PR.State != run.Status.PR.State {
			latest.Status.PR.State = run.Status.PR.State
		}
		latest.Status.Verification = status.DeepCopy()
		if err := v.k8sClient.Status().Update(ctx, &latest); err != nil {
			if apierrors.IsConflict(err) && attempt < 2 {
				continue
			}
			return err
		}
		run.Status.Verification = status.DeepCopy()
		return nil
	}
	return nil
}

func (v *PostMergeVerifier) recomputeAutomationTrustAfterVerification(
	ctx context.Context,
	namespace, automationName string,
	now time.Time,
) error {
	for attempt := range 3 {
		var auto faberv1beta1.Automation
		if err := v.k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: automationName}, &auto); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		pb, err := loadAutomationPlaybook(ctx, v.k8sClient, &auto)
		if err != nil {
			return err
		}
		tp, err := selectMatchingTrustPolicy(ctx, v.k8sClient, &auto)
		if err != nil {
			return err
		}
		var runList faberv1beta1.AutomationRunList
		if err := v.k8sClient.List(ctx, &runList, client.InNamespace(namespace)); err != nil {
			return err
		}

		globalPaused := false
		if v.store != nil {
			if ps, psErr := v.store.GetSystemPauseState(ctx); psErr == nil && ps.Paused {
				globalPaused = true
			}
		}

		trustStatuses, trustDecision := evaluateAutomationTrustStatuses(&auto, pb, tp, runList.Items, globalPaused, now)
		auto.Status.Trust = trustStatuses
		auto.Status.TrustDecision = trustDecision

		if err := v.k8sClient.Status().Update(ctx, &auto); err != nil {
			if apierrors.IsConflict(err) && attempt < 2 {
				continue
			}
			return err
		}
		return nil
	}
	return nil
}

func (v *PostMergeVerifier) resolveWindowForAutomation(auto *faberv1beta1.Automation) time.Duration {
	if auto != nil && auto.Spec.Parameters != nil {
		if raw := strings.TrimSpace(auto.Spec.Parameters["verificationWindow"]); raw != "" {
			if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
				return d
			}
		}
	}
	return v.window
}

func defaultHubbleClientFactory(_ context.Context, conn *faberv1beta1.Connector, token string) (connector.HubbleClient, error) {
	if conn == nil {
		return nil, errors.New("controller: hubble connector is nil")
	}
	tlsName := ""
	if conn.Spec.Config != nil {
		tlsName = strings.TrimSpace(conn.Spec.Config["tlsServerName"])
	}
	return connector.NewHubbleGRPCClient(connector.HubbleClientConfig{
		Endpoint:      strings.TrimSpace(conn.Spec.URL),
		TLSServerName: tlsName,
		BearerToken:   token,
	})
}

func findHubbleConnector(
	connectors []faberv1beta1.Connector,
	pinned []faberv1beta1.LocalObjectRef,
) *faberv1beta1.Connector {
	for _, ref := range pinned {
		name := strings.TrimSpace(ref.Name)
		for i := range connectors {
			if connectors[i].Name == name && connectors[i].Spec.Type == faberv1beta1.ConnectorTypeHubble {
				cp := connectors[i]
				return &cp
			}
		}
	}
	var fallback *faberv1beta1.Connector
	for i := range connectors {
		if connectors[i].Spec.Type != faberv1beta1.ConnectorTypeHubble {
			continue
		}
		if connectors[i].Spec.Default {
			cp := connectors[i]
			return &cp
		}
		if fallback == nil {
			cp := connectors[i]
			fallback = &cp
		}
	}
	return fallback
}

func resolveVerificationWindowStart(run *faberv1beta1.AutomationRun, fallback time.Time) time.Time {
	if run == nil {
		return fallback
	}
	if raw := strings.TrimSpace(run.Annotations[AnnotationVerificationStartedAt]); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			return parsed.UTC()
		}
	}
	if run.Status.FinishedAt != nil && !run.Status.FinishedAt.IsZero() {
		return run.Status.FinishedAt.UTC()
	}
	if run.Status.Verification != nil && run.Status.Verification.CheckedAt != nil && !run.Status.Verification.CheckedAt.IsZero() {
		return run.Status.Verification.CheckedAt.UTC()
	}
	return fallback
}

func hasMutatingSucceededAction(run *faberv1beta1.AutomationRun) bool {
	if run == nil {
		return false
	}
	for _, ar := range run.Status.ActionResults {
		if ar.Status != "succeeded" {
			continue
		}
		switch ar.Kind {
		case faberv1beta1.ActionKindOpenPR,
			faberv1beta1.ActionKindPushToPR,
			faberv1beta1.ActionKindK8sAction:
			return true
		}
	}
	return false
}

func extractTargetWorkloadForVerification(run *faberv1beta1.AutomationRun) (ownership.WorkloadRef, bool) {
	if wl, ok := ownership.ExtractWorkloadFromRun(run); ok {
		return wl, true
	}
	if run == nil {
		return ownership.WorkloadRef{}, false
	}
	for _, ar := range run.Status.ActionResults {
		if ar.Kind != faberv1beta1.ActionKindK8sAction {
			continue
		}
		first := strings.TrimSpace(strings.Split(ar.Target, ",")[0])
		parts := strings.Split(first, "/")
		if len(parts) == 3 {
			return ownership.WorkloadRef{
				Kind:      strings.TrimSpace(parts[0]),
				Namespace: strings.TrimSpace(parts[1]),
				Name:      strings.TrimSpace(parts[2]),
			}, true
		}
	}
	return ownership.WorkloadRef{}, false
}

func commitSHAFromRun(run *faberv1beta1.AutomationRun) string {
	if run != nil && run.Status.PR != nil {
		return strings.TrimSpace(run.Status.PR.CommitSHA)
	}
	return ""
}

func prNumberOrZero(run *faberv1beta1.AutomationRun) int32 {
	if run != nil && run.Status.PR != nil {
		return run.Status.PR.Number
	}
	return 0
}

func actionNamesFromRun(run *faberv1beta1.AutomationRun) []string {
	if run == nil {
		return nil
	}
	var names []string
	for _, ar := range run.Status.ActionResults {
		if n := strings.TrimSpace(ar.ActionName); n != "" {
			names = append(names, n)
		}
	}
	return names
}
