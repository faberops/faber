package k8stool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/faberops/faber/internal/engine/llm"
)

// ReadVerb identifies an allowed read-only Kubernetes API verb.
type ReadVerb string

const (
	// ReadVerbGet permits single-resource GET and pods/log reads.
	ReadVerbGet ReadVerb = "get"
	// ReadVerbList permits collection LIST operations.
	ReadVerbList ReadVerb = "list"
	// ReadVerbWatch permits WATCH operations.
	ReadVerbWatch ReadVerb = "watch"
)

// Scope restricts read-only Kubernetes tool inspection to explicit groups,
// resources, namespaces, verbs, and an optional target cluster.
type Scope struct {
	Cluster    string
	APIGroups  []string
	Resources  []string
	Namespaces []string
	Verbs      []ReadVerb
}

const (
	// ToolNameGet is the tool name for single-object read-only Kubernetes lookups.
	ToolNameGet = "k8s_get"
	// ToolNameList is the tool name for read-only Kubernetes resource listings.
	ToolNameList = "k8s_list"
	// ToolNamePodLogs is the tool name for reading container logs.
	ToolNamePodLogs = "k8s_pod_logs"
	// ToolNameEvents is the tool name for listing Kubernetes Events.
	ToolNameEvents = "k8s_events"

	defaultListLimit = 200
	maxListLimit     = 500
	defaultTailLines = int64(200)
	maxTailLines     = int64(2000)
	maxLogReadBytes  = 2 * 1024 * 1024
	maxSummaryMsgLen = 200
)

var (
	// ErrSecretAccessDenied is returned unconditionally on any attempt to read Secrets.
	ErrSecretAccessDenied = errors.New("k8stool: reading Kubernetes Secrets is unconditionally forbidden")
	// ErrScopeDenied is returned when an operation falls outside MaintenancePolicy.spec.tools.kubernetes.
	ErrScopeDenied = errors.New("k8stool: operation denied by kubernetes tool scope")
	// ErrUnknownCluster is returned when a tool call targets an unconfigured remote cluster.
	ErrUnknownCluster = errors.New("k8stool: unknown target cluster")
)

// LogFetcher abstracts fetching pod logs for real clusters and unit tests.
type LogFetcher interface {
	GetPodLogs(ctx context.Context, namespace, podName string, opts *corev1.PodLogOptions) (string, error)
}

type clientsetLogFetcher struct {
	cs kubernetes.Interface
}

// NewClientsetLogFetcher creates a LogFetcher backed by a standard Kubernetes clientset.
func NewClientsetLogFetcher(cs kubernetes.Interface) LogFetcher {
	return &clientsetLogFetcher{cs: cs}
}

func (f *clientsetLogFetcher) GetPodLogs(ctx context.Context, namespace, podName string, opts *corev1.PodLogOptions) (out string, err error) {
	stream, err := f.cs.CoreV1().Pods(namespace).GetLogs(podName, opts).Stream(ctx)
	if err != nil {
		return "", fmt.Errorf("k8stool: stream pod logs %s/%s: %w", namespace, podName, err)
	}
	defer func() {
		if closeErr := stream.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("k8stool: close log stream: %w", closeErr))
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(stream, maxLogReadBytes))
	if err != nil {
		return "", fmt.Errorf("k8stool: read pod logs %s/%s: %w", namespace, podName, err)
	}
	return string(raw), nil
}

// ClusterClient holds read-only Kubernetes clients and namespace bounds for a remote cluster.
type ClusterClient struct {
	DynamicClient     dynamic.Interface
	Clientset         kubernetes.Interface
	LogFetcher        LogFetcher
	AllowedNamespaces []string
	DefaultNamespace  string
}

// Config configures the scoped read-only Kubernetes toolkit.
type Config struct {
	Scopes         []Scope
	DynamicClient  dynamic.Interface
	Clientset      kubernetes.Interface
	LogFetcher     LogFetcher
	ClusterClients map[string]ClusterClient
}

// Toolkit enforces configured Kubernetes scopes and executes
// read-only Kubernetes inspection tools while unconditionally blocking Secrets.
type Toolkit struct {
	scopes         []Scope
	dynamicClient  dynamic.Interface
	clientset      kubernetes.Interface
	logFetcher     LogFetcher
	clusterClients map[string]ClusterClient
}

// NewToolkit constructs a scoped read-only Kubernetes toolkit.
func NewToolkit(cfg Config) (*Toolkit, error) {
	fetcher := cfg.LogFetcher
	if fetcher == nil && cfg.Clientset != nil {
		fetcher = NewClientsetLogFetcher(cfg.Clientset)
	}
	scopes := make([]Scope, len(cfg.Scopes))
	copy(scopes, cfg.Scopes)

	var remoteClients map[string]ClusterClient
	if len(cfg.ClusterClients) > 0 {
		remoteClients = make(map[string]ClusterClient, len(cfg.ClusterClients))
		for rawName, cc := range cfg.ClusterClients {
			name := normalizeClusterName(rawName)
			if name == "" {
				continue
			}
			copied := ClusterClient{
				DynamicClient:    cc.DynamicClient,
				Clientset:        cc.Clientset,
				LogFetcher:       cc.LogFetcher,
				DefaultNamespace: strings.TrimSpace(cc.DefaultNamespace),
			}
			if copied.LogFetcher == nil && copied.Clientset != nil {
				copied.LogFetcher = NewClientsetLogFetcher(copied.Clientset)
			}
			if len(cc.AllowedNamespaces) > 0 {
				copied.AllowedNamespaces = make([]string, 0, len(cc.AllowedNamespaces))
				for _, ns := range cc.AllowedNamespaces {
					if trimmed := strings.TrimSpace(ns); trimmed != "" {
						copied.AllowedNamespaces = append(copied.AllowedNamespaces, trimmed)
					}
				}
			}
			remoteClients[name] = copied
		}
	}

	return &Toolkit{
		scopes:         scopes,
		dynamicClient:  cfg.DynamicClient,
		clientset:      cfg.Clientset,
		logFetcher:     fetcher,
		clusterClients: remoteClients,
	}, nil
}

// ToolBinding exposes a Kubernetes tool definition and executor for registration
// inside internal/engine/runner.
type ToolBinding struct {
	Definition llm.ToolDefinition
	Execute    func(ctx context.Context, args json.RawMessage) (string, error)
}

// Bindings returns all 4 read-only Kubernetes tools ready for registration.
func (t *Toolkit) Bindings() []ToolBinding {
	return []ToolBinding{
		{
			Definition: llm.ToolDefinition{
				Name:        ToolNameGet,
				Description: "Read a single Kubernetes resource (read-only, Secrets are unconditionally blocked). Use this only on individual unhealthy or suspect items after identifying them with k8s_list.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["resource", "name"],
					"properties": {
						"cluster": {"type": "string", "description": "Optional TargetCluster name to inspect. Omit or use 'local' for the local cluster."},
						"apiGroup": {"type": "string", "description": "API group, empty string for core v1."},
						"version": {"type": "string", "description": "API version, defaults to v1."},
						"resource": {"type": "string", "description": "Plural resource name such as pods, deployments, kustomizations."},
						"namespace": {"type": "string", "description": "Namespace for namespaced resources."},
						"name": {"type": "string", "description": "Resource name."}
					}
				}`),
			},
			Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
				var a GetArgs
				if err := json.Unmarshal(args, &a); err != nil {
					return "", fmt.Errorf("k8s_get: invalid arguments: %w", err)
				}
				return t.Get(ctx, a)
			},
		},
		{
			Definition: llm.ToolDefinition{
				Name:        ToolNameList,
				Description: "List Kubernetes resources matching an optional label selector (read-only, Secrets are unconditionally blocked). Always start with the default compact summary mode (full=false), which returns namespace, name, Ready/readyReason/conditions, refreshTime, renewalTime, phase, notAfter, and health/sync so large fleets fit in context. If hasMore is true, paginate by passing the returned continue token until hasMore is false. Only call k8s_get on individual unhealthy or suspect items rather than requesting full=true on large lists.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["resource"],
					"properties": {
						"cluster": {"type": "string", "description": "Optional TargetCluster name to inspect. Omit or use 'local' for the local cluster."},
						"apiGroup": {"type": "string", "description": "API group, empty string for core v1."},
						"version": {"type": "string", "description": "API version, defaults to v1."},
						"resource": {"type": "string", "description": "Plural resource name."},
						"namespace": {"type": "string", "description": "Namespace to list in."},
						"labelSelector": {"type": "string", "description": "Optional Kubernetes label selector."},
						"limit": {"type": "integer", "description": "Maximum number of items (default 200, max 500)."},
						"continue": {"type": "string", "description": "Optional Kubernetes pagination continue token from a previous k8s_list response."},
						"full": {"type": "boolean", "description": "Return full objects instead of compact summaries (default false)."}
					}
				}`),
			},
			Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
				var a ListArgs
				if err := json.Unmarshal(args, &a); err != nil {
					return "", fmt.Errorf("k8s_list: invalid arguments: %w", err)
				}
				return t.List(ctx, a)
			},
		},
		{
			Definition: llm.ToolDefinition{
				Name:        ToolNamePodLogs,
				Description: "Fetch recent read-only logs from a Kubernetes pod container.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"required": ["namespace", "name"],
					"properties": {
						"cluster": {"type": "string", "description": "Optional TargetCluster name to inspect. Omit or use 'local' for the local cluster."},
						"namespace": {"type": "string"},
						"name": {"type": "string"},
						"container": {"type": "string"},
						"tailLines": {"type": "integer"},
						"previous": {"type": "boolean"},
						"sinceSeconds": {"type": "integer"}
					}
				}`),
			},
			Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
				var a PodLogsArgs
				if err := json.Unmarshal(args, &a); err != nil {
					return "", fmt.Errorf("k8s_pod_logs: invalid arguments: %w", err)
				}
				return t.PodLogs(ctx, a)
			},
		},
		{
			Definition: llm.ToolDefinition{
				Name:        ToolNameEvents,
				Description: "List recent Kubernetes Events in a namespace, optionally filtered by involved object.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"cluster": {"type": "string", "description": "Optional TargetCluster name to inspect. Omit or use 'local' for the local cluster."},
						"namespace": {"type": "string"},
						"involvedObjectName": {"type": "string"},
						"involvedObjectKind": {"type": "string"},
						"limit": {"type": "integer"}
					}
				}`),
			},
			Execute: func(ctx context.Context, args json.RawMessage) (string, error) {
				var a EventsArgs
				if err := json.Unmarshal(args, &a); err != nil {
					return "", fmt.Errorf("k8s_events: invalid arguments: %w", err)
				}
				return t.Events(ctx, a)
			},
		},
	}
}

// CheckScope verifies that (apiGroup, resource, namespace, verb) is allowed on
// the local cluster by configured scopes and unconditionally blocks Secrets.
func (t *Toolkit) CheckScope(apiGroup, resource, namespace string, verb ReadVerb) error {
	return t.CheckClusterScope("", apiGroup, resource, namespace, verb)
}

// CheckClusterScope verifies that (cluster, apiGroup, resource, namespace, verb)
// is allowed by configured scopes and unconditionally blocks Secrets on all clusters.
func (t *Toolkit) CheckClusterScope(cluster, apiGroup, resource, namespace string, verb ReadVerb) error {
	normResource := strings.ToLower(strings.TrimSpace(resource))
	if normResource == "" {
		return fmt.Errorf("%w: resource is required", ErrScopeDenied)
	}
	if isSecretResource(normResource) {
		return ErrSecretAccessDenied
	}
	if !isReadOnlyVerb(verb) {
		return fmt.Errorf("%w: verb %q is not read-only", ErrScopeDenied, verb)
	}

	normCluster := normalizeClusterName(cluster)
	normGroup := strings.ToLower(strings.TrimSpace(apiGroup))
	normNS := strings.TrimSpace(namespace)

	for _, scope := range t.scopes {
		if normalizeClusterName(scope.Cluster) != normCluster {
			continue
		}
		if !matchesAPIGroup(scope.APIGroups, normGroup) {
			continue
		}
		if !matchesResource(scope.Resources, normResource) {
			continue
		}
		if !matchesNamespace(scope.Namespaces, normNS) {
			continue
		}
		if !matchesVerb(scope.Verbs, verb) {
			continue
		}
		return nil
	}
	if normCluster != "" {
		return fmt.Errorf("%w: cluster=%q group=%q resource=%q namespace=%q verb=%q", ErrScopeDenied, normCluster, normGroup, normResource, normNS, verb)
	}
	return fmt.Errorf("%w: group=%q resource=%q namespace=%q verb=%q", ErrScopeDenied, normGroup, normResource, normNS, verb)
}

func (t *Toolkit) resolveCluster(cluster, namespace string) (string, string, dynamic.Interface, kubernetes.Interface, LogFetcher, error) {
	normCluster := normalizeClusterName(cluster)
	effNS := strings.TrimSpace(namespace)
	if normCluster == "" {
		return "", effNS, t.dynamicClient, t.clientset, t.logFetcher, nil
	}
	cc, ok := t.clusterClients[normCluster]
	if !ok {
		return "", "", nil, nil, nil, fmt.Errorf("%w: %q", ErrUnknownCluster, normCluster)
	}
	if effNS == "" && cc.DefaultNamespace != "" {
		effNS = cc.DefaultNamespace
	}
	if len(cc.AllowedNamespaces) > 0 && !matchesNamespace(cc.AllowedNamespaces, effNS) {
		return "", "", nil, nil, nil, fmt.Errorf("%w: cluster=%q namespace=%q is outside allowedNamespaces", ErrScopeDenied, normCluster, effNS)
	}
	return normCluster, effNS, cc.DynamicClient, cc.Clientset, cc.LogFetcher, nil
}

func normalizeClusterName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "local") {
		return ""
	}
	return trimmed
}

// GetArgs configures a k8s_get invocation.
type GetArgs struct {
	Cluster   string `json:"cluster,omitempty"`
	APIGroup  string `json:"apiGroup"`
	Version   string `json:"version"`
	Resource  string `json:"resource"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Get fetches one Kubernetes object subject to policy scope and secret blocking.
func (t *Toolkit) Get(ctx context.Context, args GetArgs) (string, error) {
	if strings.TrimSpace(args.Name) == "" {
		return "", errors.New("k8s_get: name is required")
	}
	if isSecretResource(strings.ToLower(strings.TrimSpace(args.Resource))) {
		return "", ErrSecretAccessDenied
	}
	cluster, ns, dynClient, _, _, err := t.resolveCluster(args.Cluster, args.Namespace)
	if err != nil {
		return "", err
	}
	if err := t.CheckClusterScope(cluster, args.APIGroup, args.Resource, ns, ReadVerbGet); err != nil {
		return "", err
	}
	if dynClient == nil {
		return "", errors.New("k8s_get: dynamic kubernetes client is not configured")
	}

	version, err := validateVersion(args.Version)
	if err != nil {
		return "", fmt.Errorf("k8s_get: %w", err)
	}

	gvr := schema.GroupVersionResource{
		Group:    strings.TrimSpace(args.APIGroup),
		Version:  version,
		Resource: strings.ToLower(strings.TrimSpace(args.Resource)),
	}
	var obj *unstructured.Unstructured
	if ns != "" {
		obj, err = dynClient.Resource(gvr).Namespace(ns).Get(ctx, args.Name, metav1.GetOptions{})
	} else {
		obj, err = dynClient.Resource(gvr).Get(ctx, args.Name, metav1.GetOptions{})
	}
	if err != nil {
		return "", fmt.Errorf("k8s_get %s/%s: %w", args.Resource, args.Name, err)
	}

	cleaned := stripManagedFields(obj)
	raw, err := json.Marshal(cleaned.Object)
	if err != nil {
		return "", fmt.Errorf("k8s_get: marshal object: %w", err)
	}
	return string(raw), nil
}

// ListArgs configures a k8s_list invocation.
type ListArgs struct {
	Cluster       string `json:"cluster,omitempty"`
	APIGroup      string `json:"apiGroup"`
	Version       string `json:"version"`
	Resource      string `json:"resource"`
	Namespace     string `json:"namespace"`
	LabelSelector string `json:"labelSelector"`
	Limit         int64  `json:"limit"`
	Continue      string `json:"continue,omitempty"`
	Full          bool   `json:"full,omitempty"`
}

// List enumerates Kubernetes objects subject to policy scope and secret blocking.
func (t *Toolkit) List(ctx context.Context, args ListArgs) (string, error) {
	if isSecretResource(strings.ToLower(strings.TrimSpace(args.Resource))) {
		return "", ErrSecretAccessDenied
	}
	cluster, ns, dynClient, _, _, err := t.resolveCluster(args.Cluster, args.Namespace)
	if err != nil {
		return "", err
	}
	if err := t.CheckClusterScope(cluster, args.APIGroup, args.Resource, ns, ReadVerbList); err != nil {
		return "", err
	}
	if dynClient == nil {
		return "", errors.New("k8s_list: dynamic kubernetes client is not configured")
	}

	version, err := validateVersion(args.Version)
	if err != nil {
		return "", fmt.Errorf("k8s_list: %w", err)
	}

	limit := args.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}

	gvr := schema.GroupVersionResource{
		Group:    strings.TrimSpace(args.APIGroup),
		Version:  version,
		Resource: strings.ToLower(strings.TrimSpace(args.Resource)),
	}
	opts := metav1.ListOptions{
		LabelSelector: args.LabelSelector,
		Limit:         limit,
		Continue:      strings.TrimSpace(args.Continue),
	}
	var list *unstructured.UnstructuredList
	if ns != "" {
		list, err = dynClient.Resource(gvr).Namespace(ns).List(ctx, opts)
	} else {
		list, err = dynClient.Resource(gvr).List(ctx, opts)
	}
	if err != nil {
		return "", fmt.Errorf("k8s_list %s: %w", args.Resource, err)
	}

	items := make([]map[string]any, 0, min(len(list.Items), int(limit)))
	for i := range list.Items {
		if i >= int(limit) {
			break
		}
		if args.Full {
			cleaned := stripManagedFields(&list.Items[i])
			items = append(items, cleaned.Object)
		} else {
			items = append(items, summarizeObject(&list.Items[i]))
		}
	}
	contToken := list.GetContinue()
	hasMore := contToken != "" || len(list.Items) > int(limit)
	payload := map[string]any{
		"count":   len(items),
		"summary": !args.Full,
		"hasMore": hasMore,
		"items":   items,
	}
	if contToken != "" {
		payload["continue"] = contToken
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("k8s_list: marshal list: %w", err)
	}
	return string(raw), nil
}

func summarizeObject(obj *unstructured.Unstructured) map[string]any {
	out := make(map[string]any, 8)
	if kind := obj.GetKind(); kind != "" {
		out["kind"] = kind
	}
	if ns := obj.GetNamespace(); ns != "" {
		out["namespace"] = ns
	}
	out["name"] = obj.GetName()

	status, ok := obj.Object["status"].(map[string]any)
	if !ok || len(status) == 0 {
		return out
	}

	if phase, ok := status["phase"].(string); ok && phase != "" {
		out["phase"] = phase
	}
	if notAfter, ok := status["notAfter"].(string); ok && notAfter != "" {
		out["notAfter"] = notAfter
	}
	if renewalTime, ok := status["renewalTime"].(string); ok && renewalTime != "" {
		out["renewalTime"] = renewalTime
	}
	if refreshTime, ok := status["refreshTime"].(string); ok && refreshTime != "" {
		out["refreshTime"] = refreshTime
	}
	if health, ok := status["health"].(map[string]any); ok {
		if hs, ok := health["status"].(string); ok && hs != "" {
			out["health"] = hs
		}
	}
	if syncMap, ok := status["sync"].(map[string]any); ok {
		if ss, ok := syncMap["status"].(string); ok && ss != "" {
			out["sync"] = ss
		}
	}

	if rawConds, ok := status["conditions"].([]any); ok && len(rawConds) > 0 {
		var nonHealthy []map[string]any
		for _, rc := range rawConds {
			cm, ok := rc.(map[string]any)
			if !ok {
				continue
			}
			ctype := stringField(cm, "type")
			cstatus := stringField(cm, "status")
			reason := stringField(cm, "reason")
			msg := stringField(cm, "message")

			if ctype == "Ready" {
				out["ready"] = cstatus
				if reason != "" {
					out["readyReason"] = reason
				}
				if cstatus != "True" {
					if reason != "" {
						out["reason"] = reason
					}
					if msg != "" {
						out["message"] = truncateSummary(msg, maxSummaryMsgLen)
					}
				}
				continue
			}
			isAlerting := cstatus == "False" || cstatus == "Unknown" ||
				(cstatus == "True" && (strings.HasSuffix(ctype, "Error") || ctype == "Stalled" || ctype == "Issuing"))
			if isAlerting {
				entry := map[string]any{
					"type":   ctype,
					"status": cstatus,
				}
				if reason != "" {
					entry["reason"] = reason
				}
				if msg != "" {
					entry["message"] = truncateSummary(msg, maxSummaryMsgLen)
				}
				nonHealthy = append(nonHealthy, entry)
			}
		}
		if len(nonHealthy) > 0 {
			out["conditions"] = nonHealthy
		}
	}

	if rawCS, ok := status["containerStatuses"].([]any); ok && len(rawCS) > 0 {
		var restarts int64
		var unready int
		for _, item := range rawCS {
			cs, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if ready, ok := cs["ready"].(bool); ok && !ready {
				unready++
			}
			switch rc := cs["restartCount"].(type) {
			case int64:
				restarts += rc
			case float64:
				restarts += int64(rc)
			}
		}
		if restarts > 0 {
			out["restarts"] = restarts
		}
		if unready > 0 {
			out["unreadyContainers"] = unready
		}
	}

	return out
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return v
}

func truncateSummary(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

// PodLogsArgs configures a k8s_pod_logs invocation.
type PodLogsArgs struct {
	Cluster      string `json:"cluster,omitempty"`
	Namespace    string `json:"namespace"`
	Name         string `json:"name"`
	Container    string `json:"container"`
	TailLines    int64  `json:"tailLines"`
	Previous     bool   `json:"previous"`
	SinceSeconds int64  `json:"sinceSeconds"`
}

// PodLogs fetches read-only pod container logs subject to policy scope.
func (t *Toolkit) PodLogs(ctx context.Context, args PodLogsArgs) (string, error) {
	if strings.TrimSpace(args.Name) == "" {
		return "", errors.New("k8s_pod_logs: namespace and name are required")
	}
	cluster, ns, _, _, logFetcher, err := t.resolveCluster(args.Cluster, args.Namespace)
	if err != nil {
		return "", err
	}
	if ns == "" {
		return "", errors.New("k8s_pod_logs: namespace and name are required")
	}
	if err := t.CheckClusterScope(cluster, "", "pods/log", ns, ReadVerbGet); err != nil {
		return "", err
	}
	if logFetcher == nil {
		return "", errors.New("k8s_pod_logs: log fetcher is not configured")
	}

	tail := args.TailLines
	if tail <= 0 {
		tail = defaultTailLines
	}
	if tail > maxTailLines {
		tail = maxTailLines
	}
	opts := &corev1.PodLogOptions{
		Container: args.Container,
		Previous:  args.Previous,
		TailLines: &tail,
	}
	if args.SinceSeconds > 0 {
		s := args.SinceSeconds
		opts.SinceSeconds = &s
	}
	return logFetcher.GetPodLogs(ctx, ns, args.Name, opts)
}

// EventsArgs configures a k8s_events invocation.
type EventsArgs struct {
	Cluster            string `json:"cluster,omitempty"`
	Namespace          string `json:"namespace"`
	InvolvedObjectName string `json:"involvedObjectName"`
	InvolvedObjectKind string `json:"involvedObjectKind"`
	Limit              int    `json:"limit"`
}

type eventSummary struct {
	Namespace      string `json:"namespace"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	Reason         string `json:"reason"`
	Message        string `json:"message"`
	Count          int32  `json:"count"`
	InvolvedKind   string `json:"involvedKind"`
	InvolvedName   string `json:"involvedName"`
	LastTimestamp  string `json:"lastTimestamp,omitempty"`
	FirstTimestamp string `json:"firstTimestamp,omitempty"`
}

// Events lists Kubernetes Events subject to policy scope.
func (t *Toolkit) Events(ctx context.Context, args EventsArgs) (string, error) {
	cluster, ns, _, cs, _, err := t.resolveCluster(args.Cluster, args.Namespace)
	if err != nil {
		return "", err
	}
	if err := t.CheckClusterScope(cluster, "", "events", ns, ReadVerbList); err != nil {
		return "", err
	}
	if cs == nil {
		return "", errors.New("k8s_events: kubernetes clientset is not configured")
	}

	limit := args.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}

	evList, err := cs.CoreV1().Events(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("k8s_events: list events: %w", err)
	}

	type timedEvent struct {
		ts      time.Time
		summary eventSummary
	}
	matched := make([]timedEvent, 0, len(evList.Items))
	for i := range evList.Items {
		ev := &evList.Items[i]
		if args.InvolvedObjectName != "" && ev.InvolvedObject.Name != args.InvolvedObjectName {
			continue
		}
		if args.InvolvedObjectKind != "" && !strings.EqualFold(ev.InvolvedObject.Kind, args.InvolvedObjectKind) {
			continue
		}
		ts := eventSortTimestamp(ev)
		summary := eventSummary{
			Namespace:    ev.Namespace,
			Name:         ev.Name,
			Type:         ev.Type,
			Reason:       ev.Reason,
			Message:      ev.Message,
			Count:        ev.Count,
			InvolvedKind: ev.InvolvedObject.Kind,
			InvolvedName: ev.InvolvedObject.Name,
		}
		if !ev.LastTimestamp.IsZero() {
			summary.LastTimestamp = ev.LastTimestamp.UTC().Format(metav1.RFC3339Micro)
		} else if !ts.IsZero() {
			summary.LastTimestamp = ts.UTC().Format(metav1.RFC3339Micro)
		}
		if !ev.FirstTimestamp.IsZero() {
			summary.FirstTimestamp = ev.FirstTimestamp.UTC().Format(metav1.RFC3339Micro)
		}
		matched = append(matched, timedEvent{ts: ts, summary: summary})
	}

	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].ts.Equal(matched[j].ts) {
			return matched[i].ts.After(matched[j].ts)
		}
		if matched[i].summary.Namespace != matched[j].summary.Namespace {
			return matched[i].summary.Namespace < matched[j].summary.Namespace
		}
		return matched[i].summary.Name < matched[j].summary.Name
	})

	truncated := len(matched) > limit
	if truncated {
		matched = matched[:limit]
	}
	out := make([]eventSummary, len(matched))
	for i, m := range matched {
		out[i] = m.summary
	}

	raw, err := json.Marshal(map[string]any{
		"count":     len(out),
		"truncated": truncated,
		"events":    out,
	})
	if err != nil {
		return "", fmt.Errorf("k8s_events: marshal events: %w", err)
	}
	return string(raw), nil
}

func eventSortTimestamp(ev *corev1.Event) time.Time {
	if !ev.LastTimestamp.IsZero() {
		return ev.LastTimestamp.Time
	}
	if !ev.EventTime.IsZero() {
		return ev.EventTime.Time
	}
	if !ev.CreationTimestamp.IsZero() {
		return ev.CreationTimestamp.Time
	}
	if !ev.FirstTimestamp.IsZero() {
		return ev.FirstTimestamp.Time
	}
	return time.Time{}
}

func isSecretResource(normResource string) bool {
	return normResource == "secrets" || normResource == "secret" || strings.HasPrefix(normResource, "secrets/") || strings.HasPrefix(normResource, "secret/")
}

func isReadOnlyVerb(v ReadVerb) bool {
	switch v {
	case ReadVerbGet, ReadVerbList, ReadVerbWatch:
		return true
	default:
		return false
	}
}

func matchesAPIGroup(groups []string, target string) bool {
	for _, g := range groups {
		norm := strings.ToLower(strings.TrimSpace(g))
		if norm == "*" || norm == target {
			return true
		}
	}
	return false
}

func matchesResource(resources []string, target string) bool {
	for _, r := range resources {
		norm := strings.ToLower(strings.TrimSpace(r))
		if isSecretResource(norm) {
			continue
		}
		if norm == "*" || norm == target {
			return true
		}
		// Granting "pods" also permits read-only "pods/log".
		if target == "pods/log" && norm == "pods" {
			return true
		}
	}
	return false
}

func matchesNamespace(allowed []string, target string) bool {
	if len(allowed) == 0 {
		return true
	}
	if target == "" {
		return false
	}
	return slices.Contains(allowed, target)
}

func matchesVerb(verbs []ReadVerb, target ReadVerb) bool {
	if len(verbs) == 0 {
		return target == ReadVerbGet || target == ReadVerbList
	}
	for _, v := range verbs {
		if isReadOnlyVerb(v) && v == target {
			return true
		}
	}
	return false
}

func validateVersion(v string) (string, error) {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return "v1", nil
	}
	if strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("invalid api version %q", v)
	}
	for i, r := range trimmed {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		isAllowedPunct := i > 0 && (r == '.' || r == '-' || r == '_')
		if !isAlphaNum && !isAllowedPunct {
			return "", fmt.Errorf("invalid api version %q", v)
		}
	}
	return trimmed, nil
}

func stripManagedFields(obj *unstructured.Unstructured) *unstructured.Unstructured {
	cp := obj.DeepCopy()
	if meta, ok := cp.Object["metadata"].(map[string]any); ok {
		delete(meta, "managedFields")
	}
	return cp
}
