package eval

import (
	"context"
	"math/rand"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// Property test for commits ba39394 and e550ef3: live LLMs routinely query
// unregistered CRDs (for example gateway.envoyproxy.io/v1) and malformed label
// or field selectors. safeDynamicClient must NEVER panic on any arbitrary GVR,
// namespace, or selector string and must return a clean Go error instead.
func TestPropertySafeDynamicClientNeverPanicsOnArbitraryGVRsAndSelectors(t *testing.T) {
	t.Parallel()

	sc := runtime.NewScheme()
	raw := dynamicfake.NewSimpleDynamicClient(sc)
	client := &safeDynamicClient{
		inner: raw,
		knownGVRs: map[schema.GroupVersionResource]string{
			{Group: "", Version: "v1", Resource: "pods"}: "PodList",
		},
	}

	rng := rand.New(rand.NewSource(39394))
	groups := []string{"", "apps", "gateway.envoyproxy.io", "postgresql.cnpg.io", "unknown.example.io", "weird/group"}
	versions := []string{"v1", "v1beta1", "v1alpha1", "v99"}
	resources := []string{"pods", "httproutes", "clusters", "widgets", "", "bad..res"}
	namespaces := []string{"", "default", "media", "kube-system", "nonexistent-ns"}
	selectors := []string{
		"",
		"app=plex",
		"a==b===c",
		"!@#$%^&*()",
		"status.phase=Running",
		"invalid in (unclosed",
		"key!=val,bad key with spaces=1",
	}

	ctx := context.Background()
	for i := 0; i < 200; i++ {
		gvr := schema.GroupVersionResource{
			Group:    groups[rng.Intn(len(groups))],
			Version:  versions[rng.Intn(len(versions))],
			Resource: resources[rng.Intn(len(resources))],
		}
		ns := namespaces[rng.Intn(len(namespaces))]
		opts := metav1.ListOptions{
			LabelSelector: selectors[rng.Intn(len(selectors))],
			FieldSelector: selectors[rng.Intn(len(selectors))],
		}

		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("safeDynamicClient panicked on gvr=%v ns=%q opts=%+v: %v", gvr, ns, opts, r)
				}
			}()
			var (
				list *unstructured.UnstructuredList
				err  error
			)
			if ns == "" {
				list, err = client.Resource(gvr).List(ctx, opts)
			} else {
				list, err = client.Resource(gvr).Namespace(ns).List(ctx, opts)
			}
			if list == nil && err == nil {
				t.Fatalf("expected either list or error for gvr=%v ns=%q", gvr, ns)
			}
		}()
	}
}
