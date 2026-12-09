package controller

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/ocitool"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/operator/trust"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/upgrades"
)

const (
	reasonSystemPaused    = "SystemPaused"
	reasonPreCheckHealthy = "PreCheckHealthy"
	maxPreCheckPromptSize = 8192
	maxActionResultsItems = 32
)

func (r *AutomationRunReconciler) checkSystemPaused(ctx context.Context) (bool, string, error) {
	if r.Store == nil {
		return false, "", nil
	}
	state, err := r.Store.GetSystemPauseState(ctx)
	if err != nil {
		return false, "", fmt.Errorf("controller: read system pause state: %w", err)
	}
	if !state.Paused {
		return false, "", nil
	}
	msg := "skipped because global kill switch is paused"
	if reason := strings.TrimSpace(state.Reason); reason != "" {
		msg = fmt.Sprintf("%s: %s", msg, reason)
	}
	return true, msg, nil
}

func (r *AutomationRunReconciler) resolvePreCheckEvaluator(logger *slog.Logger) (*precheck.Evaluator, error) {
	if r.PreCheckEvaluator != nil {
		return r.PreCheckEvaluator, nil
	}
	return precheck.NewEvaluator(precheck.EvaluatorConfig{
		K8sClient:       r.Client,
		APIReader:       r.APIReader,
		DynamicClient:   r.DynamicClient,
		RESTMapper:      r.RESTMapper,
		WatchNamespaces: r.WatchNamespaces,
		HTTPClient:      r.HTTPClient,
		Logger:          logger,
	})
}

// evaluateRunPreChecks runs deterministic $0.00 pre-checks before waking any LLM.
// Returns (shortCircuited, evidencePromptSuffix, err).
func (r *AutomationRunReconciler) evaluateRunPreChecks(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	pb *faberv1beta1.Playbook,
	repo *faberv1beta1.Repository,
	run *faberv1beta1.AutomationRun,
	storeRun *store.Run,
	runID string,
	startedAt time.Time,
	nextSeq func() int,
	logger *slog.Logger,
) (bool, string, error) {
	if auto == nil || pb == nil || len(pb.Spec.PreChecks) == 0 {
		return false, "", nil
	}

	eval, err := r.resolvePreCheckEvaluator(logger)
	if err != nil {
		return false, "", fmt.Errorf("init preCheck evaluator: %w", err)
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	pcStart := time.Now()
	pcRes, pcErr := eval.EvaluatePlaybook(ctx, auto.Namespace, pb, auto.Spec.ConnectorRefs)
	pcDur := time.Since(pcStart)

	checkName := ""
	for _, chk := range pcRes.Checks {
		checkName = chk.Name
		if !chk.Passed {
			break
		}
	}

	appendStepAndPublish(ctx, r.Store, logger, auto.Name, &store.RunStep{
		RunID: runID,
		Seq:   nextSeq(),
		Kind:  store.StepKindPreCheck,
		Name:  "precheck",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{
			"passed":     pcRes.Passed,
			"checkName":  checkName,
			"summary":    pcRes.Summary,
			"checks":     pcRes.Checks,
			"durationMs": pcDur.Milliseconds(),
			"error":      errStringOrEmpty(pcErr),
		}),
		DurationMs: pcDur.Milliseconds(),
	})

	if pcErr != nil {
		return false, "", fmt.Errorf("evaluate preChecks: %w", pcErr)
	}

	if !pcRes.Passed {
		return false, formatPreCheckEvidencePrompt(pcRes), nil
	}

	// Deterministic healthy short-circuit: $0.00 cost and 0 LLM tokens.
	skippedStatusPosted := r.postPreCheckSkippedCommitStatus(ctx, pb, repo, run, logger)
	finishedAt := nowFn().UTC()
	finishedMeta := metav1.NewTime(finishedAt)
	outputBytes, marshalErr := json.Marshal(map[string]any{
		"action":              "noop",
		"preCheckPassed":      true,
		"skippedStatusPosted": skippedStatusPosted,
		"summary":             pcRes.Summary,
	})
	if marshalErr != nil {
		outputBytes = []byte(`{"action":"noop","preCheckPassed":true}`)
	}

	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1beta1.RunPhaseSucceeded
	run.Status.Steps = 0
	run.Status.FinishedAt = &finishedMeta
	run.Status.Usage = &faberv1beta1.TokenUsage{
		CostUSD: formatUSD(0),
	}
	run.Status.Output = &apiextensionsv1.JSON{Raw: outputBytes}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             reasonPreCheckHealthy,
		Message:            truncateTo(pcRes.Summary, 1024),
	})

	if storeRun != nil {
		storeRun.Phase = string(faberv1beta1.RunPhaseSucceeded)
		storeRun.Tier = 0
		storeRun.Steps = 0
		storeRun.InputTokens = 0
		storeRun.CachedTokens = 0
		storeRun.OutputTokens = 0
		storeRun.ReasoningTokens = 0
		storeRun.CostUSD = 0
		storeRun.OutputJSON = string(outputBytes)
		storeRun.FinishedAt = &finishedAt
		r.persistStoreRun(ctx, storeRun)
	}

	if err := r.updateRunStatus(ctx, run); err != nil {
		return true, "", err
	}
	r.publishLifecycleEvent(ctx, runID, auto.Name, "run.updated", map[string]any{
		"phase":          string(faberv1beta1.RunPhaseSucceeded),
		"steps":          0,
		"costUsd":        0,
		"preCheckPassed": true,
	})
	if r.Metrics != nil {
		r.Metrics.RecordRunCompleted(auto.Name, string(faberv1beta1.RunPhaseSucceeded), 0, run.Spec.TriggerSource, finishedAt.Sub(startedAt), 0)
	}
	r.closeAutomationCircuitIfOpen(ctx, auto, runID)
	return true, "", nil
}

func formatPreCheckEvidencePrompt(res precheck.Result) string {
	payload := map[string]any{
		"summary":  res.Summary,
		"evidence": res.Evidence,
	}
	var failing []map[string]any
	for _, chk := range res.Checks {
		if !chk.Passed {
			failing = append(failing, map[string]any{
				"name":    chk.Name,
				"kind":    chk.Kind,
				"summary": chk.Summary,
				"error":   chk.Error,
			})
		}
	}
	if len(failing) > 0 {
		payload["failedChecks"] = failing
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	text := string(raw)
	if len(text) > maxPreCheckPromptSize {
		text = text[:maxPreCheckPromptSize] + "...[truncated]"
	}
	return "\n\nDeterministic pre-check anomaly evidence (cost $0.00):\n```json\n" + text + "\n```"
}

func (r *AutomationRunReconciler) buildOCIToolsFromConnectors(
	ctx context.Context,
	namespace string,
	connectors []faberv1beta1.Connector,
) ([]runner.Tool, error) {
	if len(connectors) == 0 {
		return nil, nil
	}
	var allowedRegistries []string
	creds := make(map[string]ocitool.RegistryCredentials)

	for _, c := range connectors {
		host := strings.TrimSpace(c.Spec.URL)
		if parsed, err := url.Parse(host); err == nil && strings.TrimSpace(parsed.Host) != "" {
			host = strings.TrimSpace(parsed.Host)
		}
		if host == "" {
			continue
		}
		allowedRegistries = append(allowedRegistries, host)
		if c.Spec.SecretRef != nil {
			raw, err := r.readSecretString(ctx, namespace, *c.Spec.SecretRef)
			if err != nil {
				return nil, fmt.Errorf("read OCI Connector %q auth secret: %w", c.Name, err)
			}
			for h, cred := range parseOCISecretCredentials(raw, []string{host}) {
				creds[h] = cred
			}
		}
	}
	if len(allowedRegistries) == 0 {
		return nil, nil
	}

	ociCfg := ocitool.Config{
		AllowedRegistries:              allowedRegistries,
		Credentials:                    creds,
		AllowPrivateNetworksForTesting: r.AllowPrivateToolsForTesting,
		UsePlainHTTPForTesting:         r.AllowPrivateToolsForTesting,
	}
	tk, err := ocitool.NewToolkit(ociCfg)
	if err != nil {
		return nil, fmt.Errorf("init OCI toolkit: %w", err)
	}
	return runner.ToolsFromOCI(tk), nil
}

func parseOCISecretCredentials(raw string, allowedRegistries []string) map[string]ocitool.RegistryCredentials {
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
			u, p := entry.Username, entry.Password
			if u == "" && p == "" && entry.Auth != "" {
				if decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.Auth)); err == nil {
					if parts := strings.SplitN(string(decoded), ":", 2); len(parts) == 2 {
						u, p = parts[0], parts[1]
					}
				}
			}
			normHost := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(host), "https://"), "http://")
			normHost = strings.SplitN(normHost, "/", 2)[0]
			if normHost != "" {
				out[normHost] = ocitool.RegistryCredentials{Username: u, Password: p}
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

func (r *AutomationRunReconciler) anyMatchedRouteUsesAITL(
	resolved *ResolvedAutomation,
	matchedRoutes []MatchedPlaybookRoute,
	now time.Time,
) bool {
	if resolved == nil || resolved.Automation == nil || resolved.Playbook == nil {
		return false
	}
	pbVerified := resolved.Playbook.Status.VerificationState.IsVerified()
	for _, m := range matchedRoutes {
		if m.Action.Kind == action.ActionKindNoop || m.Action.Kind == faberv1beta1.ActionKindNotify {
			continue
		}
		var targetKinds []string
		if m.Action.BlastRadius != nil {
			targetKinds = m.Action.BlastRadius.Kinds
		}
		dec := trust.Evaluate(trust.Input{
			Now:              now,
			Requested:        resolved.Automation.Spec.Trust,
			PlaybookCeiling:  m.Action.Ceiling,
			PlaybookVerified: pbVerified,
			ActionKind:       m.Action.Kind,
			K8sOperations:    m.Action.K8sOperations,
			TargetKinds:      targetKinds,
			TrustPolicy:      resolved.TrustPolicy,
			EarnedLevel:      resolveActionEarnedTrust(resolved.Automation, m.Action.Name),
		})
		if dec.Effective == faberv1beta1.TrustLevelAITL {
			return true
		}
	}
	return false
}

func (r *AutomationRunReconciler) automationTargetsAITLOpenPR(
	resolved *ResolvedAutomation,
	now time.Time,
) bool {
	if resolved == nil || resolved.Automation == nil || resolved.Playbook == nil {
		return false
	}
	pbVerified := resolved.Playbook.Status.VerificationState.IsVerified()
	for _, act := range resolved.Playbook.Spec.Actions {
		if act.Kind != faberv1beta1.ActionKindOpenPR || !act.AutoMerge {
			continue
		}
		var targetKinds []string
		if act.BlastRadius != nil {
			targetKinds = act.BlastRadius.Kinds
		}
		dec := trust.Evaluate(trust.Input{
			Now:              now,
			Requested:        resolved.Automation.Spec.Trust,
			PlaybookCeiling:  act.Ceiling,
			PlaybookVerified: pbVerified,
			ActionKind:       act.Kind,
			TargetKinds:      targetKinds,
			TrustPolicy:      resolved.TrustPolicy,
			EarnedLevel:      resolveActionEarnedTrust(resolved.Automation, act.Name),
		})
		if dec.Effective == faberv1beta1.TrustLevelAITL {
			return true
		}
	}
	return false
}

func (r *AutomationRunReconciler) findAITLOpenPRRoute(
	resolved *ResolvedAutomation,
	matchedRoutes []MatchedPlaybookRoute,
	now time.Time,
) (MatchedPlaybookRoute, bool) {
	if resolved == nil || resolved.Automation == nil || resolved.Playbook == nil {
		return MatchedPlaybookRoute{}, false
	}
	pbVerified := resolved.Playbook.Status.VerificationState.IsVerified()
	for _, m := range matchedRoutes {
		if m.Action.Kind != faberv1beta1.ActionKindOpenPR || !m.Action.AutoMerge {
			continue
		}
		var targetKinds []string
		if m.Action.BlastRadius != nil {
			targetKinds = m.Action.BlastRadius.Kinds
		}
		dec := trust.Evaluate(trust.Input{
			Now:              now,
			Requested:        resolved.Automation.Spec.Trust,
			PlaybookCeiling:  m.Action.Ceiling,
			PlaybookVerified: pbVerified,
			ActionKind:       m.Action.Kind,
			TargetKinds:      targetKinds,
			TrustPolicy:      resolved.TrustPolicy,
			EarnedLevel:      resolveActionEarnedTrust(resolved.Automation, m.Action.Name),
		})
		if dec.Effective == faberv1beta1.TrustLevelAITL {
			return m, true
		}
	}
	return MatchedPlaybookRoute{}, false
}

// findHITLAutoMergeOpenPRRoute returns the first matched open_pr route whose
// action declares AutoMerge and evaluates to effective trust HITL. Under HITL
// with AutoMerge, Faber opens the PR right away with full diff and risk proof
// attached, pauses in WaitingApproval linked to that open PR, and merges the PR
// once an authorized human approves it on the forge or in Proba.
func (r *AutomationRunReconciler) findHITLAutoMergeOpenPRRoute(
	resolved *ResolvedAutomation,
	matchedRoutes []MatchedPlaybookRoute,
	now time.Time,
) (MatchedPlaybookRoute, bool) {
	if resolved == nil || resolved.Automation == nil || resolved.Playbook == nil {
		return MatchedPlaybookRoute{}, false
	}
	pbVerified := resolved.Playbook.Status.VerificationState.IsVerified()
	for _, m := range matchedRoutes {
		if m.Action.Kind != faberv1beta1.ActionKindOpenPR || !m.Action.AutoMerge {
			continue
		}
		var targetKinds []string
		if m.Action.BlastRadius != nil {
			targetKinds = m.Action.BlastRadius.Kinds
		}
		dec := trust.Evaluate(trust.Input{
			Now:              now,
			Requested:        resolved.Automation.Spec.Trust,
			PlaybookCeiling:  m.Action.Ceiling,
			PlaybookVerified: pbVerified,
			ActionKind:       m.Action.Kind,
			TargetKinds:      targetKinds,
			TrustPolicy:      resolved.TrustPolicy,
			EarnedLevel:      resolveActionEarnedTrust(resolved.Automation, m.Action.Name),
		})
		if dec.Effective == faberv1beta1.TrustLevelHITL {
			return m, true
		}
	}
	return MatchedPlaybookRoute{}, false
}

type routeDispatchOptions struct {
	Resolved             *ResolvedAutomation
	Run                  *faberv1beta1.AutomationRun
	RunID                string
	Output               []byte
	Tier1                *Tier1ExecutionResult
	EvidenceInput        *effective.EvidenceInput
	MatchedRoutes        []MatchedPlaybookRoute
	RouteExec            *RouteExecutor
	HumanApproved        bool
	HumanRejected        bool
	VerifierRan          bool
	VerifierApproved     bool
	VerifierReason       string
	VerifierModel        string
	DeferAITLOpenPRMerge bool
	DeferHITLOpenPRMerge bool
	NextSeq              func() int
	Logger               *slog.Logger
}

// evaluateRoutesApprovalNeed checks whether any matched Playbook route evaluates
// to TrustOutcomeWaitApproval under the canonical v1beta1 trust formula.
func (r *AutomationRunReconciler) evaluateRoutesApprovalNeed(
	ctx context.Context,
	opts routeDispatchOptions,
) (bool, error) {
	if opts.Run != nil && opts.Run.Spec.DryRun {
		return false, nil
	}
	if opts.Resolved == nil || opts.Resolved.Automation == nil {
		return false, nil
	}
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	for _, m := range opts.MatchedRoutes {
		if m.Action.Kind == action.ActionKindNoop ||
			m.Action.Kind == faberv1beta1.ActionKindNotify ||
			m.Action.Kind == faberv1beta1.ActionKindReviewPR {
			continue
		}
		// Under HITL with AutoMerge, open_pr opens the reviewable PR first and
		// pauses for human approval before merging rather than blocking PR creation.
		if opts.DeferHITLOpenPRMerge && m.Action.Kind == faberv1beta1.ActionKindOpenPR && m.Action.AutoMerge {
			continue
		}
		dispReq, err := r.buildActionDispatchRequest(ctx, m, opts, false)
		if err != nil {
			return false, fmt.Errorf("route %q build request: %w", m.Route.Name, err)
		}

		k8sPolicy := action.K8sActionPolicyFromPlaybookAction(&m.Action)
		blastPassed := true
		blastReason := ""
		if m.Action.Kind == faberv1beta1.ActionKindK8sAction && dispReq.K8sAction != nil {
			if valErr := action.ValidateK8sActionRequest(k8sPolicy, *dispReq.K8sAction); valErr != nil {
				blastPassed = false
				blastReason = valErr.Error()
			}
		}

		var targetKinds []string
		if m.Action.BlastRadius != nil {
			targetKinds = append(targetKinds, m.Action.BlastRadius.Kinds...)
		}
		k8sOps := append([]faberv1beta1.K8sActionOperation(nil), m.Action.K8sOperations...)
		if dispReq.K8sAction != nil {
			if dispReq.K8sAction.Operation != "" {
				k8sOps = append(k8sOps, dispReq.K8sAction.Operation)
			}
			for _, t := range dispReq.K8sAction.Targets {
				if strings.TrimSpace(t.Kind) != "" {
					targetKinds = append(targetKinds, strings.TrimSpace(t.Kind))
				}
			}
		}

		decision := action.EvaluateTrustDecision(action.TrustInput{
			Now:               now,
			Requested:         dispReq.RequestedTrust,
			PlaybookCeiling:   m.Action.Ceiling,
			PlaybookVerified:  dispReq.PlaybookVerified,
			TrustPolicy:       dispReq.TrustPolicy,
			EarnedLevel:       dispReq.EarnedTrust,
			GlobalKillSwitch:  dispReq.GlobalKillSwitch,
			DryRun:            dispReq.DryRun,
			ActionKind:        m.Action.Kind,
			K8sOperations:     k8sOps,
			TargetKinds:       targetKinds,
			Workload:          dispReq.Workload,
			WorkloadNamespace: dispReq.WorkloadNamespace,
			ProposedSummary:   dispReq.Summary,
			HumanApproved:     opts.HumanApproved,
			HumanRejected:     opts.HumanRejected,
			VerifierRan:       opts.VerifierRan,
			VerifierApproved:  opts.VerifierApproved,
			VerifierReason:    opts.VerifierReason,
			BlastRadiusPassed: blastPassed,
			BlastRadiusReason: blastReason,
		})
		if decision.Outcome == action.TrustOutcomeWaitApproval {
			stCopy := decision.Status
			opts.Run.Status.TrustDecision = &stCopy
			ts := metav1.NewTime(now)
			appendActionResultStatus(opts.Run, faberv1beta1.ActionResultStatus{
				ActionName: m.Action.Name,
				Kind:       m.Action.Kind,
				Status:     "pending_approval",
				Target:     strings.TrimSpace(m.Route.Target),
				Message:    truncateTo(decision.Reason, 1024),
				ExecutedAt: &ts,
			})
			return true, nil
		}
	}
	return false, nil
}

// executeMatchedRoutes dispatches every matched Playbook route through
// internal/operator/action.Router, sealing dryRun=All into AutomationRun.status.evidence,
// enforcing effective.ValidateEvidenceForMutation fail-closed before every mutating
// write, recording trustDecision, actionResults, and verification status, and
// triggering automatic earned trust demotion on postCheck failure.
func (r *AutomationRunReconciler) executeMatchedRoutes(
	ctx context.Context,
	opts routeDispatchOptions,
) error {
	if opts.Resolved == nil || opts.Resolved.Automation == nil || len(opts.MatchedRoutes) == 0 {
		return nil
	}
	auto := opts.Resolved.Automation
	repo := opts.Resolved.PrimaryRepo
	logger := opts.Logger
	if logger == nil {
		logger = r.logger()
	}

	if opts.HumanApproved && opts.Run != nil {
		opts.Run.Status.ActionResults = nil
	}

	var (
		forgeClientLoaded bool
		forgeClient       forge.Client
	)
	loadForgeClient := func() (forge.Client, error) {
		if forgeClientLoaded {
			return forgeClient, nil
		}
		if repo == nil {
			return nil, errors.New("spec.repositoryRefs is required for forge action")
		}
		f, err := r.buildForge(ctx, repo)
		if err != nil {
			return nil, err
		}
		fc, ok := forge.AsClient(f)
		if !ok {
			return nil, fmt.Errorf("forge provider %q does not implement action client operations", f.Provider())
		}
		forgeClient = fc
		forgeClientLoaded = true
		return forgeClient, nil
	}

	var firstErr error
	for _, m := range opts.MatchedRoutes {
		dispReq, err := r.buildActionDispatchRequest(ctx, m, opts, true)
		if err != nil {
			return fmt.Errorf("route %q build request: %w", m.Route.Name, err)
		}
		if opts.DeferAITLOpenPRMerge && m.Action.Kind == faberv1beta1.ActionKindOpenPR && !opts.HumanApproved {
			if dispReq.Action != nil {
				actNoMerge := *dispReq.Action
				actNoMerge.AutoMerge = false
				dispReq.Action = &actNoMerge
			}
			// Under Phase 3, AITL always opens the real PR first (still gated by sandbox
			// validation, diff policy, and sealed SHA-256 verdict digest), then runs the
			// independent cross-vendor AITL PR gatekeeper after PR creation and CI checks.
			dispReq.VerifierRan = true
			dispReq.VerifierApproved = true
			if strings.TrimSpace(dispReq.VerifierReason) == "" {
				dispReq.VerifierReason = "deferred to post-PR cross-vendor AITL gatekeeper"
			}
		} else if opts.DeferHITLOpenPRMerge && m.Action.Kind == faberv1beta1.ActionKindOpenPR && m.Action.AutoMerge && !opts.HumanApproved {
			if dispReq.Action != nil {
				actNoMerge := *dispReq.Action
				actNoMerge.AutoMerge = false
				dispReq.Action = &actNoMerge
			}
			// Under PR-review HITL, opening the PR is non-destructive (branch-only)
			// and still gated by sandbox validation, diff policy, and sealed digest.
			// Merge remains gated on authorized human approval in WaitingApproval.
			dispReq.HumanApproved = true
		}

		var fc forge.Client
		if needsForgeClientForAction(m.Action.Kind) {
			if repo != nil && (r.ForgeFactory != nil || forge.HasCredentials(repo)) {
				loaded, ferr := loadForgeClient()
				if ferr != nil {
					return fmt.Errorf("route %q init forge client: %w", m.Route.Name, ferr)
				}
				fc = loaded
			} else if m.Action.Kind == faberv1beta1.ActionKindOpenPR && opts.RouteExec != nil && opts.RouteExec.PRSink != nil {
				fc = &prSinkForgeAdapter{
					sink:  opts.RouteExec.PRSink,
					repo:  repo,
					auto:  auto,
					run:   opts.Run,
					raw:   opts.Output,
					tier1: opts.Tier1,
				}
			}
		}

		k8sExec, err := r.resolveK8sActionExecutor()
		if err != nil {
			return fmt.Errorf("route %q init k8sAction executor: %w", m.Route.Name, err)
		}
		webhookExec := r.resolveWebhookExecutor()
		postCheckRunner, err := r.resolvePostCheckRunner()
		if err != nil {
			return fmt.Errorf("route %q init postCheck runner: %w", m.Route.Name, err)
		}

		demotedApplied := false
		actionName := m.Action.Name
		onDemote := func(demoteCtx context.Context, outcome *action.PostCheckOutcome) error {
			demotedApplied = true
			return r.handlePostCheckDemotion(demoteCtx, auto, opts.Run, opts.RunID, actionName, outcome, logger)
		}

		var notifyFn func(ctx context.Context, req action.NotifyActionRequest) error
		if opts.RouteExec != nil {
			notifyFn = func(nctx context.Context, nreq action.NotifyActionRequest) error {
				return opts.RouteExec.dispatchNotify(nctx, NotifyRequest{
					RuleName:     m.Route.Name,
					Target:       nreq.Target,
					Policy:       auto.Name,
					Namespace:    auto.Namespace,
					RunName:      opts.Run.Name,
					RunID:        opts.RunID,
					Output:       json.RawMessage(opts.Output),
					Connectors:   opts.Resolved.Connectors,
					TriggerDepth: parseRunTriggerDepth(opts.Run),
				}, logger)
			}
		}

		router := action.NewRouter(action.RouterConfig{
			Forge:           fc,
			K8sExecutor:     k8sExec,
			WebhookExecutor: webhookExec,
			PostCheck:       postCheckRunner,
			ReviewAnswers:   r.reviewAnswerStore(),
			Notifier:        notifyFn,
			OnDemote:        onDemote,
			Now:             r.Now,
		})

		stepStart := time.Now()
		dispRes, dispErr := router.Dispatch(ctx, dispReq)
		stepDur := time.Since(stepStart)

		if dispRes != nil {
			if dispRes.Evidence != nil && opts.Run != nil {
				opts.Run.Status.Evidence = dispRes.Evidence.DeepCopy()
			}
			if dispRes.TrustDecision.Status.Effective != "" || dispRes.TrustDecision.Status.Reason != "" {
				stCopy := dispRes.TrustDecision.Status
				opts.Run.Status.TrustDecision = &stCopy
			}
			appendActionResultStatus(opts.Run, dispRes.Status)
			if dispRes.PRResult != nil && dispRes.PRResult.Status != nil {
				opts.Run.Status.PR = dispRes.PRResult.Status
			}
			if dispRes.PushResult != nil {
				opts.Run.Status.PR = &faberv1beta1.PullRequestStatus{
					URL:       dispRes.PushResult.URL,
					Number:    dispRes.PushResult.Number,
					Branch:    dispRes.PushResult.Branch,
					CommitSHA: dispRes.PushResult.CommitSHA,
					Verified:  dispRes.PushResult.Verified,
					State:     faberv1beta1.PullRequestStateOpen,
				}
			}
			if dispRes.Verification != nil && opts.Run != nil {
				opts.Run.Status.Verification = dispRes.Verification.DeepCopy()
			}

			var impersonatedActor string
			if dispRes.K8sResult != nil && strings.TrimSpace(dispRes.K8sResult.ImpersonatedActor) != "" {
				impersonatedActor = strings.TrimSpace(dispRes.K8sResult.ImpersonatedActor)
				if opts.Run != nil && opts.Run.Status.Evidence != nil {
					bundleRaw := marshalJSONOrEmpty(map[string]any{
						"automation":        auto.Name,
						"namespace":         auto.Namespace,
						"runId":             opts.RunID,
						"actionName":        dispRes.Status.ActionName,
						"operation":         dispRes.K8sResult.Operation,
						"targets":           dispRes.K8sResult.Targets,
						"impersonatedActor": impersonatedActor,
						"verdictDigest":     opts.Run.Status.Evidence.VerdictDigest,
					})
					sum := sha256.Sum256([]byte(bundleRaw))
					opts.Run.Status.Evidence.BundleDigest = "sha256:" + hex.EncodeToString(sum[:])
				}
				if r.Audit != nil {
					verdict := ""
					if opts.Run != nil && opts.Run.Status.Evidence != nil {
						verdict = opts.Run.Status.Evidence.VerdictDigest
					}
					r.Audit.Record(observability.AuditEvent{
						EventType: "k8s_action.executed",
						Namespace: auto.Namespace,
						Policy:    auto.Name,
						RunID:     opts.RunID,
						Actor:     impersonatedActor,
						Outcome:   dispRes.Status.Status,
						Reason:    dispRes.Status.Message,
						Details: map[string]any{
							"actionName":        dispRes.Status.ActionName,
							"operation":         dispRes.K8sResult.Operation,
							"targets":           dispRes.K8sResult.Targets,
							"impersonatedActor": impersonatedActor,
							"verdictDigest":     verdict,
						},
					})
				}
			}

			seq := 0
			if opts.NextSeq != nil {
				seq = opts.NextSeq()
			}
			stepPayload := map[string]any{
				"routeName":      m.Route.Name,
				"actionName":     dispRes.Status.ActionName,
				"kind":           dispRes.Status.Kind,
				"status":         dispRes.Status.Status,
				"observe":        dispRes.Status.Status == "observe",
				"target":         dispRes.Status.Target,
				"message":        dispRes.Status.Message,
				"effectiveTrust": dispRes.TrustDecision.Formula.Effective,
			}
			if opts.Tier1 != nil && strings.TrimSpace(opts.Tier1.RenderedDiffSummary) != "" {
				stepPayload["renderedDiffSummary"] = opts.Tier1.RenderedDiffSummary
			}
			if impersonatedActor != "" {
				stepPayload["impersonatedActor"] = impersonatedActor
			}
			if dispRes.ReviewResult != nil {
				stepPayload["reviewEvent"] = string(dispRes.ReviewResult.EffectiveEvent)
				stepPayload["riskScore"] = dispRes.ReviewResult.RiskScore
				stepPayload["commitStatusContext"] = dispRes.ReviewResult.CommitStatusContext
				stepPayload["commitStatusState"] = string(dispRes.ReviewResult.CommitStatusState)
				if dispRes.ReviewResult.DowngradedFrom != "" {
					stepPayload["downgradedFrom"] = string(dispRes.ReviewResult.DowngradedFrom)
					stepPayload["downgradeReason"] = dispRes.ReviewResult.DowngradeReason
				}
			}
			appendStepAndPublish(ctx, r.Store, logger, auto.Name, &store.RunStep{
				RunID:       opts.RunID,
				Seq:         seq,
				Kind:        store.StepKindAction,
				Name:        m.Route.Name,
				PayloadJSON: marshalJSONOrEmpty(stepPayload),
				DurationMs:  stepDur.Milliseconds(),
			})

			if dispRes.PostCheck != nil && !dispRes.PostCheck.Passed {
				if dispRes.PostCheck.DemotedToHITL && !demotedApplied {
					if demoteErr := r.handlePostCheckDemotion(ctx, auto, opts.Run, opts.RunID, actionName, dispRes.PostCheck, logger); demoteErr != nil && logger != nil {
						logger.Warn("postCheck demotion update failed", slog.Any("error", demoteErr))
					}
				}
				if dispErr == nil {
					dispErr = fmt.Errorf("postCheck failed: %s", dispRes.PostCheck.Message)
				}
			}

			if dispErr == nil && dispRes.Status.Status == "blocked" {
				dispErr = fmt.Errorf("action blocked by trust or evidence gate: %s", dispRes.Status.Message)
			}
		}

		if dispErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("route %q (%s): %w", m.Route.Name, m.Action.Kind, dispErr)
		}
	}

	return firstErr
}

func needsForgeClientForAction(kind faberv1beta1.ActionKind) bool {
	switch kind {
	case faberv1beta1.ActionKindOpenPR,
		faberv1beta1.ActionKindCommentOnPR,
		faberv1beta1.ActionKindPushToPR,
		faberv1beta1.ActionKindReviewPR,
		faberv1beta1.ActionKindCreateIssue:
		return true
	default:
		return false
	}
}

func (r *AutomationRunReconciler) resolveK8sActionExecutor() (*action.K8sActionExecutor, error) {
	if r.K8sActionExecutor != nil {
		return r.K8sActionExecutor, nil
	}
	if r.Clientset == nil && r.RESTConfig == nil {
		return nil, nil
	}
	return action.NewK8sActionExecutor(action.K8sActionExecutorConfig{
		Clientset:     r.Clientset,
		RESTConfig:    r.RESTConfig,
		Impersonation: r.K8sImpersonation,
		Now:           r.Now,
	})
}

func (r *AutomationRunReconciler) resolveWebhookExecutor() *action.WebhookExecutor {
	if r.WebhookExecutor != nil {
		return r.WebhookExecutor
	}
	return action.NewWebhookExecutor(action.WebhookExecutorConfig{
		AllowPrivateNetworksForTesting: r.AllowPrivateToolsForTesting,
		Now:                            r.Now,
	})
}

func (r *AutomationRunReconciler) resolvePostCheckRunner() (*action.PostCheckRunner, error) {
	if r.PostCheckRunner != nil {
		return r.PostCheckRunner, nil
	}
	return action.NewPostCheckRunner(action.PostCheckRunnerConfig{
		DynamicClient:                  r.DynamicClient,
		RESTMapper:                     r.RESTMapper,
		Clientset:                      r.Clientset,
		HTTPClient:                     r.HTTPClient,
		AllowPrivateNetworksForTesting: r.AllowPrivateToolsForTesting,
		Now:                            r.Now,
	})
}

func (r *AutomationRunReconciler) buildActionDispatchRequest(
	ctx context.Context,
	m MatchedPlaybookRoute,
	opts routeDispatchOptions,
	loadSecrets bool,
) (action.DispatchRequest, error) {
	auto := opts.Resolved.Automation
	pb := opts.Resolved.Playbook
	repo := opts.Resolved.PrimaryRepo

	outputMap := parseJSONMap(opts.Output)
	var inputMap map[string]any
	if opts.Run != nil && opts.Run.Spec.Input != nil {
		inputMap = parseJSONMap(opts.Run.Spec.Input.Raw)
	}

	title, summary, rootCause, lesson, suggestedRule := parsePROutputFields(opts.Output)
	actCopy := m.Action

	globalKillSwitch := false
	if paused, _, pauseErr := r.checkSystemPaused(ctx); pauseErr == nil && paused {
		globalKillSwitch = true
	}

	req := action.DispatchRequest{
		ActionName:       actCopy.Name,
		Action:           &actCopy,
		ActionKind:       actCopy.Kind,
		Target:           strings.TrimSpace(m.Route.Target),
		Summary:          summary,
		RequestedTrust:   auto.Spec.Trust,
		PlaybookVerified: pb != nil && pb.Status.VerificationState.IsVerified(),
		TrustPolicy:      opts.Resolved.TrustPolicy,
		EarnedTrust:      resolveActionEarnedTrust(auto, actCopy.Name),
		GlobalKillSwitch: globalKillSwitch,
		DryRun:           opts.Run != nil && opts.Run.Spec.DryRun,
		HumanApproved:    opts.HumanApproved,
		HumanRejected:    opts.HumanRejected,
		VerifierRan:      opts.VerifierRan,
		VerifierApproved: opts.VerifierApproved,
		VerifierReason:   opts.VerifierReason,
		EvidenceInput:    opts.EvidenceInput,
	}
	if opts.Run != nil && opts.Run.Status.Evidence != nil {
		req.Evidence = opts.Run.Status.Evidence.DeepCopy()
	}

	switch actCopy.Kind {
	case faberv1beta1.ActionKindNotify:
		req.Notify = &action.NotifyActionRequest{
			ActionName: actCopy.Name,
			Target:     strings.TrimSpace(m.Route.Target),
			Summary:    summary,
			Details:    outputMap,
		}

	case faberv1beta1.ActionKindOpenPR:
		branchDedupeKey := opts.Run.Spec.DedupeKey
		var isUpgrade bool
		if opts.Run != nil && opts.Run.Spec.Input != nil {
			if upgradeIn, ok := upgrades.ParseRunInput(opts.Run.Spec.Input.Raw); ok {
				isUpgrade = true
				branchDedupeKey = upgrades.BranchDedupeKey(upgradeIn, branchDedupeKey)
			}
		}
		syncReq := &forge.SyncPRRequest{
			PolicyName:    auto.Name,
			DedupeKey:     branchDedupeKey,
			RunID:         opts.RunID,
			DryRun:        opts.Run.Spec.DryRun,
			Draft:         actCopy.Draft,
			Labels:        append([]string(nil), actCopy.Labels...),
			Title:         title,
			Summary:       summary,
			RootCause:     rootCause,
			Lesson:        lesson,
			SuggestedRule: suggestedRule,
			Attribution:   ResolveAttribution(r.Attribution, repo),
		}
		if repo != nil {
			ef := repo.Spec.EffectiveForge()
			syncReq.Owner = ef.Owner
			syncReq.Repo = ef.Repo
			syncReq.DefaultBranch = ef.DefaultBranch
			syncReq.BranchPrefix = ef.BranchPrefix
		}
		if opts.Tier1 != nil {
			syncReq.VerifierSummary = opts.Tier1.VerifierSummary
			syncReq.VerifierModel = opts.Tier1.VerifierModel
			syncReq.Diff = opts.Tier1.Diff
			syncReq.Validation = opts.Tier1.Validation
			syncReq.RenderedDiffSummary = opts.Tier1.RenderedDiffSummary
			syncReq.FanOutImpactMatrix = opts.Tier1.FanOutImpactMatrix
		}
		if opts.Run != nil && opts.Run.Status.Evidence != nil {
			syncReq.VerdictDigest = strings.TrimSpace(opts.Run.Status.Evidence.VerdictDigest)
		}
		if isUpgrade {
			syncReq.VerifiedRunName = firstNonEmptyString(opts.Run.Name, opts.RunID)
			syncReq.Labels = appendUniqueString(syncReq.Labels, upgrades.VerifiedUpgradeLabel)
		}
		if syncReq.RenderedDiffSummary == "" {
			syncReq.RenderedDiffSummary = stringFromMap(outputMap, "renderedDiffSummary")
		}
		if syncReq.FanOutImpactMatrix == "" {
			syncReq.FanOutImpactMatrix = stringFromMap(outputMap, "fanOutImpactMatrix")
		}
		req.OpenPR = syncReq

	case faberv1beta1.ActionKindCommentOnPR:
		prNum := extractPRNumber(outputMap, inputMap, opts.Run)
		body := firstNonEmptyString(
			stringFromMap(outputMap, "comment"),
			stringFromMap(outputMap, "commentBody"),
			stringFromMap(outputMap, "body"),
			summary,
		)
		req.CommentOnPR = &forge.CommentOnPRRequest{
			PRNumber:    prNum,
			Body:        body,
			Attribution: ResolveAttribution(r.Attribution, repo),
		}

	case faberv1beta1.ActionKindPushToPR:
		if len(actCopy.AllowedAuthors) == 0 && auto != nil && auto.Spec.Parameters != nil {
			if rawAuthors := strings.TrimSpace(auto.Spec.Parameters["allowedAuthors"]); rawAuthors != "" {
				var parsed []string
				for _, part := range strings.Split(rawAuthors, ",") {
					if login := strings.TrimSpace(part); login != "" {
						parsed = append(parsed, login)
					}
				}
				if len(parsed) > 0 {
					actCopy.AllowedAuthors = parsed
				}
			}
		}
		prNum := extractPRNumber(outputMap, inputMap, opts.Run)
		p := &forge.PushToPRRequest{
			PRNumber:    prNum,
			Headline:    firstNonEmptyString(title, stringFromMap(outputMap, "commitMessage"), summary),
			Body:        summary,
			Attribution: ResolveAttribution(r.Attribution, repo),
		}
		if opts.Tier1 != nil {
			p.Diff = opts.Tier1.Diff
		}
		req.PushToPR = p

	case faberv1beta1.ActionKindReviewPR:
		req.ReviewPR = buildReviewPRActionRequest(actCopy, outputMap, inputMap, opts, summary, ResolveAttribution(r.Attribution, repo))

	case faberv1beta1.ActionKindCreateIssue:
		issueTitle := firstNonEmptyString(
			stringFromMap(outputMap, "issueTitle"),
			title,
			summary,
			fmt.Sprintf("Faber report for %s", auto.Name),
		)
		issueBody := firstNonEmptyString(
			stringFromMap(outputMap, "issueBody"),
			stringFromMap(outputMap, "body"),
			summary,
		)
		req.CreateIssue = &forge.CreateIssueRequest{
			Title:         issueTitle,
			Body:          issueBody,
			Labels:        append([]string(nil), actCopy.Labels...),
			DedupeByTitle: actCopy.DedupeByTitle,
			Attribution:   ResolveAttribution(r.Attribution, repo),
		}

	case faberv1beta1.ActionKindWebhook:
		whCfg, whConn := resolveWebhookActionConfig(opts.Resolved.Connectors, m.Route.Target)
		req.WebhookConfig = whCfg
		var secret string
		if loadSecrets && whConn != nil && whConn.Spec.SecretRef != nil {
			val, err := r.readSecretString(ctx, auto.Namespace, *whConn.Spec.SecretRef)
			if err != nil {
				return action.DispatchRequest{}, fmt.Errorf("read webhook Connector %q secret: %w", whConn.Name, err)
			}
			secret = val
		}
		req.Webhook = &action.WebhookActionRequest{
			EventID:       opts.RunID,
			Source:        "faber/automation/" + auto.Name,
			Subject:       opts.Run.Name,
			Payload:       outputMap,
			SigningSecret: secret,
		}

	case faberv1beta1.ActionKindK8sAction:
		k8sReq, err := extractK8sActionRequest(outputMap, auto.Namespace)
		if err != nil {
			return action.DispatchRequest{}, err
		}
		k8sReq.AutomationName = auto.Name
		k8sReq.AutomationNamespace = auto.Namespace
		if auto.Spec.Parameters != nil {
			if rawImp, ok := auto.Spec.Parameters["impersonateActor"]; ok {
				if parsed, pErr := strconv.ParseBool(strings.TrimSpace(rawImp)); pErr == nil {
					k8sReq.Impersonate = &parsed
				}
			}
		}
		req.K8sAction = k8sReq
		req.K8sPolicy = action.K8sActionPolicyFromPlaybookAction(&actCopy)
		if len(k8sReq.Targets) > 0 {
			req.Workload = k8sReq.Targets[0].Name
			req.WorkloadNamespace = k8sReq.Targets[0].Namespace
		}
	}

	if postCfg, httpSec, promSec := resolvePostCheckConfig(pb, &actCopy, opts.Resolved.Connectors); postCfg != nil {
		req.PostCheck = postCfg
		if loadSecrets {
			if httpSec != nil {
				tok, err := r.readSecretString(ctx, auto.Namespace, *httpSec)
				if err != nil {
					return action.DispatchRequest{}, fmt.Errorf("read postCheck http auth secret: %w", err)
				}
				req.PostCheckHTTPAuthToken = tok
			}
			if promSec != nil {
				tok, err := r.readSecretString(ctx, auto.Namespace, *promSec)
				if err != nil {
					return action.DispatchRequest{}, fmt.Errorf("read postCheck prometheus auth secret: %w", err)
				}
				req.PostCheckPrometheusAuthToken = tok
			}
		}
	}

	return req, nil
}

func (r *AutomationRunReconciler) handlePostCheckDemotion(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	run *faberv1beta1.AutomationRun,
	runID string,
	actionName string,
	outcome *action.PostCheckOutcome,
	logger *slog.Logger,
) error {
	if auto == nil {
		return nil
	}
	msg := "post-action verification failed and demoted earned trust"
	if outcome != nil && strings.TrimSpace(outcome.Message) != "" {
		msg = outcome.Message
	}

	var actionNames []string
	if strings.TrimSpace(actionName) != "" {
		actionNames = []string{strings.TrimSpace(actionName)}
	}
	err := applyAutomationTrustDemotion(
		ctx,
		r.Client,
		r.Now,
		auto.Namespace,
		auto.Name,
		actionNames,
		trust.DemotionTriggerPostCheckFailure,
		msg,
	)

	r.setAutomationCircuitCondition(ctx, auto, true, "PostCheckFailed", truncateTo(msg, 1024))
	if r.Metrics != nil {
		r.Metrics.IncCircuitBreakerTrip(
			auto.Name,
			observability.CircuitBreakerScopePolicy,
			"post_check_failed",
		)
	}
	if r.Audit != nil {
		ns := auto.Namespace
		if run != nil && run.Namespace != "" {
			ns = run.Namespace
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventCircuitBreakerTripped,
			Namespace: ns,
			Policy:    auto.Name,
			RunID:     runID,
			Outcome:   "demoted",
			Reason:    "post_check_failed",
			Details: map[string]any{
				"action":  actionName,
				"message": msg,
			},
		})
	}
	if logger != nil {
		logger.Warn("postCheck regression demoted earned trust and tripped automation circuit breaker",
			slog.String("automation", auto.Name),
			slog.String("action", actionName),
			slog.String("run_id", runID),
			slog.String("message", msg),
		)
	}
	return err
}

func appendActionResultStatus(run *faberv1beta1.AutomationRun, res faberv1beta1.ActionResultStatus) {
	if run == nil {
		return
	}
	if len(run.Status.ActionResults) >= maxActionResultsItems {
		return
	}
	res.Target = truncateTo(res.Target, 512)
	res.Message = truncateTo(res.Message, 1024)
	run.Status.ActionResults = append(run.Status.ActionResults, res)
}

func parseJSONMap(raw []byte) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func stringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func extractIntFromMap(m map[string]any, keys ...string) int {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		switch tv := raw.(type) {
		case float64:
			if int(tv) > 0 {
				return int(tv)
			}
		case int:
			if tv > 0 {
				return tv
			}
		case int64:
			if int(tv) > 0 {
				return int(tv)
			}
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(tv)); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 0
}

func extractPRNumber(outputMap, inputMap map[string]any, run *faberv1beta1.AutomationRun) int {
	if n := extractIntFromMap(outputMap, "prNumber", "pr_number", "pullRequestNumber"); n > 0 {
		return n
	}
	if n := extractIntFromMap(inputMap, "prNumber", "pr_number", "pullRequestNumber"); n > 0 {
		return n
	}
	if prMap, ok := inputMap["pr"].(map[string]any); ok && prMap != nil {
		if n := extractIntFromMap(prMap, "number", "prNumber"); n > 0 {
			return n
		}
	}
	if run != nil && run.Annotations != nil {
		if raw := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationPRNumber]); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 0
}

func extractPRHeadSHA(outputMap, inputMap map[string]any, run *faberv1beta1.AutomationRun) string {
	if sha := firstNonEmptyString(
		stringFromMap(outputMap, "commitSHA"),
		stringFromMap(outputMap, "commitSha"),
		stringFromMap(outputMap, "headSHA"),
		stringFromMap(outputMap, "headSha"),
	); sha != "" {
		return sha
	}
	if sha := firstNonEmptyString(
		stringFromMap(inputMap, "headSHA"),
		stringFromMap(inputMap, "headSha"),
		stringFromMap(inputMap, "commitSHA"),
		stringFromMap(inputMap, "commitSha"),
	); sha != "" {
		return sha
	}
	if prMap, ok := inputMap["pr"].(map[string]any); ok && prMap != nil {
		if sha := firstNonEmptyString(
			stringFromMap(prMap, "headSHA"),
			stringFromMap(prMap, "headSha"),
			stringFromMap(prMap, "head_sha"),
		); sha != "" {
			return sha
		}
	}
	if run != nil && run.Annotations != nil {
		if sha := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationPRHeadSHA]); sha != "" {
			return sha
		}
	}
	return ""
}

func buildReviewPRActionRequest(
	act faberv1beta1.PlaybookAction,
	outputMap, inputMap map[string]any,
	opts routeDispatchOptions,
	summary string,
	attribution *forge.Attribution,
) *action.ReviewPRActionRequest {
	prNum := extractPRNumber(outputMap, inputMap, opts.Run)
	commitSHA := extractPRHeadSHA(outputMap, inputMap, opts.Run)

	verdictRaw := firstNonEmptyString(
		stringFromMap(outputMap, "verdict"),
		stringFromMap(outputMap, "reviewEvent"),
		stringFromMap(outputMap, "review_event"),
		stringFromMap(outputMap, "event"),
	)
	riskScore, riskSet := extractRiskScore(outputMap)

	reviewSummary := firstNonEmptyString(
		stringFromMap(outputMap, "reviewBody"),
		stringFromMap(outputMap, "body"),
		summary,
		stringFromMap(outputMap, "summary"),
	)
	comments := extractReviewComments(outputMap)

	changedPaths := extractStringSliceFromMaps(outputMap, "changedPaths", "changed_paths", "paths")
	changedPaths = append(changedPaths, extractStringSliceFromMaps(inputMap, "changedPaths", "changed_paths", "paths")...)
	if prMap, ok := inputMap["pr"].(map[string]any); ok && prMap != nil {
		changedPaths = append(changedPaths, extractStringSliceFromMaps(prMap, "paths", "files")...)
	}

	changedKinds := extractStringSliceFromMaps(outputMap, "changedKinds", "changed_kinds", "kinds")
	if prMap, ok := inputMap["pr"].(map[string]any); ok && prMap != nil {
		changedKinds = append(changedKinds, extractStringSliceFromMaps(prMap, "kinds")...)
	}

	destructive := extractBoolFromMap(outputMap, "destructive", "destructiveDiff", "destructive_diff")
	destructiveReason := firstNonEmptyString(
		stringFromMap(outputMap, "destructiveReason"),
		stringFromMap(outputMap, "destructive_reason"),
	)

	unifiedDiff := firstNonEmptyString(
		stringFromMap(outputMap, "unifiedDiff"),
		stringFromMap(inputMap, "unifiedDiff"),
		stringFromMap(inputMap, "diff"),
	)
	if opts.Tier1 != nil && opts.Tier1.Diff != nil {
		if unifiedDiff == "" {
			unifiedDiff = opts.Tier1.Diff.UnifiedDiff
		}
		for _, a := range opts.Tier1.Diff.Additions {
			changedPaths = append(changedPaths, a.Path)
		}
		for _, d := range opts.Tier1.Diff.Deletions {
			changedPaths = append(changedPaths, d.Path)
		}
	}

	verifierModel := strings.TrimSpace(opts.VerifierModel)
	if verifierModel == "" && opts.Tier1 != nil {
		verifierModel = strings.TrimSpace(opts.Tier1.VerifierModel)
	}
	verifierSummary := strings.TrimSpace(opts.VerifierReason)
	if verifierSummary == "" && opts.Tier1 != nil {
		verifierSummary = strings.TrimSpace(opts.Tier1.VerifierSummary)
	}

	var statusCtx string
	if act.ReviewPR != nil {
		statusCtx = act.ReviewPR.EffectiveCommitStatusContext()
	}

	var repoKey string
	if opts.Resolved != nil {
		repoKey = reviewPRRepoKey(opts.Resolved.PrimaryRepo)
	}

	return &action.ReviewPRActionRequest{
		RepoKey:             repoKey,
		PRNumber:            prNum,
		CommitSHA:           commitSHA,
		Summary:             reviewSummary,
		RequestedEvent:      forge.ReviewEvent(verdictRaw),
		RiskScore:           riskScore,
		RiskScoreSet:        riskSet,
		Comments:            comments,
		CommitStatusContext: statusCtx,
		Attribution:         attribution,
		FromCommentCommand:  hasPRCommandAnnotation(opts.Run),
		ChangedPaths:        changedPaths,
		ChangedKinds:        changedKinds,
		UnifiedDiff:         unifiedDiff,
		DestructiveDiff:     destructive,
		DestructiveReason:   destructiveReason,
		VerifierModel:       verifierModel,
		VerifierSummary:     verifierSummary,
		VerifierRan:         opts.VerifierRan,
		VerifierApproved:    opts.VerifierApproved,
	}
}

func extractRiskScore(m map[string]any) (int32, bool) {
	if m == nil {
		return 0, false
	}
	for _, key := range []string{"riskScore", "risk_score", "risk"} {
		raw, ok := m[key]
		if !ok || raw == nil {
			continue
		}
		switch tv := raw.(type) {
		case float64:
			return int32(tv), true
		case int:
			return int32(tv), true // #nosec G115 -- clamped to 0..5 by evaluateReviewPolicy
		case int32:
			return tv, true
		case int64:
			return int32(tv), true // #nosec G115 -- clamped to 0..5 by evaluateReviewPolicy
		case string:
			if parsed, err := strconv.ParseInt(strings.TrimSpace(tv), 10, 32); err == nil {
				return int32(parsed), true
			}
		}
	}
	return 0, false
}

func extractReviewComments(m map[string]any) []forge.PRReviewComment {
	if m == nil {
		return nil
	}
	var rawList []any
	for _, key := range []string{"comments", "inlineComments", "inline_comments"} {
		if list, ok := m[key].([]any); ok && len(list) > 0 {
			rawList = list
			break
		}
	}
	if len(rawList) == 0 {
		return nil
	}
	out := make([]forge.PRReviewComment, 0, len(rawList))
	for _, item := range rawList {
		cm, ok := item.(map[string]any)
		if !ok || cm == nil {
			continue
		}
		p := firstNonEmptyString(stringFromMap(cm, "path"), stringFromMap(cm, "file"))
		line := extractIntFromMap(cm, "line", "endLine", "end_line")
		body := firstNonEmptyString(stringFromMap(cm, "body"), stringFromMap(cm, "message"), stringFromMap(cm, "comment"))
		suggestion := stringFromMap(cm, "suggestion")
		side := stringFromMap(cm, "side")
		if p == "" || line < 1 || (body == "" && suggestion == "") {
			continue
		}
		out = append(out, forge.PRReviewComment{
			Path:       p,
			Line:       line,
			Side:       side,
			Body:       body,
			Suggestion: suggestion,
		})
	}
	return out
}

func extractStringSliceFromMaps(m map[string]any, keys ...string) []string {
	if m == nil {
		return nil
	}
	var out []string
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || raw == nil {
			continue
		}
		switch tv := raw.(type) {
		case []string:
			for _, s := range tv {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		case []any:
			for _, item := range tv {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, strings.TrimSpace(s))
				}
			}
		}
	}
	return out
}

func extractBoolFromMap(m map[string]any, keys ...string) bool {
	if m == nil {
		return false
	}
	for _, k := range keys {
		if v, ok := m[k].(bool); ok && v {
			return true
		}
	}
	return false
}

func (r *AutomationRunReconciler) postPreCheckSkippedCommitStatus(
	ctx context.Context,
	pb *faberv1beta1.Playbook,
	repo *faberv1beta1.Repository,
	run *faberv1beta1.AutomationRun,
	logger *slog.Logger,
) bool {
	if pb == nil || repo == nil || run == nil {
		return false
	}
	postSkipped, statusCtx := resolvePreCheckSkippedStatusConfig(pb)
	if !postSkipped {
		return false
	}
	var inputMap map[string]any
	if run.Spec.Input != nil {
		inputMap = parseJSONMap(run.Spec.Input.Raw)
	}
	headSHA := extractPRHeadSHA(nil, inputMap, run)
	prNum := extractPRNumber(nil, inputMap, run)
	if headSHA == "" && prNum <= 0 {
		return false
	}
	drv, err := r.buildForge(ctx, repo)
	if err != nil {
		if logger != nil {
			logger.Warn("unable to post preCheck skipped commit status: forge init failed", slog.Any("error", err))
		}
		return false
	}
	fc, ok := forge.AsClient(drv)
	if !ok {
		return false
	}
	if headSHA == "" && prNum > 0 {
		if info, infoErr := fc.GetPullRequestInfo(ctx, prNum); infoErr == nil && info != nil {
			headSHA = strings.TrimSpace(info.HeadSHA)
		}
	}
	if headSHA == "" {
		return false
	}
	if _, err := fc.SetCommitStatus(ctx, forge.CommitStatusRequest{
		SHA:         headSHA,
		Context:     statusCtx,
		State:       forge.CommitStatusStateSuccess,
		Description: "skipped",
	}); err != nil {
		if logger != nil {
			logger.Warn("failed to post preCheck skipped commit status",
				slog.String("context", statusCtx),
				slog.Any("error", err),
			)
		}
		return false
	}
	return true
}

func resolvePreCheckSkippedStatusConfig(pb *faberv1beta1.Playbook) (enabled bool, statusCtx string) {
	if pb == nil {
		return false, faberv1beta1.DefaultCommitStatusContext
	}
	statusCtx = faberv1beta1.DefaultCommitStatusContext
	for i := range pb.Spec.Actions {
		act := &pb.Spec.Actions[i]
		if act.Kind == faberv1beta1.ActionKindReviewPR {
			if act.ReviewPR != nil {
				statusCtx = act.ReviewPR.EffectiveCommitStatusContext()
				if act.ReviewPR.EffectivePostSkippedStatus() {
					return true, statusCtx
				}
			} else {
				return true, statusCtx
			}
		}
	}
	for i := range pb.Spec.Triggers {
		trig := &pb.Spec.Triggers[i]
		if trig.Webhook != nil && trig.Webhook.PullRequest != nil && trig.Webhook.PullRequest.PostSkippedStatus {
			return true, trig.Webhook.PullRequest.EffectiveCommitStatusContext()
		}
	}
	return false, statusCtx
}

func hasReviewPRPlaybookAction(pb *faberv1beta1.Playbook) bool {
	return findReviewPRPlaybookAction(pb) != nil
}

const annotationReviewAnswerDelivery = "faberops.dev/review-answer-delivery"

type reviewAnswerDeliveryState struct {
	Kind          string `json:"kind"`
	ActionName    string `json:"actionName,omitempty"`
	Reason        string `json:"reason,omitempty"`
	StatusPosted  bool   `json:"statusPosted,omitempty"`
	CommentPosted bool   `json:"commentPosted,omitempty"`
}

func findReviewPRPlaybookAction(pb *faberv1beta1.Playbook) *faberv1beta1.PlaybookAction {
	if pb == nil {
		return nil
	}
	for i := range pb.Spec.Actions {
		if pb.Spec.Actions[i].Kind == faberv1beta1.ActionKindReviewPR {
			return &pb.Spec.Actions[i]
		}
	}
	return nil
}

func resolveReviewPRPlaybookAction(
	pb *faberv1beta1.Playbook,
	auto *faberv1beta1.Automation,
	run *faberv1beta1.AutomationRun,
	outputMap, inputMap map[string]any,
	matchedRoutes []MatchedPlaybookRoute,
	preferredName string,
) *faberv1beta1.PlaybookAction {
	if pb == nil {
		return nil
	}
	var reviewActions []*faberv1beta1.PlaybookAction
	byName := make(map[string]*faberv1beta1.PlaybookAction)
	byContext := make(map[string]*faberv1beta1.PlaybookAction)
	for i := range pb.Spec.Actions {
		act := &pb.Spec.Actions[i]
		if act.Kind != faberv1beta1.ActionKindReviewPR {
			continue
		}
		reviewActions = append(reviewActions, act)
		name := strings.TrimSpace(act.Name)
		if name != "" {
			byName[name] = act
		}
		ctxName := act.ReviewPR.EffectiveCommitStatusContext()
		if _, exists := byContext[ctxName]; !exists {
			byContext[ctxName] = act
		}
	}
	if len(reviewActions) == 0 {
		return nil
	}

	if pref := strings.TrimSpace(preferredName); pref != "" {
		if act, ok := byName[pref]; ok {
			return act
		}
	}

	for i := range matchedRoutes {
		if matchedRoutes[i].Action.Kind == faberv1beta1.ActionKindReviewPR {
			if act, ok := byName[strings.TrimSpace(matchedRoutes[i].Action.Name)]; ok {
				return act
			}
			actCopy := matchedRoutes[i].Action
			return &actCopy
		}
	}

	if run != nil {
		for i := len(run.Status.ActionResults) - 1; i >= 0; i-- {
			ar := run.Status.ActionResults[i]
			if ar.Kind == faberv1beta1.ActionKindReviewPR {
				if act, ok := byName[strings.TrimSpace(ar.ActionName)]; ok {
					return act
				}
			}
		}
	}

	for i := range matchedRoutes {
		if strings.EqualFold(string(matchedRoutes[i].Action.Kind), string(action.ActionKindNoop)) {
			if act, ok := byName[strings.TrimSpace(matchedRoutes[i].Route.Target)]; ok {
				return act
			}
		}
	}

	candidateNames := []string{
		stringFromMap(outputMap, "reviewAction"),
		stringFromMap(outputMap, "actionName"),
		stringFromMap(inputMap, "reviewAction"),
		stringFromMap(inputMap, "actionName"),
		stringFromMap(inputMap, "action"),
	}
	if auto != nil && auto.Spec.Parameters != nil {
		candidateNames = append(candidateNames,
			strings.TrimSpace(auto.Spec.Parameters["reviewAction"]),
			strings.TrimSpace(auto.Spec.Parameters["actionName"]),
		)
	}
	for _, cand := range candidateNames {
		if cand == "" {
			continue
		}
		if act, ok := byName[cand]; ok {
			return act
		}
	}

	candidateContexts := []string{
		stringFromMap(outputMap, "commitStatusContext"),
		stringFromMap(outputMap, "statusContext"),
		stringFromMap(inputMap, "commitStatusContext"),
		stringFromMap(inputMap, "statusContext"),
	}
	if auto != nil && auto.Spec.Parameters != nil {
		candidateContexts = append(candidateContexts,
			strings.TrimSpace(auto.Spec.Parameters["commitStatusContext"]),
			strings.TrimSpace(auto.Spec.Parameters["statusContext"]),
		)
	}
	for _, ctxCand := range candidateContexts {
		if ctxCand == "" {
			continue
		}
		if act, ok := byContext[ctxCand]; ok {
			return act
		}
	}

	if len(reviewActions) == 1 {
		return reviewActions[0]
	}

	var routedAction *faberv1beta1.PlaybookAction
	routedCount := 0
	seenRouted := make(map[string]struct{})
	for _, route := range pb.Spec.Routes {
		actName := strings.TrimSpace(route.Action)
		if act, ok := byName[actName]; ok {
			if _, seen := seenRouted[actName]; !seen {
				seenRouted[actName] = struct{}{}
				routedAction = act
				routedCount++
			}
		}
	}
	if routedCount == 1 {
		return routedAction
	}

	return reviewActions[0]
}

func reviewPRRepoKey(repo *faberv1beta1.Repository) string {
	if repo == nil {
		return ""
	}
	ef := repo.Spec.EffectiveForge()
	host := ""
	for _, rawURL := range []string{ef.BaseURL, ef.WebURL} {
		if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u.Host != "" {
			host = strings.ToLower(strings.TrimSpace(u.Host))
			break
		}
	}
	if host == "" {
		switch ef.Provider {
		case faberv1beta1.ForgeProviderGitHub:
			host = "github.com"
		case faberv1beta1.ForgeProviderGitLab:
			host = "gitlab.com"
		default:
			host = strings.ToLower(strings.TrimSpace(string(ef.Provider)))
		}
	}
	owner := strings.ToLower(strings.Trim(strings.TrimSpace(ef.Owner), "/"))
	name := strings.ToLower(strings.Trim(strings.TrimSpace(ef.Repo), "/"))
	if owner != "" && name != "" {
		if host != "" {
			return host + "/" + owner + "/" + name
		}
		return owner + "/" + name
	}
	return strings.ToLower(strings.TrimSpace(repo.Namespace + "/" + repo.Name))
}

func hasMatchedReviewPRRoute(routes []MatchedPlaybookRoute) bool {
	for i := range routes {
		if routes[i].Action.Kind == faberv1beta1.ActionKindReviewPR {
			return true
		}
	}
	return false
}

func hasNonNoopMatchedRoute(routes []MatchedPlaybookRoute) bool {
	for i := range routes {
		if !strings.EqualFold(string(routes[i].Action.Kind), string(action.ActionKindNoop)) {
			return true
		}
	}
	return false
}

func hasMatchedNoopRoute(routes []MatchedPlaybookRoute) bool {
	for i := range routes {
		if strings.EqualFold(string(routes[i].Action.Kind), string(action.ActionKindNoop)) {
			return true
		}
	}
	return false
}

func isTerminalNoopReviewOutcome(output []byte, matchedRoutes []MatchedPlaybookRoute) bool {
	if hasMatchedReviewPRRoute(matchedRoutes) || hasNonNoopMatchedRoute(matchedRoutes) {
		return false
	}
	return strings.EqualFold(outputAction(output), "noop") || hasMatchedNoopRoute(matchedRoutes)
}

type storeReviewAnswerStore struct {
	store store.Store
}

func (s storeReviewAnswerStore) Claim(ctx context.Context, key string) (bool, error) {
	return s.store.ClaimReviewAnswer(ctx, key)
}

func (s storeReviewAnswerStore) Release(ctx context.Context, key string) error {
	return s.store.ReleaseReviewAnswer(ctx, key)
}

func (r *AutomationRunReconciler) reviewAnswerStore() action.ReviewAnswerStore {
	if r.Store != nil {
		return storeReviewAnswerStore{store: r.Store}
	}
	r.execMu.Lock()
	defer r.execMu.Unlock()
	if r.reviewAnswers == nil {
		r.reviewAnswers = action.NewReviewAnswerTracker()
	}
	return r.reviewAnswers
}

func (r *AutomationRunReconciler) isReviewReportingKilled(
	ctx context.Context,
	resolved *ResolvedAutomation,
	auto *faberv1beta1.Automation,
) (bool, error) {
	paused, _, err := r.checkSystemPaused(ctx)
	if err != nil {
		return false, err
	}
	if paused {
		return true, nil
	}
	if resolved != nil && resolved.TrustPolicy != nil && resolved.TrustPolicy.Spec.KillSwitch {
		return true, nil
	}
	if resolved == nil && auto != nil && r.Client != nil {
		if tp, tpErr := selectMatchingTrustPolicy(ctx, r.Client, auto); tpErr == nil && tp != nil && tp.Spec.KillSwitch {
			return true, nil
		}
	}
	return false, nil
}

func (r *AutomationRunReconciler) persistReviewAnswerDelivery(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
	state *reviewAnswerDeliveryState,
) {
	if r.Client == nil || run == nil {
		return
	}
	var current faberv1beta1.AutomationRun
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &current); err != nil {
		return
	}
	if state == nil {
		if current.Annotations == nil {
			return
		}
		if _, exists := current.Annotations[annotationReviewAnswerDelivery]; !exists {
			return
		}
		delete(current.Annotations, annotationReviewAnswerDelivery)
	} else {
		raw, err := json.Marshal(state)
		if err != nil {
			return
		}
		if current.Annotations == nil {
			current.Annotations = make(map[string]string)
		}
		current.Annotations[annotationReviewAnswerDelivery] = string(raw)
	}
	if err := r.Update(ctx, &current); err == nil {
		run.Annotations = current.Annotations
		run.ResourceVersion = current.ResourceVersion
	}
}

func (r *AutomationRunReconciler) reconcilePendingReviewAnswer(
	ctx context.Context,
	run *faberv1beta1.AutomationRun,
) (ctrl.Result, error) {
	if run == nil || run.Annotations == nil {
		return ctrl.Result{}, nil
	}
	raw := strings.TrimSpace(run.Annotations[annotationReviewAnswerDelivery])
	if raw == "" {
		return ctrl.Result{}, nil
	}
	var state reviewAnswerDeliveryState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		r.persistReviewAnswerDelivery(ctx, run, nil)
		return ctrl.Result{}, nil
	}

	var auto faberv1beta1.Automation
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AutomationRef.Name}, &auto); err != nil {
		if apierrors.IsNotFound(err) {
			r.persistReviewAnswerDelivery(ctx, run, nil)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	resolved, resErr := ResolveAutomation(ctx, r.Client, &auto, ResolveOptions{Now: nowFn().UTC()})
	if resErr != nil {
		if state.Kind == "failure" {
			return ctrl.Result{}, r.publishReviewPRFailure(ctx, nil, nil, &auto, run, state.Reason, &state)
		}
		return ctrl.Result{}, resErr
	}

	switch state.Kind {
	case "failure":
		err := r.publishReviewPRFailure(ctx, resolved.Playbook, resolved.PrimaryRepo, &auto, run, state.Reason, &state)
		return ctrl.Result{}, err
	case "noop":
		var outputRaw []byte
		if run.Status.Output != nil {
			outputRaw = run.Status.Output.Raw
		}
		opts := routeDispatchOptions{
			Resolved: resolved,
			Run:      run,
			RunID:    resolveRunID(run),
			Output:   outputRaw,
			Logger:   r.logger(),
		}
		err := r.publishReviewPRNoFindings(ctx, opts, &state)
		return ctrl.Result{}, err
	default:
		r.persistReviewAnswerDelivery(ctx, run, nil)
		return ctrl.Result{}, nil
	}
}

func (r *AutomationRunReconciler) publishReviewPRNoFindings(
	ctx context.Context,
	opts routeDispatchOptions,
	priorState *reviewAnswerDeliveryState,
) error {
	if opts.Run == nil || opts.Run.Spec.DryRun || opts.Resolved == nil || opts.Resolved.Playbook == nil || opts.Resolved.PrimaryRepo == nil {
		return nil
	}
	if priorState == nil && !isTerminalNoopReviewOutcome(opts.Output, opts.MatchedRoutes) {
		return nil
	}

	outputMap := parseJSONMap(opts.Output)
	inputMap := map[string]any{}
	if opts.Run.Spec.Input != nil {
		inputMap = parseJSONMap(opts.Run.Spec.Input.Raw)
	}
	preferredAction := ""
	if priorState != nil {
		preferredAction = priorState.ActionName
	}
	reviewAct := resolveReviewPRPlaybookAction(
		opts.Resolved.Playbook,
		opts.Resolved.Automation,
		opts.Run,
		outputMap,
		inputMap,
		opts.MatchedRoutes,
		preferredAction,
	)
	if reviewAct == nil {
		return nil
	}

	prNum := extractPRNumber(outputMap, inputMap, opts.Run)
	headSHA := extractPRHeadSHA(outputMap, inputMap, opts.Run)
	if prNum <= 0 && headSHA == "" {
		return nil
	}

	state := reviewAnswerDeliveryState{
		Kind:       "noop",
		ActionName: reviewAct.Name,
		Reason: firstNonEmptyString(
			stringFromMap(outputMap, "summary"),
			stringFromMap(outputMap, "reason"),
			stringFromMap(outputMap, "message"),
		),
	}
	if priorState != nil {
		state = *priorState
		if state.ActionName == "" {
			state.ActionName = reviewAct.Name
		}
	}

	killed, killErr := r.isReviewReportingKilled(ctx, opts.Resolved, opts.Resolved.Automation)
	if killErr != nil {
		r.persistReviewAnswerDelivery(ctx, opts.Run, &state)
		return killErr
	}
	if killed {
		r.persistReviewAnswerDelivery(ctx, opts.Run, nil)
		return nil
	}

	drv, err := r.buildForge(ctx, opts.Resolved.PrimaryRepo)
	if err != nil {
		if opts.Logger != nil {
			opts.Logger.Warn("unable to post no-findings review answer: forge init failed", slog.Any("error", err))
		}
		r.persistReviewAnswerDelivery(ctx, opts.Run, &state)
		return err
	}
	fc, ok := forge.AsClient(drv)
	if !ok {
		r.persistReviewAnswerDelivery(ctx, opts.Run, nil)
		return nil
	}
	if headSHA == "" && prNum > 0 {
		info, infoErr := fc.GetPullRequestInfo(ctx, prNum)
		if infoErr != nil {
			r.persistReviewAnswerDelivery(ctx, opts.Run, &state)
			return infoErr
		}
		if info != nil {
			headSHA = strings.TrimSpace(info.HeadSHA)
		}
	}

	matched := MatchedPlaybookRoute{
		Route: faberv1beta1.PlaybookRoute{
			Name:   "review-pr-no-findings",
			Action: reviewAct.Name,
		},
		Action: *reviewAct.DeepCopy(),
	}
	dispReq, err := r.buildActionDispatchRequest(ctx, matched, opts, false)
	if err != nil {
		r.persistReviewAnswerDelivery(ctx, opts.Run, &state)
		return err
	}
	if dispReq.ReviewPR == nil {
		r.persistReviewAnswerDelivery(ctx, opts.Run, nil)
		return nil
	}
	dispReq.ReviewPR.RepoKey = reviewPRRepoKey(opts.Resolved.PrimaryRepo)
	dispReq.ReviewPR.NoFindings = true
	dispReq.ReviewPR.FromCommentCommand = hasPRCommandAnnotation(opts.Run)
	dispReq.ReviewPR.PRNumber = prNum
	dispReq.ReviewPR.CommitSHA = headSHA
	dispReq.ReviewPR.SkipCommitStatus = state.StatusPosted
	dispReq.ReviewPR.SkipReview = state.CommentPosted
	if strings.TrimSpace(state.Reason) != "" {
		dispReq.ReviewPR.Summary = state.Reason
	} else if strings.TrimSpace(dispReq.ReviewPR.Summary) == "" {
		dispReq.ReviewPR.Summary = firstNonEmptyString(
			stringFromMap(outputMap, "summary"),
			stringFromMap(outputMap, "reason"),
			stringFromMap(outputMap, "message"),
		)
	}

	router := action.NewRouter(action.RouterConfig{
		Forge:         fc,
		ReviewAnswers: r.reviewAnswerStore(),
		Now:           r.Now,
	})
	dispRes, dispErr := router.Dispatch(ctx, dispReq)
	if dispRes != nil && dispRes.ReviewResult != nil {
		if dispRes.ReviewResult.CommitStatus != nil {
			state.StatusPosted = true
		}
		if dispRes.ReviewResult.Review != nil || dispRes.ReviewResult.CommentSkippedDuplicate {
			state.CommentPosted = true
		}
	}
	if dispErr != nil {
		if errors.Is(dispErr, effective.ErrSecretScanFailed) {
			if dispRes != nil {
				appendActionResultStatus(opts.Run, dispRes.Status)
				_ = r.updateRunStatus(ctx, opts.Run)
			}
			r.persistReviewAnswerDelivery(ctx, opts.Run, nil)
			return nil
		}
		r.persistReviewAnswerDelivery(ctx, opts.Run, &state)
		return dispErr
	}
	if dispRes != nil {
		appendActionResultStatus(opts.Run, dispRes.Status)
		_ = r.updateRunStatus(ctx, opts.Run)
	}
	r.persistReviewAnswerDelivery(ctx, opts.Run, nil)
	return nil
}

func (r *AutomationRunReconciler) publishReviewPRFailure(
	ctx context.Context,
	pb *faberv1beta1.Playbook,
	repo *faberv1beta1.Repository,
	auto *faberv1beta1.Automation,
	run *faberv1beta1.AutomationRun,
	reason string,
	priorState *reviewAnswerDeliveryState,
) error {
	if run == nil || run.Spec.DryRun {
		return nil
	}
	postCtx := ctx
	var cancel context.CancelFunc
	if postCtx == nil || postCtx.Err() != nil {
		base := context.Background()
		if postCtx != nil {
			base = context.WithoutCancel(postCtx)
		}
		postCtx, cancel = context.WithTimeout(base, 15*time.Second)
		defer cancel()
	}

	publicReason := action.SanitizeReviewFailureReason(reason)
	state := reviewAnswerDeliveryState{
		Kind:   "failure",
		Reason: publicReason,
	}
	if priorState != nil {
		state = *priorState
		if state.Reason == "" {
			state.Reason = publicReason
		}
	}

	killed, killErr := r.isReviewReportingKilled(postCtx, nil, auto)
	if killErr != nil {
		r.persistReviewAnswerDelivery(postCtx, run, &state)
		return killErr
	}
	if killed {
		r.persistReviewAnswerDelivery(postCtx, run, nil)
		return nil
	}

	if pb == nil && auto != nil && auto.Spec.PlaybookRef != nil && r.Client != nil {
		var fetched faberv1beta1.Playbook
		if err := r.Get(postCtx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Spec.PlaybookRef.Name}, &fetched); err == nil {
			pb = &fetched
		}
	}
	if repo == nil && auto != nil && len(auto.Spec.RepositoryRefs) > 0 && r.Client != nil {
		var fetched faberv1beta1.Repository
		if err := r.Get(postCtx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Spec.RepositoryRefs[0].Name}, &fetched); err == nil {
			repo = &fetched
		}
	}
	if pb == nil || repo == nil {
		return nil
	}

	inputMap := map[string]any{}
	if run.Spec.Input != nil {
		inputMap = parseJSONMap(run.Spec.Input.Raw)
	}
	reviewAct := resolveReviewPRPlaybookAction(pb, auto, run, nil, inputMap, nil, state.ActionName)
	if reviewAct == nil {
		return nil
	}
	state.ActionName = reviewAct.Name

	prNum := extractPRNumber(nil, inputMap, run)
	headSHA := extractPRHeadSHA(nil, inputMap, run)
	if prNum <= 0 && headSHA == "" {
		return nil
	}

	drv, err := r.buildForge(postCtx, repo)
	if err != nil {
		r.logger().Warn("unable to post failed review answer: forge init failed", slog.Any("error", err))
		r.persistReviewAnswerDelivery(postCtx, run, &state)
		return err
	}
	fc, ok := forge.AsClient(drv)
	if !ok {
		r.persistReviewAnswerDelivery(postCtx, run, nil)
		return nil
	}
	if headSHA == "" && prNum > 0 {
		info, infoErr := fc.GetPullRequestInfo(postCtx, prNum)
		if infoErr != nil {
			r.persistReviewAnswerDelivery(postCtx, run, &state)
			return infoErr
		}
		if info != nil {
			headSHA = strings.TrimSpace(info.HeadSHA)
		}
	}

	statusCtx := reviewAct.ReviewPR.EffectiveCommitStatusContext()
	router := action.NewRouter(action.RouterConfig{
		Forge:         fc,
		ReviewAnswers: r.reviewAnswerStore(),
		Now:           r.Now,
	})
	pubRes, pubErr := router.PublishReviewPRFailure(postCtx, action.ReviewPRFailureRequest{
		RepoKey:             reviewPRRepoKey(repo),
		PRNumber:            prNum,
		CommitSHA:           headSHA,
		CommitStatusContext: statusCtx,
		Reason:              state.Reason,
		FromCommentCommand:  hasPRCommandAnnotation(run),
		SkipCommitStatus:    state.StatusPosted,
		SkipComment:         state.CommentPosted,
		Attribution:         ResolveAttribution(r.Attribution, repo),
	})
	if pubRes != nil {
		if pubRes.CommitStatus != nil {
			state.StatusPosted = true
		}
		if pubRes.Comment != nil || pubRes.CommentSkippedDuplicate {
			state.CommentPosted = true
		}
	}
	if pubErr != nil {
		r.logger().Warn("failed to publish failed review answer on PR",
			slog.Int("pr", prNum),
			slog.String("context", statusCtx),
			slog.Any("error", pubErr),
		)
		r.persistReviewAnswerDelivery(postCtx, run, &state)
		return pubErr
	}
	r.persistReviewAnswerDelivery(postCtx, run, nil)
	return nil
}

func extractK8sActionRequest(outputMap map[string]any, defaultNamespace string) (*action.K8sActionRequest, error) {
	if rawNested, ok := outputMap["k8sAction"]; ok && rawNested != nil {
		encoded, err := json.Marshal(rawNested)
		if err != nil {
			return nil, fmt.Errorf("encode k8sAction output: %w", err)
		}
		var req action.K8sActionRequest
		if err := json.Unmarshal(encoded, &req); err != nil {
			return nil, fmt.Errorf("decode k8sAction output: %w", err)
		}
		fillDefaultK8sTargetNamespaces(&req, defaultNamespace)
		return &req, nil
	}

	encoded, err := json.Marshal(outputMap)
	if err != nil {
		return nil, fmt.Errorf("encode k8s_action output: %w", err)
	}
	var req action.K8sActionRequest
	if err := json.Unmarshal(encoded, &req); err != nil {
		return nil, fmt.Errorf("decode k8s_action output: %w", err)
	}
	if len(req.Targets) == 0 {
		if rawTarget, ok := outputMap["target"]; ok && rawTarget != nil {
			tBytes, merr := json.Marshal(rawTarget)
			if merr == nil {
				var single action.K8sActionTarget
				if json.Unmarshal(tBytes, &single) == nil && single.Name != "" {
					req.Targets = []action.K8sActionTarget{single}
				}
			}
		}
	}
	fillDefaultK8sTargetNamespaces(&req, defaultNamespace)
	return &req, nil
}

func fillDefaultK8sTargetNamespaces(req *action.K8sActionRequest, defaultNamespace string) {
	if req == nil || strings.TrimSpace(defaultNamespace) == "" {
		return
	}
	for i := range req.Targets {
		if strings.TrimSpace(req.Targets[i].Namespace) == "" && !strings.EqualFold(strings.TrimSpace(req.Targets[i].Kind), "Node") {
			req.Targets[i].Namespace = defaultNamespace
		}
	}
}

func truncateTo(s string, maxLen int) string {
	trimmed := strings.TrimSpace(s)
	if maxLen <= 0 || len(trimmed) <= maxLen {
		return trimmed
	}
	if maxLen <= 3 {
		return trimmed[:maxLen]
	}
	return trimmed[:maxLen-3] + "..."
}

func errStringOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// prSinkForgeAdapter bridges a PRSink into action.Router for open_pr when a full
// forge.Client is not configured (for example in unit tests).
type prSinkForgeAdapter struct {
	sink  PRSink
	repo  *faberv1beta1.Repository
	auto  *faberv1beta1.Automation
	run   *faberv1beta1.AutomationRun
	raw   []byte
	tier1 *Tier1ExecutionResult
}

func (a *prSinkForgeAdapter) Provider() faberv1beta1.ForgeProvider {
	return faberv1beta1.ForgeProviderGitHub
}

func (a *prSinkForgeAdapter) FetchRepoBundle(context.Context, string, []string) (*sandbox.RepoBundle, error) {
	return nil, errors.New("prSinkForgeAdapter: FetchRepoBundle not supported")
}

func (a *prSinkForgeAdapter) SyncPullRequest(ctx context.Context, req forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	sinkReq := PRSinkRequest{
		Repository:          a.repo,
		Automation:          a.auto,
		Run:                 a.run,
		Output:              json.RawMessage(a.raw),
		Draft:               req.Draft,
		Labels:              append([]string(nil), req.Labels...),
		VerifiedRunName:     req.VerifiedRunName,
		VerdictDigest:       req.VerdictDigest,
		RenderedDiffSummary: req.RenderedDiffSummary,
		FanOutImpactMatrix:  req.FanOutImpactMatrix,
	}
	if a.tier1 != nil {
		sinkReq.Diff = a.tier1.Diff
		sinkReq.Validation = a.tier1.Validation
		sinkReq.DiffArtifactID = a.tier1.DiffArtifactID
		sinkReq.ValidationArtifactID = a.tier1.ValidationArtifactID
		sinkReq.VerifierSummary = a.tier1.VerifierSummary
		sinkReq.VerifierModel = a.tier1.VerifierModel
	}
	st, err := a.sink.OpenOrUpdatePR(ctx, sinkReq)
	if err != nil {
		return nil, err
	}
	return &forge.SyncPRResult{
		Status: st,
		Action: observability.PRActionOpened,
	}, nil
}

func (a *prSinkForgeAdapter) GetPullRequestInfo(context.Context, int) (*forge.PRInfo, error) {
	return nil, errors.New("prSinkForgeAdapter: GetPullRequestInfo not supported")
}

func (a *prSinkForgeAdapter) ListPullRequestReviews(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, errors.New("prSinkForgeAdapter: ListPullRequestReviews not supported")
}

func (a *prSinkForgeAdapter) ListPullRequestReviewComments(context.Context, int) ([]forge.PRReviewFeedback, error) {
	return nil, errors.New("prSinkForgeAdapter: ListPullRequestReviewComments not supported")
}

func (a *prSinkForgeAdapter) ClosePullRequestWithComment(context.Context, int, string) error {
	return errors.New("prSinkForgeAdapter: ClosePullRequestWithComment not supported")
}

func (a *prSinkForgeAdapter) CreateIssue(context.Context, forge.CreateIssueRequest) (*forge.IssueResult, error) {
	return nil, errors.New("prSinkForgeAdapter: CreateIssue requires a forge.Client")
}

func (a *prSinkForgeAdapter) CommentOnPR(context.Context, forge.CommentOnPRRequest) (*forge.CommentResult, error) {
	return nil, errors.New("prSinkForgeAdapter: CommentOnPR requires a forge.Client")
}

func (a *prSinkForgeAdapter) PushToPR(context.Context, forge.PushToPRRequest) (*forge.PRResult, error) {
	return nil, errors.New("prSinkForgeAdapter: PushToPR requires a forge.Client")
}

func (a *prSinkForgeAdapter) EnableAutoMerge(context.Context, forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	return nil, errors.New("prSinkForgeAdapter: EnableAutoMerge requires a forge.Client")
}

func (a *prSinkForgeAdapter) MergePR(context.Context, forge.AutoMergeRequest) (*forge.AutoMergeResult, error) {
	return nil, errors.New("prSinkForgeAdapter: MergePR requires a forge.Client")
}

func (a *prSinkForgeAdapter) CreatePRReview(context.Context, forge.PRReviewRequest) (*forge.PRReviewResult, error) {
	return nil, errors.New("prSinkForgeAdapter: CreatePRReview requires a forge.Client")
}

func (a *prSinkForgeAdapter) SetCommitStatus(context.Context, forge.CommitStatusRequest) (*forge.CommitStatusResult, error) {
	return nil, errors.New("prSinkForgeAdapter: SetCommitStatus requires a forge.Client")
}

func (a *prSinkForgeAdapter) CheckCollaboratorPermission(context.Context, string) (forge.CollaboratorPermission, error) {
	return forge.CollaboratorPermissionNone, errors.New("prSinkForgeAdapter: CheckCollaboratorPermission requires a forge.Client")
}

func (a *prSinkForgeAdapter) GetPRChecks(context.Context, int, string) (*forge.PRChecksResult, error) {
	return nil, errors.New("prSinkForgeAdapter: GetPRChecks requires a forge.Client")
}

func (a *prSinkForgeAdapter) CreateRevertPR(context.Context, forge.RevertPRRequest) (*forge.RevertPRResult, error) {
	return nil, errors.New("prSinkForgeAdapter: CreateRevertPR requires a forge.Client")
}
