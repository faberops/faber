package trigger

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	// TriggerSourceLogQuery identifies runs created by LogQueryManager.
	TriggerSourceLogQuery = "log_query"
	// TriggerSourceMetricQuery identifies runs created by MetricQueryManager.
	TriggerSourceMetricQuery = "metric_query"
	// TriggerSourceHTTPPoll identifies runs created by HTTPPollManager.
	TriggerSourceHTTPPoll = "http_poll"

	defaultPollHTTPTimeout   = 15 * time.Second
	maxPollRedirects         = 5
	maxPollResponseBodyBytes = 4 * 1024 * 1024
	maxSampleLogLines        = 10
	maxSampleLineBytes       = 512
)

var (
	// ErrPollPrivateNetworkBlocked is returned when an SSRF-guarded HTTP poll targets a private or blocked IP.
	ErrPollPrivateNetworkBlocked = errors.New("trigger: target resolves to a blocked private or special-use IP address")
	// ErrPollSchemeNotAllowed is returned when an HTTP poll uses a disallowed URL scheme.
	ErrPollSchemeNotAllowed = errors.New("trigger: URL scheme not allowed")
)

var pollBlockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

func isPollBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return true
	}
	for _, pfx := range pollBlockedIPPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

func newSSRFGuardedHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	if timeout <= 0 {
		timeout = defaultPollHTTPTimeout
	}
	dialer := &net.Dialer{
		Timeout:   min(timeout, 10*time.Second),
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           pollGuardedDialContext(dialer, allowPrivate),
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
			if len(via) >= maxPollRedirects {
				return fmt.Errorf("trigger: stopped after %d redirects", maxPollRedirects)
			}
			if req.URL == nil || req.URL.User != nil {
				return errors.New("trigger: redirect URL must not contain userinfo")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "https" && (!allowPrivate || scheme != "http") {
				return fmt.Errorf("%w: redirect to %q", ErrPollSchemeNotAllowed, req.URL.Scheme)
			}
			if len(via) > 0 && strings.EqualFold(via[0].URL.Scheme, "https") && scheme != "https" {
				return fmt.Errorf("%w: cannot downgrade redirect from https to %q", ErrPollSchemeNotAllowed, req.URL.Scheme)
			}
			if pollCrossedHostBoundary(req.URL, via) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Cookie2")
			}
			return nil
		},
	}
}

func newInClusterHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultPollHTTPTimeout
	}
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
			if len(via) >= maxPollRedirects {
				return fmt.Errorf("trigger: stopped after %d redirects", maxPollRedirects)
			}
			if req.URL == nil || req.URL.User != nil {
				return errors.New("trigger: redirect URL must not contain userinfo")
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if scheme != "http" && scheme != "https" {
				return fmt.Errorf("%w: redirect to %q", ErrPollSchemeNotAllowed, req.URL.Scheme)
			}
			if pollCrossedHostBoundary(req.URL, via) {
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Cookie2")
			}
			return nil
		},
	}
}

func pollCrossedHostBoundary(next *url.URL, via []*http.Request) bool {
	nextOrigin := pollCanonicalHost(next)
	for _, prev := range via {
		if prev == nil || prev.URL == nil {
			continue
		}
		if pollCanonicalHost(prev.URL) != nextOrigin {
			return true
		}
	}
	return false
}

func pollCanonicalHost(u *url.URL) string {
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

func pollGuardedDialContext(dialer *net.Dialer, allowPrivate bool) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("trigger: invalid dial address %q: %w", address, err)
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if !allowPrivate && isPollBlockedIP(ip) {
				return nil, fmt.Errorf("%w: %s", ErrPollPrivateNetworkBlocked, ip.Unmap().String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, fmt.Errorf("trigger: resolve host %q: %w", host, lookupErr)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("trigger: host %q resolved to no IP addresses", host)
		}
		if !allowPrivate {
			for _, ip := range ips {
				if isPollBlockedIP(ip) {
					return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrPollPrivateNetworkBlocked, host, ip.Unmap().String())
				}
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func validateHTTPURL(raw string, allowHTTP bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("trigger: URL is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("trigger: invalid URL %q: %w", raw, err)
	}
	if parsed.User != nil {
		return nil, errors.New("trigger: URL must not contain embedded credentials")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && (!allowHTTP || scheme != "http") {
		return nil, fmt.Errorf("%w: %q", ErrPollSchemeNotAllowed, parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return nil, fmt.Errorf("trigger: URL %q must include a host", raw)
	}
	return parsed, nil
}

func resolveSecretValue(ctx context.Context, reader client.Reader, namespace string, ref *faberv1beta1.SecretKeyRef) (string, error) {
	if ref == nil {
		return "", nil
	}
	if reader == nil {
		return "", errors.New("trigger: k8s client unavailable for authSecretRef lookup")
	}
	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return "", fmt.Errorf("trigger: load auth secret %s/%s: %w", namespace, ref.Name, err)
	}
	raw, ok := sec.Data[ref.Key]
	if !ok || len(raw) == 0 {
		return "", fmt.Errorf("trigger: auth secret %s/%s missing non-empty key %q", namespace, ref.Name, ref.Key)
	}
	return strings.TrimSpace(string(raw)), nil
}

func applyAuthHeader(req *http.Request, secretVal string) {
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

func truncateSample(s string, maxBytes int) string {
	trimmed := strings.TrimSpace(s)
	if maxBytes <= 0 || len(trimmed) <= maxBytes {
		return trimmed
	}
	return trimmed[:maxBytes]
}

// triggerRunEmitter centralizes settleWindow coalescing, cooldown suppression,
// PolicyQueueGate queue-cap enforcement and AutomationRun CR creation across
// polling trigger managers.
type triggerRunEmitter struct {
	k8sClient  client.Client
	apiReader  client.Reader
	queueGate  *PolicyQueueGate
	store      store.RunStore
	metrics    *observability.Metrics
	audit      *observability.AuditLogger
	cel        *CELEvaluator
	logger     *slog.Logger
	now        func() time.Time
	correlator EventCorrelator
}

func newTriggerRunEmitter(
	k8sClient client.Client,
	apiReader client.Reader,
	queueGate *PolicyQueueGate,
	st store.RunStore,
	metrics *observability.Metrics,
	audit *observability.AuditLogger,
	celEval *CELEvaluator,
	logger *slog.Logger,
	nowFn func() time.Time,
	correlator EventCorrelator,
) (*triggerRunEmitter, error) {
	if k8sClient == nil {
		return nil, errors.New("trigger: k8s client is required")
	}
	if celEval == nil {
		var err error
		celEval, err = NewCELEvaluator()
		if err != nil {
			return nil, err
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if queueGate == nil {
		queueGate = NewPolicyQueueGate(apiReader, nowFn)
	}
	return &triggerRunEmitter{
		k8sClient:  k8sClient,
		apiReader:  apiReader,
		queueGate:  queueGate,
		store:      st,
		metrics:    metrics,
		audit:      audit,
		cel:        celEval,
		logger:     logger,
		now:        nowFn,
		correlator: correlator,
	}, nil
}

func (e *triggerRunEmitter) secretReader() client.Reader {
	if e.apiReader != nil {
		return e.apiReader
	}
	return e.k8sClient
}

func (e *triggerRunEmitter) emitRun(
	ctx context.Context,
	namespace, automationName, triggerSource, triggerName, fallbackDedupeKey string,
	inputMap map[string]any,
) (*faberv1beta1.AutomationRun, bool, error) {
	resolved, err := ResolveAutomation(ctx, e.k8sClient, namespace, automationName)
	if err != nil {
		return nil, false, err
	}
	auto := resolved.Automation
	if auto.Spec.Suspended {
		return nil, false, nil
	}

	if inputMap == nil {
		inputMap = map[string]any{}
	}

	dedupeKey, err := e.cel.EvalDedupeKey(resolved.DedupeKey, inputMap)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: eval dedupeKey cel: %w", err)
	}
	if dedupeKey == "" {
		if trimmed := strings.TrimSpace(fallbackDedupeKey); trimmed != "" {
			dedupeKey = trimmed
		} else {
			dedupeKey = DefaultDedupeKey(auto.Name, inputMap)
		}
	}

	corrSpec := resolveCorrelationSpec(resolved.Correlation)
	if corrSpec.Enabled && e.correlator != nil {
		ev := buildCorrelatedEvent(auto, triggerSource, triggerName, dedupeKey, inputMap, nil, e.now())
		if submitErr := e.correlator.Submit(ctx, corrSpec, ev); submitErr != nil {
			return nil, false, fmt.Errorf("trigger: submit correlated event: %w", submitErr)
		}
		return nil, true, nil
	}

	rawInput, err := json.Marshal(inputMap)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: marshal run input: %w", err)
	}

	e.queueGate.Lock()
	defer e.queueGate.Unlock()

	if dedupeKey != "" {
		activeName, err := e.findActiveRun(ctx, resolved, dedupeKey)
		if err != nil {
			return nil, false, fmt.Errorf("trigger: check active runs: %w", err)
		}
		if activeName != "" {
			e.logger.Debug("suppressing duplicate trigger while active run exists",
				slog.String("automation", auto.Name),
				slog.String("trigger", triggerName),
				slog.String("trigger_source", triggerSource),
				slog.String("dedupe_key", dedupeKey),
				slog.String("active_run", activeName),
			)
			return nil, false, nil
		}

		coalescedName, err := e.findSettlingRun(ctx, resolved, dedupeKey)
		if err != nil {
			return nil, false, fmt.Errorf("trigger: check settling runs: %w", err)
		}
		if coalescedName != "" {
			return nil, false, nil
		}

		cooledDown, err := e.isCooledDown(ctx, resolved, dedupeKey)
		if err != nil {
			return nil, false, fmt.Errorf("trigger: check cooldown: %w", err)
		}
		if cooledDown {
			return nil, false, nil
		}
	}

	maxQueued := effectiveMaxQueuedRuns(&resolved.Limits)
	queuedCount, err := e.queueGate.CountQueuedOrActive(ctx, e.k8sClient, auto.Namespace, auto.Name)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: count queued runs: %w", err)
	}
	if queuedCount >= maxQueued {
		e.logger.Warn("dropped trigger because automation queue is full",
			slog.String("automation", auto.Name),
			slog.String("trigger", triggerName),
			slog.String("trigger_source", triggerSource),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("queued_runs", queuedCount),
			slog.Int("max_queued_runs", maxQueued),
		)
		if e.metrics != nil {
			e.metrics.IncTriggerDropped(auto.Name, observability.TriggerDropReasonQueueFull)
		}
		e.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: auto.Namespace,
			Policy:    auto.Name,
			Actor:     triggerSource,
			Outcome:   "dropped",
			Reason:    observability.TriggerDropReasonQueueFull,
			Details: map[string]any{
				"trigger":       triggerName,
				"triggerSource": triggerSource,
				"dedupeKey":     dedupeKey,
				"queuedRuns":    queuedCount,
				"maxQueuedRuns": maxQueued,
			},
		})
		return nil, false, nil
	}

	runTargetHint := ""
	if pkg, ok := inputMap["packageName"].(string); ok && strings.TrimSpace(pkg) != "" {
		runTargetHint = strings.TrimSpace(pkg)
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(auto.Name, runTargetHint, dedupeKey),
			Namespace: auto.Namespace,
			Labels: map[string]string{
				LabelAutomation:    auto.Name,
				LabelTriggerSource: triggerSource,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: triggerSource,
			TriggerOrigin: faberv1beta1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: rawInput},
		},
	}
	if err := e.k8sClient.Create(ctx, run); err != nil {
		return nil, false, fmt.Errorf("trigger: create automation run: %w", err)
	}
	e.queueGate.RecordCreated(run.Namespace, auto.Name, run.Name)

	e.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    auto.Name,
		Actor:     triggerSource,
		Outcome:   "accepted",
		Details: map[string]any{
			"runName":       run.Name,
			"trigger":       triggerName,
			"triggerSource": triggerSource,
			"dedupeKey":     dedupeKey,
		},
	})
	return run, true, nil
}

func (e *triggerRunEmitter) findActiveRun(ctx context.Context, resolved *ResolvedAutomation, dedupeKey string) (string, error) {
	var list faberv1beta1.AutomationRunList
	if err := e.k8sClient.List(ctx, &list, client.InNamespace(resolved.Automation.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != resolved.Automation.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if !r.Status.Phase.IsTerminal() {
			return r.Name, nil
		}
	}
	return "", nil
}

func (e *triggerRunEmitter) findSettlingRun(ctx context.Context, resolved *ResolvedAutomation, dedupeKey string) (string, error) {
	if resolved.Limits.SettleWindow == nil || resolved.Limits.SettleWindow.Duration <= 0 {
		return "", nil
	}
	var list faberv1beta1.AutomationRunList
	if err := e.k8sClient.List(ctx, &list, client.InNamespace(resolved.Automation.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != resolved.Automation.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if r.Status.Phase == "" || r.Status.Phase == faberv1beta1.RunPhasePending || r.Status.Phase == faberv1beta1.RunPhaseSettling {
			return r.Name, nil
		}
	}
	return "", nil
}

func (e *triggerRunEmitter) isCooledDown(ctx context.Context, resolved *ResolvedAutomation, dedupeKey string) (bool, error) {
	if resolved.Limits.Cooldown == nil || resolved.Limits.Cooldown.Duration <= 0 {
		return false, nil
	}
	cutoff := e.now().UTC().Add(-resolved.Limits.Cooldown.Duration)
	maxPerKey := 1

	recentCount := 0
	if e.store != nil {
		records, err := e.store.ListRecentByDedupeKey(ctx, resolved.Automation.Name, dedupeKey, maxPerKey+5)
		if err != nil {
			return false, err
		}
		for _, rec := range records {
			if rec.Phase == string(faberv1beta1.RunPhaseSkipped) || rec.Phase == string(faberv1beta1.RunPhaseCancelled) {
				continue
			}
			if !rec.FinishedAt.Before(cutoff) {
				recentCount++
			}
		}
		if recentCount >= maxPerKey {
			return true, nil
		}
	}

	var list faberv1beta1.AutomationRunList
	if err := e.k8sClient.List(ctx, &list, client.InNamespace(resolved.Automation.Namespace)); err != nil {
		return false, err
	}
	k8sCount := 0
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != resolved.Automation.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if r.Status.FinishedAt != nil && !r.Status.FinishedAt.Time.Before(cutoff) &&
			r.Status.Phase != faberv1beta1.RunPhaseSkipped &&
			r.Status.Phase != faberv1beta1.RunPhaseCancelled {
			k8sCount++
		}
	}
	return k8sCount >= maxPerKey, nil
}

// PrometheusQueryResult holds parsed instant query results from /api/v1/query.
type PrometheusQueryResult struct {
	Value  float64
	Series []map[string]any
	Count  int64
}

type promAPIResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

// ParsePrometheusQueryResponse parses a standard Prometheus or VictoriaMetrics
// /api/v1/query JSON payload into value, series and count.
func ParsePrometheusQueryResponse(body []byte) (PrometheusQueryResult, error) {
	var resp promAPIResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return PrometheusQueryResult{}, fmt.Errorf("parse prometheus query response: %w", err)
	}
	if resp.Status != "success" {
		return PrometheusQueryResult{}, fmt.Errorf("prometheus query failed (%s): %s", resp.ErrorType, resp.Error)
	}

	out := PrometheusQueryResult{
		Series: []map[string]any{},
	}

	switch resp.Data.ResultType {
	case "vector":
		var items []struct {
			Metric map[string]string `json:"metric"`
			Value  []any             `json:"value"`
		}
		if err := json.Unmarshal(resp.Data.Result, &items); err != nil {
			return PrometheusQueryResult{}, fmt.Errorf("parse prometheus vector result: %w", err)
		}
		for _, item := range items {
			ts, val, rawStr, err := parsePromSamplePair(item.Value)
			if err != nil {
				continue
			}
			labelsMap := make(map[string]any, len(item.Metric))
			for k, v := range item.Metric {
				labelsMap[k] = v
			}
			out.Series = append(out.Series, map[string]any{
				"metric":    labelsMap,
				"value":     val,
				"timestamp": ts,
				"rawValue":  rawStr,
			})
		}
		out.Count = int64(len(out.Series))
		if len(out.Series) > 0 {
			if firstVal, ok := out.Series[0]["value"].(float64); ok {
				out.Value = firstVal
			}
		}
	case "scalar":
		var pair []any
		if err := json.Unmarshal(resp.Data.Result, &pair); err != nil {
			return PrometheusQueryResult{}, fmt.Errorf("parse prometheus scalar result: %w", err)
		}
		ts, val, rawStr, err := parsePromSamplePair(pair)
		if err != nil {
			return PrometheusQueryResult{}, err
		}
		out.Value = val
		out.Count = 1
		out.Series = []map[string]any{{
			"metric":    map[string]any{},
			"value":     val,
			"timestamp": ts,
			"rawValue":  rawStr,
		}}
	case "matrix":
		var items []struct {
			Metric map[string]string `json:"metric"`
			Values [][]any           `json:"values"`
		}
		if err := json.Unmarshal(resp.Data.Result, &items); err != nil {
			return PrometheusQueryResult{}, fmt.Errorf("parse prometheus matrix result: %w", err)
		}
		for _, item := range items {
			if len(item.Values) == 0 {
				continue
			}
			ts, val, rawStr, err := parsePromSamplePair(item.Values[len(item.Values)-1])
			if err != nil {
				continue
			}
			labelsMap := make(map[string]any, len(item.Metric))
			for k, v := range item.Metric {
				labelsMap[k] = v
			}
			out.Series = append(out.Series, map[string]any{
				"metric":    labelsMap,
				"value":     val,
				"timestamp": ts,
				"rawValue":  rawStr,
			})
		}
		out.Count = int64(len(out.Series))
		if len(out.Series) > 0 {
			if firstVal, ok := out.Series[0]["value"].(float64); ok {
				out.Value = firstVal
			}
		}
	default:
	}

	return out, nil
}

func parsePromSamplePair(pair []any) (float64, float64, string, error) {
	if len(pair) < 2 {
		return 0, 0, "", errors.New("prometheus sample missing timestamp or value")
	}
	var ts float64
	switch t := pair[0].(type) {
	case float64:
		ts = t
	case string:
		parsed, err := strconv.ParseFloat(t, 64)
		if err == nil {
			ts = parsed
		}
	}
	rawStr := fmt.Sprint(pair[1])
	val, err := strconv.ParseFloat(rawStr, 64)
	if err != nil {
		return ts, 0, rawStr, fmt.Errorf("parse prometheus sample value %q: %w", rawStr, err)
	}
	return ts, val, rawStr, nil
}
