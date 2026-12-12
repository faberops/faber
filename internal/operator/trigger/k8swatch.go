package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

// K8sWatchEventType identifies Kubernetes informer watch event transitions.
const (
	K8sEventAdded    = "Added"
	K8sEventModified = "Modified"
	K8sEventDeleted  = "Deleted"
)

// defaultK8sWatchObjectCooldown bounds how often one watched object may create
// an AutomationRun when the Automation declares no explicit cooldown. It stops
// delete and recreate cycles of the same object from flooding the queue.
const defaultK8sWatchObjectCooldown = 10 * time.Minute

// K8sWatchManagerConfig configures K8sWatchManager.
type K8sWatchManagerConfig struct {
	K8sClient       client.Client
	APIReader       client.Reader
	QueueGate       *PolicyQueueGate
	DynamicClient   dynamic.Interface
	RESTMapper      meta.RESTMapper
	Store           store.RunStore
	Metrics         *observability.Metrics
	Audit           *observability.AuditLogger
	CEL             *CELEvaluator
	Correlator      EventCorrelator
	WatchNamespaces []string
	ResyncPeriod    time.Duration
	Logger          *slog.Logger
	Now             func() time.Time
}

// NamespaceNotWatchedError indicates a Kubernetes trigger targets a namespace
// outside the configured --watch-namespace set, or requests a cluster-wide
// watch when namespace-scoped mode is active.
type NamespaceNotWatchedError struct {
	TriggerName     string
	Namespaces      []string
	WatchNamespaces []string
}

func (e *NamespaceNotWatchedError) Error() string {
	watched := strings.Join(e.WatchNamespaces, ", ")
	if len(e.Namespaces) == 0 {
		return fmt.Sprintf(
			"trigger %q watches all namespaces, which is not permitted when --watch-namespace is restricted to [%s]: set triggers[].kubernetes.namespaces to one or more watched namespaces",
			e.TriggerName, watched,
		)
	}
	return fmt.Sprintf(
		"trigger %q targets unwatched namespace(s) [%s] outside --watch-namespace [%s]: restrict triggers[].kubernetes.namespaces to watched namespaces",
		e.TriggerName, strings.Join(e.Namespaces, ", "), watched,
	)
}

// NormalizeWatchNamespaces trims whitespace, ignores empty entries and
// deduplicates namespaces while preserving deterministic order.
func NormalizeWatchNamespaces(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, ns := range raw {
		trimmed := strings.TrimSpace(ns)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidateTriggerWatchNamespaces enforces that a Kubernetes trigger only
// watches namespaces inside watchNamespaces when watchNamespaces is non-empty.
func ValidateTriggerWatchNamespaces(triggerName string, triggerNamespaces []string, watchNamespaces []string) error {
	watched := NormalizeWatchNamespaces(watchNamespaces)
	if len(watched) == 0 {
		return nil
	}
	sortedWatched := append([]string(nil), watched...)
	sort.Strings(sortedWatched)

	watchedSet := make(map[string]struct{}, len(watched))
	for _, ns := range watched {
		watchedSet[ns] = struct{}{}
	}

	normTargets := normalizeNamespaces(triggerNamespaces)
	if len(normTargets) == 0 || (len(normTargets) == 1 && normTargets[0] == metav1.NamespaceAll) {
		return &NamespaceNotWatchedError{
			TriggerName:     triggerName,
			WatchNamespaces: sortedWatched,
		}
	}

	var unwatched []string
	for _, ns := range normTargets {
		if ns == metav1.NamespaceAll {
			return &NamespaceNotWatchedError{
				TriggerName:     triggerName,
				WatchNamespaces: sortedWatched,
			}
		}
		if _, ok := watchedSet[ns]; !ok {
			unwatched = append(unwatched, ns)
		}
	}
	if len(unwatched) > 0 {
		sort.Strings(unwatched)
		return &NamespaceNotWatchedError{
			TriggerName:     triggerName,
			Namespaces:      unwatched,
			WatchNamespaces: sortedWatched,
		}
	}
	return nil
}

type transitionKey struct {
	automationKey string
	triggerName   string
	objectID      string
}

type desiredK8sWatch struct {
	triggerName   string
	apiVersion    string
	kind          string
	gvr           schema.GroupVersionResource
	namespaces    []string
	labelSelector string
	selector      labels.Selector
	matchExpr     string
	inputExpr     string
}

type activeAutomationWatches struct {
	namespace      string
	automationName string
	fingerprint    string
	watches        []desiredK8sWatch
	cancel         context.CancelFunc
	syncFns        []cache.InformerSynced
	running        bool
}

// K8sWatchManager runs client-go dynamic shared informers scoped strictly to
// the GVRs, optional namespaces and label selectors declared by active,
// non-suspended Automation + Playbook objects.
type K8sWatchManager struct {
	k8sClient       client.Client
	queueGate       *PolicyQueueGate
	dynClient       dynamic.Interface
	restMapper      meta.RESTMapper
	store           store.RunStore
	metrics         *observability.Metrics
	audit           *observability.AuditLogger
	cel             *CELEvaluator
	correlator      EventCorrelator
	watchNamespaces []string
	resyncPeriod    time.Duration
	logger          *slog.Logger
	now             func() time.Time

	mu           sync.Mutex
	runCtx       context.Context
	startedCh    chan struct{}
	startOnce    sync.Once
	automations  map[string]*activeAutomationWatches
	matchedState map[transitionKey]bool
	// objectCooldowns records the last time an object created a run for an
	// Automation, keyed by automation and object identity.
	objectCooldowns map[string]time.Time
}

// NewK8sWatchManager constructs a K8sWatchManager.
func NewK8sWatchManager(cfg K8sWatchManagerConfig) (*K8sWatchManager, error) {
	if cfg.K8sClient == nil {
		return nil, errors.New("trigger: k8s client is required for k8s watch manager")
	}
	if cfg.DynamicClient == nil {
		return nil, errors.New("trigger: dynamic client is required for k8s watch manager")
	}
	if cfg.RESTMapper == nil {
		return nil, errors.New("trigger: RESTMapper is required for k8s watch manager")
	}
	celEval := cfg.CEL
	if celEval == nil {
		var err error
		celEval, err = NewCELEvaluator()
		if err != nil {
			return nil, err
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	gate := cfg.QueueGate
	if gate == nil {
		gate = NewPolicyQueueGate(cfg.APIReader, nowFn)
	}

	return &K8sWatchManager{
		k8sClient:       cfg.K8sClient,
		queueGate:       gate,
		dynClient:       cfg.DynamicClient,
		restMapper:      cfg.RESTMapper,
		store:           cfg.Store,
		metrics:         cfg.Metrics,
		audit:           cfg.Audit,
		cel:             celEval,
		correlator:      cfg.Correlator,
		watchNamespaces: NormalizeWatchNamespaces(cfg.WatchNamespaces),
		resyncPeriod:    cfg.ResyncPeriod,
		logger:          logger,
		now:             nowFn,
		startedCh:       make(chan struct{}),
		automations:     make(map[string]*activeAutomationWatches),
		matchedState:    make(map[transitionKey]bool),
		objectCooldowns: make(map[string]time.Time),
	}, nil
}

// WatchNamespaces returns a copy of the configured watched namespace list
// (empty when running cluster-wide).
func (m *K8sWatchManager) WatchNamespaces() []string {
	if m == nil || len(m.watchNamespaces) == 0 {
		return nil
	}
	return append([]string(nil), m.watchNamespaces...)
}

// ResolveKubernetesTriggerGVR validates a KubernetesTrigger's apiVersion/kind,
// refuses Secret watches unconditionally and resolves the target GVR via mapper.
func ResolveKubernetesTriggerGVR(trig *faberv1beta1.KubernetesTrigger, mapper meta.RESTMapper) (schema.GroupVersionResource, error) {
	if trig == nil {
		return schema.GroupVersionResource{}, errors.New("trigger: kubernetes trigger is nil")
	}
	apiVersion := strings.TrimSpace(trig.APIVersion)
	kind := strings.TrimSpace(trig.Kind)
	if apiVersion == "" {
		return schema.GroupVersionResource{}, errors.New("trigger: kubernetes apiVersion is required")
	}
	if kind == "" {
		return schema.GroupVersionResource{}, errors.New("trigger: kubernetes kind is required")
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return schema.GroupVersionResource{}, fmt.Errorf("trigger: parse apiVersion %q: %w", apiVersion, err)
	}
	if gv.Version == "" {
		return schema.GroupVersionResource{}, fmt.Errorf("trigger: apiVersion %q must include a version", apiVersion)
	}
	if gv.Group == "" && strings.EqualFold(kind, "Secret") {
		return schema.GroupVersionResource{}, errors.New("trigger: watching Secrets is forbidden")
	}
	if mapper == nil {
		return schema.GroupVersionResource{}, nil
	}
	mapping, err := mapper.RESTMapping(schema.GroupKind{Group: gv.Group, Kind: kind}, gv.Version)
	if err != nil {
		return schema.GroupVersionResource{}, fmt.Errorf("trigger: resolve GVR for %s %s: %w", apiVersion, kind, err)
	}
	if mapping.Resource.Group == "" && strings.EqualFold(mapping.Resource.Resource, "secrets") {
		return schema.GroupVersionResource{}, errors.New("trigger: watching Secrets is forbidden")
	}
	return mapping.Resource, nil
}

// ValidateKubernetesTrigger validates GVR resolution, label selector and CEL expressions.
func ValidateKubernetesTrigger(trig *faberv1beta1.KubernetesTrigger, mapper meta.RESTMapper, celEval *CELEvaluator) error {
	if _, err := ResolveKubernetesTriggerGVR(trig, mapper); err != nil {
		return err
	}
	if trig.LabelSelector != nil {
		if _, err := metav1.LabelSelectorAsSelector(trig.LabelSelector); err != nil {
			return fmt.Errorf("trigger: invalid labelSelector: %w", err)
		}
	}
	if celEval != nil {
		if err := celEval.ValidateMatch(trig.Match); err != nil {
			return fmt.Errorf("match: %w", err)
		}
		if err := celEval.ValidateInput(trig.Input); err != nil {
			return fmt.Errorf("input: %w", err)
		}
	}
	return nil
}

// Start runs all synced informers until ctx is cancelled and tears them down cleanly on shutdown.
func (m *K8sWatchManager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.runCtx = ctx
	for key, pw := range m.automations {
		if !pw.running {
			m.startAutomationWatchesLocked(ctx, key, pw)
		}
	}
	m.mu.Unlock()
	m.startOnce.Do(func() { close(m.startedCh) })

	<-ctx.Done()

	m.mu.Lock()
	for _, pw := range m.automations {
		m.stopAutomationWatchesLocked(pw)
	}
	m.mu.Unlock()
	return nil
}

// SyncAutomation reconciles dynamic shared informers for auto and its Playbook.
func (m *K8sWatchManager) SyncAutomation(ctx context.Context, auto *faberv1beta1.Automation, pb *faberv1beta1.Playbook) error {
	if auto == nil {
		return nil
	}
	resolved, err := ResolveAutomationObject(ctx, m.k8sClient, auto, pb)
	if err != nil {
		return err
	}
	key := auto.Namespace + "/" + auto.Name

	if auto.Spec.Suspended || resolved.Playbook == nil {
		m.RemoveAutomation(auto.Namespace, auto.Name)
		return nil
	}

	watches, fp, err := m.buildDesiredWatches(resolved)
	if err != nil {
		m.RemoveAutomation(auto.Namespace, auto.Name)
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if len(watches) == 0 {
		m.removeAutomationLocked(key)
		return nil
	}

	if existing, ok := m.automations[key]; ok && existing.fingerprint == fp {
		if m.runCtx != nil && !existing.running {
			//nolint:contextcheck // informers outlive reconcile ctx and are bound to manager runCtx
			m.startAutomationWatchesLocked(m.runCtx, key, existing)
		}
		return nil
	}

	m.removeAutomationLocked(key)
	pw := &activeAutomationWatches{
		namespace:      auto.Namespace,
		automationName: auto.Name,
		fingerprint:    fp,
		watches:        watches,
	}
	m.automations[key] = pw
	if m.runCtx != nil {
		//nolint:contextcheck // informers outlive reconcile ctx and are bound to manager runCtx
		m.startAutomationWatchesLocked(m.runCtx, key, pw)
	}
	return nil
}

// RemoveAutomation stops and removes all dynamic informers and cached transition state
// owned by the named Automation.
func (m *K8sWatchManager) RemoveAutomation(namespace, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeAutomationLocked(namespace + "/" + name)
}

func (m *K8sWatchManager) removeAutomationLocked(key string) {
	if pw, ok := m.automations[key]; ok {
		m.stopAutomationWatchesLocked(pw)
		delete(m.automations, key)
	}
	for tk := range m.matchedState {
		if tk.automationKey == key {
			delete(m.matchedState, tk)
		}
	}
	for cooldownKey := range m.objectCooldowns {
		if strings.HasPrefix(cooldownKey, key+"|") {
			delete(m.objectCooldowns, cooldownKey)
		}
	}
}

func (m *K8sWatchManager) stopAutomationWatchesLocked(pw *activeAutomationWatches) {
	if pw == nil {
		return
	}
	wasRunning := pw.running || pw.cancel != nil
	if pw.cancel != nil {
		pw.cancel()
		pw.cancel = nil
	}
	pw.running = false
	pw.syncFns = nil
	if !wasRunning {
		return
	}
	for _, w := range pw.watches {
		m.logger.Info("k8s informer watch stopped",
			slog.String("gvr", w.gvr.String()),
			slog.String("automation", pw.automationName),
			slog.String("trigger", w.triggerName),
			slog.Any("namespaces", formatWatchNamespaces(w.namespaces)),
		)
	}
}

// ActiveWatchCount returns the number of active informer instances for an Automation.
func (m *K8sWatchManager) ActiveWatchCount(namespace, name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	pw, ok := m.automations[namespace+"/"+name]
	if !ok {
		return 0
	}
	count := 0
	for _, w := range pw.watches {
		count += len(w.namespaces)
	}
	return count
}

// WaitForSync blocks until Start has launched all initial informers and their caches have synced.
func (m *K8sWatchManager) WaitForSync(ctx context.Context) bool {
	select {
	case <-m.startedCh:
	case <-ctx.Done():
		return false
	}

	m.mu.Lock()
	var fns []cache.InformerSynced
	for _, pw := range m.automations {
		fns = append(fns, pw.syncFns...)
	}
	m.mu.Unlock()
	if len(fns) == 0 {
		return true
	}
	return cache.WaitForCacheSync(ctx.Done(), fns...)
}

func (m *K8sWatchManager) buildDesiredWatches(resolved *ResolvedAutomation) ([]desiredK8sWatch, string, error) {
	var (
		out      []desiredK8sWatch
		rawCheck = make([]map[string]any, 0)
	)
	for idx, trig := range resolved.Playbook.Spec.Triggers {
		if trig.Kubernetes == nil {
			continue
		}
		if err := ValidateKubernetesTrigger(trig.Kubernetes, m.restMapper, m.cel); err != nil {
			return nil, "", fmt.Errorf("triggers[%d].kubernetes: %w", idx, err)
		}
		gvr, err := ResolveKubernetesTriggerGVR(trig.Kubernetes, m.restMapper)
		if err != nil {
			return nil, "", fmt.Errorf("triggers[%d].kubernetes: %w", idx, err)
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("kubernetes-%d", idx)
		}
		rawNamespaces := trig.Kubernetes.Namespaces
		if len(rawNamespaces) == 0 && len(resolved.Namespaces) > 0 {
			rawNamespaces = resolved.Namespaces
		}
		if err := ValidateTriggerWatchNamespaces(trigName, rawNamespaces, m.watchNamespaces); err != nil {
			return nil, "", fmt.Errorf("triggers[%d].kubernetes: %w", idx, err)
		}
		namespaces := normalizeNamespaces(rawNamespaces)
		labelSel := ""
		var parsedSel labels.Selector
		if trig.Kubernetes.LabelSelector != nil {
			sel, err := metav1.LabelSelectorAsSelector(trig.Kubernetes.LabelSelector)
			if err != nil {
				return nil, "", fmt.Errorf("triggers[%d].kubernetes.labelSelector: %w", idx, err)
			}
			labelSel = sel.String()
			parsedSel = sel
		}
		w := desiredK8sWatch{
			triggerName:   trigName,
			apiVersion:    strings.TrimSpace(trig.Kubernetes.APIVersion),
			kind:          strings.TrimSpace(trig.Kubernetes.Kind),
			gvr:           gvr,
			namespaces:    namespaces,
			labelSelector: labelSel,
			selector:      parsedSel,
			matchExpr:     trig.Kubernetes.Match,
			inputExpr:     trig.Kubernetes.Input,
		}
		out = append(out, w)
		rawCheck = append(rawCheck, map[string]any{
			"name":          w.triggerName,
			"gvr":           w.gvr.String(),
			"namespaces":    w.namespaces,
			"labelSelector": w.labelSelector,
			"match":         w.matchExpr,
			"input":         w.inputExpr,
		})
	}
	if len(out) == 0 {
		return nil, "", nil
	}
	b, err := json.Marshal(rawCheck)
	if err != nil {
		return nil, "", fmt.Errorf("trigger: marshal watch fingerprint: %w", err)
	}
	return out, string(b), nil
}

func (m *K8sWatchManager) startAutomationWatchesLocked(parentCtx context.Context, automationKey string, pw *activeAutomationWatches) {
	watchCtx, cancel := context.WithCancel(parentCtx)
	pw.cancel = cancel
	pw.running = true
	pw.syncFns = nil

	for _, w := range pw.watches {
		watchSpec := w
		var tweak dynamicinformer.TweakListOptionsFunc
		if watchSpec.labelSelector != "" {
			selector := watchSpec.labelSelector
			tweak = func(opts *metav1.ListOptions) {
				opts.LabelSelector = selector
			}
		}

		startedForSpec := false
		for _, ns := range watchSpec.namespaces {
			factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
				m.dynClient,
				m.resyncPeriod,
				ns,
				tweak,
			)
			inf := factory.ForResource(watchSpec.gvr).Informer()
			if _, err := inf.AddEventHandler(cache.ResourceEventHandlerDetailedFuncs{
				// isInInitialList is true for the Added events the informer replays
				// for objects that already exist when the watch starts, for example
				// after a controller restart. Match expressions can read it as
				// event.initialList.
				AddFunc: func(obj any, isInInitialList bool) {
					u := asUnstructured(obj)
					if u == nil {
						return
					}
					m.handleEvent(watchCtx, automationKey, pw.namespace, pw.automationName, watchSpec, K8sEventAdded, isInInitialList, u, nil)
				},
				UpdateFunc: func(oldObj, newObj any) {
					newU := asUnstructured(newObj)
					if newU == nil {
						return
					}
					oldU := asUnstructured(oldObj)
					m.handleEvent(watchCtx, automationKey, pw.namespace, pw.automationName, watchSpec, K8sEventModified, false, newU, oldU)
				},
				DeleteFunc: func(obj any) {
					u := asUnstructured(obj)
					if u == nil {
						return
					}
					m.handleEvent(watchCtx, automationKey, pw.namespace, pw.automationName, watchSpec, K8sEventDeleted, false, u, nil)
				},
			}); err != nil {
				m.logger.Error("register k8s watch event handler failed",
					slog.String("automation", pw.automationName),
					slog.String("trigger", watchSpec.triggerName),
					slog.String("gvr", watchSpec.gvr.String()),
					slog.Any("error", err),
				)
				continue
			}

			factory.Start(watchCtx.Done())
			pw.syncFns = append(pw.syncFns, inf.HasSynced)
			startedForSpec = true
		}
		if startedForSpec {
			m.logger.Info("k8s informer watch started",
				slog.String("gvr", watchSpec.gvr.String()),
				slog.String("automation", pw.automationName),
				slog.String("trigger", watchSpec.triggerName),
				slog.Any("namespaces", formatWatchNamespaces(watchSpec.namespaces)),
			)
		}
	}
}

func formatWatchNamespaces(namespaces []string) []string {
	out := make([]string, 0, len(namespaces))
	for _, ns := range namespaces {
		if ns == metav1.NamespaceAll {
			out = append(out, "*")
			continue
		}
		out = append(out, ns)
	}
	return out
}

func (m *K8sWatchManager) handleEvent(
	ctx context.Context,
	automationKey, namespace, automationName string,
	watchSpec desiredK8sWatch,
	eventType string,
	initialList bool,
	obj, oldObj *unstructured.Unstructured,
) {
	if ctx.Err() != nil {
		return
	}
	if watchSpec.selector != nil && !watchSpec.selector.Matches(labels.Set(obj.GetLabels())) {
		return
	}
	// Objects that are being deleted or suspended are not actionable. Triggering
	// on them floods the queue with runs that can only be skipped again.
	if ignoreWatchObject(eventType, obj) {
		m.logger.Debug("k8s watch event ignored for deleting or suspended object",
			slog.String("automation", automationName),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("object", obj.GetNamespace()+"/"+obj.GetName()),
			slog.Bool("suspended", objectSuspended(obj)),
		)
		return
	}

	var oldMap any
	if oldObj != nil {
		oldMap = oldObj.Object
	}
	eventMap := map[string]any{
		"type":        eventType,
		"object":      obj.Object,
		"oldObject":   oldMap,
		"initialList": initialList,
	}

	matched, err := m.cel.EvalMatch(watchSpec.matchExpr, eventMap, nil)
	if err != nil {
		m.logger.Warn("k8s watch match cel evaluation failed",
			slog.String("automation", automationName),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("event_type", eventType),
			slog.Any("error", err),
		)
		return
	}

	tk := transitionKey{
		automationKey: automationKey,
		triggerName:   watchSpec.triggerName,
		objectID:      objectIdentity(obj),
	}

	shouldFire := m.recordTransition(tk, eventType, matched)
	if !matched {
		// The object recovered, so a later regression may trigger the Automation
		// again. A delete event keeps the cooldown, because the same object may
		// be recreated under the same name.
		if eventType != K8sEventDeleted {
			m.clearObjectCooldown(automationKey, obj)
		}
		return
	}
	if !shouldFire {
		return
	}

	fireCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := m.createRunForEvent(fireCtx, namespace, automationName, watchSpec, obj, eventMap); err != nil {
		m.logger.Error("create automation run from k8s watch failed",
			slog.String("automation", automationName),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("object", obj.GetNamespace()+"/"+obj.GetName()),
			slog.Any("error", err),
		)
	}
}

func (m *K8sWatchManager) recordTransition(tk transitionKey, eventType string, matched bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, active := m.automations[tk.automationKey]; !active {
		return false
	}

	prev, seen := m.matchedState[tk]
	if eventType == K8sEventDeleted {
		delete(m.matchedState, tk)
		return matched && !prev
	}

	m.matchedState[tk] = matched
	if !matched {
		return false
	}
	if !seen {
		return true
	}
	return !prev
}

func (m *K8sWatchManager) createRunForEvent(
	ctx context.Context,
	namespace, automationName string,
	watchSpec desiredK8sWatch,
	obj *unstructured.Unstructured,
	eventMap map[string]any,
) error {
	resolved, err := ResolveAutomation(ctx, m.k8sClient, namespace, automationName)
	if err != nil {
		return err
	}
	auto := resolved.Automation
	if auto.Spec.Suspended {
		return nil
	}

	// The controller skips runs while the per-automation circuit breaker or a
	// spend cap is open. Creating them anyway only produces skipped AutomationRuns.
	if automationCircuitOpen(auto) {
		m.recordTriggerDrop(auto.Name, observability.TriggerDropReasonCircuitOpen,
			slog.String("automation", auto.Name),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("object", obj.GetNamespace()+"/"+obj.GetName()),
		)
		return nil
	}

	// One object may only create one run per cooldown window, so a delete and
	// recreate cycle of the same object cannot flood the queue.
	automationKey := namespace + "/" + auto.Name
	objectCooldown := effectiveObjectCooldown(&resolved.Limits)
	if m.objectCooldownActive(automationKey, obj, objectCooldown, m.now().UTC()) {
		m.recordTriggerDrop(auto.Name, observability.TriggerDropReasonCooldown,
			slog.String("automation", auto.Name),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("object", obj.GetNamespace()+"/"+obj.GetName()),
			slog.Duration("cooldown", objectCooldown),
		)
		return nil
	}

	inputJSON, err := m.cel.EvalInput(watchSpec.inputExpr, eventMap, nil)
	if err != nil {
		return fmt.Errorf("eval input cel: %w", err)
	}

	var inputMap map[string]any
	if err := json.Unmarshal(inputJSON, &inputMap); err != nil {
		inputMap = map[string]any{}
	}

	dedupeKey, err := m.cel.EvalDedupeKey(resolved.DedupeKey, inputMap)
	if err != nil {
		return fmt.Errorf("eval dedupeKey cel: %w", err)
	}
	if dedupeKey == "" {
		dedupeKey = defaultK8sWatchDedupeKey(auto.Name, watchSpec.kind, obj, inputMap)
	}

	corrSpec := resolveCorrelationSpec(resolved.Correlation)
	if corrSpec.Enabled && m.correlator != nil {
		sourceAPIVersion := strings.TrimSpace(obj.GetAPIVersion())
		if sourceAPIVersion == "" {
			sourceAPIVersion = watchSpec.apiVersion
		}
		sourceKind := strings.TrimSpace(obj.GetKind())
		if sourceKind == "" {
			sourceKind = watchSpec.kind
		}
		annotations := map[string]string{
			faberv1beta1.AnnotationSourceAPIVersion: sourceAPIVersion,
			faberv1beta1.AnnotationSourceKind:       sourceKind,
			faberv1beta1.AnnotationSourceNamespace:  obj.GetNamespace(),
			faberv1beta1.AnnotationSourceName:       obj.GetName(),
			faberv1beta1.AnnotationTriggerName:      watchSpec.triggerName,
		}
		ev := buildK8sCorrelatedEvent(auto, watchSpec.triggerName, dedupeKey, obj, sourceKind, inputMap, annotations, m.now())
		if submitErr := m.correlator.Submit(ctx, corrSpec, ev); submitErr != nil {
			return fmt.Errorf("submit correlated k8s event: %w", submitErr)
		}
		m.recordObjectCooldown(automationKey, obj, m.now().UTC())
		return nil
	}

	m.queueGate.Lock()
	defer m.queueGate.Unlock()

	if existing, err := m.findActiveOrSettlingRun(ctx, auto, dedupeKey); err != nil {
		return fmt.Errorf("check active runs: %w", err)
	} else if existing != "" {
		m.logger.Debug("coalesced k8s watch event into existing run",
			slog.String("automation", auto.Name),
			slog.String("dedupe_key", dedupeKey),
			slog.String("run", existing),
		)
		return nil
	}

	if cooledDown, err := m.isCooledDown(ctx, resolved, dedupeKey); err != nil {
		return fmt.Errorf("check cooldown: %w", err)
	} else if cooledDown {
		m.logger.Debug("suppressed k8s watch event during cooldown",
			slog.String("automation", auto.Name),
			slog.String("dedupe_key", dedupeKey),
		)
		return nil
	}

	maxQueued := effectiveMaxQueuedRuns(&resolved.Limits)
	queuedCount, err := m.queueGate.CountQueuedOrActive(ctx, m.k8sClient, auto.Namespace, auto.Name)
	if err != nil {
		return fmt.Errorf("count queued runs: %w", err)
	}
	if queuedCount >= maxQueued {
		m.logger.Warn("dropped k8s watch trigger because automation queue is full",
			slog.String("automation", auto.Name),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("queued_runs", queuedCount),
			slog.Int("max_queued_runs", maxQueued),
		)
		if m.metrics != nil {
			m.metrics.IncTriggerDropped(auto.Name, observability.TriggerDropReasonQueueFull)
		}
		m.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: auto.Namespace,
			Policy:    auto.Name,
			Actor:     "kubernetes",
			Outcome:   "dropped",
			Reason:    observability.TriggerDropReasonQueueFull,
			Details: map[string]any{
				"trigger":       watchSpec.triggerName,
				"dedupeKey":     dedupeKey,
				"queuedRuns":    queuedCount,
				"maxQueuedRuns": maxQueued,
			},
		})
		return nil
	}

	sourceAPIVersion := strings.TrimSpace(obj.GetAPIVersion())
	if sourceAPIVersion == "" {
		sourceAPIVersion = watchSpec.apiVersion
	}
	sourceKind := strings.TrimSpace(obj.GetKind())
	if sourceKind == "" {
		sourceKind = watchSpec.kind
	}

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(auto.Name, obj.GetName(), dedupeKey),
			Namespace: auto.Namespace,
			Labels: map[string]string{
				LabelAutomation:    auto.Name,
				LabelTriggerSource: "kubernetes",
			},
			Annotations: map[string]string{
				faberv1beta1.AnnotationSourceAPIVersion: sourceAPIVersion,
				faberv1beta1.AnnotationSourceKind:       sourceKind,
				faberv1beta1.AnnotationSourceNamespace:  obj.GetNamespace(),
				faberv1beta1.AnnotationSourceName:       obj.GetName(),
				faberv1beta1.AnnotationTriggerName:      watchSpec.triggerName,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "kubernetes",
			TriggerOrigin: faberv1beta1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: inputJSON},
		},
	}
	if err := m.k8sClient.Create(ctx, run); err != nil {
		return fmt.Errorf("create automation run: %w", err)
	}
	m.queueGate.RecordCreated(run.Namespace, auto.Name, run.Name)
	m.recordObjectCooldown(automationKey, obj, m.now().UTC())
	m.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    auto.Name,
		Actor:     "kubernetes",
		Outcome:   "accepted",
		Details: map[string]any{
			"runName":       run.Name,
			"trigger":       watchSpec.triggerName,
			"triggerSource": "kubernetes",
			"dedupeKey":     dedupeKey,
			"sourceKind":    sourceKind,
			"sourceName":    obj.GetName(),
		},
	})
	return nil
}

func (m *K8sWatchManager) findActiveOrSettlingRun(ctx context.Context, auto *faberv1beta1.Automation, dedupeKey string) (string, error) {
	var list faberv1beta1.AutomationRunList
	if err := m.k8sClient.List(ctx, &list, client.InNamespace(auto.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != auto.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if !r.Status.Phase.IsTerminal() {
			return r.Name, nil
		}
	}
	return "", nil
}

func (m *K8sWatchManager) isCooledDown(ctx context.Context, resolved *ResolvedAutomation, dedupeKey string) (bool, error) {
	if resolved.Limits.Cooldown == nil || resolved.Limits.Cooldown.Duration <= 0 {
		return false, nil
	}
	cutoff := m.now().UTC().Add(-resolved.Limits.Cooldown.Duration)
	maxPerKey := 1

	if m.store != nil {
		records, err := m.store.ListRecentByDedupeKey(ctx, resolved.Automation.Name, dedupeKey, maxPerKey+5)
		if err != nil {
			return false, err
		}
		recentCount := 0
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
	if err := m.k8sClient.List(ctx, &list, client.InNamespace(resolved.Automation.Namespace)); err != nil {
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

func normalizeNamespaces(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, ns := range raw {
		trimmed := strings.TrimSpace(ns)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return []string{metav1.NamespaceAll}
	}
	sort.Strings(out)
	return out
}

func asUnstructured(obj any) *unstructured.Unstructured {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u == nil {
		return nil
	}
	return u
}

func defaultK8sWatchDedupeKey(automationName, watchKind string, obj *unstructured.Unstructured, inputMap map[string]any) string {
	if kind := inputStringField(inputMap, "kind"); kind != "" {
		if name := inputStringField(inputMap, "name"); name != "" {
			if ns := inputStringField(inputMap, "namespace"); ns != "" {
				return kind + "/" + ns + "/" + name
			}
			return kind + "/" + name
		}
	}
	if obj != nil {
		kind := strings.TrimSpace(obj.GetKind())
		if kind == "" {
			kind = strings.TrimSpace(watchKind)
		}
		name := strings.TrimSpace(obj.GetName())
		if kind != "" && name != "" {
			if ns := strings.TrimSpace(obj.GetNamespace()); ns != "" {
				return kind + "/" + ns + "/" + name
			}
			return kind + "/" + name
		}
	}
	return DefaultDedupeKey(automationName, inputMap)
}

func objectIdentity(u *unstructured.Unstructured) string {
	if uid := strings.TrimSpace(string(u.GetUID())); uid != "" {
		return uid
	}
	return u.GetNamespace() + "/" + u.GetName()
}

// ignoreWatchObject reports whether a watched object must not trigger a run.
// Objects that are being deleted (metadata.deletionTimestamp) and objects that
// are suspended (spec.suspend) are not actionable. Deleted events are never
// ignored, because their final object state usually carries a deletionTimestamp
// and Automations may trigger on deletion itself.
func ignoreWatchObject(eventType string, obj *unstructured.Unstructured) bool {
	if obj == nil {
		return true
	}
	if eventType == K8sEventDeleted {
		return false
	}
	if obj.GetDeletionTimestamp() != nil {
		return true
	}
	return objectSuspended(obj)
}

// objectSuspended reports whether the watched object declares spec.suspend.
func objectSuspended(obj *unstructured.Unstructured) bool {
	if obj == nil {
		return false
	}
	spec, ok := obj.Object["spec"].(map[string]any)
	if !ok {
		return false
	}
	suspend, ok := spec["suspend"].(bool)
	return ok && suspend
}

// automationCircuitOpen reports whether the per-automation circuit breaker or a
// spend cap is open. The controller publishes the breaker state as an
// Automation status condition, so the trigger can avoid runs that would only be
// skipped again.
func automationCircuitOpen(auto *faberv1beta1.Automation) bool {
	if auto == nil {
		return false
	}
	cond := meta.FindStatusCondition(auto.Status.Conditions, faberv1beta1.ConditionTypeCircuitOpen)
	return cond != nil && cond.Status == metav1.ConditionTrue
}

// effectiveObjectCooldown returns the cooldown window that applies to one
// watched object. The Automation cooldown wins, otherwise the default applies.
func effectiveObjectCooldown(limits *faberv1beta1.RunLimits) time.Duration {
	if limits != nil && limits.Cooldown != nil && limits.Cooldown.Duration > 0 {
		return limits.Cooldown.Duration
	}
	return defaultK8sWatchObjectCooldown
}

// objectCooldownKey identifies one watched object inside one Automation.
func objectCooldownKey(automationKey string, obj *unstructured.Unstructured) string {
	if obj == nil {
		return automationKey + "||"
	}
	return automationKey + "|" +
		strings.TrimSpace(obj.GetKind()) + "|" +
		strings.TrimSpace(obj.GetNamespace()) + "|" +
		strings.TrimSpace(obj.GetName())
}

// objectCooldownActive reports whether the object already triggered the
// Automation inside the cooldown window.
func (m *K8sWatchManager) objectCooldownActive(automationKey string, obj *unstructured.Unstructured, cooldown time.Duration, now time.Time) bool {
	if cooldown <= 0 {
		return false
	}
	key := objectCooldownKey(automationKey, obj)
	m.mu.Lock()
	defer m.mu.Unlock()
	last, ok := m.objectCooldowns[key]
	if !ok {
		return false
	}
	return now.Sub(last) < cooldown
}

// recordObjectCooldown stores the moment an object created a run.
func (m *K8sWatchManager) recordObjectCooldown(automationKey string, obj *unstructured.Unstructured, now time.Time) {
	key := objectCooldownKey(automationKey, obj)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objectCooldowns[key] = now
}

// clearObjectCooldown forgets the cooldown of an object that recovered.
func (m *K8sWatchManager) clearObjectCooldown(automationKey string, obj *unstructured.Unstructured) {
	key := objectCooldownKey(automationKey, obj)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objectCooldowns, key)
}

// recordTriggerDrop counts and logs a dropped k8s watch trigger.
func (m *K8sWatchManager) recordTriggerDrop(policy, reason string, attrs ...slog.Attr) {
	if m.metrics != nil {
		m.metrics.IncTriggerDropped(policy, reason)
	}
	args := make([]any, 0, len(attrs)+1)
	args = append(args, slog.String("reason", reason))
	for _, attr := range attrs {
		args = append(args, attr)
	}
	m.logger.Info("k8s watch trigger dropped", args...)
}
