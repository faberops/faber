package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultOrphanSweepInterval is the default period between orphan sweeps.
	DefaultOrphanSweepInterval = 5 * time.Minute
	// DefaultOrphanRunAge is the default minimum age before an inactive non-terminal
	// store run without a live controller execution is marked Failed.
	DefaultOrphanRunAge = 10 * time.Minute
	orphanSweepPageSize = 200
)

// OrphanRunSweeperConfig configures OrphanRunSweeper.
type OrphanRunSweeperConfig struct {
	Store            store.Store
	K8sClient        client.Client
	Reconciler       *AutomationRunReconciler
	WaitForCacheSync func(ctx context.Context) bool
	Interval         time.Duration
	OrphanAge        time.Duration
	Now              func() time.Time
	Logger           *slog.Logger
}

// OrphanRunSweeper detects store runs left stranded in Running, Verifying,
// Pending, or Settling after a controller crash or restart and reconciles them
// to Failed on both store and AutomationRun CR status.
type OrphanRunSweeper struct {
	store            store.Store
	k8sClient        client.Client
	reconciler       *AutomationRunReconciler
	waitForCacheSync func(ctx context.Context) bool
	interval         time.Duration
	orphanAge        time.Duration
	now              func() time.Time
	logger           *slog.Logger
	startupDone      chan struct{}
	startupDoneOnce  sync.Once
}

// NewOrphanRunSweeper constructs a manager.Runnable orphan run sweeper.
func NewOrphanRunSweeper(cfg OrphanRunSweeperConfig) (*OrphanRunSweeper, error) {
	if cfg.Store == nil {
		return nil, errors.New("controller: store is required for OrphanRunSweeper")
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultOrphanSweepInterval
	}
	orphanAge := cfg.OrphanAge
	if orphanAge <= 0 {
		orphanAge = DefaultOrphanRunAge
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &OrphanRunSweeper{
		store:            cfg.Store,
		k8sClient:        cfg.K8sClient,
		reconciler:       cfg.Reconciler,
		waitForCacheSync: cfg.WaitForCacheSync,
		interval:         interval,
		orphanAge:        orphanAge,
		now:              nowFn,
		logger:           logger,
		startupDone:      make(chan struct{}),
	}, nil
}

// StartupDone returns a channel that closes once the initial startup orphan
// sweep completes (or the sweeper exits early on context cancellation).
func (s *OrphanRunSweeper) StartupDone() <-chan struct{} {
	return s.startupDone
}

func (s *OrphanRunSweeper) markStartupDone() {
	s.startupDoneOnce.Do(func() {
		close(s.startupDone)
	})
}

// NeedLeaderElection restricts orphan sweeping to the active leader replica.
func (s *OrphanRunSweeper) NeedLeaderElection() bool {
	return true
}

// Start waits for cache sync, runs an initial startup pass, and repeats on
// interval until ctx is cancelled.
func (s *OrphanRunSweeper) Start(ctx context.Context) error {
	defer s.markStartupDone()
	if s.waitForCacheSync != nil {
		if !s.waitForCacheSync(ctx) {
			return nil
		}
	}
	if err := s.SweepOnce(ctx, true); err != nil && ctx.Err() == nil {
		s.logger.Warn("initial orphan run sweep failed", slog.Any("error", err))
	}
	s.markStartupDone()

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.SweepOnce(ctx, false); err != nil && ctx.Err() == nil {
				s.logger.Warn("orphan run sweep failed", slog.Any("error", err))
			}
		}
	}
}

// SweepOnce inspects non-terminal store runs and marks orphaned runs as Failed.
func (s *OrphanRunSweeper) SweepOnce(ctx context.Context, startupPass bool) error {
	now := s.now().UTC()
	phases := []faberv1beta1.RunPhase{
		faberv1beta1.RunPhaseRunning,
		faberv1beta1.RunPhaseVerifying,
		faberv1beta1.RunPhasePending,
		faberv1beta1.RunPhaseSettling,
	}

	var errs []error
	for _, phase := range phases {
		runs, err := s.store.ListRuns(ctx, store.RunFilter{
			Phase: string(phase),
			Limit: orphanSweepPageSize,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("list %s runs: %w", phase, err))
			continue
		}
		for i := range runs {
			if _, recErr := s.reconcileStoreRun(ctx, &runs[i], now, startupPass); recErr != nil {
				errs = append(errs, recErr)
			}
		}
	}
	return errors.Join(errs...)
}

func (s *OrphanRunSweeper) reconcileStoreRun(ctx context.Context, run *store.Run, now time.Time, startupPass bool) (bool, error) {
	if run == nil {
		return false, nil
	}
	phase := faberv1beta1.RunPhase(run.Phase)
	if phase.IsTerminal() || phase == faberv1beta1.RunPhaseWaitingApproval {
		return false, nil
	}

	var cr *faberv1beta1.AutomationRun
	crMissing := false
	if s.k8sClient != nil && run.Namespace != "" && run.Name != "" {
		var fetched faberv1beta1.AutomationRun
		err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &fetched)
		switch {
		case err == nil:
			cr = &fetched
		case apierrors.IsNotFound(err):
			crMissing = true
		default:
			return false, fmt.Errorf("fetch AutomationRun %s/%s: %w", run.Namespace, run.Name, err)
		}
	}

	if s.reconciler != nil && s.reconciler.IsRunActive(cr, run.ID) {
		return false, nil
	}

	if cr != nil && cr.Status.Phase.IsTerminal() {
		run.Phase = string(cr.Status.Phase)
		if cr.Status.Error != "" {
			run.Error = cr.Status.Error
		}
		if cr.Status.FinishedAt != nil {
			t := cr.Status.FinishedAt.UTC()
			run.FinishedAt = &t
		} else {
			run.FinishedAt = &now
		}
		if err := s.store.UpdateRun(ctx, run); err != nil {
			return false, err
		}
		return true, nil
	}

	isOldEnough := !run.StartedAt.IsZero() && now.Sub(run.StartedAt) >= s.orphanAge
	if !startupPass && !crMissing && !isOldEnough {
		return false, nil
	}

	msg := "marked failed by orphan run sweeper: controller restarted or execution ceased before completion"
	if crMissing {
		msg = "marked failed by orphan run sweeper: AutomationRun CR no longer exists"
	}
	if err := s.failOrphanStoreRun(ctx, run, now, msg); err != nil {
		return false, err
	}

	if cr != nil && s.k8sClient != nil && !cr.Status.Phase.IsTerminal() {
		finishedMeta := metav1.NewTime(now)
		cr.Status.ObservedGeneration = cr.Generation
		cr.Status.Phase = faberv1beta1.RunPhaseFailed
		cr.Status.Error = truncateStatusText(msg)
		cr.Status.FinishedAt = &finishedMeta
		meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type:               conditionTypeReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cr.Generation,
			Reason:             "Orphaned",
			Message:            cr.Status.Error,
		})
		if err := s.k8sClient.Status().Update(ctx, cr); err != nil && !apierrors.IsNotFound(err) {
			s.logger.Warn("update orphaned AutomationRun CR status failed",
				slog.String("run_id", run.ID),
				slog.Any("error", err),
			)
		}
	}
	return true, nil
}

func (s *OrphanRunSweeper) failOrphanStoreRun(ctx context.Context, run *store.Run, now time.Time, msg string) error {
	run.Phase = string(faberv1beta1.RunPhaseFailed)
	if strings.TrimSpace(run.Error) == "" {
		run.Error = msg
	}
	run.FinishedAt = &now
	if err := s.store.UpdateRun(ctx, run); err != nil {
		return err
	}
	if _, pubErr := s.store.Publish(ctx, store.RunEvent{
		RunID:       run.ID,
		PolicyName:  run.PolicyName,
		Type:        "run.failed",
		PayloadJSON: marshalJSONOrEmpty(map[string]any{"phase": run.Phase, "error": run.Error}),
	}); pubErr != nil {
		s.logger.Debug("publish orphan run failed event failed", slog.String("run_id", run.ID), slog.Any("error", pubErr))
	}
	return nil
}
