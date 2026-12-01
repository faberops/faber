package ownership

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

type stubImageResolver struct {
	byImage map[string]ImageMetadata
}

func (s stubImageResolver) ResolveImage(_ context.Context, imageRef string) (ImageMetadata, error) {
	return s.byImage[imageRef], nil
}

func TestOwnershipResolverTableDriven(t *testing.T) {
	sc := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add v1beta1: %v", err)
	}

	gitopsRepo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "home-ops"},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			URL:  "https://github.com/acme/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider: faberv1beta1.ForgeProviderGitHub,
				Owner:    "acme",
				Repo:     "home-ops",
			},
			OwnershipOverrides: []faberv1beta1.OwnershipOverride{
				{
					WorkloadKind: "DaemonSet",
					WorkloadName: "node-agent",
					Namespace:    "kube-system",
					DeployPath:   "clusters/prod/node-agent",
					SourcePath:   "cmd/node-agent",
				},
			},
		},
		Status: faberv1beta1.RepositoryStatus{
			DefaultBranchSHA: "1111111abcdef",
		},
	}
	appRepo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "checkout-svc"},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindApp,
			URL:  "https://github.com/acme/checkout-svc",
			Forge: faberv1beta1.ForgeConfig{
				Provider: faberv1beta1.ForgeProviderGitHub,
				Owner:    "acme",
				Repo:     "checkout-svc",
			},
		},
	}

	// Dynamic objects for Argo CD Application, Flux Kustomization, GitRepository, and HelmRelease.
	argoApp := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":      "payments-argo",
				"namespace": "argocd",
			},
			"spec": map[string]any{
				"source": map[string]any{
					"repoURL":        "git@github.com:acme/home-ops.git",
					"path":           "apps/payments",
					"targetRevision": "main",
				},
			},
			"status": map[string]any{
				"sync": map[string]any{
					"revision": "argo9999abcdef",
				},
			},
		},
	}
	fluxGitRepo := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "source.toolkit.fluxcd.io/v1",
			"kind":       "GitRepository",
			"metadata": map[string]any{
				"name":      "flux-system",
				"namespace": "flux-system",
			},
			"spec": map[string]any{
				"url": "https://github.com/acme/home-ops.git",
			},
			"status": map[string]any{
				"artifact": map[string]any{
					"revision": "main@sha1:flux1234567890",
				},
			},
		},
	}
	fluxKS := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"name":      "payments-ks",
				"namespace": "flux-system",
			},
			"spec": map[string]any{
				"path": "./kubernetes/apps/payments",
				"sourceRef": map[string]any{
					"kind":      "GitRepository",
					"name":      "flux-system",
					"namespace": "flux-system",
				},
			},
			"status": map[string]any{
				"lastAppliedRevision": "main@sha1:fluxabcdef1234",
			},
		},
	}
	fluxHR := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      "redis-cache",
				"namespace": "cache",
				"labels": map[string]any{
					LabelFluxKustomizeName:      "payments-ks",
					LabelFluxKustomizeNamespace: "flux-system",
				},
			},
			"spec": map[string]any{
				"chart": map[string]any{
					"spec": map[string]any{
						"chart": "redis",
					},
				},
			},
		},
	}

	// Standard Kubernetes workloads via typed fake clientset.
	argoDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "payments",
			Name:      "checkout-api",
			Labels: map[string]string{
				LabelArgoCDInstance: "payments-argo",
			},
		},
	}
	fluxSts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "payments",
			Name:      "ledger-db",
			Labels: map[string]string{
				LabelFluxKustomizeName:      "payments-ks",
				LabelFluxKustomizeNamespace: "flux-system",
			},
		},
	}
	helmOwnedDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "cache",
			Name:      "redis-master",
			Labels: map[string]string{
				LabelFluxHelmName:      "redis-cache",
				LabelFluxHelmNamespace: "cache",
			},
		},
	}
	annotatedDeploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "payments",
			Name:      "checkout-worker",
			Annotations: map[string]string{
				AnnotationSourceRepo: "https://github.com/acme/checkout-svc.git",
				AnnotationSourcePath: "services/worker",
				AnnotationCommitSHA:  "ann7777deadbeef",
			},
		},
	}
	podOwnerRS := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "payments",
			Name:      "checkout-api-6df8c7b9d",
			OwnerReferences: []metav1.OwnerReference{
				{Kind: "Deployment", Name: "checkout-api"},
			},
		},
	}
	podWithOCI := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "payments",
			Name:      "checkout-api-6df8c7b9d-xk21z",
			OwnerReferences: []metav1.OwnerReference{
				{Kind: "ReplicaSet", Name: "checkout-api-6df8c7b9d"},
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "app", Image: "ghcr.io/acme/checkout-svc:v1.2.3"},
			},
		},
	}

	dynScheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		dynScheme,
		map[schema.GroupVersionResource]string{
			gvrArgoApplication:         "ApplicationList",
			gvrFluxKustomizations[0]:   "KustomizationList",
			gvrFluxGitRepositories[0]:  "GitRepositoryList",
			gvrFluxHelmReleases[0]:     "HelmReleaseList",
			gvrFluxHelmRepositories[0]: "HelmRepositoryList",
		},
		argoApp, fluxGitRepo, fluxKS, fluxHR,
	)

	cs := fake.NewSimpleClientset(argoDeploy, fluxSts, helmOwnedDeploy, annotatedDeploy, podOwnerRS, podWithOCI)
	k8sReader := ctrlfake.NewClientBuilder().WithScheme(sc).WithObjects(gitopsRepo, appRepo).Build()

	resolver := NewResolver(ResolverConfig{
		K8sReader:     k8sReader,
		DynamicClient: dynClient,
		Clientset:     cs,
		ImageResolver: stubImageResolver{
			byImage: map[string]ImageMetadata{
				"ghcr.io/acme/checkout-svc:v1.2.3": {
					SourceURL: "https://github.com/acme/checkout-svc",
					Revision:  "img5555cafe",
				},
			},
		},
	})

	tests := []struct {
		name           string
		workload       WorkloadRef
		wantRepo       string
		wantDeployPath string
		wantSourcePath string
		wantCommitSHA  string
		wantSource     string
	}{
		{
			name:           "Repository ownershipOverrides matches DaemonSet",
			workload:       WorkloadRef{Kind: "DaemonSet", Namespace: "kube-system", Name: "node-agent"},
			wantRepo:       "home-ops",
			wantDeployPath: "clusters/prod/node-agent",
			wantSourcePath: "cmd/node-agent",
			wantCommitSHA:  "1111111abcdef",
			wantSource:     SourceOverride,
		},
		{
			name:           "faberops.dev/source-repo annotation matches app Repository",
			workload:       WorkloadRef{Kind: "Deployment", Namespace: "payments", Name: "checkout-worker"},
			wantRepo:       "checkout-svc",
			wantSourcePath: "services/worker",
			wantCommitSHA:  "ann7777deadbeef",
			wantSource:     SourceAnnotation,
		},
		{
			name:           "Argo CD label on Deployment resolves Application and Repository",
			workload:       WorkloadRef{Kind: "Deployment", Namespace: "payments", Name: "checkout-api"},
			wantRepo:       "home-ops",
			wantDeployPath: "apps/payments",
			wantCommitSHA:  "argo9999abcdef",
			wantSource:     SourceArgoCD,
		},
		{
			name:           "Direct Argo CD Application workload resolves directly",
			workload:       WorkloadRef{Kind: "Application", Namespace: "argocd", Name: "payments-argo"},
			wantRepo:       "home-ops",
			wantDeployPath: "apps/payments",
			wantCommitSHA:  "argo9999abcdef",
			wantSource:     SourceArgoCD,
		},
		{
			name:           "Flux Kustomization labels on StatefulSet resolve Kustomization and GitRepository",
			workload:       WorkloadRef{Kind: "StatefulSet", Namespace: "payments", Name: "ledger-db"},
			wantRepo:       "home-ops",
			wantDeployPath: "kubernetes/apps/payments",
			wantCommitSHA:  "fluxabcdef1234",
			wantSource:     SourceFluxKustomization,
		},
		{
			name:           "Flux HelmRelease labels trace through HelmRelease to Kustomization",
			workload:       WorkloadRef{Kind: "Deployment", Namespace: "cache", Name: "redis-master"},
			wantRepo:       "home-ops",
			wantDeployPath: "kubernetes/apps/payments",
			wantCommitSHA:  "fluxabcdef1234",
			wantSource:     SourceFluxHelmRelease,
		},
		{
			name:           "Direct Flux HelmRelease workload resolves through owning Kustomization",
			workload:       WorkloadRef{Kind: "HelmRelease", Namespace: "cache", Name: "redis-cache"},
			wantRepo:       "home-ops",
			wantDeployPath: "kubernetes/apps/payments",
			wantCommitSHA:  "fluxabcdef1234",
			wantSource:     SourceFluxHelmRelease,
		},
		{
			name:           "Pod traces ownerReference to Deployment and enriches OCI source repo",
			workload:       WorkloadRef{Kind: "Pod", Namespace: "payments", Name: "checkout-api-6df8c7b9d-xk21z"},
			wantRepo:       "home-ops",
			wantDeployPath: "apps/payments",
			wantCommitSHA:  "argo9999abcdef",
			wantSource:     SourceArgoCD,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolver.Resolve(context.Background(), "ops", tc.workload, nil)
			if err != nil {
				t.Fatalf("Resolve(%+v): %v", tc.workload, err)
			}
			if !got.Resolved {
				t.Fatalf("expected Resolved=true for %+v", tc.workload)
			}
			if got.RepositoryName != tc.wantRepo {
				t.Fatalf("RepositoryName = %q, want %q", got.RepositoryName, tc.wantRepo)
			}
			if tc.wantDeployPath != "" && got.DeployPath != tc.wantDeployPath {
				t.Fatalf("DeployPath = %q, want %q", got.DeployPath, tc.wantDeployPath)
			}
			if tc.wantSourcePath != "" && got.SourcePath != tc.wantSourcePath {
				t.Fatalf("SourcePath = %q, want %q", got.SourcePath, tc.wantSourcePath)
			}
			if tc.wantCommitSHA != "" && got.CommitSHA != tc.wantCommitSHA {
				t.Fatalf("CommitSHA = %q, want %q", got.CommitSHA, tc.wantCommitSHA)
			}
			if got.ResolutionSource != tc.wantSource {
				t.Fatalf("ResolutionSource = %q, want %q", got.ResolutionSource, tc.wantSource)
			}
		})
	}
}
