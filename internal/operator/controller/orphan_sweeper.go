package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultOrphanSweepInterval is how often OrphanRunSweeper checks for
	// non-terminal store rows whose RemediationRun CR was deleted or abandoned.
	DefaultOrphanSweepInterval = 5 * time.Minute

	// DefaultOrphanGraceWindow prevents periodic sweeps from racing newly
	// created runs that have not yet claimed active execution.
	DefaultOrphanGraceWindow = 2 * time.Minute

	orphanSweepPageLimit = 500
)

var nonTerminalSweepPhases = []faberv1alpha1.RunPhase{
	faberv1alpha1.RunPhasePending,
	faberv1alpha1.RunPhaseSettling,
	faberv1alpha1.RunPhaseRunning,
	faberv1alpha1.RunPhaseVerifying,
}

// OrphanRunSweeperConfig configures OrphanRunSweeper.
type OrphanRunSweeperConfig struct {
	Store            store.Store
	K8sClient        client.Client
	Reconciler       *RemediationRunReconciler
	WaitForCacheSync func(context.Context) bool
	Interval         time.Duration
	GraceWindow      time.Duration
	Logger           *slog.Logger
	Now              func() time.Time
}

// OrphanRunSweeper reconciles non-terminal store rows (Pending, Settling,
// Running, Verifying) whose RemediationRun CR was deleted externally, already
// reached a terminal phase, or was abandoned across a controller restart.
type OrphanRunSweeper struct {
	store            store.Store
	k8sClient        client.Client
	reconciler       *RemediationRunReconciler
	waitForCacheSync func(context.Context) bool
	interval         time.Duration
	graceWindow      time.Duration
	logger           *slog.Logger
	now              func() time.Time
}

// NewOrphanRunSweeper creates a leader-elected OrphanRunSweeper.
func NewOrphanRunSweeper(cfg OrphanRunSweeperConfig) (*OrphanRunSweeper, error) {
	if cfg.Store == nil {
		return nil, errors.New("controller: orphan run sweeper requires a store")
	}
	if cfg.K8sClient == nil {
		return nil, errors.New("controller: orphan run sweeper requires a kubernetes client")
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultOrphanSweepInterval
	}
	grace := cfg.GraceWindow
	if grace <= 0 {
		grace = DefaultOrphanGraceWindow
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &OrphanRunSweeper{
		store:            cfg.Store,
		k8sClient:        cfg.K8sClient,
		reconciler:       cfg.Reconciler,
		waitForCacheSync: cfg.WaitForCacheSync,
		interval:         interval,
		graceWindow:      grace,
		logger:           logger,
		now:              nowFn,
	}, nil
}

// NeedLeaderElection ensures only the active leader reconciles orphaned runs.
func (s *OrphanRunSweeper) NeedLeaderElection() bool {
	return true
}

// Start runs one startup orphan sweep after informer caches sync, then sweeps
// periodically until ctx is cancelled.
func (s *OrphanRunSweeper) Start(ctx context.Context) error {
	if s.waitForCacheSync != nil && !s.waitForCacheSync(ctx) {
		return nil
	}

	if err := s.SweepOnce(ctx, true); err != nil && ctx.Err() == nil {
		s.logger.Warn("startup orphan run sweep failed", slog.Any("error", err))
	}

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.SweepOnce(ctx, false); err != nil && ctx.Err() == nil {
				s.logger.Warn("periodic orphan run sweep failed", slog.Any("error", err))
			}
		}
	}
}

// SweepOnce inspects non-terminal store rows and closes orphaned or stale runs.
// When startupPass is true, live Running/Verifying CRs not executing in-process
// are immediately marked Failed as interrupted by controller restart.
func (s *OrphanRunSweeper) SweepOnce(ctx context.Context, startupPass bool) error {
	now := s.now().UTC()
	reconciled := 0

	for _, phase := range nonTerminalSweepPhases {
		runs, err := s.store.ListRuns(ctx, store.RunFilter{
			Phase: string(phase),
			Limit: orphanSweepPageLimit,
		})
		if err != nil {
			return fmt.Errorf("list %s runs: %w", phase, err)
		}
		for idx := range runs {
			run := runs[idx]
			if ctx.Err() != nil {
				return ctx.Err()
			}
			changed, err := s.reconcileStoreRun(ctx, &run, now, startupPass)
			if err != nil {
				s.logger.Warn("failed to reconcile orphaned run",
					slog.String("run_id", run.ID),
					slog.String("run", run.Name),
					slog.String("namespace", run.Namespace),
					slog.Any("error", err),
				)
				continue
			}
			if changed {
				reconciled++
			}
		}
	}

	if reconciled > 0 {
		s.logger.Info("orphan run sweep reconciled stale runs",
			slog.Int("count", reconciled),
			slog.Bool("startup", startupPass),
		)
	}
	return nil
}

func (s *OrphanRunSweeper) reconcileStoreRun(ctx context.Context, run *store.Run, now time.Time, startupPass bool) (bool, error) {
	if run == nil {
		return false, nil
	}
	if strings.TrimSpace(run.Namespace) == "" || strings.TrimSpace(run.Name) == "" {
		return false, nil
	}

	var cr faberv1alpha1.RemediationRun
	err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Name}, &cr)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("get RemediationRun %s/%s: %w", run.Namespace, run.Name, err)
		}
		if s.reconciler != nil && s.reconciler.IsRunActive(nil, run.ID) {
			return false, nil
		}
		prevPhase := run.Phase
		if err := s.failOrphanStoreRun(ctx, run, now, "orphaned run: RemediationRun CR no longer exists"); err != nil {
			return false, err
		}
		s.logger.Info("closed orphaned store run with missing CR",
			slog.String("run_id", run.ID),
			slog.String("policy", run.PolicyName),
			slog.String("run", run.Name),
			slog.String("previous_phase", prevPhase),
		)
		return true, nil
	}

	if s.reconciler != nil && s.reconciler.IsRunActive(&cr, run.ID) {
		return false, nil
	}

	if cr.Status.Phase.IsTerminal() {
		fin := now
		if cr.Status.FinishedAt != nil && !cr.Status.FinishedAt.IsZero() {
			fin = cr.Status.FinishedAt.UTC()
		}
		run.Phase = string(cr.Status.Phase)
		if strings.TrimSpace(cr.Status.Error) != "" && strings.TrimSpace(run.Error) == "" {
			run.Error = cr.Status.Error
		}
		run.FinishedAt = &fin
		run.UpdatedAt = now
		if err := s.store.UpdateRun(ctx, run); err != nil {
			return false, fmt.Errorf("sync terminal run %s: %w", run.ID, err)
		}
		return true, nil
	}

	// Only Running/Verifying CRs can be abandoned mid-execution by a controller
	// restart. Pending and Settling CRs that still exist will be reconciled normally.
	if cr.Status.Phase != faberv1alpha1.RunPhaseRunning && cr.Status.Phase != faberv1alpha1.RunPhaseVerifying {
		return false, nil
	}

	refTime := run.UpdatedAt
	if refTime.IsZero() {
		refTime = run.StartedAt
	}
	if !startupPass && !refTime.IsZero() && now.Sub(refTime) < s.graceWindow {
		return false, nil
	}

	const orphanErr = "orphaned run: controller restarted while run was in progress"
	finMeta := metav1.NewTime(now)
	cr.Status.ObservedGeneration = cr.Generation
	cr.Status.Phase = faberv1alpha1.RunPhaseFailed
	cr.Status.FinishedAt = &finMeta
	cr.Status.Error = orphanErr
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               conditionTypeReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: cr.Generation,
		Reason:             "OrphanedRun",
		Message:            orphanErr,
	})
	if err := s.k8sClient.Status().Update(ctx, &cr); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("update orphaned RemediationRun status %s/%s: %w", cr.Namespace, cr.Name, err)
	}
	if err := s.failOrphanStoreRun(ctx, run, now, orphanErr); err != nil {
		return false, err
	}
	s.logger.Info("closed orphaned in-progress run after restart",
		slog.String("run_id", run.ID),
		slog.String("policy", run.PolicyName),
		slog.String("run", run.Name),
	)
	return true, nil
}

func (s *OrphanRunSweeper) failOrphanStoreRun(ctx context.Context, run *store.Run, now time.Time, msg string) error {
	fin := now
	run.Phase = string(faberv1alpha1.RunPhaseFailed)
	run.Error = msg
	run.FinishedAt = &fin
	run.UpdatedAt = now
	if err := s.store.UpdateRun(ctx, run); err != nil {
		return fmt.Errorf("mark orphaned store run %s failed: %w", run.ID, err)
	}
	payload, err := json.Marshal(map[string]any{
		"phase": run.Phase,
		"error": msg,
	})
	if err != nil {
		return fmt.Errorf("marshal orphan run.failed payload: %w", err)
	}
	if _, err := s.store.Publish(ctx, store.RunEvent{
		RunID:       run.ID,
		PolicyName:  run.PolicyName,
		Type:        "run.failed",
		PayloadJSON: string(payload),
		CreatedAt:   now,
	}); err != nil {
		s.logger.Warn("append orphan run.failed event failed", slog.String("run_id", run.ID), slog.Any("error", err))
	}
	return nil
}
