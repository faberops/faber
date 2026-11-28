package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/sandbox"
	"github.com/janpuc/faber/internal/observability"
)

type parsedYAMLDoc struct {
	kind       string
	name       string
	namespace  string
	labels     map[string]string
	podLabels  map[string]string
	containers []string
	memory     map[string]string // canonical key -> raw K8s quantity string
}

func checkProtectedPods(changes []sandbox.FileChange, selectors []faberv1alpha1.ProtectedPodSelector) []Violation {
	var violations []Violation

	activeSelectors := make([]faberv1alpha1.ProtectedPodSelector, 0, len(selectors))
	for _, sel := range selectors {
		if sel.ForbidMemoryReduction != nil && !*sel.ForbidMemoryReduction {
			continue
		}
		activeSelectors = append(activeSelectors, sel)
	}
	if len(activeSelectors) == 0 {
		return nil
	}

	for _, ch := range changes {
		if !isYAMLPath(ch.Path) || len(ch.OldContent) == 0 {
			continue
		}
		oldDocs := parseYAMLDocs(ch.OldContent)
		if len(oldDocs) == 0 {
			continue
		}
		var newDocs []parsedYAMLDoc
		if !ch.IsDeleted && len(ch.Content) > 0 {
			newDocs = parseYAMLDocs(ch.Content)
		}

		for idx, oldDoc := range oldDocs {
			matchedSel := matchProtectedSelector(ch.Path, oldDoc, activeSelectors)
			if matchedSel == nil {
				continue
			}
			if len(oldDoc.memory) == 0 {
				continue
			}

			newDoc, found := findCorrespondingDoc(oldDoc, idx, newDocs)
			if !found {
				violations = append(violations, Violation{
					Reason:  observability.DenialReasonGPUPodProtected,
					Path:    ch.Path,
					Message: fmt.Sprintf("protected workload %q (%s) manifest removed", docLabel(oldDoc), matchedSel.Name),
				})
				continue
			}

			memKeys := make([]string, 0, len(oldDoc.memory))
			for k := range oldDoc.memory {
				memKeys = append(memKeys, k)
			}
			sort.Strings(memKeys)

			for _, mk := range memKeys {
				oldRaw := oldDoc.memory[mk]
				oldQty, err := resource.ParseQuantity(oldRaw)
				if err != nil {
					continue
				}
				newRaw, exists := newDoc.memory[mk]
				if !exists || strings.TrimSpace(newRaw) == "" {
					violations = append(violations, Violation{
						Reason:  observability.DenialReasonGPUPodProtected,
						Path:    ch.Path,
						Message: fmt.Sprintf("removed memory setting %s (was %s) on protected workload %q (%s)", mk, oldRaw, docLabel(oldDoc), matchedSel.Name),
					})
					continue
				}
				newQty, err := resource.ParseQuantity(newRaw)
				if err != nil {
					violations = append(violations, Violation{
						Reason:  observability.DenialReasonGPUPodProtected,
						Path:    ch.Path,
						Message: fmt.Sprintf("invalid memory quantity %q for %s on protected workload %q (%s)", newRaw, mk, docLabel(oldDoc), matchedSel.Name),
					})
					continue
				}
				if newQty.Cmp(oldQty) < 0 {
					violations = append(violations, Violation{
						Reason:  observability.DenialReasonGPUPodProtected,
						Path:    ch.Path,
						Message: fmt.Sprintf("reduced memory %s from %s to %s on protected workload %q (%s)", mk, oldRaw, newRaw, docLabel(oldDoc), matchedSel.Name),
					})
				}
			}
		}
	}

	return violations
}

func matchProtectedSelector(filePath string, doc parsedYAMLDoc, selectors []faberv1alpha1.ProtectedPodSelector) *faberv1alpha1.ProtectedPodSelector {
	pathSegments := strings.Split(strings.ToLower(filePath), "/")
	for i := range selectors {
		sel := &selectors[i]

		// Namespace filter applies when configured and document namespace is known.
		if len(sel.Namespaces) > 0 && doc.namespace != "" && !containsFold(sel.Namespaces, doc.namespace) {
			continue
		}

		if len(sel.PathPatterns) > 0 {
			if ok, _ := matchesAnyGlob(sel.PathPatterns, filePath); ok {
				return sel
			}
		}

		if len(sel.WorkloadNames) > 0 {
			if containsFold(sel.WorkloadNames, doc.name) {
				return sel
			}
			for _, cname := range doc.containers {
				if containsFold(sel.WorkloadNames, cname) {
					return sel
				}
			}
			for _, seg := range pathSegments {
				if containsFold(sel.WorkloadNames, seg) {
					return sel
				}
			}
		}

		if sel.LabelSelector != nil {
			selector, err := metav1.LabelSelectorAsSelector(sel.LabelSelector)
			if err == nil {
				if len(doc.labels) > 0 && selector.Matches(labels.Set(doc.labels)) {
					return sel
				}
				if len(doc.podLabels) > 0 && selector.Matches(labels.Set(doc.podLabels)) {
					return sel
				}
			}
		}
	}
	return nil
}

func findCorrespondingDoc(oldDoc parsedYAMLDoc, idx int, newDocs []parsedYAMLDoc) (parsedYAMLDoc, bool) {
	if oldDoc.name != "" {
		for _, nd := range newDocs {
			if nd.kind == oldDoc.kind && nd.name == oldDoc.name && nd.namespace == oldDoc.namespace {
				return nd, true
			}
		}
	}
	if idx < len(newDocs) {
		return newDocs[idx], true
	}
	return parsedYAMLDoc{}, false
}

func parseYAMLDocs(raw []byte) []parsedYAMLDoc {
	var docs []parsedYAMLDoc
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			break
		}
		if len(m) == 0 {
			continue
		}
		doc := parsedYAMLDoc{
			kind:      asString(m["kind"]),
			labels:    map[string]string{},
			podLabels: map[string]string{},
			memory:    map[string]string{},
		}
		if metaMap, ok := m["metadata"].(map[string]any); ok {
			doc.name = asString(metaMap["name"])
			doc.namespace = asString(metaMap["namespace"])
			doc.labels = toStringMap(metaMap["labels"])
		}
		if specMap, ok := m["spec"].(map[string]any); ok {
			if tmpl, ok := specMap["template"].(map[string]any); ok {
				if tmeta, ok := tmpl["metadata"].(map[string]any); ok {
					doc.podLabels = toStringMap(tmeta["labels"])
				}
			}
		}
		collectMemoryAndNames(m, "", &doc)
		docs = append(docs, doc)
	}
	return docs
}

// collectMemoryAndNames recursively walks standard Kubernetes workload specs
// (containers/initContainers) and Flux HelmRelease values (including bjw-s
// app-template controllers.*.containers.*.resources) to extract every
// requests.memory and limits.memory quantity keyed by stable path.
func collectMemoryAndNames(node any, prefix string, doc *parsedYAMLDoc) {
	switch v := node.(type) {
	case map[string]any:
		// Record container or controller names when under containers/controllers maps.
		if resMap, ok := v["resources"].(map[string]any); ok {
			extractResourceMemory(resMap, joinPath(prefix, "resources"), doc.memory)
		}
		for k, val := range v {
			if k == "resources" {
				continue
			}
			nextPrefix := joinPath(prefix, k)
			if k == "controllers" || k == "containers" {
				if subMap, ok := val.(map[string]any); ok {
					for subName := range subMap {
						doc.containers = append(doc.containers, subName)
					}
				}
			}
			collectMemoryAndNames(val, nextPrefix, doc)
		}
	case []any:
		for i, item := range v {
			elemKey := fmt.Sprintf("[%d]", i)
			if itemMap, ok := item.(map[string]any); ok {
				if name := asString(itemMap["name"]); name != "" {
					doc.containers = append(doc.containers, name)
					elemKey = "[" + name + "]"
				}
			}
			collectMemoryAndNames(item, prefix+elemKey, doc)
		}
	}
}

func extractResourceMemory(resMap map[string]any, prefix string, out map[string]string) {
	for _, field := range []string{"requests", "limits"} {
		sub, ok := resMap[field].(map[string]any)
		if !ok {
			continue
		}
		if mem, ok := sub["memory"]; ok {
			s := strings.TrimSpace(fmt.Sprint(mem))
			if s != "" && s != "<nil>" {
				out[prefix+"."+field+".memory"] = s
			}
		}
	}
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func docLabel(d parsedYAMLDoc) string {
	if d.name != "" {
		return d.name
	}
	if d.kind != "" {
		return d.kind
	}
	return "workload"
}

func asString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func toStringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		out[k] = fmt.Sprint(val)
	}
	return out
}

func containsFold(list []string, target string) bool {
	if target == "" {
		return false
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), target) {
			return true
		}
	}
	return false
}
