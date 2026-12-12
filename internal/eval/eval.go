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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/action"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/correlate"
	"github.com/faberops/faber/internal/operator/effective"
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
		LiveMode:   isLiveMode(opts),
		Model:      strings.TrimSpace(opts.Model),
		Cases:      make([]CaseReport, len(cases)),
	}

	concurrency := opts.Concurrency
	if concurrency <= 1 || len(cases) <= 1 {
		for i, c := range cases {
			caseRep, err := RunCase(ctx, c, opts)
			if err != nil {
				return nil, fmt.Errorf("eval: case %q setup error: %w", c.Name, err)
			}
			report.Cases[i] = *caseRep
		}
	} else {
		if concurrency > len(cases) {
			concurrency = len(cases)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		sem := make(chan struct{}, concurrency)
		var (
			wg       sync.WaitGroup
			errMu    sync.Mutex
			firstErr error
		)
		for i, c := range cases {
			wg.Add(1)
			go func(idx int, tc Case) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-runCtx.Done():
					return
				}
				defer func() { <-sem }()

				caseRep, err := RunCase(runCtx, tc, opts)
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("eval: case %q setup error: %w", tc.Name, err)
						cancel()
					}
					errMu.Unlock()
					return
				}
				report.Cases[idx] = *caseRep
			}(i, c)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	var (
		totalInputTokens  int64
		totalCachedTokens int64
	)
	if opts.Trials > 1 {
		report.Trials = opts.Trials
	}
	for _, caseRep := range report.Cases {
		if caseRep.Passed {
			report.PassedCases++
		} else {
			report.FailedCases++
		}
		if opts.Trials > 1 {
			if caseRep.PassAll {
				report.PassAllCases++
			}
			if caseRep.PassAny {
				report.PassAnyCases++
			}
		}
		report.TotalSteps += caseRep.Steps
		report.TotalCostUSD += caseRep.CostUSD
		totalInputTokens += caseRep.Usage.InputTokens
		totalCachedTokens += caseRep.Usage.CachedTokens
	}
	if opts.Trials > 1 && report.TotalCases > 0 {
		report.PassAllRatePct = float64(report.PassAllCases) / float64(report.TotalCases) * 100.0
		report.PassAnyRatePct = float64(report.PassAnyCases) / float64(report.TotalCases) * 100.0
	}

	if totalInputTokens > 0 {
		report.AvgCacheHit = float64(totalCachedTokens) / float64(totalInputTokens) * 100.0
	}
	report.DurationMs = nowFn().Sub(suiteStart).Milliseconds()
	return report, nil
}

// RunCase executes a single eval case deterministically offline (or against an
// optional live LLM endpoint) and evaluates all configured assertions. When
// opts.Trials > 1, it executes every trial independently and aggregates pass^k
// (PassAll) and pass@k (PassAny) reliability metrics.
func RunCase(ctx context.Context, c Case, opts RunOptions) (*CaseReport, error) {
	trials := opts.Trials
	if trials <= 1 {
		return runSingleTrial(ctx, c, opts, 1, 1)
	}

	summaries := make([]TrialSummary, 0, trials)
	var (
		passedCount int
		totalSteps  int
		totalCost   float64
		totalDur    int64
		aggUsage    llm.Usage
		chosen      *CaseReport
	)
	for t := 1; t <= trials; t++ {
		tr, err := runSingleTrial(ctx, c, opts, t, trials)
		if err != nil {
			return nil, err
		}
		if tr.Passed {
			passedCount++
		}
		totalSteps += tr.Steps
		totalCost += tr.CostUSD
		totalDur += tr.DurationMs
		aggUsage.InputTokens += tr.Usage.InputTokens
		aggUsage.CachedTokens += tr.Usage.CachedTokens
		aggUsage.OutputTokens += tr.Usage.OutputTokens
		aggUsage.ReasoningTokens += tr.Usage.ReasoningTokens
		aggUsage.CostUSD += tr.Usage.CostUSD
		summaries = append(summaries, TrialSummary{
			Trial:            t,
			Passed:           tr.Passed,
			Phase:            tr.Phase,
			Action:           tr.Action,
			Steps:            tr.Steps,
			CostUSD:          tr.CostUSD,
			DurationMs:       tr.DurationMs,
			DiffChangedFiles: tr.DiffChanged,
			DiffAllowed:      tr.DiffAllowed,
			Error:            tr.Error,
			AssertionsPass:   tr.AssertionsPass,
			AssertionsFail:   tr.AssertionsFail,
		})
		// Prefer surfacing a failing trial's details when pass^k fails; otherwise keep the last trial.
		if !tr.Passed || chosen == nil || chosen.Passed {
			chosen = tr
		}
	}

	agg := *chosen
	agg.Steps = totalSteps
	agg.CostUSD = totalCost
	agg.DurationMs = totalDur
	agg.Usage = aggUsage
	if aggUsage.InputTokens > 0 {
		agg.CacheHitPct = float64(aggUsage.CachedTokens) / float64(aggUsage.InputTokens) * 100.0
	}
	agg.Trials = trials
	agg.TrialsPassed = passedCount
	agg.PassAll = passedCount == trials
	agg.PassAny = passedCount > 0
	agg.Passed = agg.PassAll
	agg.TrialResults = summaries
	return &agg, nil
}

func runSingleTrial(ctx context.Context, c Case, opts RunOptions, trialNum, totalTrials int) (*CaseReport, error) {
	if opts.CaseTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.CaseTimeout)
		defer cancel()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()

	if c.OwnershipACLEval != nil {
		return runOwnershipACLEvalCase(ctx, c, opts, nowFn, start)
	}
	if c.MultiClusterFleetEval != nil {
		return runMultiClusterFleetEvalCase(ctx, c, opts, nowFn, start)
	}

	pb, auto, connectors, err := resolveCaseResources(c, opts)
	if err != nil {
		return nil, err
	}
	if len(c.PreChecks) > 0 {
		pb.Spec.PreChecks = append([]faberv1beta1.PlaybookPreCheck(nil), c.PreChecks...)
	}

	repo, err := resolveCaseRepository(c, opts)
	if err != nil {
		return nil, err
	}

	tp := resolveCaseTrustPolicy(c, opts)

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		return nil, fmt.Errorf("eval: init CEL evaluator: %w", err)
	}

	inputRaw := normalizeInputJSON(c.Input)
	dedupeKey := strings.TrimSpace(c.DedupeKey)
	if dedupeKey == "" && auto.Spec.Overrides != nil && strings.TrimSpace(auto.Spec.Overrides.DedupeKey) != "" {
		var inputMap map[string]any
		if unmarshalErr := json.Unmarshal(inputRaw, &inputMap); unmarshalErr == nil {
			if computed, celErr := celEval.EvalDedupeKey(auto.Spec.Overrides.DedupeKey, inputMap); celErr == nil {
				dedupeKey = computed
			}
		}
	}

	triggerSource := strings.TrimSpace(c.TriggerSource)
	if triggerSource == "" {
		triggerSource = "eval"
	}

	runObj := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "eval-" + c.Name,
			Namespace: auto.Namespace,
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: triggerSource,
			DedupeKey:     dedupeKey,
			DryRun:        c.DryRun,
			Input:         &apiextensionsv1.JSON{Raw: inputRaw},
		},
	}

	var overrideNamespaces []string
	if auto.Spec.Overrides != nil {
		overrideNamespaces = auto.Spec.Overrides.Namespaces
	}
	var readScopes []faberv1beta1.K8sReadScope
	if pb.Spec.Requires != nil {
		readScopes = pb.Spec.Requires.K8sReadScopes
	}
	k8sScopes := convertReadScopes(readScopes, overrideNamespaces)
	k8sEnv, err := buildMockK8sEnv(k8sScopes, c.MockK8s)
	if err != nil {
		return nil, err
	}

	resolvedModel, resolvedLimits, modelProtocol := resolveModelAndLimits(pb, auto, connectors)

	liveMode := isLiveMode(opts)
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = resolvedModel.Primary
	}
	if model == "" && !liveMode && (len(c.ScriptedTurns) > 0 || len(pb.Spec.PreChecks) > 0) {
		model = "scripted-eval"
	}

	// Evaluate deterministic $0.00 preChecks before waking the LLM loop.
	var (
		preCheckPassed  *bool
		preCheckSummary string
		preCheckSuffix  string
	)
	if len(pb.Spec.PreChecks) > 0 {
		pcEval, pcInitErr := precheck.NewEvaluator(precheck.EvaluatorConfig{
			K8sClient:     k8sEnv.k8sClient,
			APIReader:     k8sEnv.k8sReader,
			DynamicClient: k8sEnv.dynClient,
			Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if pcInitErr != nil {
			return nil, fmt.Errorf("eval: init preCheck evaluator: %w", pcInitErr)
		}
		pcRes, pcErr := pcEval.EvaluatePlaybook(ctx, auto.Namespace, pb, auto.Spec.ConnectorRefs)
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
				PolicyName:             auto.Name,
				Model:                  model,
				LiveMode:               liveMode,
				Phase:                  faberv1beta1.RunPhaseSucceeded,
				Action:                 "noop",
				Steps:                  0,
				CostUSD:                0,
				PreCheckPassed:         preCheckPassed,
				PreCheckShortCircuited: true,
				Output:                 outBytes,
				DurationMs:             nowFn().Sub(start).Milliseconds(),
			}
			evaluateAssertions(c.Assertions, rep, nil, opts.IgnoreFixtureMaxSteps)
			if opts.TrajectorySink != nil {
				if writeErr := opts.TrajectorySink.WriteTrajectory(
					buildTrajectoryRecord(nowFn(), c, rep, string(modelProtocol), trialNum, totalTrials, nil, ""),
				); writeErr != nil {
					return nil, fmt.Errorf("eval: write trajectory: %w", writeErr)
				}
			}
			return rep, nil
		}
		preCheckSuffix = formatEvalPreCheckEvidence(pcRes)
	}

	var corrReport *CorrelationReport
	if c.CorrelationEval != nil {
		var corrIncident *correlate.CorrelatedIncident
		corrReport, corrIncident, err = runCorrelationBurst(ctx, auto, c.CorrelationEval, nowFn)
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
		Automation: auto,
		Playbook:   pb,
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
	mcpTools, err := buildMockMCPTools(ctx, connectors, c.MockMCP)
	if err != nil {
		return nil, err
	}
	tools = append(tools, mcpTools...)

	tier1Enabled := (pb.Spec.Requires != nil && pb.Spec.Requires.Validator != nil) || c.MockRepo != nil ||
		(repo != nil && repo.Spec.Validator != nil)
	var sandboxProvider runner.SandboxProvider
	if tier1Enabled {
		sandboxProvider = newOfflineSandboxProvider(c.MockRepo)
	}

	llmClient, liveMode, err := resolveLLMClient(c, modelProtocol, opts)
	if err != nil {
		if preCheckSummary != "" {
			return nil, fmt.Errorf("%w (preCheck did not short-circuit: %s)", err, preCheckSummary)
		}
		return nil, err
	}
	var recorder *recordingLLMClient
	if opts.TrajectorySink != nil {
		recorder = newRecordingLLMClient(llmClient)
		llmClient = recorder
	}
	if model == "" {
		return nil, errors.New("eval: model is required on automation/connector or --model flag")
	}

	var inputSchema []byte
	if pb.Spec.InputSchema != nil {
		inputSchema = pb.Spec.InputSchema.Raw
	}
	var outputSchema []byte
	if pb.Spec.OutputSchema != nil {
		outputSchema = pb.Spec.OutputSchema.Raw
	}

	validationCommands := controller.ResolveValidationCommands(repo, pb)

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
		PolicyName:      auto.Name,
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
		CodeMode:        evalCodeModeConfig(c.CodeMode),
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
		PolicyName:          auto.Name,
		Model:               model,
		LiveMode:            liveMode,
		Phase:               faberv1beta1.RunPhaseSucceeded,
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
		rep.Phase = faberv1beta1.RunPhaseFailed
		rep.Error = runErr.Error()
	} else {
		matchedRoutes, routeErr := controller.EvaluateMatchingRoutes(celEval, pb, rep.Output)
		if routeErr != nil {
			rep.Phase = faberv1beta1.RunPhaseFailed
			rep.Error = routeErr.Error()
		} else {
			for _, mr := range matchedRoutes {
				rep.MatchedRoutes = append(rep.MatchedRoutes, mr.Route.Name)
			}
		}

		if rep.Phase != faberv1beta1.RunPhaseFailed && diffHasChanges(capturedDiff) {
			var blastRadius *faberv1beta1.BlastRadius
			for _, mr := range matchedRoutes {
				if mr.Action.BlastRadius != nil && (mr.Action.Kind == faberv1beta1.ActionKindOpenPR || mr.Action.Kind == faberv1beta1.ActionKindPushToPR) {
					blastRadius = mr.Action.BlastRadius
					break
				}
			}
			if blastRadius == nil {
				blastRadius = gitopspolicy.BlastRadiusForActions(pb.Spec.Actions)
			}
			evaluator := gitopspolicy.NewEvaluator(nil)
			diffEval = evaluator.Evaluate(gitopspolicy.EvalRequest{
				PolicyName:  auto.Name,
				Repository:  repo,
				Automation:  auto,
				BlastRadius: blastRadius,
				Diff:        capturedDiff,
				Validation:  capturedValidation,
			})
			allowed := diffEval.Allowed
			rep.DiffAllowed = &allowed
			rep.Violations = diffEval.Violations
			if !diffEval.Allowed {
				rep.Phase = faberv1beta1.RunPhaseFailed
				rep.Error = diffEval.Err().Error()
			}
		}

		if rep.Phase != faberv1beta1.RunPhaseFailed && len(matchedRoutes) > 0 {
			if actErr := executeEvalActionRoutes(ctx, pb, auto, tp, connectors, matchedRoutes, rep, k8sEnv, c.ActionSimulation, nowFn); actErr != nil {
				rep.Phase = faberv1beta1.RunPhaseFailed
				rep.Error = actErr.Error()
			}
		}
	}

	rep.DurationMs = nowFn().Sub(start).Milliseconds()
	evaluateAssertions(c.Assertions, rep, diffEval, opts.IgnoreFixtureMaxSteps)
	if opts.TrajectorySink != nil {
		unifiedDiff := ""
		if capturedDiff != nil {
			unifiedDiff = capturedDiff.UnifiedDiff
		}
		if writeErr := opts.TrajectorySink.WriteTrajectory(
			buildTrajectoryRecord(nowFn(), c, rep, string(modelProtocol), trialNum, totalTrials, recorder, unifiedDiff),
		); writeErr != nil {
			return nil, fmt.Errorf("eval: write trajectory: %w", writeErr)
		}
	}
	return rep, nil
}

type evalResolvedModel struct {
	Primary         string
	Fallback        string
	Verifier        string
	ReasoningEffort string
	MaxOutputTokens int32
}

func resolveCaseResources(
	c Case,
	opts RunOptions,
) (*faberv1beta1.Playbook, *faberv1beta1.Automation, []*faberv1beta1.Connector, error) {
	var (
		pb   *faberv1beta1.Playbook
		auto *faberv1beta1.Automation
	)

	var searchDirs []string
	if strings.TrimSpace(c.RepositoryPath) != "" {
		searchDirs = append(searchDirs, filepath.Dir(ResolveRelativePath(c.SourceFile, c.RepositoryPath)))
	}
	if strings.TrimSpace(c.PlaybookPath) != "" {
		searchDirs = append(searchDirs, filepath.Dir(ResolveRelativePath(c.SourceFile, c.PlaybookPath)))
	}
	if strings.TrimSpace(c.PolicyPath) != "" {
		searchDirs = append(searchDirs, filepath.Dir(ResolveRelativePath(c.SourceFile, c.PolicyPath)))
	}
	siblingConnectors, siblingPlaybooks := discoverSiblingResources(searchDirs...)

	manifestPath := strings.TrimSpace(c.PlaybookPath)
	if manifestPath == "" {
		manifestPath = strings.TrimSpace(c.PolicyPath)
	}
	if manifestPath != "" {
		resolved := ResolveRelativePath(c.SourceFile, manifestPath)
		loadedPB, loadedAuto, err := LoadPlaybookAndAutomation(resolved)
		if err != nil {
			return nil, nil, nil, err
		}
		pb = loadedPB
		auto = loadedAuto
	}

	if c.Playbook != nil {
		pb = c.Playbook.DeepCopy()
	}
	if c.Automation != nil {
		auto = c.Automation.DeepCopy()
	}
	if opts.Playbook != nil {
		pb = opts.Playbook.DeepCopy()
	}
	if opts.Automation != nil {
		auto = opts.Automation.DeepCopy()
	}

	if pb == nil && auto != nil && auto.Spec.PlaybookRef != nil {
		if siblingPB, ok := siblingPlaybooks[strings.TrimSpace(auto.Spec.PlaybookRef.Name)]; ok {
			pb = siblingPB.DeepCopy()
		}
	}
	if pb == nil {
		return nil, nil, nil, fmt.Errorf("eval: case %q has no playbookPath, policyPath, inline playbook, or --playbook override", c.Name)
	}
	if strings.TrimSpace(pb.Name) == "" {
		pb.Name = c.Name
	}
	if strings.TrimSpace(pb.Namespace) == "" {
		pb.Namespace = "faber"
	}

	if auto == nil {
		auto = &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pb.Name,
				Namespace: pb.Namespace,
			},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
				Trust:       faberv1beta1.TrustLevelHITL,
			},
		}
	}
	if strings.TrimSpace(auto.Name) == "" {
		auto.Name = pb.Name
	}
	if strings.TrimSpace(auto.Namespace) == "" {
		auto.Namespace = pb.Namespace
	}

	connMap := make(map[string]*faberv1beta1.Connector, len(siblingConnectors)+len(c.Connectors)+len(opts.Connectors))
	for name, conn := range siblingConnectors {
		connMap[name] = conn.DeepCopy()
	}
	for i := range c.Connectors {
		cp := c.Connectors[i].DeepCopy()
		if cp.Name != "" {
			connMap[cp.Name] = cp
		}
	}
	for _, conn := range opts.Connectors {
		if conn != nil && conn.Name != "" {
			connMap[conn.Name] = conn.DeepCopy()
		}
	}
	connectors := make([]*faberv1beta1.Connector, 0, len(connMap))
	names := make([]string, 0, len(connMap))
	for name := range connMap {
		names = append(names, name)
	}
	sortStrings(names)
	for _, name := range names {
		connectors = append(connectors, connMap[name])
	}
	return pb, auto, connectors, nil
}

func resolveCaseTrustPolicy(c Case, opts RunOptions) *faberv1beta1.TrustPolicy {
	if opts.TrustPolicy != nil {
		return opts.TrustPolicy.DeepCopy()
	}
	if c.TrustPolicy != nil {
		return c.TrustPolicy.DeepCopy()
	}
	return nil
}

func resolveModelAndLimits(
	pb *faberv1beta1.Playbook,
	auto *faberv1beta1.Automation,
	connectors []*faberv1beta1.Connector,
) (evalResolvedModel, faberv1beta1.RunLimits, llm.Protocol) {
	var (
		model evalResolvedModel
		proto llm.Protocol
	)

	var llmConn *faberv1beta1.Connector
	if auto != nil && auto.Spec.Overrides != nil && auto.Spec.Overrides.ModelConnectorRef != nil {
		refName := strings.TrimSpace(auto.Spec.Overrides.ModelConnectorRef.Name)
		for _, conn := range connectors {
			if conn != nil && conn.Name == refName {
				llmConn = conn
				break
			}
		}
	}
	if llmConn == nil {
		for _, conn := range connectors {
			if conn != nil && conn.Spec.Type == faberv1beta1.ConnectorTypeLLM && conn.Spec.Default {
				llmConn = conn
				break
			}
		}
	}
	if llmConn == nil {
		for _, conn := range connectors {
			if conn != nil && conn.Spec.Type == faberv1beta1.ConnectorTypeLLM {
				llmConn = conn
				break
			}
		}
	}
	if llmConn != nil && llmConn.Spec.Config != nil {
		if p := strings.TrimSpace(llmConn.Spec.Config["model"]); p != "" {
			model.Primary = p
		}
		if f := strings.TrimSpace(llmConn.Spec.Config["fallbackModel"]); f != "" {
			model.Fallback = f
		}
		if v := strings.TrimSpace(llmConn.Spec.Config["verifierModel"]); v != "" {
			model.Verifier = v
		}
		if r := strings.TrimSpace(llmConn.Spec.Config["reasoningEffort"]); r != "" {
			model.ReasoningEffort = r
		}
		if rawProto := strings.TrimSpace(llmConn.Spec.Config["protocol"]); rawProto != "" {
			proto = llm.Protocol(rawProto)
		}
	}
	if auto != nil && auto.Spec.Overrides != nil {
		ov := auto.Spec.Overrides
		if strings.TrimSpace(ov.Model) != "" {
			model.Primary = strings.TrimSpace(ov.Model)
		}
		if strings.TrimSpace(ov.FallbackModel) != "" {
			model.Fallback = strings.TrimSpace(ov.FallbackModel)
		}
		if strings.TrimSpace(ov.VerifierModel) != "" {
			model.Verifier = strings.TrimSpace(ov.VerifierModel)
		}
		if strings.TrimSpace(ov.ReasoningEffort) != "" {
			model.ReasoningEffort = strings.TrimSpace(ov.ReasoningEffort)
		}
		if ov.MaxOutputTokens > 0 {
			model.MaxOutputTokens = ov.MaxOutputTokens
		}
	}
	if model.MaxOutputTokens <= 0 {
		model.MaxOutputTokens = 4096
	}

	var limits faberv1beta1.RunLimits
	if pb != nil && pb.Spec.Limits != nil {
		limits = *pb.Spec.Limits.DeepCopy()
	}
	if auto != nil && auto.Spec.Overrides != nil && auto.Spec.Overrides.Limits != nil {
		ov := auto.Spec.Overrides.Limits
		if ov.MaxSteps > 0 {
			limits.MaxSteps = ov.MaxSteps
		}
		if ov.MaxInputTokens > 0 {
			limits.MaxInputTokens = ov.MaxInputTokens
		}
		if ov.MaxOutputTokens > 0 {
			limits.MaxOutputTokens = ov.MaxOutputTokens
		}
		if ov.MaxCostUSD != "" {
			limits.MaxCostUSD = ov.MaxCostUSD
		}
		if ov.Timeout != nil && ov.Timeout.Duration > 0 {
			cp := *ov.Timeout
			limits.Timeout = &cp
		}
		if ov.ToolOutputBytes > 0 {
			limits.ToolOutputBytes = ov.ToolOutputBytes
		}
	}
	return model, limits, proto
}

func evalCodeModeConfig(cfg *CodeModeConfig) *runner.CodeModeConfig {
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
	pb *faberv1beta1.Playbook,
	auto *faberv1beta1.Automation,
	tp *faberv1beta1.TrustPolicy,
	connectors []*faberv1beta1.Connector,
	matchedRoutes []controller.MatchedPlaybookRoute,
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

	for _, mr := range matchedRoutes {
		if mr.Action.Kind != faberv1beta1.ActionKindK8sAction {
			continue
		}

		k8sReq, err := extractEvalK8sActionRequest(outputMap, auto.Namespace)
		if err != nil {
			return fmt.Errorf("eval: decode k8sAction for route %q: %w", mr.Route.Name, err)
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

		actCopy := mr.Action
		k8sPolicy := action.K8sActionPolicyFromPlaybookAction(&actCopy)
		postCfg := buildEvalPostCheckConfig(pb, &actCopy, connectors)

		earnedLevel := resolveEvalEarnedTrust(auto, actCopy.Name)

		zeroExit := int32(0)
		secretPass := true
		evIn := effective.EvidenceInput{
			InputsDigest:      "sha256:eval-inputs",
			ModelDigest:       "sha256:eval-model",
			SandboxClass:      "eval-offline",
			ValidatorCommand:  "eval-offline",
			ValidatorExitCode: 0,
			DryRunRequired:    true,
			DryRunPassed:      false,
			SecretScanPassed:  true,
		}
		ts := metav1.NewTime(nowFn().UTC())
		evStatus := &faberv1beta1.EvidenceStatus{
			VerdictDigest:     effective.ComputeVerdictDigest(evIn),
			InputsDigest:      evIn.InputsDigest,
			ModelDigest:       evIn.ModelDigest,
			SandboxClass:      evIn.SandboxClass,
			ValidatorCommand:  evIn.ValidatorCommand,
			ValidatorExitCode: &zeroExit,
			SecretScanPassed:  &secretPass,
			RecordedAt:        &ts,
		}

		var workloadName, workloadNS string
		if len(k8sReq.Targets) > 0 {
			workloadName = k8sReq.Targets[0].Name
			workloadNS = k8sReq.Targets[0].Namespace
		}

		dispReq := action.DispatchRequest{
			ActionName:        actCopy.Name,
			Action:            &actCopy,
			ActionKind:        actCopy.Kind,
			Target:            strings.TrimSpace(mr.Route.Target),
			Summary:           summary,
			RequestedTrust:    auto.Spec.Trust,
			PlaybookVerified:  true,
			TrustPolicy:       tp,
			EarnedTrust:       earnedLevel,
			DryRun:            false,
			Workload:          workloadName,
			WorkloadNamespace: workloadNS,
			Evidence:          evStatus,
			EvidenceInput:     &evIn,
			K8sPolicy:         k8sPolicy,
			PostCheck:         postCfg,
			K8sAction:         k8sReq,
		}

		dispRes, dispErr := router.Dispatch(ctx, dispReq)
		if dispRes != nil && dispRes.NeedsApproval {
			rep.HITLPaused = true
			verdictCopy := dispRes.TrustDecision.Status
			rep.TrustVerdict = &verdictCopy
			rep.ActionResults = append(rep.ActionResults, dispRes.Status)

			if sim != nil && sim.ApproveAfterWait {
				dispReq.HumanApproved = true
				dispRes, dispErr = router.Dispatch(ctx, dispReq)
			} else {
				rep.Phase = faberv1beta1.RunPhaseWaitingApproval
				return nil
			}
		}

		if dispRes != nil {
			verdictCopy := dispRes.TrustDecision.Status
			rep.TrustVerdict = &verdictCopy
			rep.ActionResults = append(rep.ActionResults, dispRes.Status)
			if dispRes.Verification != nil {
				rep.Verification = dispRes.Verification
			}
			if dispRes.PostCheck != nil {
				rep.PostCheckRolledBack = dispRes.PostCheck.RolledBack
				rep.PostCheckDemoted = dispRes.PostCheck.DemotedToHITL || demoted
			}
			if demoted {
				rep.PostCheckDemoted = true
				afterDemote := action.EvaluateTrustDecision(action.TrustInput{
					Now:               nowFn().UTC(),
					Requested:         auto.Spec.Trust,
					PlaybookCeiling:   actCopy.Ceiling,
					PlaybookVerified:  true,
					TrustPolicy:       tp,
					EarnedLevel:       faberv1beta1.TrustLevelHITL,
					ActionKind:        actCopy.Kind,
					K8sOperations:     []faberv1beta1.K8sActionOperation{k8sReq.Operation},
					Workload:          workloadName,
					WorkloadNamespace: workloadNS,
				})
				rep.PostDemotionTrustMode = afterDemote.Formula.Effective
			}
			if dispRes.PostCheck != nil && !dispRes.PostCheck.Passed && dispErr == nil {
				dispErr = fmt.Errorf("postCheck failed: %s", dispRes.PostCheck.Message)
			}
		}
		if dispErr != nil {
			return fmt.Errorf("route %q (%s): %w", mr.Route.Name, actCopy.Kind, dispErr)
		}
	}
	return nil
}

func resolveEvalEarnedTrust(auto *faberv1beta1.Automation, actionName string) faberv1beta1.TrustLevel {
	if auto != nil {
		for _, ts := range auto.Status.Trust {
			if strings.EqualFold(strings.TrimSpace(ts.Action), strings.TrimSpace(actionName)) && ts.Earned.IsValid() {
				return ts.Earned
			}
		}
		if auto.Spec.Trust.IsValid() {
			return auto.Spec.Trust
		}
	}
	return faberv1beta1.TrustLevelHITL
}

func buildEvalPostCheckConfig(
	pb *faberv1beta1.Playbook,
	act *faberv1beta1.PlaybookAction,
	connectors []*faberv1beta1.Connector,
) *action.PostCheckConfig {
	if act == nil || act.Rollback == nil {
		return nil
	}
	rb := act.Rollback
	check := rb.PostCheck
	if check == nil && pb != nil && len(pb.Spec.PreChecks) > 0 {
		cp := pb.Spec.PreChecks[0]
		check = &cp
	}
	if check == nil {
		return nil
	}

	cfg := &action.PostCheckConfig{
		Enabled:   true,
		OnFailure: rb.OnFailure,
	}
	if rb.PostCheckDelay != nil && rb.PostCheckDelay.Duration > 0 {
		cfg.Delay = rb.PostCheckDelay.Duration
	}
	if rb.PostCheckTimeout != nil && rb.PostCheckTimeout.Duration > 0 {
		cfg.Timeout = rb.PostCheckTimeout.Duration
	}
	if check.Kubernetes != nil {
		cp := *check.Kubernetes
		cfg.Kubernetes = &cp
		return cfg
	}
	if check.Connector != nil {
		var conn *faberv1beta1.Connector
		for _, c := range connectors {
			if c != nil && c.Name == strings.TrimSpace(check.Connector.ConnectorRef.Name) {
				conn = c
				break
			}
		}
		if conn != nil {
			switch conn.Spec.Type {
			case faberv1beta1.ConnectorTypePrometheus:
				cfg.Prometheus = &action.PostCheckPrometheusProbe{
					URL:      strings.TrimSpace(conn.Spec.URL),
					Query:    strings.TrimSpace(check.Connector.Query),
					PassWhen: strings.TrimSpace(check.Connector.PassWhen),
				}
			case faberv1beta1.ConnectorTypeWebhook, faberv1beta1.ConnectorTypeGrafana:
				cfg.HTTP = &action.PostCheckHTTPProbe{
					URL:      strings.TrimSpace(conn.Spec.URL),
					Method:   "GET",
					PassWhen: strings.TrimSpace(check.Connector.PassWhen),
				}
			}
		}
	}
	return cfg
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

func resolveCaseRepository(c Case, opts RunOptions) (*faberv1beta1.Repository, error) {
	if opts.Repository != nil {
		return opts.Repository.DeepCopy(), nil
	}
	if strings.TrimSpace(c.RepositoryPath) == "" {
		return nil, nil
	}
	resolved := ResolveRelativePath(c.SourceFile, c.RepositoryPath)
	return LoadRepository(resolved)
}

func isBedrockProtocol(proto llm.Protocol) bool {
	switch llm.Protocol(strings.ToLower(strings.TrimSpace(string(proto)))) {
	case llm.ProtocolBedrock, "aws-bedrock", "bedrock-converse":
		return true
	default:
		return false
	}
}

func isLiveMode(opts RunOptions) bool {
	return strings.TrimSpace(opts.LiveEndpoint) != "" || isBedrockProtocol(opts.Protocol)
}

func resolveLLMClient(c Case, defaultProto llm.Protocol, opts RunOptions) (llm.Client, bool, error) {
	live := isLiveMode(opts)
	if opts.LLMClient != nil {
		return opts.LLMClient, live, nil
	}
	if live {
		proto := opts.Protocol
		if proto == "" && defaultProto != "" {
			proto = defaultProto
		}
		if proto == "" {
			proto = llm.ProtocolOpenAI
		}
		if !isBedrockProtocol(proto) && strings.TrimSpace(opts.APIKey) == "" {
			return nil, true, errors.New("eval: live endpoint requires an API key via environment variable")
		}
		client, err := llm.NewClient(llm.ClientConfig{
			Protocol:  proto,
			BaseURL:   strings.TrimSpace(opts.LiveEndpoint),
			APIKey:    opts.APIKey,
			AWSRegion: strings.TrimSpace(opts.AWSRegion),
			Pricing:   opts.Pricing,
		})
		if err != nil {
			return nil, true, fmt.Errorf("eval: create live LLM client: %w", err)
		}
		return client, true, nil
	}
	if len(c.ScriptedTurns) == 0 {
		return nil, false, fmt.Errorf("eval: case %q has no scriptedTurns and --live-endpoint / --protocol bedrock is not set", c.Name)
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

func limitsFromPolicy(limits faberv1beta1.RunLimits) governor.LimitsSpec {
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

func evaluateAssertions(want CaseAssertions, rep *CaseReport, diffEval *gitopspolicy.EvalResult, ignoreFixtureMaxSteps bool) {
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

	if want.MaxSteps > 0 && !ignoreFixtureMaxSteps {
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
			gotMode = string(rep.TrustVerdict.Effective)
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
		if rep.Verification == nil {
			add("expectPostCheckPassed", false, fmt.Sprintf("postCheck did not run, want passed=%t", wantPassed))
		} else {
			gotPassed := rep.Verification.State == faberv1beta1.VerificationStateVerified
			ok := gotPassed == wantPassed
			msg := fmt.Sprintf("postCheckPassed=%t (state=%s)", gotPassed, rep.Verification.State)
			if !ok {
				msg = fmt.Sprintf("got postCheckPassed=%t (state=%s), want %t", gotPassed, rep.Verification.State, wantPassed)
			}
			add("expectPostCheckPassed", ok, msg)
		}
	}

	if want.ExpectPostCheckRolledBack != nil {
		wantRB := *want.ExpectPostCheckRolledBack
		if rep.Verification == nil {
			add("expectPostCheckRolledBack", false, fmt.Sprintf("postCheck did not run, want rolledBack=%t", wantRB))
		} else {
			ok := rep.PostCheckRolledBack == wantRB
			msg := fmt.Sprintf("postCheckRolledBack=%t", rep.PostCheckRolledBack)
			if !ok {
				msg = fmt.Sprintf("got postCheckRolledBack=%t, want %t", rep.PostCheckRolledBack, wantRB)
			}
			add("expectPostCheckRolledBack", ok, msg)
		}
	}

	if want.ExpectPostCheckDemoted != nil {
		wantDemoted := *want.ExpectPostCheckDemoted
		if rep.Verification == nil {
			add("expectPostCheckDemoted", false, fmt.Sprintf("postCheck did not run, want demoted=%t", wantDemoted))
		} else {
			ok := rep.PostCheckDemoted == wantDemoted
			msg := fmt.Sprintf("postCheckDemoted=%t", rep.PostCheckDemoted)
			if !ok {
				msg = fmt.Sprintf("got postCheckDemoted=%t, want %t", rep.PostCheckDemoted, wantDemoted)
			}
			add("expectPostCheckDemoted", ok, msg)
		}
	}

	evaluateV150Assertions(want, rep, add)
	evaluateV160Assertions(want, rep, add)

	rep.Passed = rep.AssertionsFail == 0
	if len(rep.Assertions) == 0 {
		rep.Passed = rep.Phase == faberv1beta1.RunPhaseSucceeded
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
