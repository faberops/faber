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
		Scopes: []Scope{
			{
				APIGroups:  []string{""},
				Resources:  []string{"pods", "events", "secrets"}, // secrets must still be blocked!
				Namespaces: []string{"observability"},
				Verbs:      []ReadVerb{ReadVerbGet, ReadVerbList},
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
	if err := tk.CheckScope("*", "secret", "observability", ReadVerbGet); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("expected ErrSecretAccessDenied on singular secret, got %v", err)
	}
}

func TestToolkitEnforcesReadOnlyVerbsAndWildcardSecretBlock(t *testing.T) {
	tk, err := NewToolkit(Config{
		Scopes: []Scope{
			{
				APIGroups: []string{"*"},
				Resources: []string{"*"},
				Verbs:     []ReadVerb{ReadVerbGet},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	if err := tk.CheckScope("", "secrets", "default", ReadVerbGet); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("wildcard scope must still block secrets, got %v", err)
	}
	if err := tk.CheckScope("", "pods", "default", ReadVerbList); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("list must be denied when only get verb is granted, got %v", err)
	}
	if err := tk.CheckScope("", "pods", "default", ReadVerb("delete")); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("non-read-only verb must be denied, got %v", err)
	}
}

func TestToolkitListCompactSummaryForLargeFleet(t *testing.T) {
	scheme := runtime.NewScheme()
	objs := make([]runtime.Object, 0, 102)
	for i := 0; i < 100; i++ {
		readyStatus := "True"
		reason := "SecretSynced"
		msg := "Secret was synced"
		if i == 77 {
			readyStatus = "False"
			reason = "SecretSyncedError"
			msg = "1Password connect item missing"
		}
		objs = append(objs, &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "external-secrets.io/v1",
				"kind":       "ExternalSecret",
				"metadata": map[string]any{
					"name":      "es-" + string(rune('a'+(i/26))) + string(rune('a'+(i%26))),
					"namespace": "apps",
					"annotations": map[string]any{
						"kubectl.kubernetes.io/last-applied-configuration": strings.Repeat("x", 1500),
					},
				},
				"spec": map[string]any{
					"refreshInterval": "1h",
					"data":            []any{map[string]any{"secretKey": "k", "remoteRef": map[string]any{"key": "vault/item"}}},
				},
				"status": map[string]any{
					"conditions": []any{
						map[string]any{
							"type":    "Ready",
							"status":  readyStatus,
							"reason":  reason,
							"message": msg,
						},
					},
				},
			},
		})
	}
	objs = append(objs, &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "cert-manager.io/v1",
			"kind":       "Certificate",
			"metadata":   map[string]any{"name": "wildcard", "namespace": "network"},
			"status": map[string]any{
				"notAfter":    "2026-12-05T00:00:00Z",
				"renewalTime": "2026-11-30T00:00:00Z",
				"conditions": []any{
					map[string]any{"type": "Ready", "status": "True", "reason": "Ready"},
				},
			},
		},
	})

	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "external-secrets.io", Version: "v1", Resource: "externalsecrets"}: "ExternalSecretList",
		{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}:        "CertificateList",
	}
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objs...)

	tk, err := NewToolkit(Config{
		Scopes: []Scope{
			{
				APIGroups: []string{"external-secrets.io", "cert-manager.io"},
				Resources: []string{"externalsecrets", "certificates"},
				Verbs:     []ReadVerb{ReadVerbGet, ReadVerbList},
			},
		},
		DynamicClient: dynClient,
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	ctx := context.Background()
	esOut, err := tk.List(ctx, ListArgs{APIGroup: "external-secrets.io", Version: "v1", Resource: "externalsecrets"})
	if err != nil {
		t.Fatalf("List externalsecrets: %v", err)
	}
	if len(esOut) >= 16384 {
		t.Fatalf("compact summary for 100 ExternalSecrets should fit under 16 KiB, got %d bytes", len(esOut))
	}
	if !strings.Contains(esOut, `"count":100`) {
		t.Fatalf("expected all 100 ExternalSecrets returned, got: %.200s", esOut)
	}
	if !strings.Contains(esOut, `"reason":"SecretSyncedError"`) || !strings.Contains(esOut, `"1Password connect item missing"`) {
		t.Fatalf("expected failing ExternalSecret details preserved in summary")
	}

	certOut, err := tk.List(ctx, ListArgs{APIGroup: "cert-manager.io", Version: "v1", Resource: "certificates"})
	if err != nil {
		t.Fatalf("List certificates: %v", err)
	}
	if !strings.Contains(certOut, `"notAfter":"2026-12-05T00:00:00Z"`) || !strings.Contains(certOut, `"ready":"True"`) {
		t.Fatalf("expected Certificate notAfter and ready in summary, got: %s", certOut)
	}

	fullOut, err := tk.List(ctx, ListArgs{APIGroup: "external-secrets.io", Version: "v1", Resource: "externalsecrets", Limit: 1, Full: true})
	if err != nil {
		t.Fatalf("List full externalsecrets: %v", err)
	}
	if !strings.Contains(fullOut, `"refreshInterval":"1h"`) {
		t.Fatalf("expected Full=true to return full spec, got: %s", fullOut)
	}
}
