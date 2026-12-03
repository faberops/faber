package trigger

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const defaultMetricQueryInterval = time.Minute

// MetricQuerySpec holds resolved parameters for one Prometheus/VictoriaMetrics polling trigger.
type MetricQuerySpec struct {
	URL           string
	AuthSecretRef *faberv1beta1.SecretKeyRef
	Query         string
	Condition     string
	Interval      *metav1.Duration
	ForDuration   *metav1.Duration
}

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
	spec        MetricQuerySpec
}

type metricQueryAutomationState struct {
	namespace      string
	automationName string
	entries        []metricQueryTriggerEntry
	cancel         context.CancelFunc
	wg             sync.WaitGroup
}

type metricBreachState struct {
	breachingSince time.Time
	fired          bool
}

// MetricQueryManager polls Prometheus or VictoriaMetrics /api/v1/query on
// configured intervals, evaluates CEL threshold conditions with optional
// forDuration sustained windows, and emits AutomationRun objects at $0.00
// until breached.
type MetricQueryManager struct {
	emitter    *triggerRunEmitter
	httpClient *http.Client
	logger     *slog.Logger
	now        func() time.Time

	mu          sync.Mutex
	runCtx      context.Context
	started     bool
	automations map[string]*metricQueryAutomationState
	breaches    map[string]*metricBreachState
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
		emitter:     emitter,
		httpClient:  hc,
		logger:      emitter.logger,
		now:         emitter.now,
		automations: make(map[string]*metricQueryAutomationState),
		breaches:    make(map[string]*metricBreachState),
	}, nil
}

// Start runs all synced metricQuery polling loops until ctx is cancelled.
func (m *MetricQueryManager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.runCtx = ctx
	m.started = true
	for _, st := range m.automations {
		m.startAutomationLocked(ctx, st)
	}
	m.mu.Unlock()

	<-ctx.Done()

	m.mu.Lock()
	states := make([]*metricQueryAutomationState, 0, len(m.automations))
	for _, st := range m.automations {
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

// SyncAutomation resolves Prometheus Connector triggers for auto and reconciles polling loops.
func (m *MetricQueryManager) SyncAutomation(ctx context.Context, auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) error {
	if auto == nil {
		return nil
	}
	resolved, err := ResolveAutomationObject(ctx, m.emitter.k8sClient, auto, pb)
	if err != nil {
		return err
	}
	if auto.Spec.Suspended || resolved.Playbook == nil {
		m.RemoveAutomation(auto.Namespace, auto.Name)
		return nil
	}

	var entries []metricQueryTriggerEntry
	for idx, trig := range resolved.Playbook.Spec.Triggers {
		if trig.Connector == nil || trig.Connector.ConnectorType != faberv1beta1.ConnectorTypePrometheus {
			continue
		}
		conn, err := ResolveConnector(ctx, m.emitter.secretReader(), auto.Namespace, faberv1beta1.ConnectorTypePrometheus, trig.Connector.ConnectorRef, auto.Spec.ConnectorRefs)
		if err != nil {
			return err
		}
		if _, err := validateHTTPURL(conn.Spec.URL, true); err != nil {
			return err
		}
		if strings.TrimSpace(trig.Connector.Query) == "" {
			return fmt.Errorf("trigger: metricQuery query is required")
		}
		if err := m.emitter.cel.ValidateMetricCondition(trig.Connector.Condition); err != nil {
			return err
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("metricquery-%d", idx)
		}
		entries = append(entries, metricQueryTriggerEntry{
			triggerName: trigName,
			spec: MetricQuerySpec{
				URL:           conn.Spec.URL,
				AuthSecretRef: conn.Spec.SecretRef.DeepCopy(),
				Query:         trig.Connector.Query,
				Condition:     trig.Connector.Condition,
				Interval:      trig.Connector.Interval.DeepCopy(),
				ForDuration:   trig.Connector.Window.DeepCopy(),
			},
		})
	}

	m.replaceAutomationEntries(auto.Namespace, auto.Name, entries)
	return nil
}

func (m *MetricQueryManager) replaceAutomationEntries(namespace, automationName string, entries []metricQueryTriggerEntry) {
	key := namespace + "/" + automationName

	m.mu.Lock()
	prev := m.automations[key]
	if prev != nil && reflect.DeepEqual(prev.entries, entries) {
		m.mu.Unlock()
		return
	}
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.automations, key)
	m.clearAutomationBreachesLocked(key)

	var next *metricQueryAutomationState
	if len(entries) > 0 {
		next = &metricQueryAutomationState{
			namespace:      namespace,
			automationName: automationName,
			entries:        entries,
		}
		m.automations[key] = next
		if m.started && m.runCtx != nil {
			m.startAutomationLocked(m.runCtx, next)
		}
	}
	m.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

// RemoveAutomation stops all metricQuery pollers and clears breach state for namespace/name.
func (m *MetricQueryManager) RemoveAutomation(namespace, name string) {
	key := namespace + "/" + name
	m.mu.Lock()
	prev := m.automations[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.automations, key)
	m.clearAutomationBreachesLocked(key)
	m.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

func (m *MetricQueryManager) clearAutomationBreachesLocked(autoKey string) {
	prefix := autoKey + "/"
	for k := range m.breaches {
		if strings.HasPrefix(k, prefix) {
			delete(m.breaches, k)
		}
	}
}

func (m *MetricQueryManager) startAutomationLocked(baseCtx context.Context, st *metricQueryAutomationState) {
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
			m.pollLoop(ctx, st.namespace, st.automationName, ent)
		}()
	}
}

func (m *MetricQueryManager) pollLoop(ctx context.Context, namespace, automationName string, entry metricQueryTriggerEntry) {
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
			_, _, err := m.PollOnce(pollCtx, namespace, automationName, entry.triggerName, entry.spec)
			cancel()
			if err != nil && ctx.Err() == nil {
				m.logger.Warn("metricQuery poll failed",
					slog.String("automation", automationName),
					slog.String("trigger", entry.triggerName),
					slog.Any("error", err),
				)
			}
		}
	}
}

// PollOnce executes one PromQL instant query against spec.URL, evaluates
// spec.Condition via CEL, updates any spec.ForDuration breach timer, and emits
// an AutomationRun once the breach is sustained.
func (m *MetricQueryManager) PollOnce(
	ctx context.Context,
	namespace, automationName, triggerName string,
	spec MetricQuerySpec,
) (*faberv1beta1.AutomationRun, bool, error) {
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

	authToken, err := resolveSecretValue(ctx, m.emitter.secretReader(), namespace, spec.AuthSecretRef)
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
	stateKey := namespace + "/" + automationName + "/" + triggerName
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
		ctx, namespace, automationName, TriggerSourceMetricQuery, triggerName,
		automationName+"/"+triggerName, inputMap,
	)
	if emitErr != nil {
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
