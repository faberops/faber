package eval

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestSafeDynamicClientUnregisteredGVRNoPanic(t *testing.T) {
	t.Parallel()

	env, err := buildMockK8sEnv(nil, nil)
	if err != nil {
		t.Fatalf("buildMockK8sEnv: %v", err)
	}

	unknownGVR := schema.GroupVersionResource{
		Group:    "gateway.envoyproxy.io",
		Version:  "v1",
		Resource: "clienttrafficpolicies",
	}

	if _, err := env.dynClient.Resource(unknownGVR).Namespace("network").List(context.Background(), metav1.ListOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespaced List(unknownGVR) err = %v, want NotFound", err)
	}
	if _, err := env.dynClient.Resource(unknownGVR).List(context.Background(), metav1.ListOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("cluster List(unknownGVR) err = %v, want NotFound", err)
	}

	// Invalid label/field selectors from live LLMs must return BadRequest instead of panicking.
	podsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	if _, err := env.dynClient.Resource(podsGVR).Namespace("default").List(context.Background(), metav1.ListOptions{
		LabelSelector: "!metadata.name in (kube-system,kube-public)",
	}); !apierrors.IsBadRequest(err) {
		t.Fatalf("List(invalid labelSelector) err = %v, want BadRequest", err)
	}
	if _, err := env.dynClient.Resource(podsGVR).List(context.Background(), metav1.ListOptions{
		FieldSelector: "bad===selector",
	}); !apierrors.IsBadRequest(err) {
		t.Fatalf("List(invalid fieldSelector) err = %v, want BadRequest", err)
	}
}
