package ui

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/trust"
	"github.com/faberops/faber/internal/store"
)

// PromoteTrustRequest is the optional JSON payload accepted by
// POST /api/v1/policies/{name}/trust/promote and
// POST /api/v1/automations/{name}/trust/promote.
type PromoteTrustRequest struct {
	Namespace string `json:"namespace,omitempty"`
	Action    string `json:"action,omitempty"`
	Level     string `json:"level,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// PromotedActionTrust describes one Automation action's updated trust status.
type PromotedActionTrust struct {
	Action         string                  `json:"action"`
	PreviousEarned faberv1beta1.TrustLevel `json:"previousEarned"`
	Earned         faberv1beta1.TrustLevel `json:"earned"`
	Effective      faberv1beta1.TrustLevel `json:"effective"`
	Reason         string                  `json:"reason,omitempty"`
}

// PromoteTrustResponse is returned by POST /api/v1/policies/{name}/trust/promote
// and POST /api/v1/automations/{name}/trust/promote.
type PromoteTrustResponse struct {
	Promoted   bool                  `json:"promoted"`
	Automation string                `json:"automation"`
	Namespace  string                `json:"namespace"`
	Actions    []PromotedActionTrust `json:"actions"`
}

func (s *Server) handlePromoteTrust(w http.ResponseWriter, r *http.Request) {
	if s.k8sClient == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes client is not configured for write operations"})
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "automation name is required"})
		return
	}

	var req PromoteTrustRequest
	if err := decodeOptionalJSONBody(r.Body, &req); err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	if ns == "" {
		ns = strings.TrimSpace(req.Namespace)
	}

	auto, status, errPayload := s.resolvePolicy(r.Context(), name, ns)
	if errPayload != nil {
		s.writeJSON(w, status, errPayload)
		return
	}

	if len(s.watchNamespaces) > 0 && !s.isWatchedNamespace(auto.Namespace) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("namespace %q is not watched by this controller", auto.Namespace)})
		return
	}

	if code, msg := s.auth.authorizeMutation(r.Context(), "update", auto.Namespace, ""); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	principal, verified := PrincipalFromContext(r.Context())
	actor := s.resolveRequestActor(r.Context())
	if code, msg := s.authorizePolicyOwner(r.Context(), auto, "trust_promote", principal, verified, actor); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	if auto.Spec.PlaybookRef == nil || strings.TrimSpace(auto.Spec.PlaybookRef.Name) == "" {
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "automation does not reference a cluster Playbook resource"})
		return
	}

	var pb faberv1beta1.Playbook
	pbKey := types.NamespacedName{Namespace: auto.Namespace, Name: strings.TrimSpace(auto.Spec.PlaybookRef.Name)}
	if err := s.k8sClient.Get(r.Context(), pbKey, &pb); err != nil {
		if apierrors.IsNotFound(err) {
			s.writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf("referenced Playbook %s/%s not found", pbKey.Namespace, pbKey.Name)})
			return
		}
		s.logger.Error("fetch Playbook for trust promote failed",
			slog.String("playbook", pbKey.Name),
			slog.String("namespace", pbKey.Namespace),
			slog.Any("error", err),
		)
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch referenced playbook"})
		return
	}

	tp, err := trust.SelectMatchingPolicyForAutomation(r.Context(), s.k8sClient, auto)
	if err != nil {
		s.logger.Error("select TrustPolicy for trust promote failed",
			slog.String("automation", auto.Name),
			slog.String("namespace", auto.Namespace),
			slog.Any("error", err),
		)
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to evaluate trust policy"})
		return
	}

	globalKillSwitch := false
	if s.store != nil {
		if ps, psErr := s.store.GetSystemPauseState(r.Context()); psErr == nil && ps.Paused {
			globalKillSwitch = true
		}
	}

	targetLevel := faberv1beta1.TrustLevel(strings.TrimSpace(req.Level))
	if targetLevel == "" {
		targetLevel = auto.Spec.Trust
		if !targetLevel.IsValid() || targetLevel == faberv1beta1.TrustLevelObserve {
			targetLevel = faberv1beta1.TrustLevelAITL
		}
	}
	if !targetLevel.IsValid() || targetLevel == faberv1beta1.TrustLevelObserve {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid promotion target level %q (must be HITL, AITL, or Auto)", req.Level)})
		return
	}

	requestedCap := auto.Spec.Trust
	if !requestedCap.IsValid() {
		requestedCap = faberv1beta1.TrustLevelHITL
	}
	if targetLevel.Rank() > requestedCap.Rank() {
		s.writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("target level %s exceeds Automation spec.trust (%s); raise spec.trust first", targetLevel, requestedCap),
		})
		return
	}

	now := s.now().UTC()
	nowTS := metav1.NewTime(now)
	pbVerified := pb.Status.VerificationState.IsVerified()
	actionFilter := strings.TrimSpace(req.Action)

	type candidatePromo struct {
		actionName string
		decision   trust.Decision
	}
	var (
		candidates      []candidatePromo
		firstBlockMsg   string
		matchedExplicit bool
	)
	for _, act := range pb.Spec.Actions {
		actName := strings.TrimSpace(act.Name)
		if actName == "" {
			continue
		}
		if actionFilter != "" && actName != actionFilter {
			continue
		}
		matchedExplicit = true

		var targetKinds []string
		if act.BlastRadius != nil {
			targetKinds = act.BlastRadius.Kinds
		}
		dec := trust.Evaluate(trust.Input{
			Now:              now,
			Requested:        targetLevel,
			PlaybookCeiling:  act.Ceiling,
			PlaybookVerified: pbVerified,
			ActionKind:       act.Kind,
			K8sOperations:    act.K8sOperations,
			TargetKinds:      targetKinds,
			TrustPolicy:      tp,
			EarnedLevel:      targetLevel,
			GlobalKillSwitch: globalKillSwitch,
		})
		if dec.Effective.Rank() < targetLevel.Rank() {
			if firstBlockMsg == "" {
				firstBlockMsg = fmt.Sprintf("action %q cannot be promoted to %s (%s)", actName, targetLevel, dec.Reason)
			}
			continue
		}
		candidates = append(candidates, candidatePromo{
			actionName: actName,
			decision:   dec,
		})
	}

	if actionFilter != "" && !matchedExplicit {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("action %q is not declared in Playbook %q", actionFilter, pb.Name)})
		return
	}
	if len(candidates) == 0 {
		if firstBlockMsg == "" {
			firstBlockMsg = fmt.Sprintf("no Playbook actions can be promoted to %s", targetLevel)
		}
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": firstBlockMsg})
		return
	}

	promoReason := fmt.Sprintf("promoted to %s by %s", targetLevel, actor)
	if customReason := strings.TrimSpace(req.Reason); customReason != "" {
		promoReason = promoReason + ": " + customReason
	}
	if len(promoReason) > 512 {
		promoReason = promoReason[:512]
	}

	key := types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}
	var (
		latest   faberv1beta1.Automation
		promoted []PromotedActionTrust
	)
	for attempt := range 2 {
		if err := s.k8sClient.Get(r.Context(), key, &latest); err != nil {
			if apierrors.IsNotFound(err) {
				s.writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("automation %s/%s not found", auto.Namespace, auto.Name)})
				return
			}
			s.logger.Error("fetch Automation for trust promote failed",
				slog.String("automation", auto.Name),
				slog.String("namespace", auto.Namespace),
				slog.Any("error", err),
			)
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch automation"})
			return
		}
		orig := latest.DeepCopy()

		idxByName := make(map[string]int, len(latest.Status.Trust))
		for i := range latest.Status.Trust {
			idxByName[strings.TrimSpace(latest.Status.Trust[i].Action)] = i
		}

		promoted = make([]PromotedActionTrust, 0, len(candidates))
		for _, cand := range candidates {
			prevEarned := faberv1beta1.TrustLevelHITL
			if idx, ok := idxByName[cand.actionName]; ok {
				if latest.Status.Trust[idx].Earned.IsValid() {
					prevEarned = latest.Status.Trust[idx].Earned
				}
				st := &latest.Status.Trust[idx]
				if targetLevel.Rank() > st.Earned.Rank() {
					st.Earned = targetLevel
					st.LastTransitionAt = &nowTS
				}
				st.Effective = cand.decision.Effective
				st.PromotionEligible = false
				st.Reason = promoReason
				promoted = append(promoted, PromotedActionTrust{
					Action:         cand.actionName,
					PreviousEarned: prevEarned,
					Earned:         st.Earned,
					Effective:      st.Effective,
					Reason:         st.Reason,
				})
			} else {
				st := faberv1beta1.ActionTrustStatus{
					Action:            cand.actionName,
					Earned:            targetLevel,
					Effective:         cand.decision.Effective,
					PromotionEligible: false,
					LastTransitionAt:  &nowTS,
					Reason:            promoReason,
				}
				latest.Status.Trust = append(latest.Status.Trust, st)
				idxByName[cand.actionName] = len(latest.Status.Trust) - 1
				promoted = append(promoted, PromotedActionTrust{
					Action:         cand.actionName,
					PreviousEarned: prevEarned,
					Earned:         st.Earned,
					Effective:      st.Effective,
					Reason:         st.Reason,
				})
			}
		}
		latest.Status.TrustDecision = promoReason

		patchErr := s.k8sClient.Status().Patch(r.Context(), &latest, client.MergeFrom(orig))
		if patchErr == nil {
			break
		}
		if !apierrors.IsConflict(patchErr) || attempt == 1 {
			s.logger.Error("patch Automation status for trust promote failed",
				slog.String("automation", auto.Name),
				slog.String("namespace", auto.Namespace),
				slog.Any("error", patchErr),
			)
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to promote automation trust"})
			return
		}
	}

	origin := parseRequestOrigin(r)
	actionNames := make([]string, 0, len(promoted))
	for _, p := range promoted {
		actionNames = append(actionNames, p.Action)
	}
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventTrustPromoted,
		Namespace: auto.Namespace,
		Policy:    auto.Name,
		Actor:     actor,
		Outcome:   "promoted",
		Reason:    promoReason,
		Details: map[string]any{
			"level":   string(targetLevel),
			"actions": actionNames,
			"origin":  string(origin),
		},
	})

	if s.store != nil {
		var eventRunID string
		if latest.Status.LastRunName != "" {
			if lr, err := s.store.GetRunByNamespacedName(r.Context(), auto.Namespace, latest.Status.LastRunName); err == nil && lr != nil {
				eventRunID = lr.ID
			}
		}
		if eventRunID != "" {
			if _, pubErr := s.store.Publish(r.Context(), store.RunEvent{
				RunID:      eventRunID,
				PolicyName: auto.Name,
				Type:       "automation.updated",
				PayloadJSON: marshalJSONOrEmpty(map[string]any{
					"automation": auto.Name,
					"namespace":  auto.Namespace,
					"trustLevel": string(targetLevel),
					"actions":    actionNames,
					"actor":      actor,
				}),
			}); pubErr != nil {
				s.logger.Warn("publish automation.updated SSE event failed",
					slog.String("automation", auto.Name),
					slog.String("namespace", auto.Namespace),
					slog.Any("error", pubErr),
				)
			}
		}
	}

	s.writeJSON(w, http.StatusOK, PromoteTrustResponse{
		Promoted:   true,
		Automation: auto.Name,
		Namespace:  auto.Namespace,
		Actions:    promoted,
	})
}
