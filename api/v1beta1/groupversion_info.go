// Package v1beta1 contains API Schema definitions for the faberops.dev v1beta1 API group.
//
// +kubebuilder:object:generate=true
// +groupName=faberops.dev
package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: "faberops.dev", Version: "v1beta1"}

	// SchemeBuilder is used to add Go types to the GroupVersionKind scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&Automation{},
		&AutomationList{},
		&AutomationRun{},
		&AutomationRunList{},
		&Connector{},
		&ConnectorList{},
		&Playbook{},
		&PlaybookList{},
		&Repository{},
		&RepositoryList{},
		&TargetCluster{},
		&TargetClusterList{},
		&TrustPolicy{},
		&TrustPolicyList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
