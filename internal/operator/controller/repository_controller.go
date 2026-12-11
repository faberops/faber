package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// RepositoryReconciler validates Repository CRs, verifies referenced forge
// credentials, context ConfigMaps, validator mirror connectors, and updates
// Repository.status.
type RepositoryReconciler struct {
	client.Client
	SecretWatchNamespace    string
	Scheme                  *runtime.Scheme
	AllowCrossNamespaceRefs bool
	Logger                  *slog.Logger
	Now                     func() time.Time
}

// Reconcile validates one Repository and updates its readiness condition.
func (r *RepositoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var repo faberv1beta1.Repository
	if err := r.Get(ctx, req.NamespacedName, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := metav1.NewTime(nowFn().UTC())

	valErr := r.validateRepository(ctx, &repo)
	repo.Status.ObservedGeneration = repo.Generation
	repo.Status.LastSyncedAt = &now

	var secretErr *secretRefError
	secretUnavailable := errors.As(valErr, &secretErr)
	if valErr != nil {
		repo.Status.Ready = false
		reason := "ValidationFailed"
		if secretUnavailable {
			reason = reasonSecretUnavailable
		}
		var crossNSErr *crossNamespaceRefError
		if errors.As(valErr, &crossNSErr) {
			reason = reasonCrossNamespaceRefDenied
		}
		meta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: repo.Generation,
			Reason:             reason,
			Message:            valErr.Error(),
		})
	} else {
		repo.Status.Ready = true
		meta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: repo.Generation,
			Reason:             "Reconciled",
			Message:            fmt.Sprintf("Repository %s/%s validated", repo.Spec.Forge.Owner, repo.Spec.Forge.Repo),
		})
	}

	if err := r.Status().Update(ctx, &repo); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "Repository", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update Repository status: %w", err)
	}
	if secretUnavailable || ((repo.Spec.Forge.TokenSecretRef != nil || repo.Spec.Forge.GitHubApp != nil) && repo.Namespace != r.SecretWatchNamespace) {
		return ctrl.Result{RequeueAfter: secretRecheckDelay(repo.Status.Conditions, now.Time)}, nil
	}
	return ctrl.Result{}, nil
}

func (r *RepositoryReconciler) validateRepository(ctx context.Context, repo *faberv1beta1.Repository) error {
	ef := repo.Spec.EffectiveForge()
	if !ef.Provider.IsValid() {
		return fmt.Errorf("spec.forge.provider %q is unsupported", ef.Provider)
	}
	if ef.Owner == "" || ef.Repo == "" {
		return errors.New("spec.forge.owner and spec.forge.repo are required")
	}
	if repo.Spec.Forge.TokenSecretRef != nil && repo.Spec.Forge.GitHubApp != nil {
		return errors.New("spec.forge.tokenSecretRef and spec.forge.githubApp are mutually exclusive")
	}
	if repo.Spec.Forge.GitHubApp != nil && ef.Provider != faberv1beta1.ForgeProviderGitHub {
		return fmt.Errorf("spec.forge.githubApp is only valid for provider github, got %q", ef.Provider)
	}
	if (ef.Provider == faberv1beta1.ForgeProviderGitea || ef.Provider == faberv1beta1.ForgeProviderForgejo) && ef.BaseURL == "" {
		return fmt.Errorf("spec.forge.baseUrl is required for provider %s", ef.Provider)
	}
	if ef.BaseURL != "" {
		if err := validateHTTPURL(ef.BaseURL); err != nil {
			return fmt.Errorf("spec.forge.baseUrl: %w", err)
		}
	}
	if u := strings.TrimSpace(repo.Spec.URL); u != "" {
		if err := validateHTTPURL(u); err != nil {
			return fmt.Errorf("spec.url: %w", err)
		}
	}

	if repo.Spec.Forge.TokenSecretRef != nil {
		if err := checkSecretKey(ctx, r.Client, repo.Namespace, *repo.Spec.Forge.TokenSecretRef); err != nil {
			return fmt.Errorf("spec.forge.tokenSecretRef: %w", &secretRefError{err})
		}
	}
	if repo.Spec.Forge.GitHubApp != nil {
		if err := checkSecretKey(ctx, r.Client, repo.Namespace, repo.Spec.Forge.GitHubApp.SecretRef); err != nil {
			return fmt.Errorf("spec.forge.githubApp.secretRef: %w", &secretRefError{err})
		}
	}

	if repo.Spec.Context != nil && repo.Spec.Context.ConfigMapRef != nil {
		cmRef := repo.Spec.Context.ConfigMapRef
		var cm corev1.ConfigMap
		if err := r.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: cmRef.Name}, &cm); err != nil {
			return fmt.Errorf("spec.context.configMapRef %s/%s: %w", repo.Namespace, cmRef.Name, err)
		}
		if _, ok := cm.Data[cmRef.Key]; !ok {
			return fmt.Errorf("spec.context.configMapRef %s/%s missing key %q", repo.Namespace, cmRef.Name, cmRef.Key)
		}
	}

	if repo.Spec.Validator != nil {
		if repo.Spec.Validator.Mode == faberv1beta1.ValidatorModeMirror {
			if repo.Spec.Validator.MirrorConnectorRef == nil || strings.TrimSpace(repo.Spec.Validator.MirrorConnectorRef.Name) == "" {
				return errors.New("spec.validator.mirrorConnectorRef is required when validator.mode is mirror")
			}
			var mirrorConn faberv1beta1.Connector
			if err := r.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: repo.Spec.Validator.MirrorConnectorRef.Name}, &mirrorConn); err != nil {
				return fmt.Errorf("spec.validator.mirrorConnectorRef %s/%s: %w", repo.Namespace, repo.Spec.Validator.MirrorConnectorRef.Name, err)
			}
		}
		if tplRef := repo.Spec.Validator.SandboxTemplateRef; tplRef != nil && !r.AllowCrossNamespaceRefs {
			if refNS := strings.TrimSpace(tplRef.Namespace); refNS != "" && refNS != repo.Namespace {
				return &crossNamespaceRefError{
					msg: fmt.Sprintf("cross-namespace validator.sandboxTemplateRef namespace %q denied for namespace %q", refNS, repo.Namespace),
				}
			}
		}
		for i, prof := range repo.Spec.Validator.Profiles {
			if _, ok := ExpandValidatorProfile(prof); !ok {
				return fmt.Errorf("spec.validator.profiles[%d] %q is unsupported", i, prof)
			}
		}
	}

	return nil
}

// SetupWithManager registers RepositoryReconciler with the controller manager.
func (r *RepositoryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&faberv1beta1.Repository{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))
	if r.SecretWatchNamespace != "" {
		b.WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.requestsForSecret))
	}
	return b.Complete(r)
}

func (r *RepositoryReconciler) requestsForSecret(ctx context.Context, secret client.Object) []ctrl.Request {
	var list faberv1beta1.RepositoryList
	namespace := secret.GetNamespace()
	if namespace != r.SecretWatchNamespace {
		return nil
	}
	if err := r.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		if r.Logger != nil {
			r.Logger.Warn("list repositorys for Secret watch failed")
		}
		return nil
	}
	var requests []ctrl.Request
	for _, obj := range list.Items {
		if (obj.Spec.Forge.TokenSecretRef != nil && obj.Spec.Forge.TokenSecretRef.Name == secret.GetName()) ||
			(obj.Spec.Forge.GitHubApp != nil && obj.Spec.Forge.GitHubApp.SecretRef.Name == secret.GetName()) {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&obj)})
		}
	}
	return requests
}
