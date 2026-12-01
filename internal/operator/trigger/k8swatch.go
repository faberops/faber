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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/store"
)

// K8sWatchEventType identifies Kubernetes informer watch event transitions.
const (
	K8sEventAdded    = "Added"
	K8sEventModified = "Modified"
	K8sEventDeleted  = "Deleted"
)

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
	policyKey   string
	triggerName string
	objectID    string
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

type activePolicyWatches struct {
	namespace   string
	policyName  string
	fingerprint string
	watches     []desiredK8sWatch
	cancel      context.CancelFunc
	syncFns     []cache.InformerSynced
	running     bool
}

// K8sWatchManager runs client-go dynamic shared informers scoped strictly to
// the GVRs, optional namespaces and label selectors declared by active,
// non-suspended MaintenancePolicy objects. It implements controller-runtime's
// manager.Runnable interface.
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
	policies     map[string]*activePolicyWatches
	matchedState map[transitionKey]bool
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
		policies:        make(map[string]*activePolicyWatches),
		matchedState:    make(map[transitionKey]bool),
	}, nil
}

// RESTMapper returns the configured RESTMapper.
func (m *K8sWatchManager) RESTMapper() meta.RESTMapper {
	if m == nil {
		return nil
	}
	return m.restMapper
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
func ResolveKubernetesTriggerGVR(trig *faberv1alpha1.KubernetesTrigger, mapper meta.RESTMapper) (schema.GroupVersionResource, error) {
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
func ValidateKubernetesTrigger(trig *faberv1alpha1.KubernetesTrigger, mapper meta.RESTMapper, celEval *CELEvaluator) error {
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

// Start runs all synced policy informers until ctx is cancelled and tears them
// down cleanly on shutdown.
func (m *K8sWatchManager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.runCtx = ctx
	for key, pw := range m.policies {
		if !pw.running {
			m.startPolicyWatchesLocked(ctx, key, pw)
		}
	}
	m.mu.Unlock()
	m.startOnce.Do(func() { close(m.startedCh) })

	<-ctx.Done()

	m.mu.Lock()
	for _, pw := range m.policies {
		m.stopPolicyWatchesLocked(pw)
	}
	m.mu.Unlock()
	return nil
}

// SyncPolicy reconciles dynamic shared informers for policy. Suspended policies
// or policies without Kubernetes triggers have all watchers stopped immediately.
func (m *K8sWatchManager) SyncPolicy(policy *faberv1alpha1.MaintenancePolicy) error {
	if policy == nil {
		return nil
	}
	expanded, err := presets.ExpandPolicy(policy)
	if err != nil {
		return err
	}
	policy = expanded
	key := policy.Namespace + "/" + policy.Name

	if policy.Spec.Suspended {
		m.RemovePolicy(policy.Namespace, policy.Name)
		return nil
	}

	watches, fp, err := m.buildDesiredWatches(policy)
	if err != nil {
		m.RemovePolicy(policy.Namespace, policy.Name)
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if len(watches) == 0 {
		m.removePolicyLocked(key)
		return nil
	}

	if existing, ok := m.policies[key]; ok && existing.fingerprint == fp {
		if m.runCtx != nil && !existing.running {
			m.startPolicyWatchesLocked(m.runCtx, key, existing)
		}
		return nil
	}

	m.removePolicyLocked(key)
	pw := &activePolicyWatches{
		namespace:   policy.Namespace,
		policyName:  policy.Name,
		fingerprint: fp,
		watches:     watches,
	}
	m.policies[key] = pw
	if m.runCtx != nil {
		m.startPolicyWatchesLocked(m.runCtx, key, pw)
	}
	return nil
}

// RemovePolicy stops and removes all dynamic informers and cached transition
// state owned by the named policy.
func (m *K8sWatchManager) RemovePolicy(namespace, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removePolicyLocked(namespace + "/" + name)
}

func (m *K8sWatchManager) removePolicyLocked(key string) {
	if pw, ok := m.policies[key]; ok {
		m.stopPolicyWatchesLocked(pw)
		delete(m.policies, key)
	}
	for tk := range m.matchedState {
		if tk.policyKey == key {
			delete(m.matchedState, tk)
		}
	}
}

func (m *K8sWatchManager) stopPolicyWatchesLocked(pw *activePolicyWatches) {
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
			slog.String("policy", pw.policyName),
			slog.String("trigger", w.triggerName),
			slog.Any("namespaces", formatWatchNamespaces(w.namespaces)),
		)
	}
}

// ActiveWatchCount returns the number of active informer instances for a policy.
func (m *K8sWatchManager) ActiveWatchCount(namespace, name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	pw, ok := m.policies[namespace+"/"+name]
	if !ok {
		return 0
	}
	count := 0
	for _, w := range pw.watches {
		count += len(w.namespaces)
	}
	return count
}

// WaitForSync blocks until Start has launched all initial informers and their
// caches have synced, or ctx expires. Intended for deterministic startup checks and tests.
func (m *K8sWatchManager) WaitForSync(ctx context.Context) bool {
	select {
	case <-m.startedCh:
	case <-ctx.Done():
		return false
	}

	m.mu.Lock()
	var fns []cache.InformerSynced
	for _, pw := range m.policies {
		fns = append(fns, pw.syncFns...)
	}
	m.mu.Unlock()
	if len(fns) == 0 {
		return true
	}
	return cache.WaitForCacheSync(ctx.Done(), fns...)
}

func (m *K8sWatchManager) buildDesiredWatches(policy *faberv1alpha1.MaintenancePolicy) ([]desiredK8sWatch, string, error) {
	var (
		out      []desiredK8sWatch
		rawCheck = make([]map[string]any, 0)
	)
	for idx, trig := range policy.Spec.Triggers {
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
		if err := ValidateTriggerWatchNamespaces(trigName, trig.Kubernetes.Namespaces, m.watchNamespaces); err != nil {
			return nil, "", fmt.Errorf("triggers[%d].kubernetes: %w", idx, err)
		}
		namespaces := normalizeNamespaces(trig.Kubernetes.Namespaces)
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

func (m *K8sWatchManager) startPolicyWatchesLocked(parentCtx context.Context, policyKey string, pw *activePolicyWatches) {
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
			if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
				AddFunc: func(obj any) {
					u := asUnstructured(obj)
					if u == nil {
						return
					}
					m.handleEvent(watchCtx, policyKey, pw.namespace, pw.policyName, watchSpec, K8sEventAdded, u, nil)
				},
				UpdateFunc: func(oldObj, newObj any) {
					newU := asUnstructured(newObj)
					if newU == nil {
						return
					}
					oldU := asUnstructured(oldObj)
					m.handleEvent(watchCtx, policyKey, pw.namespace, pw.policyName, watchSpec, K8sEventModified, newU, oldU)
				},
				DeleteFunc: func(obj any) {
					u := asUnstructured(obj)
					if u == nil {
						return
					}
					m.handleEvent(watchCtx, policyKey, pw.namespace, pw.policyName, watchSpec, K8sEventDeleted, u, nil)
				},
			}); err != nil {
				m.logger.Error("register k8s watch event handler failed",
					slog.String("policy", pw.policyName),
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
				slog.String("policy", pw.policyName),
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
	policyKey, policyNamespace, policyName string,
	watchSpec desiredK8sWatch,
	eventType string,
	obj, oldObj *unstructured.Unstructured,
) {
	if ctx.Err() != nil {
		return
	}
	// Defense-in-depth client-side label selector filtering (also ensures
	// deterministic filtering with client-go fake dynamic watch streams).
	if watchSpec.selector != nil && !watchSpec.selector.Matches(labels.Set(obj.GetLabels())) {
		return
	}

	var oldMap any
	if oldObj != nil {
		oldMap = oldObj.Object
	}
	eventMap := map[string]any{
		"type":      eventType,
		"object":    obj.Object,
		"oldObject": oldMap,
	}

	matched, err := m.cel.EvalMatch(watchSpec.matchExpr, eventMap, nil)
	if err != nil {
		m.logger.Warn("k8s watch match cel evaluation failed",
			slog.String("policy", policyName),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("event_type", eventType),
			slog.Any("error", err),
		)
		return
	}

	tk := transitionKey{
		policyKey:   policyKey,
		triggerName: watchSpec.triggerName,
		objectID:    objectIdentity(obj),
	}

	shouldFire := m.recordTransition(tk, eventType, matched)
	if !shouldFire {
		return
	}

	fireCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := m.createRunForEvent(fireCtx, policyNamespace, policyName, watchSpec, obj, eventMap); err != nil {
		m.logger.Error("create remediation run from k8s watch failed",
			slog.String("policy", policyName),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("object", obj.GetNamespace()+"/"+obj.GetName()),
			slog.Any("error", err),
		)
	}
}

func (m *K8sWatchManager) recordTransition(tk transitionKey, eventType string, matched bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Policy may have been removed or suspended concurrently while this event was in flight.
	if _, active := m.policies[tk.policyKey]; !active {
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
	policyNamespace, policyName string,
	watchSpec desiredK8sWatch,
	obj *unstructured.Unstructured,
	eventMap map[string]any,
) error {
	var rawPolicy faberv1alpha1.MaintenancePolicy
	if err := m.k8sClient.Get(ctx, types.NamespacedName{Namespace: policyNamespace, Name: policyName}, &rawPolicy); err != nil {
		return fmt.Errorf("load policy %s/%s: %w", policyNamespace, policyName, err)
	}
	expanded, tmpl, err := presets.ResolvePolicy(ctx, m.k8sClient, &rawPolicy)
	if err != nil {
		return fmt.Errorf("resolve policy %s/%s: %w", policyNamespace, policyName, err)
	}
	policy := *expanded
	if policy.Spec.Suspended {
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

	dedupeKey, err := m.cel.EvalDedupeKey(policy.Spec.Policy.DedupeKey, inputMap)
	if err != nil {
		return fmt.Errorf("eval dedupeKey cel: %w", err)
	}
	if dedupeKey == "" {
		dedupeKey = defaultK8sWatchDedupeKey(policy.Name, watchSpec.kind, obj, inputMap)
	}

	corrSpec, corrErr := resolveCorrelationSpec(tmpl, &rawPolicy)
	if corrErr != nil {
		return fmt.Errorf("resolve correlation for %s/%s: %w", policyNamespace, policyName, corrErr)
	}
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
			faberv1alpha1.AnnotationSourceAPIVersion: sourceAPIVersion,
			faberv1alpha1.AnnotationSourceKind:       sourceKind,
			faberv1alpha1.AnnotationSourceNamespace:  obj.GetNamespace(),
			faberv1alpha1.AnnotationSourceName:       obj.GetName(),
			faberv1alpha1.AnnotationTriggerName:      watchSpec.triggerName,
		}
		ev := buildK8sCorrelatedEvent(&policy, watchSpec.triggerName, dedupeKey, obj, sourceKind, inputMap, annotations, m.now())
		if submitErr := m.correlator.Submit(ctx, corrSpec, ev); submitErr != nil {
			return fmt.Errorf("submit correlated k8s event: %w", submitErr)
		}
		return nil
	}

	// Serialize dedupe, cooldown, queue-cap checks and CR creation so concurrent
	// watch bursts cannot race past maxQueuedRuns.
	m.queueGate.Lock()
	defer m.queueGate.Unlock()

	// Deduplicate against any in-flight or settling run and enforce cooldown/maxRunsPerKey.
	if existing, err := m.findActiveOrSettlingRun(ctx, &policy, dedupeKey); err != nil {
		return fmt.Errorf("check active runs: %w", err)
	} else if existing != "" {
		m.logger.Debug("coalesced k8s watch event into existing run",
			slog.String("policy", policy.Name),
			slog.String("dedupe_key", dedupeKey),
			slog.String("run", existing),
		)
		return nil
	}

	if cooledDown, err := m.isCooledDown(ctx, &policy, dedupeKey); err != nil {
		return fmt.Errorf("check cooldown: %w", err)
	} else if cooledDown {
		m.logger.Debug("suppressed k8s watch event during cooldown",
			slog.String("policy", policy.Name),
			slog.String("dedupe_key", dedupeKey),
		)
		return nil
	}

	maxQueued := effectiveMaxQueuedRuns(&policy)
	queuedCount, err := m.queueGate.CountQueuedOrActive(ctx, m.k8sClient, policy.Namespace, policy.Name)
	if err != nil {
		return fmt.Errorf("count queued runs: %w", err)
	}
	if queuedCount >= maxQueued {
		m.logger.Warn("dropped k8s watch trigger because policy queue is full",
			slog.String("policy", policy.Name),
			slog.String("trigger", watchSpec.triggerName),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("queued_runs", queuedCount),
			slog.Int("max_queued_runs", maxQueued),
		)
		if m.metrics != nil {
			m.metrics.IncTriggerDropped(policy.Name, observability.TriggerDropReasonQueueFull)
		}
		m.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventTriggerDropped,
			Namespace: policy.Namespace,
			Policy:    policy.Name,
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

	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateRunName(policy.Name),
			Namespace: policy.Namespace,
			Labels: map[string]string{
				LabelPolicy:        policy.Name,
				LabelTriggerSource: "kubernetes",
			},
			Annotations: map[string]string{
				faberv1alpha1.AnnotationSourceAPIVersion: sourceAPIVersion,
				faberv1alpha1.AnnotationSourceKind:       sourceKind,
				faberv1alpha1.AnnotationSourceNamespace:  obj.GetNamespace(),
				faberv1alpha1.AnnotationSourceName:       obj.GetName(),
				faberv1alpha1.AnnotationTriggerName:      watchSpec.triggerName,
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: policy.Name},
			TriggerSource: "kubernetes",
			TriggerOrigin: faberv1alpha1.TriggerOriginTrigger,
			DedupeKey:     dedupeKey,
			Input:         &apiextensionsv1.JSON{Raw: inputJSON},
		},
	}
	if err := m.k8sClient.Create(ctx, run); err != nil {
		return fmt.Errorf("create remediation run: %w", err)
	}
	m.queueGate.RecordCreated(run.Namespace, policy.Name, run.Name)
	m.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTriggerAccepted,
		Namespace: run.Namespace,
		Policy:    policy.Name,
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

func (m *K8sWatchManager) findActiveOrSettlingRun(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, dedupeKey string) (string, error) {
	var list faberv1alpha1.RemediationRunList
	if err := m.k8sClient.List(ctx, &list, client.InNamespace(policy.Namespace)); err != nil {
		return "", err
	}
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.PolicyRef.Name != policy.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if !r.Status.Phase.IsTerminal() {
			return r.Name, nil
		}
	}
	return "", nil
}

func (m *K8sWatchManager) isCooledDown(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, dedupeKey string) (bool, error) {
	if policy.Spec.Policy.Cooldown == nil || policy.Spec.Policy.Cooldown.Duration <= 0 {
		return false, nil
	}
	cutoff := m.now().UTC().Add(-policy.Spec.Policy.Cooldown.Duration)
	maxPerKey := int(policy.Spec.Policy.MaxRunsPerKey)
	if maxPerKey <= 0 {
		maxPerKey = 1
	}

	if m.store != nil {
		records, err := m.store.ListRecentByDedupeKey(ctx, policy.Name, dedupeKey, maxPerKey+5)
		if err != nil {
			return false, err
		}
		recentCount := 0
		for _, rec := range records {
			if rec.Phase == string(faberv1alpha1.RunPhaseSkipped) || rec.Phase == string(faberv1alpha1.RunPhaseCancelled) {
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

	var list faberv1alpha1.RemediationRunList
	if err := m.k8sClient.List(ctx, &list, client.InNamespace(policy.Namespace)); err != nil {
		return false, err
	}
	k8sCount := 0
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.PolicyRef.Name != policy.Name || r.Spec.DedupeKey != dedupeKey {
			continue
		}
		if r.Status.FinishedAt != nil && !r.Status.FinishedAt.Time.Before(cutoff) &&
			r.Status.Phase != faberv1alpha1.RunPhaseSkipped &&
			r.Status.Phase != faberv1alpha1.RunPhaseCancelled {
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

func defaultK8sWatchDedupeKey(policyName, watchKind string, obj *unstructured.Unstructured, inputMap map[string]any) string {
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
	return DefaultDedupeKey(policyName, inputMap)
}

func objectIdentity(u *unstructured.Unstructured) string {
	if uid := strings.TrimSpace(string(u.GetUID())); uid != "" {
		return uid
	}
	return u.GetNamespace() + "/" + u.GetName()
}
