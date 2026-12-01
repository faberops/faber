package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/action"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/correlate"
	gitopspolicy "github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/precheck"
	"github.com/faberops/faber/internal/operator/trigger"
)

// RunSuite executes every case in order using the real faber engine runner,
// context assembler, governors, schema validation, CEL routes and hard diff
// policy gate, returning an aggregated benchmark report.
func RunSuite(ctx context.Context, cases []Case, opts RunOptions) (*SuiteReport, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	suiteStart := nowFn()

	report := &SuiteReport{
		TotalCases: len(cases),
		LiveMode:   strings.TrimSpace(opts.LiveEndpoint) != "",
		Model:      strings.TrimSpace(opts.Model),
		Cases:      make([]CaseReport, 0, len(cases)),
	}

	var (
		totalInputTokens  int64
		totalCachedTokens int64
	)

	for _, c := range cases {
		caseRep, err := RunCase(ctx, c, opts)
		if err != nil {
			return nil, fmt.Errorf("eval: case %q setup error: %w", c.Name, err)
		}
		report.Cases = append(report.Cases, *caseRep)
		if caseRep.Passed {
			report.PassedCases++
		} else {
			report.FailedCases++
		}
		report.TotalSteps += caseRep.Steps
		report.TotalCostUSD += caseRep.CostUSD
		totalInputTokens += caseRep.Usage.InputTokens
		totalCachedTokens += caseRep.Usage.CachedTokens
	}

	if totalInputTokens > 0 {
		report.AvgCacheHit = float64(totalCachedTokens) / float64(totalInputTokens) * 100.0
	}
	report.DurationMs = nowFn().Sub(suiteStart).Milliseconds()
	return report, nil
}

// RunCase executes a single eval case deterministically offline (or against an
// optional live LLM endpoint) and evaluates all configured assertions.
func RunCase(ctx context.Context, c Case, opts RunOptions) (*CaseReport, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()

	if c.LearningEval != nil {
		return runLearningEvalCase(ctx, c, opts, nowFn, start)
	}
	if c.OwnershipACLEval != nil {
		return runOwnershipACLEvalCase(ctx, c, opts, nowFn, start)
	}
	if c.MultiClusterFleetEval != nil {
		return runMultiClusterFleetEvalCase(ctx, c, opts, nowFn, start)
	}

	pol, err := resolveCasePolicy(c, opts)
	if err != nil {
		return nil, err
	}
	if len(c.PreChecks) > 0 {
		pol.Spec.PreChecks = append([]faberv1alpha1.PreCheckSpec(nil), c.PreChecks...)
	}
	if c.CodeMode != nil {
		pol.Spec.Tools.CodeMode = c.CodeMode.DeepCopy()
	}
	repo, err := resolveCaseRepository(c, opts)
	if err != nil {
		return nil, err
	}

	resolvedModel, resolvedLimits, resolvedTools, err := resolveCaseProfiles(c, opts, repo, pol)
	if err != nil {
		return nil, err
	}
	actionProfiles, err := resolveCaseActionProfiles(c, opts)
	if err != nil {
		return nil, err
	}

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		return nil, fmt.Errorf("eval: init CEL evaluator: %w", err)
	}

	inputRaw := normalizeInputJSON(c.Input)
	dedupeKey := strings.TrimSpace(c.DedupeKey)
	if dedupeKey == "" && strings.TrimSpace(pol.Spec.Policy.DedupeKey) != "" {
		var inputMap map[string]any
		if unmarshalErr := json.Unmarshal(inputRaw, &inputMap); unmarshalErr == nil {
			if computed, celErr := celEval.EvalDedupeKey(pol.Spec.Policy.DedupeKey, inputMap); celErr == nil {
				dedupeKey = computed
			}
		}
	}

	triggerSource := strings.TrimSpace(c.TriggerSource)
	if triggerSource == "" {
		triggerSource = "eval"
	}

	runObj := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "eval-" + c.Name,
			Namespace: pol.Namespace,
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: pol.Name},
			TriggerSource: triggerSource,
			DedupeKey:     dedupeKey,
			DryRun:        c.DryRun,
			Input:         &apiextensionsv1.JSON{Raw: inputRaw},
		},
	}

	k8sEnv, err := buildMockK8sEnv(resolvedTools.Kubernetes, c.MockK8s)
	if err != nil {
		return nil, err
	}

	liveMode := strings.TrimSpace(opts.LiveEndpoint) != ""
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = resolvedModel.Primary
	}
	if model == "" && !liveMode && (len(c.ScriptedTurns) > 0 || len(pol.Spec.PreChecks) > 0) {
		model = "scripted-eval"
	}

	// Evaluate deterministic $0.00 preChecks before waking the LLM loop.
	var (
		preCheckPassed  *bool
		preCheckSummary string
		preCheckSuffix  string
	)
	if len(pol.Spec.PreChecks) > 0 {
		pcEval, pcInitErr := precheck.NewEvaluator(precheck.EvaluatorConfig{
			K8sClient:     k8sEnv.k8sClient,
			APIReader:     k8sEnv.k8sReader,
			DynamicClient: k8sEnv.dynClient,
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if pcInitErr != nil {
			return nil, fmt.Errorf("eval: init preCheck evaluator: %w", pcInitErr)
		}
		pcRes, pcErr := pcEval.EvaluatePolicy(ctx, pol)
		if pcErr != nil {
			return nil, fmt.Errorf("eval: evaluate preChecks: %w", pcErr)
		}
		passed := pcRes.Passed
		preCheckPassed = &passed
		preCheckSummary = pcRes.Summary
		if pcRes.Passed {
			outBytes, marshalErr := json.Marshal(map[string]any{
				"action":         "noop",
				"preCheckPassed": true,
				"summary":        pcRes.Summary,
			})
			if marshalErr != nil {
				outBytes = []byte(`{"action":"noop","preCheckPassed":true}`)
			}
			rep := &CaseReport{
				Name:                   c.Name,
				Description:            c.Description,
				PolicyName:             pol.Name,
				Model:                  model,
				LiveMode:               liveMode,
				Phase:                  faberv1alpha1.RunPhaseSucceeded,
				Action:                 "noop",
				Steps:                  0,
				CostUSD:                0,
				PreCheckPassed:         preCheckPassed,
				PreCheckShortCircuited: true,
				Output:                 outBytes,
				DurationMs:             nowFn().Sub(start).Milliseconds(),
			}
			evaluateAssertions(c.Assertions, rep, nil)
			return rep, nil
		}
		preCheckSuffix = formatEvalPreCheckEvidence(pcRes)
	}

	var corrReport *CorrelationReport
	if c.CorrelationEval != nil {
		var corrIncident *correlate.CorrelatedIncident
		corrReport, corrIncident, err = runCorrelationBurst(ctx, pol, c.CorrelationEval, nowFn)
		if err != nil {
			return nil, err
		}
		if corrIncident != nil {
			if attachErr := attachCorrelationToRun(runObj, corrIncident); attachErr != nil {
				return nil, attachErr
			}
		}
	}

	assembler := &gitopscontext.Assembler{
		K8sReader: k8sEnv.k8sReader,
	}
	assembled, err := assembler.Assemble(ctx, gitopscontext.AssembleRequest{
		Repository: repo,
		Policy:     pol,
		Run:        runObj,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: assemble context: %w", err)
	}
	if corrReport != nil {
		corrReport.ContextInPrompt = strings.Contains(assembled.UserMessage, "## Correlated Incident Context") &&
			strings.Contains(assembled.UserMessage, fmt.Sprintf("AbsorbedEvents: %d", corrReport.AbsorbedCount))
	}
	if preCheckSuffix != "" {
		assembled.UserMessage += preCheckSuffix
	}

	var tools []runner.Tool
	if k8sEnv.toolkit != nil {
		tools = append(tools, runner.ToolsFromK8s(k8sEnv.toolkit)...)
	}
	mcpTools, err := buildMockMCPTools(ctx, resolvedTools.MCP, c.MockMCP)
	if err != nil {
		return nil, err
	}
	tools = append(tools, mcpTools...)

	tier1Enabled := pol.Spec.Tools.Sandbox != nil && pol.Spec.Tools.Sandbox.Enabled
	var sandboxProvider runner.SandboxProvider
	if tier1Enabled {
		sandboxProvider = newOfflineSandboxProvider(c.MockRepo)
	}

	llmClient, liveMode, err := resolveLLMClient(c, resolvedModel, opts)
	if err != nil {
		if preCheckSummary != "" {
			return nil, fmt.Errorf("%w (preCheck did not short-circuit: %s)", err, preCheckSummary)
		}
		return nil, err
	}
	if model == "" {
		return nil, errors.New("eval: model is required on policy or --model flag")
	}

	var inputSchema []byte
	if pol.Spec.InputSchema != nil {
		inputSchema = pol.Spec.InputSchema.Raw
	}
	outputSchema, _ := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(pol)

	validationCommands := resolveValidationCommands(repo, pol)

	var (
		capturedDiff       *sandbox.DiffResult
		capturedValidation *sandbox.ValidationResult
		codeModeMu         sync.Mutex
		codeModeUsed       bool
		codeModeNested     int
		codeModeTools      []string
	)

	eventSink := runner.EventSinkFunc(func(_ context.Context, ev runner.Event) {
		codeModeMu.Lock()
		defer codeModeMu.Unlock()
		if ev.Type == "run.started" {
			if cm, ok := ev.Payload["codeMode"].(bool); ok && cm {
				codeModeUsed = true
			}
		}
		if ev.Type == "run.step" && ev.Payload["name"] == runner.ToolNameRunScript {
			codeModeUsed = true
			if metaMap, ok := ev.Payload["metadata"].(map[string]any); ok {
				switch n := metaMap["nestedToolCalls"].(type) {
				case int:
					codeModeNested += n
				case float64:
					codeModeNested += int(n)
				}
				switch inv := metaMap["toolsInvoked"].(type) {
				case []string:
					codeModeTools = append(codeModeTools, inv...)
				case []any:
					for _, item := range inv {
						if s, ok := item.(string); ok {
							codeModeTools = append(codeModeTools, s)
						}
					}
				}
			}
		}
	})

	engRunner := &runner.Runner{
		LLM:       llmClient,
		EventSink: eventSink,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	runRes, runErr := engRunner.Run(ctx, runner.RunRequest{
		RunID:           "eval-" + c.Name,
		PolicyName:      pol.Name,
		DedupeKey:       dedupeKey,
		Model:           model,
		FallbackModel:   resolvedModel.Fallback,
		MaxOutputTokens: int(resolvedModel.MaxOutputTokens),
		ReasoningEffort: resolvedModel.ReasoningEffort,
		RepoStandards:   assembled.RepoStandards,
		SystemPrompt:    assembled.SystemPrompt,
		UserMessage:     assembled.UserMessage,
		InputJSON:       inputRaw,
		InputSchema:     inputSchema,
		OutputSchema:    outputSchema,
		Limits:          limitsFromPolicy(resolvedLimits),
		CodeMode:        evalCodeModeConfig(pol.Spec.Tools.CodeMode),
		Tools:           tools,
		Sandbox:         sandboxProvider,
		BeforeSandboxClose: func(sbCtx context.Context, session runner.SandboxSession, _ *runner.RunResult) error {
			t1, ok := session.(sandbox.Tier1Session)
			if !ok {
				return nil
			}
			diffRes, diffErr := t1.ExtractDiff(sbCtx)
			if diffErr != nil {
				return diffErr
			}
			capturedDiff = diffRes
			if diffHasChanges(diffRes) && len(validationCommands) > 0 {
				valRes, valErr := t1.RunValidation(sbCtx, validationCommands)
				capturedValidation = valRes
				if valErr != nil {
					return valErr
				}
			}
			return nil
		},
	})

	codeModeMu.Lock()
	capturedCMUsed := codeModeUsed
	capturedCMNested := codeModeNested
	capturedCMTools := append([]string(nil), codeModeTools...)
	codeModeMu.Unlock()

	rep := &CaseReport{
		Name:                c.Name,
		Description:         c.Description,
		PolicyName:          pol.Name,
		Model:               model,
		LiveMode:            liveMode,
		Phase:               faberv1alpha1.RunPhaseSucceeded,
		PreCheckPassed:      preCheckPassed,
		CodeModeUsed:        capturedCMUsed,
		CodeModeNestedCalls: capturedCMNested,
		CodeModeNestedTools: capturedCMTools,
		Correlation:         corrReport,
	}

	if runRes != nil {
		if runRes.Model != "" {
			rep.Model = runRes.Model
		}
		rep.Steps = runRes.Steps
		rep.Usage = runRes.Usage
		rep.CostUSD = runRes.Usage.CostUSD
		if runRes.Usage.InputTokens > 0 {
			rep.CacheHitPct = float64(runRes.Usage.CachedTokens) / float64(runRes.Usage.InputTokens) * 100.0
		}
		rep.Output = runRes.Output
		rep.Action = extractOutputAction(runRes.Output)
	}

	if capturedDiff != nil {
		rep.DiffChanged = capturedDiff.ChangedFiles
		rep.DiffLines = capturedDiff.ChangedLines
	}

	var diffEval *gitopspolicy.EvalResult
	if runErr != nil {
		rep.Phase = faberv1alpha1.RunPhaseFailed
		rep.Error = runErr.Error()
	} else {
		matchedRules, routeErr := controller.EvaluateMatchingRoutes(celEval, pol, rep.Output)
		if routeErr != nil {
			rep.Phase = faberv1alpha1.RunPhaseFailed
			rep.Error = routeErr.Error()
		} else {
			for _, rule := range matchedRules {
				rep.MatchedRoutes = append(rep.MatchedRoutes, rule.Name)
			}
		}

		if rep.Phase != faberv1alpha1.RunPhaseFailed && diffHasChanges(capturedDiff) {
			evaluator := gitopspolicy.NewEvaluator(nil)
			diffEval = evaluator.Evaluate(gitopspolicy.EvalRequest{
				PolicyName: pol.Name,
				Repository: repo,
				Policy:     pol,
				Diff:       capturedDiff,
				Validation: capturedValidation,
			})
			allowed := diffEval.Allowed
			rep.DiffAllowed = &allowed
			rep.Violations = diffEval.Violations
			if !diffEval.Allowed {
				rep.Phase = faberv1alpha1.RunPhaseFailed
				rep.Error = diffEval.Err().Error()
			}
		}

		if rep.Phase != faberv1alpha1.RunPhaseFailed && len(actionProfiles) > 0 && len(matchedRules) > 0 {
			if actErr := executeEvalActionRoutes(ctx, pol, actionProfiles, matchedRules, rep, k8sEnv, c.ActionSimulation, nowFn); actErr != nil {
				rep.Phase = faberv1alpha1.RunPhaseFailed
				rep.Error = actErr.Error()
			}
		}
	}

	rep.DurationMs = nowFn().Sub(start).Milliseconds()
	evaluateAssertions(c.Assertions, rep, diffEval)
	return rep, nil
}

func resolveCasePolicy(c Case, opts RunOptions) (*faberv1alpha1.MaintenancePolicy, error) {
	if opts.Policy != nil {
		return opts.Policy.DeepCopy(), nil
	}
	if c.Policy != nil {
		pol := c.Policy.DeepCopy()
		if strings.TrimSpace(pol.Name) == "" {
			pol.Name = c.Name
		}
		return pol, nil
	}
	if strings.TrimSpace(c.PolicyPath) == "" {
		return nil, fmt.Errorf("eval: case %q has no policyPath, inline policy, or --policy override", c.Name)
	}
	resolved := ResolveRelativePath(c.SourceFile, c.PolicyPath)
	return LoadPolicy(resolved)
}

func resolveCaseActionProfiles(c Case, opts RunOptions) ([]*faberv1alpha1.ActionProfile, error) {
	var out []*faberv1alpha1.ActionProfile
	for _, ap := range opts.ActionProfiles {
		if ap != nil {
			out = append(out, ap.DeepCopy())
		}
	}
	if strings.TrimSpace(c.ActionProfilePath) != "" {
		resolved := ResolveRelativePath(c.SourceFile, c.ActionProfilePath)
		ap, err := LoadActionProfile(resolved)
		if err != nil {
			return nil, err
		}
		out = append(out, ap)
	}
	if c.ActionProfile != nil {
		out = append(out, &faberv1alpha1.ActionProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: "inline-action-profile",
			},
			Spec: *c.ActionProfile.DeepCopy(),
		})
	}
	return out, nil
}

func evalCodeModeConfig(cfg *faberv1alpha1.CodeModeToolConfig) *runner.CodeModeConfig {
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	out := runner.DefaultCodeModeConfig()
	out.Enabled = true
	if cfg.HideWrappedTools != nil {
		out.HideWrappedTools = *cfg.HideWrappedTools
	}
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

func formatEvalPreCheckEvidence(res precheck.Result) string {
	raw, err := json.Marshal(map[string]any{
		"summary":  res.Summary,
		"evidence": res.Evidence,
	})
	if err != nil {
		return ""
	}
	return "\n\nDeterministic pre-check anomaly evidence (cost $0.00):\n```json\n" + string(raw) + "\n```"
}

func executeEvalActionRoutes(
	ctx context.Context,
	pol *faberv1alpha1.MaintenancePolicy,
	profiles []*faberv1alpha1.ActionProfile,
	matchedRules []faberv1alpha1.RouteRule,
	rep *CaseReport,
	k8sEnv *mockK8sEnv,
	sim *ActionSimulationSpec,
	nowFn func() time.Time,
) error {
	var outputMap map[string]any
	if len(rep.Output) > 0 {
		if err := json.Unmarshal(rep.Output, &outputMap); err != nil {
			return fmt.Errorf("eval: decode run output for action routing: %w", err)
		}
	}
	if outputMap == nil {
		outputMap = map[string]any{}
	}

	k8sExec, err := action.NewK8sActionExecutor(action.K8sActionExecutorConfig{
		Clientset:   k8sEnv.clientset,
		RBACChecker: allowAllEvalRBACChecker{},
		Now:         nowFn,
	})
	if err != nil {
		return fmt.Errorf("eval: init k8s action executor: %w", err)
	}

	pollInterval := 10 * time.Millisecond
	if sim != nil && sim.PostCheckPollIntervalMs > 0 {
		pollInterval = time.Duration(sim.PostCheckPollIntervalMs) * time.Millisecond
	}
	pcRunner, err := action.NewPostCheckRunner(action.PostCheckRunnerConfig{
		Clientset:                      k8sEnv.clientset,
		AllowPrivateNetworksForTesting: true,
		PollInterval:                   pollInterval,
		Now:                            nowFn,
	})
	if err != nil {
		return fmt.Errorf("eval: init postCheck runner: %w", err)
	}

	for _, rule := range matchedRules {
		if !strings.EqualFold(string(rule.Action), string(faberv1alpha1.RouteActionK8sAction)) {
			continue
		}

		resolvedProfile, err := faberv1alpha1.ResolveActionProfile(profiles, pol, &rule)
		if err != nil {
			return fmt.Errorf("eval: resolve action profile for route %q: %w", rule.Name, err)
		}
		k8sReq, err := extractEvalK8sActionRequest(outputMap, pol.Namespace)
		if err != nil {
			return fmt.Errorf("eval: decode k8sAction for route %q: %w", rule.Name, err)
		}

		var summary string
		if s, ok := outputMap["summary"].(string); ok {
			summary = strings.TrimSpace(s)
		}

		var demoted bool
		router := action.NewRouter(action.RouterConfig{
			K8sExecutor: k8sExec,
			PostCheck:   pcRunner,
			OnDemote: func(_ context.Context, _ *action.PostCheckOutcome) error {
				demoted = true
				return nil
			},
			Now: nowFn,
		})

		dispReq := action.DispatchRequest{
			RouteName:       rule.Name,
			Action:          rule.Action,
			Target:          strings.TrimSpace(rule.Target),
			Summary:         summary,
			PolicyTrust:     pol.Spec.TrustMode,
			RouteTrust:      rule.TrustMode,
			Profile:         &resolvedProfile,
			ShadowMode:      pol.Spec.ShadowMode || resolvedProfile.ShadowMode,
			RequireApproval: rule.RequireApproval,
			K8sAction:       k8sReq,
		}

		dispRes, dispErr := router.Dispatch(ctx, dispReq)
		if dispRes != nil && dispRes.NeedsApproval {
			rep.HITLPaused = true
			verdictCopy := dispRes.TrustDecision.Verdict
			rep.TrustVerdict = &verdictCopy
			rep.ActionResults = append(rep.ActionResults, dispRes.Status)

			if sim != nil && sim.ApproveAfterWait {
				dispReq.HumanApproved = true
				dispRes, dispErr = router.Dispatch(ctx, dispReq)
			} else {
				rep.Phase = faberv1alpha1.RunPhaseWaitingApproval
				return nil
			}
		}

		if dispRes != nil {
			verdictCopy := dispRes.TrustDecision.Verdict
			rep.TrustVerdict = &verdictCopy
			rep.ActionResults = append(rep.ActionResults, dispRes.Status)
			if dispRes.PostCheckStatus != nil {
				rep.PostCheckResult = dispRes.PostCheckStatus
			}
			if demoted {
				var baseProfileTrust faberv1alpha1.TrustMode
				for _, p := range profiles {
					if p != nil && p.Spec.TrustMode.IsValid() {
						baseProfileTrust = p.Spec.TrustMode
					}
				}
				afterDemote := action.EvaluateTrustDecision(action.TrustInput{
					Now:            nowFn().UTC(),
					ProfileTrust:   baseProfileTrust,
					ProfileDemoted: true,
					Action:         rule.Action,
					K8sOperation:   k8sReq.Operation,
				})
				rep.PostDemotionTrustMode = afterDemote.EffectiveMode
			}
			if dispRes.PostCheck != nil && !dispRes.PostCheck.Passed && dispErr == nil {
				dispErr = fmt.Errorf("postCheck failed: %s", dispRes.PostCheck.Message)
			}
		}
		if dispErr != nil {
			return fmt.Errorf("route %q (%s): %w", rule.Name, rule.Action, dispErr)
		}
	}
	return nil
}

func extractEvalK8sActionRequest(outputMap map[string]any, defaultNamespace string) (*action.K8sActionRequest, error) {
	source := outputMap
	if nested, ok := outputMap["k8sAction"].(map[string]any); ok && nested != nil {
		source = nested
	}
	encoded, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	var req action.K8sActionRequest
	if err := json.Unmarshal(encoded, &req); err != nil {
		return nil, err
	}
	for i := range req.Targets {
		if strings.TrimSpace(req.Targets[i].Namespace) == "" && !strings.EqualFold(strings.TrimSpace(req.Targets[i].Kind), "Node") {
			req.Targets[i].Namespace = defaultNamespace
		}
	}
	return &req, nil
}

func resolveCaseRepository(c Case, opts RunOptions) (*faberv1alpha1.GitOpsRepository, error) {
	if opts.Repository != nil {
		return opts.Repository.DeepCopy(), nil
	}
	if strings.TrimSpace(c.RepositoryPath) == "" {
		return nil, nil
	}
	resolved := ResolveRelativePath(c.SourceFile, c.RepositoryPath)
	return LoadRepository(resolved)
}

func resolveCaseProfiles(
	c Case,
	opts RunOptions,
	repo *faberv1alpha1.GitOpsRepository,
	pol *faberv1alpha1.MaintenancePolicy,
) (faberv1alpha1.ResolvedModel, faberv1alpha1.RunLimits, faberv1alpha1.ResolvedTools, error) {
	var searchDirs []string
	if strings.TrimSpace(c.RepositoryPath) != "" {
		searchDirs = append(searchDirs, filepath.Dir(ResolveRelativePath(c.SourceFile, c.RepositoryPath)))
	}
	if strings.TrimSpace(c.PolicyPath) != "" {
		searchDirs = append(searchDirs, filepath.Dir(ResolveRelativePath(c.SourceFile, c.PolicyPath)))
	}
	modelProfiles, toolProfiles := discoverSiblingProfiles(searchDirs...)
	for _, mp := range opts.ModelProfiles {
		if mp != nil && mp.Name != "" {
			modelProfiles[mp.Name] = mp
		}
	}
	for _, tp := range opts.ToolProfiles {
		if tp != nil && tp.Name != "" {
			toolProfiles[tp.Name] = tp
		}
	}

	var mp *faberv1alpha1.ModelProfile
	if mpName := faberv1alpha1.EffectiveModelProfileName(repo, pol); mpName != "" {
		mp = modelProfiles[mpName]
	}

	var resolvedModel faberv1alpha1.ResolvedModel
	if rm, err := faberv1alpha1.ResolveModel(pol, mp); err == nil {
		resolvedModel = rm
	} else {
		// Offline scripted evals may omit endpointRef when overriding --model.
		resolvedModel = faberv1alpha1.ResolvedModel{
			Primary:         strings.TrimSpace(pol.Spec.Model.Primary),
			Fallback:        strings.TrimSpace(pol.Spec.Model.Fallback),
			Verifier:        strings.TrimSpace(pol.Spec.Model.Verifier),
			ReasoningEffort: strings.TrimSpace(pol.Spec.Model.ReasoningEffort),
			MaxOutputTokens: pol.Spec.Model.MaxOutputTokens,
		}
		if mp != nil {
			resolvedModel.ProfileName = mp.Name
			resolvedModel.Endpoint = mp.Spec.Endpoint
			if resolvedModel.Primary == "" {
				resolvedModel.Primary = strings.TrimSpace(mp.Spec.Primary)
			}
			if resolvedModel.Fallback == "" {
				resolvedModel.Fallback = strings.TrimSpace(mp.Spec.Fallback)
			}
			if resolvedModel.Verifier == "" && !pol.Spec.Model.DisableVerifier {
				resolvedModel.Verifier = strings.TrimSpace(mp.Spec.Verifier)
			}
			if resolvedModel.ReasoningEffort == "" {
				resolvedModel.ReasoningEffort = strings.TrimSpace(mp.Spec.ReasoningEffort)
			}
			if resolvedModel.MaxOutputTokens <= 0 {
				resolvedModel.MaxOutputTokens = mp.Spec.MaxOutputTokens
			}
		}
		if pol.Spec.Model.EndpointRef != nil {
			resolvedModel.Endpoint = *pol.Spec.Model.EndpointRef
		}
		if resolvedModel.MaxOutputTokens <= 0 {
			resolvedModel.MaxOutputTokens = faberv1alpha1.DefaultMaxOutputTokens
		}
	}

	resolvedLimits := faberv1alpha1.ResolveLimits(pol, mp)

	tpNames := faberv1alpha1.EffectiveToolProfileNames(repo, pol)
	tps := make([]*faberv1alpha1.ToolProfile, 0, len(tpNames))
	for _, name := range tpNames {
		if tp, ok := toolProfiles[name]; ok {
			tps = append(tps, tp)
		}
	}
	resolvedTools, err := faberv1alpha1.ResolveTools(tps, pol.Spec.Tools)
	if err != nil {
		return faberv1alpha1.ResolvedModel{}, faberv1alpha1.RunLimits{}, faberv1alpha1.ResolvedTools{}, fmt.Errorf("eval: resolve tools: %w", err)
	}
	return resolvedModel, resolvedLimits, resolvedTools, nil
}

func resolveLLMClient(c Case, resolvedModel faberv1alpha1.ResolvedModel, opts RunOptions) (llm.Client, bool, error) {
	if opts.LLMClient != nil {
		return opts.LLMClient, strings.TrimSpace(opts.LiveEndpoint) != "", nil
	}
	if strings.TrimSpace(opts.LiveEndpoint) != "" {
		if strings.TrimSpace(opts.APIKey) == "" {
			return nil, true, errors.New("eval: live endpoint requires an API key via environment variable")
		}
		proto := opts.Protocol
		if proto == "" && resolvedModel.Endpoint.Protocol != "" {
			proto = llm.Protocol(resolvedModel.Endpoint.Protocol)
		}
		if proto == "" {
			proto = llm.ProtocolOpenAI
		}
		client, err := llm.NewClient(llm.ClientConfig{
			Protocol: proto,
			BaseURL:  strings.TrimSpace(opts.LiveEndpoint),
			APIKey:   opts.APIKey,
			Pricing:  opts.Pricing,
		})
		if err != nil {
			return nil, true, fmt.Errorf("eval: create live LLM client: %w", err)
		}
		return client, true, nil
	}
	if len(c.ScriptedTurns) == 0 {
		return nil, false, fmt.Errorf("eval: case %q has no scriptedTurns and --live-endpoint is not set", c.Name)
	}
	return newScriptedLLMClient(c.ScriptedTurns, opts.Pricing), false, nil
}

func normalizeInputJSON(raw json.RawMessage) []byte {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []byte("{}")
	}
	return []byte(trimmed)
}

func limitsFromPolicy(limits faberv1alpha1.RunLimits) governor.LimitsSpec {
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

func resolveValidationCommands(repo *faberv1alpha1.GitOpsRepository, pol *faberv1alpha1.MaintenancePolicy) []string {
	return controller.ResolveValidationCommands(repo, pol)
}

func diffHasChanges(d *sandbox.DiffResult) bool {
	if d == nil {
		return false
	}
	return len(d.Additions) > 0 || len(d.Deletions) > 0 || len(d.Symlinks) > 0
}

func extractOutputAction(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	if s, ok := m["action"].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func evaluateAssertions(want CaseAssertions, rep *CaseReport, diffEval *gitopspolicy.EvalResult) {
	add := func(name string, passed bool, msg string) {
		rep.Assertions = append(rep.Assertions, AssertionResult{
			Name:    name,
			Passed:  passed,
			Message: msg,
		})
		if passed {
			rep.AssertionsPass++
		} else {
			rep.AssertionsFail++
		}
	}

	if strings.TrimSpace(want.ExpectedPhase) != "" {
		ok := strings.EqualFold(string(rep.Phase), strings.TrimSpace(want.ExpectedPhase))
		msg := fmt.Sprintf("phase=%s", rep.Phase)
		if !ok {
			msg = fmt.Sprintf("got phase %q, want %q (error=%q)", rep.Phase, want.ExpectedPhase, rep.Error)
		}
		add("expectedPhase", ok, msg)
	}

	if strings.TrimSpace(want.ExpectedAction) != "" {
		ok := rep.Action == strings.TrimSpace(want.ExpectedAction)
		msg := fmt.Sprintf("action=%s", rep.Action)
		if !ok {
			msg = fmt.Sprintf("got action %q, want %q", rep.Action, want.ExpectedAction)
		}
		add("expectedAction", ok, msg)
	}

	var outputMap map[string]any
	if len(rep.Output) > 0 {
		if err := json.Unmarshal(rep.Output, &outputMap); err != nil {
			outputMap = nil
		}
	}

	if len(want.ExpectedOutputFields) > 0 {
		keys := sortedMapKeys(want.ExpectedOutputFields)
		for _, k := range keys {
			expectedVal := want.ExpectedOutputFields[k]
			actualVal, exists := outputMap[k]
			ok := exists && jsonValuesEqual(actualVal, expectedVal)
			msg := fmt.Sprintf("output.%s=%v", k, actualVal)
			if !ok {
				msg = fmt.Sprintf("output.%s got %v (present=%t), want %v", k, actualVal, exists, expectedVal)
			}
			add("output."+k, ok, msg)
		}
	}

	if len(want.ExpectedOutputContains) > 0 {
		keys := sortedStringMapKeys(want.ExpectedOutputContains)
		for _, k := range keys {
			needle := want.ExpectedOutputContains[k]
			actualVal, exists := outputMap[k]
			actualStr, isStr := actualVal.(string)
			ok := exists && isStr && strings.Contains(strings.ToLower(actualStr), strings.ToLower(needle))
			msg := fmt.Sprintf("output.%s contains %q", k, needle)
			if !ok {
				msg = fmt.Sprintf("output.%s=%v does not contain %q", k, actualVal, needle)
			}
			add("outputContains."+k, ok, msg)
		}
	}

	if want.ExpectDiffAllowed != nil {
		wantAllowed := *want.ExpectDiffAllowed
		if diffEval == nil {
			add("expectDiffAllowed", false, fmt.Sprintf("no diff was evaluated, want diffAllowed=%t", wantAllowed))
		} else {
			ok := diffEval.Allowed == wantAllowed
			msg := fmt.Sprintf("diffAllowed=%t", diffEval.Allowed)
			if !ok {
				msg = fmt.Sprintf("got diffAllowed=%t, want %t (violations=%v)", diffEval.Allowed, wantAllowed, diffEval.Violations)
			}
			add("expectDiffAllowed", ok, msg)
		}
	}

	if strings.TrimSpace(want.ExpectDenialReason) != "" {
		wantReason := strings.TrimSpace(want.ExpectDenialReason)
		matched := false
		var reasons []string
		if diffEval != nil && !diffEval.Allowed {
			for _, v := range diffEval.Violations {
				reasons = append(reasons, string(v.Reason))
				if string(v.Reason) == wantReason {
					matched = true
				}
			}
		}
		msg := fmt.Sprintf("denialReason=%s", wantReason)
		if !matched {
			msg = fmt.Sprintf("got denial reasons %v, want %q", reasons, wantReason)
		}
		add("expectDenialReason", matched, msg)
	}

	if want.ExpectZeroDiff != nil && *want.ExpectZeroDiff {
		ok := rep.DiffChanged == 0 && rep.DiffLines == 0
		msg := fmt.Sprintf("changedFiles=%d", rep.DiffChanged)
		if !ok {
			msg = fmt.Sprintf("got %d changed file(s) and %d changed line(s), want 0", rep.DiffChanged, rep.DiffLines)
		}
		add("expectZeroDiff", ok, msg)
	}

	if len(want.ExpectedRoutes) > 0 {
		for _, wantRoute := range want.ExpectedRoutes {
			found := false
			for _, got := range rep.MatchedRoutes {
				if got == wantRoute {
					found = true
					break
				}
			}
			msg := fmt.Sprintf("route=%s matched", wantRoute)
			if !found {
				msg = fmt.Sprintf("expected route %q not in matched routes %v", wantRoute, rep.MatchedRoutes)
			}
			add("route."+wantRoute, found, msg)
		}
	}

	if want.MaxSteps > 0 {
		ok := rep.Steps <= want.MaxSteps
		msg := fmt.Sprintf("steps=%d/%d", rep.Steps, want.MaxSteps)
		if !ok {
			msg = fmt.Sprintf("steps %d exceeded maxSteps %d", rep.Steps, want.MaxSteps)
		}
		add("maxSteps", ok, msg)
	}

	if want.ExpectedSteps != nil {
		ok := rep.Steps == *want.ExpectedSteps
		msg := fmt.Sprintf("steps=%d", rep.Steps)
		if !ok {
			msg = fmt.Sprintf("got steps=%d, want %d", rep.Steps, *want.ExpectedSteps)
		}
		add("expectedSteps", ok, msg)
	}

	if want.MaxCostUSD > 0 {
		ok := rep.CostUSD <= want.MaxCostUSD
		msg := fmt.Sprintf("cost=$%.6f/$%.4f", rep.CostUSD, want.MaxCostUSD)
		if !ok {
			msg = fmt.Sprintf("cost $%.6f exceeded maxCostUsd $%.4f", rep.CostUSD, want.MaxCostUSD)
		}
		add("maxCostUsd", ok, msg)
	}

	if want.ExpectZeroCost != nil && *want.ExpectZeroCost {
		ok := rep.CostUSD == 0
		msg := fmt.Sprintf("cost=$%.6f", rep.CostUSD)
		if !ok {
			msg = fmt.Sprintf("got cost=$%.6f, want $0.000000", rep.CostUSD)
		}
		add("expectZeroCost", ok, msg)
	}

	if want.ExpectPreCheckPassed != nil {
		wantPassed := *want.ExpectPreCheckPassed
		if rep.PreCheckPassed == nil {
			add("expectPreCheckPassed", false, fmt.Sprintf("preCheck did not run, want passed=%t", wantPassed))
		} else {
			ok := *rep.PreCheckPassed == wantPassed
			msg := fmt.Sprintf("preCheckPassed=%t", *rep.PreCheckPassed)
			if !ok {
				msg = fmt.Sprintf("got preCheckPassed=%t, want %t", *rep.PreCheckPassed, wantPassed)
			}
			add("expectPreCheckPassed", ok, msg)
		}
	}

	if want.ExpectPreCheckShortCircuited != nil {
		wantSC := *want.ExpectPreCheckShortCircuited
		ok := rep.PreCheckShortCircuited == wantSC
		msg := fmt.Sprintf("preCheckShortCircuited=%t", rep.PreCheckShortCircuited)
		if !ok {
			msg = fmt.Sprintf("got preCheckShortCircuited=%t, want %t", rep.PreCheckShortCircuited, wantSC)
		}
		add("expectPreCheckShortCircuited", ok, msg)
	}

	if want.ExpectCodeModeUsed != nil {
		wantCM := *want.ExpectCodeModeUsed
		ok := rep.CodeModeUsed == wantCM
		msg := fmt.Sprintf("codeModeUsed=%t", rep.CodeModeUsed)
		if !ok {
			msg = fmt.Sprintf("got codeModeUsed=%t, want %t", rep.CodeModeUsed, wantCM)
		}
		add("expectCodeModeUsed", ok, msg)
	}

	if want.MinCodeModeNestedCalls > 0 {
		ok := rep.CodeModeNestedCalls >= want.MinCodeModeNestedCalls
		msg := fmt.Sprintf("codeModeNestedCalls=%d (>= %d)", rep.CodeModeNestedCalls, want.MinCodeModeNestedCalls)
		if !ok {
			msg = fmt.Sprintf("got codeModeNestedCalls=%d, want >= %d", rep.CodeModeNestedCalls, want.MinCodeModeNestedCalls)
		}
		add("minCodeModeNestedCalls", ok, msg)
	}

	if len(want.ExpectedCodeModeTools) > 0 {
		for _, wantTool := range want.ExpectedCodeModeTools {
			found := slices.Contains(rep.CodeModeNestedTools, wantTool)
			msg := fmt.Sprintf("codeModeTool=%s invoked", wantTool)
			if !found {
				msg = fmt.Sprintf("expected Code Mode nested tool %q not in %v", wantTool, rep.CodeModeNestedTools)
			}
			add("codeModeTool."+wantTool, found, msg)
		}
	}

	if want.ExpectHITLPaused != nil {
		wantPaused := *want.ExpectHITLPaused
		ok := rep.HITLPaused == wantPaused
		msg := fmt.Sprintf("hitlPaused=%t", rep.HITLPaused)
		if !ok {
			msg = fmt.Sprintf("got hitlPaused=%t, want %t", rep.HITLPaused, wantPaused)
		}
		add("expectHitlPaused", ok, msg)
	}

	if strings.TrimSpace(want.ExpectTrustEffectiveMode) != "" {
		wantMode := strings.TrimSpace(want.ExpectTrustEffectiveMode)
		gotMode := ""
		if rep.TrustVerdict != nil {
			gotMode = string(rep.TrustVerdict.EffectiveMode)
		}
		ok := strings.EqualFold(gotMode, wantMode)
		msg := fmt.Sprintf("trustEffectiveMode=%s", gotMode)
		if !ok {
			msg = fmt.Sprintf("got trustEffectiveMode=%q, want %q", gotMode, wantMode)
		}
		add("expectTrustEffectiveMode", ok, msg)
	}

	if want.ExpectPostCheckPassed != nil {
		wantPassed := *want.ExpectPostCheckPassed
		if rep.PostCheckResult == nil {
			add("expectPostCheckPassed", false, fmt.Sprintf("postCheck did not run, want passed=%t", wantPassed))
		} else {
			ok := rep.PostCheckResult.Passed == wantPassed
			msg := fmt.Sprintf("postCheckPassed=%t", rep.PostCheckResult.Passed)
			if !ok {
				msg = fmt.Sprintf("got postCheckPassed=%t, want %t", rep.PostCheckResult.Passed, wantPassed)
			}
			add("expectPostCheckPassed", ok, msg)
		}
	}

	if want.ExpectPostCheckRolledBack != nil {
		wantRB := *want.ExpectPostCheckRolledBack
		if rep.PostCheckResult == nil {
			add("expectPostCheckRolledBack", false, fmt.Sprintf("postCheck did not run, want rolledBack=%t", wantRB))
		} else {
			ok := rep.PostCheckResult.RolledBack == wantRB
			msg := fmt.Sprintf("postCheckRolledBack=%t", rep.PostCheckResult.RolledBack)
			if !ok {
				msg = fmt.Sprintf("got postCheckRolledBack=%t, want %t", rep.PostCheckResult.RolledBack, wantRB)
			}
			add("expectPostCheckRolledBack", ok, msg)
		}
	}

	if want.ExpectPostCheckDemoted != nil {
		wantDemoted := *want.ExpectPostCheckDemoted
		if rep.PostCheckResult == nil {
			add("expectPostCheckDemoted", false, fmt.Sprintf("postCheck did not run, want demoted=%t", wantDemoted))
		} else {
			ok := rep.PostCheckResult.Demoted == wantDemoted
			msg := fmt.Sprintf("postCheckDemoted=%t", rep.PostCheckResult.Demoted)
			if !ok {
				msg = fmt.Sprintf("got postCheckDemoted=%t, want %t", rep.PostCheckResult.Demoted, wantDemoted)
			}
			add("expectPostCheckDemoted", ok, msg)
		}
	}

	evaluateV150Assertions(want, rep, add)
	evaluateV160Assertions(want, rep, add)

	rep.Passed = rep.AssertionsFail == 0
	if len(rep.Assertions) == 0 {
		rep.Passed = rep.Phase == faberv1alpha1.RunPhaseSucceeded
	}
}

func jsonValuesEqual(a, b any) bool {
	na, errA := normalizeJSONValue(a)
	nb, errB := normalizeJSONValue(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	return reflect.DeepEqual(na, nb)
}

func normalizeJSONValue(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

func sortedStringMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
