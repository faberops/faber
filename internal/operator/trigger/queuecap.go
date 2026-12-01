package trigger

import (
	"context"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

const defaultRecentRunTTL = 15 * time.Second

// PolicyQueueGate serializes trigger admission and tracks recently created runs
// across watch and webhook triggers so informer cache lag cannot allow bursts
// to overshoot policy.spec.policy.maxQueuedRuns.
type PolicyQueueGate struct {
	mu        sync.Mutex
	recent    map[string]map[string]time.Time // "ns/policy" -> runName -> expiresAt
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

// RecordCreated records a newly created RemediationRun name so subsequent burst
// checks count it immediately even before the informer cache observes the object.
// Caller must hold Lock().
func (g *PolicyQueueGate) RecordCreated(namespace, policyName, runName string) {
	if runName == "" {
		return
	}
	key := namespace + "/" + policyName
	if g.recent[key] == nil {
		g.recent[key] = make(map[string]time.Time)
	}
	g.recent[key][runName] = g.now().Add(g.ttl)
}

// CountQueuedOrActive returns the current number of queued or active runs for a
// policy, combining live list results with any recently created runs not yet
// visible in the list client. Caller must hold Lock().
func (g *PolicyQueueGate) CountQueuedOrActive(ctx context.Context, k8sClient client.Client, namespace, policyName string) (int, error) {
	reader := client.Reader(k8sClient)
	if g.apiReader != nil {
		reader = g.apiReader
	}
	var list faberv1alpha1.RemediationRunList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return 0, err
	}

	observed := make(map[string]struct{}, len(list.Items))
	count := 0
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.PolicyRef.Name != policyName {
			continue
		}
		observed[r.Name] = struct{}{}
		if isQueuedOrActivePhase(r.Status.Phase) {
			count++
		}
	}

	key := namespace + "/" + policyName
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

func effectiveMaxQueuedRuns(policy *faberv1alpha1.MaintenancePolicy) int {
	if policy != nil && policy.Spec.Policy.MaxQueuedRuns > 0 {
		return int(policy.Spec.Policy.MaxQueuedRuns)
	}
	return int(faberv1alpha1.DefaultMaxQueuedRuns)
}

func isQueuedOrActivePhase(phase faberv1alpha1.RunPhase) bool {
	switch phase {
	case "",
		faberv1alpha1.RunPhasePending,
		faberv1alpha1.RunPhaseSettling,
		faberv1alpha1.RunPhaseRunning,
		faberv1alpha1.RunPhaseVerifying:
		return true
	default:
		return false
	}
}
