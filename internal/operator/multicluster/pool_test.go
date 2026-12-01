package multicluster

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

const testKubeconfigYAML = `apiVersion: v1
kind: Config
clusters:
- name: remote
  cluster:
    server: https://remote-kube.example.internal:6443
    insecure-skip-tls-verify: true
contexts:
- name: remote
  context:
    cluster: remote
    user: faber
current-context: remote
users:
- name: faber
  user:
    token: super-secret-kubeconfig-token
`

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	if err := corev1.AddToScheme(sch); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(sch); err != nil {
		t.Fatalf("add faberv1alpha1: %v", err)
	}
	return sch
}

func TestPoolKubeconfigEndpointRotationAndConnectivity(t *testing.T) {
	sch := newTestScheme(t)
	kubeSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "prod-kubeconfig",
			Namespace:       "faber",
			ResourceVersion: "10",
		},
		Data: map[string][]byte{
			"kubeconfig": []byte(testKubeconfigYAML),
		},
	}
	tokSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "edge-token",
			Namespace:       "faber",
			ResourceVersion: "20",
		},
		Data: map[string][]byte{
			"token": []byte("tok-v1"),
		},
	}
	caSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "edge-ca",
			Namespace:       "faber",
			ResourceVersion: "30",
		},
		Data: map[string][]byte{
			"ca.crt": []byte("-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----\n"),
		},
	}

	k8sClient := ctrlfake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(kubeSec, tokSec, caSec).
		Build()

	var factoryCalls atomic.Int32
	var lastCfgMu sync.Mutex
	var lastCfg *rest.Config

	pool, err := NewPool(PoolConfig{
		Reader: k8sClient,
		ClientFactory: func(cfg *rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
			factoryCalls.Add(1)
			lastCfgMu.Lock()
			lastCfg = rest.CopyConfig(cfg)
			lastCfgMu.Unlock()

			cs := k8sfake.NewClientset()
			if fd, ok := cs.Discovery().(*fakediscovery.FakeDiscovery); ok {
				fd.FakedServerVersion = &version.Info{GitVersion: "v1.34.12"}
			}
			dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			return dyn, cs, nil
		},
	})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}

	ctx := context.Background()

	// 1. Kubeconfig mode + caching.
	tcKube := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "prod-eu",
			Namespace:       "faber",
			ResourceVersion: "1",
		},
		Spec: faberv1alpha1.TargetClusterSpec{
			KubeconfigSecretRef: &faberv1alpha1.SecretKeyRef{Name: "prod-kubeconfig"},
		},
	}

	c1, err := pool.GetClients(ctx, tcKube)
	if err != nil {
		t.Fatalf("GetClients kubeconfig: %v", err)
	}
	if c1.RESTConfig.Host != "https://remote-kube.example.internal:6443" {
		t.Fatalf("unexpected kubeconfig host %q", c1.RESTConfig.Host)
	}
	// Second call hits cache.
	c2, err := pool.GetClients(ctx, tcKube)
	if err != nil {
		t.Fatalf("GetClients kubeconfig cached: %v", err)
	}
	if c1 != c2 || factoryCalls.Load() != 1 {
		t.Fatalf("expected cache hit (calls=%d)", factoryCalls.Load())
	}

	// Connectivity probe returns discovery version.
	ver, err := pool.CheckConnectivity(ctx, tcKube)
	if err != nil {
		t.Fatalf("CheckConnectivity: %v", err)
	}
	if ver != "v1.34.12" {
		t.Fatalf("got version %q, want v1.34.12", ver)
	}

	// 2. Endpoint + bearer token + CA mode.
	tcEndpoint := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "edge-us",
			Namespace:       "faber",
			ResourceVersion: "2",
		},
		Spec: faberv1alpha1.TargetClusterSpec{
			Endpoint: &faberv1alpha1.TargetClusterEndpoint{
				Server:               "https://edge.example.internal:6443",
				BearerTokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "edge-token", Key: "token"},
				CASecretRef:          &faberv1alpha1.SecretKeyRef{Name: "edge-ca", Key: "ca.crt"},
			},
		},
	}

	ep1, err := pool.GetClients(ctx, tcEndpoint)
	if err != nil {
		t.Fatalf("GetClients endpoint: %v", err)
	}
	if ep1.RESTConfig.BearerToken != "tok-v1" {
		t.Fatalf("got token %q, want tok-v1", ep1.RESTConfig.BearerToken)
	}
	if len(ep1.RESTConfig.CAData) == 0 {
		t.Fatal("expected CAData to be populated")
	}
	if factoryCalls.Load() != 2 {
		t.Fatalf("expected 2 factory calls, got %d", factoryCalls.Load())
	}

	// 3. Rotating the bearer token Secret invalidates cache automatically.
	var updatedSec corev1.Secret
	if err := k8sClient.Get(ctx, ctrlfakeKey("faber", "edge-token"), &updatedSec); err != nil {
		t.Fatalf("get edge-token: %v", err)
	}
	updatedSec.Data["token"] = []byte("tok-v2")
	if err := k8sClient.Update(ctx, &updatedSec); err != nil {
		t.Fatalf("update edge-token: %v", err)
	}

	ep2, err := pool.GetClients(ctx, tcEndpoint)
	if err != nil {
		t.Fatalf("GetClients after token rotation: %v", err)
	}
	if ep2 == ep1 {
		t.Fatal("expected new Clients pointer after Secret rotation")
	}
	if ep2.RESTConfig.BearerToken != "tok-v2" {
		t.Fatalf("got rotated token %q, want tok-v2", ep2.RESTConfig.BearerToken)
	}
	if factoryCalls.Load() != 3 {
		t.Fatalf("expected 3 factory calls after rotation, got %d", factoryCalls.Load())
	}

	// 4. Missing Secret fails with ErrSecretNotFound.
	tcMissing := &faberv1alpha1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "missing", Namespace: "faber", ResourceVersion: "1"},
		Spec: faberv1alpha1.TargetClusterSpec{
			KubeconfigSecretRef: &faberv1alpha1.SecretKeyRef{Name: "does-not-exist"},
		},
	}
	if _, err := pool.GetClients(ctx, tcMissing); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound, got %v", err)
	}

	// 5. Concurrent access + Evict under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%3 == 0 {
				pool.Evict("faber", "prod-eu")
			}
			if _, err := pool.GetClients(ctx, tcKube); err != nil {
				t.Errorf("concurrent GetClients: %v", err)
			}
		}(i)
	}
	wg.Wait()

	lastCfgMu.Lock()
	if lastCfg == nil {
		t.Fatal("expected lastCfg to be captured")
	}
	lastCfgMu.Unlock()
}

func ctrlfakeKey(ns, name string) (key struct{ Namespace, Name string }) {
	return struct{ Namespace, Name string }{Namespace: ns, Name: name}
}
