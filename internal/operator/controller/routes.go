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

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const (
	// AnnotationTriggerDepth tracks follow-up fan-out depth to prevent cycles.
	AnnotationTriggerDepth = trigger.AnnotationTriggerDepth
)

// NotifyRequest carries structured notification payload for a notify route.
type NotifyRequest struct {
	RuleName     string                   `json:"ruleName"`
	Target       string                   `json:"target"`
	Policy       string                   `json:"policy"`
	Namespace    string                   `json:"namespace,omitempty"`
	RunName      string                   `json:"runName"`
	RunID        string                   `json:"runId"`
	Output       json.RawMessage          `json:"output"`
	Connectors   []faberv1beta1.Connector `json:"-"`
	TriggerDepth int                      `json:"-"`
}

// Notifier dispatches structured notifications for notify routes.
type Notifier interface {
	Notify(ctx context.Context, req NotifyRequest) error
}

// PRSinkRequest carries validated run output and Tier 1 diff artifacts to the
// forge PR sink.
type PRSinkRequest struct {
	Repository           *faberv1beta1.Repository
	Automation           *faberv1beta1.Automation
	Run                  *faberv1beta1.AutomationRun
	Output               json.RawMessage
	Title                string
	Draft                bool
	Labels               []string
	VerifierSummary      string
	VerifierModel        string
	VerifiedRunName      string
	VerdictDigest        string
	RenderedDiffSummary  string
	UpstreamSummary      string
	FanOutImpactMatrix   string
	Diff                 *sandbox.DiffResult
	Validation           *sandbox.ValidationResult
	DiffArtifactID       string
	ValidationArtifactID string
}

// PRSink opens or updates signed pull requests for an AutomationRun.
type PRSink interface {
	OpenOrUpdatePR(ctx context.Context, req PRSinkRequest) (*faberv1beta1.PullRequestStatus, error)
}

// MatchedPlaybookRoute pairs a matched PlaybookRoute with its resolved PlaybookAction.
type MatchedPlaybookRoute struct {
	Route  faberv1beta1.PlaybookRoute
	Action faberv1beta1.PlaybookAction
}

// RouteExecutor dispatches non-router helpers (Notify and PRSink adapters) and
// holds shared CEL/store/metrics handles for route evaluation.
type RouteExecutor struct {
	K8sClient  client.Client
	CEL        *trigger.CELEvaluator
	Store      store.EventHub
	Metrics    *observability.Metrics
	Audit      *observability.AuditLogger
	Notifier   Notifier
	PRSink     PRSink
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// EvaluateMatchingRoutes evaluates Playbook.Spec.Routes against structured LLM
// output using CEL and returns every matching route paired with its declared
// PlaybookAction.
func EvaluateMatchingRoutes(
	celEval *trigger.CELEvaluator,
	playbook *faberv1beta1.Playbook,
	output []byte,
) ([]MatchedPlaybookRoute, error) {
	if playbook == nil || len(playbook.Spec.Routes) == 0 {
		return nil, nil
	}
	if celEval == nil {
		var err error
		celEval, err = trigger.NewCELEvaluator()
		if err != nil {
			return nil, fmt.Errorf("controller: init CEL evaluator for routes: %w", err)
		}
	}

	var outputMap map[string]any
	if len(output) > 0 {
		if err := json.Unmarshal(output, &outputMap); err != nil {
			return nil, fmt.Errorf("controller: decode run output for route matching: %w", err)
		}
	}
	if outputMap == nil {
		outputMap = map[string]any{}
	}

	actionByName := make(map[string]faberv1beta1.PlaybookAction, len(playbook.Spec.Actions))
	for _, act := range playbook.Spec.Actions {
		actionByName[strings.TrimSpace(act.Name)] = act
	}

	var matched []MatchedPlaybookRoute
	for _, route := range playbook.Spec.Routes {
		ok, err := celEval.EvalRouteWhen(route.When, outputMap)
		if err != nil {
			return nil, fmt.Errorf("controller: evaluate route %q condition: %w", route.Name, err)
		}
		if !ok {
			continue
		}
		actName := strings.TrimSpace(route.Action)
		if strings.EqualFold(actName, "noop") {
			matched = append(matched, MatchedPlaybookRoute{
				Route: route,
				Action: faberv1beta1.PlaybookAction{
					Name:    "noop",
					Kind:    "noop",
					Ceiling: faberv1beta1.TrustLevelAuto,
				},
			})
			continue
		}
		act, exists := actionByName[actName]
		if !exists {
			return nil, fmt.Errorf("controller: route %q references unknown action %q", route.Name, actName)
		}
		matched = append(matched, MatchedPlaybookRoute{
			Route:  route,
			Action: act,
		})
	}
	return matched, nil
}

func (e *RouteExecutor) dispatchNotify(ctx context.Context, req NotifyRequest, logger *slog.Logger) error {
	if e != nil && e.Notifier != nil {
		return e.Notifier.Notify(ctx, req)
	}
	target := strings.TrimSpace(req.Target)
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		return e.postJSON(ctx, target, "application/json", req, nil)
	}
	if logger != nil {
		logger.Info("notify route matched with no notifier configured",
			slog.String("rule", req.RuleName),
			slog.String("automation", req.Policy),
			slog.String("run_id", req.RunID),
		)
	}
	return nil
}

func (e *RouteExecutor) postJSON(ctx context.Context, targetURL, contentType string, payload any, extraHeaders map[string]string) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("controller: marshal route payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("controller: build route HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	hc := http.DefaultClient
	if e != nil && e.HTTPClient != nil {
		hc = e.HTTPClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("controller: send route HTTP request: %w", err)
	}
	defer func() {
		if cErr := resp.Body.Close(); cErr != nil && e != nil && e.Logger != nil {
			e.Logger.Debug("close route HTTP response body failed", slog.Any("error", cErr))
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("controller: route target %s returned HTTP %d", targetURL, resp.StatusCode)
	}
	return nil
}

func parseRunTriggerDepth(run *faberv1beta1.AutomationRun) int {
	if run == nil || run.Annotations == nil {
		return 0
	}
	raw := strings.TrimSpace(run.Annotations[AnnotationTriggerDepth])
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

var _ = time.Now
