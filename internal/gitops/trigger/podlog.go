package trigger

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultPodLogMaxPods is the default cap on pods inspected per podLog trigger poll.
	DefaultPodLogMaxPods = 10
	// MaxPodLogPods is the hard upper cap on pods inspected per podLog trigger poll.
	MaxPodLogPods = 50

	defaultPodLogInterval         = 30 * time.Second
	defaultPodLogWindow           = 5 * time.Minute
	defaultPodLogMaxBytesPerPod   = 512 * 1024
	defaultPodLogMaxScannerBuffer = 64 * 1024
)

// PodLogFetcher retrieves bounded log streams for a Kubernetes pod container.
type PodLogFetcher interface {
	FetchPodLogs(ctx context.Context, namespace, podName, container string, sinceSeconds int64, limitBytes int64) (io.ReadCloser, error)
}

// KubePodLogFetcher implements PodLogFetcher using a Kubernetes clientset.
type KubePodLogFetcher struct {
	Client kubernetes.Interface
}

// FetchPodLogs opens a bounded log stream for namespace/podName via the Kubernetes API.
func (f *KubePodLogFetcher) FetchPodLogs(ctx context.Context, namespace, podName, container string, sinceSeconds int64, limitBytes int64) (io.ReadCloser, error) {
	if f == nil || f.Client == nil {
		return nil, errors.New("trigger: kubernetes clientset is required for pod log streaming")
	}
	opts := &corev1.PodLogOptions{
		Container: container,
	}
	if sinceSeconds > 0 {
		opts.SinceSeconds = &sinceSeconds
	}
	if limitBytes > 0 {
		opts.LimitBytes = &limitBytes
	}
	return f.Client.CoreV1().Pods(namespace).GetLogs(podName, opts).Stream(ctx)
}

// PodLogManagerConfig configures PodLogManager.
type PodLogManagerConfig struct {
	K8sClient         client.Client
	APIReader         client.Reader
	KubeClient        kubernetes.Interface
	LogFetcher        PodLogFetcher
	QueueGate         *PolicyQueueGate
	Store             store.RunStore
	Metrics           *observability.Metrics
	Audit             *observability.AuditLogger
	CEL               *CELEvaluator
	Correlator        EventCorrelator
	WatchNamespaces   []string
	PollInterval      time.Duration
	MaxLogBytesPerPod int64
	Logger            *slog.Logger
	Now               func() time.Time
}

type podLogTriggerEntry struct {
	triggerName string
	spec        faberv1alpha1.PodLogTrigger
}

type podLogPolicyState struct {
	namespace  string
	policyName string
	entries    []podLogTriggerEntry
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

// PodLogManager performs zero-dependency direct bounded Kubernetes pod log
// pattern matching with hard maxPods and memory caps.
type PodLogManager struct {
	emitter           *triggerRunEmitter
	fetcher           PodLogFetcher
	watchNamespaces   []string
	pollInterval      time.Duration
	maxLogBytesPerPod int64
	logger            *slog.Logger
	now               func() time.Time

	mu       sync.Mutex
	runCtx   context.Context
	started  bool
	policies map[string]*podLogPolicyState
}

// NewPodLogManager creates a PodLogManager.
func NewPodLogManager(cfg PodLogManagerConfig) (*PodLogManager, error) {
	emitter, err := newTriggerRunEmitter(
		cfg.K8sClient, cfg.APIReader, cfg.QueueGate, cfg.Store,
		cfg.Metrics, cfg.Audit, cfg.CEL, cfg.Logger, cfg.Now, cfg.Correlator,
	)
	if err != nil {
		return nil, err
	}
	fetcher := cfg.LogFetcher
	if fetcher == nil && cfg.KubeClient != nil {
		fetcher = &KubePodLogFetcher{Client: cfg.KubeClient}
	}
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = defaultPodLogInterval
	}
	maxBytes := cfg.MaxLogBytesPerPod
	if maxBytes <= 0 {
		maxBytes = defaultPodLogMaxBytesPerPod
	}
	return &PodLogManager{
		emitter:           emitter,
		fetcher:           fetcher,
		watchNamespaces:   NormalizeWatchNamespaces(cfg.WatchNamespaces),
		pollInterval:      interval,
		maxLogBytesPerPod: maxBytes,
		logger:            emitter.logger,
		now:               emitter.now,
		policies:          make(map[string]*podLogPolicyState),
	}, nil
}

// Start runs all synced podLog polling loops until ctx is cancelled.
func (m *PodLogManager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.runCtx = ctx
	m.started = true
	for _, st := range m.policies {
		m.startPolicyLocked(ctx, st)
	}
	m.mu.Unlock()

	<-ctx.Done()

	m.mu.Lock()
	states := make([]*podLogPolicyState, 0, len(m.policies))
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

// SyncPolicy validates and reconciles podLog triggers for policy.
func (m *PodLogManager) SyncPolicy(policy *faberv1alpha1.MaintenancePolicy) error {
	return m.SyncPolicyContext(context.Background(), policy)
}

// SyncPolicyContext resolves any referenced PolicyTemplate using ctx before
// validating watched namespaces, compiling RE2 patterns and starting pollers.
func (m *PodLogManager) SyncPolicyContext(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy) error {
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

	var entries []podLogTriggerEntry
	for idx, trig := range policy.Spec.Triggers {
		if trig.PodLog == nil {
			continue
		}
		trigName := strings.TrimSpace(trig.Name)
		if trigName == "" {
			trigName = fmt.Sprintf("podlog-%d", idx)
		}
		if err := ValidateTriggerWatchNamespaces(trigName, trig.PodLog.Namespaces, m.watchNamespaces); err != nil {
			return err
		}
		if _, err := CompileSignaturePatterns(trig.PodLog.SignaturePack, trig.PodLog.Patterns); err != nil {
			return err
		}
		if trig.PodLog.LabelSelector != nil {
			if _, err := metav1.LabelSelectorAsSelector(trig.PodLog.LabelSelector); err != nil {
				return fmt.Errorf("trigger: invalid podLog labelSelector on %q: %w", trigName, err)
			}
		}
		entries = append(entries, podLogTriggerEntry{
			triggerName: trigName,
			spec:        *trig.PodLog.DeepCopy(),
		})
	}

	m.replacePolicyEntries(policy.Namespace, policy.Name, entries)
	return nil
}

func (m *PodLogManager) replacePolicyEntries(namespace, policyName string, entries []podLogTriggerEntry) {
	key := namespace + "/" + policyName

	m.mu.Lock()
	prev := m.policies[key]
	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	delete(m.policies, key)

	var next *podLogPolicyState
	if len(entries) > 0 {
		next = &podLogPolicyState{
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

// RemovePolicy stops all podLog pollers owned by namespace/name.
func (m *PodLogManager) RemovePolicy(namespace, name string) {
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

func (m *PodLogManager) startPolicyLocked(baseCtx context.Context, st *podLogPolicyState) {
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

func (m *PodLogManager) pollLoop(ctx context.Context, namespace, policyName string, entry podLogTriggerEntry) {
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pollCtx, cancel := context.WithTimeout(ctx, max(defaultPollHTTPTimeout, m.pollInterval/2))
			_, err := m.PollOnce(pollCtx, namespace, policyName, entry.triggerName, entry.spec)
			cancel()
			if err != nil && ctx.Err() == nil {
				m.logger.Warn("podLog poll failed",
					slog.String("policy", policyName),
					slog.String("trigger", entry.triggerName),
					slog.Any("error", err),
				)
			}
		}
	}
}

// EffectivePodLogMaxPods resolves the bounded pod cap (default 10, hard max 50).
func EffectivePodLogMaxPods(configured int32) int {
	if configured <= 0 {
		return DefaultPodLogMaxPods
	}
	if configured > MaxPodLogPods {
		return MaxPodLogPods
	}
	return int(configured)
}

type workloadMatchAgg struct {
	workloadKind string
	workloadName string
	namespace    string
	pods         []string
	matchCount   int
	samples      []string
}

// PollOnce inspects up to maxPods matching pods for spec, counts RE2 matches per
// workload/pod over spec.Window, and emits RemediationRun objects only when
// matches >= minMatches.
func (m *PodLogManager) PollOnce(
	ctx context.Context,
	policyNamespace, policyName, triggerName string,
	spec faberv1alpha1.PodLogTrigger,
) ([]*faberv1alpha1.RemediationRun, error) {
	if err := ValidateTriggerWatchNamespaces(triggerName, spec.Namespaces, m.watchNamespaces); err != nil {
		return nil, err
	}
	if m.fetcher == nil {
		return nil, errors.New("trigger: pod log fetcher is not configured")
	}

	patterns, err := CompileSignaturePatterns(spec.SignaturePack, spec.Patterns)
	if err != nil {
		return nil, err
	}

	var selector labels.Selector
	if spec.LabelSelector != nil {
		selector, err = metav1.LabelSelectorAsSelector(spec.LabelSelector)
		if err != nil {
			return nil, fmt.Errorf("trigger: parse podLog labelSelector: %w", err)
		}
	}

	window := defaultPodLogWindow
	if spec.Window != nil && spec.Window.Duration > 0 {
		window = spec.Window.Duration
	}
	sinceSeconds := int64(window.Seconds())
	if sinceSeconds < 1 {
		sinceSeconds = 1
	}

	minMatches := int(spec.MinMatches)
	if minMatches <= 0 {
		minMatches = 1
	}
	maxPods := EffectivePodLogMaxPods(spec.MaxPods)

	targetNamespaces := normalizeNamespaces(spec.Namespaces)
	if len(targetNamespaces) == 0 {
		targetNamespaces = []string{metav1.NamespaceAll}
	}

	var pods []corev1.Pod
	for _, ns := range targetNamespaces {
		var list corev1.PodList
		listOpts := []client.ListOption{}
		if ns != metav1.NamespaceAll {
			listOpts = append(listOpts, client.InNamespace(ns))
		}
		if selector != nil {
			listOpts = append(listOpts, client.MatchingLabelsSelector{Selector: selector})
		}
		if err := m.emitter.k8sClient.List(ctx, &list, listOpts...); err != nil {
			return nil, fmt.Errorf("trigger: list pods in namespace %q: %w", ns, err)
		}
		for i := range list.Items {
			p := list.Items[i]
			if selector != nil && !selector.Matches(labels.Set(p.Labels)) {
				continue
			}
			pods = append(pods, p)
		}
	}

	sort.Slice(pods, func(i, j int) bool {
		if pods[i].Namespace != pods[j].Namespace {
			return pods[i].Namespace < pods[j].Namespace
		}
		return pods[i].Name < pods[j].Name
	})

	truncatedPods := false
	if len(pods) > maxPods {
		truncatedPods = true
		pods = pods[:maxPods]
	}

	aggs := make(map[string]*workloadMatchAgg)
	for i := range pods {
		p := &pods[i]
		rc, fetchErr := m.fetcher.FetchPodLogs(ctx, p.Namespace, p.Name, spec.Container, sinceSeconds, m.maxLogBytesPerPod)
		if fetchErr != nil {
			m.logger.Warn("podLog fetch failed",
				slog.String("policy", policyName),
				slog.String("trigger", triggerName),
				slog.String("pod", p.Namespace+"/"+p.Name),
				slog.Any("error", fetchErr),
			)
			continue
		}

		matchedCount, samples := scanPodLogStream(rc, m.maxLogBytesPerPod, patterns)
		if closeErr := rc.Close(); closeErr != nil {
			m.logger.Debug("close pod log stream failed", slog.Any("error", closeErr))
		}
		if matchedCount == 0 {
			continue
		}

		wlKind, wlName := inferPodWorkload(p)
		wlKey := wlKind + "/" + p.Namespace + "/" + wlName
		agg, ok := aggs[wlKey]
		if !ok {
			agg = &workloadMatchAgg{
				workloadKind: wlKind,
				workloadName: wlName,
				namespace:    p.Namespace,
			}
			aggs[wlKey] = agg
		}
		agg.pods = append(agg.pods, p.Name)
		agg.matchCount += matchedCount
		for _, s := range samples {
			if len(agg.samples) >= maxSampleLogLines {
				break
			}
			agg.samples = append(agg.samples, s)
		}
	}

	wlKeys := make([]string, 0, len(aggs))
	for k := range aggs {
		wlKeys = append(wlKeys, k)
	}
	sort.Strings(wlKeys)

	var created []*faberv1alpha1.RemediationRun
	nowStr := m.now().UTC().Format(time.RFC3339)
	for _, k := range wlKeys {
		agg := aggs[k]
		if agg.matchCount < minMatches {
			continue
		}

		inputMap := map[string]any{
			"trigger":       triggerName,
			"triggerSource": TriggerSourcePodLog,
			"kind":          agg.workloadKind,
			"namespace":     agg.namespace,
			"name":          agg.workloadName,
			"pods":          agg.pods,
			"container":     spec.Container,
			"signaturePack": spec.SignaturePack,
			"window":        window.String(),
			"matchCount":    agg.matchCount,
			"minMatches":    minMatches,
			"maxPods":       maxPods,
			"truncatedPods": truncatedPods,
			"samples":       agg.samples,
			"polledAt":      nowStr,
		}
		run, emitted, emitErr := m.emitter.emitRun(ctx, policyNamespace, policyName, TriggerSourcePodLog, triggerName, k, inputMap)
		if emitErr != nil {
			return created, emitErr
		}
		if emitted && run != nil {
			created = append(created, run)
		}
	}

	return created, nil
}

func scanPodLogStream(r io.Reader, maxBytes int64, patterns []*regexp.Regexp) (int, []string) {
	limited := io.LimitReader(r, maxBytes)
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 0, 8*1024), defaultPodLogMaxScannerBuffer)

	count := 0
	var samples []string
	for scanner.Scan() {
		line := scanner.Text()
		if !matchesAnyPattern(line, patterns) {
			continue
		}
		count++
		if len(samples) < maxSampleLogLines {
			samples = append(samples, truncateSample(line, maxSampleLineBytes))
		}
	}
	return count, samples
}

func inferPodWorkload(pod *corev1.Pod) (string, string) {
	if pod == nil {
		return "Pod", ""
	}
	for _, owner := range pod.OwnerReferences {
		if owner.Controller != nil && *owner.Controller {
			if owner.Kind == "ReplicaSet" {
				if idx := strings.LastIndex(owner.Name, "-"); idx > 0 {
					return "Deployment", owner.Name[:idx]
				}
			}
			return owner.Kind, owner.Name
		}
	}
	return "Pod", pod.Name
}
