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
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	gitopscontext "github.com/faberops/faber/internal/gitops/context"
	"github.com/faberops/faber/internal/gitops/controller"
	gitopspolicy "github.com/faberops/faber/internal/gitops/policy"
	"github.com/faberops/faber/internal/gitops/trigger"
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

	pol, err := resolveCasePolicy(c, opts)
	if err != nil {
		return nil, err
	}
	repo, err := resolveCaseRepository(c, opts)
	if err != nil {
		return nil, err
	}

	resolvedModel, resolvedLimits, resolvedTools, err := resolveCaseProfiles(c, opts, repo, pol)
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
		return nil, err
	}

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = resolvedModel.Primary
	}
	if model == "" && !liveMode && len(c.ScriptedTurns) > 0 {
		model = "scripted-eval"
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
	)

	engRunner := &runner.Runner{
		LLM:    llmClient,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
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

	rep := &CaseReport{
		Name:        c.Name,
		Description: c.Description,
		PolicyName:  pol.Name,
		Model:       model,
		LiveMode:    liveMode,
		Phase:       faberv1alpha1.RunPhaseSucceeded,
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
	}

	rep.DurationMs = nowFn().Sub(start).Milliseconds()
	evaluateAssertions(c.Assertions, rep, diffEval)
	return rep, nil
}

func resolveCasePolicy(c Case, opts RunOptions) (*faberv1alpha1.MaintenancePolicy, error) {
	if opts.Policy != nil {
		return opts.Policy.DeepCopy(), nil
	}
	if strings.TrimSpace(c.PolicyPath) == "" {
		return nil, fmt.Errorf("eval: case %q has no policyPath and no --policy override was provided", c.Name)
	}
	resolved := ResolveRelativePath(c.SourceFile, c.PolicyPath)
	return LoadPolicy(resolved)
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

	if want.MaxCostUSD > 0 {
		ok := rep.CostUSD <= want.MaxCostUSD
		msg := fmt.Sprintf("cost=$%.6f/$%.4f", rep.CostUSD, want.MaxCostUSD)
		if !ok {
			msg = fmt.Sprintf("cost $%.6f exceeded maxCostUsd $%.4f", rep.CostUSD, want.MaxCostUSD)
		}
		add("maxCostUsd", ok, msg)
	}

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
