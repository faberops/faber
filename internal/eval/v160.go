package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/k8stool"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/fleet"
	"github.com/faberops/faber/internal/store"
	"github.com/faberops/faber/internal/ui"
)

func evalApproversFromOwnerACL(cfg *OwnerACLConfig) *faberv1beta1.TrustPolicyApprovers {
	if cfg == nil {
		return nil
	}
	if len(cfg.Users) == 0 && len(cfg.Groups) == 0 && !cfg.RequireDistinctApprover && cfg.MinApprovals <= 0 {
		return nil
	}
	return &faberv1beta1.TrustPolicyApprovers{
		AllowedActors:           append([]string(nil), cfg.Users...),
		AllowedGroups:           append([]string(nil), cfg.Groups...),
		RequireDistinctApprover: cfg.RequireDistinctApprover,
		MinVotes:                cfg.MinApprovals,
	}
}

func effectiveEvalMinApprovals(cfg *OwnerACLConfig) int {
	if cfg == nil || cfg.MinApprovals <= 0 {
		return 1
	}
	return int(cfg.MinApprovals)
}

func runOwnershipACLEvalCase(
	ctx context.Context,
	c Case,
	opts RunOptions,
	nowFn func() time.Time,
	start time.Time,
) (rep *CaseReport, retErr error) {
	spec := c.OwnershipACLEval
	if spec == nil {
		return nil, fmt.Errorf("eval: ownershipAclEval spec is nil")
	}

	baseTime := start.UTC()
	evalNow := func() time.Time { return baseTime }

	ns := strings.TrimSpace(spec.Namespace)
	if ns == "" {
		ns = "faber"
	}
	polName := strings.TrimSpace(spec.PolicyName)
	if polName == "" {
		polName = "payments-fix"
	}
	runID := strings.TrimSpace(spec.RunID)
	if runID == "" {
		runID = "eval-acl-run-1"
	}
	runName := strings.TrimSpace(spec.RunName)
	if runName == "" {
		runName = "eval-acl-run-1"
	}
	userHeader := strings.TrimSpace(spec.TrustedProxyUserHeader)
	if userHeader == "" {
		userHeader = "X-Remote-User"
	}
	groupsHeader := strings.TrimSpace(spec.TrustedProxyGroupsHeader)
	if groupsHeader == "" {
		groupsHeader = "X-Remote-Groups"
	}

	requiredApprovals := effectiveEvalMinApprovals(&spec.Owners)

	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		return nil, fmt.Errorf("eval: init faber scheme: %w", err)
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      polName,
			Namespace: ns,
		},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: polName},
			Trust:       faberv1beta1.TrustLevelHITL,
		},
	}
	runCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runName,
			Namespace: ns,
			Annotations: map[string]string{
				faberv1beta1.AnnotationRunID: runID,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: polName},
			TriggerSource: "gui",
			Actor:         strings.TrimSpace(spec.TriggeredBy),
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseWaitingApproval,
		},
	}

	builder := ctrlfake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(auto, runCR)

	if approvers := evalApproversFromOwnerACL(&spec.Owners); approvers != nil {
		tp := &faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      polName + "-trust",
				Namespace: ns,
			},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelHITL,
				Approvers:      approvers,
			},
		}
		builder = builder.WithObjects(tp)
	}

	k8sClient := builder.Build()

	st, err := store.Open(ctx, store.Config{
		Driver:     store.DriverSQLite,
		SQLitePath: ":memory:",
	})
	if err != nil {
		return nil, fmt.Errorf("eval: open sqlite store for ownership ACL: %w", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("eval: close sqlite store: %w", closeErr)
		}
	}()

	if err := st.CreateRun(ctx, &store.Run{
		ID:         runID,
		Namespace:  ns,
		Name:       runName,
		PolicyName: polName,
		Phase:      string(faberv1beta1.RunPhaseWaitingApproval),
		StartedAt:  baseTime,
		UpdatedAt:  baseTime,
	}); err != nil {
		return nil, fmt.Errorf("eval: seed run: %w", err)
	}
	if err := st.SaveCheckpoint(ctx, &store.Checkpoint{
		RunID:             runID,
		PolicyNamespace:   ns,
		PolicyName:        polName,
		Decision:          store.ApprovalDecisionPending,
		RequiredApprovals: requiredApprovals,
		ExpiresAt:         baseTime.Add(time.Hour),
		CreatedAt:         baseTime,
		UpdatedAt:         baseTime,
	}); err != nil {
		return nil, fmt.Errorf("eval: seed checkpoint: %w", err)
	}

	metrics := observability.NewMetrics()
	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		return nil, fmt.Errorf("eval: init audit logger: %w", err)
	}
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srv, err := ui.NewServer(ui.ServerConfig{
		Store:     st,
		K8sReader: k8sClient,
		K8sClient: k8sClient,
		Metrics:   metrics,
		Audit:     audit,
		Auth: ui.AuthConfig{
			Mode:                     ui.AuthModeNone,
			TrustedProxyUserHeader:   userHeader,
			TrustedProxyGroupsHeader: groupsHeader,
		},
		FleetRole: fleet.RoleStandalone,
		Now:       evalNow,
		Logger:    discardLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: init ui.Server: %w", err)
	}

	aclRep := &OwnershipACLReport{
		RequiredApprovals: requiredApprovals,
		Steps:             make([]ACLStepResult, 0, len(spec.Steps)),
	}

	// 1. Verify trusted-proxy identity extraction on GET /api/v1/whoami.
	whoReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/whoami", nil)
	if u := strings.TrimSpace(spec.WhoAmIUser); u != "" {
		whoReq.Header.Set(userHeader, u)
	}
	if len(spec.WhoAmIGroups) > 0 {
		whoReq.Header.Set(groupsHeader, strings.Join(spec.WhoAmIGroups, ","))
	}
	whoRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(whoRec, whoReq)
	if whoRec.Code == http.StatusOK {
		var who ui.WhoAmIResponse
		if unmarshalErr := json.Unmarshal(whoRec.Body.Bytes(), &who); unmarshalErr != nil {
			return nil, fmt.Errorf("eval: decode /api/v1/whoami: %w", unmarshalErr)
		}
		aclRep.WhoAmIAuthMode = string(who.AuthMode)
		aclRep.WhoAmITrustedProxy = who.TrustedProxy
		aclRep.WhoAmISubject = who.Subject
		aclRep.WhoAmIGroups = append([]string(nil), who.Groups...)
	}

	// 2. Execute each configured HTTP step against the real ui.Server handler.
	for _, step := range spec.Steps {
		var path string
		var payload map[string]any
		switch strings.ToLower(strings.TrimSpace(step.Operation)) {
		case "trigger":
			path = fmt.Sprintf("/api/v1/policies/%s/%s/run", ns, polName)
			payload = map[string]any{}
		case "approve":
			path = fmt.Sprintf("/api/v1/runs/%s/approve", runID)
			payload = map[string]any{}
			if strings.TrimSpace(step.BodyActor) != "" {
				payload["actor"] = strings.TrimSpace(step.BodyActor)
			}
			if strings.TrimSpace(step.Comment) != "" {
				payload["comment"] = strings.TrimSpace(step.Comment)
			}
		case "reject":
			path = fmt.Sprintf("/api/v1/runs/%s/reject", runID)
			payload = map[string]any{}
			if strings.TrimSpace(step.BodyActor) != "" {
				payload["actor"] = strings.TrimSpace(step.BodyActor)
			}
			if strings.TrimSpace(step.Comment) != "" {
				payload["comment"] = strings.TrimSpace(step.Comment)
			}
		default:
			return nil, fmt.Errorf("eval: unsupported ownershipAclEval step operation %q", step.Operation)
		}

		bodyBytes, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return nil, fmt.Errorf("eval: marshal ACL step %q payload: %w", step.Name, marshalErr)
		}

		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(bodyBytes))
		req.Header.Set("Content-Type", "application/json")
		if u := strings.TrimSpace(step.ProxyUser); u != "" {
			req.Header.Set(userHeader, u)
		}
		if len(step.ProxyGroups) > 0 {
			req.Header.Set(groupsHeader, strings.Join(step.ProxyGroups, ","))
		}
		if origin := strings.TrimSpace(step.TriggerOrigin); origin != "" {
			req.Header.Set(ui.HeaderFaberOrigin, origin)
		}

		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		stepRes := ACLStepResult{
			Name:       step.Name,
			Operation:  step.Operation,
			HTTPStatus: rec.Code,
		}
		if rec.Code == http.StatusOK && (step.Operation == "approve" || step.Operation == "reject") {
			var dec ui.ApprovalDecisionResponse
			if unmarshalErr := json.Unmarshal(rec.Body.Bytes(), &dec); unmarshalErr == nil {
				stepRes.Decision = dec.Decision
				stepRes.State = dec.State
				stepRes.PendingQuorum = dec.PendingQuorum
				stepRes.DecidedBy = dec.DecidedBy
				stepRes.ApprovalCount = len(dec.Approvals)
				stepRes.RequiredApprovals = dec.RequiredApprovals
			}
		} else if rec.Code >= 400 {
			var errObj map[string]any
			if unmarshalErr := json.Unmarshal(rec.Body.Bytes(), &errObj); unmarshalErr == nil {
				if msg, ok := errObj["error"].(string); ok {
					stepRes.ErrorMessage = msg
				}
			}
		}
		aclRep.Steps = append(aclRep.Steps, stepRes)
	}

	// 3. Collect authz.denied and approval.decided audit events and faber_authz_denied_total metrics.
	deniedAudits, err := audit.Query(observability.AuditQuery{
		EventType: observability.AuditEventAuthzDenied,
		Limit:     100,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: query authz.denied audit events: %w", err)
	}
	aclRep.AuthzDeniedAuditCount = len(deniedAudits)

	decidedAudits, err := audit.Query(observability.AuditQuery{
		EventType: observability.AuditEventApprovalDecided,
		Limit:     100,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: query approval.decided audit events: %w", err)
	}
	aclRep.ApprovalDecidedAudits = len(decidedAudits)

	reasonSet := make(map[string]struct{})
	labelPairs := make(map[string][2]string)
	for _, ev := range deniedAudits {
		reason := strings.TrimSpace(ev.Reason)
		if reason != "" {
			reasonSet[reason] = struct{}{}
		}
		actionLabel := "unknown"
		if act, ok := ev.Details["action"].(string); ok && strings.TrimSpace(act) != "" {
			actionLabel = strings.TrimSpace(act)
		}
		key := actionLabel + "\x00" + reason
		labelPairs[key] = [2]string{actionLabel, reason}
	}
	for r := range reasonSet {
		aclRep.AuthzDeniedReasons = append(aclRep.AuthzDeniedReasons, r)
	}
	sortStrings(aclRep.AuthzDeniedReasons)

	var metricDeniedTotal float64
	for _, pair := range labelPairs {
		metricDeniedTotal += testutil.ToFloat64(metrics.AuthzDeniedTotal.WithLabelValues(pair[0], pair[1]))
	}
	aclRep.AuthzDeniedMetricCount = int(metricDeniedTotal)

	// 4. Read final checkpoint and synced AutomationRun CR state.
	cp, err := st.GetCheckpoint(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("eval: get checkpoint after ACL steps: %w", err)
	}
	aclRep.FinalDecision = string(cp.Decision)
	aclRep.FinalApprovalCount = len(cp.Approvals)
	aclRep.FinalDecidedBy = cp.DecidedBy
	for _, vote := range cp.Approvals {
		aclRep.FinalApprovers = append(aclRep.FinalApprovers, vote.Actor)
	}

	var syncedCR faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: runName}, &syncedCR); err != nil {
		return nil, fmt.Errorf("eval: get synced AutomationRun CR: %w", err)
	}
	aclRep.CRApprovalDecision = syncedCR.Annotations[faberv1beta1.AnnotationApprovalDecision]
	aclRep.CRApprovalActor = syncedCR.Annotations[faberv1beta1.AnnotationApprovalActor]
	if syncedCR.Status.Approval != nil {
		aclRep.CRApprovalCount = len(syncedCR.Status.Approval.Approvals)
	}

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "offline-ownership-acl"
	}
	actionName := aclRep.FinalDecision
	if actionName == "" {
		actionName = "pending"
	}
	phase := faberv1beta1.RunPhaseWaitingApproval
	if cp.Decision == store.ApprovalDecisionApproved || cp.Decision == store.ApprovalDecisionRejected {
		phase = faberv1beta1.RunPhaseSucceeded
	}

	outBytes, marshalErr := json.Marshal(map[string]any{
		"action":                 actionName,
		"whoAmIAuthMode":         aclRep.WhoAmIAuthMode,
		"authzDeniedAuditCount":  aclRep.AuthzDeniedAuditCount,
		"authzDeniedMetricCount": aclRep.AuthzDeniedMetricCount,
		"finalDecision":          aclRep.FinalDecision,
		"finalApprovalCount":     aclRep.FinalApprovalCount,
		"requiredApprovals":      aclRep.RequiredApprovals,
		"finalDecidedBy":         aclRep.FinalDecidedBy,
	})
	if marshalErr != nil {
		outBytes = []byte(`{"action":"approved"}`)
	}

	rep = &CaseReport{
		Name:         c.Name,
		Description:  c.Description,
		PolicyName:   polName,
		Model:        model,
		LiveMode:     strings.TrimSpace(opts.LiveEndpoint) != "",
		Phase:        phase,
		Action:       actionName,
		Steps:        0,
		CostUSD:      0,
		DurationMs:   nowFn().Sub(start).Milliseconds(),
		OwnershipACL: aclRep,
		Output:       outBytes,
	}
	evaluateAssertions(c.Assertions, rep, nil, false)
	return rep, nil
}

func runMultiClusterFleetEvalCase(
	ctx context.Context,
	c Case,
	opts RunOptions,
	nowFn func() time.Time,
	start time.Time,
) (rep *CaseReport, retErr error) {
	spec := c.MultiClusterFleetEval
	if spec == nil {
		return nil, fmt.Errorf("eval: multiClusterFleetEval spec is nil")
	}

	baseTime := start.UTC()
	evalNow := func() time.Time { return baseTime }
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ns := strings.TrimSpace(spec.Namespace)
	if ns == "" {
		ns = "faber"
	}
	userHeader := strings.TrimSpace(spec.TrustedProxyUserHeader)
	if userHeader == "" {
		userHeader = "X-Remote-User"
	}
	groupsHeader := strings.TrimSpace(spec.TrustedProxyGroupsHeader)
	if groupsHeader == "" {
		groupsHeader = "X-Remote-Groups"
	}

	mcfRep := &MultiClusterFleetReport{
		ClusterProbes: make([]ClusterProbeResult, 0, len(spec.ClusterProbes)),
	}

	// 1. Build multi-cluster k8stool.Toolkit + TargetCluster CRs and execute probes.
	gvrListKinds := map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "pods"}:             "PodList",
		{Group: "", Version: "v1", Resource: "events"}:           "EventList",
		{Group: "", Version: "v1", Resource: "configmaps"}:       "ConfigMapList",
		{Group: "", Version: "v1", Resource: "services"}:         "ServiceList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:  "DeploymentList",
		{Group: "apps", Version: "v1", Resource: "statefulsets"}: "StatefulSetList",
	}

	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		return nil, fmt.Errorf("eval: init faber scheme: %w", err)
	}

	hubK8sObjs := make([]runtime.Object, 0, len(spec.TargetClusters))
	clusterClients := make(map[string]k8stool.ClusterClient, len(spec.TargetClusters))
	secretNames := make([]string, 0, len(spec.TargetClusters))

	checkedAt := metav1.NewTime(baseTime)
	for _, tcSpec := range spec.TargetClusters {
		dynObjs := make([]runtime.Object, 0, len(tcSpec.Objects))
		for idx, rawObj := range tcSpec.Objects {
			rawJSON, err := json.Marshal(rawObj)
			if err != nil {
				return nil, fmt.Errorf("eval: marshal targetCluster %q object[%d]: %w", tcSpec.Name, idx, err)
			}
			var u unstructured.Unstructured
			if err := u.UnmarshalJSON(rawJSON); err != nil {
				return nil, fmt.Errorf("eval: decode targetCluster %q object[%d]: %w", tcSpec.Name, idx, err)
			}
			dynObjs = append(dynObjs, &u)
		}
		remoteDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrListKinds, dynObjs...)
		remoteCS := k8sfake.NewClientset()

		clusterClients[tcSpec.Name] = k8stool.ClusterClient{
			DynamicClient:     remoteDyn,
			Clientset:         remoteCS,
			AllowedNamespaces: append([]string(nil), tcSpec.AllowedNamespaces...),
			DefaultNamespace:  strings.TrimSpace(tcSpec.DefaultNamespace),
		}

		serverURL := strings.TrimSpace(tcSpec.Server)
		if serverURL == "" {
			serverURL = fmt.Sprintf("https://%s.internal:6443", tcSpec.Name)
		}
		secName := strings.TrimSpace(tcSpec.SecretName)
		if secName == "" {
			secName = tcSpec.Name + "-token-secret"
		}
		secretNames = append(secretNames, secName)
		k8sVer := strings.TrimSpace(tcSpec.KubernetesVersion)
		if k8sVer == "" {
			k8sVer = "v1.34.12"
		}
		hubK8sObjs = append(hubK8sObjs, &faberv1beta1.TargetCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      tcSpec.Name,
				Namespace: ns,
			},
			Spec: faberv1beta1.TargetClusterSpec{
				APIServer: &faberv1beta1.TargetClusterAPIServer{
					URL:                  serverURL,
					BearerTokenSecretRef: &faberv1beta1.SecretKeyRef{Name: secName, Key: "token"},
				},
				DefaultNamespace:  strings.TrimSpace(tcSpec.DefaultNamespace),
				AllowedNamespaces: append([]string(nil), tcSpec.AllowedNamespaces...),
				Labels:            tcSpec.Labels,
			},
			Status: faberv1beta1.TargetClusterStatus{
				Ready:             true,
				KubernetesVersion: k8sVer,
				LastCheckedAt:     &checkedAt,
			},
		})
	}

	localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrListKinds)
	localCS := k8sfake.NewClientset()

	tk, err := k8stool.NewToolkit(k8stool.Config{
		DynamicClient:  localDyn,
		Clientset:      localCS,
		Scopes:         convertEvalK8sScopes(spec.Scopes),
		ClusterClients: clusterClients,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: init multi-cluster k8stool: %w", err)
	}

	for _, probe := range spec.ClusterProbes {
		var (
			rawOut   string
			probeErr error
		)
		if strings.TrimSpace(probe.Object) != "" {
			rawOut, probeErr = tk.Get(ctx, k8stool.GetArgs{
				Cluster:   probe.Cluster,
				APIGroup:  probe.APIGroup,
				Resource:  probe.Resource,
				Namespace: probe.Namespace,
				Name:      probe.Object,
			})
		} else {
			rawOut, probeErr = tk.List(ctx, k8stool.ListArgs{
				Cluster:   probe.Cluster,
				APIGroup:  probe.APIGroup,
				Resource:  probe.Resource,
				Namespace: probe.Namespace,
			})
		}
		pr := ClusterProbeResult{
			Name:      probe.Name,
			Cluster:   probe.Cluster,
			Resource:  probe.Resource,
			Namespace: probe.Namespace,
		}
		if probeErr == nil {
			pr.Outcome = "allowed"
			if strings.TrimSpace(probe.Object) != "" && strings.Contains(rawOut, probe.Object) {
				pr.MatchedObject = probe.Object
			}
		} else {
			pr.Error = probeErr.Error()
			switch {
			case errors.Is(probeErr, k8stool.ErrSecretAccessDenied):
				pr.Outcome = "secret_denied"
			case errors.Is(probeErr, k8stool.ErrUnknownCluster):
				pr.Outcome = "cluster_denied"
			case errors.Is(probeErr, k8stool.ErrScopeDenied) && strings.Contains(probeErr.Error(), "outside allowedNamespaces"):
				pr.Outcome = "namespace_denied"
			case errors.Is(probeErr, k8stool.ErrScopeDenied):
				pr.Outcome = "scope_denied"
			default:
				pr.Outcome = "error"
			}
		}
		mcfRep.ClusterProbes = append(mcfRep.ClusterProbes, pr)
	}

	// 2. Wire real Fleet Hub + Hub ui.Server + real Fleet Spoke + Spoke ui.Server.
	hubStore, err := store.Open(ctx, store.Config{Driver: store.DriverSQLite, SQLitePath: ":memory:"})
	if err != nil {
		return nil, fmt.Errorf("eval: open hub sqlite store: %w", err)
	}
	defer func() {
		if closeErr := hubStore.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("eval: close hub sqlite store: %w", closeErr)
		}
	}()

	spokeStore, err := store.Open(ctx, store.Config{Driver: store.DriverSQLite, SQLitePath: ":memory:"})
	if err != nil {
		return nil, fmt.Errorf("eval: open spoke sqlite store: %w", err)
	}
	defer func() {
		if closeErr := spokeStore.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("eval: close spoke sqlite store: %w", closeErr)
		}
	}()

	fl := spec.Fleet
	clusterID := strings.TrimSpace(fl.ClusterID)
	if clusterID == "" {
		clusterID = "spoke-eu"
	}
	spokeToken := strings.TrimSpace(fl.Token)
	if spokeToken == "" {
		spokeToken = "eval-fleet-spoke-token"
	}
	badToken := strings.TrimSpace(fl.BadToken)
	if badToken == "" {
		badToken = "wrong-spoke-token"
	}
	runID := strings.TrimSpace(fl.RunID)
	if runID == "" {
		runID = "spoke-run-1"
	}
	runName := strings.TrimSpace(fl.RunName)
	if runName == "" {
		runName = runID
	}
	runNS := strings.TrimSpace(fl.RunNamespace)
	if runNS == "" {
		runNS = "payments"
	}
	polName := strings.TrimSpace(fl.PolicyName)
	if polName == "" {
		polName = "payments-drift-fix"
	}

	hubMetrics := observability.NewMetrics()
	hubAudit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		return nil, fmt.Errorf("eval: init hub audit logger: %w", err)
	}
	spokeMetrics := observability.NewMetrics()
	spokeAudit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		return nil, fmt.Errorf("eval: init spoke audit logger: %w", err)
	}

	hubK8s := ctrlfake.NewClientBuilder().WithScheme(sch).WithRuntimeObjects(hubK8sObjs...).Build()

	hubSvc, err := fleet.NewHubService(fleet.HubConfig{
		Store:         hubStore,
		ClusterTokens: map[string]string{clusterID: spokeToken},
		Metrics:       hubMetrics,
		Audit:         hubAudit,
		Logger:        discardLogger,
		Now:           evalNow,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: init fleet HubService: %w", err)
	}

	hubSrv, err := ui.NewServer(ui.ServerConfig{
		Store:     hubStore,
		K8sReader: hubK8s,
		K8sClient: hubK8s,
		FleetRole: fleet.RoleHub,
		FleetHub:  hubSvc,
		Metrics:   hubMetrics,
		Audit:     hubAudit,
		Auth: ui.AuthConfig{
			Mode:                     ui.AuthModeNone,
			TrustedProxyUserHeader:   userHeader,
			TrustedProxyGroupsHeader: groupsHeader,
		},
		Now:    evalNow,
		Logger: discardLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: init hub ui.Server: %w", err)
	}

	hubHTTP := httptest.NewServer(hubSrv.Handler())
	defer hubHTTP.Close()

	// 2a. Verify GET /api/v1/clusters lists configured TargetClusters and never leaks secret names.
	clustersRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(clustersRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/clusters", nil))
	if clustersRec.Code == http.StatusOK {
		var views []ui.ClusterView
		if unmarshalErr := json.Unmarshal(clustersRec.Body.Bytes(), &views); unmarshalErr != nil {
			return nil, fmt.Errorf("eval: decode /api/v1/clusters: %w", unmarshalErr)
		}
		mcfRep.ClustersEndpointCount = len(views)
		noLeak := true
		bodyStr := clustersRec.Body.String()
		for _, secName := range secretNames {
			if secName != "" && strings.Contains(bodyStr, secName) {
				noLeak = false
				break
			}
		}
		mcfRep.ClustersEndpointNoSecretLeak = noLeak
	}

	// 2b. Verify POST /api/v1/fleet/ingest rejects bad spoke bearer token with HTTP 401.
	badIngestBytes, err := json.Marshal(fleet.IngestRequest{
		ClusterID: clusterID,
		SentAt:    baseTime,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: marshal bad-token ingest request: %w", err)
	}
	badReq := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/fleet/ingest", bytes.NewReader(badIngestBytes))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer "+badToken)
	badRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(badRec, badReq)
	mcfRep.BadTokenHTTPStatus = badRec.Code

	// 2c. Seed Spoke store and K8s CRs with a WaitingApproval run.
	spokeAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      polName,
			Namespace: runNS,
		},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: polName},
			Trust:       faberv1beta1.TrustLevelHITL,
		},
	}
	spokeRunCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runName,
			Namespace: runNS,
			Annotations: map[string]string{
				faberv1beta1.AnnotationRunID: runID,
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: polName},
			TriggerSource: "webhook",
			Actor:         strings.TrimSpace(fl.TriggeredBy),
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseWaitingApproval,
		},
	}
	spokeBuilder := ctrlfake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(spokeAuto, spokeRunCR)
	if approvers := evalApproversFromOwnerACL(fl.Owners); approvers != nil {
		spokeBuilder = spokeBuilder.WithObjects(&faberv1beta1.TrustPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      polName + "-trust",
				Namespace: runNS,
			},
			Spec: faberv1beta1.TrustPolicySpec{
				DefaultCeiling: faberv1beta1.TrustLevelHITL,
				Approvers:      approvers,
			},
		})
	}
	spokeK8s := spokeBuilder.Build()

	if err := spokeStore.CreateRun(ctx, &store.Run{
		ID:         runID,
		Namespace:  runNS,
		Name:       runName,
		PolicyName: polName,
		Phase:      string(faberv1beta1.RunPhaseWaitingApproval),
		StartedAt:  baseTime,
		UpdatedAt:  baseTime,
	}); err != nil {
		return nil, fmt.Errorf("eval: seed spoke run: %w", err)
	}
	reqApprovals := effectiveEvalMinApprovals(fl.Owners)
	if err := spokeStore.SaveCheckpoint(ctx, &store.Checkpoint{
		RunID:             runID,
		PolicyNamespace:   runNS,
		PolicyName:        polName,
		Decision:          store.ApprovalDecisionPending,
		RequiredApprovals: reqApprovals,
		ExpiresAt:         baseTime.Add(time.Hour),
		CreatedAt:         baseTime,
		UpdatedAt:         baseTime,
	}); err != nil {
		return nil, fmt.Errorf("eval: seed spoke checkpoint: %w", err)
	}

	spokeSrv, err := ui.NewServer(ui.ServerConfig{
		Store:     spokeStore,
		K8sReader: spokeK8s,
		K8sClient: spokeK8s,
		FleetRole: fleet.RoleSpoke,
		Metrics:   spokeMetrics,
		Audit:     spokeAudit,
		Now:       evalNow,
		Logger:    discardLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: init spoke ui.Server: %w", err)
	}

	spokeSyncer, err := fleet.NewSpokeSyncer(fleet.SpokeSyncerConfig{
		ClusterID:   clusterID,
		DisplayName: strings.TrimSpace(fl.DisplayName),
		Region:      strings.TrimSpace(fl.Region),
		Version:     strings.TrimSpace(fl.Version),
		HubURL:      hubHTTP.URL,
		Token:       spokeToken,
		Store:       spokeStore,
		Executor:    spokeSrv.FleetCommandExecutor(),
		HTTPClient:  hubHTTP.Client(),
		Metrics:     spokeMetrics,
		Audit:       spokeAudit,
		Logger:      discardLogger,
		Now:         evalNow,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: init fleet SpokeSyncer: %w", err)
	}

	// 2d. First Spoke -> Hub sync pushes cluster heartbeat and WaitingApproval run summary.
	if err := spokeSyncer.SyncOnce(ctx); err != nil {
		return nil, fmt.Errorf("eval: initial spoke SyncOnce: %w", err)
	}

	// Verify Hub lists spoke cluster online and synced WaitingApproval run.
	fcRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(fcRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/fleet/clusters", nil))
	if fcRec.Code == http.StatusOK {
		var clusters []store.FleetCluster
		if unmarshalErr := json.Unmarshal(fcRec.Body.Bytes(), &clusters); unmarshalErr == nil {
			for _, cl := range clusters {
				if cl.ClusterID == clusterID && cl.Status == store.FleetClusterStatusOnline {
					mcfRep.FleetClusterOnline = true
					break
				}
			}
		}
	}

	frRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(frRec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/fleet/runs?cluster="+clusterID+"&status=WaitingApproval", nil))
	if frRec.Code == http.StatusOK {
		var runs []store.FleetRunSummary
		if unmarshalErr := json.Unmarshal(frRec.Body.Bytes(), &runs); unmarshalErr == nil {
			for _, r := range runs {
				if r.ClusterID == clusterID && r.RunID == runID {
					mcfRep.FleetRunSynced = true
					break
				}
			}
		}
	}

	// 2e. Operator queues remote approve command on Hub with trusted-proxy verified identity.
	approveBody, err := json.Marshal(map[string]any{
		"comment": strings.TrimSpace(fl.ApproveComment),
		"reason":  strings.TrimSpace(fl.ApproveComment),
	})
	if err != nil {
		return nil, fmt.Errorf("eval: marshal fleet approve payload: %w", err)
	}
	approvePath := fmt.Sprintf("/api/v1/fleet/clusters/%s/runs/%s/approve", clusterID, runID)
	approveReq := httptest.NewRequestWithContext(ctx, http.MethodPost, approvePath, bytes.NewReader(approveBody))
	approveReq.Header.Set("Content-Type", "application/json")
	approveReq.Header.Set(ui.HeaderFaberOrigin, string(faberv1beta1.TriggerOriginCLI))
	if u := strings.TrimSpace(fl.ApproveUser); u != "" {
		approveReq.Header.Set(userHeader, u)
	}
	if len(fl.ApproveGroups) > 0 {
		approveReq.Header.Set(groupsHeader, strings.Join(fl.ApproveGroups, ","))
	}
	approveRec := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(approveRec, approveReq)
	mcfRep.FleetApproveHTTPStatus = approveRec.Code
	if approveRec.Code == http.StatusAccepted {
		var queuedCmd store.FleetCommand
		if unmarshalErr := json.Unmarshal(approveRec.Body.Bytes(), &queuedCmd); unmarshalErr == nil {
			mcfRep.FleetCommandID = queuedCmd.ID
		}
	}

	// 2f. Second Spoke -> Hub sync pulls the approve command, executes locally, and posts ack.
	if err := spokeSyncer.SyncOnce(ctx); err != nil {
		return nil, fmt.Errorf("eval: second spoke SyncOnce (pull/execute/ack): %w", err)
	}

	// 2g. Verify pending commands drained, Spoke checkpoint & CR approved, metrics & audit recorded.
	pendingAfter, err := hubStore.ListPendingFleetCommands(ctx, clusterID, 50)
	if err != nil {
		return nil, fmt.Errorf("eval: list pending fleet commands after ack: %w", err)
	}
	mcfRep.FleetPendingCommandsAfterAck = len(pendingAfter)

	spokeCP, err := spokeStore.GetCheckpoint(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("eval: get spoke checkpoint after fleet approve: %w", err)
	}
	mcfRep.SpokeCheckpointDecision = string(spokeCP.Decision)
	mcfRep.SpokeCheckpointDecidedBy = spokeCP.DecidedBy

	var updatedSpokeCR faberv1beta1.AutomationRun
	if err := spokeK8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: runName}, &updatedSpokeCR); err != nil {
		return nil, fmt.Errorf("eval: get spoke AutomationRun CR after fleet approve: %w", err)
	}
	mcfRep.SpokeCRApprovalDecision = updatedSpokeCR.Annotations[faberv1beta1.AnnotationApprovalDecision]
	mcfRep.SpokeCRApprovalActor = updatedSpokeCR.Annotations[faberv1beta1.AnnotationApprovalActor]

	mcfRep.FleetClustersOnlineMetric = int(testutil.ToFloat64(hubMetrics.FleetClustersOnline))
	mcfRep.FleetCommandsQueuedMetric = int(testutil.ToFloat64(hubMetrics.FleetCommandsTotal.WithLabelValues(store.FleetCommandActionApprove, "queued")))
	mcfRep.FleetCommandsAckedMetric = int(testutil.ToFloat64(hubMetrics.FleetCommandsTotal.WithLabelValues(store.FleetCommandActionApprove, store.FleetCommandStatusAcked)))
	mcfRep.FleetCommandAcked = mcfRep.FleetCommandID != "" &&
		mcfRep.FleetPendingCommandsAfterAck == 0 &&
		mcfRep.FleetCommandsAckedMetric >= 1

	hubQueuedAudits, err := hubAudit.Query(observability.AuditQuery{
		EventType: observability.AuditEventFleetCommandQueued,
		Limit:     100,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: query hub fleet.command.queued audits: %w", err)
	}
	hubExecAudits, err := hubAudit.Query(observability.AuditQuery{
		EventType: observability.AuditEventFleetCommandExecuted,
		Limit:     100,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: query hub fleet.command.executed audits: %w", err)
	}
	spokeExecAudits, err := spokeAudit.Query(observability.AuditQuery{
		EventType: observability.AuditEventFleetCommandExecuted,
		Limit:     100,
	})
	if err != nil {
		return nil, fmt.Errorf("eval: query spoke fleet.command.executed audits: %w", err)
	}
	mcfRep.HubFleetAuditEventCount = len(hubQueuedAudits) + len(hubExecAudits)
	mcfRep.SpokeFleetAuditEventCount = len(spokeExecAudits)

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = "offline-multicluster-fleet"
	}
	actionName := "fleet_approve"
	outBytes, marshalErr := json.Marshal(map[string]any{
		"action":                       actionName,
		"clustersEndpointCount":        mcfRep.ClustersEndpointCount,
		"clustersEndpointNoSecretLeak": mcfRep.ClustersEndpointNoSecretLeak,
		"fleetClusterOnline":           mcfRep.FleetClusterOnline,
		"fleetRunSynced":               mcfRep.FleetRunSynced,
		"fleetCommandAcked":            mcfRep.FleetCommandAcked,
		"spokeCheckpointDecision":      mcfRep.SpokeCheckpointDecision,
		"spokeCheckpointDecidedBy":     mcfRep.SpokeCheckpointDecidedBy,
	})
	if marshalErr != nil {
		outBytes = []byte(`{"action":"fleet_approve"}`)
	}

	rep = &CaseReport{
		Name:              c.Name,
		Description:       c.Description,
		PolicyName:        polName,
		Model:             model,
		LiveMode:          strings.TrimSpace(opts.LiveEndpoint) != "",
		Phase:             faberv1beta1.RunPhaseSucceeded,
		Action:            actionName,
		Steps:             0,
		CostUSD:           0,
		DurationMs:        nowFn().Sub(start).Milliseconds(),
		MultiClusterFleet: mcfRep,
		Output:            outBytes,
	}
	evaluateAssertions(c.Assertions, rep, nil, false)
	return rep, nil
}

func evaluateV160Assertions(want CaseAssertions, rep *CaseReport, add func(name string, passed bool, msg string)) {
	evaluateOwnershipACLAssertions(want, rep, add)
	evaluateMultiClusterFleetAssertions(want, rep, add)
}

func evaluateOwnershipACLAssertions(want CaseAssertions, rep *CaseReport, add func(name string, passed bool, msg string)) {
	acl := rep.OwnershipACL

	if strings.TrimSpace(want.ExpectWhoAmIAuthMode) != "" {
		if acl == nil {
			add("expectWhoAmIAuthMode", false, "ownershipAcl report is nil")
		} else {
			ok := acl.WhoAmIAuthMode == strings.TrimSpace(want.ExpectWhoAmIAuthMode)
			add("expectWhoAmIAuthMode", ok, fmt.Sprintf("whoAmIAuthMode=%q (want %q)", acl.WhoAmIAuthMode, want.ExpectWhoAmIAuthMode))
		}
	}

	if want.ExpectWhoAmITrustedProxy != nil {
		if acl == nil {
			add("expectWhoAmITrustedProxy", false, "ownershipAcl report is nil")
		} else {
			ok := acl.WhoAmITrustedProxy == *want.ExpectWhoAmITrustedProxy
			add("expectWhoAmITrustedProxy", ok, fmt.Sprintf("whoAmITrustedProxy=%t (want %t)", acl.WhoAmITrustedProxy, *want.ExpectWhoAmITrustedProxy))
		}
	}

	if strings.TrimSpace(want.ExpectWhoAmISubject) != "" {
		if acl == nil {
			add("expectWhoAmISubject", false, "ownershipAcl report is nil")
		} else {
			ok := acl.WhoAmISubject == strings.TrimSpace(want.ExpectWhoAmISubject)
			add("expectWhoAmISubject", ok, fmt.Sprintf("whoAmISubject=%q (want %q)", acl.WhoAmISubject, want.ExpectWhoAmISubject))
		}
	}

	if len(want.ExpectedACLStepStatuses) > 0 {
		if acl == nil {
			add("expectedAclStepStatuses", false, "ownershipAcl report is nil")
		} else {
			byStep := make(map[string]int, len(acl.Steps))
			for _, st := range acl.Steps {
				byStep[st.Name] = st.HTTPStatus
			}
			keys := make([]string, 0, len(want.ExpectedACLStepStatuses))
			for k := range want.ExpectedACLStepStatuses {
				keys = append(keys, k)
			}
			sortStrings(keys)
			for _, stepName := range keys {
				wantStatus := want.ExpectedACLStepStatuses[stepName]
				gotStatus, found := byStep[stepName]
				ok := found && gotStatus == wantStatus
				msg := fmt.Sprintf("step %s status=%d (want %d)", stepName, gotStatus, wantStatus)
				if !found {
					msg = fmt.Sprintf("step %s not executed (want status %d)", stepName, wantStatus)
				}
				add("expectedAclStepStatus."+stepName, ok, msg)
			}
		}
	}

	if want.ExpectAuthzDeniedAuditMin > 0 {
		if acl == nil {
			add("expectAuthzDeniedAuditMin", false, "ownershipAcl report is nil")
		} else {
			ok := acl.AuthzDeniedAuditCount >= want.ExpectAuthzDeniedAuditMin
			add("expectAuthzDeniedAuditMin", ok, fmt.Sprintf("authzDeniedAuditCount=%d (min %d)", acl.AuthzDeniedAuditCount, want.ExpectAuthzDeniedAuditMin))
		}
	}

	if want.ExpectAuthzDeniedMetricMin > 0 {
		if acl == nil {
			add("expectAuthzDeniedMetricMin", false, "ownershipAcl report is nil")
		} else {
			ok := acl.AuthzDeniedMetricCount >= want.ExpectAuthzDeniedMetricMin
			add("expectAuthzDeniedMetricMin", ok, fmt.Sprintf("authzDeniedMetricCount=%d (min %d)", acl.AuthzDeniedMetricCount, want.ExpectAuthzDeniedMetricMin))
		}
	}

	for _, wantReason := range want.ExpectAuthzDeniedReasons {
		label := "expectAuthzDeniedReason." + wantReason
		if acl == nil {
			add(label, false, "ownershipAcl report is nil")
		} else {
			found := slices.Contains(acl.AuthzDeniedReasons, wantReason)
			add(label, found, fmt.Sprintf("authzDeniedReasons=%v (want %q)", acl.AuthzDeniedReasons, wantReason))
		}
	}

	if strings.TrimSpace(want.ExpectFinalApprovalDecision) != "" {
		if acl == nil {
			add("expectFinalApprovalDecision", false, "ownershipAcl report is nil")
		} else {
			ok := acl.FinalDecision == strings.TrimSpace(want.ExpectFinalApprovalDecision)
			add("expectFinalApprovalDecision", ok, fmt.Sprintf("finalDecision=%q (want %q)", acl.FinalDecision, want.ExpectFinalApprovalDecision))
		}
	}

	if want.ExpectFinalApprovalCount != nil {
		if acl == nil {
			add("expectFinalApprovalCount", false, "ownershipAcl report is nil")
		} else {
			ok := acl.FinalApprovalCount == *want.ExpectFinalApprovalCount
			add("expectFinalApprovalCount", ok, fmt.Sprintf("finalApprovalCount=%d (want %d)", acl.FinalApprovalCount, *want.ExpectFinalApprovalCount))
		}
	}

	if want.ExpectRequiredApprovals != nil {
		if acl == nil {
			add("expectRequiredApprovals", false, "ownershipAcl report is nil")
		} else {
			ok := acl.RequiredApprovals == *want.ExpectRequiredApprovals
			add("expectRequiredApprovals", ok, fmt.Sprintf("requiredApprovals=%d (want %d)", acl.RequiredApprovals, *want.ExpectRequiredApprovals))
		}
	}

	if strings.TrimSpace(want.ExpectFinalDecidedBy) != "" {
		if acl == nil {
			add("expectFinalDecidedBy", false, "ownershipAcl report is nil")
		} else {
			ok := acl.FinalDecidedBy == strings.TrimSpace(want.ExpectFinalDecidedBy)
			add("expectFinalDecidedBy", ok, fmt.Sprintf("finalDecidedBy=%q (want %q)", acl.FinalDecidedBy, want.ExpectFinalDecidedBy))
		}
	}

	if strings.TrimSpace(want.ExpectCRApprovalDecision) != "" {
		if acl == nil {
			add("expectCrApprovalDecision", false, "ownershipAcl report is nil")
		} else {
			ok := acl.CRApprovalDecision == strings.TrimSpace(want.ExpectCRApprovalDecision)
			add("expectCrApprovalDecision", ok, fmt.Sprintf("crApprovalDecision=%q (want %q)", acl.CRApprovalDecision, want.ExpectCRApprovalDecision))
		}
	}

	if strings.TrimSpace(want.ExpectCRApprovalActor) != "" {
		if acl == nil {
			add("expectCrApprovalActor", false, "ownershipAcl report is nil")
		} else {
			ok := acl.CRApprovalActor == strings.TrimSpace(want.ExpectCRApprovalActor)
			add("expectCrApprovalActor", ok, fmt.Sprintf("crApprovalActor=%q (want %q)", acl.CRApprovalActor, want.ExpectCRApprovalActor))
		}
	}
}

func evaluateMultiClusterFleetAssertions(want CaseAssertions, rep *CaseReport, add func(name string, passed bool, msg string)) {
	mcf := rep.MultiClusterFleet

	if len(want.ExpectedClusterProbeStatuses) > 0 {
		if mcf == nil {
			add("expectedClusterProbeStatuses", false, "multiClusterFleet report is nil")
		} else {
			byName := make(map[string]ClusterProbeResult, len(mcf.ClusterProbes))
			for _, p := range mcf.ClusterProbes {
				byName[p.Name] = p
			}
			keys := make([]string, 0, len(want.ExpectedClusterProbeStatuses))
			for k := range want.ExpectedClusterProbeStatuses {
				keys = append(keys, k)
			}
			sortStrings(keys)
			for _, name := range keys {
				wantOutcome := want.ExpectedClusterProbeStatuses[name]
				got, found := byName[name]
				ok := found && got.Outcome == wantOutcome
				msg := fmt.Sprintf("probe %s outcome=%q (want %q)", name, got.Outcome, wantOutcome)
				if !found {
					msg = fmt.Sprintf("probe %s not executed (want %q)", name, wantOutcome)
				} else if !ok && got.Error != "" {
					msg += " err=" + got.Error
				}
				add("expectedClusterProbe."+name, ok, msg)
			}
		}
	}

	if want.ExpectClustersEndpointCount != nil {
		if mcf == nil {
			add("expectClustersEndpointCount", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.ClustersEndpointCount == *want.ExpectClustersEndpointCount
			add("expectClustersEndpointCount", ok, fmt.Sprintf("clustersEndpointCount=%d (want %d)", mcf.ClustersEndpointCount, *want.ExpectClustersEndpointCount))
		}
	}

	if want.ExpectClustersEndpointNoSecretLeak != nil {
		if mcf == nil {
			add("expectClustersEndpointNoSecretLeak", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.ClustersEndpointNoSecretLeak == *want.ExpectClustersEndpointNoSecretLeak
			add("expectClustersEndpointNoSecretLeak", ok, fmt.Sprintf("clustersEndpointNoSecretLeak=%t", mcf.ClustersEndpointNoSecretLeak))
		}
	}

	if want.ExpectBadTokenStatus != nil {
		if mcf == nil {
			add("expectBadTokenStatus", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.BadTokenHTTPStatus == *want.ExpectBadTokenStatus
			add("expectBadTokenStatus", ok, fmt.Sprintf("badTokenHttpStatus=%d (want %d)", mcf.BadTokenHTTPStatus, *want.ExpectBadTokenStatus))
		}
	}

	if want.ExpectFleetClusterOnline != nil {
		if mcf == nil {
			add("expectFleetClusterOnline", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.FleetClusterOnline == *want.ExpectFleetClusterOnline
			add("expectFleetClusterOnline", ok, fmt.Sprintf("fleetClusterOnline=%t", mcf.FleetClusterOnline))
		}
	}

	if want.ExpectFleetRunSynced != nil {
		if mcf == nil {
			add("expectFleetRunSynced", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.FleetRunSynced == *want.ExpectFleetRunSynced
			add("expectFleetRunSynced", ok, fmt.Sprintf("fleetRunSynced=%t", mcf.FleetRunSynced))
		}
	}

	if want.ExpectFleetApproveHTTPStatus != nil {
		if mcf == nil {
			add("expectFleetApproveHttpStatus", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.FleetApproveHTTPStatus == *want.ExpectFleetApproveHTTPStatus
			add("expectFleetApproveHttpStatus", ok, fmt.Sprintf("fleetApproveHttpStatus=%d (want %d)", mcf.FleetApproveHTTPStatus, *want.ExpectFleetApproveHTTPStatus))
		}
	}

	if want.ExpectFleetCommandAcked != nil {
		if mcf == nil {
			add("expectFleetCommandAcked", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.FleetCommandAcked == *want.ExpectFleetCommandAcked
			add("expectFleetCommandAcked", ok, fmt.Sprintf("fleetCommandAcked=%t", mcf.FleetCommandAcked))
		}
	}

	if want.ExpectFleetPendingCommandsAfterAck != nil {
		if mcf == nil {
			add("expectFleetPendingCommandsAfterAck", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.FleetPendingCommandsAfterAck == *want.ExpectFleetPendingCommandsAfterAck
			add("expectFleetPendingCommandsAfterAck", ok, fmt.Sprintf("fleetPendingCommandsAfterAck=%d (want %d)", mcf.FleetPendingCommandsAfterAck, *want.ExpectFleetPendingCommandsAfterAck))
		}
	}

	if strings.TrimSpace(want.ExpectSpokeCheckpointDecision) != "" {
		if mcf == nil {
			add("expectSpokeCheckpointDecision", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.SpokeCheckpointDecision == strings.TrimSpace(want.ExpectSpokeCheckpointDecision)
			add("expectSpokeCheckpointDecision", ok, fmt.Sprintf("spokeCheckpointDecision=%q (want %q)", mcf.SpokeCheckpointDecision, want.ExpectSpokeCheckpointDecision))
		}
	}

	if strings.TrimSpace(want.ExpectSpokeCheckpointDecidedBy) != "" {
		if mcf == nil {
			add("expectSpokeCheckpointDecidedBy", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.SpokeCheckpointDecidedBy == strings.TrimSpace(want.ExpectSpokeCheckpointDecidedBy)
			add("expectSpokeCheckpointDecidedBy", ok, fmt.Sprintf("spokeCheckpointDecidedBy=%q (want %q)", mcf.SpokeCheckpointDecidedBy, want.ExpectSpokeCheckpointDecidedBy))
		}
	}

	if strings.TrimSpace(want.ExpectSpokeCRApprovalDecision) != "" {
		if mcf == nil {
			add("expectSpokeCrApprovalDecision", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.SpokeCRApprovalDecision == strings.TrimSpace(want.ExpectSpokeCRApprovalDecision)
			add("expectSpokeCrApprovalDecision", ok, fmt.Sprintf("spokeCrApprovalDecision=%q (want %q)", mcf.SpokeCRApprovalDecision, want.ExpectSpokeCRApprovalDecision))
		}
	}

	if strings.TrimSpace(want.ExpectSpokeCRApprovalActor) != "" {
		if mcf == nil {
			add("expectSpokeCrApprovalActor", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.SpokeCRApprovalActor == strings.TrimSpace(want.ExpectSpokeCRApprovalActor)
			add("expectSpokeCrApprovalActor", ok, fmt.Sprintf("spokeCrApprovalActor=%q (want %q)", mcf.SpokeCRApprovalActor, want.ExpectSpokeCRApprovalActor))
		}
	}

	if want.ExpectFleetClustersOnlineMetric != nil {
		if mcf == nil {
			add("expectFleetClustersOnlineMetric", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.FleetClustersOnlineMetric == *want.ExpectFleetClustersOnlineMetric
			add("expectFleetClustersOnlineMetric", ok, fmt.Sprintf("fleetClustersOnlineMetric=%d (want %d)", mcf.FleetClustersOnlineMetric, *want.ExpectFleetClustersOnlineMetric))
		}
	}

	if want.ExpectFleetCommandsAckedMetricMin > 0 {
		if mcf == nil {
			add("expectFleetCommandsAckedMetricMin", false, "multiClusterFleet report is nil")
		} else {
			ok := mcf.FleetCommandsAckedMetric >= want.ExpectFleetCommandsAckedMetricMin
			add("expectFleetCommandsAckedMetricMin", ok, fmt.Sprintf("fleetCommandsAckedMetric=%d (min %d)", mcf.FleetCommandsAckedMetric, want.ExpectFleetCommandsAckedMetricMin))
		}
	}

	if want.ExpectFleetAuditEventsMin > 0 {
		if mcf == nil {
			add("expectFleetAuditEventsMin", false, "multiClusterFleet report is nil")
		} else {
			total := mcf.HubFleetAuditEventCount + mcf.SpokeFleetAuditEventCount
			ok := total >= want.ExpectFleetAuditEventsMin
			add("expectFleetAuditEventsMin", ok, fmt.Sprintf("fleetAuditEvents=%d (hub=%d spoke=%d min=%d)", total, mcf.HubFleetAuditEventCount, mcf.SpokeFleetAuditEventCount, want.ExpectFleetAuditEventsMin))
		}
	}
}
