package trigger

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	defaultLogQueryInterval = time.Minute
	defaultLogQueryWindow   = 5 * time.Minute
)

// LogQueryManagerConfig configures LogQueryManager.
type LogQueryManagerConfig struct {
	K8sClient  client.Client
	APIReader  client.Reader
	QueueGate  *PolicyQueueGate
	Store      store.RunStore
	Metrics    *observability.Metrics
	Audit      *observability.AuditLogger
	CEL        *CELEvaluator
	Correlator EventCorrelator
	HTTPClient *http.Client
	Logger     *slog.Logger
	Now        func() time.Time
}

type logQueryTriggerEntry struct {
	triggerName string
	spec        faberv1alpha1.LogQueryTrigger
}

type logQueryPolicyState struct {
	namespace  string
	policyName string
	entries    []logQueryTriggerEntry
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

// LogQueryManager polls VictoriaLogs, Loki and HTTP log backends on configured
// intervals and emits RemediationRun objects only when matches meet minMatches.
type LogQueryManager struct {
	emitter    *triggerRunEmitter
	httpClient *http.Client
	logger     *slog.Logger
	now        func() time.Time

	mu       sync.Mutex
	runCtx   context.Context
	started  bool
	policies map[string]*logQueryPolicyState
}

// NewLogQueryManager creates a LogQueryManager.
func NewLogQueryManager(cfg LogQueryManagerConfig) (*LogQueryManager, error) {
	emitter, err := newTriggerRunEmitter(
		cfg.K8sClient, cfg.APIReader, cfg.QueueGate, cfg.Store,
		cfg.Metrics, cfg.Audit, cfg.CEL, cfg.Logger, cfg.Now, cfg.Correlator,
	)
	if err != nil {
		return nil, err
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = newInClusterHTTPClient(defaultPollHTTPTimeout)
	}
	return &LogQueryManager{
		emitter:    emitter,
		httpClient: hc,
		logger:     emitter.logger,
		now:        emitter.now,
		policies:   make(map[string]*logQueryPolicyState),
	}, nil
}

// Start runs all synced logQuery polling loops until ctx is cancelled.
func (m *LogQueryManager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.runCtx = ctx
	m.started = true
	for _, st := range m.policies {
		m.startPolicyLocked(ctx, st)
	}
	m.mu.Unlock()

	<-ctx.Done()

	m.mu.Lock()
	states := make([]*logQueryPolicyState, 0, len(m.policies))
	for _, st := range m.policies {
		if st.cancel != nil {
			st.cancel()
		}
		states = append(states, st)
	}
	m.mu.Unlock()

	for _, st := range states {
		st.wg.Wait()
	}
	return nil
}

// SyncPolicy validates and reconciles logQuery triggers for policy.
func (m *LogQueryManager) SyncPolicy(policy *faberv1alpha1.MaintenancePolicy) error {
	return m.SyncPolicyContext(context.Background(), policy)
}

// SyncPolicyContext resolves any referenced PolicyTemplate using ctx before
// reconciling logQuery polling loops for policy.
func (m *LogQueryManager) SyncPolicyContext(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy) error {
	if policy == nil {
		return nil
	}
	expanded, err := m.emitter.resolvePolicy(ctx, policy)
	if err != nil {
		return err
	}
	policy = expanded

	if policy.Spec.Suspended {
		m.RemovePolicy(policy.Namespace, policy.Name)
		return nil
	}

	var entries []logQueryTriggerEntry
	for idx, trig := range policy.Spec.Triggers {
		if trig.LogQuery == nil {
			continue
		}
		if _, err := validateHTTPURL(trig.LogQuery.URL, true); err != nil {
			return err
		}
		if _, err := BuildLogQuery(trig.LogQuery.Backend, trig.LogQuery.Query, trig.LogQuery.SignaturePack); err != nil {
			return err
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("logquery-%d", idx)
		}
		entries = append(entries, logQueryTriggerEntry{
			triggerName: trigName,
			spec:        *trig.LogQuery.DeepCopy(),
		})
	}

	m.replacePolicyEntries(policy.Namespace, policy.Name, entries)
	return nil
}

func (m *LogQueryManager) replacePolicyEntries(namespace, policyName string, entries []logQueryTriggerEntry) {
	key := namespace + "/" + policyName

	m.mu.Lock()
	prev := m.policies[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.policies, key)

	var next *logQueryPolicyState
	if len(entries) > 0 {
		next = &logQueryPolicyState{
			namespace:  namespace,
			policyName: policyName,
			entries:    entries,
		}
		m.policies[key] = next
		if m.started && m.runCtx != nil {
			m.startPolicyLocked(m.runCtx, next)
		}
	}
	m.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

// RemovePolicy stops all logQuery pollers owned by namespace/name.
func (m *LogQueryManager) RemovePolicy(namespace, name string) {
	key := namespace + "/" + name
	m.mu.Lock()
	prev := m.policies[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.policies, key)
	m.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

func (m *LogQueryManager) startPolicyLocked(baseCtx context.Context, st *logQueryPolicyState) {
	if st == nil || len(st.entries) == 0 || baseCtx == nil {
		return
	}
	ctx, cancel := context.WithCancel(baseCtx)
	st.cancel = cancel
	for _, entry := range st.entries {
		ent := entry
		st.wg.Add(1)
		go func() {
			defer st.wg.Done()
			m.pollLoop(ctx, st.namespace, st.policyName, ent)
		}()
	}
}

func (m *LogQueryManager) pollLoop(ctx context.Context, namespace, policyName string, entry logQueryTriggerEntry) {
	interval := defaultLogQueryInterval
	if entry.spec.Interval != nil && entry.spec.Interval.Duration > 0 {
		interval = entry.spec.Interval.Duration
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pollCtx, cancel := context.WithTimeout(ctx, max(defaultPollHTTPTimeout, interval/2))
			_, _, err := m.PollOnce(pollCtx, namespace, policyName, entry.triggerName, entry.spec)
			cancel()
			if err != nil && ctx.Err() == nil {
				m.logger.Warn("logQuery poll failed",
					slog.String("policy", policyName),
					slog.String("trigger", entry.triggerName),
					slog.String("backend", string(entry.spec.Backend)),
					slog.Any("error", err),
				)
			}
		}
	}
}

type logMatchResult struct {
	matchCount int
	samples    []string
	streams    []map[string]any
}

// PollOnce executes a single logQuery poll against the configured backend and
// emits a RemediationRun if the matched line count meets or exceeds minMatches.
func (m *LogQueryManager) PollOnce(
	ctx context.Context,
	policyNamespace, policyName, triggerName string,
	spec faberv1alpha1.LogQueryTrigger,
) (*faberv1alpha1.RemediationRun, bool, error) {
	queryStr, err := BuildLogQuery(spec.Backend, spec.Query, spec.SignaturePack)
	if err != nil {
		return nil, false, err
	}

	var packPatterns []*regexp.Regexp
	if strings.TrimSpace(spec.SignaturePack) != "" {
		packPatterns, err = CompileSignaturePatterns(spec.SignaturePack, nil)
		if err != nil {
			return nil, false, err
		}
	}

	authToken, err := resolveSecretValue(ctx, m.emitter.secretReader(), policyNamespace, spec.AuthSecretRef)
	if err != nil {
		return nil, false, err
	}

	window := defaultLogQueryWindow
	if spec.Window != nil && spec.Window.Duration > 0 {
		window = spec.Window.Duration
	}
	minMatches := int(spec.MinMatches)
	if minMatches <= 0 {
		minMatches = 1
	}

	endTime := m.now().UTC()
	startTime := endTime.Add(-window)
	limit := max(minMatches*5, 100)
	if limit > 1000 {
		limit = 1000
	}

	var res logMatchResult
	switch spec.Backend {
	case faberv1alpha1.LogQueryBackendVictoriaLogs:
		res, err = m.queryVictoriaLogs(ctx, spec.URL, authToken, queryStr, startTime, endTime, limit, packPatterns)
	case faberv1alpha1.LogQueryBackendLoki:
		res, err = m.queryLoki(ctx, spec.URL, authToken, queryStr, startTime, endTime, limit, packPatterns)
	case faberv1alpha1.LogQueryBackendHTTP:
		res, err = m.queryHTTP(ctx, spec.URL, authToken, queryStr, startTime, endTime, packPatterns)
	default:
		return nil, false, fmt.Errorf("trigger: unsupported logQuery backend %q", spec.Backend)
	}
	if err != nil {
		return nil, false, err
	}

	if res.matchCount < minMatches {
		return nil, false, nil
	}

	inputMap := map[string]any{
		"trigger":       triggerName,
		"triggerSource": TriggerSourceLogQuery,
		"backend":       string(spec.Backend),
		"query":         queryStr,
		"signaturePack": spec.SignaturePack,
		"window":        window.String(),
		"matchCount":    res.matchCount,
		"minMatches":    minMatches,
		"samples":       res.samples,
		"polledAt":      endTime.Format(time.RFC3339),
	}
	if len(res.streams) > 0 {
		inputMap["streams"] = res.streams
	}

	fallbackDedupe := policyName + "/" + triggerName
	if strings.TrimSpace(spec.SignaturePack) != "" {
		fallbackDedupe = policyName + "/" + strings.TrimSpace(spec.SignaturePack)
	}
	return m.emitter.emitRun(ctx, policyNamespace, policyName, TriggerSourceLogQuery, triggerName, fallbackDedupe, inputMap)
}

func (m *LogQueryManager) queryVictoriaLogs(
	ctx context.Context,
	baseURL, authToken, queryStr string,
	start, end time.Time,
	limit int,
	patterns []*regexp.Regexp,
) (logMatchResult, error) {
	u, err := validateHTTPURL(baseURL, true)
	if err != nil {
		return logMatchResult{}, err
	}
	if !strings.HasSuffix(u.Path, "/select/logsql/query") {
		u.Path = strings.TrimRight(u.Path, "/") + "/select/logsql/query"
	}
	q := u.Query()
	q.Set("query", queryStr)
	q.Set("start", start.Format(time.RFC3339Nano))
	q.Set("end", end.Format(time.RFC3339Nano))
	q.Set("limit", strconv.Itoa(limit))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: build victorialogs request: %w", err)
	}
	req.Header.Set("Accept", "application/stream+json, application/x-ndjson, application/json")
	applyAuthHeader(req, authToken)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: victorialogs request failed: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			m.logger.Debug("close victorialogs response body failed", slog.Any("error", closeErr))
		}
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPollResponseBodyBytes))
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: read victorialogs body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return logMatchResult{}, fmt.Errorf("trigger: victorialogs returned HTTP %d: %s", resp.StatusCode, truncateSample(string(body), 256))
	}

	var out logMatchResult
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		msg := line
		var rec map[string]any
		if jsonErr := json.Unmarshal([]byte(line), &rec); jsonErr == nil {
			if extracted := extractLogMessage(rec); extracted != "" {
				msg = extracted
			}
		}
		if !matchesAnyPattern(msg, patterns) {
			continue
		}
		out.matchCount++
		if len(out.samples) < maxSampleLogLines {
			out.samples = append(out.samples, truncateSample(msg, maxSampleLineBytes))
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return logMatchResult{}, fmt.Errorf("trigger: scan victorialogs ndjson: %w", scanErr)
	}
	return out, nil
}

type lokiQueryRangeResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Stream map[string]string `json:"stream"`
			Values [][]string        `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

func (m *LogQueryManager) queryLoki(
	ctx context.Context,
	baseURL, authToken, queryStr string,
	start, end time.Time,
	limit int,
	patterns []*regexp.Regexp,
) (logMatchResult, error) {
	u, err := validateHTTPURL(baseURL, true)
	if err != nil {
		return logMatchResult{}, err
	}
	if !strings.HasSuffix(u.Path, "/loki/api/v1/query_range") {
		u.Path = strings.TrimRight(u.Path, "/") + "/loki/api/v1/query_range"
	}
	q := u.Query()
	q.Set("query", queryStr)
	q.Set("start", strconv.FormatInt(start.UnixNano(), 10))
	q.Set("end", strconv.FormatInt(end.UnixNano(), 10))
	q.Set("limit", strconv.Itoa(limit))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: build loki request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	applyAuthHeader(req, authToken)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: loki request failed: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			m.logger.Debug("close loki response body failed", slog.Any("error", closeErr))
		}
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPollResponseBodyBytes))
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: read loki body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return logMatchResult{}, fmt.Errorf("trigger: loki returned HTTP %d: %s", resp.StatusCode, truncateSample(string(body), 256))
	}

	var parsed lokiQueryRangeResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: parse loki response: %w", err)
	}
	if parsed.Status != "" && parsed.Status != "success" {
		return logMatchResult{}, fmt.Errorf("trigger: loki query status %q", parsed.Status)
	}

	var out logMatchResult
	for _, stream := range parsed.Data.Result {
		streamMatched := false
		for _, pair := range stream.Values {
			if len(pair) < 2 {
				continue
			}
			msg := pair[1]
			if !matchesAnyPattern(msg, patterns) {
				continue
			}
			streamMatched = true
			out.matchCount++
			if len(out.samples) < maxSampleLogLines {
				out.samples = append(out.samples, truncateSample(msg, maxSampleLineBytes))
			}
		}
		if streamMatched && len(out.streams) < maxSampleLogLines && len(stream.Stream) > 0 {
			sm := make(map[string]any, len(stream.Stream))
			for k, v := range stream.Stream {
				sm[k] = v
			}
			out.streams = append(out.streams, sm)
		}
	}
	return out, nil
}

func (m *LogQueryManager) queryHTTP(
	ctx context.Context,
	rawURL, authToken, queryStr string,
	start, end time.Time,
	patterns []*regexp.Regexp,
) (logMatchResult, error) {
	u, err := validateHTTPURL(rawURL, true)
	if err != nil {
		return logMatchResult{}, err
	}
	q := u.Query()
	if queryStr != "" && q.Get("query") == "" {
		q.Set("query", queryStr)
	}
	if q.Get("start") == "" {
		q.Set("start", start.Format(time.RFC3339))
	}
	if q.Get("end") == "" {
		q.Set("end", end.Format(time.RFC3339))
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: build http logQuery request: %w", err)
	}
	req.Header.Set("Accept", "application/json, application/x-ndjson")
	applyAuthHeader(req, authToken)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: http logQuery request failed: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			m.logger.Debug("close http logQuery response body failed", slog.Any("error", closeErr))
		}
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPollResponseBodyBytes))
	if err != nil {
		return logMatchResult{}, fmt.Errorf("trigger: read http logQuery body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return logMatchResult{}, fmt.Errorf("trigger: http logQuery returned HTTP %d: %s", resp.StatusCode, truncateSample(string(body), 256))
	}

	lines := extractHTTPLogLines(body)
	var out logMatchResult
	for _, msg := range lines {
		if !matchesAnyPattern(msg, patterns) {
			continue
		}
		out.matchCount++
		if len(out.samples) < maxSampleLogLines {
			out.samples = append(out.samples, truncateSample(msg, maxSampleLineBytes))
		}
	}
	return out, nil
}

func extractLogMessage(rec map[string]any) string {
	for _, key := range []string{"_msg", "message", "msg", "line", "log", "body"} {
		if s, ok := rec[key].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func extractHTTPLogLines(body []byte) []string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}

	var parsed any
	if err := json.Unmarshal(trimmed, &parsed); err == nil {
		switch v := parsed.(type) {
		case []any:
			return extractLinesFromSlice(v)
		case map[string]any:
			for _, key := range []string{"logs", "lines", "items", "entries", "results", "data"} {
				if arr, ok := v[key].([]any); ok {
					return extractLinesFromSlice(arr)
				}
			}
			if msg := extractLogMessage(v); msg != "" {
				return []string{msg}
			}
			return nil
		case string:
			if strings.TrimSpace(v) != "" {
				return []string{v}
			}
			return nil
		}
	}

	// Fallback: treat body as newline-delimited JSON or plain log lines.
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		if jsonErr := json.Unmarshal([]byte(line), &rec); jsonErr == nil {
			if msg := extractLogMessage(rec); msg != "" {
				lines = append(lines, msg)
				continue
			}
		}
		lines = append(lines, line)
	}
	return lines
}

func extractLinesFromSlice(items []any) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch elem := item.(type) {
		case string:
			if strings.TrimSpace(elem) != "" {
				out = append(out, elem)
			}
		case map[string]any:
			if msg := extractLogMessage(elem); msg != "" {
				out = append(out, msg)
			} else if raw, err := json.Marshal(elem); err == nil {
				out = append(out, string(raw))
			}
		}
	}
	return out
}
