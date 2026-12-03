package standalone

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
)

// ExternalK8sClients holds optional Kubernetes API clients built from an
// external kubeconfig file when kubernetes.kubeconfig is configured.
// All fields are nil in pure standalone mode (zero cluster dependency).
type ExternalK8sClients struct {
	RESTConfig    *rest.Config
	Clientset     kubernetes.Interface
	DynamicClient dynamic.Interface
	RESTMapper    meta.RESTMapper
}

// buildExternalK8sClients constructs optional external Kubernetes clients when
// kubeconfigPath is non-empty. When kubeconfigPath is empty, it returns a zero
// ExternalK8sClients with nil error so Faber runs without any Kubernetes cluster.
func buildExternalK8sClients(kubeconfigPath string) (*ExternalK8sClients, error) {
	kcPath := strings.TrimSpace(kubeconfigPath)
	if kcPath == "" {
		return &ExternalK8sClients{}, nil
	}

	restCfg, err := clientcmd.BuildConfigFromFlags("", kcPath)
	if err != nil {
		return nil, fmt.Errorf("standalone: load external kubeconfig %q: %w", kcPath, err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("standalone: create external kubernetes clientset: %w", err)
	}
	dynClient, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("standalone: create external dynamic client: %w", err)
	}
	discClient, err := discovery.NewDiscoveryClientForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("standalone: create external discovery client: %w", err)
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(discClient))

	return &ExternalK8sClients{
		RESTConfig:    restCfg,
		Clientset:     clientset,
		DynamicClient: dynClient,
		RESTMapper:    mapper,
	}, nil
}
