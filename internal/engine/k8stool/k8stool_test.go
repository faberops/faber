package k8stool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
)

type stubLogFetcher struct {
	logs map[string]string
}

func (s *stubLogFetcher) GetPodLogs(_ context.Context, namespace, podName string, _ *corev1.PodLogOptions) (string, error) {
	return s.logs[namespace+"/"+podName], nil
}

func TestToolkitScopedGetListLogsEventsAndSecretBlock(t *testing.T) {
	scheme := runtime.NewScheme()

	pod := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name":      "app-0",
				"namespace": "observability",
				"labels":    map[string]any{"app": "prometheus"},
			},
		},
	}
	secret := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":      "top-secret",
				"namespace": "observability",
			},
			"data": map[string]any{"token": "c2VjcmV0"},
		},
	}

	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "pods"}:    "PodList",
		{Group: "", Version: "v1", Resource: "secrets"}: "SecretList",
	}
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, pod, secret)
	cs := fake.NewClientset(&corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "ev-1", Namespace: "observability"},
		InvolvedObject: corev1.ObjectReference{
			Kind: "Pod",
			Name: "app-0",
		},
		Type:    "Warning",
		Reason:  "BackOff",
		Message: "Back-off restarting failed container",
		Count:   3,
	})

	tk, err := NewToolkit(Config{
		Scopes: []faberv1alpha1.K8sToolScope{
			{
				APIGroups:  []string{""},
				Resources:  []string{"pods", "events", "secrets"}, // secrets must still be blocked!
				Namespaces: []string{"observability"},
				Verbs:      []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
			},
		},
		DynamicClient: dynClient,
		Clientset:     cs,
		LogFetcher:    &stubLogFetcher{logs: map[string]string{"observability/app-0": "level=error msg=oom"}},
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	ctx := context.Background()

	// Allowed get.
	got, err := tk.Get(ctx, GetArgs{Resource: "pods", Namespace: "observability", Name: "app-0"})
	if err != nil {
		t.Fatalf("Get allowed pod failed: %v", err)
	}
	if !strings.Contains(got, `"name":"app-0"`) {
		t.Errorf("unexpected get output: %s", got)
	}

	// Denied namespace.
	if _, err := tk.Get(ctx, GetArgs{Resource: "pods", Namespace: "kube-system", Name: "coredns"}); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("expected ErrScopeDenied for kube-system, got %v", err)
	}

	// Denied cluster-wide list when scope restricts namespaces.
	if _, err := tk.List(ctx, ListArgs{Resource: "pods"}); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("expected ErrScopeDenied for cluster-wide list, got %v", err)
	}

	// Allowed list with label selector.
	listed, err := tk.List(ctx, ListArgs{Resource: "pods", Namespace: "observability", LabelSelector: "app=prometheus"})
	if err != nil {
		t.Fatalf("List allowed pods failed: %v", err)
	}
	if !strings.Contains(listed, `"count":1`) {
		t.Errorf("unexpected list output: %s", listed)
	}

	// Allowed pod logs.
	logs, err := tk.PodLogs(ctx, PodLogsArgs{Namespace: "observability", Name: "app-0"})
	if err != nil {
		t.Fatalf("PodLogs allowed failed: %v", err)
	}
	if logs != "level=error msg=oom" {
		t.Errorf("logs = %q", logs)
	}

	// Allowed events with filter.
	evOut, err := tk.Events(ctx, EventsArgs{Namespace: "observability", InvolvedObjectName: "app-0"})
	if err != nil {
		t.Fatalf("Events allowed failed: %v", err)
	}
	var parsedEvents struct {
		Count  int            `json:"count"`
		Events []eventSummary `json:"events"`
	}
	if err := json.Unmarshal([]byte(evOut), &parsedEvents); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if parsedEvents.Count != 1 || parsedEvents.Events[0].Reason != "BackOff" {
		t.Fatalf("unexpected events: %+v", parsedEvents)
	}

	// Unconditional secret blocking EVEN when scope explicitly listed "secrets".
	if _, err := tk.Get(ctx, GetArgs{Resource: "secrets", Namespace: "observability", Name: "top-secret"}); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("expected ErrSecretAccessDenied on get secrets, got %v", err)
	}
	if _, err := tk.List(ctx, ListArgs{Resource: "secrets", Namespace: "observability"}); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("expected ErrSecretAccessDenied on list secrets, got %v", err)
	}
	if err := tk.CheckScope("*", "secret", "observability", faberv1alpha1.K8sReadVerbGet); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("expected ErrSecretAccessDenied on singular secret, got %v", err)
	}
}

func TestToolkitEnforcesReadOnlyVerbsAndWildcardSecretBlock(t *testing.T) {
	tk, err := NewToolkit(Config{
		Scopes: []faberv1alpha1.K8sToolScope{
			{
				APIGroups: []string{"*"},
				Resources: []string{"*"},
				Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	if err := tk.CheckScope("", "secrets", "default", faberv1alpha1.K8sReadVerbGet); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("wildcard scope must still block secrets, got %v", err)
	}
	if err := tk.CheckScope("", "pods", "default", faberv1alpha1.K8sReadVerbList); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("list must be denied when only get verb is granted, got %v", err)
	}
	if err := tk.CheckScope("", "pods", "default", faberv1alpha1.K8sReadVerb("delete")); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("non-read-only verb must be denied, got %v", err)
	}
}
