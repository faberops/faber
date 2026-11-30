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

// EffectivePolicyConfig holds the fully resolved model, limits, tools, output
// JSON Schema and CEL routes for a MaintenancePolicy after applying built-in
// preset expansion, ModelProfile, ToolProfile, GitOpsRepository defaults and
// built-in Tier 0/Tier 1 defaults.
type EffectivePolicyConfig struct {
	Policy       *faberv1alpha1.MaintenancePolicy
	Model        faberv1alpha1.ResolvedModel
	ModelProfile *faberv1alpha1.ModelProfile
	Limits       faberv1alpha1.RunLimits
	Tools        faberv1alpha1.ResolvedTools
	OutputSchema []byte
	Routes       []faberv1alpha1.RouteRule
}

// ResolveEffectivePolicyConfig resolves preset expansion, ModelProfile,
// ToolProfiles, governor limits, and effective outputSchema/routes for policy
// in policy.Namespace.
func ResolveEffectivePolicyConfig(
	ctx context.Context,
	reader client.Reader,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
) (*EffectivePolicyConfig, error) {
	if policy == nil {
		return nil, errors.New("policy is required")
	}

	expanded, err := presets.ExpandPolicy(policy)
	if err != nil {
		return nil, err
	}
	policy = expanded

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

	outputSchema, routes := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(policy)

	return &EffectivePolicyConfig{
		Policy:       policy,
		Model:        resolvedModel,
		ModelProfile: modelProfile,
		Limits:       resolvedLimits,
		Tools:        resolvedTools,
		OutputSchema: outputSchema,
		Routes:       routes,
	}, nil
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
