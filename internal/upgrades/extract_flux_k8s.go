package upgrades

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

type repoSourceInfo struct {
	Kind      string
	Namespace string
	Name      string
	URL       string
}

type repoIndex struct {
	helmRepos    map[string]repoSourceInfo // key: "ns/name" and fallback "name"
	ociRepos     map[string]repoSourceInfo
	ociConsumers map[string][]string // key: "ocirepository:<ns>/<name>" -> release names
	dirEnvKeys   map[string][]string
}

func newRepoIndex() *repoIndex {
	return &repoIndex{
		helmRepos:    make(map[string]repoSourceInfo),
		ociRepos:     make(map[string]repoSourceInfo),
		ociConsumers: make(map[string][]string),
		dirEnvKeys:   make(map[string][]string),
	}
}

func (idx *repoIndex) indexYAMLFile(rel string, data []byte) {
	dir := filepath.ToSlash(filepath.Dir(rel))
	for _, doc := range decodeYAMLDocs(data) {
		root := docMapping(doc)
		if root == nil {
			continue
		}
		kind := mappingString(root, "kind")
		meta := mappingNode(root, "metadata")
		spec := mappingNode(root, "spec")
		name := mappingString(meta, "name")
		ns := mappingString(meta, "namespace")

		switch kind {
		case "HelmRepository":
			if u := mappingString(spec, "url"); u != "" && name != "" {
				info := repoSourceInfo{Kind: "HelmRepository", Namespace: ns, Name: name, URL: u}
				if ns != "" {
					idx.helmRepos[ns+"/"+name] = info
				}
				idx.helmRepos[name] = info
			}
		case "OCIRepository":
			if u := mappingString(spec, "url"); u != "" && name != "" {
				info := repoSourceInfo{Kind: "OCIRepository", Namespace: ns, Name: name, URL: u}
				if ns != "" {
					idx.ociRepos[ns+"/"+name] = info
				}
				idx.ociRepos[name] = info
			}
		case "HelmRelease":
			if chartRef := mappingNode(spec, "chartRef"); chartRef != nil {
				refKind := mappingString(chartRef, "kind")
				refName := mappingString(chartRef, "name")
				refNS := mappingString(chartRef, "namespace")
				if refNS == "" {
					refNS = ns
				}
				if strings.EqualFold(refKind, "OCIRepository") && refName != "" {
					key := sharedSourceKey("OCIRepository", refNS, refName)
					relID := releaseLabel(ns, name, rel)
					idx.ociConsumers[key] = append(idx.ociConsumers[key], relID)
					if refNS != "" {
						idx.ociConsumers[sharedSourceKey("OCIRepository", "", refName)] = append(
							idx.ociConsumers[sharedSourceKey("OCIRepository", "", refName)], relID)
					}
				}
			}
		case "ConfigMap":
			if dataNode := mappingNode(root, "data"); dataNode != nil && dataNode.Kind == yaml.MappingNode {
				for i := 0; i+1 < len(dataNode.Content); i += 2 {
					idx.dirEnvKeys[dir] = append(idx.dirEnvKeys[dir], dataNode.Content[i].Value)
				}
			}
		}

		// Collect env keys from any Kubernetes manifest or HelmRelease in this directory.
		if keys := collectEnvKeysFromNode(root); len(keys) > 0 {
			idx.dirEnvKeys[dir] = append(idx.dirEnvKeys[dir], keys...)
		}
	}
}

func (idx *repoIndex) lookupSource(kind, ns, name string) (repoSourceInfo, bool) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "ocirepository":
		if ns != "" {
			if info, ok := idx.ociRepos[ns+"/"+name]; ok {
				return info, true
			}
		}
		info, ok := idx.ociRepos[name]
		return info, ok
	default:
		if ns != "" {
			if info, ok := idx.helmRepos[ns+"/"+name]; ok {
				return info, true
			}
		}
		info, ok := idx.helmRepos[name]
		return info, ok
	}
}

func sharedSourceKey(kind, ns, name string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if strings.TrimSpace(ns) != "" {
		return k + ":" + strings.TrimSpace(ns) + "/" + strings.TrimSpace(name)
	}
	return k + ":" + strings.TrimSpace(name)
}

func releaseLabel(ns, name, file string) string {
	if ns != "" && name != "" {
		return ns + "/" + name
	}
	if name != "" {
		return name
	}
	return file
}

func extractYAMLFile(rel string, data []byte, idx *repoIndex, enabled map[faberv1beta1.DependencyManager]bool) []Dependency {
	li := newLineIndex(data)
	docs := decodeYAMLDocs(data)
	var out []Dependency

	if enabled[faberv1beta1.DependencyManagerHelmChart] && isChartYAML(rel) {
		for _, doc := range docs {
			root := docMapping(doc)
			if root == nil {
				continue
			}
			out = append(out, extractHelmChartYAML(rel, li, root)...)
		}
	}

	if enabled[faberv1beta1.DependencyManagerTalos] && isTalosConfigYAML(rel) {
		for _, doc := range docs {
			root := docMapping(doc)
			if root == nil {
				continue
			}
			out = append(out, extractTalosConfigYAML(rel, li, root)...)
		}
	}

	for _, doc := range docs {
		root := docMapping(doc)
		if root == nil {
			continue
		}
		kind := mappingString(root, "kind")
		apiVersion := mappingString(root, "apiVersion")
		meta := mappingNode(root, "metadata")
		spec := mappingNode(root, "spec")
		name := mappingString(meta, "name")
		ns := mappingString(meta, "namespace")
		workload := releaseLabel(ns, name, filepath.ToSlash(filepath.Dir(rel)))
		docEnvKeys := uniqueSortedStrings(collectEnvKeysFromNode(root))

		switch {
		case kind == "OCIRepository" && strings.Contains(apiVersion, "source.toolkit.fluxcd.io"):
			if enabled[faberv1beta1.DependencyManagerFluxOCI] {
				out = append(out, extractFluxOCIRepository(rel, li, ns, name, spec, docEnvKeys)...)
			}
		case kind == "HelmRelease" && strings.Contains(apiVersion, "helm.toolkit.fluxcd.io"):
			if enabled[faberv1beta1.DependencyManagerFluxHelm] {
				out = append(out, extractFluxHelmRelease(rel, li, ns, name, spec, idx, docEnvKeys)...)
			}
			if values := mappingNode(spec, "values"); values != nil {
				if enabled[faberv1beta1.DependencyManagerK8sImage] {
					out = append(out, extractHelmValuesImages(rel, li, values, workload, docEnvKeys)...)
				}
				if enabled[faberv1beta1.DependencyManagerGrafanaDashboard] {
					out = append(out, extractHelmValuesGrafanaDashboards(rel, li, values, workload)...)
				}
			}
		case kind == "GrafanaDashboard":
			if enabled[faberv1beta1.DependencyManagerGrafanaDashboard] {
				out = append(out, extractGrafanaDashboardCRD(rel, li, workload, spec)...)
			}
		case isWorkloadKind(kind):
			if enabled[faberv1beta1.DependencyManagerK8sImage] || enabled[faberv1beta1.DependencyManagerTalos] {
				out = append(out, extractK8sWorkloadImages(rel, li, kind, workload, spec, docEnvKeys, enabled)...)
			}
		}
	}
	return out
}

func extractFluxOCIRepository(rel string, li *lineIndex, ns, name string, spec *yaml.Node, envKeys []string) []Dependency {
	rawURL := mappingString(spec, "url")
	refNode := mappingNode(spec, "ref")
	if rawURL == "" || refNode == nil {
		return nil
	}
	pkg := strings.TrimPrefix(rawURL, "oci://")
	tagNode := mappingNode(refNode, "tag")
	semverNode := mappingNode(refNode, "semver")
	digestNode := mappingNode(refNode, "digest")

	primaryNode := tagNode
	depType := "oci-repository-tag"
	if primaryNode == nil {
		primaryNode = semverNode
		depType = "oci-repository-semver"
	}
	if primaryNode == nil {
		primaryNode = digestNode
		depType = "oci-repository-digest"
	}
	if primaryNode == nil || strings.TrimSpace(primaryNode.Value) == "" {
		return nil
	}

	rawVal := strings.TrimSpace(primaryNode.Value)
	curVer := rawVal
	curDigest := ""
	var digestSpan *Span

	if strings.Contains(rawVal, "@sha256:") {
		tagPart, digPart, _ := strings.Cut(rawVal, "@")
		curVer = tagPart
		curDigest = digPart
		if sp, ok := li.findTokenSpan(primaryNode.Line, primaryNode.Column, digPart); ok {
			digestSpan = &sp
		}
	} else if digestNode != nil && digestNode != primaryNode && strings.TrimSpace(digestNode.Value) != "" {
		curDigest = strings.TrimSpace(digestNode.Value)
		if sp, ok := li.findTokenSpan(digestNode.Line, digestNode.Column, curDigest); ok {
			digestSpan = &sp
		}
	}

	verSpan, ok := li.findTokenSpan(primaryNode.Line, primaryNode.Column, curVer)
	if !ok {
		return nil
	}
	return []Dependency{{
		File:            rel,
		Line:            primaryNode.Line,
		VersionSpan:     verSpan,
		DigestSpan:      digestSpan,
		Manager:         faberv1beta1.DependencyManagerFluxOCI,
		Datasource:      "oci",
		PackageName:     pkg,
		RegistryURL:     rawURL,
		CurrentValue:    curVer,
		CurrentDigest:   curDigest,
		Versioning:      "semver",
		DepType:         depType,
		WorkloadName:    releaseLabel(ns, name, rel),
		SharedSourceRef: sharedSourceKey("OCIRepository", ns, name),
		DeployedEnvKeys: envKeys,
	}}
}

func extractFluxHelmRelease(rel string, li *lineIndex, ns, name string, spec *yaml.Node, idx *repoIndex, envKeys []string) []Dependency {
	chartSpec := mappingNode(mappingNode(spec, "chart"), "spec")
	if chartSpec == nil {
		return nil
	}
	chartName := mappingString(chartSpec, "chart")
	verNode := mappingNode(chartSpec, "version")
	if chartName == "" || verNode == nil || strings.TrimSpace(verNode.Value) == "" {
		return nil
	}
	srcRef := mappingNode(chartSpec, "sourceRef")
	srcKind := mappingString(srcRef, "kind")
	if srcKind == "" {
		srcKind = "HelmRepository"
	}
	srcName := mappingString(srcRef, "name")
	srcNS := mappingString(srcRef, "namespace")
	if srcNS == "" {
		srcNS = ns
	}

	regURL := ""
	datasource := "helm"
	pkgName := chartName
	if info, ok := idx.lookupSource(srcKind, srcNS, srcName); ok {
		regURL = info.URL
		if strings.HasPrefix(strings.ToLower(regURL), "oci://") {
			datasource = "oci"
			base := strings.TrimRight(strings.TrimPrefix(regURL, "oci://"), "/")
			if strings.HasSuffix(base, "/"+chartName) {
				pkgName = base
			} else {
				pkgName = base + "/" + chartName
			}
		}
	}

	verVal := strings.TrimSpace(verNode.Value)
	verSpan, ok := li.findTokenSpan(verNode.Line, verNode.Column, verVal)
	if !ok {
		return nil
	}

	return []Dependency{{
		File:            rel,
		Line:            verNode.Line,
		VersionSpan:     verSpan,
		Manager:         faberv1beta1.DependencyManagerFluxHelm,
		Datasource:      datasource,
		PackageName:     pkgName,
		RegistryURL:     regURL,
		CurrentValue:    verVal,
		Versioning:      "semver",
		DepType:         "helm-release",
		WorkloadName:    releaseLabel(ns, name, rel),
		SharedSourceRef: sharedSourceKey(srcKind, srcNS, srcName),
		DeployedEnvKeys: envKeys,
		Metadata: map[string]string{
			"helmChartName": chartName,
			"sourceKind":    srcKind,
			"sourceName":    srcName,
		},
	}}
}

func extractHelmChartYAML(rel string, li *lineIndex, root *yaml.Node) []Dependency {
	chartName := mappingString(root, "name")
	var sources []string
	if srcNode := mappingNode(root, "sources"); srcNode != nil && srcNode.Kind == yaml.SequenceNode {
		for _, item := range srcNode.Content {
			if s := strings.TrimSpace(item.Value); s != "" {
				sources = append(sources, s)
			}
		}
	}

	var out []Dependency
	if depsNode := mappingNode(root, "dependencies"); depsNode != nil && depsNode.Kind == yaml.SequenceNode {
		for _, item := range depsNode.Content {
			if item.Kind != yaml.MappingNode {
				continue
			}
			depName := mappingString(item, "name")
			repoURL := mappingString(item, "repository")
			verNode := mappingNode(item, "version")
			if depName == "" || verNode == nil || strings.TrimSpace(verNode.Value) == "" {
				continue
			}
			verVal := strings.TrimSpace(verNode.Value)
			verSpan, ok := li.findTokenSpan(verNode.Line, verNode.Column, verVal)
			if !ok {
				continue
			}
			ds := "helm"
			pkg := depName
			if strings.HasPrefix(strings.ToLower(repoURL), "oci://") {
				ds = "oci"
				pkg = strings.TrimRight(strings.TrimPrefix(repoURL, "oci://"), "/") + "/" + depName
			}
			out = append(out, Dependency{
				File:         rel,
				Line:         verNode.Line,
				VersionSpan:  verSpan,
				Manager:      faberv1beta1.DependencyManagerHelmChart,
				Datasource:   ds,
				PackageName:  pkg,
				RegistryURL:  repoURL,
				CurrentValue: verVal,
				Versioning:   "semver",
				DepType:      "helm-chart-dependency",
				WorkloadName: chartName,
				ChartSources: sources,
			})
		}
	}
	return out
}

func extractHelmValuesImages(rel string, li *lineIndex, values *yaml.Node, workload string, envKeys []string) []Dependency {
	var out []Dependency
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.MappingNode:
			repoNode := mappingNode(n, "repository")
			tagNode := mappingNode(n, "tag")
			digestNode := mappingNode(n, "digest")
			if repoNode != nil && repoNode.Kind == yaml.ScalarNode && strings.TrimSpace(repoNode.Value) != "" && (tagNode != nil || digestNode != nil) {
				if dep, ok := buildStructuredImageDep(rel, li, repoNode, tagNode, digestNode, workload, envKeys); ok {
					out = append(out, dep)
				}
			}
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i].Value
				v := n.Content[i+1]
				if k == "image" && v.Kind == yaml.ScalarNode {
					if dep, ok := buildInlineImageDep(rel, li, v, faberv1beta1.DependencyManagerK8sImage, "helm-values-image", workload, envKeys); ok {
						out = append(out, dep)
					}
					continue
				}
				walk(v)
			}
		case yaml.SequenceNode:
			for _, item := range n.Content {
				walk(item)
			}
		}
	}
	walk(values)
	return out
}

func buildStructuredImageDep(rel string, li *lineIndex, repoNode, tagNode, digestNode *yaml.Node, workload string, envKeys []string) (Dependency, bool) {
	repo := strings.TrimSpace(repoNode.Value)
	if repo == "" || strings.Contains(repo, "{{") {
		return Dependency{}, false
	}

	var curTag, curDigest string
	var primaryNode *yaml.Node
	var digestSpan *Span

	if tagNode != nil && tagNode.Kind == yaml.ScalarNode && strings.TrimSpace(tagNode.Value) != "" {
		rawTag := strings.TrimSpace(tagNode.Value)
		if strings.Contains(rawTag, "{{") {
			return Dependency{}, false
		}
		primaryNode = tagNode
		if strings.Contains(rawTag, "@sha256:") {
			curTag, curDigest, _ = strings.Cut(rawTag, "@")
			if sp, ok := li.findTokenSpan(tagNode.Line, tagNode.Column, curDigest); ok {
				digestSpan = &sp
			}
		} else {
			curTag = rawTag
		}
	}

	if digestNode != nil && digestNode.Kind == yaml.ScalarNode && strings.TrimSpace(digestNode.Value) != "" {
		rawDig := strings.TrimSpace(digestNode.Value)
		if !strings.Contains(rawDig, "{{") {
			curDigest = rawDig
			if sp, ok := li.findTokenSpan(digestNode.Line, digestNode.Column, curDigest); ok {
				digestSpan = &sp
			}
			if primaryNode == nil {
				primaryNode = digestNode
				curTag = curDigest
			}
		}
	}

	if primaryNode == nil || curTag == "" {
		return Dependency{}, false
	}
	verSpan, ok := li.findTokenSpan(primaryNode.Line, primaryNode.Column, curTag)
	if !ok {
		return Dependency{}, false
	}
	return Dependency{
		File:            rel,
		Line:            primaryNode.Line,
		VersionSpan:     verSpan,
		DigestSpan:      digestSpan,
		Manager:         faberv1beta1.DependencyManagerK8sImage,
		Datasource:      "docker",
		PackageName:     repo,
		CurrentValue:    curTag,
		CurrentDigest:   curDigest,
		Versioning:      "docker",
		DepType:         "container-image",
		WorkloadName:    workload,
		DeployedEnvKeys: envKeys,
	}, true
}

func isWorkloadKind(kind string) bool {
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet", "CronJob", "Job", "Pod", "ReplicaSet":
		return true
	default:
		return false
	}
}

func extractK8sWorkloadImages(
	rel string,
	li *lineIndex,
	kind, workload string,
	spec *yaml.Node,
	envKeys []string,
	enabled map[faberv1beta1.DependencyManager]bool,
) []Dependency {
	var podSpec *yaml.Node
	switch kind {
	case "Pod":
		podSpec = spec
	case "CronJob":
		podSpec = mappingNode(mappingNode(mappingNode(spec, "jobTemplate"), "spec"), "template")
		podSpec = mappingNode(podSpec, "spec")
	default:
		podSpec = mappingNode(mappingNode(spec, "template"), "spec")
	}
	if podSpec == nil {
		return nil
	}

	var out []Dependency
	for _, listKey := range []string{"containers", "initContainers", "ephemeralContainers"} {
		listNode := mappingNode(podSpec, listKey)
		if listNode == nil || listNode.Kind != yaml.SequenceNode {
			continue
		}
		for _, ctr := range listNode.Content {
			imgNode := mappingNode(ctr, "image")
			if imgNode == nil || imgNode.Kind != yaml.ScalarNode {
				continue
			}
			mgr := faberv1beta1.DependencyManagerK8sImage
			ds := "docker"
			if isTalosOrK8sSystemImage(imgNode.Value) && enabled[faberv1beta1.DependencyManagerTalos] {
				mgr = faberv1beta1.DependencyManagerTalos
				if strings.Contains(imgNode.Value, "factory.talos.dev/") || strings.Contains(imgNode.Value, "siderolabs/installer") {
					ds = "talos-factory"
				}
			}
			if !enabled[mgr] {
				continue
			}
			if dep, ok := buildInlineImageDep(rel, li, imgNode, mgr, "k8s-workload-image", workload, envKeys); ok {
				dep.Datasource = ds
				out = append(out, dep)
			}
		}
	}
	return out
}

func buildInlineImageDep(
	rel string,
	li *lineIndex,
	node *yaml.Node,
	manager faberv1beta1.DependencyManager,
	depType, workload string,
	envKeys []string,
) (Dependency, bool) {
	raw := strings.TrimSpace(node.Value)
	if raw == "" || strings.Contains(raw, "{{") || strings.Contains(raw, "$") {
		return Dependency{}, false
	}
	repo, tag, digest, ok := splitContainerImageRef(raw)
	if !ok || (tag == "" && digest == "") {
		return Dependency{}, false
	}
	primary := tag
	if primary == "" {
		primary = digest
	}
	verSpan, ok := li.findTokenSpan(node.Line, node.Column, primary)
	if !ok {
		return Dependency{}, false
	}
	var digestSpan *Span
	if digest != "" {
		if sp, spOK := li.findTokenSpan(node.Line, node.Column, digest); spOK {
			digestSpan = &sp
		}
	}
	return Dependency{
		File:            rel,
		Line:            node.Line,
		VersionSpan:     verSpan,
		DigestSpan:      digestSpan,
		Manager:         manager,
		Datasource:      "docker",
		PackageName:     repo,
		CurrentValue:    primary,
		CurrentDigest:   digest,
		Versioning:      "docker",
		DepType:         depType,
		WorkloadName:    workload,
		DeployedEnvKeys: envKeys,
	}, true
}

// splitContainerImageRef splits "registry:port/org/app:tag@sha256:abc" into repo, tag, digest.
func splitContainerImageRef(raw string) (repo, tag, digest string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\n\r") {
		return "", "", "", false
	}
	if before, after, hasDig := strings.Cut(s, "@"); hasDig {
		s = before
		digest = after
	}
	lastSlash := strings.LastIndex(s, "/")
	lastColon := strings.LastIndex(s, ":")
	if lastColon > lastSlash {
		repo = s[:lastColon]
		tag = s[lastColon+1:]
	} else {
		repo = s
	}
	if repo == "" {
		return "", "", "", false
	}
	return repo, tag, digest, true
}

func extractGrafanaDashboardCRD(rel string, li *lineIndex, workload string, spec *yaml.Node) []Dependency {
	gcom := mappingNode(spec, "grafanaCom")
	if gcom == nil {
		return nil
	}
	id := mappingString(gcom, "id")
	revNode := mappingNode(gcom, "revision")
	if id == "" || revNode == nil || strings.TrimSpace(revNode.Value) == "" {
		return nil
	}
	revVal := strings.TrimSpace(revNode.Value)
	verSpan, ok := li.findTokenSpan(revNode.Line, revNode.Column, revVal)
	if !ok {
		return nil
	}
	return []Dependency{{
		File:         rel,
		Line:         revNode.Line,
		VersionSpan:  verSpan,
		Manager:      faberv1beta1.DependencyManagerGrafanaDashboard,
		Datasource:   "grafana-dashboards",
		PackageName:  id,
		CurrentValue: revVal,
		Versioning:   "integer",
		DepType:      "grafana-dashboard-crd",
		WorkloadName: workload,
	}}
}

func extractHelmValuesGrafanaDashboards(rel string, li *lineIndex, values *yaml.Node, workload string) []Dependency {
	var out []Dependency
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.MappingNode:
			gnetNode := mappingNode(n, "gnetId")
			revNode := mappingNode(n, "revision")
			if gnetNode != nil && revNode != nil && strings.TrimSpace(gnetNode.Value) != "" && strings.TrimSpace(revNode.Value) != "" {
				revVal := strings.TrimSpace(revNode.Value)
				if verSpan, ok := li.findTokenSpan(revNode.Line, revNode.Column, revVal); ok {
					out = append(out, Dependency{
						File:         rel,
						Line:         revNode.Line,
						VersionSpan:  verSpan,
						Manager:      faberv1beta1.DependencyManagerGrafanaDashboard,
						Datasource:   "grafana-dashboards",
						PackageName:  strings.TrimSpace(gnetNode.Value),
						CurrentValue: revVal,
						Versioning:   "integer",
						DepType:      "grafana-dashboard-values",
						WorkloadName: workload,
					})
				}
			}
			for i := 1; i < len(n.Content); i += 2 {
				walk(n.Content[i])
			}
		case yaml.SequenceNode:
			for _, item := range n.Content {
				walk(item)
			}
		}
	}
	walk(values)
	return out
}

func isTalosConfigYAML(rel string) bool {
	base := strings.ToLower(filepath.Base(rel))
	return base == "talconfig.yaml" || base == "talconfig.yml" || base == "talenv.yaml" || base == "talenv.yml" ||
		strings.Contains(strings.ToLower(rel), "talos")
}

func isTalosOrK8sSystemImage(img string) bool {
	lower := strings.ToLower(img)
	return strings.Contains(lower, "factory.talos.dev/") ||
		strings.Contains(lower, "siderolabs/installer") ||
		strings.Contains(lower, "registry.k8s.io/kube-")
}

func extractTalosConfigYAML(rel string, li *lineIndex, root *yaml.Node) []Dependency {
	var out []Dependency
	if node := mappingNode(root, "talosVersion"); node != nil && node.Kind == yaml.ScalarNode && strings.TrimSpace(node.Value) != "" {
		val := strings.TrimSpace(node.Value)
		if sp, ok := li.findTokenSpan(node.Line, node.Column, val); ok {
			out = append(out, Dependency{
				File:         rel,
				Line:         node.Line,
				VersionSpan:  sp,
				Manager:      faberv1beta1.DependencyManagerTalos,
				Datasource:   "talos-factory",
				PackageName:  "siderolabs/talos",
				CurrentValue: val,
				Versioning:   "semver",
				DepType:      "talos-version",
			})
		}
	}
	if node := mappingNode(root, "kubernetesVersion"); node != nil && node.Kind == yaml.ScalarNode && strings.TrimSpace(node.Value) != "" {
		val := strings.TrimSpace(node.Value)
		if sp, ok := li.findTokenSpan(node.Line, node.Column, val); ok {
			out = append(out, Dependency{
				File:         rel,
				Line:         node.Line,
				VersionSpan:  sp,
				Manager:      faberv1beta1.DependencyManagerTalos,
				Datasource:   "github-releases",
				PackageName:  "kubernetes/kubernetes",
				CurrentValue: val,
				Versioning:   "semver",
				DepType:      "kubernetes-version",
			})
		}
	}
	// Also scan talosImageURL or installer image fields anywhere in Talos YAML.
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				v := n.Content[i+1]
				if v.Kind == yaml.ScalarNode && isTalosOrK8sSystemImage(v.Value) {
					if dep, ok := buildInlineImageDep(rel, li, v, faberv1beta1.DependencyManagerTalos, "talos-installer-image", "", nil); ok {
						if strings.Contains(v.Value, "factory.talos.dev/") || strings.Contains(v.Value, "siderolabs/installer") {
							dep.Datasource = "talos-factory"
						}
						out = append(out, dep)
					}
					continue
				}
				walk(v)
			}
		case yaml.SequenceNode:
			for _, item := range n.Content {
				walk(item)
			}
		}
	}
	walk(root)
	return out
}

var cliFlagRe = regexp.MustCompile(`^--?([A-Za-z][A-Za-z0-9_.-]{1,63})`)

// collectEnvKeysFromNode extracts environment variable names and CLI flag names from
// Kubernetes workloads and Flux HelmRelease values so upstream diff analysis can
// cross-reference breaking config changes against actually deployed keys.
func collectEnvKeysFromNode(root *yaml.Node) []string {
	var keys []string
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i].Value
				v := n.Content[i+1]
				switch k {
				case "env":
					switch v.Kind {
					case yaml.MappingNode:
						for j := 0; j+1 < len(v.Content); j += 2 {
							keys = append(keys, v.Content[j].Value)
						}
					case yaml.SequenceNode:
						for _, item := range v.Content {
							if name := mappingString(item, "name"); name != "" {
								keys = append(keys, name)
							}
						}
					}
				case "args":
					if v.Kind == yaml.SequenceNode {
						for _, item := range v.Content {
							if m := cliFlagRe.FindStringSubmatch(strings.TrimSpace(item.Value)); len(m) > 1 {
								keys = append(keys, "--"+m[1])
							}
						}
					}
				default:
					walk(v)
				}
			}
		case yaml.SequenceNode:
			for _, item := range n.Content {
				walk(item)
			}
		}
	}
	walk(root)
	return keys
}

func decodeYAMLDocs(data []byte) []*yaml.Node {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []*yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			break
		}
		if doc.Kind == 0 {
			continue
		}
		docs = append(docs, &doc)
	}
	return docs
}

func docMapping(doc *yaml.Node) *yaml.Node {
	if doc == nil {
		return nil
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		if doc.Content[0].Kind == yaml.MappingNode {
			return doc.Content[0]
		}
		return nil
	}
	if doc.Kind == yaml.MappingNode {
		return doc
	}
	return nil
}

func mappingNode(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func mappingString(m *yaml.Node, key string) string {
	n := mappingNode(m, key)
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return strings.TrimSpace(n.Value)
}
