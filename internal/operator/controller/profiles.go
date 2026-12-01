package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/presets"
)

const reasonAmbiguousDefaultProfile = "AmbiguousDefaultProfile"

type ambiguousDefaultProfileError struct {
	kind      string
	namespace string
	names     []string
}

func (e *ambiguousDefaultProfileError) Error() string {
	return fmt.Sprintf(
		"multiple %s resources in namespace %q have spec.default=true (%s): at most one default %s per namespace is allowed",
		e.kind, e.namespace, strings.Join(e.names, ", "), e.kind,
	)
}

func resolveNamespaceDefaultModelProfile(ctx context.Context, reader client.Reader, namespace string) (*faberv1alpha1.ModelProfile, error) {
	if reader == nil || strings.TrimSpace(namespace) == "" {
		return nil, nil
	}
	var list faberv1alpha1.ModelProfileList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list ModelProfiles in namespace %q: %w", namespace, err)
	}
	var (
		match *faberv1alpha1.ModelProfile
		names []string
	)
	for i := range list.Items {
		if !list.Items[i].Spec.Default {
			continue
		}
		names = append(names, list.Items[i].Name)
		if match == nil {
			match = list.Items[i].DeepCopy()
		}
	}
	if len(names) > 1 {
		sort.Strings(names)
		return nil, &ambiguousDefaultProfileError{
			kind:      "ModelProfile",
			namespace: namespace,
			names:     names,
		}
	}
	return match, nil
}

func resolveNamespaceDefaultToolProfile(ctx context.Context, reader client.Reader, namespace string) (*faberv1alpha1.ToolProfile, error) {
	if reader == nil || strings.TrimSpace(namespace) == "" {
		return nil, nil
	}
	var list faberv1alpha1.ToolProfileList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list ToolProfiles in namespace %q: %w", namespace, err)
	}
	var (
		match *faberv1alpha1.ToolProfile
		names []string
	)
	for i := range list.Items {
		if !list.Items[i].Spec.Default {
			continue
		}
		names = append(names, list.Items[i].Name)
		if match == nil {
			match = list.Items[i].DeepCopy()
		}
	}
	if len(names) > 1 {
		sort.Strings(names)
		return nil, &ambiguousDefaultProfileError{
			kind:      "ToolProfile",
			namespace: namespace,
			names:     names,
		}
	}
	return match, nil
}

func resolveNamespaceDefaultNotificationProfile(ctx context.Context, reader client.Reader, namespace string) (*faberv1alpha1.NotificationProfile, error) {
	if reader == nil || strings.TrimSpace(namespace) == "" {
		return nil, nil
	}
	var list faberv1alpha1.NotificationProfileList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list NotificationProfiles in namespace %q: %w", namespace, err)
	}
	var (
		match *faberv1alpha1.NotificationProfile
		names []string
	)
	for i := range list.Items {
		if !list.Items[i].Spec.Default {
			continue
		}
		names = append(names, list.Items[i].Name)
		if match == nil {
			match = list.Items[i].DeepCopy()
		}
	}
	if len(names) > 1 {
		sort.Strings(names)
		return nil, &ambiguousDefaultProfileError{
			kind:      "NotificationProfile",
			namespace: namespace,
			names:     names,
		}
	}
	return match, nil
}

func resolveNamespaceDefaultActionProfile(ctx context.Context, reader client.Reader, namespace string) (*faberv1alpha1.ActionProfile, error) {
	if reader == nil || strings.TrimSpace(namespace) == "" {
		return nil, nil
	}
	var list faberv1alpha1.ActionProfileList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list ActionProfiles in namespace %q: %w", namespace, err)
	}
	var (
		match *faberv1alpha1.ActionProfile
		names []string
	)
	for i := range list.Items {
		if !list.Items[i].Spec.Default {
			continue
		}
		names = append(names, list.Items[i].Name)
		if match == nil {
			match = list.Items[i].DeepCopy()
		}
	}
	if len(names) > 1 {
		sort.Strings(names)
		return nil, &ambiguousDefaultProfileError{
			kind:      "ActionProfile",
			namespace: namespace,
			names:     names,
		}
	}
	return match, nil
}

func loadActionProfilesByName(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	names []string,
) ([]*faberv1alpha1.ActionProfile, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out := make([]*faberv1alpha1.ActionProfile, 0, len(names))
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if reader == nil {
			return nil, fmt.Errorf("referenced ActionProfile %s/%s cannot be loaded without a Kubernetes reader", namespace, trimmed)
		}
		var ap faberv1alpha1.ActionProfile
		if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: trimmed}, &ap); err != nil {
			return nil, fmt.Errorf("referenced ActionProfile %s/%s: %w", namespace, trimmed, err)
		}
		out = append(out, &ap)
	}
	return out, nil
}

func resolvePolicyActionProfiles(
	ctx context.Context,
	reader client.Reader,
	expandedTmpl *faberv1alpha1.PolicyTemplate,
	policy *faberv1alpha1.MaintenancePolicy,
	route *faberv1alpha1.RouteRule,
) ([]*faberv1alpha1.ActionProfile, faberv1alpha1.ResolvedActionProfile, error) {
	if policy == nil {
		return nil, faberv1alpha1.ResolvedActionProfile{}, nil
	}
	names := faberv1alpha1.EffectiveActionProfileNames(expandedTmpl, policy, route)
	var (
		profiles []*faberv1alpha1.ActionProfile
		err      error
	)
	if len(names) > 0 {
		profiles, err = loadActionProfilesByName(ctx, reader, policy.Namespace, names)
		if err != nil {
			return nil, faberv1alpha1.ResolvedActionProfile{}, err
		}
	} else {
		defaultAP, defErr := resolveNamespaceDefaultActionProfile(ctx, reader, policy.Namespace)
		if defErr != nil {
			return nil, faberv1alpha1.ResolvedActionProfile{}, defErr
		}
		if defaultAP != nil {
			profiles = []*faberv1alpha1.ActionProfile{defaultAP}
		}
	}
	resolved, err := faberv1alpha1.ResolveActionProfile(profiles, policy, route)
	if err != nil {
		return nil, faberv1alpha1.ResolvedActionProfile{}, err
	}
	return profiles, resolved, nil
}

// EffectivePolicyConfig holds the fully resolved model, limits, tools,
// notifications, action profile, output JSON Schema and CEL routes for a
// MaintenancePolicy after applying PolicyTemplate and built-in preset
// expansion, ModelProfile, ToolProfile, NotificationProfile, ActionProfile,
// GitOpsRepository defaults and built-in Tier 0/Tier 1 defaults.
type EffectivePolicyConfig struct {
	Policy            *faberv1alpha1.MaintenancePolicy
	Template          *faberv1alpha1.PolicyTemplate
	Model             faberv1alpha1.ResolvedModel
	ModelProfile      *faberv1alpha1.ModelProfile
	Limits            faberv1alpha1.RunLimits
	Tools             faberv1alpha1.ResolvedTools
	ToolProfiles      []*faberv1alpha1.ToolProfile
	TargetClusterRefs []faberv1alpha1.ObjectRef
	Sandbox           faberv1alpha1.ResolvedSandbox
	Correlation       faberv1alpha1.ResolvedCorrelation
	Notifications     faberv1alpha1.ResolvedNotifications
	ActionProfile     faberv1alpha1.ResolvedActionProfile
	ActionProfiles    []*faberv1alpha1.ActionProfile
	OwnerACL          faberv1alpha1.ResolvedOwnerACL
	OutputSchema      []byte
	Routes            []faberv1alpha1.RouteRule
	Automation        *effective.EffectiveAutomation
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
	} else if policy.Spec.Model.EndpointRef == nil {
		defaultMP, err := resolveNamespaceDefaultModelProfile(ctx, reader, policy.Namespace)
		if err != nil {
			return nil, err
		}
		modelProfile = defaultMP
	}

	resolvedModel, err := faberv1alpha1.ResolveModel(policy, modelProfile)
	if err != nil {
		return nil, err
	}
	resolvedLimits := faberv1alpha1.ResolveLimits(policy, modelProfile)

	toolProfileNames := faberv1alpha1.EffectiveToolProfileNames(repo, policy)
	toolProfiles := make([]*faberv1alpha1.ToolProfile, 0, len(toolProfileNames))
	if len(toolProfileNames) > 0 {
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
	} else {
		defaultTP, err := resolveNamespaceDefaultToolProfile(ctx, reader, policy.Namespace)
		if err != nil {
			return nil, err
		}
		if defaultTP != nil {
			toolProfiles = append(toolProfiles, defaultTP)
		}
	}

	resolvedTools, err := faberv1alpha1.ResolveTools(toolProfiles, policy.Spec.Tools)
	if err != nil {
		return nil, err
	}

	resolvedSandbox := faberv1alpha1.EffectiveSandbox(policy, toolProfiles, repo)
	resolvedCorrelation, err := faberv1alpha1.ResolveCorrelation(expandedTmpl, rawPolicy)
	if err != nil {
		return nil, err
	}

	resolvedNotifications, err := resolvePolicyNotifications(ctx, reader, repo, expandedTmpl, rawPolicy)
	if err != nil {
		return nil, err
	}
	policy.Spec.Notifications = resolvedNotifications.Targets

	actionProfiles, resolvedAction, err := resolvePolicyActionProfiles(ctx, reader, expandedTmpl, policy, nil)
	if err != nil {
		return nil, err
	}

	targetClusterRefs := faberv1alpha1.EffectiveTargetClusters(policy, toolProfiles)
	ownerACL := ResolveEffectiveOwnerACL(policy, expandedTmpl, actionProfiles)

	outputSchema, routes := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(policy)

	cfg := &EffectivePolicyConfig{
		Policy:            policy,
		Template:          expandedTmpl,
		Model:             resolvedModel,
		ModelProfile:      modelProfile,
		Limits:            resolvedLimits,
		Tools:             resolvedTools,
		ToolProfiles:      toolProfiles,
		TargetClusterRefs: targetClusterRefs,
		Sandbox:           resolvedSandbox,
		Correlation:       resolvedCorrelation,
		Notifications:     resolvedNotifications,
		ActionProfile:     resolvedAction,
		ActionProfiles:    actionProfiles,
		OwnerACL:          ownerACL,
		OutputSchema:      outputSchema,
		Routes:            routes,
	}
	cfg.Automation = AdaptV1Alpha1ToEffectiveAutomation(cfg, repo)
	return cfg, nil
}

// ResolveEffectiveOwnerACL resolves the merged ownership-scoped ACL across
// PolicyTemplate, MaintenancePolicy, and ordered ActionProfiles.
func ResolveEffectiveOwnerACL(
	policy *faberv1alpha1.MaintenancePolicy,
	tmpl *faberv1alpha1.PolicyTemplate,
	actionProfiles []*faberv1alpha1.ActionProfile,
) faberv1alpha1.ResolvedOwnerACL {
	var withApprovers []*faberv1alpha1.ActionProfile
	for _, ap := range actionProfiles {
		if ap != nil && ap.Spec.Approvers != nil {
			withApprovers = append(withApprovers, ap)
		}
	}
	if len(withApprovers) == 0 {
		return faberv1alpha1.ResolveOwnerACL(policy, tmpl, nil)
	}
	if len(withApprovers) == 1 {
		return faberv1alpha1.ResolveOwnerACL(policy, tmpl, withApprovers[0])
	}
	// Fold multiple ActionProfiles with Approvers monotonically: explicit approvers
	// narrow subjects in order, RequireDistinctApprover is OR'd, MinApprovals is max.
	merged := faberv1alpha1.ResolveOwnerACL(policy, tmpl, withApprovers[0])
	for _, ap := range withApprovers[1:] {
		step := faberv1alpha1.ResolveOwnerACL(policy, tmpl, ap)
		if len(ap.Spec.Approvers.Users) > 0 || len(ap.Spec.Approvers.Groups) > 0 {
			merged.Users = step.Users
			merged.Groups = step.Groups
		}
		if step.RequireDistinctApprover {
			merged.RequireDistinctApprover = true
		}
		if step.MinApprovals > merged.MinApprovals {
			merged.MinApprovals = step.MinApprovals
		}
		if step.Configured {
			merged.Configured = true
		}
	}
	return merged
}

func collectTargetClusterRefs(policyNS string, refs []faberv1alpha1.ObjectRef, scopes []faberv1alpha1.K8sToolScope) []faberv1alpha1.ObjectRef {
	seenNames := make(map[string]struct{}, len(refs))
	out := make([]faberv1alpha1.ObjectRef, 0, len(refs))
	for _, ref := range refs {
		name := strings.TrimSpace(ref.Name)
		if name == "" {
			continue
		}
		seenNames[name] = struct{}{}
		out = append(out, faberv1alpha1.ObjectRef{
			Name:      name,
			Namespace: strings.TrimSpace(ref.Namespace),
		})
	}
	for _, sc := range scopes {
		cluster := strings.TrimSpace(sc.Cluster)
		if cluster == "" || strings.EqualFold(cluster, "local") {
			continue
		}
		if _, ok := seenNames[cluster]; ok {
			continue
		}
		seenNames[cluster] = struct{}{}
		out = append(out, faberv1alpha1.ObjectRef{
			Name:      cluster,
			Namespace: policyNS,
		})
	}
	return out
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

	hasExplicit := len(repoProfiles) > 0 ||
		len(templateProfiles) > 0 ||
		len(templateInline) > 0 ||
		len(policyProfiles) > 0 ||
		len(rawPolicy.Spec.Notifications) > 0
	if !hasExplicit {
		defaultNP, err := resolveNamespaceDefaultNotificationProfile(ctx, reader, ns)
		if err != nil {
			return faberv1alpha1.ResolvedNotifications{}, err
		}
		if defaultNP != nil {
			repoProfiles = []*faberv1alpha1.NotificationProfile{defaultNP}
		}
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
		reason := "ValidationFailed"
		var ambigErr *ambiguousDefaultProfileError
		if errors.As(valErr, &ambigErr) {
			reason = reasonAmbiguousDefaultProfile
		}
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: profile.Generation,
			Reason:             reason,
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
	if profile.Spec.Default {
		if _, err := resolveNamespaceDefaultModelProfile(ctx, r.Client, profile.Namespace); err != nil {
			return err
		}
	}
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
		Watches(
			&faberv1alpha1.ModelProfile{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueSiblingModelProfiles),
			builder.WithPredicates(defaultTogglePredicate(func(obj client.Object) bool {
				mp, ok := obj.(*faberv1alpha1.ModelProfile)
				return ok && mp.Spec.Default
			})),
		).
		Complete(r)
}

func (r *ModelProfileReconciler) enqueueSiblingModelProfiles(ctx context.Context, obj client.Object) []reconcile.Request {
	var list faberv1alpha1.ModelProfileList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Name == obj.GetName() {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return reqs
}

// ToolProfileReconciler validates ToolProfile CRs, MCP auth Secrets and K8s tool scopes.
type ToolProfileReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	AllowCrossNamespaceRefs bool
	Logger                  *slog.Logger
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
		reason := "ValidationFailed"
		var ambigErr *ambiguousDefaultProfileError
		var crossNSErr *crossNamespaceRefError
		switch {
		case errors.As(valErr, &crossNSErr):
			reason = reasonCrossNamespaceRefDenied
		case errors.As(valErr, &ambigErr):
			reason = reasonAmbiguousDefaultProfile
		}
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: profile.Generation,
			Reason:             reason,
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
	if profile.Spec.Default {
		if _, err := resolveNamespaceDefaultToolProfile(ctx, r.Client, profile.Namespace); err != nil {
			return err
		}
	}
	if err := validateMCPServers(ctx, r.Client, profile.Namespace, profile.Spec.MCP); err != nil {
		return err
	}
	if err := faberv1alpha1.ValidateK8sToolScopes(profile.Spec.Kubernetes); err != nil {
		return err
	}
	if err := faberv1alpha1.ValidateSandboxVariantConfig(profile.Spec.Sandbox); err != nil {
		return err
	}
	if !r.AllowCrossNamespaceRefs && profile.Spec.Sandbox != nil && profile.Spec.Sandbox.TemplateRef != nil {
		if refNS := strings.TrimSpace(profile.Spec.Sandbox.TemplateRef.Namespace); refNS != "" && refNS != profile.Namespace {
			return &crossNamespaceRefError{
				msg: fmt.Sprintf("cross-namespace sandbox.templateRef namespace %q denied for namespace %q", refNS, profile.Namespace),
			}
		}
	}
	if !r.AllowCrossNamespaceRefs {
		for _, ref := range profile.Spec.TargetClusterRefs {
			if refNS := strings.TrimSpace(ref.Namespace); refNS != "" && refNS != profile.Namespace {
				return &crossNamespaceRefError{
					msg: fmt.Sprintf("cross-namespace targetClusterRefs %s/%s denied for namespace %q", refNS, ref.Name, profile.Namespace),
				}
			}
		}
	}
	return nil
}

// SetupWithManager registers ToolProfileReconciler with the controller manager.
func (r *ToolProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.ToolProfile{}).
		Watches(
			&faberv1alpha1.ToolProfile{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueSiblingToolProfiles),
			builder.WithPredicates(defaultTogglePredicate(func(obj client.Object) bool {
				tp, ok := obj.(*faberv1alpha1.ToolProfile)
				return ok && tp.Spec.Default
			})),
		).
		Complete(r)
}

func (r *ToolProfileReconciler) enqueueSiblingToolProfiles(ctx context.Context, obj client.Object) []reconcile.Request {
	var list faberv1alpha1.ToolProfileList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Name == obj.GetName() {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return reqs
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
		reason := "ValidationFailed"
		var ambigErr *ambiguousDefaultProfileError
		if errors.As(valErr, &ambigErr) {
			reason = reasonAmbiguousDefaultProfile
		}
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: profile.Generation,
			Reason:             reason,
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
	if profile.Spec.Default {
		if _, err := resolveNamespaceDefaultNotificationProfile(ctx, r.Client, profile.Namespace); err != nil {
			return err
		}
	}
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
		Watches(
			&faberv1alpha1.NotificationProfile{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueSiblingNotificationProfiles),
			builder.WithPredicates(defaultTogglePredicate(func(obj client.Object) bool {
				np, ok := obj.(*faberv1alpha1.NotificationProfile)
				return ok && np.Spec.Default
			})),
		).
		Complete(r)
}

func (r *NotificationProfileReconciler) enqueueSiblingNotificationProfiles(ctx context.Context, obj client.Object) []reconcile.Request {
	var list faberv1alpha1.NotificationProfileList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Name == obj.GetName() {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return reqs
}

// ActionProfileReconciler validates ActionProfile CRs, detects namespace
// spec.default collisions and updates Ready status conditions.
type ActionProfileReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Logger *slog.Logger
}

// Reconcile validates one ActionProfile and updates its Ready status condition.
func (r *ActionProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var profile faberv1alpha1.ActionProfile
	if err := r.Get(ctx, req.NamespacedName, &profile); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	valErr := r.validateActionProfile(ctx, &profile)
	profile.Status.ObservedGeneration = profile.Generation
	if valErr != nil {
		profile.Status.Ready = false
		reason := "ValidationFailed"
		var ambigErr *ambiguousDefaultProfileError
		if errors.As(valErr, &ambigErr) {
			reason = reasonAmbiguousDefaultProfile
		}
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: profile.Generation,
			Reason:             reason,
			Message:            valErr.Error(),
		})
	} else {
		profile.Status.Ready = true
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: profile.Generation,
			Reason:             "Reconciled",
			Message:            "ActionProfile trust policy, actions and Secret references verified",
		})
	}

	if err := r.Status().Update(ctx, &profile); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "ActionProfile", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update ActionProfile status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *ActionProfileReconciler) validateActionProfile(ctx context.Context, profile *faberv1alpha1.ActionProfile) error {
	if profile.Spec.Default {
		if _, err := resolveNamespaceDefaultActionProfile(ctx, r.Client, profile.Namespace); err != nil {
			return err
		}
	}
	effectiveMode := profile.Spec.TrustMode
	if effectiveMode != "" {
		if !effectiveMode.IsValid() {
			return fmt.Errorf("trustMode %q is unsupported", effectiveMode)
		}
	} else {
		effectiveMode = faberv1alpha1.TrustModeHITL
	}
	if err := faberv1alpha1.ValidateK8sActionConfig(profile.Spec.K8sAction, effectiveMode); err != nil {
		return err
	}
	if profile.Spec.ChangeFreeze != nil {
		for i, win := range profile.Spec.ChangeFreeze.Windows {
			if strings.TrimSpace(win.Name) == "" {
				return fmt.Errorf("changeFreeze.windows[%d].name is required", i)
			}
			if win.StartHour < 0 || win.StartHour > 23 || win.EndHour < 0 || win.EndHour > 23 {
				return fmt.Errorf("changeFreeze.windows[%d] (%s): hours must be between 0 and 23", i, win.Name)
			}
			if tz := strings.TrimSpace(win.Timezone); tz != "" {
				if _, err := time.LoadLocation(tz); err != nil {
					return fmt.Errorf("changeFreeze.windows[%d] (%s): invalid timezone %q: %w", i, win.Name, tz, err)
				}
			}
		}
	}
	if profile.Spec.Webhook != nil && profile.Spec.Webhook.Enabled {
		if strings.TrimSpace(profile.Spec.Webhook.URL) == "" {
			return errors.New("webhook.url is required when webhook.enabled is true")
		}
		if err := validateHTTPURL(profile.Spec.Webhook.URL); err != nil {
			return fmt.Errorf("webhook.url: %w", err)
		}
		if profile.Spec.Webhook.SecretRef != nil {
			if err := checkSecretKey(ctx, r.Client, profile.Namespace, *profile.Spec.Webhook.SecretRef); err != nil {
				return fmt.Errorf("webhook.secretRef: %w", err)
			}
		}
	}
	if profile.Spec.PostCheck != nil && profile.Spec.PostCheck.Enabled {
		pc := profile.Spec.PostCheck
		if pc.HTTP != nil {
			if err := validateHTTPURL(pc.HTTP.URL); err != nil {
				return fmt.Errorf("postCheck.http.url: %w", err)
			}
			if pc.HTTP.AuthSecretRef != nil {
				if err := checkSecretKey(ctx, r.Client, profile.Namespace, *pc.HTTP.AuthSecretRef); err != nil {
					return fmt.Errorf("postCheck.http.authSecretRef: %w", err)
				}
			}
		}
		if pc.Prometheus != nil {
			if err := validateHTTPURL(pc.Prometheus.URL); err != nil {
				return fmt.Errorf("postCheck.prometheus.url: %w", err)
			}
			if pc.Prometheus.AuthSecretRef != nil {
				if err := checkSecretKey(ctx, r.Client, profile.Namespace, *pc.Prometheus.AuthSecretRef); err != nil {
					return fmt.Errorf("postCheck.prometheus.authSecretRef: %w", err)
				}
			}
		}
	}
	return nil
}

// SetupWithManager registers ActionProfileReconciler with the controller manager.
func (r *ActionProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.ActionProfile{}).
		Watches(
			&faberv1alpha1.ActionProfile{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueSiblingActionProfiles),
			builder.WithPredicates(defaultTogglePredicate(func(obj client.Object) bool {
				ap, ok := obj.(*faberv1alpha1.ActionProfile)
				return ok && ap.Spec.Default
			})),
		).
		Complete(r)
}

func (r *ActionProfileReconciler) enqueueSiblingActionProfiles(ctx context.Context, obj client.Object) []reconcile.Request {
	var list faberv1alpha1.ActionProfileList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Name == obj.GetName() {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return reqs
}

func defaultTogglePredicate(isDefault func(client.Object) bool) predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return isDefault(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return isDefault(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return isDefault(e.ObjectOld) != isDefault(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}
