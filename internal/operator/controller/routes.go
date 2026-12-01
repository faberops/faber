package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const (
	// AnnotationTriggerDepth tracks follow-up TriggerPolicy fan-out depth to prevent cycles.
	AnnotationTriggerDepth = trigger.AnnotationTriggerDepth
	// MaxTriggerPolicyDepth caps follow-up policy fan-out at 1 hop.
	MaxTriggerPolicyDepth = trigger.MaxTriggerDepth
)

// NotifyRequest carries structured notification payload for a Notify route.
type NotifyRequest struct {
	RuleName     string                             `json:"ruleName"`
	Target       string                             `json:"target"`
	Policy       string                             `json:"policy"`
	Namespace    string                             `json:"namespace,omitempty"`
	RunName      string                             `json:"runName"`
	RunID        string                             `json:"runId"`
	Output       json.RawMessage                    `json:"output"`
	Targets      []faberv1alpha1.NotificationTarget `json:"-"`
	TriggerDepth int                                `json:"-"`
}

// Notifier dispatches structured notifications for Notify routes.
type Notifier interface {
	Notify(ctx context.Context, req NotifyRequest) error
}

// EmitCloudEventRequest carries CloudEvents v1.0 emission details.
type EmitCloudEventRequest struct {
	RuleName     string
	Target       string
	Policy       string
	RunName      string
	RunID        string
	Output       json.RawMessage
	TriggerDepth int
}

// CloudEventEmitter emits CloudEvents v1.0 payloads for EmitCloudEvent routes.
type CloudEventEmitter interface {
	Emit(ctx context.Context, req EmitCloudEventRequest) error
}

// PRSinkRequest carries validated run output and Tier 1 diff artifacts to the
// GitHub GraphQL PR sink.
type PRSinkRequest struct {
	Repository           *faberv1alpha1.GitOpsRepository
	Policy               *faberv1alpha1.MaintenancePolicy
	Run                  *faberv1alpha1.RemediationRun
	Output               json.RawMessage
	Draft                bool
	Labels               []string
	VerifierSummary      string
	VerifierModel        string
	Diff                 *sandbox.DiffResult
	Validation           *sandbox.ValidationResult
	DiffArtifactID       string
	ValidationArtifactID string
}

// PRSink is the Stage 2 hook for creating or updating signed GitHub pull requests.
type PRSink interface {
	OpenOrUpdatePR(ctx context.Context, req PRSinkRequest) (*faberv1alpha1.PullRequestStatus, error)
}

// RouteExecutor evaluates deterministic CEL post-run routes on RemediationRun completion.
type RouteExecutor struct {
	K8sClient  client.Client
	CEL        *trigger.CELEvaluator
	Store      store.EventHub
	Metrics    *observability.Metrics
	Audit      *observability.AuditLogger
	Notifier   Notifier
	Emitter    CloudEventEmitter
	PRSink     PRSink
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// Execute evaluates every rule in policy.Spec.Routes against outputJSON and runs
// all matching deterministic actions.
func (e *RouteExecutor) Execute(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	outputJSON []byte,
) error {
	return e.ExecuteWithTier1(ctx, repo, policy, run, outputJSON, nil)
}

// EvaluateMatchingRoutes evaluates every effective route rule for policy against
// outputJSON and returns the ordered subset of rules whose CEL condition matched.
func EvaluateMatchingRoutes(
	celEval *trigger.CELEvaluator,
	policy *faberv1alpha1.MaintenancePolicy,
	outputJSON []byte,
) ([]faberv1alpha1.RouteRule, error) {
	_, effectiveRoutes := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(policy)
	if policy == nil || len(effectiveRoutes) == 0 {
		return nil, nil
	}
	if celEval == nil {
		var err error
		celEval, err = trigger.NewCELEvaluator()
		if err != nil {
			return nil, err
		}
	}
	var outputMap map[string]any
	if len(outputJSON) > 0 {
		if err := json.Unmarshal(outputJSON, &outputMap); err != nil {
			outputMap = map[string]any{}
		}
	}
	var matched []faberv1alpha1.RouteRule
	for _, rule := range effectiveRoutes {
		ok, err := celEval.EvalRouteWhen(rule.When, outputMap)
		if err != nil {
			return nil, fmt.Errorf("route %q cel evaluation: %w", rule.Name, err)
		}
		if ok {
			matched = append(matched, rule)
		}
	}
	return matched, nil
}

// AnyRouteRequiresApproval reports whether any matched route requires human approval.
func AnyRouteRequiresApproval(rules []faberv1alpha1.RouteRule) bool {
	for _, rule := range rules {
		if rule.RequireApproval {
			return true
		}
	}
	return false
}

// ExecuteWithTier1 evaluates every rule in policy.Spec.Routes against outputJSON
// with optional validated Tier 1 sandbox diff and validation results.
func (e *RouteExecutor) ExecuteWithTier1(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	outputJSON []byte,
	tier1 *Tier1ExecutionResult,
) error {
	matched, err := EvaluateMatchingRoutes(e.CEL, policy, outputJSON)
	if err != nil {
		return err
	}
	return e.ExecuteRulesWithTier1(ctx, repo, policy, run, outputJSON, tier1, matched)
}

// ExecuteRulesWithTier1 executes a pre-evaluated slice of matched route rules
// with optional validated Tier 1 sandbox diff and validation results.
func (e *RouteExecutor) ExecuteRulesWithTier1(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	outputJSON []byte,
	tier1 *Tier1ExecutionResult,
	rules []faberv1alpha1.RouteRule,
) error {
	if policy == nil || len(rules) == 0 {
		return nil
	}

	logger := e.Logger
	if logger == nil {
		logger = slog.Default()
	}

	for _, rule := range rules {
		switch rule.Action {
		case faberv1alpha1.RouteActionNotify:
			req := NotifyRequest{
				RuleName:     rule.Name,
				Target:       rule.Target,
				Policy:       policy.Name,
				Namespace:    policy.Namespace,
				RunName:      run.Name,
				RunID:        run.Status.TranscriptRef,
				Output:       json.RawMessage(outputJSON),
				Targets:      policy.Spec.Notifications,
				TriggerDepth: parseRunTriggerDepth(run),
			}
			if err := e.dispatchNotify(ctx, req, logger); err != nil {
				return fmt.Errorf("route %q notify: %w", rule.Name, err)
			}

		case faberv1alpha1.RouteActionEmitCloudEvent:
			req := EmitCloudEventRequest{
				RuleName:     rule.Name,
				Target:       rule.Target,
				Policy:       policy.Name,
				RunName:      run.Name,
				RunID:        run.Status.TranscriptRef,
				Output:       json.RawMessage(outputJSON),
				TriggerDepth: parseRunTriggerDepth(run),
			}
			if err := e.dispatchCloudEvent(ctx, req, logger); err != nil {
				return fmt.Errorf("route %q emit cloudevent: %w", rule.Name, err)
			}

		case faberv1alpha1.RouteActionTriggerPolicy:
			if err := e.dispatchTriggerPolicy(ctx, rule, policy, run, outputJSON, logger); err != nil {
				return fmt.Errorf("route %q trigger policy: %w", rule.Name, err)
			}

		case faberv1alpha1.RouteActionOpenPR:
			if err := e.dispatchOpenPR(ctx, rule, repo, policy, run, outputJSON, tier1, logger); err != nil {
				return fmt.Errorf("route %q open pr: %w", rule.Name, err)
			}
		}
	}
	return nil
}

func (e *RouteExecutor) dispatchNotify(ctx context.Context, req NotifyRequest, logger *slog.Logger) error {
	if e.Notifier != nil {
		return e.Notifier.Notify(ctx, req)
	}
	if strings.HasPrefix(req.Target, "http://") || strings.HasPrefix(req.Target, "https://") {
		headers := map[string]string{
			trigger.HeaderTriggerDepth: strconv.Itoa(req.TriggerDepth + 1),
		}
		if err := e.postJSON(ctx, req.Target, "application/json", req, headers); err != nil {
			return err
		}
	}
	logger.Info("dispatched route notification",
		slog.String("rule", req.RuleName),
		slog.String("target", req.Target),
		slog.String("policy", req.Policy),
		slog.String("run", req.RunName),
	)
	e.publishRouteEvent(ctx, req.RunID, req.Policy, "route.notify", req)
	return nil
}

func (e *RouteExecutor) dispatchCloudEvent(ctx context.Context, req EmitCloudEventRequest, logger *slog.Logger) error {
	if e.Emitter != nil {
		return e.Emitter.Emit(ctx, req)
	}
	var data any
	if err := json.Unmarshal(req.Output, &data); err != nil {
		data = string(req.Output)
	}
	ce := map[string]any{
		"specversion":     "1.0",
		"id":              uuid.NewString(),
		"source":          "faber/policy/" + req.Policy,
		"type":            "faber.remediation.completed",
		"subject":         req.RunName,
		"time":            time.Now().UTC().Format(time.RFC3339),
		"datacontenttype": "application/json",
		"data":            data,
	}
	if strings.HasPrefix(req.Target, "http://") || strings.HasPrefix(req.Target, "https://") {
		headers := map[string]string{
			trigger.HeaderTriggerDepth: strconv.Itoa(req.TriggerDepth + 1),
		}
		if err := e.postJSON(ctx, req.Target, "application/cloudevents+json", ce, headers); err != nil {
			return err
		}
	}
	logger.Info("emitted route cloudevent",
		slog.String("rule", req.RuleName),
		slog.String("target", req.Target),
		slog.String("policy", req.Policy),
		slog.String("run", req.RunName),
	)
	e.publishRouteEvent(ctx, req.RunID, req.Policy, "route.cloudevent", ce)
	return nil
}

func (e *RouteExecutor) dispatchTriggerPolicy(
	ctx context.Context,
	rule faberv1alpha1.RouteRule,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	outputJSON []byte,
	logger *slog.Logger,
) error {
	if strings.TrimSpace(rule.Target) == "" {
		return fmt.Errorf("target policy name is required")
	}

	currentDepth := 0
	if run.Annotations != nil {
		if raw, ok := run.Annotations[AnnotationTriggerDepth]; ok {
			if parsed, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && parsed >= 0 {
				currentDepth = parsed
			}
		}
	}

	maxDepth := int(rule.MaxDepth)
	if maxDepth <= 0 || maxDepth > MaxTriggerPolicyDepth {
		maxDepth = MaxTriggerPolicyDepth
	}
	if currentDepth >= maxDepth {
		logger.Info("skipping follow-up TriggerPolicy because maxDepth reached",
			slog.String("rule", rule.Name),
			slog.String("target", rule.Target),
			slog.Int("current_depth", currentDepth),
			slog.Int("max_depth", maxDepth),
		)
		e.publishRouteEvent(ctx, run.Status.TranscriptRef, policy.Name, "route.trigger_policy.skipped", map[string]any{
			"rule":         rule.Name,
			"target":       rule.Target,
			"currentDepth": currentDepth,
			"maxDepth":     maxDepth,
		})
		return nil
	}

	if e.K8sClient == nil {
		return fmt.Errorf("k8s client is required to create follow-up RemediationRun")
	}

	followUpName := makeFollowUpRunName(rule.Target)
	followUp := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      followUpName,
			Namespace: run.Namespace,
			Labels: map[string]string{
				trigger.LabelPolicy:        rule.Target,
				trigger.LabelTriggerSource: "policy",
			},
			Annotations: map[string]string{
				AnnotationTriggerDepth: strconv.Itoa(currentDepth + 1),
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: rule.Target},
			TriggerSource: "policy",
			DedupeKey:     run.Spec.DedupeKey,
			DryRun:        run.Spec.DryRun,
			Input:         &apiextensionsv1.JSON{Raw: append([]byte(nil), outputJSON...)},
		},
	}
	if err := e.K8sClient.Create(ctx, followUp); err != nil {
		return fmt.Errorf("create follow-up RemediationRun for policy %q: %w", rule.Target, err)
	}
	e.publishRouteEvent(ctx, run.Status.TranscriptRef, policy.Name, "route.trigger_policy", map[string]any{
		"rule":        rule.Name,
		"target":      rule.Target,
		"followUpRun": followUpName,
		"depth":       currentDepth + 1,
	})
	return nil
}

func (e *RouteExecutor) dispatchOpenPR(
	ctx context.Context,
	rule faberv1alpha1.RouteRule,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	outputJSON []byte,
	tier1 *Tier1ExecutionResult,
	logger *slog.Logger,
) error {
	start := time.Now()
	if e.PRSink == nil {
		run.Status.PR = &faberv1alpha1.PullRequestStatus{
			State: faberv1alpha1.PullRequestStateSkipped,
		}
		if e.Metrics != nil {
			e.Metrics.IncPR(policy.Name, observability.PRActionSkipped, false)
		}
		e.recordPRSyncStep(ctx, run.Status.TranscriptRef, policy.Name, run.Status.PR, nil, time.Since(start), logger)
		e.publishRouteEvent(ctx, run.Status.TranscriptRef, policy.Name, "route.open_pr.skipped", map[string]any{
			"dryRun":     run.Spec.DryRun,
			"sinkLoaded": false,
		})
		return nil
	}

	sinkReq := PRSinkRequest{
		Repository: repo,
		Policy:     policy,
		Run:        run,
		Output:     json.RawMessage(outputJSON),
		Draft:      rule.Draft,
		Labels:     append([]string(nil), rule.Labels...),
	}
	if tier1 != nil {
		sinkReq.Diff = tier1.Diff
		sinkReq.Validation = tier1.Validation
		sinkReq.DiffArtifactID = tier1.DiffArtifactID
		sinkReq.ValidationArtifactID = tier1.ValidationArtifactID
		sinkReq.VerifierSummary = tier1.VerifierSummary
		sinkReq.VerifierModel = tier1.VerifierModel
	}

	prStatus, err := e.PRSink.OpenOrUpdatePR(ctx, sinkReq)
	if err != nil {
		run.Status.PR = &faberv1alpha1.PullRequestStatus{State: faberv1alpha1.PullRequestStateFailed}
		e.recordPRSyncStep(ctx, run.Status.TranscriptRef, policy.Name, run.Status.PR, err, time.Since(start), logger)
		e.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventPRSynced,
			Namespace: run.Namespace,
			Policy:    policy.Name,
			RunID:     run.Status.TranscriptRef,
			Outcome:   "failed",
			Reason:    err.Error(),
			Details: map[string]any{
				"dryRun": run.Spec.DryRun,
			},
		})
		return err
	}
	run.Status.PR = prStatus
	e.recordPRSyncStep(ctx, run.Status.TranscriptRef, policy.Name, prStatus, nil, time.Since(start), logger)
	e.publishRouteEvent(ctx, run.Status.TranscriptRef, policy.Name, "route.open_pr", prStatus)
	var commitSHA, prURL, prOutcome, prBranch string
	var prNumber int32
	var prVerified bool
	if prStatus != nil {
		commitSHA = prStatus.CommitSHA
		prURL = prStatus.URL
		prOutcome = string(prStatus.State)
		prBranch = prStatus.Branch
		prNumber = prStatus.Number
		prVerified = prStatus.Verified
	}
	e.Audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventPRSynced,
		Namespace: run.Namespace,
		Policy:    policy.Name,
		RunID:     run.Status.TranscriptRef,
		Outcome:   prOutcome,
		CommitSHA: commitSHA,
		PRURL:     prURL,
		Details: map[string]any{
			"number":   prNumber,
			"branch":   prBranch,
			"verified": prVerified,
			"dryRun":   run.Spec.DryRun,
		},
	})
	return nil
}

func (e *RouteExecutor) recordPRSyncStep(
	ctx context.Context,
	runID, policyName string,
	prStatus *faberv1alpha1.PullRequestStatus,
	syncErr error,
	dur time.Duration,
	logger *slog.Logger,
) {
	fullStore, ok := e.Store.(store.Store)
	if !ok || runID == "" {
		return
	}
	payloadMap := map[string]any{}
	if prStatus != nil {
		payloadMap["url"] = prStatus.URL
		payloadMap["number"] = prStatus.Number
		payloadMap["branch"] = prStatus.Branch
		payloadMap["commitSha"] = prStatus.CommitSHA
		payloadMap["verified"] = prStatus.Verified
		payloadMap["state"] = prStatus.State
	}
	if syncErr != nil {
		payloadMap["error"] = syncErr.Error()
	}
	appendStepAndPublish(ctx, fullStore, logger, policyName, &store.RunStep{
		RunID:       runID,
		Kind:        store.StepKindPRSync,
		Name:        "github_pr_sync",
		PayloadJSON: marshalJSONOrEmpty(payloadMap),
		DurationMs:  dur.Milliseconds(),
	})
}

func (e *RouteExecutor) postJSON(ctx context.Context, url, contentType string, payload any, extraHeaders map[string]string) (err error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	hc := e.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			err = fmt.Errorf("close route http body: %w", closeErr)
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("route target %q returned http %d", url, resp.StatusCode)
	}
	return nil
}

func (e *RouteExecutor) publishRouteEvent(ctx context.Context, runID, policyName, eventType string, payload any) {
	if e.Store == nil || runID == "" {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if _, pubErr := e.Store.Publish(ctx, store.RunEvent{
		RunID:       runID,
		PolicyName:  policyName,
		Type:        eventType,
		PayloadJSON: string(raw),
	}); pubErr != nil && e.Logger != nil {
		e.Logger.Warn("publish route event failed", slog.String("type", eventType), slog.Any("error", pubErr))
	}
}

func parseRunTriggerDepth(run *faberv1alpha1.RemediationRun) int {
	if run == nil || run.Annotations == nil {
		return 0
	}
	raw, ok := run.Annotations[AnnotationTriggerDepth]
	if !ok {
		return 0
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || parsed < 0 {
		return 0
	}
	return parsed
}

func makeFollowUpRunName(policyName string) string {
	prefix := strings.ToLower(strings.TrimSpace(policyName))
	if len(prefix) > 48 {
		prefix = prefix[:48]
	}
	prefix = strings.TrimRight(prefix, "-")
	if prefix == "" {
		prefix = "run"
	}
	return prefix + "-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
}
