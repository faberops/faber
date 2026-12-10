package ui

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	circuitConditionTypeOpen  = faberv1beta1.ConditionTypeCircuitOpen
	circuitConditionTypeReset = faberv1beta1.ConditionTypeCircuitReset
	circuitConditionTypeReady = "Ready"
	circuitReasonOpen         = "CircuitOpen"
	circuitReasonManualReset  = "ManualReset"
)

// ResetCircuitRequest is the optional JSON payload accepted by
// POST /api/v1/policies/{name}/circuit/reset and
// POST /api/v1/automations/{name}/circuit/reset.
type ResetCircuitRequest struct {
	Namespace string `json:"namespace,omitempty"`
}

// ResetCircuitResponse is returned by POST /api/v1/policies/{name}/circuit/reset
// and POST /api/v1/automations/{name}/circuit/reset.
type ResetCircuitResponse struct {
	Reset      bool   `json:"reset"`
	Automation string `json:"automation"`
	Namespace  string `json:"namespace"`
	WasOpen    bool   `json:"wasOpen"`
}

func (s *Server) handleResetCircuit(w http.ResponseWriter, r *http.Request) {
	if s.k8sClient == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "kubernetes client is not configured for write operations"})
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "automation name is required"})
		return
	}

	var req ResetCircuitRequest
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
	if code, msg := s.authorizePolicyOwner(r.Context(), auto, "", "circuit_reset", principal, verified, actor); code != 0 {
		s.writeJSON(w, code, map[string]string{"error": msg})
		return
	}

	now := s.now().UTC()
	key := types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}

	var (
		latest  faberv1beta1.Automation
		wasOpen bool
	)
	applyReset := func(target *faberv1beta1.Automation) bool {
		existing := meta.FindStatusCondition(target.Status.Conditions, circuitConditionTypeOpen)
		open := existing != nil && existing.Status == metav1.ConditionTrue
		meta.RemoveStatusCondition(&target.Status.Conditions, circuitConditionTypeReset)
		meta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
			Type:               circuitConditionTypeOpen,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: target.Generation,
			Reason:             circuitReasonManualReset,
			Message:            fmt.Sprintf("automation circuit breaker reset by %s", actor),
		})
		// Always refresh LastTransitionTime on manual reset so the controller
		// ignores pre-reset failures even when resetting idempotently.
		for i := range target.Status.Conditions {
			if target.Status.Conditions[i].Type == circuitConditionTypeOpen {
				target.Status.Conditions[i].LastTransitionTime = metav1.NewTime(now)
				break
			}
		}
		if readyCond := meta.FindStatusCondition(target.Status.Conditions, circuitConditionTypeReady); readyCond != nil &&
			readyCond.Status == metav1.ConditionFalse &&
			readyCond.Reason == circuitReasonOpen {
			target.Status.Ready = true
			meta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
				Type:               circuitConditionTypeReady,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: target.Generation,
				Reason:             circuitReasonManualReset,
				Message:            fmt.Sprintf("automation circuit breaker reset by %s", actor),
			})
		}
		return open
	}

	var patchErr error
	for attempt := range 2 {
		if err := s.k8sClient.Get(r.Context(), key, &latest); err != nil {
			if apierrors.IsNotFound(err) {
				s.writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("automation %s/%s not found", auto.Namespace, auto.Name)})
				return
			}
			s.logger.Error("fetch Automation for circuit reset failed",
				slog.String("automation", auto.Name),
				slog.String("namespace", auto.Namespace),
				slog.Any("error", err),
			)
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch automation"})
			return
		}
		orig := latest.DeepCopy()
		wasOpen = applyReset(&latest)
		patchErr = s.k8sClient.Status().Patch(r.Context(), &latest, client.MergeFrom(orig))
		if patchErr == nil {
			break
		}
		if !apierrors.IsConflict(patchErr) || attempt == 1 {
			s.logger.Error("patch Automation status for circuit reset failed",
				slog.String("automation", auto.Name),
				slog.String("namespace", auto.Namespace),
				slog.Any("error", patchErr),
			)
			s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to reset circuit breaker"})
			return
		}
	}

	origin := parseRequestOrigin(r)
	s.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventCircuitBreakerTripped,
		Namespace: auto.Namespace,
		Policy:    auto.Name,
		Actor:     actor,
		Outcome:   "reset",
		Reason:    "manual_reset",
		Details: map[string]any{
			"wasOpen": wasOpen,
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
		if eventRunID == "" {
			if recent, err := s.store.ListRuns(r.Context(), store.RunFilter{
				Namespaces: []string{auto.Namespace},
				PolicyName: auto.Name,
				Limit:      1,
			}); err == nil && len(recent) > 0 {
				eventRunID = recent[0].ID
			}
		}
		if eventRunID != "" {
			if _, pubErr := s.store.Publish(r.Context(), store.RunEvent{
				RunID:      eventRunID,
				PolicyName: auto.Name,
				Type:       "automation.updated",
				PayloadJSON: marshalJSONOrEmpty(map[string]any{
					"automation":  auto.Name,
					"namespace":   auto.Namespace,
					"circuitOpen": false,
					"wasOpen":     wasOpen,
					"actor":       actor,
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

	s.writeJSON(w, http.StatusOK, ResetCircuitResponse{
		Reset:      true,
		Automation: auto.Name,
		Namespace:  auto.Namespace,
		WasOpen:    wasOpen,
	})
}
