package trigger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

const defaultHTTPPollInterval = 5 * time.Minute

// HTTPPollSpec holds resolved parameters for one HTTP JSON/feed polling trigger.
type HTTPPollSpec struct {
	URL           string
	AuthSecretRef *faberv1beta1.SecretKeyRef
	Interval      *metav1.Duration
	UseETag       *bool
	CursorKey     string
	Filter        string
}

// HTTPPollManagerConfig configures HTTPPollManager.
type HTTPPollManagerConfig struct {
	K8sClient                      client.Client
	APIReader                      client.Reader
	QueueGate                      *PolicyQueueGate
	Store                          store.Store
	RunStore                       store.RunStore
	CursorStore                    store.TriggerCursorStore
	Metrics                        *observability.Metrics
	Audit                          *observability.AuditLogger
	CEL                            *CELEvaluator
	Correlator                     EventCorrelator
	HTTPClient                     *http.Client
	AllowPrivateNetworksForTesting bool
	Logger                         *slog.Logger
	Now                            func() time.Time
}

type httpPollTriggerEntry struct {
	triggerName string
	spec        HTTPPollSpec
}

type httpPollAutomationState struct {
	namespace      string
	automationName string
	entries        []httpPollTriggerEntry
	cancel         context.CancelFunc
	wg             sync.WaitGroup
}

// HTTPPollManager polls HTTP JSON/feed endpoints with ETag/If-None-Match and
// persistent store.TriggerCursor tracking, evaluating CEL filters at $0.00
// until new matching entries appear.
type HTTPPollManager struct {
	emitter      *triggerRunEmitter
	cursorStore  store.TriggerCursorStore
	httpClient   *http.Client
	allowPrivate bool
	logger       *slog.Logger
	now          func() time.Time

	mu          sync.Mutex
	runCtx      context.Context
	started     bool
	automations map[string]*httpPollAutomationState
}

// NewHTTPPollManager creates an HTTPPollManager.
func NewHTTPPollManager(cfg HTTPPollManagerConfig) (*HTTPPollManager, error) {
	runStore := cfg.RunStore
	if runStore == nil && cfg.Store != nil {
		runStore = cfg.Store
	}
	cursorStore := cfg.CursorStore
	if cursorStore == nil && cfg.Store != nil {
		cursorStore = cfg.Store
	}

	emitter, err := newTriggerRunEmitter(
		cfg.K8sClient, cfg.APIReader, cfg.QueueGate, runStore,
		cfg.Metrics, cfg.Audit, cfg.CEL, cfg.Logger, cfg.Now, cfg.Correlator,
	)
	if err != nil {
		return nil, err
	}

	hc := cfg.HTTPClient
	if hc == nil {
		hc = newSSRFGuardedHTTPClient(defaultPollHTTPTimeout, cfg.AllowPrivateNetworksForTesting)
	}

	return &HTTPPollManager{
		emitter:      emitter,
		cursorStore:  cursorStore,
		httpClient:   hc,
		allowPrivate: cfg.AllowPrivateNetworksForTesting,
		logger:       emitter.logger,
		now:          emitter.now,
		automations:  make(map[string]*httpPollAutomationState),
	}, nil
}

// Start runs all synced httpPoll polling loops until ctx is cancelled.
func (m *HTTPPollManager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.runCtx = ctx
	m.started = true
	for _, st := range m.automations {
		m.startAutomationLocked(ctx, st)
	}
	m.mu.Unlock()

	<-ctx.Done()

	m.mu.Lock()
	states := make([]*httpPollAutomationState, 0, len(m.automations))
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

// SyncAutomation resolves polling webhook Connector triggers for auto and reconciles loops.
func (m *HTTPPollManager) SyncAutomation(ctx context.Context, auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) error {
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

	var entries []httpPollTriggerEntry
	for idx, trig := range resolved.Playbook.Spec.Triggers {
		if trig.Connector == nil || trig.Connector.ConnectorType != faberv1beta1.ConnectorTypeWebhook {
			continue
		}
		conn, err := ResolveConnector(ctx, m.emitter.secretReader(), auto.Namespace, faberv1beta1.ConnectorTypeWebhook, trig.Connector.ConnectorRef, auto.Spec.ConnectorRefs)
		if err != nil {
			return err
		}
		targetURL := resolveHTTPPollURL(conn.Spec.URL, trig.Connector.Query)
		if _, err := validateHTTPURL(targetURL, m.allowPrivate); err != nil {
			return err
		}
		if err := m.emitter.cel.ValidateHTTPFilter(trig.Connector.Condition); err != nil {
			return err
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("httppoll-%d", idx)
		}
		entries = append(entries, httpPollTriggerEntry{
			triggerName: trigName,
			spec: HTTPPollSpec{
				URL:           targetURL,
				AuthSecretRef: conn.Spec.SecretRef.DeepCopy(),
				Interval:      trig.Connector.Interval.DeepCopy(),
				Filter:        trig.Connector.Condition,
			},
		})
	}

	m.replaceAutomationEntries(auto.Namespace, auto.Name, entries)
	return nil
}

func resolveHTTPPollURL(endpoint, query string) string {
	q := strings.TrimSpace(query)
	if strings.HasPrefix(strings.ToLower(q), "http://") || strings.HasPrefix(strings.ToLower(q), "https://") {
		return q
	}
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if q == "" {
		return base
	}
	if strings.HasPrefix(q, "/") {
		return base + q
	}
	return base + "/" + q
}

func (m *HTTPPollManager) replaceAutomationEntries(namespace, automationName string, entries []httpPollTriggerEntry) {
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

	var next *httpPollAutomationState
	if len(entries) > 0 {
		next = &httpPollAutomationState{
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

// RemoveAutomation stops all httpPoll pollers owned by namespace/name.
func (m *HTTPPollManager) RemoveAutomation(namespace, name string) {
	key := namespace + "/" + name
	m.mu.Lock()
	prev := m.automations[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.automations, key)
	m.mu.Unlock()

	if prev != nil {
		prev.wg.Wait()
	}
}

func (m *HTTPPollManager) startAutomationLocked(baseCtx context.Context, st *httpPollAutomationState) {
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

func (m *HTTPPollManager) pollLoop(ctx context.Context, namespace, automationName string, entry httpPollTriggerEntry) {
	interval := defaultHTTPPollInterval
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
			_, err := m.PollOnce(pollCtx, namespace, automationName, entry.triggerName, entry.spec)
			cancel()
			if err != nil && ctx.Err() == nil {
				m.logger.Warn("httpPoll failed",
					slog.String("automation", automationName),
					slog.String("trigger", entry.triggerName),
					slog.Any("error", err),
				)
			}
		}
	}
}

// HTTPPollCursorStorageKey returns the deterministic store.TriggerCursor key
// for an Automation's httpPoll trigger.
func HTTPPollCursorStorageKey(namespace, automationName, triggerName string) string {
	return fmt.Sprintf("httppoll:%s/%s/%s", namespace, automationName, triggerName)
}

// PollOnce executes one HTTP poll with ETag and cursor persistence, evaluates
// spec.Filter against any unseen items, emits AutomationRun objects for matches,
// and updates the stored cursor only after successful dispatch.
func (m *HTTPPollManager) PollOnce(
	ctx context.Context,
	namespace, automationName, triggerName string,
	spec HTTPPollSpec,
) ([]*faberv1beta1.AutomationRun, error) {
	u, err := validateHTTPURL(spec.URL, m.allowPrivate)
	if err != nil {
		return nil, err
	}

	authToken, err := resolveSecretValue(ctx, m.emitter.secretReader(), namespace, spec.AuthSecretRef)
	if err != nil {
		return nil, err
	}

	useETag := spec.UseETag == nil || *spec.UseETag
	storageKey := HTTPPollCursorStorageKey(namespace, automationName, triggerName)

	var saved *store.TriggerCursor
	if m.cursorStore != nil {
		saved, err = m.cursorStore.GetTriggerCursor(ctx, storageKey)
		if err != nil {
			return nil, fmt.Errorf("trigger: load httpPoll cursor %q: %w", storageKey, err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("trigger: build httpPoll request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	applyAuthHeader(req, authToken)
	if useETag && saved != nil && strings.TrimSpace(saved.ETag) != "" {
		req.Header.Set("If-None-Match", saved.ETag)
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("trigger: httpPoll request failed: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			m.logger.Debug("close httpPoll response body failed", slog.Any("error", closeErr))
		}
	}()

	if resp.StatusCode == http.StatusNotModified {
		return nil, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPollResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("trigger: read httpPoll body: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("trigger: httpPoll returned HTTP %d: %s", resp.StatusCode, truncateSample(string(body), 256))
	}

	var parsed any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("trigger: parse httpPoll JSON response: %w", err)
	}

	items := extractHTTPPollItems(parsed)
	savedCursor := ""
	savedETag := ""
	if saved != nil {
		savedCursor = saved.Cursor
		savedETag = saved.ETag
	}

	respETag := ""
	if useETag {
		respETag = strings.TrimSpace(resp.Header.Get("ETag"))
		if respETag == "" {
			respETag = savedETag
		}
	}

	newItems, nextCursor := selectNewHTTPPollItems(items, savedCursor, spec.CursorKey)
	now := m.now().UTC()
	var created []*faberv1beta1.AutomationRun

	for _, item := range newItems {
		matched, filterErr := m.emitter.cel.EvalHTTPFilter(spec.Filter, item, parsed)
		if filterErr != nil {
			return created, filterErr
		}
		if !matched {
			continue
		}

		itemCursor := extractItemCursor(item, spec.CursorKey)
		inputMap := map[string]any{
			"trigger":       triggerName,
			"triggerSource": TriggerSourceHTTPPoll,
			"url":           u.Redacted(),
			"cursor":        itemCursor,
			"item":          item,
			"polledAt":      now.Format(time.RFC3339),
		}
		fallbackDedupe := automationName + "/" + triggerName
		if itemCursor != "" {
			fallbackDedupe = fallbackDedupe + "/" + itemCursor
		}

		run, emitted, emitErr := m.emitter.emitRun(
			ctx, namespace, automationName, TriggerSourceHTTPPoll, triggerName, fallbackDedupe, inputMap,
		)
		if emitErr != nil {
			return created, emitErr
		}
		if emitted && run != nil {
			created = append(created, run)
		}
	}

	if m.cursorStore != nil && (nextCursor != savedCursor || respETag != savedETag) {
		if err := m.cursorStore.UpsertTriggerCursor(ctx, store.TriggerCursor{
			Key:       storageKey,
			Cursor:    nextCursor,
			ETag:      respETag,
			UpdatedAt: now,
		}); err != nil {
			return created, fmt.Errorf("trigger: save httpPoll cursor %q: %w", storageKey, err)
		}
	}

	return created, nil
}

func extractHTTPPollItems(parsed any) []any {
	switch v := parsed.(type) {
	case []any:
		return v
	case map[string]any:
		for _, key := range []string{"items", "entries", "releases", "vulns", "advisories", "results", "data"} {
			if arr, ok := v[key].([]any); ok {
				return arr
			}
		}
		return []any{v}
	case nil:
		return nil
	default:
		return []any{v}
	}
}

func selectNewHTTPPollItems(items []any, savedCursor, cursorKey string) ([]any, string) {
	if len(items) == 0 {
		return nil, savedCursor
	}
	newestCursor := extractItemCursor(items[0], cursorKey)
	if savedCursor == "" {
		return items, newestCursor
	}
	for i := range items {
		if extractItemCursor(items[i], cursorKey) == savedCursor {
			if i == 0 {
				return nil, savedCursor
			}
			return items[:i], newestCursor
		}
	}
	return items, newestCursor
}

func extractItemCursor(item any, cursorKey string) string {
	if m, ok := item.(map[string]any); ok {
		if trimmed := strings.TrimSpace(cursorKey); trimmed != "" {
			if val, found := lookupNestedField(m, trimmed); found {
				if s := stringifyCursorValue(val); s != "" {
					return s
				}
			}
		}
		for _, fallbackKey := range []string{"id", "guid", "tag_name", "version", "name"} {
			if val, ok := m[fallbackKey]; ok {
				if s := stringifyCursorValue(val); s != "" {
					return s
				}
			}
		}
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

func lookupNestedField(m map[string]any, dottedPath string) (any, bool) {
	parts := strings.Split(dottedPath, ".")
	var cur any = m
	for _, part := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := obj[part]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func stringifyCursorValue(v any) string {
	switch typed := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(typed)
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}
