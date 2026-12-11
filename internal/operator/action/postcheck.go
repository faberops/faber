package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const (
	// DefaultPostCheckTimeout is the default verification window when PostCheckConfig.Timeout is unset.
	DefaultPostCheckTimeout = 3 * time.Minute
	// DefaultPostCheckPollInterval is the default delay between recovery polling attempts.
	DefaultPostCheckPollInterval = 5 * time.Second
	// DefaultPostCheckHTTPTimeout bounds individual HTTP and Prometheus recovery probes.
	DefaultPostCheckHTTPTimeout = 10 * time.Second

	maxPostCheckBodyBytes = 256 * 1024
)

// PostCheckHTTPProbe evaluates a CEL expression against an HTTP endpoint response.
type PostCheckHTTPProbe struct {
	URL      string
	Method   string
	PassWhen string
}

// PostCheckPrometheusProbe evaluates a CEL expression against a Prometheus instant query.
type PostCheckPrometheusProbe struct {
	URL      string
	Query    string
	PassWhen string
}

// PostCheckConfig holds resolved v1beta1 post-action verification configuration
// derived from ActionRollback and PlaybookPreCheck plus any resolved Connector endpoint.
type PostCheckConfig struct {
	Enabled    bool
	Delay      time.Duration
	Timeout    time.Duration
	OnFailure  faberv1beta1.PostCheckFailureAction
	Kubernetes *faberv1beta1.K8sPreCheck
	HTTP       *PostCheckHTTPProbe
	Prometheus *PostCheckPrometheusProbe
}

// PostCheckStatus enumerates high-level post-action verification results.
type PostCheckStatus string

const (
	// PostCheckStatusPassed indicates all post-action recovery predicates evaluated true.
	PostCheckStatusPassed PostCheckStatus = "passed"
	// PostCheckStatusFailed indicates post-action verification observed a regression or error.
	PostCheckStatusFailed PostCheckStatus = "failed"
	// PostCheckStatusTimeout indicates recovery predicates did not pass before timeout.
	PostCheckStatusTimeout PostCheckStatus = "timeout"
	// PostCheckStatusSkipped indicates postCheck was nil or disabled.
	PostCheckStatusSkipped PostCheckStatus = "skipped"
)

// PostCheckOutcome captures the outcome of post-action verification and any
// automatic rollback or trust demotion triggered on failure.
type PostCheckOutcome struct {
	Status        PostCheckStatus
	Passed        bool
	RolledBack    bool
	DemotedToHITL bool
	Message       string
	EvaluatedAt   time.Time
}

// ToVerificationStatus converts PostCheckOutcome to a compact AutomationRunStatus.Verification.
func (o *PostCheckOutcome) ToVerificationStatus() *faberv1beta1.VerificationStatus {
	if o == nil {
		return nil
	}
	msg := strings.TrimSpace(o.Message)
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	ts := metav1.NewTime(o.EvaluatedAt.UTC())
	var state faberv1beta1.VerificationState
	switch {
	case o.Status == PostCheckStatusSkipped:
		state = faberv1beta1.VerificationStateSkipped
	case o.Passed:
		state = faberv1beta1.VerificationStateVerified
	case o.RolledBack:
		state = faberv1beta1.VerificationStateReverted
	default:
		state = faberv1beta1.VerificationStateFailed
	}
	return &faberv1beta1.VerificationStatus{
		State:     state,
		CheckedAt: &ts,
		Message:   msg,
	}
}

// RollbackFunc executes automated rollback for a completed action (for example
// restoring a K8sAction RollbackSnapshot or opening a revert PR).
type RollbackFunc func(ctx context.Context) error

// K8sObjectLister lists Kubernetes objects as unstructured JSON-compatible maps
// for deterministic CEL recovery checks.
type K8sObjectLister interface {
	ListObjects(ctx context.Context, apiVersion, kind, namespace string, selector *metav1.LabelSelector) ([]map[string]any, error)
}

// PostCheckRunnerConfig configures a PostCheckRunner.
type PostCheckRunnerConfig struct {
	DynamicClient                  dynamic.Interface
	RESTMapper                     meta.RESTMapper
	Clientset                      kubernetes.Interface
	K8sLister                      K8sObjectLister
	HTTPClient                     *http.Client
	AllowPrivateNetworksForTesting bool
	PollInterval                   time.Duration
	Now                            func() time.Time
}

// PostCheckRunOptions provides per-execution callbacks and optional auth tokens
// for PostCheckRunner.Run.
type PostCheckRunOptions struct {
	HTTPAuthToken       string
	PrometheusAuthToken string
	Rollback            RollbackFunc
	OnDemote            func(ctx context.Context, outcome *PostCheckOutcome) error
}

// PostCheckRunner waits postCheck.Delay, polls configured Kubernetes, HTTP or
// Prometheus CEL recovery predicates until pass or postCheck.Timeout, and runs
// automated rollback and earned trust demotion on regression.
type PostCheckRunner struct {
	k8sLister    K8sObjectLister
	httpClient   *http.Client
	pollInterval time.Duration
	now          func() time.Time

	celEnv *cel.Env
	mu     sync.RWMutex
	cache  map[string]cel.Program
}

// NewPostCheckRunner constructs a PostCheckRunner with compiled CEL support.
func NewPostCheckRunner(cfg PostCheckRunnerConfig) (*PostCheckRunner, error) {
	celEnv, err := cel.NewEnv(
		cel.Variable("items", cel.DynType),
		cel.Variable("count", cel.IntType),
		cel.Variable("status", cel.IntType),
		cel.Variable("body", cel.StringType),
		cel.Variable("json", cel.DynType),
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("value", cel.DoubleType),
		cel.Variable("values", cel.ListType(cel.DoubleType)),
		cel.Variable("results", cel.DynType),
	)
	if err != nil {
		return nil, fmt.Errorf("action: init postCheck cel env: %w", err)
	}

	lister := cfg.K8sLister
	if lister == nil {
		if cfg.DynamicClient != nil {
			lister = &dynamicK8sLister{
				client:     cfg.DynamicClient,
				restMapper: cfg.RESTMapper,
			}
		} else if cfg.Clientset != nil {
			lister = &clientsetK8sLister{cs: cfg.Clientset}
		}
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = newSSRFGuardedHTTPClient(DefaultPostCheckHTTPTimeout, cfg.AllowPrivateNetworksForTesting, nil)
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPostCheckPollInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &PostCheckRunner{
		k8sLister:    lister,
		httpClient:   hc,
		pollInterval: pollInterval,
		now:          nowFn,
		celEnv:       celEnv,
		cache:        make(map[string]cel.Program),
	}, nil
}

// Run executes post-action verification according to cfg and invokes rollback
// and/or demotion according to cfg.OnFailure when verification fails or times out.
func (r *PostCheckRunner) Run(
	ctx context.Context,
	cfg *PostCheckConfig,
	opts PostCheckRunOptions,
) (*PostCheckOutcome, error) {
	if cfg == nil || !cfg.Enabled {
		return &PostCheckOutcome{
			Status:      PostCheckStatusSkipped,
			Passed:      true,
			Message:     "post-action verification disabled",
			EvaluatedAt: r.now().UTC(),
		}, nil
	}

	if cfg.Kubernetes == nil && cfg.HTTP == nil && cfg.Prometheus == nil {
		return nil, errors.New("action: postCheck enabled but no kubernetes, http, or prometheus probe configured")
	}

	if cfg.Delay > 0 {
		if err := waitWithContext(ctx, cfg.Delay); err != nil {
			return nil, fmt.Errorf("action: postCheck delay cancelled: %w", err)
		}
	}

	timeout := DefaultPostCheckTimeout
	if cfg.Timeout > 0 {
		timeout = cfg.Timeout
	}
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		lastReason string
		lastErr    error
	)

	for {
		passed, reason, err := r.evaluateAll(pollCtx, cfg, opts)
		if err == nil && passed {
			return &PostCheckOutcome{
				Status:      PostCheckStatusPassed,
				Passed:      true,
				Message:     "post-action verification confirmed recovery",
				EvaluatedAt: r.now().UTC(),
			}, nil
		}
		lastReason = reason
		lastErr = err

		if pollCtx.Err() != nil {
			break
		}
		if waitErr := waitWithContext(pollCtx, r.pollInterval); waitErr != nil {
			break
		}
	}

	if ctx.Err() != nil {
		return nil, fmt.Errorf("action: postCheck cancelled: %w", ctx.Err())
	}

	status := PostCheckStatusTimeout
	failMsg := "post-action verification timed out before recovery predicate passed"
	if lastErr != nil {
		status = PostCheckStatusFailed
		failMsg = fmt.Sprintf("post-action verification failed: %v", lastErr)
	} else if strings.TrimSpace(lastReason) != "" {
		failMsg = fmt.Sprintf("post-action verification timed out: %s", lastReason)
	}

	return r.handleFailure(ctx, cfg, opts, status, failMsg)
}

func (r *PostCheckRunner) handleFailure(
	ctx context.Context,
	cfg *PostCheckConfig,
	opts PostCheckRunOptions,
	status PostCheckStatus,
	failMsg string,
) (*PostCheckOutcome, error) {
	onFailure := cfg.OnFailure
	if onFailure == "" {
		onFailure = faberv1beta1.PostCheckFailureRollbackAndDemote
	}

	outcome := &PostCheckOutcome{
		Status:      status,
		Passed:      false,
		Message:     failMsg,
		EvaluatedAt: r.now().UTC(),
	}

	var errs []error
	switch onFailure {
	case faberv1beta1.PostCheckFailureAlert:
		outcome.Message = failMsg + " (onFailure=alert, no rollback executed)"

	case faberv1beta1.PostCheckFailureRollback:
		if opts.Rollback != nil {
			if rbErr := opts.Rollback(ctx); rbErr != nil {
				errs = append(errs, fmt.Errorf("action: postCheck rollback failed: %w", rbErr))
				outcome.Message = fmt.Sprintf("%s, rollback failed: %v", failMsg, rbErr)
			} else {
				outcome.RolledBack = true
				outcome.Message = failMsg + " (automated rollback completed)"
			}
		} else {
			outcome.Message = failMsg + " (no rollback handler available)"
		}

	case faberv1beta1.PostCheckFailureRollbackAndDemote:
		outcome.DemotedToHITL = true
		if opts.Rollback != nil {
			if rbErr := opts.Rollback(ctx); rbErr != nil {
				errs = append(errs, fmt.Errorf("action: postCheck rollback failed: %w", rbErr))
				outcome.Message = fmt.Sprintf("%s, rollback failed: %v (earned trust demoted)", failMsg, rbErr)
			} else {
				outcome.RolledBack = true
				outcome.Message = failMsg + " (automated rollback completed and earned trust demoted)"
			}
		} else {
			outcome.Message = failMsg + " (earned trust demoted)"
		}
		if opts.OnDemote != nil {
			if demoteErr := opts.OnDemote(ctx, outcome); demoteErr != nil {
				errs = append(errs, fmt.Errorf("action: postCheck demotion callback failed: %w", demoteErr))
			}
		}
	}

	return outcome, errors.Join(errs...)
}

func (r *PostCheckRunner) evaluateAll(
	ctx context.Context,
	cfg *PostCheckConfig,
	opts PostCheckRunOptions,
) (bool, string, error) {
	if cfg.Kubernetes != nil {
		ok, err := r.evalKubernetesCheck(ctx, cfg.Kubernetes)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, fmt.Sprintf("kubernetes check %s/%s passWhen evaluated false", cfg.Kubernetes.APIVersion, cfg.Kubernetes.Kind), nil
		}
	}
	if cfg.HTTP != nil {
		ok, err := r.evalHTTPCheck(ctx, cfg.HTTP, opts.HTTPAuthToken)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, fmt.Sprintf("http check %s passWhen evaluated false", redactWebhookURL(cfg.HTTP.URL)), nil
		}
	}
	if cfg.Prometheus != nil {
		ok, err := r.evalPrometheusCheck(ctx, cfg.Prometheus, opts.PrometheusAuthToken)
		if err != nil {
			return false, "", err
		}
		if !ok {
			return false, "prometheus check passWhen evaluated false", nil
		}
	}
	return true, "", nil
}

func (r *PostCheckRunner) evalKubernetesCheck(ctx context.Context, check *faberv1beta1.K8sPreCheck) (bool, error) {
	if err := validatePostCheckKubernetesResource(check.APIVersion, check.Kind); err != nil {
		return false, err
	}
	if r.k8sLister == nil {
		return false, errors.New("action: postCheck kubernetes client is not configured")
	}
	items, err := r.k8sLister.ListObjects(ctx, check.APIVersion, check.Kind, check.Namespace, check.LabelSelector)
	if err != nil {
		return false, fmt.Errorf("action: postCheck list %s/%s: %w", check.APIVersion, check.Kind, err)
	}
	dynItems := make([]any, len(items))
	for i, item := range items {
		dynItems[i] = item
	}
	return r.evalCELBool(check.PassWhen, map[string]any{
		"items":   dynItems,
		"count":   int64(len(items)),
		"status":  int64(0),
		"body":    "",
		"json":    map[string]any{},
		"headers": map[string]string{},
		"value":   0.0,
		"values":  []float64{},
		"results": []any{},
	})
}

func (r *PostCheckRunner) evalHTTPCheck(ctx context.Context, check *PostCheckHTTPProbe, authToken string) (passed bool, retErr error) {
	method := strings.ToUpper(strings.TrimSpace(check.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawURL := strings.TrimSpace(check.URL)
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return false, sanitizeActionError(fmt.Errorf("action: build postCheck http request: %w", err), authToken)
	}
	if tok := strings.TrimSpace(authToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	// #nosec G704 -- endpoint is explicitly configured via Connector/Playbook and dial-time SSRF guarded
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return false, sanitizeActionError(fmt.Errorf("action: postCheck http probe %s: %w", redactWebhookURL(rawURL), err), authToken)
	}
	defer func() {
		retErr = errors.Join(retErr, resp.Body.Close())
	}()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxPostCheckBodyBytes))
	if err != nil {
		return false, sanitizeActionError(fmt.Errorf("action: read postCheck http body: %w", err), authToken)
	}

	var parsedJSON any = map[string]any{}
	if len(rawBody) > 0 && json.Valid(rawBody) {
		var tmp any
		if unmarshalErr := json.Unmarshal(rawBody, &tmp); unmarshalErr == nil {
			parsedJSON = tmp
		}
	}

	hdrs := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		if len(vals) > 0 {
			hdrs[strings.ToLower(k)] = vals[0]
		}
	}

	return r.evalCELBool(check.PassWhen, map[string]any{
		"items":   []any{},
		"count":   int64(0),
		"status":  int64(resp.StatusCode),
		"body":    string(rawBody),
		"json":    parsedJSON,
		"headers": hdrs,
		"value":   0.0,
		"values":  []float64{},
		"results": []any{},
	})
}

func (r *PostCheckRunner) evalPrometheusCheck(ctx context.Context, check *PostCheckPrometheusProbe, authToken string) (passed bool, retErr error) {
	base := strings.TrimRight(strings.TrimSpace(check.URL), "/")
	endpoint := base + "/api/v1/query?query=" + url.QueryEscape(strings.TrimSpace(check.Query))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, sanitizeActionError(fmt.Errorf("action: build postCheck prometheus request: %w", err), authToken)
	}
	if tok := strings.TrimSpace(authToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	// #nosec G704 -- Prometheus endpoint is explicitly configured via Connector and dial-time SSRF guarded
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return false, sanitizeActionError(fmt.Errorf("action: postCheck prometheus query %s: %w", redactWebhookURL(base), err), authToken)
	}
	defer func() {
		retErr = errors.Join(retErr, resp.Body.Close())
	}()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxPostCheckBodyBytes))
	if err != nil {
		return false, sanitizeActionError(fmt.Errorf("action: read postCheck prometheus body: %w", err), authToken)
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("action: postCheck prometheus returned HTTP %d", resp.StatusCode)
	}

	var promResp struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawBody, &promResp); err != nil {
		return false, fmt.Errorf("action: decode postCheck prometheus response: %w", err)
	}
	if promResp.Status != "success" {
		return false, fmt.Errorf("action: postCheck prometheus error: %s", strings.TrimSpace(promResp.Error))
	}

	values, results, err := extractPrometheusSamples(promResp.Data.ResultType, promResp.Data.Result)
	if err != nil {
		return false, err
	}
	firstVal := 0.0
	if len(values) > 0 {
		firstVal = values[0]
	}

	return r.evalCELBool(check.PassWhen, map[string]any{
		"items":   []any{},
		"count":   int64(len(values)),
		"status":  int64(resp.StatusCode),
		"body":    string(rawBody),
		"json":    map[string]any{},
		"headers": map[string]string{},
		"value":   firstVal,
		"values":  values,
		"results": results,
	})
}

func extractPrometheusSamples(resultType string, raw json.RawMessage) ([]float64, []any, error) {
	switch strings.ToLower(strings.TrimSpace(resultType)) {
	case "scalar":
		var pair []any
		if err := json.Unmarshal(raw, &pair); err != nil {
			return nil, nil, fmt.Errorf("action: decode prometheus scalar: %w", err)
		}
		if len(pair) < 2 {
			return nil, nil, nil
		}
		v, err := parsePromFloat(pair[1])
		if err != nil {
			return nil, nil, err
		}
		return []float64{v}, []any{map[string]any{"value": v}}, nil

	case "vector", "":
		var items []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		}
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, nil, fmt.Errorf("action: decode prometheus vector: %w", err)
		}
		vals := make([]float64, 0, len(items))
		results := make([]any, 0, len(items))
		for _, item := range items {
			if len(item.Value) < 2 {
				continue
			}
			v, err := parsePromFloat(item.Value[1])
			if err != nil {
				return nil, nil, err
			}
			vals = append(vals, v)
			metricMap := make(map[string]any, len(item.Metric))
			for k, mv := range item.Metric {
				metricMap[k] = mv
			}
			results = append(results, map[string]any{
				"metric": metricMap,
				"value":  v,
			})
		}
		return vals, results, nil

	default:
		return nil, nil, fmt.Errorf("action: unsupported prometheus resultType %q", resultType)
	}
}

func parsePromFloat(raw any) (float64, error) {
	switch typed := raw.(type) {
	case string:
		v, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		if err != nil {
			return 0, fmt.Errorf("action: parse prometheus float %q: %w", typed, err)
		}
		return v, nil
	case float64:
		return typed, nil
	default:
		return 0, fmt.Errorf("action: unexpected prometheus sample value type %T", raw)
	}
}

func (r *PostCheckRunner) evalCELBool(expr string, vars map[string]any) (bool, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return false, errors.New("action: postCheck passWhen expression is empty")
	}

	r.mu.RLock()
	prg, ok := r.cache[trimmed]
	r.mu.RUnlock()

	if !ok {
		ast, iss := r.celEnv.Compile(trimmed)
		if iss.Err() != nil {
			return false, fmt.Errorf("action: compile postCheck cel %q: %w", trimmed, iss.Err())
		}
		built, err := r.celEnv.Program(ast)
		if err != nil {
			return false, fmt.Errorf("action: build postCheck cel program: %w", err)
		}
		r.mu.Lock()
		r.cache[trimmed] = built
		r.mu.Unlock()
		prg = built
	}

	val, _, err := prg.Eval(vars)
	if err != nil {
		return false, fmt.Errorf("action: eval postCheck cel: %w", err)
	}
	b, ok := val.Value().(bool)
	if !ok {
		return false, fmt.Errorf("action: postCheck cel returned %T, want bool", val.Value())
	}
	return b, nil
}

var errPostCheckCoreSecretResource = errors.New("action: postCheck kubernetes probe must not inspect core v1 Secret resources")

func validatePostCheckKubernetesResource(apiVersion, kind string) error {
	gv, err := schema.ParseGroupVersion(strings.TrimSpace(apiVersion))
	if err != nil {
		return fmt.Errorf("action: invalid apiVersion %q: %w", apiVersion, err)
	}
	kind = strings.TrimSpace(kind)
	if gv.Group == "" && (strings.EqualFold(kind, "secret") || strings.EqualFold(kind, "secrets")) {
		return errPostCheckCoreSecretResource
	}
	return nil
}

func waitWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type dynamicK8sLister struct {
	client     dynamic.Interface
	restMapper meta.RESTMapper
}

func (l *dynamicK8sLister) resolveGVR(apiVersion, kind string) (schema.GroupVersionResource, bool, error) {
	gv, err := schema.ParseGroupVersion(strings.TrimSpace(apiVersion))
	if err != nil {
		return schema.GroupVersionResource{}, false, fmt.Errorf("invalid apiVersion %q: %w", apiVersion, err)
	}
	trimmedKind := strings.TrimSpace(kind)
	if trimmedKind == "" {
		return schema.GroupVersionResource{}, false, errors.New("kind is required")
	}
	gk := schema.GroupKind{Group: gv.Group, Kind: trimmedKind}
	if l.restMapper != nil {
		if mapping, mapErr := l.restMapper.RESTMapping(gk, gv.Version); mapErr == nil {
			return mapping.Resource, mapping.Scope.Name() == meta.RESTScopeNameNamespace, nil
		}
	}
	switch strings.ToLower(gv.String() + "/" + gk.Kind) {
	case "v1/pod":
		return schema.GroupVersionResource{Version: "v1", Resource: "pods"}, true, nil
	case "v1/service":
		return schema.GroupVersionResource{Version: "v1", Resource: "services"}, true, nil
	case "v1/configmap":
		return schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, true, nil
	case "v1/persistentvolumeclaim":
		return schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}, true, nil
	case "v1/node":
		return schema.GroupVersionResource{Version: "v1", Resource: "nodes"}, false, nil
	case "apps/v1/deployment":
		return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, true, nil
	case "apps/v1/statefulset":
		return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}, true, nil
	case "apps/v1/daemonset":
		return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}, true, nil
	case "apps/v1/replicaset":
		return schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}, true, nil
	case "batch/v1/job":
		return schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, true, nil
	case "batch/v1/cronjob":
		return schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}, true, nil
	case "networking.k8s.io/v1/ingress":
		return schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}, true, nil
	}
	plural, _ := meta.UnsafeGuessKindToResource(gv.WithKind(gk.Kind))
	if plural.Resource == "" {
		return schema.GroupVersionResource{}, false, fmt.Errorf("cannot resolve GVR for %s %s", apiVersion, kind)
	}
	return plural, true, nil
}

func (l *dynamicK8sLister) ListObjects(ctx context.Context, apiVersion, kind, namespace string, selector *metav1.LabelSelector) ([]map[string]any, error) {
	gvr, namespaced, err := l.resolveGVR(apiVersion, kind)
	if err != nil {
		return nil, err
	}
	if gvr.Group == "" && strings.EqualFold(gvr.Resource, "secrets") {
		return nil, errPostCheckCoreSecretResource
	}
	listOpts := metav1.ListOptions{}
	if selector != nil {
		sel, selErr := metav1.LabelSelectorAsSelector(selector)
		if selErr != nil {
			return nil, fmt.Errorf("invalid labelSelector: %w", selErr)
		}
		listOpts.LabelSelector = sel.String()
	}

	var list *unstructured.UnstructuredList
	if namespaced && strings.TrimSpace(namespace) != "" {
		list, err = l.client.Resource(gvr).Namespace(strings.TrimSpace(namespace)).List(ctx, listOpts)
	} else {
		list, err = l.client.Resource(gvr).List(ctx, listOpts)
	}
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, list.Items[i].Object)
	}
	return out, nil
}

type clientsetK8sLister struct {
	cs kubernetes.Interface
}

func (l *clientsetK8sLister) ListObjects(ctx context.Context, _, kind, namespace string, selector *metav1.LabelSelector) ([]map[string]any, error) {
	meta, err := resolveK8sResourceMeta(kind)
	if err != nil {
		return nil, err
	}
	listOpts := metav1.ListOptions{}
	if selector != nil {
		sel, selErr := metav1.LabelSelectorAsSelector(selector)
		if selErr != nil {
			return nil, fmt.Errorf("invalid labelSelector: %w", selErr)
		}
		listOpts.LabelSelector = sel.String()
	}
	ns := strings.TrimSpace(namespace)

	var objs []any
	switch meta.canonicalKind {
	case "Deployment":
		res, listErr := l.cs.AppsV1().Deployments(ns).List(ctx, listOpts)
		if listErr != nil {
			return nil, listErr
		}
		for i := range res.Items {
			objs = append(objs, &res.Items[i])
		}
	case "StatefulSet":
		res, listErr := l.cs.AppsV1().StatefulSets(ns).List(ctx, listOpts)
		if listErr != nil {
			return nil, listErr
		}
		for i := range res.Items {
			objs = append(objs, &res.Items[i])
		}
	case "DaemonSet":
		res, listErr := l.cs.AppsV1().DaemonSets(ns).List(ctx, listOpts)
		if listErr != nil {
			return nil, listErr
		}
		for i := range res.Items {
			objs = append(objs, &res.Items[i])
		}
	case "Pod":
		res, listErr := l.cs.CoreV1().Pods(ns).List(ctx, listOpts)
		if listErr != nil {
			return nil, listErr
		}
		for i := range res.Items {
			objs = append(objs, &res.Items[i])
		}
	case "Node":
		res, listErr := l.cs.CoreV1().Nodes().List(ctx, listOpts)
		if listErr != nil {
			return nil, listErr
		}
		for i := range res.Items {
			objs = append(objs, &res.Items[i])
		}
	case "Service":
		res, listErr := l.cs.CoreV1().Services(ns).List(ctx, listOpts)
		if listErr != nil {
			return nil, listErr
		}
		for i := range res.Items {
			objs = append(objs, &res.Items[i])
		}
	case "ConfigMap":
		res, listErr := l.cs.CoreV1().ConfigMaps(ns).List(ctx, listOpts)
		if listErr != nil {
			return nil, listErr
		}
		for i := range res.Items {
			objs = append(objs, &res.Items[i])
		}
	default:
		return nil, fmt.Errorf("unsupported kind %q", kind)
	}

	out := make([]map[string]any, 0, len(objs))
	for _, obj := range objs {
		unstr, convErr := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if convErr != nil {
			return nil, convErr
		}
		out = append(out, unstr)
	}
	return out, nil
}
