package controller

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/multicluster"
)

const (
	// DefaultTargetClusterCheckInterval is the periodic health check interval
	// for verifying remote TargetCluster API server connectivity.
	DefaultTargetClusterCheckInterval = 5 * time.Minute

	reasonTargetClusterNotFound = "TargetClusterNotFound"
	reasonTargetClusterNotReady = "TargetClusterNotReady"
)

// TargetClusterReconciler validates TargetCluster credentials, caches remote
// Kubernetes clients in multicluster.Pool, probes remote discovery ServerVersion,
// and updates TargetCluster.status.
type TargetClusterReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	Pool            *multicluster.Pool
	WatchNamespaces []string
	CheckInterval   time.Duration
	Now             func() time.Time
	Logger          *slog.Logger
}

// Reconcile checks one TargetCluster and updates its readiness status.
func (r *TargetClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var tc faberv1beta1.TargetCluster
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

	pool := r.Pool
	if pool == nil {
		var err error
		pool, err = multicluster.NewPool(multicluster.PoolConfig{
			Reader: r.Client,
			Logger: r.Logger,
		})
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	version, checkErr := pool.CheckConnectivity(ctx, &tc)
	tc.Status.ObservedGeneration = tc.Generation
	tc.Status.LastCheckedAt = &now

	if checkErr != nil {
		tc.Status.Ready = false
		meta.SetStatusCondition(&tc.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: tc.Generation,
			Reason:             "ConnectionFailed",
			Message:            truncateTo(checkErr.Error(), 1024),
		})
	} else {
		tc.Status.Ready = true
		tc.Status.KubernetesVersion = version
		meta.SetStatusCondition(&tc.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: tc.Generation,
			Reason:             "Connected",
			Message:            fmt.Sprintf("connected to remote Kubernetes cluster (%s)", version),
		})
	}

	if err := r.Status().Update(ctx, &tc); err != nil {
		if res, ok := handleStatusConflict(err, r.Logger, "TargetCluster", req); ok {
			return res, nil
		}
		return ctrl.Result{}, fmt.Errorf("controller: update TargetCluster status: %w", err)
	}

	interval := r.CheckInterval
	if interval <= 0 {
		interval = DefaultTargetClusterCheckInterval
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

// SetupWithManager registers TargetClusterReconciler with the controller manager.
func (r *TargetClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&faberv1beta1.TargetCluster{}).
		Complete(r)
}
