package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/multicluster"
	"github.com/faberops/faber/internal/operator/trigger"
)

const (
	// DefaultTargetClusterRequeueInterval is the default periodic connectivity refresh interval.
	DefaultTargetClusterRequeueInterval = 5 * time.Minute

	reasonTargetClusterConnected        = "Connected"
	reasonTargetClusterSecretNotFound   = "SecretNotFound"
	reasonTargetClusterConnectionFailed = "ConnectionFailed"
	reasonTargetClusterNotFound         = "TargetClusterNotFound"
	reasonTargetClusterNotReady         = "TargetClusterNotReady"
)

// TargetClusterReconciler reconciles TargetCluster CRs, probes remote API server
// connectivity through multicluster.Pool, and maintains Ready status and server version.
type TargetClusterReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Pool            *multicluster.Pool
	WatchNamespaces []string
	RequeueInterval time.Duration
	Now             func() time.Time
	Logger          *slog.Logger
}

// Reconcile checks credentials and connectivity for one TargetCluster and updates its status.
func (r *TargetClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if watched := trigger.NormalizeWatchNamespaces(r.WatchNamespaces); len(watched) > 0 {
		if !slices.Contains(watched, req.Namespace) {
			return ctrl.Result{}, nil
		}
	}

	var tc faberv1alpha1.TargetCluster
	if err := r.Get(ctx, req.NamespacedName, &tc); err != nil {
		if apierrors.IsNotFound(err) {
			if r.Pool != nil {
				r.Pool.Evict(req.Namespace, req.Name)
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := metav1.NewTime(nowFn().UTC())

	requeue := r.RequeueInterval
	if requeue <= 0 {
		requeue = DefaultTargetClusterRequeueInterval
	}

	tc.Status.ObservedGeneration = tc.Generation
	tc.Status.LastCheckedAt = &now

	var (
		ver      string
		probeErr error
	)
	if r.Pool == nil {
		probeErr = errors.New("multi-cluster client pool is not configured")
	} else {
		ver, probeErr = r.Pool.CheckConnectivity(ctx, &tc)
	}

	if probeErr != nil {
		tc.Status.Ready = false
		reason := reasonTargetClusterConnectionFailed
		if errors.Is(probeErr, multicluster.ErrSecretNotFound) {
			reason = reasonTargetClusterSecretNotFound
		}
		meta.SetStatusCondition(&tc.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: tc.Generation,
			Reason:             reason,
			Message:            probeErr.Error(),
		})
	} else {
		tc.Status.Ready = true
		tc.Status.KubernetesVersion = strings.TrimSpace(ver)
		msg := "Connected to remote Kubernetes cluster"
		if tc.Status.KubernetesVersion != "" {
			msg = fmt.Sprintf("Connected to remote Kubernetes cluster (%s)", tc.Status.KubernetesVersion)
		}
		meta.SetStatusCondition(&tc.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: tc.Generation,
			Reason:             reasonTargetClusterConnected,
			Message:            msg,
		})
	}

	if err := r.Status().Update(ctx, &tc); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "TargetCluster", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update TargetCluster status: %w", err)
	}

	return ctrl.Result{RequeueAfter: requeue}, nil
}

// SetupWithManager registers TargetClusterReconciler with the controller manager.
func (r *TargetClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1alpha1.TargetCluster{}).
		Complete(r)
}
