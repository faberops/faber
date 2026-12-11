package trust

import (
	"context"
	"fmt"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// MatchesAutomation applies the policy selector within the Automation's namespace.
func MatchesAutomation(policy *faberv1beta1.TrustPolicy, auto *faberv1beta1.Automation) bool {
	if policy == nil || auto == nil || policy.Namespace != auto.Namespace {
		return false
	}
	sel := policy.Spec.Selector
	if sel == nil {
		return true
	}
	if len(sel.MatchAutomations) > 0 && !slices.Contains(sel.MatchAutomations, auto.Name) {
		return false
	}
	for key, value := range sel.MatchLabels {
		if auto.Labels == nil || auto.Labels[key] != value {
			return false
		}
	}
	if len(sel.MatchNamespaces) > 0 {
		if auto.Spec.Overrides != nil && len(auto.Spec.Overrides.Namespaces) > 0 {
			for _, namespace := range auto.Spec.Overrides.Namespaces {
				if slices.Contains(sel.MatchNamespaces, namespace) {
					return true
				}
			}
			return false
		}
		return slices.Contains(sel.MatchNamespaces, auto.Namespace)
	}
	return true
}

// SelectMatchingPolicy returns the most restrictive matching policy. The kill
// switch takes precedence, then the lowest ceiling, then the policy name.
func SelectMatchingPolicy(policies []faberv1beta1.TrustPolicy, auto *faberv1beta1.Automation) *faberv1beta1.TrustPolicy {
	var selected *faberv1beta1.TrustPolicy
	for i := range policies {
		candidate := &policies[i]
		if MatchesAutomation(candidate, auto) && (selected == nil || moreRestrictivePolicy(candidate, selected)) {
			selected = candidate
		}
	}
	if selected == nil {
		return nil
	}
	return selected.DeepCopy()
}

func moreRestrictivePolicy(a, b *faberv1beta1.TrustPolicy) bool {
	if a.Spec.KillSwitch != b.Spec.KillSwitch {
		return a.Spec.KillSwitch
	}
	if ar, br := policyCeilingRank(a), policyCeilingRank(b); ar != br {
		return ar < br
	}
	return a.Name < b.Name
}

func policyCeilingRank(policy *faberv1beta1.TrustPolicy) int {
	if !policy.Spec.DefaultCeiling.IsValid() {
		return DefaultTrustPolicyCeiling.Rank()
	}
	return policy.Spec.DefaultCeiling.Rank()
}

// SelectMatchingPolicyForAutomation lists policies owned by the Automation's
// namespace and selects the most restrictive match.
func SelectMatchingPolicyForAutomation(ctx context.Context, reader client.Reader, auto *faberv1beta1.Automation) (*faberv1beta1.TrustPolicy, error) {
	if reader == nil || auto == nil {
		return nil, nil
	}
	var list faberv1beta1.TrustPolicyList
	if err := reader.List(ctx, &list, client.InNamespace(auto.Namespace)); err != nil {
		return nil, fmt.Errorf("list TrustPolicies in %s: %w", auto.Namespace, err)
	}
	return SelectMatchingPolicy(list.Items, auto), nil
}
