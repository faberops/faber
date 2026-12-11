package trust

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestSelectMatchingPolicyPrecedence(t *testing.T) {
	auto := &faberv1beta1.Automation{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ops"}}
	policies := []faberv1beta1.TrustPolicy{
		{ObjectMeta: metav1.ObjectMeta{Name: "a-open", Namespace: "ops"}, Spec: faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto}},
		{ObjectMeta: metav1.ObjectMeta{Name: "z-hitl", Namespace: "ops"}, Spec: faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelHITL}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b-default", Namespace: "ops"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "kill-switch", Namespace: "ops"}, Spec: faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelAuto, KillSwitch: true}},
		{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: "other"}, Spec: faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelObserve, KillSwitch: true}},
	}
	if got := SelectMatchingPolicy(policies, auto); got == nil || got.Name != "kill-switch" {
		t.Fatalf("with kill switch got %v, want kill-switch", got)
	}
	policies[3].Spec.KillSwitch = false
	if got := SelectMatchingPolicy(policies, auto); got == nil || got.Name != "b-default" {
		t.Fatalf("without kill switch got %v, want b-default", got)
	}
}
