package trigger

import (
	"context"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const defaultRecentRunTTL = 15 * time.Second

// PolicyQueueGate serializes trigger admission and tracks recently created runs
// across watch, webhook, and polling triggers so informer cache lag cannot allow
// bursts to overshoot limits.maxQueuedRuns.
type PolicyQueueGate struct {
	mu        sync.Mutex
	recent    map[string]map[string]time.Time // "ns/automation" -> runName -> expiresAt
	ttl       time.Duration
	now       func() time.Time
	apiReader client.Reader
}

// NewPolicyQueueGate constructs a PolicyQueueGate. apiReader is optional and,
// when provided, is used for uncached queue-depth reads instead of the informer cache.
func NewPolicyQueueGate(apiReader client.Reader, nowFn func() time.Time) *PolicyQueueGate {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &PolicyQueueGate{
		recent:    make(map[string]map[string]time.Time),
		ttl:       defaultRecentRunTTL,
		now:       nowFn,
		apiReader: apiReader,
	}
}

// Lock serializes dedupe, cooldown, queue-cap checks and CR creation across triggers.
func (g *PolicyQueueGate) Lock() {
	g.mu.Lock()
}

// Unlock releases the trigger admission lock.
func (g *PolicyQueueGate) Unlock() {
	g.mu.Unlock()
}

// RecordCreated records a newly created AutomationRun name so subsequent burst
// checks count it immediately even before the informer cache observes the object.
// Caller must hold Lock().
func (g *PolicyQueueGate) RecordCreated(namespace, automationName, runName string) {
	if runName == "" {
		return
	}
	key := namespace + "/" + automationName
	if g.recent[key] == nil {
		g.recent[key] = make(map[string]time.Time)
	}
	g.recent[key][runName] = g.now().Add(g.ttl)
}

// CountQueuedOrActive returns the current number of queued or active runs for an
// Automation, combining live list results with any recently created runs not yet
// visible in the list client. Caller must hold Lock().
func (g *PolicyQueueGate) CountQueuedOrActive(ctx context.Context, k8sClient client.Client, namespace, automationName string) (int, error) {
	reader := client.Reader(k8sClient)
	if g.apiReader != nil {
		reader = g.apiReader
	}
	var list faberv1beta1.AutomationRunList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return 0, err
	}

	observed := make(map[string]struct{}, len(list.Items))
	count := 0
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.AutomationRef.Name != automationName {
			continue
		}
		observed[r.Name] = struct{}{}
		if isQueuedOrActivePhase(r.Status.Phase) {
			count++
		}
	}

	key := namespace + "/" + automationName
	if entries := g.recent[key]; len(entries) > 0 {
		now := g.now()
		for name, exp := range entries {
			if _, seen := observed[name]; seen || !now.Before(exp) {
				delete(entries, name)
				continue
			}
			count++
		}
		if len(entries) == 0 {
			delete(g.recent, key)
		}
	}

	return count, nil
}

func effectiveMaxQueuedRuns(limits *faberv1beta1.RunLimits) int {
	if limits != nil && limits.MaxQueuedRuns > 0 {
		return int(limits.MaxQueuedRuns)
	}
	return int(DefaultMaxQueuedRuns)
}

func isQueuedOrActivePhase(phase faberv1beta1.RunPhase) bool {
	switch phase {
	case "",
		faberv1beta1.RunPhasePending,
		faberv1beta1.RunPhaseSettling,
		faberv1beta1.RunPhaseRunning,
		faberv1beta1.RunPhaseVerifying:
		return true
	default:
		return false
	}
}
