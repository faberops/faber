package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/k8stool"
)

type staticLogFetcher struct {
	logs map[string]string
}

func (f *staticLogFetcher) GetPodLogs(_ context.Context, namespace, podName string, opts *corev1.PodLogOptions) (string, error) {
	if opts != nil && strings.TrimSpace(opts.Container) != "" {
		if body, ok := f.logs[namespace+"/"+podName+"/"+strings.TrimSpace(opts.Container)]; ok {
			return body, nil
		}
	}
	if body, ok := f.logs[namespace+"/"+podName]; ok {
		return body, nil
	}
	return "", fmt.Errorf("mock k8s: logs not found for %s/%s", namespace, podName)
}

type mockK8sEnv struct {
	toolkit   *k8stool.Toolkit
	k8sReader client.Reader
}

func buildMockK8sEnv(scopes []faberv1alpha1.K8sToolScope, spec *MockK8sSpec) (*mockK8sEnv, error) {
	dynScheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(dynScheme); err != nil {
		return nil, fmt.Errorf("eval: init k8s scheme: %w", err)
	}
	if err := faberv1alpha1.AddToScheme(dynScheme); err != nil {
		return nil, fmt.Errorf("eval: add faber scheme: %w", err)
	}

	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "pods"}:                                      "PodList",
		{Group: "", Version: "v1", Resource: "events"}:                                    "EventList",
		{Group: "", Version: "v1", Resource: "configmaps"}:                                "ConfigMapList",
		{Group: "", Version: "v1", Resource: "services"}:                                  "ServiceList",
		{Group: "", Version: "v1", Resource: "nodes"}:                                     "NodeList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:                           "DeploymentList",
		{Group: "apps", Version: "v1", Resource: "statefulsets"}:                          "StatefulSetList",
		{Group: "apps", Version: "v1", Resource: "daemonsets"}:                            "DaemonSetList",
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}: "KustomizationList",
		{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}:        "HelmReleaseList",
		{Group: "external-secrets.io", Version: "v1", Resource: "externalsecrets"}:        "ExternalSecretList",
		{Group: "external-secrets.io", Version: "v1beta1", Resource: "externalsecrets"}:   "ExternalSecretList",
		{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}:               "CertificateList",
		{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}:             "ApplicationList",
		{Group: "argoproj.io", Version: "v1alpha1", Resource: "applicationsets"}:          "ApplicationSetList",
	}

	var (
		dynObjects  []runtime.Object
		coreObjects []runtime.Object
		ctrlObjects []client.Object
	)

	if spec != nil {
		for idx, rawObj := range spec.Objects {
			rawJSON, err := json.Marshal(rawObj)
			if err != nil {
				return nil, fmt.Errorf("eval: marshal mockK8s.objects[%d]: %w", idx, err)
			}
			var u unstructured.Unstructured
			if err := u.UnmarshalJSON(rawJSON); err != nil {
				return nil, fmt.Errorf("eval: decode mockK8s.objects[%d]: %w", idx, err)
			}
			gvk := u.GroupVersionKind()
			if gvk.Kind != "" {
				pluralGVR, _ := meta.UnsafeGuessKindToResource(gvk)
				if _, exists := gvrToListKind[pluralGVR]; !exists {
					gvrToListKind[pluralGVR] = gvk.Kind + "List"
				}
			}
			dynObjects = append(dynObjects, &u)

			if gvk.Group == "" && gvk.Version == "v1" && gvk.Kind == "Event" {
				var ev corev1.Event
				if err := json.Unmarshal(rawJSON, &ev); err != nil {
					return nil, fmt.Errorf("eval: decode mock Event object[%d]: %w", idx, err)
				}
				coreObjects = append(coreObjects, &ev)
			}
			if gvk.Group == "" && gvk.Version == "v1" && gvk.Kind == "ConfigMap" {
				var cm corev1.ConfigMap
				if err := json.Unmarshal(rawJSON, &cm); err != nil {
					return nil, fmt.Errorf("eval: decode mock ConfigMap object[%d]: %w", idx, err)
				}
				ctrlObjects = append(ctrlObjects, &cm)
			}
		}
	}

	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(dynScheme, gvrToListKind, dynObjects...)
	clientset := k8sfake.NewClientset(coreObjects...)
	ctrlClient := ctrlfake.NewClientBuilder().WithScheme(dynScheme).WithObjects(ctrlObjects...).Build()

	var logFetcher k8stool.LogFetcher
	if spec != nil && len(spec.PodLogs) > 0 {
		copied := make(map[string]string, len(spec.PodLogs))
		for k, v := range spec.PodLogs {
			copied[k] = v
		}
		logFetcher = &staticLogFetcher{logs: copied}
	}

	var tk *k8stool.Toolkit
	if len(scopes) > 0 {
		var err error
		tk, err = k8stool.NewToolkit(k8stool.Config{
			Scopes:        convertK8sScopes(scopes),
			DynamicClient: dynClient,
			Clientset:     clientset,
			LogFetcher:    logFetcher,
		})
		if err != nil {
			return nil, fmt.Errorf("eval: init k8stool: %w", err)
		}
	}

	return &mockK8sEnv{
		toolkit:   tk,
		k8sReader: ctrlClient,
	}, nil
}

func convertK8sScopes(in []faberv1alpha1.K8sToolScope) []k8stool.Scope {
	out := make([]k8stool.Scope, 0, len(in))
	for _, s := range in {
		verbs := make([]k8stool.ReadVerb, 0, len(s.Verbs))
		for _, v := range s.Verbs {
			verbs = append(verbs, k8stool.ReadVerb(v))
		}
		out = append(out, k8stool.Scope{
			APIGroups:  append([]string(nil), s.APIGroups...),
			Resources:  append([]string(nil), s.Resources...),
			Namespaces: append([]string(nil), s.Namespaces...),
			Verbs:      verbs,
		})
	}
	return out
}
