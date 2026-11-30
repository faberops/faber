package k8stool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

type stubClusterLogFetcher struct {
	prefix string
}

func (f *stubClusterLogFetcher) GetPodLogs(_ context.Context, namespace, podName string, _ *corev1.PodLogOptions) (string, error) {
	return f.prefix + ":" + namespace + "/" + podName, nil
}

func newTestPodUnstructured(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"namespace": ns,
				"name":      name,
			},
			"status": map[string]any{
				"phase": "Running",
			},
		},
	}
}

func TestMultiClusterToolkitIsolationAndSafety(t *testing.T) {
	gvrListKinds := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "pods"}: "PodList",
	}

	localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		gvrListKinds,
		newTestPodUnstructured("default", "local-pod"),
	)
	remoteProdDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		gvrListKinds,
		newTestPodUnstructured("apps", "prod-pod"),
		newTestPodUnstructured("kube-system", "sys-pod"),
	)
	remoteStageDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		gvrListKinds,
		newTestPodUnstructured("apps", "stage-pod"),
	)

	localCS := k8sfake.NewClientset(&corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "ev-local", Namespace: "default"},
		Reason:     "LocalEvent",
	})
	prodCS := k8sfake.NewClientset(&corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "ev-prod", Namespace: "apps"},
		Reason:     "ProdEvent",
	})

	tk, err := NewToolkit(Config{
		DynamicClient: localDyn,
		Clientset:     localCS,
		LogFetcher:    &stubClusterLogFetcher{prefix: "local"},
		Scopes: []Scope{
			{
				APIGroups:  []string{""},
				Resources:  []string{"pods", "events"},
				Namespaces: []string{"default"},
				Verbs:      []ReadVerb{ReadVerbGet, ReadVerbList},
			},
			{
				Cluster:    "prod-eu",
				APIGroups:  []string{""},
				Resources:  []string{"pods", "events", "*"},
				Namespaces: []string{"apps", "kube-system"},
				Verbs:      []ReadVerb{ReadVerbGet, ReadVerbList},
			},
		},
		ClusterClients: map[string]ClusterClient{
			"prod-eu": {
				DynamicClient:     remoteProdDyn,
				Clientset:         prodCS,
				LogFetcher:        &stubClusterLogFetcher{prefix: "prod-eu"},
				AllowedNamespaces: []string{"apps"},
				DefaultNamespace:  "apps",
			},
			"staging": {
				DynamicClient:     remoteStageDyn,
				AllowedNamespaces: []string{"apps"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewToolkit: %v", err)
	}

	ctx := context.Background()

	// 1. Local read works with empty cluster and with explicit "local".
	for _, clusterArg := range []string{"", "local", "LOCAL"} {
		raw, err := tk.Get(ctx, GetArgs{
			Cluster:   clusterArg,
			Resource:  "pods",
			Namespace: "default",
			Name:      "local-pod",
		})
		if err != nil {
			t.Fatalf("local Get(%q): %v", clusterArg, err)
		}
		if !strings.Contains(raw, `"local-pod"`) {
			t.Fatalf("expected local-pod in %s", raw)
		}
	}

	// 2. Remote read works on configured cluster and applies DefaultNamespace when omitted.
	rawProd, err := tk.Get(ctx, GetArgs{
		Cluster:  "prod-eu",
		Resource: "pods",
		Name:     "prod-pod",
	})
	if err != nil {
		t.Fatalf("remote prod Get: %v", err)
	}
	if !strings.Contains(rawProd, `"prod-pod"`) {
		t.Fatalf("expected prod-pod in %s", rawProd)
	}

	// 3. Remote List, PodLogs, and Events route to remote clients.
	listRaw, err := tk.List(ctx, ListArgs{Cluster: "prod-eu", Resource: "pods"})
	if err != nil {
		t.Fatalf("remote prod List: %v", err)
	}
	if !strings.Contains(listRaw, `"prod-pod"`) || strings.Contains(listRaw, `"local-pod"`) {
		t.Fatalf("unexpected remote list output: %s", listRaw)
	}

	logs, err := tk.PodLogs(ctx, PodLogsArgs{Cluster: "prod-eu", Name: "prod-pod"})
	if err != nil {
		t.Fatalf("remote prod PodLogs: %v", err)
	}
	if logs != "prod-eu:apps/prod-pod" {
		t.Fatalf("got logs %q, want prod-eu:apps/prod-pod", logs)
	}

	eventsRaw, err := tk.Events(ctx, EventsArgs{Cluster: "prod-eu"})
	if err != nil {
		t.Fatalf("remote prod Events: %v", err)
	}
	if !strings.Contains(eventsRaw, `"ProdEvent"`) || strings.Contains(eventsRaw, `"LocalEvent"`) {
		t.Fatalf("unexpected remote events output: %s", eventsRaw)
	}

	// 4. Unknown cluster fails closed with ErrUnknownCluster.
	if _, err := tk.Get(ctx, GetArgs{Cluster: "unknown-cluster", Resource: "pods", Namespace: "apps", Name: "x"}); !errors.Is(err, ErrUnknownCluster) {
		t.Fatalf("expected ErrUnknownCluster, got %v", err)
	}
	if _, err := tk.List(ctx, ListArgs{Cluster: "unknown-cluster", Resource: "pods", Namespace: "apps"}); !errors.Is(err, ErrUnknownCluster) {
		t.Fatalf("expected ErrUnknownCluster on list, got %v", err)
	}

	// 5. AllowedNamespaces on remote cluster overrides broader Scope.Namespaces.
	if _, err := tk.Get(ctx, GetArgs{Cluster: "prod-eu", Resource: "pods", Namespace: "kube-system", Name: "sys-pod"}); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("expected ErrScopeDenied for disallowed remote namespace, got %v", err)
	}

	// 6. Scope.Cluster isolation: "staging" client exists, but no Scope authorizes "staging".
	if _, err := tk.Get(ctx, GetArgs{Cluster: "staging", Resource: "pods", Namespace: "apps", Name: "stage-pod"}); !errors.Is(err, ErrScopeDenied) {
		t.Fatalf("expected ErrScopeDenied for cluster without matching scope, got %v", err)
	}

	// 7. Unconditional Secret denial on remote clusters (even with wildcard resource scope and even on unknown clusters).
	if _, err := tk.Get(ctx, GetArgs{Cluster: "prod-eu", Resource: "secrets", Namespace: "apps", Name: "db-creds"}); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("expected ErrSecretAccessDenied on remote get, got %v", err)
	}
	if _, err := tk.List(ctx, ListArgs{Cluster: "prod-eu", Resource: "secrets", Namespace: "apps"}); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("expected ErrSecretAccessDenied on remote list, got %v", err)
	}
	if _, err := tk.Get(ctx, GetArgs{Cluster: "unknown-cluster", Resource: "secret", Namespace: "apps", Name: "db-creds"}); !errors.Is(err, ErrSecretAccessDenied) {
		t.Fatalf("expected ErrSecretAccessDenied even for unknown cluster, got %v", err)
	}

	// 8. Concurrent execution through Bindings is race-free and schemas expose cluster property.
	bindings := tk.Bindings()
	byName := make(map[string]ToolBinding, len(bindings))
	for _, b := range bindings {
		byName[b.Definition.Name] = b
		if !strings.Contains(string(b.Definition.Parameters), `"cluster"`) {
			t.Fatalf("tool %s schema missing cluster property", b.Definition.Name)
		}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			args, err := json.Marshal(GetArgs{Cluster: "prod-eu", Resource: "pods", Namespace: "apps", Name: "prod-pod"})
			if err != nil {
				errCh <- err
				return
			}
			if _, err := byName[ToolNameGet].Execute(ctx, args); err != nil {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			args, err := json.Marshal(ListArgs{Cluster: "local", Resource: "pods", Namespace: "default"})
			if err != nil {
				errCh <- err
				return
			}
			if _, err := byName[ToolNameList].Execute(ctx, args); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent binding call failed: %v", err)
	}
}
