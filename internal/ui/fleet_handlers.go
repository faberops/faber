package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/fleet"
	"github.com/faberops/faber/internal/store"
)

// ClusterView is the safe, read-only API representation of a TargetCluster CR.
// It never exposes Secret names, keys, or credential data.
type ClusterView struct {
	Name              string             `json:"name"`
	Namespace         string             `json:"namespace"`
	Mode              string             `json:"mode"`
	Endpoint          string             `json:"endpoint,omitempty"`
	ReadOnly          bool               `json:"readOnly"`
	DefaultNamespace  string             `json:"defaultNamespace,omitempty"`
	AllowedNamespaces []string           `json:"allowedNamespaces,omitempty"`
	Ready             bool               `json:"ready"`
	KubernetesVersion string             `json:"kubernetesVersion,omitempty"`
	LastCheckedAt     *metav1.Time       `json:"lastCheckedAt,omitempty"`
	Labels            map[string]string  `json:"labels,omitempty"`
	Conditions        []metav1.Condition `json:"conditions,omitempty"`
	CreationTimestamp metav1.Time        `json:"creationTimestamp"`
}

// FleetDecisionRequest is the optional JSON payload accepted by
// POST /api/v1/fleet/clusters/{clusterId}/runs/{runId}/approve and /reject.
type FleetDecisionRequest struct {
	Actor   string `json:"actor,omitempty"`
	Comment string `json:"comment,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (s *Server) handleListClusters(w http.ResponseWriter, r *http.Request) {
	reqNS := strings.TrimSpace(r.URL.Query().Get("namespace"))
	targetNamespaces, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "targetclusters", reqNS)
	if code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if s.k8sReader == nil {
		s.writeJSON(w, http.StatusOK, []ClusterView{})
		return
	}

	items := make([]ClusterView, 0)
	for _, ns := range targetNamespaces {
		var list faberv1alpha1.TargetClusterList
		if err := s.k8sReader.List(r.Context(), &list, listOptionsForNamespace(ns)...); err != nil {
			s.logger.Error("list TargetClusters failed", slog.String("namespace", ns), slog.Any("error", err))
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list target clusters"})
			return
		}
		for i := range list.Items {
			items = append(items, buildClusterView(&list.Items[i]))
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})
	s.writeJSON(w, http.StatusOK, items)
}

func buildClusterView(tc *faberv1alpha1.TargetCluster) ClusterView {
	mode := "kubeconfig"
	endpoint := ""
	if tc.Spec.Endpoint != nil {
		mode = "endpoint"
		endpoint = sanitizeClusterEndpoint(tc.Spec.Endpoint.Server)
	}
	var allowedNS []string
	if len(tc.Spec.AllowedNamespaces) > 0 {
		allowedNS = append([]string(nil), tc.Spec.AllowedNamespaces...)
	}
	var labels map[string]string
	if len(tc.Spec.Labels) > 0 {
		labels = make(map[string]string, len(tc.Spec.Labels))
		for k, v := range tc.Spec.Labels {
			labels[k] = v
		}
	}
	var conds []metav1.Condition
	if len(tc.Status.Conditions) > 0 {
		conds = append([]metav1.Condition(nil), tc.Status.Conditions...)
	}
	return ClusterView{
		Name:              tc.Name,
		Namespace:         tc.Namespace,
		Mode:              mode,
		Endpoint:          endpoint,
		ReadOnly:          tc.Spec.EffectiveReadOnly(),
		DefaultNamespace:  strings.TrimSpace(tc.Spec.DefaultNamespace),
		AllowedNamespaces: allowedNS,
		Ready:             tc.Status.Ready,
		KubernetesVersion: strings.TrimSpace(tc.Status.KubernetesVersion),
		LastCheckedAt:     tc.Status.LastCheckedAt.DeepCopy(),
		Labels:            labels,
		Conditions:        conds,
		CreationTimestamp: tc.CreationTimestamp,
	}
}

func sanitizeClusterEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	parsed.User = nil
	return parsed.String()
}

func (s *Server) isFleetHub() bool {
	return s.fleetRole == fleet.RoleHub && s.fleetHub != nil
}

func (s *Server) writeFleetNotHub(w http.ResponseWriter) {
	role := string(s.fleetRole)
	if role == "" {
		role = string(fleet.RoleStandalone)
	}
	s.writeJSON(w, http.StatusNotImplemented, map[string]string{
		"error": fmt.Sprintf("federated fleet hub is not enabled (fleet role is %q)", role),
	})
}

func (s *Server) handleFleetIngest(w http.ResponseWriter, r *http.Request) {
	if !s.isFleetHub() {
		s.writeFleetNotHub(w)
		return
	}
	s.fleetHub.ServeIngestHTTP(w, r)
}

func (s *Server) handleFleetCommandAck(w http.ResponseWriter, r *http.Request) {
	if !s.isFleetHub() {
		s.writeFleetNotHub(w)
		return
	}
	s.fleetHub.ServeAckHTTP(w, r)
}

func (s *Server) handleFleetListClusters(w http.ResponseWriter, r *http.Request) {
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "remediationruns", ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if !s.isFleetHub() {
		s.writeFleetNotHub(w)
		return
	}
	clusters, err := s.fleetHub.ListClusters(r.Context())
	if err != nil {
		s.logger.Error("list fleet clusters failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list fleet clusters"})
		return
	}
	if clusters == nil {
		clusters = []store.FleetCluster{}
	}
	s.writeJSON(w, http.StatusOK, clusters)
}

func (s *Server) handleFleetListRuns(w http.ResponseWriter, r *http.Request) {
	if _, code, msg := s.authorizeAndResolveListNamespaces(r.Context(), "remediationruns", ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if !s.isFleetHub() {
		s.writeFleetNotHub(w)
		return
	}

	q := r.URL.Query()
	clusterFilter := strings.TrimSpace(q.Get("cluster"))
	statusFilter := strings.TrimSpace(q.Get("status"))
	if statusFilter == "" {
		statusFilter = strings.TrimSpace(q.Get("phase"))
	}
	approvalFilter := strings.TrimSpace(q.Get("approvalState"))
	policyFilter := strings.TrimSpace(q.Get("policy"))
	namespaceFilter := strings.TrimSpace(q.Get("namespace"))

	limit := 100
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be a positive integer"})
			return
		}
		if parsed > 500 {
			parsed = 500
		}
		limit = parsed
	}

	storeLimit := limit
	if policyFilter != "" || namespaceFilter != "" {
		// Fetch broader set before post-filtering by policy/namespace so limit applies accurately.
		storeLimit = 1000
	}

	runs, err := s.fleetHub.ListRuns(r.Context(), store.FleetRunFilter{
		ClusterID:     clusterFilter,
		Phase:         statusFilter,
		ApprovalState: approvalFilter,
		Limit:         storeLimit,
	})
	if err != nil {
		s.logger.Error("list fleet runs failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list fleet runs"})
		return
	}

	out := make([]store.FleetRunSummary, 0, min(len(runs), limit))
	for i := range runs {
		if policyFilter != "" && runs[i].PolicyName != policyFilter {
			continue
		}
		if namespaceFilter != "" && runs[i].Namespace != namespaceFilter {
			continue
		}
		out = append(out, runs[i])
		if len(out) >= limit {
			break
		}
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleFleetApproveRun(w http.ResponseWriter, r *http.Request) {
	s.handleFleetRunDecision(w, r, store.FleetCommandActionApprove)
}

func (s *Server) handleFleetRejectRun(w http.ResponseWriter, r *http.Request) {
	s.handleFleetRunDecision(w, r, store.FleetCommandActionReject)
}

func (s *Server) handleFleetRunDecision(w http.ResponseWriter, r *http.Request, action string) {
	targetNS := ""
	if len(s.watchNamespaces) > 0 {
		targetNS = s.watchNamespaces[0]
	}
	if code, msg := s.auth.authorizeMutation(r.Context(), "update", targetNS, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	if !s.isFleetHub() {
		s.writeFleetNotHub(w)
		return
	}

	clusterID := strings.TrimSpace(r.PathValue("clusterId"))
	runID := strings.TrimSpace(r.PathValue("runId"))
	if clusterID == "" || runID == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "clusterId and runId are required"})
		return
	}

	var req FleetDecisionRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	principal, verified := PrincipalFromContext(r.Context())
	actor := strings.TrimSpace(req.Actor)
	var groups []string
	if s.auth != nil && s.auth.enforcesVerifiedIdentity() {
		if !verified || strings.TrimSpace(principal.Subject) == "" {
			s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		actor = strings.TrimSpace(principal.Subject)
		groups = principal.Groups
	} else if verified && strings.TrimSpace(principal.Subject) != "" {
		actor = strings.TrimSpace(principal.Subject)
		groups = principal.Groups
	}
	if actor == "" {
		actor = "operator"
	}

	groupsJSON := "[]"
	if len(groups) > 0 {
		if b, err := json.Marshal(groups); err == nil {
			groupsJSON = string(b)
		}
	}

	comment := strings.TrimSpace(req.Comment)
	reason := strings.TrimSpace(req.Reason)
	if comment == "" && reason != "" {
		comment = reason
	}
	if reason == "" && comment != "" {
		reason = comment
	}

	cmd := &store.FleetCommand{
		ID:         uuid.NewString(),
		ClusterID:  clusterID,
		RunID:      runID,
		Action:     action,
		Actor:      actor,
		GroupsJSON: groupsJSON,
		Comment:    comment,
		Reason:     reason,
		Status:     store.FleetCommandStatusPending,
		CreatedAt:  s.now().UTC(),
	}
	if err := s.fleetHub.QueueCommand(r.Context(), cmd); err != nil {
		s.logger.Error("queue fleet command failed",
			slog.String("cluster_id", clusterID),
			slog.String("run_id", runID),
			slog.String("action", action),
			slog.Any("error", err),
		)
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusAccepted, cmd)
}

// FleetCommandExecutor returns a fleet.CommandExecutor wired to this Server's
// local ACL-enforced approve, reject, pause, and resume logic for Spoke mode.
func (s *Server) FleetCommandExecutor() fleet.CommandExecutor {
	return fleet.CommandExecutorFuncs{
		ApproveFunc: func(ctx context.Context, cmd store.FleetCommand) (string, error) {
			return s.executeFleetApprovalCommand(ctx, cmd, store.ApprovalDecisionApproved)
		},
		RejectFunc: func(ctx context.Context, cmd store.FleetCommand) (string, error) {
			return s.executeFleetApprovalCommand(ctx, cmd, store.ApprovalDecisionRejected)
		},
		PauseFunc: func(ctx context.Context, cmd store.FleetCommand) (string, error) {
			st, err := s.setSystemPauseInternal(ctx, true, cmd.Reason, cmd.Actor, faberv1alpha1.TriggerOriginAPI)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("system paused by %s", st.Actor), nil
		},
		ResumeFunc: func(ctx context.Context, cmd store.FleetCommand) (string, error) {
			st, err := s.setSystemPauseInternal(ctx, false, cmd.Reason, cmd.Actor, faberv1alpha1.TriggerOriginAPI)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("system resumed by %s", st.Actor), nil
		},
	}
}

func (s *Server) executeFleetApprovalCommand(ctx context.Context, cmd store.FleetCommand, decision store.ApprovalDecision) (string, error) {
	runID := strings.TrimSpace(cmd.RunID)
	if runID == "" {
		return "", errors.New("fleet command runId is required")
	}
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return "", fmt.Errorf("fetch run %q: %w", runID, err)
	}

	actor := strings.TrimSpace(cmd.Actor)
	var groups []string
	if trimmed := strings.TrimSpace(cmd.GroupsJSON); trimmed != "" && trimmed != "[]" {
		if err := json.Unmarshal([]byte(trimmed), &groups); err != nil {
			s.logger.Warn("decode fleet command groupsJson failed",
				slog.String("command_id", cmd.ID),
				slog.Any("error", err),
			)
		}
	}
	verified := actor != ""
	email := ""
	if strings.Contains(actor, "@") {
		email = actor
	}
	principal := Principal{
		Subject:  actor,
		Email:    email,
		Groups:   groups,
		AuthMode: AuthMode("fleet"),
	}
	if actor == "" {
		actor = "operator"
	}

	comment := strings.TrimSpace(cmd.Comment)
	if comment == "" {
		comment = strings.TrimSpace(cmd.Reason)
	}

	resp, status, errPayload := s.processApprovalDecision(
		ctx,
		run,
		decision,
		actor,
		principal,
		verified,
		comment,
		faberv1alpha1.TriggerOriginAPI,
	)
	if errPayload != nil {
		return "", fmt.Errorf("fleet %s denied/failed (http %d): %v", decision, status, errPayload["error"])
	}
	if resp.PendingQuorum {
		return fmt.Sprintf("approval vote recorded (%d/%d)", len(resp.Approvals), resp.RequiredApprovals), nil
	}
	return fmt.Sprintf("run %s %s by %s", resp.RunID, resp.Decision, resp.DecidedBy), nil
}
