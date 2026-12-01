package ownership

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// Well-known labels and annotations inspected by the deterministic Ownership resolver.
const (
	AnnotationSourceRepo       = "faberops.dev/source-repo"
	AnnotationSourcePath       = "faberops.dev/source-path"
	AnnotationDeployPath       = "faberops.dev/deploy-path"
	AnnotationCommitSHA        = "faberops.dev/commit-sha"
	AnnotationOCIImageSource   = "org.opencontainers.image.source"
	AnnotationOCIImageRevision = "org.opencontainers.image.revision"

	LabelArgoCDInstance        = "argocd.argoproj.io/instance"
	AnnotationArgoCDTrackingID = "argocd.argoproj.io/tracking-id"

	LabelFluxKustomizeName      = "kustomize.toolkit.fluxcd.io/name"
	LabelFluxKustomizeNamespace = "kustomize.toolkit.fluxcd.io/namespace"
	LabelFluxHelmName           = "helm.toolkit.fluxcd.io/name"
	LabelFluxHelmNamespace      = "helm.toolkit.fluxcd.io/namespace"
)

// Resolution source identifiers recorded in Resolution.ResolutionSource.
const (
	SourceOverride          = "override"
	SourceAnnotation        = "annotation"
	SourceArgoCD            = "argocd"
	SourceFluxKustomization = "flux_kustomization"
	SourceFluxHelmRelease   = "flux_helmrelease"
	SourceOCIImage          = "oci_image"
)

var (
	gvrDeployment  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	gvrStatefulSet = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	gvrDaemonSet   = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}
	gvrReplicaSet  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	gvrPod         = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

	gvrArgoApplication = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

	gvrFluxKustomizations = []schema.GroupVersionResource{
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"},
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1beta2", Resource: "kustomizations"},
	}
	gvrFluxGitRepositories = []schema.GroupVersionResource{
		{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"},
		{Group: "source.toolkit.fluxcd.io", Version: "v1beta2", Resource: "gitrepositories"},
	}
	gvrFluxHelmReleases = []schema.GroupVersionResource{
		{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"},
		{Group: "helm.toolkit.fluxcd.io", Version: "v2beta2", Resource: "helmreleases"},
		{Group: "helm.toolkit.fluxcd.io", Version: "v2beta1", Resource: "helmreleases"},
	}
	gvrFluxHelmRepositories = []schema.GroupVersionResource{
		{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmrepositories"},
		{Group: "source.toolkit.fluxcd.io", Version: "v1beta2", Resource: "helmrepositories"},
	}
)

// WorkloadRef identifies a target Kubernetes workload whose owning repository
// should be resolved deterministically.
type WorkloadRef struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// Resolution captures the deterministic workload-to-repository ownership mapping.
type Resolution struct {
	Workload         WorkloadRef              `json:"workload"`
	RepositoryName   string                   `json:"repositoryName,omitempty"`
	Repository       *faberv1beta1.Repository `json:"-"`
	DeployRepoURL    string                   `json:"deployRepoUrl,omitempty"`
	DeployPath       string                   `json:"deployPath,omitempty"`
	SourceRepoURL    string                   `json:"sourceRepoUrl,omitempty"`
	SourcePath       string                   `json:"sourcePath,omitempty"`
	CommitSHA        string                   `json:"commitSha,omitempty"`
	ResolutionSource string                   `json:"resolutionSource,omitempty"`
	GitOpsTool       string                   `json:"gitopsTool,omitempty"`
	GitOpsResource   string                   `json:"gitopsResource,omitempty"`
	Resolved         bool                     `json:"resolved"`
}

// ImageMetadata holds OCI image config labels discovered for a container image.
type ImageMetadata struct {
	SourceURL string
	Revision  string
}

// ImageConfigResolver optionally inspects container image OCI config labels
// (org.opencontainers.image.source and org.opencontainers.image.revision) at zero LLM cost.
type ImageConfigResolver interface {
	ResolveImage(ctx context.Context, imageRef string) (ImageMetadata, error)
}

// ResolverConfig configures the deterministic Ownership Resolver.
type ResolverConfig struct {
	K8sReader        client.Reader
	DynamicClient    dynamic.Interface
	Clientset        kubernetes.Interface
	ImageResolver    ImageConfigResolver
	ArgoCDNamespaces []string
	Logger           *slog.Logger
}

// Resolver deterministically maps a Kubernetes workload to its owning Repository,
// repo path, and commit SHA before any LLM invocation.
type Resolver struct {
	k8sReader        client.Reader
	dynamicClient    dynamic.Interface
	clientset        kubernetes.Interface
	imageResolver    ImageConfigResolver
	argoCDNamespaces []string
	logger           *slog.Logger
}

// NewResolver constructs a deterministic Ownership Resolver.
func NewResolver(cfg ResolverConfig) *Resolver {
	argoNS := append([]string(nil), cfg.ArgoCDNamespaces...)
	if len(argoNS) == 0 {
		argoNS = []string{"argocd"}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Resolver{
		k8sReader:        cfg.K8sReader,
		dynamicClient:    cfg.DynamicClient,
		clientset:        cfg.Clientset,
		imageResolver:    cfg.ImageResolver,
		argoCDNamespaces: argoNS,
		logger:           logger,
	}
}

// Resolve maps workload in ownerNamespace to its owning Repository, deploy/source
// path, and commit SHA using deterministic precedence:
//  1. Repository.spec.ownershipOverrides
//  2. faberops.dev/source-repo workload annotation
//  3. Argo CD Application or argocd.argoproj.io/instance / tracking-id
//  4. Flux Kustomization or HelmRelease labels (or direct HelmRelease)
//  5. OCI image annotations / optional ImageConfigResolver
func (r *Resolver) Resolve(
	ctx context.Context,
	ownerNamespace string,
	workload WorkloadRef,
	candidateRepos []faberv1beta1.Repository,
) (Resolution, error) {
	wl := normalizeWorkloadRef(workload, ownerNamespace)
	if wl.Name == "" {
		return Resolution{}, errors.New("ownership: workload name is required")
	}

	res := Resolution{Workload: wl}

	repos, err := r.loadCandidateRepositories(ctx, ownerNamespace, candidateRepos)
	if err != nil {
		return res, err
	}

	// Fetch the live Kubernetes workload object (best-effort so overrides still work
	// even if the workload was already deleted or the caller is offline).
	obj, fetchErr := r.fetchWorkloadObject(ctx, wl)
	if fetchErr != nil {
		r.logger.Debug("ownership workload fetch skipped",
			slog.String("kind", wl.Kind),
			slog.String("namespace", wl.Namespace),
			slog.String("name", wl.Name),
			slog.Any("error", fetchErr),
		)
	}

	// If the workload is a Pod owned by a ReplicaSet/Deployment/StatefulSet/DaemonSet,
	// inspect its owning controller as well so GitOps labels placed on the controller work.
	var parentObj *unstructured.Unstructured
	if obj != nil && strings.EqualFold(wl.Kind, "Pod") {
		parentObj = r.resolvePodOwnerObject(ctx, obj)
	}

	// 1. Repository.spec.ownershipOverrides (highest explicit precedence).
	if repo, ov, ok := matchOwnershipOverride(repos, wl); ok {
		res.Repository = repo
		res.RepositoryName = repo.Name
		res.DeployPath = strings.TrimSpace(ov.DeployPath)
		res.SourcePath = strings.TrimSpace(ov.SourcePath)
		repoURL := repositoryCanonicalURL(repo)
		if repo.Spec.Kind == faberv1beta1.RepositoryKindApp {
			res.SourceRepoURL = repoURL
		} else {
			res.DeployRepoURL = repoURL
		}
		res.CommitSHA = strings.TrimSpace(repo.Status.DefaultBranchSHA)
		res.ResolutionSource = SourceOverride
		res.Resolved = true
	}

	// Inspect annotations/labels from workload (and owning controller for Pods).
	labels, annotations := mergeObjectMetadata(parentObj, obj)

	// 2. Explicit faberops.dev/source-repo annotation on workload.
	if !res.Resolved {
		if annRepo := strings.TrimSpace(annotations[AnnotationSourceRepo]); annRepo != "" {
			res.SourceRepoURL = annRepo
			if dp := strings.TrimSpace(annotations[AnnotationDeployPath]); dp != "" {
				res.DeployPath = dp
			}
			if sp := strings.TrimSpace(annotations[AnnotationSourcePath]); sp != "" {
				res.SourcePath = sp
			}
			if sha := strings.TrimSpace(annotations[AnnotationCommitSHA]); sha != "" {
				res.CommitSHA = sha
			}
			res.ResolutionSource = SourceAnnotation
			res.Resolved = true
			if matched := matchRepositoryByRefOrURL(repos, annRepo); matched != nil {
				res.Repository = matched
				res.RepositoryName = matched.Name
				if res.CommitSHA == "" {
					res.CommitSHA = strings.TrimSpace(matched.Status.DefaultBranchSHA)
				}
			}
		}
	} else {
		// Enrich override with explicit commit/path annotations if present.
		if res.CommitSHA == "" {
			res.CommitSHA = strings.TrimSpace(annotations[AnnotationCommitSHA])
		}
		if res.DeployPath == "" {
			res.DeployPath = strings.TrimSpace(annotations[AnnotationDeployPath])
		}
		if res.SourcePath == "" {
			res.SourcePath = strings.TrimSpace(annotations[AnnotationSourcePath])
		}
	}

	// 3. Direct Argo CD Application or Argo CD labels/annotations.
	if !res.Resolved || res.CommitSHA == "" || res.DeployRepoURL == "" {
		if argoRes, ok := r.resolveViaArgoCD(ctx, ownerNamespace, wl, obj, labels, annotations); ok {
			mergeGitOpsResolution(&res, argoRes)
		}
	}

	// 4. Direct Flux HelmRelease or Flux Kustomization / HelmRelease labels.
	if !res.Resolved || res.CommitSHA == "" || res.DeployRepoURL == "" {
		if fluxRes, ok := r.resolveViaFlux(ctx, wl, obj, labels); ok {
			mergeGitOpsResolution(&res, fluxRes)
		}
	}

	// 5. OCI image annotations / optional ImageConfigResolver for source repo & commit SHA.
	if srcURL := strings.TrimSpace(annotations[AnnotationOCIImageSource]); srcURL != "" && res.SourceRepoURL == "" {
		res.SourceRepoURL = srcURL
		if res.ResolutionSource == "" {
			res.ResolutionSource = SourceOCIImage
		}
		res.Resolved = true
	}
	if rev := strings.TrimSpace(annotations[AnnotationOCIImageRevision]); rev != "" && res.CommitSHA == "" {
		res.CommitSHA = rev
	}
	if r.imageResolver != nil && (res.SourceRepoURL == "" || res.CommitSHA == "") {
		if img := firstContainerImage(obj); img != "" {
			if metaInfo, imgErr := r.imageResolver.ResolveImage(ctx, img); imgErr == nil {
				if res.SourceRepoURL == "" && strings.TrimSpace(metaInfo.SourceURL) != "" {
					res.SourceRepoURL = strings.TrimSpace(metaInfo.SourceURL)
					if res.ResolutionSource == "" {
						res.ResolutionSource = SourceOCIImage
					}
					res.Resolved = true
				}
				if res.CommitSHA == "" && strings.TrimSpace(metaInfo.Revision) != "" {
					res.CommitSHA = strings.TrimSpace(metaInfo.Revision)
				}
			}
		}
	}

	// Match discovered DeployRepoURL or SourceRepoURL against bound Repositories.
	if res.Repository == nil {
		for _, candidateURL := range []string{res.DeployRepoURL, res.SourceRepoURL} {
			if matched := matchRepositoryByRefOrURL(repos, candidateURL); matched != nil {
				res.Repository = matched
				res.RepositoryName = matched.Name
				if res.CommitSHA == "" {
					res.CommitSHA = strings.TrimSpace(matched.Status.DefaultBranchSHA)
				}
				break
			}
		}
	}

	return res, nil
}

// ExtractWorkloadFromRun deterministically extracts the target Kubernetes workload
// from AutomationRun annotations or structured spec.input JSON before any LLM call.
func ExtractWorkloadFromRun(run *faberv1beta1.AutomationRun) (WorkloadRef, bool) {
	if run == nil {
		return WorkloadRef{}, false
	}

	// 1. Watch trigger annotations set directly on the AutomationRun.
	if name := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceName]); name != "" {
		kind := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceKind])
		if kind == "" {
			kind = "Deployment"
		}
		ns := strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceNamespace])
		if ns == "" {
			ns = run.Namespace
		}
		return WorkloadRef{
			APIVersion: strings.TrimSpace(run.Annotations[faberv1beta1.AnnotationSourceAPIVersion]),
			Kind:       canonicalWorkloadKind(kind),
			Namespace:  ns,
			Name:       name,
		}, true
	}

	if run.Spec.Input == nil || len(run.Spec.Input.Raw) == 0 {
		return WorkloadRef{}, false
	}
	var inputMap map[string]any
	if err := json.Unmarshal(run.Spec.Input.Raw, &inputMap); err != nil || len(inputMap) == 0 {
		return WorkloadRef{}, false
	}

	// Check nested normalized "alert" or "target" objects as well as top-level keys.
	mapsToInspect := []map[string]any{inputMap}
	if alertMap, ok := inputMap["alert"].(map[string]any); ok {
		mapsToInspect = append([]map[string]any{alertMap}, mapsToInspect...)
	}
	if targetMap, ok := inputMap["target"].(map[string]any); ok {
		mapsToInspect = append([]map[string]any{targetMap}, mapsToInspect...)
	}

	for _, m := range mapsToInspect {
		ns := firstMapString(m, "namespace", "workloadNamespace")
		if lbls, ok := m["labels"].(map[string]any); ok && ns == "" {
			ns = firstMapString(lbls, "namespace", "exported_namespace", "kubernetes_namespace")
		}
		if ns == "" {
			ns = run.Namespace
		}

		// Explicit kind + name pair.
		if kind := firstMapString(m, "kind", "workloadKind"); kind != "" {
			if name := firstMapString(m, "name", "workload", "workloadName"); name != "" {
				return WorkloadRef{
					Kind:      canonicalWorkloadKind(kind),
					Namespace: ns,
					Name:      name,
				}, true
			}
		}

		// Well-known kind-specific keys.
		kindKeys := []struct {
			key  string
			kind string
		}{
			{"deployment", "Deployment"},
			{"statefulset", "StatefulSet"},
			{"daemonset", "DaemonSet"},
			{"helmrelease", "HelmRelease"},
			{"helmRelease", "HelmRelease"},
			{"application", "Application"},
			{"pod", "Pod"},
		}
		for _, kk := range kindKeys {
			if name := firstMapString(m, kk.key); name != "" {
				return WorkloadRef{Kind: kk.kind, Namespace: ns, Name: name}, true
			}
			if lbls, ok := m["labels"].(map[string]any); ok {
				if name := firstMapString(lbls, kk.key); name != "" {
					return WorkloadRef{Kind: kk.kind, Namespace: ns, Name: name}, true
				}
			}
		}

		if name := firstMapString(m, "workload", "workloadName"); name != "" {
			return WorkloadRef{Kind: "Deployment", Namespace: ns, Name: name}, true
		}
	}

	return WorkloadRef{}, false
}

// FormatPromptContext formats a resolved Ownership mapping for injection into
// the dynamic user turn so the LLM knows the exact Repository, path, and commit
// SHA without spending turns hunting for ownership.
func FormatPromptContext(res Resolution) string {
	if !res.Resolved {
		return ""
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return ""
	}
	return "\n\nDeterministic workload ownership resolution (cost $0.00):\n```json\n" + string(raw) + "\n```"
}

func (r *Resolver) loadCandidateRepositories(
	ctx context.Context,
	ownerNamespace string,
	explicit []faberv1beta1.Repository,
) ([]faberv1beta1.Repository, error) {
	if len(explicit) > 0 {
		out := make([]faberv1beta1.Repository, len(explicit))
		copy(out, explicit)
		return out, nil
	}
	if r.k8sReader == nil || strings.TrimSpace(ownerNamespace) == "" {
		return nil, nil
	}
	var list faberv1beta1.RepositoryList
	if err := r.k8sReader.List(ctx, &list, client.InNamespace(ownerNamespace)); err != nil {
		return nil, fmt.Errorf("ownership: list Repositories in %s: %w", ownerNamespace, err)
	}
	slices.SortFunc(list.Items, func(a, b faberv1beta1.Repository) int {
		return strings.Compare(a.Name, b.Name)
	})
	return list.Items, nil
}

func (r *Resolver) fetchWorkloadObject(ctx context.Context, wl WorkloadRef) (*unstructured.Unstructured, error) {
	switch canonicalWorkloadKind(wl.Kind) {
	case "Deployment":
		return r.getDynamicOrTyped(ctx, gvrDeployment, wl.Namespace, wl.Name)
	case "StatefulSet":
		return r.getDynamicOrTyped(ctx, gvrStatefulSet, wl.Namespace, wl.Name)
	case "DaemonSet":
		return r.getDynamicOrTyped(ctx, gvrDaemonSet, wl.Namespace, wl.Name)
	case "Pod":
		return r.getDynamicOrTyped(ctx, gvrPod, wl.Namespace, wl.Name)
	case "HelmRelease":
		return r.getFirstDynamic(ctx, gvrFluxHelmReleases, wl.Namespace, wl.Name)
	case "Application":
		return r.getFirstDynamic(ctx, []schema.GroupVersionResource{gvrArgoApplication}, wl.Namespace, wl.Name)
	default:
		return nil, fmt.Errorf("unsupported workload kind %q", wl.Kind)
	}
}

func (r *Resolver) getDynamicOrTyped(
	ctx context.Context,
	gvr schema.GroupVersionResource,
	namespace, name string,
) (*unstructured.Unstructured, error) {
	if r.dynamicClient != nil {
		obj, err := r.dynamicClient.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			return obj, nil
		}
		if r.clientset == nil {
			return nil, err
		}
	}
	if r.clientset == nil {
		return nil, errors.New("no dynamic client or clientset configured")
	}

	var typed any
	var err error
	switch gvr {
	case gvrDeployment:
		typed, err = r.clientset.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	case gvrStatefulSet:
		typed, err = r.clientset.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	case gvrDaemonSet:
		typed, err = r.clientset.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
	case gvrReplicaSet:
		typed, err = r.clientset.AppsV1().ReplicaSets(namespace).Get(ctx, name, metav1.GetOptions{})
	case gvrPod:
		typed, err = r.clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	default:
		return nil, fmt.Errorf("unsupported typed fallback for %s", gvr.Resource)
	}
	if err != nil {
		return nil, err
	}
	m, convErr := runtime.DefaultUnstructuredConverter.ToUnstructured(typed)
	if convErr != nil {
		return nil, convErr
	}
	return &unstructured.Unstructured{Object: m}, nil
}

func (r *Resolver) getFirstDynamic(
	ctx context.Context,
	gvrs []schema.GroupVersionResource,
	namespace, name string,
) (*unstructured.Unstructured, error) {
	if r.dynamicClient == nil {
		return nil, errors.New("dynamic client not configured")
	}
	var lastErr error
	for _, gvr := range gvrs {
		obj, err := r.dynamicClient.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			return obj, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (r *Resolver) resolvePodOwnerObject(ctx context.Context, pod *unstructured.Unstructured) *unstructured.Unstructured {
	if pod == nil {
		return nil
	}
	ns := pod.GetNamespace()
	for _, ref := range pod.GetOwnerReferences() {
		switch ref.Kind {
		case "ReplicaSet":
			rs, err := r.getDynamicOrTyped(ctx, gvrReplicaSet, ns, ref.Name)
			if err != nil || rs == nil {
				continue
			}
			for _, rsOwner := range rs.GetOwnerReferences() {
				if rsOwner.Kind == "Deployment" {
					if dep, depErr := r.getDynamicOrTyped(ctx, gvrDeployment, ns, rsOwner.Name); depErr == nil && dep != nil {
						return dep
					}
				}
			}
			return rs
		case "StatefulSet":
			if sts, err := r.getDynamicOrTyped(ctx, gvrStatefulSet, ns, ref.Name); err == nil && sts != nil {
				return sts
			}
		case "DaemonSet":
			if ds, err := r.getDynamicOrTyped(ctx, gvrDaemonSet, ns, ref.Name); err == nil && ds != nil {
				return ds
			}
		}
	}
	return nil
}

func (r *Resolver) resolveViaArgoCD(
	ctx context.Context,
	ownerNamespace string,
	wl WorkloadRef,
	obj *unstructured.Unstructured,
	labels, annotations map[string]string,
) (Resolution, bool) {
	var appObj *unstructured.Unstructured
	if strings.EqualFold(wl.Kind, "Application") && obj != nil {
		appObj = obj
	} else {
		appName := strings.TrimSpace(labels[LabelArgoCDInstance])
		if appName == "" {
			appName = parseArgoTrackingAppName(annotations[AnnotationArgoCDTrackingID])
		}
		if appName == "" {
			return Resolution{}, false
		}

		namespaces := append([]string(nil), r.argoCDNamespaces...)
		for _, candidateNS := range []string{wl.Namespace, ownerNamespace} {
			if candidateNS != "" && !slices.Contains(namespaces, candidateNS) {
				namespaces = append(namespaces, candidateNS)
			}
		}
		for _, ns := range namespaces {
			if fetched, err := r.getFirstDynamic(ctx, []schema.GroupVersionResource{gvrArgoApplication}, ns, appName); err == nil && fetched != nil {
				appObj = fetched
				break
			}
		}
	}
	if appObj == nil {
		return Resolution{}, false
	}

	repoURL, path, targetRev := extractArgoSource(appObj)
	commitSHA := nestedString(appObj.Object, "status", "sync", "revision")
	if commitSHA == "" {
		commitSHA = targetRev
	}
	if repoURL == "" && path == "" {
		return Resolution{}, false
	}

	return Resolution{
		DeployRepoURL:    repoURL,
		DeployPath:       cleanRepoPath(path),
		CommitSHA:        commitSHA,
		ResolutionSource: SourceArgoCD,
		GitOpsTool:       "argocd",
		GitOpsResource:   fmt.Sprintf("Application/%s/%s", appObj.GetNamespace(), appObj.GetName()),
		Resolved:         true,
	}, true
}

func (r *Resolver) resolveViaFlux(
	ctx context.Context,
	wl WorkloadRef,
	obj *unstructured.Unstructured,
	labels map[string]string,
) (Resolution, bool) {
	// 1. Direct Flux Kustomization labels on non-HelmRelease workloads.
	if !strings.EqualFold(wl.Kind, "HelmRelease") {
		if ksName := strings.TrimSpace(labels[LabelFluxKustomizeName]); ksName != "" {
			ksNS := strings.TrimSpace(labels[LabelFluxKustomizeNamespace])
			if ksNS == "" {
				ksNS = wl.Namespace
			}
			if res, ok := r.resolveFluxKustomization(ctx, ksNS, ksName); ok {
				return res, true
			}
		}
	}

	// 2. Direct HelmRelease workload or Flux Helm labels on workload.
	var hrObj *unstructured.Unstructured
	if strings.EqualFold(wl.Kind, "HelmRelease") && obj != nil {
		hrObj = obj
	} else if hrName := strings.TrimSpace(labels[LabelFluxHelmName]); hrName != "" {
		hrNS := strings.TrimSpace(labels[LabelFluxHelmNamespace])
		if hrNS == "" {
			hrNS = wl.Namespace
		}
		if fetched, err := r.getFirstDynamic(ctx, gvrFluxHelmReleases, hrNS, hrName); err == nil {
			hrObj = fetched
		}
	}
	if hrObj == nil {
		return Resolution{}, false
	}

	// If the HelmRelease itself is managed by a Flux Kustomization, trace up to
	// the owning Kustomization and GitRepository for the GitOps deploy repo and commit SHA.
	hrLabels := hrObj.GetLabels()
	if ksName := strings.TrimSpace(hrLabels[LabelFluxKustomizeName]); ksName != "" {
		ksNS := strings.TrimSpace(hrLabels[LabelFluxKustomizeNamespace])
		if ksNS == "" {
			ksNS = hrObj.GetNamespace()
		}
		if ksRes, ok := r.resolveFluxKustomization(ctx, ksNS, ksName); ok {
			ksRes.ResolutionSource = SourceFluxHelmRelease
			ksRes.GitOpsResource = fmt.Sprintf("HelmRelease/%s/%s -> %s", hrObj.GetNamespace(), hrObj.GetName(), ksRes.GitOpsResource)
			return ksRes, true
		}
	}

	// Otherwise inspect HelmRelease.spec.chart.spec.sourceRef.
	srcKind := nestedString(hrObj.Object, "spec", "chart", "spec", "sourceRef", "kind")
	srcName := nestedString(hrObj.Object, "spec", "chart", "spec", "sourceRef", "name")
	srcNS := nestedString(hrObj.Object, "spec", "chart", "spec", "sourceRef", "namespace")
	if srcNS == "" {
		srcNS = hrObj.GetNamespace()
	}
	chartPath := nestedString(hrObj.Object, "spec", "chart", "spec", "chart")
	rev := extractCommitFromFluxRevision(nestedString(hrObj.Object, "status", "lastAppliedRevision"))

	var repoURL string
	if srcName != "" {
		switch strings.ToLower(srcKind) {
		case "gitrepository":
			if gr, err := r.getFirstDynamic(ctx, gvrFluxGitRepositories, srcNS, srcName); err == nil && gr != nil {
				repoURL = nestedString(gr.Object, "spec", "url")
				if rev == "" {
					rev = extractCommitFromFluxRevision(nestedString(gr.Object, "status", "artifact", "revision"))
				}
			}
		case "helmrepository":
			if hrepo, err := r.getFirstDynamic(ctx, gvrFluxHelmRepositories, srcNS, srcName); err == nil && hrepo != nil {
				repoURL = nestedString(hrepo.Object, "spec", "url")
			}
		}
	}
	if repoURL == "" && chartPath == "" {
		return Resolution{}, false
	}

	return Resolution{
		DeployRepoURL:    repoURL,
		DeployPath:       cleanRepoPath(chartPath),
		CommitSHA:        rev,
		ResolutionSource: SourceFluxHelmRelease,
		GitOpsTool:       "flux",
		GitOpsResource:   fmt.Sprintf("HelmRelease/%s/%s", hrObj.GetNamespace(), hrObj.GetName()),
		Resolved:         true,
	}, true
}

func (r *Resolver) resolveFluxKustomization(ctx context.Context, ksNS, ksName string) (Resolution, bool) {
	ksObj, err := r.getFirstDynamic(ctx, gvrFluxKustomizations, ksNS, ksName)
	if err != nil || ksObj == nil {
		return Resolution{}, false
	}

	ksPath := cleanRepoPath(nestedString(ksObj.Object, "spec", "path"))
	rev := extractCommitFromFluxRevision(nestedString(ksObj.Object, "status", "lastAppliedRevision"))
	srcKind := nestedString(ksObj.Object, "spec", "sourceRef", "kind")
	srcName := nestedString(ksObj.Object, "spec", "sourceRef", "name")
	srcNS := nestedString(ksObj.Object, "spec", "sourceRef", "namespace")
	if srcNS == "" {
		srcNS = ksObj.GetNamespace()
	}

	var repoURL string
	if srcName != "" && (srcKind == "" || strings.EqualFold(srcKind, "GitRepository")) {
		if gr, grErr := r.getFirstDynamic(ctx, gvrFluxGitRepositories, srcNS, srcName); grErr == nil && gr != nil {
			repoURL = nestedString(gr.Object, "spec", "url")
			if rev == "" {
				rev = extractCommitFromFluxRevision(nestedString(gr.Object, "status", "artifact", "revision"))
			}
		}
	}
	if repoURL == "" && ksPath == "" {
		return Resolution{}, false
	}

	return Resolution{
		DeployRepoURL:    repoURL,
		DeployPath:       ksPath,
		CommitSHA:        rev,
		ResolutionSource: SourceFluxKustomization,
		GitOpsTool:       "flux",
		GitOpsResource:   fmt.Sprintf("Kustomization/%s/%s", ksObj.GetNamespace(), ksObj.GetName()),
		Resolved:         true,
	}, true
}

func mergeGitOpsResolution(dst *Resolution, src Resolution) {
	if !src.Resolved {
		return
	}
	if dst.DeployRepoURL == "" {
		dst.DeployRepoURL = src.DeployRepoURL
	}
	if dst.DeployPath == "" {
		dst.DeployPath = src.DeployPath
	}
	if dst.CommitSHA == "" {
		dst.CommitSHA = src.CommitSHA
	}
	if dst.GitOpsTool == "" {
		dst.GitOpsTool = src.GitOpsTool
	}
	if dst.GitOpsResource == "" {
		dst.GitOpsResource = src.GitOpsResource
	}
	if !dst.Resolved {
		dst.ResolutionSource = src.ResolutionSource
		dst.Resolved = true
	}
}

func matchOwnershipOverride(
	repos []faberv1beta1.Repository,
	wl WorkloadRef,
) (*faberv1beta1.Repository, faberv1beta1.OwnershipOverride, bool) {
	for i := range repos {
		repo := &repos[i]
		for _, ov := range repo.Spec.OwnershipOverrides {
			if !strings.EqualFold(strings.TrimSpace(ov.WorkloadName), wl.Name) {
				continue
			}
			if ns := strings.TrimSpace(ov.Namespace); ns != "" && !strings.EqualFold(ns, wl.Namespace) {
				continue
			}
			if kind := strings.TrimSpace(ov.WorkloadKind); kind != "" && !strings.EqualFold(canonicalWorkloadKind(kind), wl.Kind) {
				continue
			}
			cp := *repo.DeepCopy()
			return &cp, ov, true
		}
	}
	return nil, faberv1beta1.OwnershipOverride{}, false
}

func matchRepositoryByRefOrURL(repos []faberv1beta1.Repository, raw string) *faberv1beta1.Repository {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	normTarget := NormalizeRepoURL(trimmed)
	for i := range repos {
		repo := &repos[i]
		if strings.EqualFold(repo.Name, trimmed) {
			cp := *repo.DeepCopy()
			return &cp
		}
		if normRepo := NormalizeRepoURL(repositoryCanonicalURL(repo)); normRepo != "" && normRepo == normTarget {
			cp := *repo.DeepCopy()
			return &cp
		}
		ef := repo.Spec.EffectiveForge()
		if ef.Owner != "" && ef.Repo != "" {
			slug := strings.ToLower(ef.Owner + "/" + ef.Repo)
			if strings.EqualFold(trimmed, slug) || strings.HasSuffix(normTarget, "/"+slug) {
				cp := *repo.DeepCopy()
				return &cp
			}
		}
	}
	return nil
}

func repositoryCanonicalURL(repo *faberv1beta1.Repository) string {
	if repo == nil {
		return ""
	}
	if u := strings.TrimSpace(repo.Spec.URL); u != "" {
		return u
	}
	return strings.TrimSpace(repo.Spec.EffectiveForge().WebURL)
}

// NormalizeRepoURL canonicalizes HTTPS, HTTP, and SSH Git URLs into a lowercased
// "host/owner/repo" string without ".git" or trailing slashes for deterministic matching.
func NormalizeRepoURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "git@") {
		rest := strings.TrimPrefix(s, "git@")
		if host, path, ok := strings.Cut(rest, ":"); ok {
			s = "https://" + host + "/" + strings.TrimLeft(path, "/")
		}
	}
	if strings.HasPrefix(s, "ssh://") {
		if parsed, err := url.Parse(s); err == nil && parsed.Host != "" {
			s = "https://" + parsed.Host + parsed.Path
		}
	}
	if parsed, err := url.Parse(s); err == nil && parsed.Host != "" {
		p := strings.TrimRight(strings.TrimSpace(parsed.Path), "/")
		p = strings.TrimSuffix(p, ".git")
		return strings.ToLower(parsed.Host + p)
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return strings.ToLower(s)
}

func extractArgoSource(appObj *unstructured.Unstructured) (repoURL, path, targetRevision string) {
	if appObj == nil {
		return "", "", ""
	}
	repoURL = nestedString(appObj.Object, "spec", "source", "repoURL")
	path = nestedString(appObj.Object, "spec", "source", "path")
	targetRevision = nestedString(appObj.Object, "spec", "source", "targetRevision")
	if repoURL != "" {
		return repoURL, path, targetRevision
	}
	sources, found, err := unstructured.NestedSlice(appObj.Object, "spec", "sources")
	if err != nil || !found {
		return "", "", ""
	}
	for _, rawSrc := range sources {
		m, ok := rawSrc.(map[string]any)
		if !ok {
			continue
		}
		if r := nestedString(m, "repoURL"); r != "" {
			return r, nestedString(m, "path"), nestedString(m, "targetRevision")
		}
	}
	return "", "", ""
}

func parseArgoTrackingAppName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	appName, _, _ := strings.Cut(trimmed, ":")
	return strings.TrimSpace(appName)
}

func extractCommitFromFluxRevision(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if _, sha, ok := strings.Cut(trimmed, "@sha1:"); ok {
		return strings.TrimSpace(sha)
	}
	if _, sha, ok := strings.Cut(trimmed, "@sha256:"); ok {
		return strings.TrimSpace(sha)
	}
	if _, sha, ok := strings.Cut(trimmed, "@"); ok {
		return strings.TrimSpace(sha)
	}
	if _, sha, ok := strings.Cut(trimmed, "/"); ok && len(sha) >= 7 {
		return strings.TrimSpace(sha)
	}
	return trimmed
}

func firstContainerImage(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	paths := [][]string{
		{"spec", "template", "spec", "containers"},
		{"spec", "containers"},
	}
	for _, p := range paths {
		containers, found, err := unstructured.NestedSlice(obj.Object, p...)
		if err != nil || !found {
			continue
		}
		for _, c := range containers {
			m, ok := c.(map[string]any)
			if !ok {
				continue
			}
			if img := nestedString(m, "image"); img != "" {
				return img
			}
		}
	}
	return ""
}

func mergeObjectMetadata(objs ...*unstructured.Unstructured) (labels, annotations map[string]string) {
	labels = map[string]string{}
	annotations = map[string]string{}
	for _, obj := range objs {
		if obj == nil {
			continue
		}
		for k, v := range obj.GetLabels() {
			labels[k] = v
		}
		for k, v := range obj.GetAnnotations() {
			annotations[k] = v
		}
	}
	return labels, annotations
}

func normalizeWorkloadRef(wl WorkloadRef, defaultNS string) WorkloadRef {
	out := WorkloadRef{
		APIVersion: strings.TrimSpace(wl.APIVersion),
		Kind:       canonicalWorkloadKind(wl.Kind),
		Namespace:  strings.TrimSpace(wl.Namespace),
		Name:       strings.TrimSpace(wl.Name),
	}
	if out.Kind == "" {
		out.Kind = "Deployment"
	}
	if out.Namespace == "" {
		out.Namespace = strings.TrimSpace(defaultNS)
	}
	return out
}

func canonicalWorkloadKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "deployment", "deployments", "deploy":
		return "Deployment"
	case "statefulset", "statefulsets", "sts":
		return "StatefulSet"
	case "daemonset", "daemonsets", "ds":
		return "DaemonSet"
	case "pod", "pods", "po":
		return "Pod"
	case "helmrelease", "helmreleases", "hr":
		return "HelmRelease"
	case "application", "applications", "app":
		return "Application"
	default:
		return strings.TrimSpace(raw)
	}
}

func cleanRepoPath(raw string) string {
	p := strings.TrimSpace(raw)
	p = strings.TrimPrefix(p, "./")
	p = strings.Trim(p, "/")
	return p
}

func nestedString(obj map[string]any, fields ...string) string {
	val, found, err := unstructured.NestedString(obj, fields...)
	if err != nil || !found {
		return ""
	}
	return strings.TrimSpace(val)
}

func firstMapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
