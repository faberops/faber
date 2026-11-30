// Package v1alpha1 contains API Schema definitions for the faberops.dev v1alpha1 API group.
//
// +kubebuilder:object:generate=true
// +groupName=faberops.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "faberops.dev", Version: "v1alpha1"}

	// SchemeBuilder is used to add Go types to the GroupVersionKind scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&ActionProfile{},
		&ActionProfileList{},
		&GitOpsRepository{},
		&GitOpsRepositoryList{},
		&MaintenancePolicy{},
		&MaintenancePolicyList{},
		&ModelProfile{},
		&ModelProfileList{},
		&NotificationProfile{},
		&NotificationProfileList{},
		&PolicyTemplate{},
		&PolicyTemplateList{},
		&RemediationRun{},
		&RemediationRunList{},
		&TargetCluster{},
		&TargetClusterList{},
		&ToolProfile{},
		&ToolProfileList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
