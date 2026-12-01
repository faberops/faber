package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/httptool"
	"github.com/faberops/faber/internal/engine/ocitool"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/store"
)

const (
	reasonSystemPaused    = "SystemPaused"
	reasonPreCheckHealthy = "PreCheckHealthy"
	maxPreCheckPromptSize = 8192
	maxActionResultsItems = 32
)

func (r *RemediationRunReconciler) checkSystemPaused(ctx context.Context) (bool, string, error) {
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

func (r *RemediationRunReconciler) resolvePreCheckEvaluator(logger *slog.Logger) (*precheck.Evaluator, error) {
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
func (r *RemediationRunReconciler) evaluateRunPreChecks(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	storeRun *store.Run,
	runID string,
	startedAt time.Time,
	nextSeq func() int,
	logger *slog.Logger,
) (bool, string, error) {
	if policy == nil || len(policy.Spec.PreChecks) == 0 {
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
	pcRes, pcErr := eval.EvaluatePolicy(ctx, policy)
	pcDur := time.Since(pcStart)
	evalMeta := metav1.NewTime(nowFn().UTC())

	checkName := ""
	for _, chk := range pcRes.Checks {
		checkName = chk.Name
		if !chk.Passed {
			break
		}
	}

	appendStepAndPublish(ctx, r.Store, logger, policy.Name, &store.RunStep{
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

	run.Status.PreCheckResult = &faberv1alpha1.PreCheckResultStatus{
		Passed:         pcRes.Passed,
		ShortCircuited: pcRes.Passed,
		CheckName:      truncateTo(checkName, 128),
		Summary:        truncateTo(pcRes.Summary, 1024),
		EvaluatedAt:    &evalMeta,
	}

	if !pcRes.Passed {
		return false, formatPreCheckEvidencePrompt(pcRes), nil
	}

	// Deterministic healthy short-circuit: $0.00 cost and 0 LLM tokens.
	finishedAt := nowFn().UTC()
	finishedMeta := metav1.NewTime(finishedAt)
	outputBytes, marshalErr := json.Marshal(map[string]any{
		"action":         "noop",
		"preCheckPassed": true,
		"summary":        pcRes.Summary,
	})
	if marshalErr != nil {
		outputBytes = []byte(`{"action":"noop","preCheckPassed":true}`)
	}

	run.Status.ObservedGeneration = run.Generation
	run.Status.Phase = faberv1alpha1.RunPhaseSucceeded
	run.Status.Tier = 0
	run.Status.Steps = 0
	run.Status.FinishedAt = &finishedMeta
	run.Status.Usage = &faberv1alpha1.TokenUsage{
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
		storeRun.Phase = string(faberv1alpha1.RunPhaseSucceeded)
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
	r.publishLifecycleEvent(ctx, runID, policy.Name, "run.updated", map[string]any{
		"phase":          string(faberv1alpha1.RunPhaseSucceeded),
		"steps":          0,
		"costUsd":        0,
		"preCheckPassed": true,
	})
	if r.Metrics != nil {
		r.Metrics.RecordRunCompleted(policy.Name, string(faberv1alpha1.RunPhaseSucceeded), 0, run.Spec.TriggerSource, finishedAt.Sub(startedAt), 0)
	}
	r.closePolicyCircuitIfOpen(ctx, policy, runID)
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

func codeModeConfigFromCRD(cfg *faberv1alpha1.CodeModeToolConfig) *runner.CodeModeConfig {
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	out := runner.DefaultCodeModeConfig()
	out.Enabled = true
	if cfg.MaxSteps > 0 {
		out.MaxSteps = uint64(cfg.MaxSteps)
	}
	if cfg.Timeout != nil && cfg.Timeout.Duration > 0 {
		out.Timeout = cfg.Timeout.Duration
	}
	if cfg.MaxToolCalls > 0 {
		out.MaxToolCalls = int(cfg.MaxToolCalls)
	}
	if cfg.MaxOutputBytes > 0 {
		out.MaxOutputBytes = int(cfg.MaxOutputBytes)
	}
	if cfg.MaxBatchConcurrency > 0 {
		out.MaxBatchConcurrency = int(cfg.MaxBatchConcurrency)
	}
	return &out
}

func (r *RemediationRunReconciler) buildOCITools(ctx context.Context, namespace string, cfg *faberv1alpha1.OCIToolConfig) ([]runner.Tool, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	ociCfg := ocitool.Config{
		AllowedRegistries:              append([]string(nil), cfg.AllowedRegistries...),
		AllowPrivateNetworksForTesting: r.AllowPrivateToolsForTesting,
		UsePlainHTTPForTesting:         r.AllowPrivateToolsForTesting,
	}
	if cfg.AuthSecretRef != nil {
		raw, err := r.readSecretString(ctx, namespace, *cfg.AuthSecretRef)
		if err != nil {
			return nil, fmt.Errorf("read OCI auth secret: %w", err)
		}
		creds := parseOCISecretCredentials(raw, cfg.AllowedRegistries)
		if len(creds) > 0 {
			ociCfg.Credentials = creds
		}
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
	// Support Docker config JSON (.dockerconfigjson) format first.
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

	// Fallback: apply username:password or bearer token across allowlisted registries.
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

func (r *RemediationRunReconciler) buildHTTPFetchTools(cfg *faberv1alpha1.HTTPFetchToolConfig) ([]runner.Tool, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	httpCfg := httptool.Config{
		AllowedHosts:                   append([]string(nil), cfg.AllowedHosts...),
		MaxBytes:                       int(cfg.MaxBytes),
		AllowPrivateNetworksForTesting: r.AllowPrivateToolsForTesting,
	}
	if cfg.Timeout != nil && cfg.Timeout.Duration > 0 {
		httpCfg.Timeout = cfg.Timeout.Duration
	}
	tk, err := httptool.NewToolkit(httpCfg)
	if err != nil {
		return nil, fmt.Errorf("init HTTP fetch toolkit: %w", err)
	}
	return runner.ToolsFromHTTPFetch(tk), nil
}

func isV140ActionType(raw faberv1alpha1.RouteActionType) bool {
	switch strings.ToLower(strings.TrimSpace(string(raw))) {
	case "comment_on_pr", "commentonpr",
		"push_to_pr", "pushtopr",
		"create_issue", "createissue",
		"webhook",
		"k8s_action", "k8saction",
		"noop":
		return true
	default:
		return false
	}
}

func isActionRouterRule(
	rule faberv1alpha1.RouteRule,
	policy *faberv1alpha1.MaintenancePolicy,
	effective *EffectivePolicyConfig,
) bool {
	if isV140ActionType(rule.Action) {
		return true
	}
	// Legacy EmitCloudEvent and TriggerPolicy continue using RouteExecutor directly.
	if rule.Action == faberv1alpha1.RouteActionEmitCloudEvent || rule.Action == faberv1alpha1.RouteActionTriggerPolicy {
		return false
	}
	// Route OpenPR and Notify through action.Router whenever any v1.4.0 trust or
	// ActionProfile feature is configured on the policy, template, namespace, or route.
	if rule.ActionProfileRef != nil || rule.TrustMode != "" {
		return true
	}
	if policy != nil && (policy.Spec.TrustMode != "" || policy.Spec.ShadowMode || len(policy.Spec.ActionProfileRefs) > 0) {
		return true
	}
	if effective != nil && len(effective.ActionProfiles) > 0 {
		return true
	}
	return false
}

func anyProfileDemoted(profiles []*faberv1alpha1.ActionProfile) bool {
	for _, prof := range profiles {
		if prof != nil && prof.Status.DemotedAt != nil && !prof.Status.DemotedAt.IsZero() {
			return true
		}
	}
	return false
}

func minProfileTrustStreak(profiles []*faberv1alpha1.ActionProfile) int32 {
	if len(profiles) == 0 {
		return 0
	}
	var (
		initialized bool
		minStreak   int32
	)
	for _, prof := range profiles {
		if prof == nil {
			continue
		}
		if !initialized || prof.Status.TrustStreak < minStreak {
			minStreak = prof.Status.TrustStreak
			initialized = true
		}
	}
	return minStreak
}

func resolvePolicyVerifierModel(policy *faberv1alpha1.MaintenancePolicy, profile *faberv1alpha1.ModelProfile) string {
	if policy == nil || policy.Spec.Model.DisableVerifier {
		return ""
	}
	if v := strings.TrimSpace(policy.Spec.Model.Verifier); v != "" {
		return v
	}
	if profile != nil {
		return strings.TrimSpace(profile.Spec.Verifier)
	}
	return ""
}

func (r *RemediationRunReconciler) anyMatchedRouteUsesAITL(
	ctx context.Context,
	effective *EffectivePolicyConfig,
	policy *faberv1alpha1.MaintenancePolicy,
	matchedRoutes []faberv1alpha1.RouteRule,
) bool {
	if policy == nil || policy.Spec.ShadowMode {
		return false
	}
	var tmpl *faberv1alpha1.PolicyTemplate
	if effective != nil {
		tmpl = effective.Template
	}
	for _, rule := range matchedRoutes {
		if !isActionRouterRule(rule, policy, effective) {
			continue
		}
		profiles, resolvedProfile, err := resolvePolicyActionProfiles(ctx, r.Client, tmpl, policy, &rule)
		if err != nil {
			continue
		}
		if anyProfileDemoted(profiles) {
			continue
		}
		isK8s := strings.EqualFold(string(rule.Action), string(faberv1alpha1.RouteActionK8sAction))
		mode := action.ResolveEffectiveTrustMode(policy.Spec.TrustMode, rule.TrustMode, resolvedProfile.TrustMode, isK8s, policy.Spec.ShadowMode || resolvedProfile.ShadowMode)
		if mode == faberv1alpha1.TrustModeAITL && !rule.RequireApproval {
			return true
		}
	}
	return false
}

type routeDispatchOptions struct {
	Effective        *EffectivePolicyConfig
	Repo             *faberv1alpha1.GitOpsRepository
	Policy           *faberv1alpha1.MaintenancePolicy
	Run              *faberv1alpha1.RemediationRun
	RunID            string
	Output           []byte
	Tier1            *Tier1ExecutionResult
	MatchedRoutes    []faberv1alpha1.RouteRule
	RouteExec        *RouteExecutor
	HumanApproved    bool
	HumanRejected    bool
	VerifierRan      bool
	VerifierApproved bool
	VerifierReason   string
	NextSeq          func() int
	Logger           *slog.Logger
}

// evaluateRoutesApprovalNeed checks whether any matched route requires human
// approval either via legacy RequireApproval or via v1.4.0 Trust Gradient HITL.
func (r *RemediationRunReconciler) evaluateRoutesApprovalNeed(
	ctx context.Context,
	opts routeDispatchOptions,
) (bool, error) {
	if opts.Run != nil && opts.Run.Spec.DryRun {
		return false, nil
	}
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	for _, rule := range opts.MatchedRoutes {
		if !isActionRouterRule(rule, opts.Policy, opts.Effective) {
			if rule.RequireApproval {
				return true, nil
			}
			continue
		}
		var tmpl *faberv1alpha1.PolicyTemplate
		if opts.Effective != nil {
			tmpl = opts.Effective.Template
		}
		profiles, resolvedProfile, err := resolvePolicyActionProfiles(ctx, r.Client, tmpl, opts.Policy, &rule)
		if err != nil {
			return false, fmt.Errorf("route %q resolve ActionProfile: %w", rule.Name, err)
		}
		dispReq, err := r.buildActionDispatchRequest(ctx, rule, &resolvedProfile, opts, false)
		if err != nil {
			return false, fmt.Errorf("route %q build request: %w", rule.Name, err)
		}
		dispReq.ProfileDemoted = anyProfileDemoted(profiles)
		dispReq.CurrentTrustStreak = minProfileTrustStreak(profiles)

		// Dry-evaluate trust decision without executing any action.
		var k8sOp faberv1alpha1.K8sActionOperation
		if dispReq.K8sAction != nil {
			k8sOp = dispReq.K8sAction.Operation
		}
		blastPassed := true
		blastReason := ""
		if strings.EqualFold(string(rule.Action), string(faberv1alpha1.RouteActionK8sAction)) && dispReq.K8sAction != nil {
			if valErr := action.ValidateK8sActionRequest(resolvedProfile.K8sAction, *dispReq.K8sAction); valErr != nil {
				blastPassed = false
				blastReason = valErr.Error()
			}
		}
		decision := action.EvaluateTrustDecision(action.TrustInput{
			Now:                    now,
			PolicyTrust:            opts.Policy.Spec.TrustMode,
			RouteTrust:             rule.TrustMode,
			ProfileTrust:           resolvedProfile.TrustMode,
			ShadowMode:             dispReq.ShadowMode,
			RequireApproval:        rule.RequireApproval,
			ProfileDemoted:         dispReq.ProfileDemoted,
			ChangeFreeze:           resolvedProfile.ChangeFreeze,
			Action:                 rule.Action,
			K8sOperation:           k8sOp,
			ProposedSummary:        dispReq.Summary,
			HumanApproved:          opts.HumanApproved,
			HumanRejected:          opts.HumanRejected,
			VerifierRan:            opts.VerifierRan,
			VerifierApproved:       opts.VerifierApproved,
			VerifierReason:         opts.VerifierReason,
			BlastRadiusPassed:      blastPassed,
			BlastRadiusReason:      blastReason,
			CurrentTrustStreak:     dispReq.CurrentTrustStreak,
			GraduationStreakTarget: action.DefaultGraduationStreakTarget,
		})
		if decision.Outcome == action.TrustOutcomeWaitApproval {
			verdictCopy := decision.Verdict
			opts.Run.Status.TrustVerdict = &verdictCopy
			ts := metav1.NewTime(now)
			appendActionResultStatus(opts.Run, faberv1alpha1.ActionResultStatus{
				RouteName:  rule.Name,
				Action:     rule.Action,
				Status:     "pending_approval",
				Target:     strings.TrimSpace(rule.Target),
				Message:    truncateTo(decision.Reason, 1024),
				ExecutedAt: &ts,
			})
			return true, nil
		}
	}
	return false, nil
}

// executeMatchedRoutes dispatches every matched route rule through either the
// v1.4.0 action.Router (recording trustVerdict, shadowPlan, actionResults,
// postCheckResult, ActionProfile trustStreak/demotedAt, and circuit breaker
// trips) or the backwards-compatible RouteExecutor for legacy routes.
func (r *RemediationRunReconciler) executeMatchedRoutes(
	ctx context.Context,
	opts routeDispatchOptions,
) error {
	if opts.Policy == nil || len(opts.MatchedRoutes) == 0 {
		return nil
	}
	logger := opts.Logger
	if logger == nil {
		logger = r.logger()
	}

	// Replace any previous pending_approval entries on resume with fresh execution outcomes.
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
		if opts.Repo == nil {
			return nil, errors.New("repositoryRef is required for forge action")
		}
		f, err := r.buildForge(ctx, opts.Repo)
		if err != nil {
			return nil, err
		}
		fc, ok := forge.AsClient(f)
		if !ok {
			return nil, fmt.Errorf("forge provider %q does not implement v1.4.0 action operations", f.Provider())
		}
		forgeClient = fc
		forgeClientLoaded = true
		return forgeClient, nil
	}

	var firstErr error
	for _, rule := range opts.MatchedRoutes {
		if !isActionRouterRule(rule, opts.Policy, opts.Effective) {
			if err := opts.RouteExec.ExecuteRulesWithTier1(ctx, opts.Repo, opts.Policy, opts.Run, opts.Output, opts.Tier1, []faberv1alpha1.RouteRule{rule}); err != nil {
				return err
			}
			continue
		}

		var tmpl *faberv1alpha1.PolicyTemplate
		if opts.Effective != nil {
			tmpl = opts.Effective.Template
		}
		profiles, resolvedProfile, err := resolvePolicyActionProfiles(ctx, r.Client, tmpl, opts.Policy, &rule)
		if err != nil {
			return fmt.Errorf("route %q resolve ActionProfile: %w", rule.Name, err)
		}

		dispReq, err := r.buildActionDispatchRequest(ctx, rule, &resolvedProfile, opts, true)
		if err != nil {
			return fmt.Errorf("route %q build request: %w", rule.Name, err)
		}
		dispReq.ProfileDemoted = anyProfileDemoted(profiles)
		dispReq.CurrentTrustStreak = minProfileTrustStreak(profiles)

		var fc forge.Client
		if needsForgeClientForRule(rule.Action) {
			if opts.Repo != nil && (r.ForgeFactory != nil || r.GitHubClientFactory != nil || forge.HasCredentials(opts.Repo)) {
				loaded, ferr := loadForgeClient()
				if ferr != nil {
					return fmt.Errorf("route %q init forge client: %w", rule.Name, ferr)
				}
				fc = loaded
			} else if strings.EqualFold(string(rule.Action), string(faberv1alpha1.RouteActionOpenPR)) && opts.RouteExec != nil && opts.RouteExec.PRSink != nil {
				fc = &prSinkForgeAdapter{
					sink:  opts.RouteExec.PRSink,
					repo:  opts.Repo,
					pol:   opts.Policy,
					run:   opts.Run,
					raw:   opts.Output,
					tier1: opts.Tier1,
				}
			}
		}

		k8sExec, err := r.resolveK8sActionExecutor()
		if err != nil {
			return fmt.Errorf("route %q init k8sAction executor: %w", rule.Name, err)
		}
		webhookExec := r.resolveWebhookExecutor()
		postCheckRunner, err := r.resolvePostCheckRunner()
		if err != nil {
			return fmt.Errorf("route %q init postCheck runner: %w", rule.Name, err)
		}

		demotedApplied := false
		onDemote := func(demoteCtx context.Context, outcome *action.PostCheckOutcome) error {
			demotedApplied = true
			return r.handlePostCheckDemotion(demoteCtx, profiles, opts.Policy, opts.Run, opts.RunID, outcome, logger)
		}

		var notifyFn func(ctx context.Context, req action.NotifyActionRequest) error
		if opts.RouteExec != nil {
			notifyFn = func(nctx context.Context, nreq action.NotifyActionRequest) error {
				return opts.RouteExec.dispatchNotify(nctx, NotifyRequest{
					RuleName:     nreq.RouteName,
					Target:       nreq.Target,
					Policy:       opts.Policy.Name,
					Namespace:    opts.Policy.Namespace,
					RunName:      opts.Run.Name,
					RunID:        opts.RunID,
					Output:       json.RawMessage(opts.Output),
					Targets:      opts.Policy.Spec.Notifications,
					TriggerDepth: parseRunTriggerDepth(opts.Run),
				}, logger)
			}
		}

		router := action.NewRouter(action.RouterConfig{
			Forge:           fc,
			K8sExecutor:     k8sExec,
			WebhookExecutor: webhookExec,
			PostCheck:       postCheckRunner,
			Notifier:        notifyFn,
			OnDemote:        onDemote,
			Now:             r.Now,
		})

		stepStart := time.Now()
		dispRes, dispErr := router.Dispatch(ctx, dispReq)
		stepDur := time.Since(stepStart)

		if dispRes != nil {
			if dispRes.TrustDecision.Verdict.EffectiveMode != "" || dispRes.TrustDecision.Verdict.Reason != "" {
				verdictCopy := dispRes.TrustDecision.Verdict
				opts.Run.Status.TrustVerdict = &verdictCopy
			}
			if dispRes.ShadowPlan != nil {
				mergeShadowPlanStatus(opts.Run, dispRes.ShadowPlan)
			}
			appendActionResultStatus(opts.Run, dispRes.Status)
			if dispRes.PRResult != nil && dispRes.PRResult.Status != nil {
				opts.Run.Status.PR = dispRes.PRResult.Status
			}
			if dispRes.PushResult != nil {
				opts.Run.Status.PR = &faberv1alpha1.PullRequestStatus{
					URL:       dispRes.PushResult.URL,
					Number:    dispRes.PushResult.Number,
					Branch:    dispRes.PushResult.Branch,
					CommitSHA: dispRes.PushResult.CommitSHA,
					Verified:  dispRes.PushResult.Verified,
					State:     faberv1alpha1.PullRequestStateOpen,
				}
			}
			if dispRes.PostCheckStatus != nil {
				opts.Run.Status.PostCheckResult = dispRes.PostCheckStatus
			}

			seq := 0
			if opts.NextSeq != nil {
				seq = opts.NextSeq()
			}
			appendStepAndPublish(ctx, r.Store, logger, opts.Policy.Name, &store.RunStep{
				RunID: opts.RunID,
				Seq:   seq,
				Kind:  store.StepKindAction,
				Name:  rule.Name,
				PayloadJSON: marshalJSONOrEmpty(map[string]any{
					"routeName":     dispRes.Status.RouteName,
					"action":        dispRes.Status.Action,
					"status":        dispRes.Status.Status,
					"shadow":        dispRes.Status.Status == "shadow",
					"target":        dispRes.Status.Target,
					"message":       dispRes.Status.Message,
					"effectiveMode": dispRes.TrustDecision.EffectiveMode,
				}),
				DurationMs: stepDur.Milliseconds(),
			})

			if dispRes.PostCheck != nil && !dispRes.PostCheck.Passed {
				if dispRes.PostCheck.DemotedToHITL && !demotedApplied {
					if demoteErr := r.handlePostCheckDemotion(ctx, profiles, opts.Policy, opts.Run, opts.RunID, dispRes.PostCheck, logger); demoteErr != nil && logger != nil {
						logger.Warn("postCheck demotion update failed", slog.Any("error", demoteErr))
					}
				}
				if dispErr == nil {
					dispErr = fmt.Errorf("postCheck failed: %s", dispRes.PostCheck.Message)
				}
			}

			if dispErr == nil && dispRes.Status.Status == "blocked" {
				dispErr = fmt.Errorf("action blocked by trust policy: %s", dispRes.Status.Message)
			}

			if dispErr == nil &&
				dispRes.Status.Status == "succeeded" &&
				dispRes.TrustDecision.StreakEligible &&
				(dispRes.PostCheck == nil || dispRes.PostCheck.Passed) {
				r.incrementActionProfileTrustStreak(ctx, profiles, logger)
			}
		}

		if dispErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("route %q (%s): %w", rule.Name, rule.Action, dispErr)
		}
	}

	return firstErr
}

func needsForgeClientForRule(raw faberv1alpha1.RouteActionType) bool {
	switch strings.ToLower(strings.TrimSpace(string(raw))) {
	case "openpr", "open_pr",
		"comment_on_pr", "commentonpr",
		"push_to_pr", "pushtopr",
		"create_issue", "createissue":
		return true
	default:
		return false
	}
}

func (r *RemediationRunReconciler) resolveK8sActionExecutor() (*action.K8sActionExecutor, error) {
	if r.K8sActionExecutor != nil {
		return r.K8sActionExecutor, nil
	}
	if r.Clientset == nil {
		return nil, nil
	}
	return action.NewK8sActionExecutor(action.K8sActionExecutorConfig{
		Clientset: r.Clientset,
		Now:       r.Now,
	})
}

func (r *RemediationRunReconciler) resolveWebhookExecutor() *action.WebhookExecutor {
	if r.WebhookExecutor != nil {
		return r.WebhookExecutor
	}
	return action.NewWebhookExecutor(action.WebhookExecutorConfig{
		AllowPrivateNetworksForTesting: r.AllowPrivateToolsForTesting,
		Now:                            r.Now,
	})
}

func (r *RemediationRunReconciler) resolvePostCheckRunner() (*action.PostCheckRunner, error) {
	if r.PostCheckRunner != nil {
		return r.PostCheckRunner, nil
	}
	return action.NewPostCheckRunner(action.PostCheckRunnerConfig{
		DynamicClient:                  r.DynamicClient,
		Clientset:                      r.Clientset,
		HTTPClient:                     r.HTTPClient,
		AllowPrivateNetworksForTesting: r.AllowPrivateToolsForTesting,
		Now:                            r.Now,
	})
}

func (r *RemediationRunReconciler) buildActionDispatchRequest(
	ctx context.Context,
	rule faberv1alpha1.RouteRule,
	profile *faberv1alpha1.ResolvedActionProfile,
	opts routeDispatchOptions,
	loadSecrets bool,
) (action.DispatchRequest, error) {
	outputMap := parseJSONMap(opts.Output)
	var inputMap map[string]any
	if opts.Run != nil && opts.Run.Spec.Input != nil {
		inputMap = parseJSONMap(opts.Run.Spec.Input.Raw)
	}

	title, summary, rootCause, lesson, suggestedRule := parsePROutputFields(opts.Output)
	shadowMode := opts.Policy.Spec.ShadowMode || profile.ShadowMode
	if opts.Run != nil && opts.Run.Spec.DryRun {
		shadowMode = true
	}

	req := action.DispatchRequest{
		RouteName:              rule.Name,
		Action:                 rule.Action,
		Target:                 strings.TrimSpace(rule.Target),
		Summary:                summary,
		PolicyTrust:            opts.Policy.Spec.TrustMode,
		RouteTrust:             rule.TrustMode,
		Profile:                profile,
		ShadowMode:             shadowMode,
		RequireApproval:        rule.RequireApproval,
		HumanApproved:          opts.HumanApproved,
		HumanRejected:          opts.HumanRejected,
		VerifierRan:            opts.VerifierRan,
		VerifierApproved:       opts.VerifierApproved,
		VerifierReason:         opts.VerifierReason,
		GraduationStreakTarget: action.DefaultGraduationStreakTarget,
	}

	switch strings.ToLower(strings.TrimSpace(string(rule.Action))) {
	case "notify":
		req.Notify = &action.NotifyActionRequest{
			RouteName: rule.Name,
			Target:    strings.TrimSpace(rule.Target),
			Summary:   summary,
			Details:   outputMap,
		}

	case "openpr", "open_pr":
		syncReq := &forge.SyncPRRequest{
			PolicyName:    opts.Policy.Name,
			DedupeKey:     opts.Run.Spec.DedupeKey,
			RunID:         opts.RunID,
			DryRun:        opts.Run.Spec.DryRun,
			Draft:         rule.Draft || (profile.OpenPR != nil && profile.OpenPR.Draft),
			Labels:        append([]string(nil), rule.Labels...),
			Title:         title,
			Summary:       summary,
			RootCause:     rootCause,
			Lesson:        lesson,
			SuggestedRule: suggestedRule,
			Attribution:   ResolveAttribution(r.Attribution, opts.Repo),
		}
		if opts.Repo != nil {
			ef := opts.Repo.Spec.EffectiveForge()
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
		}
		req.OpenPR = syncReq

	case "comment_on_pr", "commentonpr":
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
			Attribution: ResolveAttribution(r.Attribution, opts.Repo),
		}

	case "push_to_pr", "pushtopr":
		prNum := extractPRNumber(outputMap, inputMap, opts.Run)
		p := &forge.PushToPRRequest{
			PRNumber:    prNum,
			Headline:    firstNonEmptyString(title, stringFromMap(outputMap, "commitMessage"), summary),
			Body:        summary,
			Attribution: ResolveAttribution(r.Attribution, opts.Repo),
		}
		if opts.Tier1 != nil {
			p.Diff = opts.Tier1.Diff
		}
		req.PushToPR = p

	case "create_issue", "createissue":
		issueTitle := firstNonEmptyString(
			stringFromMap(outputMap, "issueTitle"),
			title,
			summary,
			fmt.Sprintf("Faber report for %s", opts.Policy.Name),
		)
		issueBody := firstNonEmptyString(
			stringFromMap(outputMap, "issueBody"),
			stringFromMap(outputMap, "body"),
			summary,
		)
		req.CreateIssue = &forge.CreateIssueRequest{
			Title:       issueTitle,
			Body:        issueBody,
			Labels:      append([]string(nil), rule.Labels...),
			Attribution: ResolveAttribution(r.Attribution, opts.Repo),
		}

	case "webhook":
		var secret string
		if loadSecrets && profile.Webhook != nil && profile.Webhook.SecretRef != nil {
			val, err := r.readSecretString(ctx, opts.Policy.Namespace, *profile.Webhook.SecretRef)
			if err != nil {
				return action.DispatchRequest{}, fmt.Errorf("read webhook secret: %w", err)
			}
			secret = val
		}
		req.Webhook = &action.WebhookActionRequest{
			EventID:       opts.RunID,
			Source:        "faber/policy/" + opts.Policy.Name,
			Subject:       opts.Run.Name,
			Payload:       outputMap,
			SigningSecret: secret,
		}

	case "k8s_action", "k8saction":
		k8sReq, err := extractK8sActionRequest(outputMap, opts.Policy.Namespace)
		if err != nil {
			return action.DispatchRequest{}, err
		}
		req.K8sAction = k8sReq
	}

	if loadSecrets && profile.PostCheck != nil && profile.PostCheck.Enabled {
		if profile.PostCheck.HTTP != nil && profile.PostCheck.HTTP.AuthSecretRef != nil {
			tok, err := r.readSecretString(ctx, opts.Policy.Namespace, *profile.PostCheck.HTTP.AuthSecretRef)
			if err != nil {
				return action.DispatchRequest{}, fmt.Errorf("read postCheck http auth secret: %w", err)
			}
			req.PostCheckHTTPAuthToken = tok
		}
		if profile.PostCheck.Prometheus != nil && profile.PostCheck.Prometheus.AuthSecretRef != nil {
			tok, err := r.readSecretString(ctx, opts.Policy.Namespace, *profile.PostCheck.Prometheus.AuthSecretRef)
			if err != nil {
				return action.DispatchRequest{}, fmt.Errorf("read postCheck prometheus auth secret: %w", err)
			}
			req.PostCheckPrometheusAuthToken = tok
		}
	}

	return req, nil
}

func (r *RemediationRunReconciler) handlePostCheckDemotion(
	ctx context.Context,
	profiles []*faberv1alpha1.ActionProfile,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	outcome *action.PostCheckOutcome,
	logger *slog.Logger,
) error {
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	nowMeta := metav1.NewTime(now)

	var errs []error
	for _, prof := range profiles {
		if prof == nil || r.Client == nil {
			continue
		}
		var latest faberv1alpha1.ActionProfile
		if err := r.Get(ctx, types.NamespacedName{Namespace: prof.Namespace, Name: prof.Name}, &latest); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
			continue
		}
		latest.Status.DemotedAt = &nowMeta
		latest.Status.TrustStreak = 0
		if err := r.Status().Update(ctx, &latest); err != nil {
			if apierrors.IsConflict(err) {
				var retry faberv1alpha1.ActionProfile
				if gerr := r.Get(ctx, types.NamespacedName{Namespace: prof.Namespace, Name: prof.Name}, &retry); gerr == nil {
					retry.Status.DemotedAt = &nowMeta
					retry.Status.TrustStreak = 0
					err = r.Status().Update(ctx, &retry)
				}
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
	}

	msg := "post-action verification failed and demoted ActionProfile to HITL"
	if outcome != nil && strings.TrimSpace(outcome.Message) != "" {
		msg = outcome.Message
	}
	r.setPolicyCircuitCondition(ctx, policy, true, "PostCheckFailed", truncateTo(msg, 1024))
	if r.Metrics != nil && policy != nil {
		r.Metrics.IncCircuitBreakerTrip(
			policy.Name,
			observability.CircuitBreakerScopePolicy,
			"post_check_failed",
		)
	}
	if r.Audit != nil && policy != nil {
		ns := policy.Namespace
		if run != nil && run.Namespace != "" {
			ns = run.Namespace
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventCircuitBreakerTripped,
			Namespace: ns,
			Policy:    policy.Name,
			RunID:     runID,
			Outcome:   "demoted",
			Reason:    "post_check_failed",
			Details: map[string]any{
				"message": msg,
			},
		})
	}
	if logger != nil && policy != nil {
		logger.Warn("postCheck regression demoted ActionProfile to HITL and tripped policy circuit breaker",
			slog.String("policy", policy.Name),
			slog.String("run_id", runID),
			slog.String("message", msg),
		)
	}
	return errors.Join(errs...)
}

func (r *RemediationRunReconciler) incrementActionProfileTrustStreak(
	ctx context.Context,
	profiles []*faberv1alpha1.ActionProfile,
	logger *slog.Logger,
) {
	if r.Client == nil {
		return
	}
	for _, prof := range profiles {
		if prof == nil {
			continue
		}
		var latest faberv1alpha1.ActionProfile
		if err := r.Get(ctx, types.NamespacedName{Namespace: prof.Namespace, Name: prof.Name}, &latest); err != nil {
			continue
		}
		latest.Status.TrustStreak++
		if err := r.Status().Update(ctx, &latest); err != nil {
			if apierrors.IsConflict(err) {
				var retry faberv1alpha1.ActionProfile
				if gerr := r.Get(ctx, types.NamespacedName{Namespace: prof.Namespace, Name: prof.Name}, &retry); gerr == nil {
					retry.Status.TrustStreak++
					err = r.Status().Update(ctx, &retry)
				}
			}
			if err != nil && logger != nil {
				logger.Warn("increment ActionProfile trustStreak failed",
					slog.String("profile", prof.Name),
					slog.Any("error", err),
				)
			}
		}
	}
}

func appendActionResultStatus(run *faberv1alpha1.RemediationRun, res faberv1alpha1.ActionResultStatus) {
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

func mergeShadowPlanStatus(run *faberv1alpha1.RemediationRun, plan *faberv1alpha1.ShadowPlanStatus) {
	if run == nil || plan == nil {
		return
	}
	if run.Status.ShadowPlan == nil {
		cp := plan.DeepCopy()
		cp.Summary = truncateTo(cp.Summary, 2048)
		run.Status.ShadowPlan = cp
		return
	}
	cur := run.Status.ShadowPlan
	for _, act := range plan.WouldExecute {
		if len(cur.WouldExecute) >= 16 {
			break
		}
		cur.WouldExecute = append(cur.WouldExecute, act)
	}
	for _, tgt := range plan.Targets {
		if len(cur.Targets) >= 32 {
			break
		}
		cur.Targets = append(cur.Targets, truncateTo(tgt, 256))
	}
	if strings.TrimSpace(plan.Summary) != "" {
		if cur.Summary == "" {
			cur.Summary = truncateTo(plan.Summary, 2048)
		} else {
			cur.Summary = truncateTo(cur.Summary+"\n"+plan.Summary, 2048)
		}
	}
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

func extractPRNumber(outputMap, inputMap map[string]any, run *faberv1alpha1.RemediationRun) int {
	if n := extractIntFromMap(outputMap, "prNumber", "pr_number", "pullRequestNumber"); n > 0 {
		return n
	}
	if n := extractIntFromMap(inputMap, "prNumber", "pr_number", "pullRequestNumber"); n > 0 {
		return n
	}
	if run != nil && run.Annotations != nil {
		if raw := strings.TrimSpace(run.Annotations[faberv1alpha1.AnnotationPRNumber]); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 0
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

// prSinkForgeAdapter bridges a test or legacy PRSink into action.Router for OpenPR
// when a full forge.Client is not configured.
type prSinkForgeAdapter struct {
	sink  PRSink
	repo  *faberv1alpha1.GitOpsRepository
	pol   *faberv1alpha1.MaintenancePolicy
	run   *faberv1alpha1.RemediationRun
	raw   []byte
	tier1 *Tier1ExecutionResult
}

func (a *prSinkForgeAdapter) Provider() faberv1alpha1.ForgeProvider {
	return faberv1alpha1.ForgeProviderGitHub
}

func (a *prSinkForgeAdapter) FetchRepoBundle(context.Context, string, []string) (*sandbox.RepoBundle, error) {
	return nil, errors.New("prSinkForgeAdapter: FetchRepoBundle not supported")
}

func (a *prSinkForgeAdapter) SyncPullRequest(ctx context.Context, req forge.SyncPRRequest) (*forge.SyncPRResult, error) {
	sinkReq := PRSinkRequest{
		Repository: a.repo,
		Policy:     a.pol,
		Run:        a.run,
		Output:     json.RawMessage(a.raw),
		Draft:      req.Draft,
		Labels:     append([]string(nil), req.Labels...),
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
