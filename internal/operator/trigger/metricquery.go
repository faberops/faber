package trigger

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const defaultMetricQueryInterval = time.Minute

// MetricQueryManagerConfig configures MetricQueryManager.
type MetricQueryManagerConfig struct {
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

type metricQueryTriggerEntry struct {
	triggerName string
	spec        faberv1alpha1.MetricQueryTrigger
}

type metricQueryPolicyState struct {
	namespace  string
	policyName string
	entries    []metricQueryTriggerEntry
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

type metricBreachState struct {
	breachingSince time.Time
	fired          bool
}

// MetricQueryManager polls Prometheus or VictoriaMetrics /api/v1/query on
// configured intervals, evaluates CEL threshold conditions with optional
// forDuration sustained windows, and emits RemediationRun objects at $0.00
// until breached.
type MetricQueryManager struct {
	emitter    *triggerRunEmitter
	httpClient *http.Client
	logger     *slog.Logger
	now        func() time.Time

	mu       sync.Mutex
	runCtx   context.Context
	started  bool
	policies map[string]*metricQueryPolicyState
	breaches map[string]*metricBreachState
}

// NewMetricQueryManager creates a MetricQueryManager.
func NewMetricQueryManager(cfg MetricQueryManagerConfig) (*MetricQueryManager, error) {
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
	return &MetricQueryManager{
		emitter:    emitter,
		httpClient: hc,
		logger:     emitter.logger,
		now:        emitter.now,
		policies:   make(map[string]*metricQueryPolicyState),
		breaches:   make(map[string]*metricBreachState),
	}, nil
}

// Start runs all synced metricQuery polling loops until ctx is cancelled.
func (m *MetricQueryManager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.runCtx = ctx
	m.started = true
	for _, st := range m.policies {
		m.startPolicyLocked(ctx, st)
	}
	m.mu.Unlock()

	<-ctx.Done()

	m.mu.Lock()
	states := make([]*metricQueryPolicyState, 0, len(m.policies))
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

// SyncPolicy validates and reconciles metricQuery triggers for policy.
func (m *MetricQueryManager) SyncPolicy(policy *faberv1alpha1.MaintenancePolicy) error {
	return m.SyncPolicyContext(context.Background(), policy)
}

// SyncPolicyContext resolves any referenced PolicyTemplate using ctx before
// validating and reconciling metricQuery polling loops for policy.
func (m *MetricQueryManager) SyncPolicyContext(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy) error {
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

	var entries []metricQueryTriggerEntry
	for idx, trig := range policy.Spec.Triggers {
		if trig.MetricQuery == nil {
			continue
		}
		if _, err := validateHTTPURL(trig.MetricQuery.URL, true); err != nil {
			return err
		}
		if strings.TrimSpace(trig.MetricQuery.Query) == "" {
			return fmt.Errorf("trigger: metricQuery query is required")
		}
		if err := m.emitter.cel.ValidateMetricCondition(trig.MetricQuery.Condition); err != nil {
			return err
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("metricquery-%d", idx)
		}
		entries = append(entries, metricQueryTriggerEntry{
			triggerName: trigName,
			spec:        *trig.MetricQuery.DeepCopy(),
		})
	}

	m.replacePolicyEntries(policy.Namespace, policy.Name, entries)
	return nil
}

func (m *MetricQueryManager) replacePolicyEntries(namespace, policyName string, entries []metricQueryTriggerEntry) {
	key := namespace + "/" + policyName

	m.mu.Lock()
	prev := m.policies[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.policies, key)
	m.clearPolicyBreachesLocked(key)

	var next *metricQueryPolicyState
	if len(entries) > 0 {
		next = &metricQueryPolicyState{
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

// RemovePolicy stops all metricQuery pollers and clears breach state for namespace/name.
func (m *MetricQueryManager) RemovePolicy(namespace, name string) {
	key := namespace + "/" + name
	m.mu.Lock()
	prev := m.policies[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.policies, key)
	m.clearPolicyBreachesLocked(key)
	m.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

func (m *MetricQueryManager) clearPolicyBreachesLocked(policyKey string) {
	prefix := policyKey + "/"
	for k := range m.breaches {
		if strings.HasPrefix(k, prefix) {
			delete(m.breaches, k)
		}
	}
}

func (m *MetricQueryManager) startPolicyLocked(baseCtx context.Context, st *metricQueryPolicyState) {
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

func (m *MetricQueryManager) pollLoop(ctx context.Context, namespace, policyName string, entry metricQueryTriggerEntry) {
	interval := defaultMetricQueryInterval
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
				m.logger.Warn("metricQuery poll failed",
					slog.String("policy", policyName),
					slog.String("trigger", entry.triggerName),
					slog.Any("error", err),
				)
			}
		}
	}
}

// PollOnce executes one PromQL instant query against spec.URL, evaluates
// spec.Condition via CEL, updates any spec.ForDuration breach timer, and emits
// a RemediationRun once the breach is sustained.
func (m *MetricQueryManager) PollOnce(
	ctx context.Context,
	policyNamespace, policyName, triggerName string,
	spec faberv1alpha1.MetricQueryTrigger,
) (*faberv1alpha1.RemediationRun, bool, error) {
	u, err := validateHTTPURL(spec.URL, true)
	if err != nil {
		return nil, false, err
	}
	if !strings.HasSuffix(u.Path, "/api/v1/query") {
		u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/query"
	}
	q := u.Query()
	q.Set("query", spec.Query)
	u.RawQuery = q.Encode()

	authToken, err := resolveSecretValue(ctx, m.emitter.secretReader(), policyNamespace, spec.AuthSecretRef)
	if err != nil {
		return nil, false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: build metricQuery request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	applyAuthHeader(req, authToken)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: metricQuery request failed: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			m.logger.Debug("close metricQuery response body failed", slog.Any("error", closeErr))
		}
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPollResponseBodyBytes))
	if err != nil {
		return nil, false, fmt.Errorf("trigger: read metricQuery response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, fmt.Errorf("trigger: metricQuery returned HTTP %d: %s", resp.StatusCode, truncateSample(string(body), 256))
	}

	promRes, err := ParsePrometheusQueryResponse(body)
	if err != nil {
		return nil, false, fmt.Errorf("trigger: %w", err)
	}

	breached, err := m.emitter.cel.EvalMetricCondition(spec.Condition, promRes.Value, promRes.Series, promRes.Count)
	if err != nil {
		return nil, false, err
	}

	now := m.now().UTC()
	stateKey := policyNamespace + "/" + policyName + "/" + triggerName
	var forDur time.Duration
	if spec.ForDuration != nil && spec.ForDuration.Duration > 0 {
		forDur = spec.ForDuration.Duration
	}

	shouldFire, breachSince := m.updateBreachState(stateKey, breached, now, forDur)
	if !shouldFire {
		return nil, false, nil
	}

	seriesCap := promRes.Series
	if len(seriesCap) > 20 {
		seriesCap = seriesCap[:20]
	}

	inputMap := map[string]any{
		"trigger":       triggerName,
		"triggerSource": TriggerSourceMetricQuery,
		"query":         spec.Query,
		"condition":     spec.Condition,
		"value":         promRes.Value,
		"count":         promRes.Count,
		"series":        seriesCap,
		"breachSince":   breachSince.Format(time.RFC3339),
		"polledAt":      now.Format(time.RFC3339),
	}

	run, emitted, emitErr := m.emitter.emitRun(
		ctx, policyNamespace, policyName, TriggerSourceMetricQuery, triggerName,
		policyName+"/"+triggerName, inputMap,
	)
	if emitErr != nil {
		// Allow retry on the next poll when run creation fails transiently.
		m.resetBreachFired(stateKey)
		return nil, false, emitErr
	}
	return run, emitted, nil
}

func (m *MetricQueryManager) updateBreachState(stateKey string, breached bool, now time.Time, forDur time.Duration) (bool, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !breached {
		delete(m.breaches, stateKey)
		return false, time.Time{}
	}

	st, ok := m.breaches[stateKey]
	if !ok {
		st = &metricBreachState{breachingSince: now}
		m.breaches[stateKey] = st
	}
	if st.fired {
		return false, st.breachingSince
	}
	if forDur > 0 && now.Sub(st.breachingSince) < forDur {
		return false, st.breachingSince
	}
	st.fired = true
	return true, st.breachingSince
}

func (m *MetricQueryManager) resetBreachFired(stateKey string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.breaches[stateKey]; ok {
		st.fired = false
	}
}
