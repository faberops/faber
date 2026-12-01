package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

const conditionTypeReady = "Ready"

func handleStatusConflict(err error, logger *slog.Logger, kind string, req ctrl.Request) (ctrl.Result, bool) {
	if !apierrors.IsConflict(err) {
		return ctrl.Result{}, false
	}
	if logger != nil {
		logger.Debug("requeueing status update after conflict",
			slog.String("kind", kind),
			slog.String("namespace", req.Namespace),
			slog.String("name", req.Name),
			slog.Any("error", err),
		)
	}
	//nolint:staticcheck // controller-runtime rate-limited immediate requeue on optimistic concurrency 409 conflict
	return ctrl.Result{Requeue: true}, true
}

// GitOpsRepositoryReconciler validates GitOpsRepository CRs, their forge
// credential references and optional repository standards ConfigMaps.
type GitOpsRepositoryReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Logger *slog.Logger
}

// Reconcile validates one GitOpsRepository and updates its Ready status condition.
func (r *GitOpsRepositoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var repo faberv1alpha1.GitOpsRepository
	if err := r.Get(ctx, req.NamespacedName, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	valErr := r.validateRepository(ctx, &repo)
	repo.Status.ObservedGeneration = repo.Generation
	if valErr != nil {
		repo.Status.Ready = false
		meta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: repo.Generation,
			Reason:             "ValidationFailed",
			Message:            valErr.Error(),
		})
	} else {
		repo.Status.Ready = true
		meta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: repo.Generation,
			Reason:             "Reconciled",
			Message:            "GitOpsRepository configuration and references verified",
		})
	}

	if err := r.Status().Update(ctx, &repo); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "GitOpsRepository", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update GitOpsRepository status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *GitOpsRepositoryReconciler) validateRepository(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) error {
	if repo.Spec.GitHub == nil && repo.Spec.Forge == nil {
		return errors.New("either spec.github or spec.forge must be configured")
	}

	ef := repo.Spec.EffectiveForge()
	if !ef.Provider.IsValid() {
		return fmt.Errorf("unsupported forge provider %q", ef.Provider)
	}
	if ef.Owner == "" || ef.Repo == "" {
		return fmt.Errorf("%s owner and repo are required", ef.Provider)
	}

	switch ef.Provider {
	case faberv1alpha1.ForgeProviderGitHub:
		if ef.BaseURL != "" {
			if err := validateHTTPURL(ef.BaseURL); err != nil {
				return fmt.Errorf("github apiBaseUrl: %w", err)
			}
		}
		switch {
		case repo.Spec.GitHub != nil:
			if repo.Spec.GitHub.AppID <= 0 || repo.Spec.GitHub.InstallationID <= 0 {
				return errors.New("github appId and installationId must be positive")
			}
			if err := checkSecretKey(ctx, r.Client, repo.Namespace, repo.Spec.GitHub.PrivateKeySecretRef); err != nil {
				return fmt.Errorf("github privateKeySecretRef: %w", err)
			}
		case ef.TokenSecretRef != nil:
			if err := checkSecretKey(ctx, r.Client, repo.Namespace, *ef.TokenSecretRef); err != nil {
				return fmt.Errorf("github tokenSecretRef: %w", err)
			}
		default:
			return errors.New("github requires either spec.github (GitHub App) or spec.forge.tokenSecretRef")
		}

	case faberv1alpha1.ForgeProviderGitLab:
		if ef.BaseURL != "" {
			if err := validateHTTPURL(ef.BaseURL); err != nil {
				return fmt.Errorf("gitlab baseUrl: %w", err)
			}
		}
		if ef.TokenSecretRef == nil {
			return errors.New("gitlab tokenSecretRef is required")
		}
		if err := checkSecretKey(ctx, r.Client, repo.Namespace, *ef.TokenSecretRef); err != nil {
			return fmt.Errorf("gitlab tokenSecretRef: %w", err)
		}

	case faberv1alpha1.ForgeProviderGitea, faberv1alpha1.ForgeProviderForgejo:
		if ef.BaseURL == "" {
			return fmt.Errorf("%s baseUrl is required", ef.Provider)
		}
		if err := validateHTTPURL(ef.BaseURL); err != nil {
			return fmt.Errorf("%s baseUrl: %w", ef.Provider, err)
		}
		if ef.TokenSecretRef == nil {
			return fmt.Errorf("%s tokenSecretRef is required", ef.Provider)
		}
		if err := checkSecretKey(ctx, r.Client, repo.Namespace, *ef.TokenSecretRef); err != nil {
			return fmt.Errorf("%s tokenSecretRef: %w", ef.Provider, err)
		}
	}

	if repo.Spec.Validation != nil {
		for i, profile := range repo.Spec.Validation.ValidationProfiles {
			if !profile.IsValid() {
				return fmt.Errorf("validation.validationProfiles[%d] %q is unsupported", i, profile)
			}
		}
	}

	if repo.Spec.Context != nil && repo.Spec.Context.ConfigMapRef != nil {
		cmRef := repo.Spec.Context.ConfigMapRef
		var cm corev1.ConfigMap
		if err := r.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: cmRef.Name}, &cm); err != nil {
			return fmt.Errorf("context configMap %s/%s: %w", repo.Namespace, cmRef.Name, err)
		}
		if _, ok := cm.Data[cmRef.Key]; !ok {
			return fmt.Errorf("context configMap %s/%s missing key %q", repo.Namespace, cmRef.Name, cmRef.Key)
		}
	}

	if repo.Spec.DefaultModelProfileRef != nil && strings.TrimSpace(repo.Spec.DefaultModelProfileRef.Name) != "" {
		mpName := strings.TrimSpace(repo.Spec.DefaultModelProfileRef.Name)
		var mp faberv1alpha1.ModelProfile
		if err := r.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: mpName}, &mp); err != nil {
			return fmt.Errorf("defaultModelProfileRef %s/%s: %w", repo.Namespace, mpName, err)
		}
	}

	for i, tpRef := range repo.Spec.DefaultToolProfileRefs {
		tpName := strings.TrimSpace(tpRef.Name)
		if tpName == "" {
			return fmt.Errorf("defaultToolProfileRefs[%d].name is required", i)
		}
		var tp faberv1alpha1.ToolProfile
		if err := r.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: tpName}, &tp); err != nil {
			return fmt.Errorf("defaultToolProfileRefs[%d] %s/%s: %w", i, repo.Namespace, tpName, err)
		}
	}

	for i, npRef := range repo.Spec.DefaultNotificationProfileRefs {
		npName := strings.TrimSpace(npRef.Name)
		if npName == "" {
			return fmt.Errorf("defaultNotificationProfileRefs[%d].name is required", i)
		}
		var np faberv1alpha1.NotificationProfile
		if err := r.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: npName}, &np); err != nil {
			return fmt.Errorf("defaultNotificationProfileRefs[%d] %s/%s: %w", i, repo.Namespace, npName, err)
		}
	}
	return nil
}

func validateHTTPURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("must be a valid http or https URL")
	}
	return nil
}

// SetupWithManager registers GitOpsRepositoryReconciler with the controller manager.
func (r *GitOpsRepositoryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.GitOpsRepository{}).
		Watches(&faberv1alpha1.ModelProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueueReposForModelProfile)).
		Watches(&faberv1alpha1.ToolProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueueReposForToolProfile)).
		Watches(&faberv1alpha1.NotificationProfile{}, handler.EnqueueRequestsFromMapFunc(r.enqueueReposForNotificationProfile)).
		Complete(r)
}

func (r *GitOpsRepositoryReconciler) enqueueReposForModelProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	mpName := obj.GetName()
	var list faberv1alpha1.GitOpsRepositoryList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		repo := &list.Items[i]
		if repo.Spec.DefaultModelProfileRef != nil && strings.TrimSpace(repo.Spec.DefaultModelProfileRef.Name) == mpName {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: repo.Namespace, Name: repo.Name}})
		}
	}
	return reqs
}

func (r *GitOpsRepositoryReconciler) enqueueReposForToolProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	tpName := obj.GetName()
	var list faberv1alpha1.GitOpsRepositoryList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		repo := &list.Items[i]
		for _, ref := range repo.Spec.DefaultToolProfileRefs {
			if strings.TrimSpace(ref.Name) == tpName {
				reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: repo.Namespace, Name: repo.Name}})
				break
			}
		}
	}
	return reqs
}

func (r *GitOpsRepositoryReconciler) enqueueReposForNotificationProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	npName := obj.GetName()
	var list faberv1alpha1.GitOpsRepositoryList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		repo := &list.Items[i]
		for _, ref := range repo.Spec.DefaultNotificationProfileRefs {
			if strings.TrimSpace(ref.Name) == npName {
				reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: repo.Namespace, Name: repo.Name}})
				break
			}
		}
	}
	return reqs
}

func checkSecretKey(ctx context.Context, c client.Reader, namespace string, ref faberv1alpha1.SecretKeyRef) error {
	if strings.TrimSpace(ref.Name) == "" || strings.TrimSpace(ref.Key) == "" {
		return errors.New("secret name and key are required")
	}
	var sec corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return fmt.Errorf("get secret %s/%s: %w", namespace, ref.Name, err)
	}
	if len(sec.Data[ref.Key]) == 0 {
		return fmt.Errorf("secret %s/%s key %q is empty or missing", namespace, ref.Name, ref.Key)
	}
	return nil
}
