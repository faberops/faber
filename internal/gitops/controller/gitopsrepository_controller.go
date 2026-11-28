package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
)

const conditionTypeReady = "Ready"

// GitOpsRepositoryReconciler validates GitOpsRepository CRs, their GitHub App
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
		return ctrl.Result{}, fmt.Errorf("controller: update GitOpsRepository status: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *GitOpsRepositoryReconciler) validateRepository(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) error {
	if strings.TrimSpace(repo.Spec.GitHub.Owner) == "" || strings.TrimSpace(repo.Spec.GitHub.Repo) == "" {
		return errors.New("github owner and repo are required")
	}

	if ref := repo.Spec.GitHub.PrivateKeySecretRef; ref.Name != "" {
		if err := checkSecretKey(ctx, r.Client, repo.Namespace, ref); err != nil {
			return fmt.Errorf("github privateKeySecretRef: %w", err)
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
	return nil
}

// SetupWithManager registers GitOpsRepositoryReconciler with the controller manager.
func (r *GitOpsRepositoryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.GitOpsRepository{}).
		Complete(r)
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
