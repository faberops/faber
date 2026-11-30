package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/gitops/presets"
)

// EffectivePolicyConfig holds the fully resolved model, limits, tools,
// notifications, output JSON Schema and CEL routes for a MaintenancePolicy
// after applying PolicyTemplate and built-in preset expansion, ModelProfile,
// ToolProfile, NotificationProfile, GitOpsRepository defaults and built-in
// Tier 0/Tier 1 defaults.
type EffectivePolicyConfig struct {
	Policy        *faberv1alpha1.MaintenancePolicy
	Template      *faberv1alpha1.PolicyTemplate
	Model         faberv1alpha1.ResolvedModel
	ModelProfile  *faberv1alpha1.ModelProfile
	Limits        faberv1alpha1.RunLimits
	Tools         faberv1alpha1.ResolvedTools
	Notifications faberv1alpha1.ResolvedNotifications
	OutputSchema  []byte
	Routes        []faberv1alpha1.RouteRule
}

// ResolveEffectivePolicyConfig resolves PolicyTemplate and preset expansion,
// ModelProfile, ToolProfiles, NotificationProfiles (across repository, template,
// and policy layers), governor limits, and effective outputSchema/routes for
// rawPolicy in rawPolicy.Namespace.
func ResolveEffectivePolicyConfig(
	ctx context.Context,
	reader client.Reader,
	repo *faberv1alpha1.GitOpsRepository,
	rawPolicy *faberv1alpha1.MaintenancePolicy,
) (*EffectivePolicyConfig, error) {
	if rawPolicy == nil {
		return nil, errors.New("policy is required")
	}

	expanded, expandedTmpl, err := presets.ResolvePolicy(ctx, reader, rawPolicy)
	if err != nil {
		return nil, err
	}
	policy := expanded

	var modelProfile *faberv1alpha1.ModelProfile
	if profileName := faberv1alpha1.EffectiveModelProfileName(repo, policy); profileName != "" {
		if reader == nil {
			return nil, fmt.Errorf("referenced ModelProfile %s/%s cannot be loaded without a Kubernetes reader", policy.Namespace, profileName)
		}
		var mp faberv1alpha1.ModelProfile
		if err := reader.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: profileName}, &mp); err != nil {
			return nil, fmt.Errorf("referenced ModelProfile %s/%s: %w", policy.Namespace, profileName, err)
		}
		modelProfile = &mp
	}

	resolvedModel, err := faberv1alpha1.ResolveModel(policy, modelProfile)
	if err != nil {
		return nil, err
	}
	resolvedLimits := faberv1alpha1.ResolveLimits(policy, modelProfile)

	toolProfileNames := faberv1alpha1.EffectiveToolProfileNames(repo, policy)
	toolProfiles := make([]*faberv1alpha1.ToolProfile, 0, len(toolProfileNames))
	for _, name := range toolProfileNames {
		if reader == nil {
			return nil, fmt.Errorf("referenced ToolProfile %s/%s cannot be loaded without a Kubernetes reader", policy.Namespace, name)
		}
		var tp faberv1alpha1.ToolProfile
		if err := reader.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: name}, &tp); err != nil {
			return nil, fmt.Errorf("referenced ToolProfile %s/%s: %w", policy.Namespace, name, err)
		}
		toolProfiles = append(toolProfiles, &tp)
	}

	resolvedTools, err := faberv1alpha1.ResolveTools(toolProfiles, policy.Spec.Tools)
	if err != nil {
		return nil, err
	}

	resolvedNotifications, err := resolvePolicyNotifications(ctx, reader, repo, expandedTmpl, rawPolicy)
	if err != nil {
		return nil, err
	}
	policy.Spec.Notifications = resolvedNotifications.Targets

	outputSchema, routes := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(policy)

	return &EffectivePolicyConfig{
		Policy:        policy,
		Template:      expandedTmpl,
		Model:         resolvedModel,
		ModelProfile:  modelProfile,
		Limits:        resolvedLimits,
		Tools:         resolvedTools,
		Notifications: resolvedNotifications,
		OutputSchema:  outputSchema,
		Routes:        routes,
	}, nil
}

func loadNotificationProfiles(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	refs []faberv1alpha1.LocalObjectRef,
	fieldName string,
) ([]*faberv1alpha1.NotificationProfile, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]*faberv1alpha1.NotificationProfile, 0, len(refs))
	for i, ref := range refs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			return nil, fmt.Errorf("%s[%d].name is required", fieldName, i)
		}
		if reader == nil {
			return nil, fmt.Errorf("referenced NotificationProfile %s/%s cannot be loaded without a Kubernetes reader", namespace, name)
		}
		var np faberv1alpha1.NotificationProfile
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &np); err != nil {
			return nil, fmt.Errorf("referenced NotificationProfile %s/%s: %w", namespace, name, err)
		}
		out = append(out, &np)
	}
	return out, nil
}

func resolvePolicyNotifications(
	ctx context.Context,
	reader client.Reader,
	repo *faberv1alpha1.GitOpsRepository,
	expandedTmpl *faberv1alpha1.PolicyTemplate,
	rawPolicy *faberv1alpha1.MaintenancePolicy,
) (faberv1alpha1.ResolvedNotifications, error) {
	if rawPolicy == nil {
		return faberv1alpha1.ResolvedNotifications{}, nil
	}
	ns := rawPolicy.Namespace

	var repoProfiles []*faberv1alpha1.NotificationProfile
	if repo != nil {
		var err error
		repoProfiles, err = loadNotificationProfiles(ctx, reader, ns, repo.Spec.DefaultNotificationProfileRefs, "defaultNotificationProfileRefs")
		if err != nil {
			return faberv1alpha1.ResolvedNotifications{}, err
		}
	}

	var (
		templateProfiles []*faberv1alpha1.NotificationProfile
		templateInline   []faberv1alpha1.NotificationTarget
	)
	if expandedTmpl != nil {
		var err error
		templateProfiles, err = loadNotificationProfiles(ctx, reader, ns, expandedTmpl.Spec.NotificationProfileRefs, "template.notificationProfileRefs")
		if err != nil {
			return faberv1alpha1.ResolvedNotifications{}, err
		}
		templateInline = expandedTmpl.Spec.Notifications
	}

	policyProfiles, err := loadNotificationProfiles(ctx, reader, ns, rawPolicy.Spec.NotificationProfileRefs, "notificationProfileRefs")
	if err != nil {
		return faberv1alpha1.ResolvedNotifications{}, err
	}

	return faberv1alpha1.ResolveNotifications(
		repoProfiles,
		templateProfiles,
		templateInline,
		policyProfiles,
		rawPolicy.Spec.Notifications,
	)
}

func validateNotificationTargets(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	targets []faberv1alpha1.NotificationTarget,
	fieldPrefix string,
) error {
	seenNotifiers := make(map[string]struct{}, len(targets))
	for i, target := range targets {
		name := strings.TrimSpace(target.Name)
		if name == "" {
			return fmt.Errorf("%s[%d].name is required", fieldPrefix, i)
		}
		if _, dup := seenNotifiers[name]; dup {
			return fmt.Errorf("%s[%d].name %q is duplicated", fieldPrefix, i, name)
		}
		seenNotifiers[name] = struct{}{}

		switch target.Type {
		case faberv1alpha1.NotificationTargetWebhook:
			if strings.TrimSpace(target.URL) == "" {
				return fmt.Errorf("%s[%d].url is required for webhook target", fieldPrefix, i)
			}
			if err := validateHTTPURL(target.URL); err != nil {
				return fmt.Errorf("%s[%d].url (%s): %w", fieldPrefix, i, name, err)
			}
			if target.AuthMode != "" && target.AuthMode != faberv1alpha1.WebhookAuthModeHMAC && target.AuthMode != faberv1alpha1.WebhookAuthModeBearer {
				return fmt.Errorf("%s[%d].authMode %q is unsupported", fieldPrefix, i, target.AuthMode)
			}
		case faberv1alpha1.NotificationTargetMatrix:
			if strings.TrimSpace(target.URL) == "" {
				return fmt.Errorf("%s[%d].url (homeserver) is required for matrix target", fieldPrefix, i)
			}
			if err := validateHTTPURL(target.URL); err != nil {
				return fmt.Errorf("%s[%d].url (%s): %w", fieldPrefix, i, name, err)
			}
			if strings.TrimSpace(target.RoomID) == "" {
				return fmt.Errorf("%s[%d].roomId is required for matrix target", fieldPrefix, i)
			}
			if target.SecretRef == nil {
				return fmt.Errorf("%s[%d].secretRef is required for matrix target", fieldPrefix, i)
			}
		case faberv1alpha1.NotificationTargetSlack,
			faberv1alpha1.NotificationTargetDiscord,
			faberv1alpha1.NotificationTargetApprise:
			if strings.TrimSpace(target.URL) == "" && target.SecretRef == nil {
				return fmt.Errorf("%s[%d] requires url or secretRef for %s target", fieldPrefix, i, target.Type)
			}
			if strings.TrimSpace(target.URL) != "" {
				if err := validateHTTPURL(target.URL); err != nil {
					return fmt.Errorf("%s[%d].url (%s): %w", fieldPrefix, i, name, err)
				}
			}
		default:
			return fmt.Errorf("%s[%d].type %q is unsupported", fieldPrefix, i, target.Type)
		}

		for j, ev := range target.Events {
			switch ev {
			case faberv1alpha1.NotificationEventWaitingApproval,
				faberv1alpha1.NotificationEventCircuitOpen,
				faberv1alpha1.NotificationEventPROpened,
				faberv1alpha1.NotificationEventFailed,
				faberv1alpha1.NotificationEventNotify:
			default:
				return fmt.Errorf("%s[%d].events[%d] %q is unsupported", fieldPrefix, i, j, ev)
			}
		}

		if target.SecretRef != nil {
			if err := checkSecretKey(ctx, reader, namespace, *target.SecretRef); err != nil {
				return fmt.Errorf("%s[%d].secretRef: %w", fieldPrefix, i, err)
			}
		}
	}
	return nil
}

func validateModelProtocol(proto faberv1alpha1.ModelProtocol) error {
	switch proto {
	case "", faberv1alpha1.ModelProtocolOpenAI, faberv1alpha1.ModelProtocolAnthropic:
		return nil
	default:
		return fmt.Errorf("unsupported model protocol %q", proto)
	}
}

func validateMCPServers(ctx context.Context, reader client.Reader, namespace string, servers []faberv1alpha1.MCPServerConfig) error {
	seen := make(map[string]struct{}, len(servers))
	for i, srv := range servers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			return fmt.Errorf("mcp[%d].name is required", i)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("mcp[%d].name %q is duplicated", i, name)
		}
		seen[name] = struct{}{}

		if err := validateHTTPURL(srv.URL); err != nil {
			return fmt.Errorf("mcp[%d].url (%s): %w", i, name, err)
		}
		if srv.AuthSecretRef != nil {
			if err := checkSecretKey(ctx, reader, namespace, *srv.AuthSecretRef); err != nil {
				return fmt.Errorf("mcp[%d].authSecretRef (%s): %w", i, name, err)
			}
		}
	}
	return nil
}

// ModelProfileReconciler validates ModelProfile CRs and their API key Secret references.
type ModelProfileReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Logger *slog.Logger
}

// Reconcile validates one ModelProfile and updates its Ready status condition.
func (r *ModelProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var profile faberv1alpha1.ModelProfile
	if err := r.Get(ctx, req.NamespacedName, &profile); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	valErr := r.validateModelProfile(ctx, &profile)
	profile.Status.ObservedGeneration = profile.Generation
	if valErr != nil {
		profile.Status.Ready = false
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: profile.Generation,
			Reason:             "ValidationFailed",
			Message:            valErr.Error(),
		})
	} else {
		profile.Status.Ready = true
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: profile.Generation,
			Reason:             "Reconciled",
			Message:            "ModelProfile endpoint and API key Secret verified",
		})
	}

	if err := r.Status().Update(ctx, &profile); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "ModelProfile", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update ModelProfile status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *ModelProfileReconciler) validateModelProfile(ctx context.Context, profile *faberv1alpha1.ModelProfile) error {
	if err := validateHTTPURL(profile.Spec.Endpoint.BaseURL); err != nil {
		return fmt.Errorf("endpoint.baseUrl: %w", err)
	}
	if err := validateModelProtocol(profile.Spec.Endpoint.Protocol); err != nil {
		return fmt.Errorf("endpoint.protocol: %w", err)
	}
	if strings.TrimSpace(profile.Spec.Primary) == "" {
		return errors.New("primary model is required")
	}
	if profile.Spec.MaxOutputTokens != 0 && profile.Spec.MaxOutputTokens < 256 {
		return fmt.Errorf("maxOutputTokens %d must be >= 256", profile.Spec.MaxOutputTokens)
	}
	if err := checkSecretKey(ctx, r.Client, profile.Namespace, profile.Spec.Endpoint.APIKeySecretRef); err != nil {
		return fmt.Errorf("endpoint.apiKeySecretRef: %w", err)
	}
	if profile.Spec.DefaultLimits != nil {
		if _, err := governor.ConfigFromLimits(limitsSpecFromRunLimits(*profile.Spec.DefaultLimits)); err != nil {
			return fmt.Errorf("defaultLimits: %w", err)
		}
	}
	return nil
}

// SetupWithManager registers ModelProfileReconciler with the controller manager.
func (r *ModelProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.ModelProfile{}).
		Complete(r)
}

// ToolProfileReconciler validates ToolProfile CRs, MCP auth Secrets and K8s tool scopes.
type ToolProfileReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Logger *slog.Logger
}

// Reconcile validates one ToolProfile and updates its Ready status condition.
func (r *ToolProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var profile faberv1alpha1.ToolProfile
	if err := r.Get(ctx, req.NamespacedName, &profile); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	valErr := r.validateToolProfile(ctx, &profile)
	profile.Status.ObservedGeneration = profile.Generation
	profile.Status.MCPCount = int32(len(profile.Spec.MCP))        // #nosec G115 -- bounded by CRD object size
	profile.Status.K8sCount = int32(len(profile.Spec.Kubernetes)) // #nosec G115 -- bounded by CRD object size
	if valErr != nil {
		profile.Status.Ready = false
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: profile.Generation,
			Reason:             "ValidationFailed",
			Message:            valErr.Error(),
		})
	} else {
		profile.Status.Ready = true
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: profile.Generation,
			Reason:             "Reconciled",
			Message:            "ToolProfile MCP servers and Kubernetes scopes verified",
		})
	}

	if err := r.Status().Update(ctx, &profile); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "ToolProfile", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update ToolProfile status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *ToolProfileReconciler) validateToolProfile(ctx context.Context, profile *faberv1alpha1.ToolProfile) error {
	if err := validateMCPServers(ctx, r.Client, profile.Namespace, profile.Spec.MCP); err != nil {
		return err
	}
	if err := faberv1alpha1.ValidateK8sToolScopes(profile.Spec.Kubernetes); err != nil {
		return err
	}
	return nil
}

// SetupWithManager registers ToolProfileReconciler with the controller manager.
func (r *ToolProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.ToolProfile{}).
		Complete(r)
}

// NotificationProfileReconciler validates NotificationProfile CRs and their
// outbound target URLs, room IDs and same-namespace Secret references.
type NotificationProfileReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Logger *slog.Logger
}

// Reconcile validates one NotificationProfile and updates its Ready status condition.
func (r *NotificationProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var profile faberv1alpha1.NotificationProfile
	if err := r.Get(ctx, req.NamespacedName, &profile); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	valErr := r.validateNotificationProfile(ctx, &profile)
	profile.Status.ObservedGeneration = profile.Generation
	profile.Status.TargetCount = int32(len(profile.Spec.Targets)) // #nosec G115 -- bounded by CRD MaxItems=32
	if valErr != nil {
		profile.Status.Ready = false
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: profile.Generation,
			Reason:             "ValidationFailed",
			Message:            valErr.Error(),
		})
	} else {
		profile.Status.Ready = true
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: profile.Generation,
			Reason:             "Reconciled",
			Message:            "NotificationProfile targets and Secret references verified",
		})
	}

	if err := r.Status().Update(ctx, &profile); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "NotificationProfile", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update NotificationProfile status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *NotificationProfileReconciler) validateNotificationProfile(ctx context.Context, profile *faberv1alpha1.NotificationProfile) error {
	if len(profile.Spec.Targets) == 0 {
		return errors.New("targets must contain at least one notification target")
	}
	if len(profile.Spec.Targets) > 32 {
		return fmt.Errorf("targets count %d exceeds maximum of 32", len(profile.Spec.Targets))
	}
	return validateNotificationTargets(ctx, r.Client, profile.Namespace, profile.Spec.Targets, "targets")
}

// SetupWithManager registers NotificationProfileReconciler with the controller manager.
func (r *NotificationProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.NotificationProfile{}).
		Complete(r)
}
