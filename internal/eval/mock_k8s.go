package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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

type allowAllEvalRBACChecker struct{}

func (allowAllEvalRBACChecker) Check(context.Context, string, string, string, string) (bool, error) {
	return true, nil
}

type mockK8sEnv struct {
	toolkit   *k8stool.Toolkit
	k8sReader client.Reader
	k8sClient client.Client
	dynClient dynamic.Interface
	clientset kubernetes.Interface
}

func buildMockK8sEnv(scopes []k8stool.Scope, spec *MockK8sSpec) (*mockK8sEnv, error) {
	dynScheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(dynScheme); err != nil {
		return nil, fmt.Errorf("eval: init k8s scheme: %w", err)
	}
	if err := faberv1beta1.AddToScheme(dynScheme); err != nil {
		return nil, fmt.Errorf("eval: add faber scheme: %w", err)
	}

	gvrToListKind := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "pods"}:                                                        "PodList",
		{Group: "", Version: "v1", Resource: "events"}:                                                      "EventList",
		{Group: "", Version: "v1", Resource: "configmaps"}:                                                  "ConfigMapList",
		{Group: "", Version: "v1", Resource: "services"}:                                                    "ServiceList",
		{Group: "", Version: "v1", Resource: "serviceaccounts"}:                                             "ServiceAccountList",
		{Group: "", Version: "v1", Resource: "namespaces"}:                                                  "NamespaceList",
		{Group: "", Version: "v1", Resource: "nodes"}:                                                       "NodeList",
		{Group: "", Version: "v1", Resource: "persistentvolumeclaims"}:                                      "PersistentVolumeClaimList",
		{Group: "", Version: "v1", Resource: "resourcequotas"}:                                              "ResourceQuotaList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:                                             "DeploymentList",
		{Group: "apps", Version: "v1", Resource: "statefulsets"}:                                            "StatefulSetList",
		{Group: "apps", Version: "v1", Resource: "daemonsets"}:                                              "DaemonSetList",
		{Group: "apps", Version: "v1", Resource: "replicasets"}:                                             "ReplicaSetList",
		{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}:                                  "PodDisruptionBudgetList",
		{Group: "node.k8s.io", Version: "v1", Resource: "runtimeclasses"}:                                   "RuntimeClassList",
		{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}:                            "NetworkPolicyList",
		{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}:                                  "IngressList",
		{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}:                         "HorizontalPodAutoscalerList",
		{Group: "autoscaling.k8s.io", Version: "v1", Resource: "verticalpodautoscalers"}:                    "VerticalPodAutoscalerList",
		{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingwebhookconfigurations"}: "ValidatingWebhookConfigurationList",
		{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "mutatingwebhookconfigurations"}:   "MutatingWebhookConfigurationList",
		{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gateways"}:                           "GatewayList",
		{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "gatewayclasses"}:                     "GatewayClassList",
		{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"}:                         "HTTPRouteList",
		{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "tlsroutes"}:                          "TLSRouteList",
		{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "backendtlspolicies"}:                 "BackendTLSPolicyList",
		{Group: "gateway.envoyproxy.io", Version: "v1alpha1", Resource: "clienttrafficpolicies"}:            "ClientTrafficPolicyList",
		{Group: "gateway.envoyproxy.io", Version: "v1alpha1", Resource: "envoyproxies"}:                     "EnvoyProxyList",
		{Group: "networking.gke.io", Version: "v1", Resource: "gcpgatewaypolicies"}:                         "GCPGatewayPolicyList",
		{Group: "networking.gke.io", Version: "v1", Resource: "gcpbackendpolicies"}:                         "GCPBackendPolicyList",
		{Group: "networking.gke.io", Version: "v1", Resource: "healthcheckpolicies"}:                        "HealthCheckPolicyList",
		{Group: "monitoring.googleapis.com", Version: "v1", Resource: "podmonitorings"}:                     "PodMonitoringList",
		{Group: "monitoring.googleapis.com", Version: "v1", Resource: "clusterpodmonitorings"}:              "ClusterPodMonitoringList",
		{Group: "storage.cnrm.cloud.google.com", Version: "v1beta1", Resource: "storagebuckets"}:            "StorageBucketList",
		{Group: "sql.cnrm.cloud.google.com", Version: "v1beta1", Resource: "sqlinstances"}:                  "SQLInstanceList",
		{Group: "pubsub.cnrm.cloud.google.com", Version: "v1beta1", Resource: "pubsubtopics"}:               "PubSubTopicList",
		{Group: "iam.cnrm.cloud.google.com", Version: "v1beta1", Resource: "iampolicymembers"}:              "IAMPolicyMemberList",
		{Group: "secrets-store.csi.x-k8s.io", Version: "v1", Resource: "secretproviderclasses"}:             "SecretProviderClassList",
		{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}:                                  "ClusterList",
		{Group: "postgresql.cnpg.io", Version: "v1", Resource: "scheduledbackups"}:                          "ScheduledBackupList",
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}:                   "KustomizationList",
		{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}:                          "HelmReleaseList",
		{Group: "external-secrets.io", Version: "v1", Resource: "externalsecrets"}:                          "ExternalSecretList",
		{Group: "external-secrets.io", Version: "v1beta1", Resource: "externalsecrets"}:                     "ExternalSecretList",
		{Group: "external-secrets.io", Version: "v1beta1", Resource: "secretstores"}:                        "SecretStoreList",
		{Group: "external-secrets.io", Version: "v1beta1", Resource: "clustersecretstores"}:                 "ClusterSecretStoreList",
		{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}:                                 "CertificateList",
		{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}:                               "ApplicationList",
		{Group: "argoproj.io", Version: "v1alpha1", Resource: "applicationsets"}:                            "ApplicationSetList",
		{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}:                                "StorageClassList",
		{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}:                             "VolumeAttachmentList",
		{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}:                      "VolumeSnapshotList",
		{Group: "karpenter.sh", Version: "v1", Resource: "nodepools"}:                                       "NodePoolList",
		{Group: "karpenter.sh", Version: "v1", Resource: "nodeclaims"}:                                      "NodeClaimList",
		{Group: "karpenter.k8s.aws", Version: "v1", Resource: "ec2nodeclasses"}:                             "EC2NodeClassList",
		{Group: "elbv2.k8s.aws", Version: "v1beta1", Resource: "targetgroupbindings"}:                       "TargetGroupBindingList",
		{Group: "elbv2.k8s.aws", Version: "v1beta1", Resource: "ingressclassparams"}:                        "IngressClassParamsList",
		{Group: "crd.k8s.amazonaws.com", Version: "v1alpha1", Resource: "eniconfigs"}:                       "ENIConfigList",
		{Group: "rds.services.k8s.aws", Version: "v1alpha1", Resource: "dbinstances"}:                       "DBInstanceList",
		{Group: "s3.services.k8s.aws", Version: "v1alpha1", Resource: "buckets"}:                            "BucketList",
		{Group: "sqs.services.k8s.aws", Version: "v1alpha1", Resource: "queues"}:                            "QueueList",
		{Group: "cilium.io", Version: "v2", Resource: "ciliumnetworkpolicies"}:                              "CiliumNetworkPolicyList",
		{Group: "cilium.io", Version: "v2", Resource: "ciliumclusterwidenetworkpolicies"}:                   "CiliumClusterwideNetworkPolicyList",
		{Group: "alb.networking.azure.io", Version: "v1", Resource: "applicationloadbalancers"}:             "ApplicationLoadBalancerList",
		{Group: "alb.networking.azure.io", Version: "v1", Resource: "backendtlspolicies"}:                   "BackendTLSPolicyList",
		{Group: "dbforpostgresql.azure.com", Version: "v1api20221201", Resource: "flexibleservers"}:         "FlexibleServerList",
		{Group: "storage.azure.com", Version: "v1api20230101", Resource: "storageaccounts"}:                 "StorageAccountList",
		{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"}:                                  "ScaledObjectList",
		{Group: "keda.sh", Version: "v1alpha1", Resource: "triggerauthentications"}:                         "TriggerAuthenticationList",
		{Group: "network.alibabacloud.com", Version: "v1beta1", Resource: "podnetworkings"}:                 "PodNetworkingList",
		{Group: "alibabacloud.com", Version: "v1", Resource: "albconfigs"}:                                  "AlbConfigList",
		{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Resource: "hetznerclusters"}:         "HetznerClusterList",
		{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Resource: "hcloudmachinetemplates"}:  "HCloudMachineTemplateList",
		{Group: "configsync.gke.io", Version: "v1beta1", Resource: "rootsyncs"}:                             "RootSyncList",
		{Group: "configsync.gke.io", Version: "v1beta1", Resource: "reposyncs"}:                             "RepoSyncList",
		{Group: "gkebackup.gke.io", Version: "v1", Resource: "backupplans"}:                                 "BackupPlanList",
		{Group: "apiextensions.crossplane.io", Version: "v1", Resource: "compositions"}:                     "CompositionList",
		{Group: "pkg.crossplane.io", Version: "v1", Resource: "providers"}:                                  "ProviderList",
		{Group: "wgpolicyk8s.io", Version: "v1alpha2", Resource: "policyreports"}:                           "PolicyReportList",
		{Group: "kyverno.io", Version: "v1", Resource: "clusterpolicies"}:                                   "ClusterPolicyList",
		{Group: "security.istio.io", Version: "v1", Resource: "peerauthentications"}:                        "PeerAuthenticationList",
		{Group: "security.istio.io", Version: "v1", Resource: "authorizationpolicies"}:                      "AuthorizationPolicyList",
		{Group: "kafka.strimzi.io", Version: "v1beta2", Resource: "kafkas"}:                                 "KafkaList",
		{Group: "kafka.strimzi.io", Version: "v1beta2", Resource: "kafkatopics"}:                            "KafkaTopicList",
		{Group: "batch", Version: "v1", Resource: "jobs"}:                                                   "JobList",
		{Group: "batch", Version: "v1", Resource: "cronjobs"}:                                               "CronJobList",
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}:                              "RoleList",
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}:                       "RoleBindingList",
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}:                       "ClusterRoleList",
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}:                "ClusterRoleBindingList",
		{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors"}:                        "ServiceMonitorList",
		{Group: "monitoring.coreos.com", Version: "v1", Resource: "podmonitors"}:                            "PodMonitorList",
		{Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheusrules"}:                        "PrometheusRuleList",
		{Group: "monitoring.coreos.com", Version: "v1alpha1", Resource: "alertmanagerconfigs"}:              "AlertmanagerConfigList",
		{Group: "opentelemetry.io", Version: "v1beta1", Resource: "opentelemetrycollectors"}:                "OpenTelemetryCollectorList",
		{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}:                                   "RolloutList",
		{Group: "argoproj.io", Version: "v1alpha1", Resource: "analysistemplates"}:                          "AnalysisTemplateList",
		{Group: "velero.io", Version: "v1", Resource: "backups"}:                                            "BackupList",
		{Group: "velero.io", Version: "v1", Resource: "schedules"}:                                          "ScheduleList",
		{Group: "velero.io", Version: "v1", Resource: "backupstoragelocations"}:                             "BackupStorageLocationList",
		{Group: "pxc.percona.com", Version: "v1", Resource: "perconaxtradbclusters"}:                        "PerconaXtraDBClusterList",
		{Group: "psmdb.percona.com", Version: "v1", Resource: "perconaservermongodbs"}:                      "PerconaServerMongoDBList",
		{Group: "elasticsearch.k8s.elastic.co", Version: "v1", Resource: "elasticsearches"}:                 "ElasticsearchList",
		{Group: "clickhouse.altinity.com", Version: "v1", Resource: "clickhouseinstallations"}:              "ClickHouseInstallationList",
		{Group: "rabbitmq.com", Version: "v1beta1", Resource: "rabbitmqclusters"}:                           "RabbitmqClusterList",
		{Group: "route.openshift.io", Version: "v1", Resource: "routes"}:                                    "RouteList",
		{Group: "fleet.cattle.io", Version: "v1alpha1", Resource: "gitrepos"}:                               "GitRepoList",
		{Group: "ceph.rook.io", Version: "v1", Resource: "cephclusters"}:                                    "CephClusterList",
		{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}:                                     "VolumeList",
		{Group: "aquasecurity.github.io", Version: "v1alpha1", Resource: "vulnerabilityreports"}:            "VulnerabilityReportList",
		{Group: "aquasecurity.github.io", Version: "v1alpha1", Resource: "configauditreports"}:              "ConfigAuditReportList",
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
				coreObjects = append(coreObjects, &cm)
				ctrlObjects = append(ctrlObjects, &cm)
			}
			if gvk.Group == "" && gvk.Version == "v1" && gvk.Kind == "Pod" {
				var pod corev1.Pod
				if err := json.Unmarshal(rawJSON, &pod); err != nil {
					return nil, fmt.Errorf("eval: decode mock Pod object[%d]: %w", idx, err)
				}
				coreObjects = append(coreObjects, &pod)
			}
			if gvk.Group == "" && gvk.Version == "v1" && gvk.Kind == "Service" {
				var svc corev1.Service
				if err := json.Unmarshal(rawJSON, &svc); err != nil {
					return nil, fmt.Errorf("eval: decode mock Service object[%d]: %w", idx, err)
				}
				coreObjects = append(coreObjects, &svc)
			}
			if gvk.Group == "" && gvk.Version == "v1" && gvk.Kind == "Node" {
				var node corev1.Node
				if err := json.Unmarshal(rawJSON, &node); err != nil {
					return nil, fmt.Errorf("eval: decode mock Node object[%d]: %w", idx, err)
				}
				coreObjects = append(coreObjects, &node)
			}
			if gvk.Group == "apps" && gvk.Version == "v1" && gvk.Kind == "Deployment" {
				var dep appsv1.Deployment
				if err := json.Unmarshal(rawJSON, &dep); err != nil {
					return nil, fmt.Errorf("eval: decode mock Deployment object[%d]: %w", idx, err)
				}
				coreObjects = append(coreObjects, &dep)
			}
			if gvk.Group == "apps" && gvk.Version == "v1" && gvk.Kind == "StatefulSet" {
				var sts appsv1.StatefulSet
				if err := json.Unmarshal(rawJSON, &sts); err != nil {
					return nil, fmt.Errorf("eval: decode mock StatefulSet object[%d]: %w", idx, err)
				}
				coreObjects = append(coreObjects, &sts)
			}
			if gvk.Group == "apps" && gvk.Version == "v1" && gvk.Kind == "DaemonSet" {
				var ds appsv1.DaemonSet
				if err := json.Unmarshal(rawJSON, &ds); err != nil {
					return nil, fmt.Errorf("eval: decode mock DaemonSet object[%d]: %w", idx, err)
				}
				coreObjects = append(coreObjects, &ds)
			}
		}
	}

	rawDynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrToListKind, dynObjects...)
	dynClient := &safeDynamicClient{inner: rawDynClient, knownGVRs: gvrToListKind}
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
			Scopes:        scopes,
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
		k8sClient: ctrlClient,
		dynClient: dynClient,
		clientset: clientset,
	}, nil
}

func convertReadScopes(in []faberv1beta1.K8sReadScope, namespaces []string) []k8stool.Scope {
	out := make([]k8stool.Scope, 0, len(in))
	for _, s := range in {
		verbs := make([]k8stool.ReadVerb, 0, len(s.Verbs))
		for _, v := range s.Verbs {
			verbs = append(verbs, k8stool.ReadVerb(v))
		}
		if len(verbs) == 0 {
			verbs = []k8stool.ReadVerb{k8stool.ReadVerbGet, k8stool.ReadVerbList}
		}
		out = append(out, k8stool.Scope{
			APIGroups:  append([]string(nil), s.APIGroups...),
			Resources:  append([]string(nil), s.Resources...),
			Namespaces: append([]string(nil), namespaces...),
			Verbs:      verbs,
		})
	}
	return out
}

func convertEvalK8sScopes(in []K8sScope) []k8stool.Scope {
	out := make([]k8stool.Scope, 0, len(in))
	for _, s := range in {
		verbs := make([]k8stool.ReadVerb, 0, len(s.Verbs))
		for _, v := range s.Verbs {
			verbs = append(verbs, k8stool.ReadVerb(v))
		}
		if len(verbs) == 0 {
			verbs = []k8stool.ReadVerb{k8stool.ReadVerbGet, k8stool.ReadVerbList}
		}
		out = append(out, k8stool.Scope{
			Cluster:    s.Cluster,
			APIGroups:  append([]string(nil), s.APIGroups...),
			Resources:  append([]string(nil), s.Resources...),
			Namespaces: append([]string(nil), s.Namespaces...),
			Verbs:      verbs,
		})
	}
	return out
}

// safeDynamicClient wraps client-go's fake dynamic client so listing an
// unregistered GroupVersionResource (for example when a live LLM guesses v1
// instead of v1alpha1) returns a NotFound error instead of panicking.
type safeDynamicClient struct {
	inner     dynamic.Interface
	knownGVRs map[schema.GroupVersionResource]string
}

func (c *safeDynamicClient) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &safeNamespaceableResourceClient{
		inner:     c.inner.Resource(resource),
		gvr:       resource,
		knownGVRs: c.knownGVRs,
	}
}

type safeNamespaceableResourceClient struct {
	inner     dynamic.NamespaceableResourceInterface
	gvr       schema.GroupVersionResource
	knownGVRs map[schema.GroupVersionResource]string
}

func (c *safeNamespaceableResourceClient) Namespace(ns string) dynamic.ResourceInterface {
	return &safeResourceClient{
		ResourceInterface: c.inner.Namespace(ns),
		gvr:               c.gvr,
		knownGVRs:         c.knownGVRs,
	}
}

func (c *safeNamespaceableResourceClient) Create(ctx context.Context, obj *unstructured.Unstructured, options metav1.CreateOptions, subresources ...string) (*unstructured.Unstructured, error) {
	return c.inner.Create(ctx, obj, options, subresources...)
}

func (c *safeNamespaceableResourceClient) Update(ctx context.Context, obj *unstructured.Unstructured, options metav1.UpdateOptions, subresources ...string) (*unstructured.Unstructured, error) {
	return c.inner.Update(ctx, obj, options, subresources...)
}

func (c *safeNamespaceableResourceClient) UpdateStatus(ctx context.Context, obj *unstructured.Unstructured, options metav1.UpdateOptions) (*unstructured.Unstructured, error) {
	return c.inner.UpdateStatus(ctx, obj, options)
}

func (c *safeNamespaceableResourceClient) Delete(ctx context.Context, name string, options metav1.DeleteOptions, subresources ...string) error {
	return c.inner.Delete(ctx, name, options, subresources...)
}

func (c *safeNamespaceableResourceClient) DeleteCollection(ctx context.Context, options metav1.DeleteOptions, listOptions metav1.ListOptions) error {
	return c.inner.DeleteCollection(ctx, options, listOptions)
}

func (c *safeNamespaceableResourceClient) Get(ctx context.Context, name string, options metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error) {
	return c.inner.Get(ctx, name, options, subresources...)
}

func validateMockListOptions(opts metav1.ListOptions) error {
	if sel := strings.TrimSpace(opts.LabelSelector); sel != "" {
		if _, err := labels.Parse(sel); err != nil {
			return apierrors.NewBadRequest(fmt.Sprintf("invalid labelSelector %q: %v", sel, err))
		}
	}
	if sel := strings.TrimSpace(opts.FieldSelector); sel != "" {
		if _, err := fields.ParseSelector(sel); err != nil {
			return apierrors.NewBadRequest(fmt.Sprintf("invalid fieldSelector %q: %v", sel, err))
		}
	}
	return nil
}

func (c *safeNamespaceableResourceClient) List(ctx context.Context, opts metav1.ListOptions) (res *unstructured.UnstructuredList, err error) {
	if _, ok := c.knownGVRs[c.gvr]; !ok {
		return nil, apierrors.NewNotFound(c.gvr.GroupResource(), c.gvr.String())
	}
	if err := validateMockListOptions(opts); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			res = nil
			err = apierrors.NewBadRequest(fmt.Sprintf("mock k8s list failed: %v", r))
		}
	}()
	return c.inner.List(ctx, opts)
}

func (c *safeNamespaceableResourceClient) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	return c.inner.Watch(ctx, opts)
}

func (c *safeNamespaceableResourceClient) Patch(ctx context.Context, name string, pt types.PatchType, data []byte, options metav1.PatchOptions, subresources ...string) (*unstructured.Unstructured, error) {
	return c.inner.Patch(ctx, name, pt, data, options, subresources...)
}

func (c *safeNamespaceableResourceClient) Apply(ctx context.Context, name string, obj *unstructured.Unstructured, options metav1.ApplyOptions, subresources ...string) (*unstructured.Unstructured, error) {
	return c.inner.Apply(ctx, name, obj, options, subresources...)
}

func (c *safeNamespaceableResourceClient) ApplyStatus(ctx context.Context, name string, obj *unstructured.Unstructured, options metav1.ApplyOptions) (*unstructured.Unstructured, error) {
	return c.inner.ApplyStatus(ctx, name, obj, options)
}

type safeResourceClient struct {
	dynamic.ResourceInterface
	gvr       schema.GroupVersionResource
	knownGVRs map[schema.GroupVersionResource]string
}

func (c *safeResourceClient) List(ctx context.Context, opts metav1.ListOptions) (res *unstructured.UnstructuredList, err error) {
	if _, ok := c.knownGVRs[c.gvr]; !ok {
		return nil, apierrors.NewNotFound(c.gvr.GroupResource(), c.gvr.String())
	}
	if err := validateMockListOptions(opts); err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil {
			res = nil
			err = apierrors.NewBadRequest(fmt.Sprintf("mock k8s list failed: %v", r))
		}
	}()
	return c.ResourceInterface.List(ctx, opts)
}
