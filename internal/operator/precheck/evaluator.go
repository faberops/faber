package precheck

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector"
	"github.com/faberops/faber/internal/operator/trigger"
)

const (
	// CheckKindKubernetes identifies a Kubernetes resource pre-check.
	CheckKindKubernetes = "kubernetes"
	// CheckKindHTTP identifies an HTTP probe pre-check.
	CheckKindHTTP = "http"
	// CheckKindPrometheus identifies a Prometheus PromQL pre-check.
	CheckKindPrometheus = "prometheus"

	defaultTimeout       = 15 * time.Second
	defaultMaxBodyBytes  = 1 << 20 // 1 MiB
	defaultMaxItems      = 200
	maxEvidenceItems     = 20
	maxEvidenceSeries    = 20
	maxEvidenceBodyBytes = 1024
	maxHTTPRedirects     = 5
)

// CheckOutcome records the deterministic result of evaluating one PlaybookPreCheck.
type CheckOutcome struct {
	Name     string         `json:"name"`
	Kind     string         `json:"kind"`
	Passed   bool           `json:"passed"`
	Summary  string         `json:"summary"`
	Evidence map[string]any `json:"evidence,omitempty"`
	Error    string         `json:"error,omitempty"`
}

// Result aggregates the outcome of all pre-checks evaluated before an LLM run.
// Passed is true only when at least one preCheck ran and every check passed.
type Result struct {
	Passed   bool           `json:"passed"`
	Summary  string         `json:"summary"`
	Checks   []CheckOutcome `json:"checks"`
	Evidence map[string]any `json:"evidence,omitempty"`
}

// EvaluatorConfig configures the deterministic pre-check Evaluator.
type EvaluatorConfig struct {
	K8sClient       client.Client
	APIReader       client.Reader
	DynamicClient   dynamic.Interface
	RESTMapper      meta.RESTMapper
	WatchNamespaces []string
	HTTPClient      *http.Client
	Timeout         time.Duration
	MaxBodyBytes    int64
	MaxItems        int
	Logger          *slog.Logger
}

// Evaluator runs Playbook.Spec.PreChecks deterministically at $0.00
// before waking the LLM loop.
type Evaluator struct {
	k8sClient       client.Client
	apiReader       client.Reader
	dynamicClient   dynamic.Interface
	restMapper      meta.RESTMapper
	watchNamespaces []string
	httpClient      *http.Client
	maxBodyBytes    int64
	maxItems        int
	logger          *slog.Logger

	k8sEnv  *cel.Env
	httpEnv *cel.Env
	promEnv *cel.Env

	mu    sync.RWMutex
	cache map[string]cel.Program
}

// NewEvaluator initializes a deterministic pre-check Evaluator.
func NewEvaluator(cfg EvaluatorConfig) (*Evaluator, error) {
	k8sEnv, err := cel.NewEnv(
		cel.CrossTypeNumericComparisons(true),
		cel.Variable("items", cel.ListType(cel.DynType)),
		cel.Variable("count", cel.IntType),
	)
	if err != nil {
		return nil, fmt.Errorf("precheck: init k8s cel env: %w", err)
	}

	httpEnv, err := cel.NewEnv(
		cel.CrossTypeNumericComparisons(true),
		cel.Variable("statusCode", cel.IntType),
		cel.Variable("body", cel.StringType),
		cel.Variable("json", cel.DynType),
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
	)
	if err != nil {
		return nil, fmt.Errorf("precheck: init http cel env: %w", err)
	}

	promEnv, err := cel.NewEnv(
		cel.CrossTypeNumericComparisons(true),
		cel.Variable("value", cel.DoubleType),
		cel.Variable("series", cel.ListType(cel.DynType)),
		cel.Variable("count", cel.IntType),
	)
	if err != nil {
		return nil, fmt.Errorf("precheck: init prometheus cel env: %w", err)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBodyBytes
	}
	maxItems := cfg.MaxItems
	if maxItems <= 0 {
		maxItems = defaultMaxItems
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = newPreCheckHTTPClient(timeout)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &Evaluator{
		k8sClient:       cfg.K8sClient,
		apiReader:       cfg.APIReader,
		dynamicClient:   cfg.DynamicClient,
		restMapper:      cfg.RESTMapper,
		watchNamespaces: trigger.NormalizeWatchNamespaces(cfg.WatchNamespaces),
		httpClient:      hc,
		maxBodyBytes:    maxBody,
		maxItems:        maxItems,
		logger:          logger,
		k8sEnv:          k8sEnv,
		httpEnv:         httpEnv,
		promEnv:         promEnv,
		cache:           make(map[string]cel.Program),
	}, nil
}

// ValidatePreChecks checks configuration, security rules and CEL compilation
// for all PlaybookPreCheck entries without performing network or cluster calls.
func (e *Evaluator) ValidatePreChecks(checks []faberv1beta1.PlaybookPreCheck) error {
	for i := range checks {
		c := &checks[i]
		configured := 0
		if c.Kubernetes != nil {
			configured++
		}
		if c.Connector != nil {
			configured++
		}
		if configured != 1 {
			return fmt.Errorf("precheck %q: exactly one of kubernetes or connector must be configured", c.Name)
		}

		switch {
		case c.Kubernetes != nil:
			if err := validateKubernetesResource(c.Kubernetes.APIVersion, c.Kubernetes.Kind); err != nil {
				return fmt.Errorf("precheck %q: %w", c.Name, err)
			}
			var targetNS []string
			if trimmed := strings.TrimSpace(c.Kubernetes.Namespace); trimmed != "" {
				targetNS = []string{trimmed}
			}
			if err := trigger.ValidateTriggerWatchNamespaces(c.Name, targetNS, e.watchNamespaces); err != nil {
				return err
			}
			if c.Kubernetes.LabelSelector != nil {
				if _, err := metav1.LabelSelectorAsSelector(c.Kubernetes.LabelSelector); err != nil {
					return fmt.Errorf("precheck %q: invalid labelSelector: %w", c.Name, err)
				}
			}
			if _, err := e.program(CheckKindKubernetes, c.Kubernetes.PassWhen); err != nil {
				return fmt.Errorf("precheck %q: %w", c.Name, err)
			}

		case c.Connector != nil:
			if strings.TrimSpace(c.Connector.Query) == "" {
				return fmt.Errorf("precheck %q: connector query is required", c.Name)
			}
			kind := connectorCheckKind(c.Connector.ConnectorType)
			if kind == CheckKindHTTP {
				if err := connector.ValidateHTTPQuery(c.Connector.Query); err != nil {
					return fmt.Errorf("precheck %q: %w", c.Name, err)
				}
			}
			if _, err := e.program(kind, c.Connector.PassWhen); err != nil {
				return fmt.Errorf("precheck %q: %w", c.Name, err)
			}
		}
	}
	return nil
}

// EvaluatePlaybook runs all PreChecks configured on pb.Spec.PreChecks using
// auto's namespace and pinned ConnectorRefs.
func (e *Evaluator) EvaluatePlaybook(
	ctx context.Context,
	namespace string,
	pb *faberv1beta1.Playbook,
	pinnedConnectors []faberv1beta1.LocalObjectRef,
) (Result, error) {
	if pb == nil {
		return Result{Passed: false, Summary: "no playbook provided", Checks: []CheckOutcome{}}, nil
	}
	return e.Evaluate(ctx, namespace, pb.Spec.PreChecks, pinnedConnectors)
}

// Evaluate runs all provided PlaybookPreCheck checks deterministically.
// If len(checks) == 0, Passed is false so callers proceed with normal execution.
// If all checks pass, Passed is true and callers short-circuit at $0.00.
// If any check fails, Passed is false and Result.Evidence contains compact
// structured ground truth ready to inject into the LLM Turn 1 prompt.
func (e *Evaluator) Evaluate(
	ctx context.Context,
	namespace string,
	checks []faberv1beta1.PlaybookPreCheck,
	pinnedConnectors []faberv1beta1.LocalObjectRef,
) (Result, error) {
	if len(checks) == 0 {
		return Result{
			Passed:  false,
			Summary: "no preChecks configured",
			Checks:  []CheckOutcome{},
		}, nil
	}

	if err := e.ValidatePreChecks(checks); err != nil {
		return Result{}, err
	}

	outcomes := make([]CheckOutcome, 0, len(checks))
	evidence := make(map[string]any)
	failedNames := make([]string, 0)

	for i := range checks {
		spec := checks[i]
		var (
			outcome CheckOutcome
			err     error
		)
		switch {
		case spec.Kubernetes != nil:
			outcome, err = e.evalKubernetes(ctx, spec.Name, *spec.Kubernetes)
		case spec.Connector != nil:
			outcome, err = e.evalConnector(ctx, namespace, spec.Name, *spec.Connector, pinnedConnectors)
		default:
			return Result{}, fmt.Errorf("precheck %q: unsupported check specification", spec.Name)
		}
		if err != nil {
			return Result{}, err
		}

		outcomes = append(outcomes, outcome)
		if !outcome.Passed {
			failedNames = append(failedNames, outcome.Name)
			entry := map[string]any{
				"kind":    outcome.Kind,
				"summary": outcome.Summary,
			}
			if outcome.Error != "" {
				entry["error"] = outcome.Error
			}
			for k, v := range outcome.Evidence {
				entry[k] = v
			}
			evidence[outcome.Name] = entry
		}
	}

	if len(failedNames) == 0 {
		return Result{
			Passed:  true,
			Summary: fmt.Sprintf("all %d preCheck(s) passed", len(outcomes)),
			Checks:  outcomes,
		}, nil
	}

	return Result{
		Passed:   false,
		Summary:  fmt.Sprintf("preCheck %q failed (%d of %d checks failed)", failedNames[0], len(failedNames), len(outcomes)),
		Checks:   outcomes,
		Evidence: evidence,
	}, nil
}

func connectorCheckKind(ct faberv1beta1.ConnectorType) string {
	if ct == faberv1beta1.ConnectorTypePrometheus {
		return CheckKindPrometheus
	}
	return CheckKindHTTP
}

func (e *Evaluator) evalConnector(
	ctx context.Context,
	namespace, name string,
	spec faberv1beta1.ConnectorPreCheck,
	pinnedConnectors []faberv1beta1.LocalObjectRef,
) (CheckOutcome, error) {
	reader := e.apiReader
	if reader == nil {
		reader = e.k8sClient
	}
	conn, err := trigger.ResolveConnector(ctx, reader, namespace, spec.ConnectorType, spec.ConnectorRef, pinnedConnectors)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	if spec.ConnectorType == faberv1beta1.ConnectorTypePrometheus {
		return e.evalPrometheus(ctx, namespace, name, conn.Spec.URL, spec.Query, spec.PassWhen, conn.Spec.SecretRef)
	}
	targetURL, err := connector.ResolveHTTPQueryURL(conn.Spec.URL, spec.Query)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	method := http.MethodGet
	if conn.Spec.Config != nil && strings.TrimSpace(conn.Spec.Config["method"]) != "" {
		method = conn.Spec.Config["method"]
	}
	return e.evalHTTP(ctx, namespace, name, targetURL, method, spec.PassWhen, conn.Spec.SecretRef)
}

func (e *Evaluator) evalKubernetes(ctx context.Context, name string, spec faberv1beta1.K8sPreCheck) (CheckOutcome, error) {
	if err := validateKubernetesResource(spec.APIVersion, spec.Kind); err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	if e.dynamicClient == nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: dynamic kubernetes client is not configured", name)
	}

	gvr, namespaced, err := e.resolveGVR(spec.APIVersion, spec.Kind)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}

	if gvr.Group == "" && strings.EqualFold(gvr.Resource, "secrets") {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, errCoreSecretResource)
	}

	var selector labels.Selector
	listOpts := metav1.ListOptions{
		Limit: int64(e.maxItems),
	}
	if spec.LabelSelector != nil {
		selector, err = metav1.LabelSelectorAsSelector(spec.LabelSelector)
		if err != nil {
			return CheckOutcome{}, fmt.Errorf("precheck %q: parse labelSelector: %w", name, err)
		}
		listOpts.LabelSelector = selector.String()
	}

	var resClient dynamic.ResourceInterface
	ns := strings.TrimSpace(spec.Namespace)
	if namespaced && ns != "" {
		resClient = e.dynamicClient.Resource(gvr).Namespace(ns)
	} else {
		resClient = e.dynamicClient.Resource(gvr)
	}

	unstructuredList, err := resClient.List(ctx, listOpts)
	if err != nil {
		ev := map[string]any{
			"apiVersion":   spec.APIVersion,
			"resourceKind": spec.Kind,
			"namespace":    ns,
			"error":        err.Error(),
		}
		return CheckOutcome{
			Name:     name,
			Kind:     CheckKindKubernetes,
			Passed:   false,
			Summary:  fmt.Sprintf("kubernetes list %s %s failed: %v", spec.APIVersion, spec.Kind, err),
			Evidence: ev,
			Error:    err.Error(),
		}, nil
	}

	rawItems := make([]any, 0, len(unstructuredList.Items))
	compactItems := make([]map[string]any, 0, min(len(unstructuredList.Items), maxEvidenceItems))
	for i := range unstructuredList.Items {
		item := &unstructuredList.Items[i]
		if selector != nil && !selector.Matches(labels.Set(item.GetLabels())) {
			continue
		}
		rawItems = append(rawItems, item.Object)
		if len(compactItems) < maxEvidenceItems {
			compactItems = append(compactItems, summarizeUnstructured(item))
		}
	}

	count := int64(len(rawItems))
	prg, err := e.program(CheckKindKubernetes, spec.PassWhen)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	val, _, err := prg.Eval(map[string]any{
		"items": rawItems,
		"count": count,
	})
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: eval passWhen cel: %w", name, err)
	}
	passed, ok := val.Value().(bool)
	if !ok {
		return CheckOutcome{}, fmt.Errorf("precheck %q: passWhen returned %T, want bool", name, val.Value())
	}

	ev := map[string]any{
		"apiVersion":   spec.APIVersion,
		"resourceKind": spec.Kind,
		"namespace":    ns,
		"count":        count,
		"items":        compactItems,
	}
	summary := fmt.Sprintf("kubernetes %s (%d item(s)) passed", spec.Kind, count)
	if !passed {
		summary = fmt.Sprintf("kubernetes %s (%d item(s)) failed passWhen", spec.Kind, count)
	}
	return CheckOutcome{
		Name:     name,
		Kind:     CheckKindKubernetes,
		Passed:   passed,
		Summary:  summary,
		Evidence: ev,
	}, nil
}

func (e *Evaluator) evalHTTP(
	ctx context.Context,
	namespace, name, rawURL, rawMethod, passWhen string,
	secretRef *faberv1beta1.SecretKeyRef,
) (CheckOutcome, error) {
	u, err := parsePreCheckURL(rawURL)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	method := strings.ToUpper(strings.TrimSpace(rawMethod))
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
	default:
		return CheckOutcome{}, fmt.Errorf("precheck %q: unsupported HTTP method %q", name, method)
	}

	authToken, err := e.resolveSecret(ctx, namespace, secretRef)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: build http request: %w", name, err)
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.9, */*;q=0.5")
	applyPreCheckAuth(req, authToken)

	resp, err := e.httpClient.Do(req)
	if err != nil {
		ev := map[string]any{
			"url":    u.Redacted(),
			"method": method,
			"error":  err.Error(),
		}
		return CheckOutcome{
			Name:     name,
			Kind:     CheckKindHTTP,
			Passed:   false,
			Summary:  fmt.Sprintf("http %s %s failed: %v", method, u.Redacted(), err),
			Evidence: ev,
			Error:    err.Error(),
		}, nil
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			e.logger.Debug("close http preCheck response body failed", slog.Any("error", closeErr))
		}
	}()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, e.maxBodyBytes))
	if err != nil {
		ev := map[string]any{
			"url":        u.Redacted(),
			"method":     method,
			"statusCode": resp.StatusCode,
			"error":      err.Error(),
		}
		return CheckOutcome{
			Name:     name,
			Kind:     CheckKindHTTP,
			Passed:   false,
			Summary:  fmt.Sprintf("http %s %s body read failed: %v", method, u.Redacted(), err),
			Evidence: ev,
			Error:    err.Error(),
		}, nil
	}

	bodyStr := string(bodyBytes)
	var parsedJSON any
	if len(strings.TrimSpace(bodyStr)) > 0 {
		var tmp any
		if jsonErr := json.Unmarshal(bodyBytes, &tmp); jsonErr == nil {
			parsedJSON = tmp
		}
	}

	flatHeaders := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		if len(vals) > 0 {
			flatHeaders[strings.ToLower(k)] = vals[0]
		}
	}

	prg, err := e.program(CheckKindHTTP, passWhen)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	val, _, err := prg.Eval(map[string]any{
		"statusCode": int64(resp.StatusCode),
		"body":       bodyStr,
		"json":       parsedJSON,
		"headers":    flatHeaders,
	})
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: eval passWhen cel: %w", name, err)
	}
	passed, ok := val.Value().(bool)
	if !ok {
		return CheckOutcome{}, fmt.Errorf("precheck %q: passWhen returned %T, want bool", name, val.Value())
	}

	ev := map[string]any{
		"url":        u.Redacted(),
		"method":     method,
		"statusCode": resp.StatusCode,
		"body":       truncateBody(bodyStr, maxEvidenceBodyBytes),
	}
	if parsedJSON != nil {
		ev["json"] = parsedJSON
	}

	summary := fmt.Sprintf("http %s returned %d (passed)", method, resp.StatusCode)
	if !passed {
		summary = fmt.Sprintf("http %s returned %d (failed passWhen)", method, resp.StatusCode)
	}
	return CheckOutcome{
		Name:     name,
		Kind:     CheckKindHTTP,
		Passed:   passed,
		Summary:  summary,
		Evidence: ev,
	}, nil
}

func (e *Evaluator) evalPrometheus(
	ctx context.Context,
	namespace, name, baseURL, query, passWhen string,
	secretRef *faberv1beta1.SecretKeyRef,
) (CheckOutcome, error) {
	u, err := parsePreCheckURL(baseURL)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	if !strings.HasSuffix(u.Path, "/api/v1/query") {
		u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query"
	}
	q := u.Query()
	q.Set("query", query)
	u.RawQuery = q.Encode()

	authToken, err := e.resolveSecret(ctx, namespace, secretRef)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: build prometheus request: %w", name, err)
	}
	req.Header.Set("Accept", "application/json")
	applyPreCheckAuth(req, authToken)

	resp, err := e.httpClient.Do(req)
	if err != nil {
		ev := map[string]any{
			"query": query,
			"error": err.Error(),
		}
		return CheckOutcome{
			Name:     name,
			Kind:     CheckKindPrometheus,
			Passed:   false,
			Summary:  fmt.Sprintf("prometheus query failed: %v", err),
			Evidence: ev,
			Error:    err.Error(),
		}, nil
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			e.logger.Debug("close prometheus preCheck response body failed", slog.Any("error", closeErr))
		}
	}()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, e.maxBodyBytes))
	if err != nil {
		ev := map[string]any{
			"query": query,
			"error": err.Error(),
		}
		return CheckOutcome{
			Name:     name,
			Kind:     CheckKindPrometheus,
			Passed:   false,
			Summary:  fmt.Sprintf("prometheus response read failed: %v", err),
			Evidence: ev,
			Error:    err.Error(),
		}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg := fmt.Sprintf("prometheus returned HTTP %d: %s", resp.StatusCode, truncateBody(string(bodyBytes), 256))
		return CheckOutcome{
			Name:    name,
			Kind:    CheckKindPrometheus,
			Passed:  false,
			Summary: errMsg,
			Evidence: map[string]any{
				"query":      query,
				"statusCode": resp.StatusCode,
				"error":      errMsg,
			},
			Error: errMsg,
		}, nil
	}

	promRes, err := trigger.ParsePrometheusQueryResponse(bodyBytes)
	if err != nil {
		return CheckOutcome{
			Name:    name,
			Kind:    CheckKindPrometheus,
			Passed:  false,
			Summary: err.Error(),
			Evidence: map[string]any{
				"query": query,
				"error": err.Error(),
			},
			Error: err.Error(),
		}, nil
	}

	rawSeries := make([]any, len(promRes.Series))
	for i := range promRes.Series {
		rawSeries[i] = promRes.Series[i]
	}

	prg, err := e.program(CheckKindPrometheus, passWhen)
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: %w", name, err)
	}
	val, _, err := prg.Eval(map[string]any{
		"value":  promRes.Value,
		"series": rawSeries,
		"count":  promRes.Count,
	})
	if err != nil {
		return CheckOutcome{}, fmt.Errorf("precheck %q: eval passWhen cel: %w", name, err)
	}
	passed, ok := val.Value().(bool)
	if !ok {
		return CheckOutcome{}, fmt.Errorf("precheck %q: passWhen returned %T, want bool", name, val.Value())
	}

	seriesCap := promRes.Series
	if len(seriesCap) > maxEvidenceSeries {
		seriesCap = seriesCap[:maxEvidenceSeries]
	}
	ev := map[string]any{
		"query":  query,
		"value":  promRes.Value,
		"count":  promRes.Count,
		"series": seriesCap,
	}
	summary := fmt.Sprintf("prometheus query returned value=%g count=%d (passed)", promRes.Value, promRes.Count)
	if !passed {
		summary = fmt.Sprintf("prometheus query returned value=%g count=%d (failed passWhen)", promRes.Value, promRes.Count)
	}
	return CheckOutcome{
		Name:     name,
		Kind:     CheckKindPrometheus,
		Passed:   passed,
		Summary:  summary,
		Evidence: ev,
	}, nil
}

func (e *Evaluator) program(kind, expr string) (cel.Program, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, errors.New("passWhen expression is required")
	}
	key := kind + ":" + trimmed

	e.mu.RLock()
	if prg, ok := e.cache[key]; ok {
		e.mu.RUnlock()
		return prg, nil
	}
	e.mu.RUnlock()

	var env *cel.Env
	switch kind {
	case CheckKindKubernetes:
		env = e.k8sEnv
	case CheckKindHTTP:
		env = e.httpEnv
	case CheckKindPrometheus:
		env = e.promEnv
	default:
		return nil, fmt.Errorf("unknown precheck kind %q", kind)
	}

	ast, iss := env.Compile(trimmed)
	if iss.Err() != nil {
		return nil, fmt.Errorf("compile %s passWhen cel %q: %w", kind, trimmed, iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("build %s passWhen cel program: %w", kind, err)
	}

	e.mu.Lock()
	e.cache[key] = prg
	e.mu.Unlock()
	return prg, nil
}

func (e *Evaluator) resolveSecret(ctx context.Context, namespace string, ref *faberv1beta1.SecretKeyRef) (string, error) {
	if ref == nil {
		return "", nil
	}
	reader := e.apiReader
	if reader == nil {
		reader = e.k8sClient
	}
	if reader == nil {
		return "", errors.New("k8s client unavailable for secretRef lookup")
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return "", fmt.Errorf("load auth secret %s/%s: %w", namespace, ref.Name, err)
	}
	raw, ok := sec.Data[ref.Key]
	if !ok || len(raw) == 0 {
		return "", fmt.Errorf("auth secret %s/%s missing non-empty key %q", namespace, ref.Name, ref.Key)
	}
	return strings.TrimSpace(string(raw)), nil
}

func (e *Evaluator) resolveGVR(apiVersion, kind string) (schema.GroupVersionResource, bool, error) {
	gv, err := schema.ParseGroupVersion(strings.TrimSpace(apiVersion))
	if err != nil {
		return schema.GroupVersionResource{}, false, fmt.Errorf("parse apiVersion %q: %w", apiVersion, err)
	}
	gk := schema.GroupKind{Group: gv.Group, Kind: strings.TrimSpace(kind)}
	if e.restMapper != nil {
		mapping, mapErr := e.restMapper.RESTMapping(gk, gv.Version)
		if mapErr == nil {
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

var errCoreSecretResource = errors.New("kubernetes preChecks must not inspect core v1 Secret resources")

func validateKubernetesResource(apiVersion, kind string) error {
	gv, err := schema.ParseGroupVersion(strings.TrimSpace(apiVersion))
	if err != nil {
		return fmt.Errorf("parse apiVersion %q: %w", apiVersion, err)
	}
	kind = strings.TrimSpace(kind)
	if gv.Group == "" && (strings.EqualFold(kind, "secret") || strings.EqualFold(kind, "secrets")) {
		return errCoreSecretResource
	}
	return nil
}

func summarizeUnstructured(u *unstructured.Unstructured) map[string]any {
	out := map[string]any{
		"name":      u.GetName(),
		"namespace": u.GetNamespace(),
	}
	if status, ok := u.Object["status"].(map[string]any); ok {
		compactStatus := make(map[string]any)
		for _, key := range []string{"phase", "replicas", "readyReplicas", "availableReplicas", "unavailableReplicas", "conditions"} {
			if v, exists := status[key]; exists {
				compactStatus[key] = v
			}
		}
		if len(compactStatus) > 0 {
			out["status"] = compactStatus
		}
	}
	return out
}

func parsePreCheckURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.User != nil {
		return nil, errors.New("URL must not contain embedded credentials")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return nil, fmt.Errorf("URL %q must include a host", raw)
	}
	return u, nil
}

func applyPreCheckAuth(req *http.Request, secretVal string) {
	trimmed := strings.TrimSpace(secretVal)
	if trimmed == "" {
		return
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") || strings.HasPrefix(lower, "token ") {
		req.Header.Set("Authorization", trimmed)
		return
	}
	req.Header.Set("Authorization", "Bearer "+trimmed)
}

func truncateBody(s string, maxBytes int) string {
	trimmed := strings.TrimSpace(s)
	if maxBytes <= 0 || len(trimmed) <= maxBytes {
		return trimmed
	}
	return trimmed[:maxBytes]
}

func newPreCheckHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   min(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   min(timeout, 10*time.Second),
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxHTTPRedirects {
				return fmt.Errorf("precheck: stopped after %d redirects", maxHTTPRedirects)
			}
			if req.URL == nil || req.URL.User != nil {
				return errors.New("precheck: redirect URL must not contain userinfo")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("precheck: disallowed redirect scheme %q", req.URL.Scheme)
			}
			if scheme == "http" && len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") {
				return errors.New("precheck: redirect cannot downgrade HTTPS to HTTP")
			}
			if preCheckCrossedHost(req.URL, via) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Cookie2")
			}
			return nil
		},
	}
}

func preCheckCrossedHost(next *url.URL, via []*http.Request) bool {
	nextOrigin := preCheckCanonicalOrigin(next)
	for _, prev := range via {
		if prev == nil || prev.URL == nil {
			continue
		}
		if preCheckCanonicalOrigin(prev.URL) != nextOrigin {
			return true
		}
	}
	return false
}

func preCheckCanonicalOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}
