package trigger

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/upgrades"
)

var (
	fluxHelmReleaseGVKs = []schema.GroupVersionKind{
		{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmReleaseList"},
		{Group: "helm.toolkit.fluxcd.io", Version: "v2beta2", Kind: "HelmReleaseList"},
	}
	fluxKustomizationGVK = schema.GroupVersionKind{
		Group:   "kustomize.toolkit.fluxcd.io",
		Version: "v1",
		Kind:    "KustomizationList",
	}
	gatewayHTTPRouteGVKs = []schema.GroupVersionKind{
		{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRouteList"},
		{Group: "gateway.networking.k8s.io", Version: "v1beta1", Kind: "HTTPRouteList"},
	}
	trivyVulnReportGVK = schema.GroupVersionKind{
		Group:   "aquasecurity.github.io",
		Version: "v1alpha1",
		Kind:    "VulnerabilityReportList",
	}
)

type preflightFluxStatus struct {
	Kind      string
	Namespace string
	Name      string
	Ready     bool
	Reason    string
	Message   string
}

type preflightPodStatus struct {
	Namespace       string
	Name            string
	Labels          map[string]string
	Images          []string
	Unhealthy       bool
	UnhealthyReason string
}

type preflightExposure struct {
	Kind        string
	Namespace   string
	Name        string
	Hosts       []string
	BackendSvcs []string
	External    bool
}

type preflightTrivyReport struct {
	Namespace     string
	Name          string
	ResourceName  string
	ContainerName string
	ImageRepo     string
	CriticalCount int64
	HighCount     int64
	CVEIDs        []string
}

// ClusterPreflightSnapshot caches one read-only pass over live cluster resources
// so evaluating pre-flight signals across many dependency candidates costs $0 and
// avoids repeated API list calls within a single scan interval.
type ClusterPreflightSnapshot struct {
	FluxResources []preflightFluxStatus
	Pods          []preflightPodStatus
	Exposures     []preflightExposure
	TrivyReports  []preflightTrivyReport
}

// CollectClusterPreflightSnapshot reads live Flux HelmReleases/Kustomizations,
// Pods, HTTPRoutes/Ingresses, and Trivy VulnerabilityReports via reader. Missing
// optional CRDs or forbidden optional lists degrade gracefully without failing.
func CollectClusterPreflightSnapshot(ctx context.Context, reader client.Reader, namespaces []string) *ClusterPreflightSnapshot {
	snap := &ClusterPreflightSnapshot{}
	if reader == nil {
		return snap
	}

	queryNamespaces := normalizePreflightNamespaces(namespaces)

	for _, ns := range queryNamespaces {
		listOpts := preflightListOptions(ns)

		// 1. Flux HelmReleases
		for _, gvk := range fluxHelmReleaseGVKs {
			items := listUnstructuredOptional(ctx, reader, gvk, listOpts)
			for _, u := range items {
				st := extractFluxReadyStatus("HelmRelease", u)
				snap.FluxResources = append(snap.FluxResources, st)
			}
			if len(items) > 0 {
				break
			}
		}

		// 2. Flux Kustomizations
		for _, u := range listUnstructuredOptional(ctx, reader, fluxKustomizationGVK, listOpts) {
			snap.FluxResources = append(snap.FluxResources, extractFluxReadyStatus("Kustomization", u))
		}

		// 3. Pods
		var podList corev1.PodList
		if err := reader.List(ctx, &podList, listOpts...); err == nil {
			for i := range podList.Items {
				snap.Pods = append(snap.Pods, inspectPodHealth(&podList.Items[i]))
			}
		}

		// 4. Gateway API HTTPRoutes
		for _, gvk := range gatewayHTTPRouteGVKs {
			items := listUnstructuredOptional(ctx, reader, gvk, listOpts)
			for _, u := range items {
				if exp, ok := extractHTTPRouteExposure(u); ok {
					snap.Exposures = append(snap.Exposures, exp)
				}
			}
			if len(items) > 0 {
				break
			}
		}

		// 5. Kubernetes Ingresses
		var ingList networkingv1.IngressList
		if err := reader.List(ctx, &ingList, listOpts...); err == nil {
			for i := range ingList.Items {
				if exp, ok := extractIngressExposure(&ingList.Items[i]); ok {
					snap.Exposures = append(snap.Exposures, exp)
				}
			}
		}

		// 6. Trivy Operator VulnerabilityReports
		for _, u := range listUnstructuredOptional(ctx, reader, trivyVulnReportGVK, listOpts) {
			if rep, ok := extractTrivyReport(u); ok {
				snap.TrivyReports = append(snap.TrivyReports, rep)
			}
		}
	}

	return snap
}

// EvaluateClusterPreflight evaluates live cluster health, external exposure, and
// Trivy VulnerabilityReport signals for dep against snap (or reads live cluster
// state from reader when snap is nil).
func EvaluateClusterPreflight(
	ctx context.Context,
	reader client.Reader,
	snap *ClusterPreflightSnapshot,
	dep upgrades.Dependency,
	namespaces []string,
) upgrades.PreflightSignals {
	if snap == nil {
		snap = CollectClusterPreflightSnapshot(ctx, reader, namespaces)
	}

	workloadNames := inferDependencyWorkloads(dep)
	workloadNS := strings.TrimSpace(dep.Metadata["namespace"])
	primaryWorkload := ""
	if len(workloadNames) > 0 {
		primaryWorkload = workloadNames[0]
	}

	sig := upgrades.PreflightSignals{
		Healthy:           true,
		Workload:          primaryWorkload,
		WorkloadNamespace: workloadNS,
	}

	// 1. Check Flux HelmRelease / Kustomization readiness.
	for _, fr := range snap.FluxResources {
		if !matchesWorkloadName(fr.Name, workloadNames) {
			continue
		}
		if workloadNS != "" && fr.Namespace != "" && !strings.EqualFold(fr.Namespace, workloadNS) {
			continue
		}
		if sig.WorkloadNamespace == "" {
			sig.WorkloadNamespace = fr.Namespace
		}
		if !fr.Ready {
			sig.Healthy = false
			sig.Deferred = true
			detail := strings.TrimSpace(fr.Reason)
			if fr.Message != "" {
				if detail != "" {
					detail += ": " + fr.Message
				} else {
					detail = fr.Message
				}
			}
			if detail == "" {
				detail = "Ready=False"
			}
			sig.DeferReason = fmt.Sprintf("flux %s %s/%s not ready (%s)", strings.ToLower(fr.Kind), fr.Namespace, fr.Name, detail)
			break
		}
	}

	// 2. Check Pod health (CrashLoopBackOff, ImagePullBackOff, OOMKilled, Failed, etc.).
	if sig.Healthy {
		for _, pod := range snap.Pods {
			if !podMatchesDependency(pod, dep, workloadNames, workloadNS) {
				continue
			}
			if sig.WorkloadNamespace == "" {
				sig.WorkloadNamespace = pod.Namespace
			}
			if pod.Unhealthy {
				sig.Healthy = false
				sig.Deferred = true
				sig.DeferReason = fmt.Sprintf("unhealthy pod %s/%s (%s)", pod.Namespace, pod.Name, pod.UnhealthyReason)
				break
			}
		}
	}

	// 3. Check external HTTPRoute / Ingress exposure for container image upgrades.
	isImageDep := isContainerImageDependency(dep)
	if isImageDep {
		var exposures []string
		for _, exp := range snap.Exposures {
			if !exp.External {
				continue
			}
			if workloadNS != "" && exp.Namespace != "" && !strings.EqualFold(exp.Namespace, workloadNS) {
				continue
			}
			if exposureMatchesWorkload(exp, workloadNames) {
				exposures = append(exposures, fmt.Sprintf("%s/%s/%s", strings.ToLower(exp.Kind), exp.Namespace, exp.Name))
			}
		}
		if len(exposures) > 0 {
			sort.Strings(exposures)
			exposures = slices.Compact(exposures)
			sig.ExternallyExposed = true
			sig.ExposureSources = exposures
			sig.PriorityBoost += 2
		}
	}

	// 4. Check active Trivy VulnerabilityReport CVEs.
	var cves []string
	hasSevereTrivy := false
	for _, rep := range snap.TrivyReports {
		if !trivyReportMatchesDependency(rep, dep, workloadNames, workloadNS) {
			continue
		}
		if rep.CriticalCount > 0 || rep.HighCount > 0 || len(rep.CVEIDs) > 0 {
			hasSevereTrivy = true
			cves = append(cves, rep.CVEIDs...)
		}
	}
	if hasSevereTrivy {
		sort.Strings(cves)
		cves = slices.Compact(cves)
		if len(cves) > 20 {
			cves = cves[:20]
		}
		sig.ActiveCVEs = cves
		sig.PriorityBoost += 5
	}

	// 5. Set soak bypass for externally exposed container images or active CVEs.
	var bypassReasons []string
	if hasSevereTrivy {
		bypassReasons = append(bypassReasons, "active_cve")
	}
	if sig.ExternallyExposed {
		bypassReasons = append(bypassReasons, "external_exposure")
	}
	if len(bypassReasons) > 0 {
		sig.BypassSoak = true
		sig.BypassSoakReason = strings.Join(bypassReasons, ",")
	}

	return sig
}

func normalizePreflightNamespaces(namespaces []string) []string {
	if len(namespaces) == 0 {
		return []string{""}
	}
	out := make([]string, 0, len(namespaces))
	seen := make(map[string]struct{}, len(namespaces))
	for _, ns := range namespaces {
		trimmed := strings.TrimSpace(ns)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; !ok {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	sort.Strings(out)
	return out
}

func preflightListOptions(ns string) []client.ListOption {
	if ns == "" {
		return nil
	}
	return []client.ListOption{client.InNamespace(ns)}
}

func listUnstructuredOptional(
	ctx context.Context,
	reader client.Reader,
	gvk schema.GroupVersionKind,
	opts []client.ListOption,
) []unstructured.Unstructured {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk)
	if err := reader.List(ctx, list, opts...); err != nil {
		if isOptionalResourceUnavailable(err) {
			return nil
		}
		return nil
	}
	return list.Items
}

func isOptionalResourceUnavailable(err error) bool {
	if err == nil {
		return false
	}
	return meta.IsNoMatchError(err) ||
		apierrors.IsNotFound(err) ||
		apierrors.IsForbidden(err) ||
		runtime.IsNotRegisteredError(err)
}

func extractFluxReadyStatus(kind string, u unstructured.Unstructured) preflightFluxStatus {
	st := preflightFluxStatus{
		Kind:      kind,
		Namespace: u.GetNamespace(),
		Name:      u.GetName(),
		Ready:     true,
	}
	conds, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return st
	}
	for _, raw := range conds {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(fmt.Sprint(m["type"]), "Ready") {
			statusStr := strings.TrimSpace(fmt.Sprint(m["status"]))
			if strings.EqualFold(statusStr, "False") {
				st.Ready = false
				if r, ok := m["reason"].(string); ok {
					st.Reason = strings.TrimSpace(r)
				}
				if msg, ok := m["message"].(string); ok {
					st.Message = strings.TrimSpace(msg)
				}
			}
			break
		}
	}
	return st
}

func inspectPodHealth(pod *corev1.Pod) preflightPodStatus {
	st := preflightPodStatus{
		Namespace: pod.Namespace,
		Name:      pod.Name,
		Labels:    pod.Labels,
	}
	for _, c := range pod.Spec.Containers {
		if img := strings.TrimSpace(c.Image); img != "" {
			st.Images = append(st.Images, img)
		}
	}
	for _, c := range pod.Spec.InitContainers {
		if img := strings.TrimSpace(c.Image); img != "" {
			st.Images = append(st.Images, img)
		}
	}

	if pod.Status.Phase == corev1.PodFailed {
		st.Unhealthy = true
		st.UnhealthyReason = strings.TrimSpace(pod.Status.Reason)
		if st.UnhealthyReason == "" {
			st.UnhealthyReason = "PodFailed"
		}
		return st
	}

	checkStatuses := func(statuses []corev1.ContainerStatus) {
		for _, cs := range statuses {
			if cs.State.Waiting != nil {
				reason := strings.TrimSpace(cs.State.Waiting.Reason)
				switch reason {
				case "CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
					st.Unhealthy = true
					st.UnhealthyReason = reason
					return
				}
			}
			if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
				reason := strings.TrimSpace(cs.State.Terminated.Reason)
				if reason == "" {
					reason = fmt.Sprintf("ExitCode:%d", cs.State.Terminated.ExitCode)
				}
				if reason == "OOMKilled" || !cs.Ready {
					st.Unhealthy = true
					st.UnhealthyReason = reason
					return
				}
			}
			if cs.LastTerminationState.Terminated != nil &&
				cs.LastTerminationState.Terminated.Reason == "OOMKilled" &&
				!cs.Ready {
				st.Unhealthy = true
				st.UnhealthyReason = "OOMKilled"
				return
			}
		}
	}
	checkStatuses(pod.Status.InitContainerStatuses)
	if !st.Unhealthy {
		checkStatuses(pod.Status.ContainerStatuses)
	}
	return st
}

func extractHTTPRouteExposure(u unstructured.Unstructured) (preflightExposure, bool) {
	exp := preflightExposure{
		Kind:      "HTTPRoute",
		Namespace: u.GetNamespace(),
		Name:      u.GetName(),
	}
	if hosts, found, err := unstructured.NestedStringSlice(u.Object, "spec", "hostnames"); err == nil && found {
		for _, h := range hosts {
			if trimmed := strings.TrimSpace(h); trimmed != "" {
				exp.Hosts = append(exp.Hosts, trimmed)
			}
		}
	}
	if parentRefs, found, err := unstructured.NestedSlice(u.Object, "spec", "parentRefs"); err == nil && found {
		for _, raw := range parentRefs {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			pName := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["name"])))
			if strings.Contains(pName, "external") || strings.Contains(pName, "public") || strings.Contains(pName, "envoy-external") {
				exp.External = true
			}
		}
	}
	// If hostnames are declared and no explicit internal-only annotation/gateway is set, treat as externally exposed.
	if !exp.External && len(exp.Hosts) > 0 {
		internalOnly := false
		if parentRefs, found, err := unstructured.NestedSlice(u.Object, "spec", "parentRefs"); err == nil && found && len(parentRefs) > 0 {
			allInternal := true
			for _, raw := range parentRefs {
				m, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				pName := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["name"])))
				if !strings.Contains(pName, "internal") && !strings.Contains(pName, "private") {
					allInternal = false
				}
			}
			internalOnly = allInternal
		}
		if !internalOnly {
			exp.External = true
		}
	}

	if rules, found, err := unstructured.NestedSlice(u.Object, "spec", "rules"); err == nil && found {
		for _, rawRule := range rules {
			rm, ok := rawRule.(map[string]any)
			if !ok {
				continue
			}
			backends, ok := rm["backendRefs"].([]any)
			if !ok {
				continue
			}
			for _, rawB := range backends {
				bm, ok := rawB.(map[string]any)
				if !ok {
					continue
				}
				if name, ok := bm["name"].(string); ok && strings.TrimSpace(name) != "" {
					exp.BackendSvcs = append(exp.BackendSvcs, strings.TrimSpace(name))
				}
			}
		}
	}
	if len(exp.BackendSvcs) == 0 && exp.Name == "" {
		return preflightExposure{}, false
	}
	return exp, true
}

func extractIngressExposure(ing *networkingv1.Ingress) (preflightExposure, bool) {
	if ing == nil {
		return preflightExposure{}, false
	}
	exp := preflightExposure{
		Kind:      "Ingress",
		Namespace: ing.Namespace,
		Name:      ing.Name,
	}
	className := ""
	if ing.Spec.IngressClassName != nil {
		className = strings.ToLower(strings.TrimSpace(*ing.Spec.IngressClassName))
	}
	for _, rule := range ing.Spec.Rules {
		if h := strings.TrimSpace(rule.Host); h != "" {
			exp.Hosts = append(exp.Hosts, h)
		}
		if rule.HTTP != nil {
			for _, p := range rule.HTTP.Paths {
				if p.Backend.Service != nil && strings.TrimSpace(p.Backend.Service.Name) != "" {
					exp.BackendSvcs = append(exp.BackendSvcs, strings.TrimSpace(p.Backend.Service.Name))
				}
			}
		}
	}
	if strings.Contains(className, "external") || strings.Contains(className, "public") {
		exp.External = true
	} else if len(exp.Hosts) > 0 && !strings.Contains(className, "internal") && !strings.Contains(className, "private") {
		exp.External = true
	}
	if len(exp.BackendSvcs) == 0 && len(exp.Hosts) == 0 {
		return preflightExposure{}, false
	}
	return exp, true
}

func extractTrivyReport(u unstructured.Unstructured) (preflightTrivyReport, bool) {
	rep := preflightTrivyReport{
		Namespace: u.GetNamespace(),
		Name:      u.GetName(),
	}
	labels := u.GetLabels()
	if labels != nil {
		rep.ResourceName = strings.TrimSpace(labels["trivy-operator.resource.name"])
		rep.ContainerName = strings.TrimSpace(labels["trivy-operator.container.name"])
	}
	registry, _, regErr := unstructured.NestedString(u.Object, "report", "registry", "server")
	if regErr != nil {
		registry = ""
	}
	artifactRepo, _, artErr := unstructured.NestedString(u.Object, "report", "artifact", "repository")
	if artErr != nil {
		artifactRepo = ""
	}
	if artifactRepo != "" {
		if registry != "" && !strings.HasPrefix(artifactRepo, registry+"/") {
			rep.ImageRepo = strings.TrimRight(registry, "/") + "/" + strings.TrimLeft(artifactRepo, "/")
		} else {
			rep.ImageRepo = artifactRepo
		}
	}
	if crit, found, err := unstructured.NestedInt64(u.Object, "report", "summary", "criticalCount"); err == nil && found {
		rep.CriticalCount = crit
	}
	if high, found, err := unstructured.NestedInt64(u.Object, "report", "summary", "highCount"); err == nil && found {
		rep.HighCount = high
	}
	if vulns, found, err := unstructured.NestedSlice(u.Object, "report", "vulnerabilities"); err == nil && found {
		for _, rawV := range vulns {
			vm, ok := rawV.(map[string]any)
			if !ok {
				continue
			}
			sev := strings.ToUpper(strings.TrimSpace(fmt.Sprint(vm["severity"])))
			if sev != "CRITICAL" && sev != "HIGH" {
				continue
			}
			if sev == "CRITICAL" && rep.CriticalCount == 0 {
				rep.CriticalCount = 1
			}
			if sev == "HIGH" && rep.HighCount == 0 {
				rep.HighCount = 1
			}
			if id, ok := vm["vulnerabilityID"].(string); ok && strings.TrimSpace(id) != "" {
				rep.CVEIDs = append(rep.CVEIDs, strings.TrimSpace(id))
			}
		}
	}
	if rep.ImageRepo == "" && rep.ResourceName == "" {
		return preflightTrivyReport{}, false
	}
	return rep, true
}

func inferDependencyWorkloads(dep upgrades.Dependency) []string {
	var names []string
	add := func(s string) {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && !slices.Contains(names, trimmed) {
			names = append(names, trimmed)
		}
	}
	add(dep.WorkloadName)
	if dep.Metadata != nil {
		add(dep.Metadata["releaseName"])
		add(dep.Metadata["app"])
	}
	for _, rel := range dep.AffectedReleases {
		if _, n, hasSlash := strings.Cut(rel, "/"); hasSlash {
			add(n)
		} else {
			add(rel)
		}
	}
	if dep.File != "" {
		dir := path.Dir(dep.File)
		base := path.Base(dir)
		if base == "app" || base == "ks" || base == "base" {
			parent := path.Base(path.Dir(dir))
			if parent != "." && parent != "/" {
				add(parent)
			}
		} else if base != "." && base != "/" {
			add(base)
		}
	}
	return names
}

func matchesWorkloadName(candidate string, workloads []string) bool {
	cand := strings.ToLower(strings.TrimSpace(candidate))
	if cand == "" {
		return false
	}
	for _, w := range workloads {
		wl := strings.ToLower(strings.TrimSpace(w))
		if wl == "" {
			continue
		}
		if cand == wl || strings.HasPrefix(cand, wl+"-") {
			return true
		}
	}
	return false
}

func podMatchesDependency(pod preflightPodStatus, dep upgrades.Dependency, workloads []string, workloadNS string) bool {
	if workloadNS != "" && pod.Namespace != "" && !strings.EqualFold(pod.Namespace, workloadNS) {
		return false
	}
	if pod.Labels != nil {
		for _, k := range []string{"app.kubernetes.io/name", "app.kubernetes.io/instance", "app", "helm.toolkit.fluxcd.io/name"} {
			if matchesWorkloadName(pod.Labels[k], workloads) {
				return true
			}
		}
	}
	if matchesWorkloadName(pod.Name, workloads) {
		return true
	}
	normPkg := normalizeImageRepo(dep.PackageName)
	if normPkg != "" {
		for _, img := range pod.Images {
			if normalizeImageRepo(img) == normPkg {
				return true
			}
		}
	}
	return false
}

func exposureMatchesWorkload(exp preflightExposure, workloads []string) bool {
	if matchesWorkloadName(exp.Name, workloads) {
		return true
	}
	for _, svc := range exp.BackendSvcs {
		if matchesWorkloadName(svc, workloads) {
			return true
		}
	}
	return false
}

func trivyReportMatchesDependency(rep preflightTrivyReport, dep upgrades.Dependency, workloads []string, workloadNS string) bool {
	if workloadNS != "" && rep.Namespace != "" && !strings.EqualFold(rep.Namespace, workloadNS) {
		return false
	}
	normPkg := normalizeImageRepo(dep.PackageName)
	if normPkg != "" && rep.ImageRepo != "" && normalizeImageRepo(rep.ImageRepo) == normPkg {
		return true
	}
	if rep.ResourceName != "" && matchesWorkloadName(rep.ResourceName, workloads) {
		return true
	}
	return false
}

func normalizeImageRepo(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "oci://")
	if idx := strings.Index(s, "@"); idx >= 0 {
		s = s[:idx]
	}
	// Strip :tag after the last slash.
	lastSlash := strings.LastIndex(s, "/")
	if lastColon := strings.LastIndex(s, ":"); lastColon > lastSlash {
		s = s[:lastColon]
	}
	s = strings.ToLower(s)
	s = strings.TrimPrefix(s, "index.docker.io/")
	s = strings.TrimPrefix(s, "registry-1.docker.io/")
	if !strings.Contains(s, "/") {
		return "docker.io/library/" + s
	}
	first, _, _ := strings.Cut(s, "/")
	if !strings.Contains(first, ".") && !strings.Contains(first, ":") && first != "localhost" {
		return "docker.io/" + s
	}
	return s
}

func isContainerImageDependency(dep upgrades.Dependency) bool {
	switch dep.Manager {
	case faberv1beta1.DependencyManagerK8sImage, faberv1beta1.DependencyManagerDockerfile:
		return true
	case faberv1beta1.DependencyManagerInlineAnnotations:
		ds := strings.ToLower(strings.TrimSpace(dep.Datasource))
		return ds == "docker" || ds == "oci"
	default:
		return false
	}
}
