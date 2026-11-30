// Package multicluster manages cached, credential-versioned Kubernetes clients
// for TargetCluster resources.
package multicluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

// ErrSecretNotFound indicates that a credential Secret referenced by a TargetCluster
// does not exist or is missing its expected key.
var ErrSecretNotFound = errors.New("multicluster: credential secret not found")

// Clients bundles the cached Kubernetes clients for a resolved TargetCluster.
type Clients struct {
	RESTConfig *rest.Config
	Dynamic    dynamic.Interface
	Clientset  kubernetes.Interface
}

// ClientFactory constructs dynamic and typed Kubernetes clients from a REST config.
type ClientFactory func(cfg *rest.Config) (dynamic.Interface, kubernetes.Interface, error)

// PoolConfig configures a multi-cluster client Pool.
type PoolConfig struct {
	Reader        client.Reader
	ClientFactory ClientFactory
	Logger        *slog.Logger
}

type cachedEntry struct {
	cacheKey string
	clients  *Clients
}

// Pool caches Kubernetes clients for TargetCluster resources keyed by
// namespace/name, TargetCluster resourceVersion, and referenced Secret resourceVersion(s).
type Pool struct {
	reader  client.Reader
	factory ClientFactory
	logger  *slog.Logger

	mu      sync.RWMutex
	entries map[string]cachedEntry
}

// NewPool creates a new thread-safe multi-cluster client pool.
func NewPool(cfg PoolConfig) (*Pool, error) {
	if cfg.Reader == nil {
		return nil, errors.New("multicluster: kubernetes reader is required")
	}
	factory := cfg.ClientFactory
	if factory == nil {
		factory = defaultClientFactory
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Pool{
		reader:  cfg.Reader,
		factory: factory,
		logger:  logger,
		entries: make(map[string]cachedEntry),
	}, nil
}

func defaultClientFactory(cfg *rest.Config) (dynamic.Interface, kubernetes.Interface, error) {
	dynClient, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("multicluster: build dynamic client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("multicluster: build clientset: %w", err)
	}
	return dynClient, cs, nil
}

// GetClients returns cached Kubernetes clients for tc, automatically rebuilding
// them whenever tc's resourceVersion or any referenced credential Secret's
// resourceVersion changes.
func (p *Pool) GetClients(ctx context.Context, tc *faberv1alpha1.TargetCluster) (*Clients, error) {
	if tc == nil {
		return nil, errors.New("multicluster: target cluster is nil")
	}
	if strings.TrimSpace(tc.Namespace) == "" || strings.TrimSpace(tc.Name) == "" {
		return nil, errors.New("multicluster: target cluster namespace and name are required")
	}

	hasKubeconfig := tc.Spec.KubeconfigSecretRef != nil
	hasEndpoint := tc.Spec.Endpoint != nil
	if hasKubeconfig == hasEndpoint {
		return nil, fmt.Errorf("multicluster: TargetCluster %s/%s must set exactly one of kubeconfigSecretRef or endpoint", tc.Namespace, tc.Name)
	}

	var (
		restCfg  *rest.Config
		cacheKey string
		err      error
	)
	if hasKubeconfig {
		restCfg, cacheKey, err = p.resolveKubeconfig(ctx, tc)
	} else {
		restCfg, cacheKey, err = p.resolveEndpoint(ctx, tc)
	}
	if err != nil {
		return nil, err
	}

	entryKey := tc.Namespace + "/" + tc.Name
	p.mu.RLock()
	if cached, ok := p.entries[entryKey]; ok && cached.cacheKey == cacheKey && cached.clients != nil {
		p.mu.RUnlock()
		return cached.clients, nil
	}
	p.mu.RUnlock()

	dynClient, cs, err := p.factory(restCfg)
	if err != nil {
		return nil, fmt.Errorf("multicluster: create clients for %s/%s: %w", tc.Namespace, tc.Name, err)
	}
	resolved := &Clients{
		RESTConfig: rest.CopyConfig(restCfg),
		Dynamic:    dynClient,
		Clientset:  cs,
	}

	p.mu.Lock()
	// Re-check under write lock in case another goroutine populated the same version.
	if existing, ok := p.entries[entryKey]; ok && existing.cacheKey == cacheKey && existing.clients != nil {
		p.mu.Unlock()
		return existing.clients, nil
	}
	p.entries[entryKey] = cachedEntry{
		cacheKey: cacheKey,
		clients:  resolved,
	}
	p.mu.Unlock()

	p.logger.Debug("cached remote cluster clients",
		slog.String("target_cluster", entryKey),
		slog.String("resource_version", tc.ResourceVersion),
	)
	return resolved, nil
}

// CheckConnectivity probes the remote cluster discovery endpoint and returns
// the reported Kubernetes server version (e.g. "v1.34.12").
func (p *Pool) CheckConnectivity(ctx context.Context, tc *faberv1alpha1.TargetCluster) (string, error) {
	clients, err := p.GetClients(ctx, tc)
	if err != nil {
		return "", err
	}
	if clients.Clientset == nil {
		return "", fmt.Errorf("multicluster: clientset is nil for %s/%s", tc.Namespace, tc.Name)
	}
	ver, err := clients.Clientset.Discovery().ServerVersion()
	if err != nil {
		return "", fmt.Errorf("multicluster: discovery server version for %s/%s: %w", tc.Namespace, tc.Name, err)
	}
	if ver == nil {
		return "", nil
	}
	if v := strings.TrimSpace(ver.GitVersion); v != "" {
		return v, nil
	}
	if ver.Major != "" || ver.Minor != "" {
		return fmt.Sprintf("v%s.%s", ver.Major, ver.Minor), nil
	}
	return "", nil
}

// Evict removes any cached clients for namespace/name.
func (p *Pool) Evict(namespace, name string) {
	key := strings.TrimSpace(namespace) + "/" + strings.TrimSpace(name)
	p.mu.Lock()
	delete(p.entries, key)
	p.mu.Unlock()
}

func (p *Pool) resolveKubeconfig(ctx context.Context, tc *faberv1alpha1.TargetCluster) (*rest.Config, string, error) {
	ref := tc.Spec.KubeconfigSecretRef
	secName := strings.TrimSpace(ref.Name)
	if secName == "" {
		return nil, "", fmt.Errorf("%w: kubeconfigSecretRef.name is empty on %s/%s", ErrSecretNotFound, tc.Namespace, tc.Name)
	}
	key := tc.Spec.EffectiveKubeconfigKey()

	var sec corev1.Secret
	if err := p.reader.Get(ctx, types.NamespacedName{Namespace: tc.Namespace, Name: secName}, &sec); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", fmt.Errorf("%w: secret %s/%s: %w", ErrSecretNotFound, tc.Namespace, secName, err)
		}
		return nil, "", fmt.Errorf("multicluster: read kubeconfig secret %s/%s: %w", tc.Namespace, secName, err)
	}

	raw, ok := sec.Data[key]
	if !ok || len(raw) == 0 {
		return nil, "", fmt.Errorf("%w: secret %s/%s missing key %q", ErrSecretNotFound, tc.Namespace, secName, key)
	}

	cacheKey := fmt.Sprintf("kubeconfig|%s|%s|%s|%s|%s",
		tc.Namespace, tc.Name, tc.ResourceVersion, sec.ResourceVersion, key)

	// Fast path: if cached entry matches, skip re-parsing kubeconfig YAML.
	entryKey := tc.Namespace + "/" + tc.Name
	p.mu.RLock()
	if cached, hit := p.entries[entryKey]; hit && cached.cacheKey == cacheKey && cached.clients != nil {
		cfgCopy := rest.CopyConfig(cached.clients.RESTConfig)
		p.mu.RUnlock()
		return cfgCopy, cacheKey, nil
	}
	p.mu.RUnlock()

	restCfg, err := clientcmd.RESTConfigFromKubeConfig(raw)
	if err != nil {
		return nil, "", fmt.Errorf("multicluster: parse kubeconfig from secret %s/%s key %q failed", tc.Namespace, secName, key)
	}
	return restCfg, cacheKey, nil
}

func (p *Pool) resolveEndpoint(ctx context.Context, tc *faberv1alpha1.TargetCluster) (*rest.Config, string, error) {
	ep := tc.Spec.Endpoint
	serverURL := strings.TrimSpace(ep.Server)
	parsed, err := url.Parse(serverURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return nil, "", fmt.Errorf("multicluster: TargetCluster %s/%s has invalid endpoint server URL", tc.Namespace, tc.Name)
	}
	if ep.BearerTokenSecretRef == nil || strings.TrimSpace(ep.BearerTokenSecretRef.Name) == "" {
		return nil, "", fmt.Errorf("%w: endpoint.bearerTokenSecretRef is required on %s/%s", ErrSecretNotFound, tc.Namespace, tc.Name)
	}

	tokRef := ep.BearerTokenSecretRef
	tokKey := strings.TrimSpace(tokRef.Key)
	if tokKey == "" {
		return nil, "", fmt.Errorf("%w: endpoint.bearerTokenSecretRef.key is empty on %s/%s", ErrSecretNotFound, tc.Namespace, tc.Name)
	}

	var tokSec corev1.Secret
	if err := p.reader.Get(ctx, types.NamespacedName{Namespace: tc.Namespace, Name: tokRef.Name}, &tokSec); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", fmt.Errorf("%w: secret %s/%s: %w", ErrSecretNotFound, tc.Namespace, tokRef.Name, err)
		}
		return nil, "", fmt.Errorf("multicluster: read bearer token secret %s/%s: %w", tc.Namespace, tokRef.Name, err)
	}
	tokenBytes, ok := tokSec.Data[tokKey]
	token := strings.TrimSpace(string(tokenBytes))
	if !ok || token == "" {
		return nil, "", fmt.Errorf("%w: secret %s/%s missing key %q", ErrSecretNotFound, tc.Namespace, tokRef.Name, tokKey)
	}

	var (
		caData []byte
		caRV   string
		caKey  string
	)
	if ep.CASecretRef != nil && strings.TrimSpace(ep.CASecretRef.Name) != "" {
		caKey = strings.TrimSpace(ep.CASecretRef.Key)
		if caKey == "" {
			return nil, "", fmt.Errorf("%w: endpoint.caSecretRef.key is empty on %s/%s", ErrSecretNotFound, tc.Namespace, tc.Name)
		}
		var caSec corev1.Secret
		if err := p.reader.Get(ctx, types.NamespacedName{Namespace: tc.Namespace, Name: ep.CASecretRef.Name}, &caSec); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, "", fmt.Errorf("%w: secret %s/%s: %w", ErrSecretNotFound, tc.Namespace, ep.CASecretRef.Name, err)
			}
			return nil, "", fmt.Errorf("multicluster: read CA secret %s/%s: %w", tc.Namespace, ep.CASecretRef.Name, err)
		}
		rawCA, ok := caSec.Data[caKey]
		if !ok || len(rawCA) == 0 {
			return nil, "", fmt.Errorf("%w: secret %s/%s missing key %q", ErrSecretNotFound, tc.Namespace, ep.CASecretRef.Name, caKey)
		}
		caData = append([]byte(nil), rawCA...)
		caRV = caSec.ResourceVersion
	}

	cacheKey := fmt.Sprintf("endpoint|%s|%s|%s|%s|%s|%s|%s|%t",
		tc.Namespace, tc.Name, tc.ResourceVersion, serverURL, tokSec.ResourceVersion, tokKey, caRV+":"+caKey, ep.InsecureSkipTLSVerify)

	restCfg := &rest.Config{
		Host:        serverURL,
		BearerToken: token,
		TLSClientConfig: rest.TLSClientConfig{
			Insecure: ep.InsecureSkipTLSVerify,
			CAData:   caData,
		},
	}
	return restCfg, cacheKey, nil
}
