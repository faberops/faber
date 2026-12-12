package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/trigger"
)

const conditionTypeVerified = "Verified"

// PlaybookReconciler validates Playbook CR schemas, triggers, preChecks, actions,
// routes, and safety contracts, maintaining Playbook.status.verificationState
// against configured catalog packs when available (defaulting to Unverified
// until verified via signed catalog pack or local fixtures).
type PlaybookReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	RESTMapper meta.RESTMapper
	CEL        *trigger.CELEvaluator
	Catalog    *catalog.CatalogManager
	Now        func() time.Time
	Logger     *slog.Logger
}

// Reconcile validates one Playbook and updates its status conditions.
func (r *PlaybookReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pb faberv1beta1.Playbook
	if err := r.Get(ctx, req.NamespacedName, &pb); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	celEval := r.CEL
	if celEval == nil {
		var err error
		celEval, err = trigger.NewCELEvaluator()
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	valErr := r.validatePlaybook(&pb, celEval)
	pb.Status.ObservedGeneration = pb.Generation
	if pb.Status.VerificationState == "" {
		pb.Status.VerificationState = faberv1beta1.PlaybookVerificationUnverified
	}

	var requeueAfter time.Duration
	if valErr != nil {
		meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: pb.Generation,
			Reason:             "ValidationFailed",
			Message:            valErr.Error(),
		})
	} else {
		meta.SetStatusCondition(&pb.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: pb.Generation,
			Reason:             "Reconciled",
			Message:            "Playbook validated",
		})
		if r.Catalog != nil {
			requeueAfter = r.verifyPlaybookAgainstCatalog(ctx, &pb)
		}
	}

	if err := r.Status().Update(ctx, &pb); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "Playbook", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update Playbook status: %w", err)
	}
	if requeueAfter > 0 {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	return ctrl.Result{}, nil
}

func (r *PlaybookReconciler) validatePlaybook(pb *faberv1beta1.Playbook, celEval *trigger.CELEvaluator) error {
	if strings.TrimSpace(pb.Spec.Prompt) == "" {
		return errors.New("spec.prompt is required")
	}
	if pb.Spec.InputSchema != nil && len(pb.Spec.InputSchema.Raw) > 0 {
		if _, err := schema.Compile(pb.Spec.InputSchema.Raw); err != nil {
			return fmt.Errorf("spec.inputSchema: %w", err)
		}
	}
	if pb.Spec.OutputSchema != nil && len(pb.Spec.OutputSchema.Raw) > 0 {
		if _, err := schema.Compile(pb.Spec.OutputSchema.Raw); err != nil {
			return fmt.Errorf("spec.outputSchema: %w", err)
		}
	}
	if pb.Spec.Limits != nil {
		if _, err := governor.ConfigFromLimits(limitsSpecFromV1Beta1(pb.Spec.Limits)); err != nil {
			return fmt.Errorf("spec.limits: %w", err)
		}
	}

	for i, trig := range pb.Spec.Triggers {
		if err := validatePlaybookTrigger(trig, i, r.RESTMapper, celEval); err != nil {
			return err
		}
	}

	actionByName := make(map[string]faberv1beta1.PlaybookAction, len(pb.Spec.Actions))
	for i, act := range pb.Spec.Actions {
		name := strings.TrimSpace(act.Name)
		if name == "" {
			return fmt.Errorf("spec.actions[%d].name is required", i)
		}
		if _, dup := actionByName[name]; dup {
			return fmt.Errorf("spec.actions[%d]: duplicate action name %q", i, name)
		}
		if !act.Kind.IsValid() {
			return fmt.Errorf("spec.actions[%d] (%s): unsupported action kind %q", i, name, act.Kind)
		}
		if !act.Ceiling.IsValid() {
			return fmt.Errorf("spec.actions[%d] (%s): invalid trust ceiling %q", i, name, act.Ceiling)
		}
		if act.BlastRadius != nil {
			for _, k := range act.BlastRadius.Kinds {
				if action.IsForbiddenK8sActionKind(k) {
					return fmt.Errorf("spec.actions[%d] (%s): blastRadius kind %q is forbidden", i, name, k)
				}
			}
		}
		if act.Kind == faberv1beta1.ActionKindK8sAction {
			if act.Rollback == nil {
				return fmt.Errorf("spec.actions[%d] (%s): rollback contract is required for k8s_action", i, name)
			}
			if act.Ceiling == faberv1beta1.TrustLevelAuto {
				for _, op := range act.K8sOperations {
					if action.IsDestructiveK8sOperation(op) {
						return fmt.Errorf("spec.actions[%d] (%s): ceiling Auto is forbidden for destructive operation %q", i, name, op)
					}
				}
			}
		}
		actionByName[name] = act
	}

	for i, rt := range pb.Spec.Routes {
		if err := celEval.ValidateRouteWhen(rt.When); err != nil {
			return fmt.Errorf("spec.routes[%d].when: %w", i, err)
		}
		actName := strings.TrimSpace(rt.Action)
		if actName == "" {
			return fmt.Errorf("spec.routes[%d].action is required", i)
		}
		if !strings.EqualFold(actName, "noop") {
			if _, ok := actionByName[actName]; !ok {
				return fmt.Errorf("spec.routes[%d]: action %q is not declared in spec.actions", i, actName)
			}
		}
	}

	if pb.Spec.Requires != nil {
		for i, sc := range pb.Spec.Requires.K8sReadScopes {
			for _, res := range sc.Resources {
				if strings.EqualFold(strings.TrimSpace(res), "secrets") || strings.EqualFold(strings.TrimSpace(res), "secret") {
					return fmt.Errorf("spec.requires.k8sReadScopes[%d]: reading Secrets is forbidden", i)
				}
			}
		}
	}

	return nil
}

func validatePlaybookTrigger(trig faberv1beta1.PlaybookTrigger, idx int, mapper meta.RESTMapper, celEval *trigger.CELEvaluator) error {
	if trig.Cron != nil {
		if _, err := trigger.ParseCronSchedule(trig.Cron.Schedule, trig.Cron.TimeZone); err != nil {
			return fmt.Errorf("spec.triggers[%d].cron: %w", idx, err)
		}
	}
	if trig.Webhook != nil {
		if strings.TrimSpace(trig.Webhook.Path) == "" {
			return fmt.Errorf("spec.triggers[%d].webhook.path is required", idx)
		}
		if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
			return fmt.Errorf("spec.triggers[%d].webhook.match: %w", idx, err)
		}
		if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
			return fmt.Errorf("spec.triggers[%d].webhook.input: %w", idx, err)
		}
	}
	if trig.Kubernetes != nil {
		if err := trigger.ValidateKubernetesTrigger(trig.Kubernetes, mapper, celEval); err != nil {
			return fmt.Errorf("spec.triggers[%d].kubernetes: %w", idx, err)
		}
	}
	if trig.Connector != nil {
		if !trig.Connector.ConnectorType.IsValid() {
			return fmt.Errorf("spec.triggers[%d].connector: unsupported connectorType %q", idx, trig.Connector.ConnectorType)
		}
		switch trig.Connector.ConnectorType {
		case faberv1beta1.ConnectorTypeLoki:
			if _, err := trigger.BuildLogQuery(trigger.LogQueryBackendLoki, trig.Connector.Query, trig.Connector.SignaturePack); err != nil {
				return fmt.Errorf("spec.triggers[%d].connector: %w", idx, err)
			}
		case faberv1beta1.ConnectorTypeVictoriaLogs:
			if _, err := trigger.BuildLogQuery(trigger.LogQueryBackendVictoriaLogs, trig.Connector.Query, trig.Connector.SignaturePack); err != nil {
				return fmt.Errorf("spec.triggers[%d].connector: %w", idx, err)
			}
		case faberv1beta1.ConnectorTypePrometheus:
			if strings.TrimSpace(trig.Connector.Query) == "" {
				return fmt.Errorf("spec.triggers[%d].connector.query is required for prometheus", idx)
			}
			if err := celEval.ValidateMetricCondition(trig.Connector.Condition); err != nil {
				return fmt.Errorf("spec.triggers[%d].connector.condition: %w", idx, err)
			}
		case faberv1beta1.ConnectorTypeWebhook:
			if err := celEval.ValidateHTTPFilter(trig.Connector.Condition); err != nil {
				return fmt.Errorf("spec.triggers[%d].connector.condition: %w", idx, err)
			}
		}
	}
	return nil
}

// SetupWithManager registers PlaybookReconciler with the controller manager.
func (r *PlaybookReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1beta1.Playbook{}).
		Complete(r)
}
