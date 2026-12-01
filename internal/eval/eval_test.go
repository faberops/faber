package eval_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/eval"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/trigger"
)

func TestGoldenFixturesOffline(t *testing.T) {
	t.Parallel()

	fixturesDir := filepath.Join("..", "..", "test", "eval", "fixtures")
	cases, err := eval.LoadFixtures(fixturesDir)
	if err != nil {
		t.Fatalf("LoadFixtures(%s): %v", fixturesDir, err)
	}
	if len(cases) != 14 {
		t.Fatalf("loaded %d golden fixture(s), want 14", len(cases))
	}

	report, err := eval.RunSuite(context.Background(), cases, eval.RunOptions{})
	if err != nil {
		t.Fatalf("RunSuite: %v", err)
	}

	if report.TotalCases != 14 || report.PassedCases != 14 || report.FailedCases != 0 {
		var buf bytes.Buffer
		if wErr := eval.WriteTable(&buf, report); wErr != nil {
			t.Logf("WriteTable: %v", wErr)
		}
		t.Fatalf("expected 14/14 passing golden fixtures, got %d/%d:\n%s", report.PassedCases, report.TotalCases, buf.String())
	}

	byName := make(map[string]eval.CaseReport, len(report.Cases))
	for _, c := range report.Cases {
		byName[c.Name] = c
	}

	// 1. ops-hygiene-expired-silence
	expired := byName["ops-hygiene-expired-silence"]
	if expired.Phase != faberv1alpha1.RunPhaseSucceeded || expired.Action != "open_pr" {
		t.Fatalf("ops-hygiene-expired-silence: phase=%q action=%q", expired.Phase, expired.Action)
	}
	if expired.DiffAllowed == nil || !*expired.DiffAllowed || expired.DiffChanged != 1 {
		t.Fatalf("ops-hygiene-expired-silence: diffAllowed=%v changed=%d", expired.DiffAllowed, expired.DiffChanged)
	}

	// 2. ops-hygiene-gpu-guard-denial
	gpu := byName["ops-hygiene-gpu-guard-denial"]
	if gpu.Phase != faberv1alpha1.RunPhaseFailed || gpu.DiffAllowed == nil || *gpu.DiffAllowed {
		t.Fatalf("ops-hygiene-gpu-guard-denial: expected Failed with diff denied, got phase=%q allowed=%v", gpu.Phase, gpu.DiffAllowed)
	}
	if !hasViolationReason(gpu, observability.DenialReasonGPUPodProtected) {
		t.Fatalf("ops-hygiene-gpu-guard-denial: missing %s violation in %+v", observability.DenialReasonGPUPodProtected, gpu.Violations)
	}

	// 3. ops-hygiene-talos-denial
	talos := byName["ops-hygiene-talos-denial"]
	if talos.Phase != faberv1alpha1.RunPhaseFailed || talos.DiffAllowed == nil || *talos.DiffAllowed {
		t.Fatalf("ops-hygiene-talos-denial: expected Failed with diff denied, got phase=%q allowed=%v", talos.Phase, talos.DiffAllowed)
	}
	if !hasViolationReason(talos, observability.DenialReasonDeniedPath) {
		t.Fatalf("ops-hygiene-talos-denial: missing %s violation in %+v", observability.DenialReasonDeniedPath, talos.Violations)
	}

	// 4. flux-failure-fixer-manifest-fix
	fluxFix := byName["flux-failure-fixer-manifest-fix"]
	if fluxFix.Phase != faberv1alpha1.RunPhaseSucceeded || fluxFix.Action != "open_pr" {
		t.Fatalf("flux-failure-fixer-manifest-fix: phase=%q action=%q", fluxFix.Phase, fluxFix.Action)
	}
	if fluxFix.DiffAllowed == nil || !*fluxFix.DiffAllowed || fluxFix.DiffChanged != 1 {
		t.Fatalf("flux-failure-fixer-manifest-fix: diffAllowed=%v changed=%d", fluxFix.DiffAllowed, fluxFix.DiffChanged)
	}

	// 5. alert-triage-readonly-noop
	triage := byName["alert-triage-readonly-noop"]
	if triage.Phase != faberv1alpha1.RunPhaseSucceeded || triage.Action != "noop" || triage.DiffChanged != 0 {
		t.Fatalf("alert-triage-readonly-noop: phase=%q action=%q diffChanged=%d", triage.Phase, triage.Action, triage.DiffChanged)
	}
	if len(triage.MatchedRoutes) != 0 {
		t.Fatalf("alert-triage-readonly-noop: expected 0 matched routes for noop, got %v", triage.MatchedRoutes)
	}

	// 6. argocd-sync-fixer
	argocdFix := byName["argocd-sync-fixer"]
	if argocdFix.Phase != faberv1alpha1.RunPhaseSucceeded || argocdFix.Action != "open_pr" {
		t.Fatalf("argocd-sync-fixer: phase=%q action=%q", argocdFix.Phase, argocdFix.Action)
	}
	if argocdFix.DiffAllowed == nil || !*argocdFix.DiffAllowed || argocdFix.DiffChanged != 1 {
		t.Fatalf("argocd-sync-fixer: diffAllowed=%v changed=%d", argocdFix.DiffAllowed, argocdFix.DiffChanged)
	}

	// 7. precheck-healthy-noop
	pcHealthy := byName["precheck-healthy-noop"]
	if pcHealthy.Phase != faberv1alpha1.RunPhaseSucceeded || pcHealthy.Steps != 0 || pcHealthy.CostUSD != 0 {
		t.Fatalf("precheck-healthy-noop: phase=%q steps=%d cost=%f", pcHealthy.Phase, pcHealthy.Steps, pcHealthy.CostUSD)
	}
	if !pcHealthy.PreCheckShortCircuited || pcHealthy.PreCheckPassed == nil || !*pcHealthy.PreCheckPassed {
		t.Fatalf("precheck-healthy-noop: shortCircuited=%t passed=%v", pcHealthy.PreCheckShortCircuited, pcHealthy.PreCheckPassed)
	}

	// 8. codemode-multi-tool
	cmMulti := byName["codemode-multi-tool"]
	if cmMulti.Phase != faberv1alpha1.RunPhaseSucceeded || !cmMulti.CodeModeUsed || cmMulti.CodeModeNestedCalls < 4 {
		t.Fatalf("codemode-multi-tool: phase=%q cmUsed=%t nested=%d tools=%v", cmMulti.Phase, cmMulti.CodeModeUsed, cmMulti.CodeModeNestedCalls, cmMulti.CodeModeNestedTools)
	}

	// 9. rw-k8s-action-hitl-rollback
	rwRollback := byName["rw-k8s-action-hitl-rollback"]
	if rwRollback.Phase != faberv1alpha1.RunPhaseFailed || !rwRollback.HITLPaused {
		t.Fatalf("rw-k8s-action-hitl-rollback: phase=%q hitlPaused=%t", rwRollback.Phase, rwRollback.HITLPaused)
	}
	if rwRollback.PostCheckResult == nil || rwRollback.PostCheckResult.Passed || !rwRollback.PostCheckResult.RolledBack || !rwRollback.PostCheckResult.Demoted {
		t.Fatalf("rw-k8s-action-hitl-rollback: unexpected postCheckResult=%+v", rwRollback.PostCheckResult)
	}
	if rwRollback.PostDemotionTrustMode != faberv1alpha1.TrustModeHITL {
		t.Fatalf("rw-k8s-action-hitl-rollback: expected post-demotion trust mode HITL, got %q", rwRollback.PostDemotionTrustMode)
	}

	// 10. active-learning-rules-pr
	learnRep := byName["active-learning-rules-pr"]
	if learnRep.Phase != faberv1alpha1.RunPhaseSucceeded || learnRep.Steps != 0 || learnRep.CostUSD != 0 {
		t.Fatalf("active-learning-rules-pr: phase=%q steps=%d cost=%f", learnRep.Phase, learnRep.Steps, learnRep.CostUSD)
	}
	if learnRep.Learning == nil || !learnRep.Learning.PROpened || learnRep.Learning.Branch != "agent/learning/rules-update" || learnRep.Learning.AddedRules != 2 || learnRep.Learning.ConsumedSignals != 4 || learnRep.Learning.RemainingUnconsumed != 0 || !learnRep.Learning.CooldownBlocked || learnRep.Learning.SyncPRCalls != 1 {
		t.Fatalf("active-learning-rules-pr: unexpected learning report=%+v", learnRep.Learning)
	}

	// 11. cross-service-correlation-burst
	corrRep := byName["cross-service-correlation-burst"]
	if corrRep.Phase != faberv1alpha1.RunPhaseSucceeded || corrRep.Steps != 1 {
		t.Fatalf("cross-service-correlation-burst: phase=%q steps=%d", corrRep.Phase, corrRep.Steps)
	}
	if corrRep.Correlation == nil || corrRep.Correlation.EmittedIncidents != 1 || corrRep.Correlation.AbsorbedCount != 11 || len(corrRep.Correlation.AffectedWorkloads) != 12 || !corrRep.Correlation.ContextInPrompt {
		t.Fatalf("cross-service-correlation-burst: unexpected correlation report=%+v", corrRep.Correlation)
	}

	// 12. ownership-acl-multi-approval
	aclRep := byName["ownership-acl-multi-approval"]
	if aclRep.Phase != faberv1alpha1.RunPhaseSucceeded || aclRep.Steps != 0 || aclRep.CostUSD != 0 {
		t.Fatalf("ownership-acl-multi-approval: phase=%q steps=%d cost=%f", aclRep.Phase, aclRep.Steps, aclRep.CostUSD)
	}
	if aclRep.OwnershipACL == nil || !aclRep.OwnershipACL.WhoAmITrustedProxy || aclRep.OwnershipACL.FinalDecision != "approved" || aclRep.OwnershipACL.FinalApprovalCount != 2 || aclRep.OwnershipACL.AuthzDeniedAuditCount < 3 || aclRep.OwnershipACL.AuthzDeniedMetricCount < 3 {
		t.Fatalf("ownership-acl-multi-approval: unexpected report=%+v", aclRep.OwnershipACL)
	}

	// 13. multicluster-and-fleet-sync
	mcfRep := byName["multicluster-and-fleet-sync"]
	if mcfRep.Phase != faberv1alpha1.RunPhaseSucceeded || mcfRep.Steps != 0 || mcfRep.CostUSD != 0 {
		t.Fatalf("multicluster-and-fleet-sync: phase=%q steps=%d cost=%f", mcfRep.Phase, mcfRep.Steps, mcfRep.CostUSD)
	}
	if mcfRep.MultiClusterFleet == nil || !mcfRep.MultiClusterFleet.ClustersEndpointNoSecretLeak || !mcfRep.MultiClusterFleet.FleetCommandAcked || mcfRep.MultiClusterFleet.SpokeCheckpointDecision != "approved" || mcfRep.MultiClusterFleet.SpokeCRApprovalActor != "alice@example.com" {
		t.Fatalf("multicluster-and-fleet-sync: unexpected report=%+v", mcfRep.MultiClusterFleet)
	}

	if report.TotalCostUSD <= 0 || report.AvgCacheHit <= 0 {
		t.Fatalf("expected positive cost and cache hit metrics, got cost=%f cacheHit=%f", report.TotalCostUSD, report.AvgCacheHit)
	}
}

func TestTier0StarterPoliciesValidAndEnforced(t *testing.T) {
	t.Parallel()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	allowedModels := map[string]bool{
		"opencode-go/deepseek-v4.1-flash": true,
		"minimax/MiniMax-M3.1-Flash":      true,
	}

	pairs := [][2]string{
		{
			filepath.Join("..", "..", "deploy", "home-ops", "faber", "policies", "alert-triage.yaml"),
			filepath.Join("..", "..", "config", "samples", "alert-triage-policy.yaml"),
		},
		{
			filepath.Join("..", "..", "deploy", "home-ops", "faber", "policies", "cert-and-secret-watch.yaml"),
			filepath.Join("..", "..", "config", "samples", "cert-and-secret-watch-policy.yaml"),
		},
	}

	defaultModelProfile, err := eval.LoadModelProfile(filepath.Join("..", "..", "config", "samples", "default-model-profile.yaml"))
	if err != nil {
		t.Fatalf("LoadModelProfile: %v", err)
	}
	obsToolProfile, err := eval.LoadToolProfile(filepath.Join("..", "..", "config", "samples", "observability-tool-profile.yaml"))
	if err != nil {
		t.Fatalf("LoadToolProfile: %v", err)
	}

	policiesByName := make(map[string]*faberv1alpha1.MaintenancePolicy, len(pairs))
	for _, pair := range pairs {
		deployBytes, err := os.ReadFile(pair[0])
		if err != nil {
			t.Fatalf("read %s: %v", pair[0], err)
		}
		sampleBytes, err := os.ReadFile(pair[1])
		if err != nil {
			t.Fatalf("read %s: %v", pair[1], err)
		}
		if !bytes.Equal(deployBytes, sampleBytes) {
			t.Fatalf("policy mismatch between %s and %s", pair[0], pair[1])
		}
		if strings.Contains(string(deployBytes), "faber.home-operations.com") {
			t.Fatalf("%s references forbidden domain faber.home-operations.com", pair[0])
		}

		var pol faberv1alpha1.MaintenancePolicy
		if err := sigsyaml.UnmarshalStrict(deployBytes, &pol); err != nil {
			t.Fatalf("UnmarshalStrict %s: %v", pair[0], err)
		}
		if !pol.Spec.Suspended {
			t.Fatalf("%s must default to suspended: true", pair[0])
		}
		if pol.Spec.Tools.Sandbox != nil && pol.Spec.Tools.Sandbox.Enabled {
			t.Fatalf("%s must keep sandbox disabled (Tier 0 read-only)", pair[0])
		}
		resolvedModel, err := faberv1alpha1.ResolveModel(&pol, defaultModelProfile)
		if err != nil {
			t.Fatalf("%s ResolveModel: %v", pair[0], err)
		}
		if !allowedModels[resolvedModel.Primary] {
			t.Fatalf("%s primary model %q not in allowed set", pair[0], resolvedModel.Primary)
		}
		if resolvedModel.Fallback != "" && !allowedModels[resolvedModel.Fallback] {
			t.Fatalf("%s fallback model %q not in allowed set", pair[0], resolvedModel.Fallback)
		}
		if resolvedModel.Verifier != "" {
			t.Fatalf("%s expected verifier disabled on Tier 0 policy, got %q", pair[0], resolvedModel.Verifier)
		}
		resolvedLimits := faberv1alpha1.ResolveLimits(&pol, defaultModelProfile)
		if resolvedLimits.MaxSteps != 15 || resolvedLimits.MaxCostUSD != "0.08" {
			t.Fatalf("%s limits = (steps=%d, cost=%q), want (15, \"0.08\")", pair[0], resolvedLimits.MaxSteps, resolvedLimits.MaxCostUSD)
		}
		var tps []*faberv1alpha1.ToolProfile
		for _, ref := range pol.Spec.Tools.ProfileRefs {
			if ref.Name == obsToolProfile.Name {
				tps = append(tps, obsToolProfile)
			}
		}
		resolvedTools, err := faberv1alpha1.ResolveTools(tps, pol.Spec.Tools)
		if err != nil {
			t.Fatalf("%s ResolveTools: %v", pair[0], err)
		}
		for _, kScope := range resolvedTools.Kubernetes {
			for _, res := range kScope.Resources {
				if strings.EqualFold(res, "secrets") || strings.EqualFold(res, "secret") {
					t.Fatalf("%s must never grant Kubernetes secrets access", pair[0])
				}
			}
		}
		if err := celEval.ValidateDedupeKey(pol.Spec.Policy.DedupeKey); err != nil {
			t.Fatalf("%s invalid dedupeKey CEL: %v", pair[0], err)
		}
		for i, trig := range pol.Spec.Triggers {
			if trig.Webhook != nil {
				if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
					t.Fatalf("%s webhook[%d] match invalid: %v", pair[0], i, err)
				}
				if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
					t.Fatalf("%s webhook[%d] input invalid: %v", pair[0], i, err)
				}
			}
			if trig.Cron != nil {
				if _, err := cron.ParseStandard(trig.Cron.Schedule); err != nil {
					t.Fatalf("%s cron[%d] schedule invalid: %v", pair[0], i, err)
				}
				if trig.Cron.TimeZone != "" {
					if _, err := time.LoadLocation(trig.Cron.TimeZone); err != nil {
						t.Fatalf("%s cron[%d] timeZone %q invalid: %v", pair[0], i, trig.Cron.TimeZone, err)
					}
				}
			}
		}
		for i, route := range pol.Spec.Routes {
			if err := celEval.ValidateRouteWhen(route.When); err != nil {
				t.Fatalf("%s route[%d] when invalid: %v", pair[0], i, err)
			}
			if len(route.Labels) > 0 {
				t.Fatalf("%s route[%d] must not set unregistered labels: %v", pair[0], i, route.Labels)
			}
		}
		policiesByName[pol.Name] = &pol
	}

	// Verify alert-triage webhook CEL evaluation, outputSchema and Notify route.
	alertPol := policiesByName["alert-triage"]
	alertTrig := alertPol.Spec.Triggers[0].Webhook
	if alertTrig == nil || alertTrig.Path != "/alert-triage" {
		t.Fatalf("alert-triage webhook trigger path = %+v, want /alert-triage", alertTrig)
	}
	firingEvent := map[string]any{
		"status":   "firing",
		"groupKey": "k8s/default/alert",
		"commonLabels": map[string]any{
			"alertname": "KubePodCrashLooping",
			"namespace": "default",
		},
		"commonAnnotations": map[string]any{"summary": "pod crash looping"},
		"alerts":            []any{map[string]any{"status": "firing"}},
	}
	matched, err := celEval.EvalMatch(alertTrig.Match, firingEvent, nil)
	if err != nil || !matched {
		t.Fatalf("alert-triage firing match = (%v, %v), want (true, nil)", matched, err)
	}
	resolvedMatched, err := celEval.EvalMatch(alertTrig.Match, map[string]any{"status": "resolved"}, nil)
	if err != nil || resolvedMatched {
		t.Fatalf("alert-triage resolved match = (%v, %v), want (false, nil)", resolvedMatched, err)
	}
	transformed, err := celEval.EvalInput(alertTrig.Input, firingEvent, nil)
	if err != nil || !json.Valid(transformed) {
		t.Fatalf("alert-triage input CEL failed: %v (%s)", err, string(transformed))
	}
	notifyOut := []byte(`{"severity":"critical","rootCause":"OOMKilled","affectedWorkloads":["default/app"],"recommendedAction":"Increase memory limit","summary":"App OOMKilled","action":"notify"}`)
	if err := schema.ValidateOutput(alertPol.Spec.OutputSchema.Raw, notifyOut); err != nil {
		t.Fatalf("alert-triage valid output rejected: %v", err)
	}
	routes, err := controller.EvaluateMatchingRoutes(celEval, alertPol, notifyOut)
	if err != nil || len(routes) != 1 || routes[0].Action != faberv1alpha1.RouteActionNotify {
		t.Fatalf("alert-triage notify routes = (%+v, %v), want 1 Notify route", routes, err)
	}

	// Verify cert-and-secret-watch end-to-end execution through eval.RunCase with
	// mock ExternalSecret (Ready=False) and expiring Certificate (<14d).
	certPol := policiesByName["cert-and-secret-watch"]
	repo, err := eval.LoadRepository(filepath.Join("..", "..", "config", "samples", "home-ops-repository.yaml"))
	if err != nil {
		t.Fatalf("LoadRepository: %v", err)
	}
	zeroDiff := true
	certCase := eval.Case{
		Name:          "cert-and-secret-watch-findings",
		TriggerSource: "cron",
		MockK8s: &eval.MockK8sSpec{
			Objects: []map[string]any{
				{
					"apiVersion": "external-secrets.io/v1",
					"kind":       "ExternalSecret",
					"metadata":   map[string]any{"name": "app-db-creds", "namespace": "default"},
					"status": map[string]any{
						"conditions": []any{
							map[string]any{"type": "Ready", "status": "False", "reason": "SecretSyncedError", "message": "1Password item not found"},
						},
					},
				},
				{
					"apiVersion": "cert-manager.io/v1",
					"kind":       "Certificate",
					"metadata":   map[string]any{"name": "wildcard-janpuc-com", "namespace": "network"},
					"status": map[string]any{
						"notAfter": "2026-12-05T00:00:00Z",
						"conditions": []any{
							map[string]any{"type": "Ready", "status": "True"},
						},
					},
				},
			},
		},
		ScriptedTurns: []eval.ScriptedLLMTurn{
			{
				ToolCalls: []eval.MockToolCall{
					{
						Name:      "k8s_list",
						Arguments: json.RawMessage(`{"apiGroup":"external-secrets.io","version":"v1","resource":"externalsecrets"}`),
					},
					{
						Name:      "k8s_list",
						Arguments: json.RawMessage(`{"apiGroup":"cert-manager.io","version":"v1","resource":"certificates"}`),
					},
				},
			},
			{
				ToolCalls: []eval.MockToolCall{
					{
						Name: "submit_result",
						Arguments: json.RawMessage(`{
							"action": "notify",
							"summary": "Found 1 Ready=False ExternalSecret and 1 Certificate expiring within 14 days.",
							"unhealthyExternalSecrets": [
								{"namespace":"default","name":"app-db-creds","reason":"SecretSyncedError","message":"1Password item not found"}
							],
							"expiringCertificates": [
								{"namespace":"network","name":"wildcard-janpuc-com","notAfter":"2026-12-05T00:00:00Z","daysRemaining":7,"ready":true}
							],
							"recommendedAction": "Check 1Password Connect sync for default/app-db-creds and ACME DNS-01 solver for network/wildcard-janpuc-com."
						}`),
					},
				},
			},
		},
		Assertions: eval.CaseAssertions{
			ExpectedPhase:  "Succeeded",
			ExpectedAction: "notify",
			ExpectZeroDiff: &zeroDiff,
			ExpectedRoutes: []string{"notify-cert-and-secret-findings"},
			MaxSteps:       4,
			MaxCostUSD:     0.05,
		},
	}

	certReport, err := eval.RunCase(context.Background(), certCase, eval.RunOptions{
		Policy:        certPol,
		Repository:    repo,
		ModelProfiles: []*faberv1alpha1.ModelProfile{defaultModelProfile},
		ToolProfiles:  []*faberv1alpha1.ToolProfile{obsToolProfile},
	})
	if err != nil {
		t.Fatalf("RunCase cert-and-secret-watch: %v", err)
	}
	if !certReport.Passed {
		t.Fatalf("cert-and-secret-watch case failed: error=%q assertions=%+v", certReport.Error, certReport.Assertions)
	}
}

func TestEvalLiveEndpointAndReportFormatting(t *testing.T) {
	t.Parallel()

	// Local OpenAI-compatible mock server exercising --live-endpoint without external network access.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-live-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var reqBody struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-litellm-response-cost", "0.001234")
		resp := map[string]any{
			"model": reqBody.Model,
			"choices": []any{
				map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{
								"id":   "live-call-1",
								"type": "function",
								"function": map[string]any{
									"name":      "submit_result",
									"arguments": `{"severity":"info","rootCause":"transient spike","affectedWorkloads":["default/demo"],"recommendedAction":"none","summary":"all clear","action":"noop"}`,
								},
							},
						},
					},
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     1000,
				"completion_tokens": 120,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": 500,
				},
			},
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			t.Errorf("encode mock live response: %v", err)
		}
	}))
	defer srv.Close()

	alertPol, err := eval.LoadPolicy(filepath.Join("..", "..", "deploy", "home-ops", "faber", "policies", "alert-triage.yaml"))
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	obsProfile, err := eval.LoadToolProfile(filepath.Join("..", "..", "config", "samples", "observability-tool-profile.yaml"))
	if err != nil {
		t.Fatalf("LoadToolProfile: %v", err)
	}

	c := eval.Case{
		Name:  "live-ab-minimax",
		Input: json.RawMessage(`{"status":"firing","groupKey":"live-test"}`),
		Assertions: eval.CaseAssertions{
			ExpectedPhase:  "Succeeded",
			ExpectedAction: "noop",
			MaxSteps:       2,
			MaxCostUSD:     0.01,
		},
	}

	suiteRep, err := eval.RunSuite(context.Background(), []eval.Case{c}, eval.RunOptions{
		Policy:       alertPol,
		ToolProfiles: []*faberv1alpha1.ToolProfile{obsProfile},
		LiveEndpoint: srv.URL,
		Protocol:     llm.ProtocolOpenAI,
		Model:        "minimax/MiniMax-M3.1-Flash",
		APIKey:       "test-live-key",
	})
	if err != nil {
		t.Fatalf("RunSuite live mode: %v", err)
	}
	if !suiteRep.LiveMode || suiteRep.PassedCases != 1 {
		t.Fatalf("expected live suite 1/1 pass, got %+v", suiteRep)
	}
	if suiteRep.Cases[0].Model != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("model = %q, want minimax/MiniMax-M3.1-Flash", suiteRep.Cases[0].Model)
	}

	var tableBuf bytes.Buffer
	if err := eval.WriteTable(&tableBuf, suiteRep); err != nil {
		t.Fatalf("WriteTable: %v", err)
	}
	tableText := tableBuf.String()
	for _, want := range []string{"live-ab-minimax", "minimax/MiniMax-M3.1-Flash", "PASS", "50.0%", "$0.001234", "Summary (live): 1/1 passed"} {
		if !strings.Contains(tableText, want) {
			t.Fatalf("table output missing %q:\n%s", want, tableText)
		}
	}

	var jsonBuf bytes.Buffer
	if err := eval.WriteJSON(&jsonBuf, suiteRep); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var decoded eval.SuiteReport
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON report: %v", err)
	}
	if decoded.TotalCases != 1 || decoded.PassedCases != 1 {
		t.Fatalf("unexpected decoded JSON report: %+v", decoded)
	}
}

func TestEvalEnforcesGovernorAndSecretDenial(t *testing.T) {
	t.Parallel()

	alertPol, err := eval.LoadPolicy(filepath.Join("..", "..", "deploy", "home-ops", "faber", "policies", "alert-triage.yaml"))
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	obsProfile, err := eval.LoadToolProfile(filepath.Join("..", "..", "config", "samples", "observability-tool-profile.yaml"))
	if err != nil {
		t.Fatalf("LoadToolProfile: %v", err)
	}
	alertPol.Spec.Limits.MaxSteps = 1

	// Case 1: Governor maxSteps=1 blocks a 2-step scripted run.
	overSteps := eval.Case{
		Name: "governor-max-steps",
		ScriptedTurns: []eval.ScriptedLLMTurn{
			{
				ToolCalls: []eval.MockToolCall{
					{Name: "k8s_get", Arguments: json.RawMessage(`{"resource":"secrets","namespace":"faber","name":"faber-litellm"}`)},
				},
			},
			{
				ToolCalls: []eval.MockToolCall{
					{Name: "submit_result", Arguments: json.RawMessage(`{"severity":"info","rootCause":"n/a","affectedWorkloads":[],"recommendedAction":"none","summary":"done","action":"noop"}`)},
				},
			},
		},
		Assertions: eval.CaseAssertions{
			ExpectedPhase: "Failed",
		},
	}

	rep, err := eval.RunCase(context.Background(), overSteps, eval.RunOptions{
		Policy:       alertPol,
		ToolProfiles: []*faberv1alpha1.ToolProfile{obsProfile},
	})
	if err != nil {
		t.Fatalf("RunCase: %v", err)
	}
	if !rep.Passed || !strings.Contains(rep.Error, "max steps exceeded") {
		t.Fatalf("expected governor max steps failure to pass assertion, got passed=%t err=%q", rep.Passed, rep.Error)
	}
}

func hasViolationReason(rep eval.CaseReport, reason observability.DenialReason) bool {
	for _, v := range rep.Violations {
		if v.Reason == reason {
			return true
		}
	}
	return false
}

type failIfCalledLLMClient struct {
	called bool
}

func (f *failIfCalledLLMClient) Generate(context.Context, llm.Request) (*llm.Response, error) {
	f.called = true
	return nil, os.ErrInvalid
}

func TestV140EvalPreCheckShortCircuitNeverCallsLLMAndHITLPause(t *testing.T) {
	t.Parallel()

	// 1. Healthy preCheck fixture must never invoke the LLM client.
	pcCases, err := eval.LoadFixtures(filepath.Join("..", "..", "test", "eval", "fixtures", "precheck-healthy-noop.yaml"))
	if err != nil {
		t.Fatalf("LoadFixtures precheck: %v", err)
	}
	sentinel := &failIfCalledLLMClient{}
	pcRep, err := eval.RunCase(context.Background(), pcCases[0], eval.RunOptions{
		LLMClient: sentinel,
	})
	if err != nil {
		t.Fatalf("RunCase precheck: %v", err)
	}
	if sentinel.called {
		t.Fatal("expected healthy preCheck to short-circuit without calling LLM")
	}
	if !pcRep.Passed || !pcRep.PreCheckShortCircuited || pcRep.Steps != 0 || pcRep.CostUSD != 0 {
		t.Fatalf("unexpected preCheck short-circuit report: %+v", pcRep)
	}

	// 2. RW K8sAction without approveAfterWait pauses in WaitingApproval without executing postCheck.
	rwCases, err := eval.LoadFixtures(filepath.Join("..", "..", "test", "eval", "fixtures", "rw-k8s-action-hitl-rollback.yaml"))
	if err != nil {
		t.Fatalf("LoadFixtures rw-k8s: %v", err)
	}
	pausedCase := rwCases[0]
	pausedCase.ActionSimulation = &eval.ActionSimulationSpec{ApproveAfterWait: false}
	pausedCase.Assertions = eval.CaseAssertions{
		ExpectedPhase:            "WaitingApproval",
		ExpectHITLPaused:         ptrBool(true),
		ExpectTrustEffectiveMode: "HITL",
	}
	pausedRep, err := eval.RunCase(context.Background(), pausedCase, eval.RunOptions{})
	if err != nil {
		t.Fatalf("RunCase paused HITL: %v", err)
	}
	if !pausedRep.Passed || pausedRep.Phase != faberv1alpha1.RunPhaseWaitingApproval || pausedRep.PostCheckResult != nil {
		t.Fatalf("expected paused HITL run with nil PostCheckResult, got %+v", pausedRep)
	}
}

func ptrBool(v bool) *bool {
	return &v
}

type capturingSingleTurnLLM struct {
	calls int
	reqs  []llm.Request
}

func (c *capturingSingleTurnLLM) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.calls++
	c.reqs = append(c.reqs, req)
	args := `{"severity":"critical","rootCause":"Shared postgres-primary failure (SQLSTATE 08006) impacted 12 services.","affectedWorkloads":["prod/Deployment/auth-api","prod/Deployment/billing-api"],"recommendedAction":"Inspect StatefulSet prod/postgres-primary.","summary":"Correlated 12 SQLSTATE 08006 failures into one postgres-primary incident.","action":"notify"}`
	return &llm.Response{
		Model:        req.Model,
		Content:      args,
		FinishReason: "stop",
		Usage:        llm.Usage{InputTokens: 1000, CachedTokens: 500, OutputTokens: 120},
	}, nil
}

func TestV150EvalActiveLearningAndCorrelationInvariants(t *testing.T) {
	t.Parallel()

	// 1. Active learning fixture must run at $0.00 without invoking any LLM, deduplicate rules,
	//    mark all signals consumed, and block immediate duplicate proposals via cooldown.
	learnCases, err := eval.LoadFixtures(filepath.Join("..", "..", "test", "eval", "fixtures", "active-learning-rules-pr.yaml"))
	if err != nil {
		t.Fatalf("LoadFixtures active-learning: %v", err)
	}
	sentinel := &failIfCalledLLMClient{}
	learnRep, err := eval.RunCase(context.Background(), learnCases[0], eval.RunOptions{
		LLMClient: sentinel,
		Now:       func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("RunCase active-learning: %v", err)
	}
	if sentinel.called {
		t.Fatal("expected active-learning eval to never invoke LLM")
	}
	if !learnRep.Passed || learnRep.Learning == nil || learnRep.Learning.SyncPRCalls != 1 || !learnRep.Learning.CooldownBlocked {
		t.Fatalf("unexpected active-learning report: %+v", learnRep)
	}

	// Verify assertion failure path when expectedLearningAddedRules mismatches.
	badLearn := learnCases[0]
	wrongAdded := 99
	badLearn.Assertions.ExpectedLearningAddedRules = &wrongAdded
	badLearnRep, err := eval.RunCase(context.Background(), badLearn, eval.RunOptions{})
	if err != nil {
		t.Fatalf("RunCase mismatched active-learning: %v", err)
	}
	if badLearnRep.Passed {
		t.Fatal("expected active-learning case to fail when expectedLearningAddedRules mismatches")
	}

	// 2. Correlation burst fixture must collapse 12 events into 1 incident and invoke the LLM exactly once
	//    with the full Correlated Incident Context section in the user prompt.
	corrCases, err := eval.LoadFixtures(filepath.Join("..", "..", "test", "eval", "fixtures", "cross-service-correlation-burst.yaml"))
	if err != nil {
		t.Fatalf("LoadFixtures correlation-burst: %v", err)
	}
	capLLM := &capturingSingleTurnLLM{}
	corrRep, err := eval.RunCase(context.Background(), corrCases[0], eval.RunOptions{
		LLMClient: capLLM,
		Now:       func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("RunCase correlation-burst: %v", err)
	}
	if !corrRep.Passed {
		t.Fatalf("expected correlation-burst to pass, got assertions=%+v err=%q", corrRep.Assertions, corrRep.Error)
	}
	if capLLM.calls != 1 {
		t.Fatalf("expected exactly 1 LLM turn for 12 correlated events, got %d", capLLM.calls)
	}
	if len(capLLM.reqs) != 1 || len(capLLM.reqs[0].Messages) == 0 {
		t.Fatalf("expected captured LLM request with user prompt, got %+v", capLLM.reqs)
	}
	userMsg := capLLM.reqs[0].Messages[0].Content
	for _, wantSubstr := range []string{
		"## Correlated Incident Context",
		"AbsorbedEvents: 11",
		"prod/Deployment/auth-api",
		"prod/Deployment/payments-api",
		"prod/Deployment/users-api",
	} {
		if !strings.Contains(userMsg, wantSubstr) {
			t.Fatalf("correlated user prompt missing %q:\n%s", wantSubstr, userMsg)
		}
	}
}

func TestV160EvalOwnershipACLAndMultiClusterFleetInvariants(t *testing.T) {
	t.Parallel()

	fixedNow := func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

	// 1. Ownership ACL + multi-approval fixture must run at $0.00 without invoking any LLM,
	//    reject spoofed JSON actors, emit authz.denied audit/metrics, enforce 409 on duplicate
	//    vote, and sync 2-of-2 quorum onto the RemediationRun CR.
	aclCases, err := eval.LoadFixtures(filepath.Join("..", "..", "test", "eval", "fixtures", "ownership-acl-multi-approval.yaml"))
	if err != nil {
		t.Fatalf("LoadFixtures ownership-acl: %v", err)
	}
	sentinelACL := &failIfCalledLLMClient{}
	aclRep, err := eval.RunCase(context.Background(), aclCases[0], eval.RunOptions{
		LLMClient: sentinelACL,
		Now:       fixedNow,
	})
	if err != nil {
		t.Fatalf("RunCase ownership-acl: %v", err)
	}
	if sentinelACL.called {
		t.Fatal("expected ownership-acl eval to never invoke LLM")
	}
	if !aclRep.Passed || aclRep.OwnershipACL == nil {
		t.Fatalf("expected ownership-acl eval to pass, got assertions=%+v err=%q", aclRep.Assertions, aclRep.Error)
	}
	if aclRep.OwnershipACL.CRApprovalCount != 2 || aclRep.OwnershipACL.ApprovalDecidedAudits < 1 {
		t.Fatalf("expected CR approval count=2 and approval.decided audit, got %+v", aclRep.OwnershipACL)
	}
	if len(aclRep.OwnershipACL.FinalApprovers) != 2 || aclRep.OwnershipACL.FinalApprovers[0] != "bob@example.com" || aclRep.OwnershipACL.FinalApprovers[1] != "carol@example.com" {
		t.Fatalf("expected verified approvers [bob@example.com carol@example.com], got %v", aclRep.OwnershipACL.FinalApprovers)
	}

	// Verify assertion failure detection when expected step status mismatches.
	badACL := aclCases[0]
	badACL.Assertions.ExpectedACLStepStatuses = map[string]int{"duplicate_vote": 200}
	badACLRep, err := eval.RunCase(context.Background(), badACL, eval.RunOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("RunCase mismatched ownership-acl: %v", err)
	}
	if badACLRep.Passed {
		t.Fatal("expected ownership-acl eval to fail when expectedAclStepStatuses mismatches")
	}

	// 2. Multi-cluster + Fleet sync fixture must run at $0.00 without invoking any LLM,
	//    hard-deny remote Secrets, enforce AllowedNamespaces, redact secrets on /api/v1/clusters,
	//    and execute full Hub/Spoke remote approval and ack.
	mcfCases, err := eval.LoadFixtures(filepath.Join("..", "..", "test", "eval", "fixtures", "multicluster-and-fleet-sync.yaml"))
	if err != nil {
		t.Fatalf("LoadFixtures multicluster-and-fleet: %v", err)
	}
	sentinelMCF := &failIfCalledLLMClient{}
	mcfRep, err := eval.RunCase(context.Background(), mcfCases[0], eval.RunOptions{
		LLMClient: sentinelMCF,
		Now:       fixedNow,
	})
	if err != nil {
		t.Fatalf("RunCase multicluster-and-fleet: %v", err)
	}
	if sentinelMCF.called {
		t.Fatal("expected multicluster-and-fleet eval to never invoke LLM")
	}
	if !mcfRep.Passed || mcfRep.MultiClusterFleet == nil {
		t.Fatalf("expected multicluster-and-fleet eval to pass, got assertions=%+v err=%q", mcfRep.Assertions, mcfRep.Error)
	}
	if mcfRep.MultiClusterFleet.FleetCommandsQueuedMetric < 1 || mcfRep.MultiClusterFleet.FleetCommandsAckedMetric < 1 {
		t.Fatalf("expected queued and acked fleet command metrics >= 1, got %+v", mcfRep.MultiClusterFleet)
	}
	if mcfRep.MultiClusterFleet.HubFleetAuditEventCount < 2 || mcfRep.MultiClusterFleet.SpokeFleetAuditEventCount < 1 {
		t.Fatalf("expected hub and spoke fleet audit events, got %+v", mcfRep.MultiClusterFleet)
	}

	// Verify assertion failure detection when cluster probe outcome mismatches.
	badMCF := mcfCases[0]
	badMCF.Assertions.ExpectedClusterProbeStatuses = map[string]string{"remote_secret_hard_denied": "allowed"}
	badMCFRep, err := eval.RunCase(context.Background(), badMCF, eval.RunOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("RunCase mismatched multicluster-and-fleet: %v", err)
	}
	if badMCFRep.Passed {
		t.Fatal("expected multicluster-and-fleet eval to fail when expectedClusterProbeStatuses mismatches")
	}
}
