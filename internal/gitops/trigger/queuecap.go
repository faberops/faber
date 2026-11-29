package trigger

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
)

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

func countQueuedOrActiveRuns(ctx context.Context, k8sClient client.Client, namespace, policyName string) (int, error) {
	var list faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return 0, err
	}
	count := 0
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.PolicyRef.Name != policyName {
			continue
		}
		if isQueuedOrActivePhase(r.Status.Phase) {
			count++
		}
	}
	return count, nil
}
