package controller

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultRetentionDays is the default age in days before terminal run records
	// and cascaded artifacts, steps, events and checkpoints are pruned.
	DefaultRetentionDays = 90
	// DefaultRetentionInterval is the default period between background retention
	// and compaction passes.
	DefaultRetentionInterval = 6 * time.Hour
)

// StoreRetentionRunnerConfig configures StoreRetentionRunner.
type StoreRetentionRunnerConfig struct {
	Store         store.Store
	Metrics       *observability.Metrics
	RetentionDays int
	Interval      time.Duration
	Now           func() time.Time
	Logger        *slog.Logger
}

// StoreRetentionRunner periodically prunes expired terminal runs from the store
// and triggers storage compaction (SQLite WAL checkpoint truncate). It implements
// controller-runtime's manager.Runnable and defaults to leader-only execution.
type StoreRetentionRunner struct {
	store         store.Store
	metrics       *observability.Metrics
	retentionDays int
	interval      time.Duration
	now           func() time.Time
	logger        *slog.Logger
}

// NewStoreRetentionRunner constructs a leader-only StoreRetentionRunner.
func NewStoreRetentionRunner(cfg StoreRetentionRunnerConfig) (*StoreRetentionRunner, error) {
	if cfg.Store == nil {
		return nil, errors.New("controller: store is required for StoreRetentionRunner")
	}
	if cfg.RetentionDays <= 0 {
		return nil, errors.New("controller: retention days must be positive for StoreRetentionRunner")
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultRetentionInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &StoreRetentionRunner{
		store:         cfg.Store,
		metrics:       cfg.Metrics,
		retentionDays: cfg.RetentionDays,
		interval:      interval,
		now:           nowFn,
		logger:        logger,
	}, nil
}

// Start runs an initial retention and compaction pass and repeats on the
// configured interval until ctx is cancelled.
func (r *StoreRetentionRunner) Start(ctx context.Context) error {
	if _, err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
		r.logger.Warn("initial store retention pass failed", slog.Any("error", err))
	}

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
				r.logger.Warn("store retention pass failed", slog.Any("error", err))
			}
		}
	}
}

// RunOnce prunes expired terminal runs older than the configured retention
// window, increments faber_store_pruned_runs_total and compacts the store.
func (r *StoreRetentionRunner) RunOnce(ctx context.Context) (store.PruneStats, error) {
	cutoff := r.now().UTC().Add(-time.Duration(r.retentionDays) * 24 * time.Hour)
	stats, err := r.store.PruneExpiredData(ctx, cutoff)
	if err != nil {
		return store.PruneStats{}, err
	}
	if r.metrics != nil && stats.RunsDeleted > 0 {
		r.metrics.AddStorePrunedRuns(stats.RunsDeleted)
	}
	if compactErr := r.store.Compact(ctx); compactErr != nil {
		return stats, compactErr
	}
	r.logger.Info("store retention pass completed",
		slog.Int("retention_days", r.retentionDays),
		slog.Time("cutoff", cutoff),
		slog.Int64("runs_deleted", stats.RunsDeleted),
		slog.Int64("steps_deleted", stats.StepsDeleted),
		slog.Int64("artifacts_deleted", stats.ArtifactsDeleted),
		slog.Int64("events_deleted", stats.EventsDeleted),
		slog.Int64("checkpoints_deleted", stats.CheckpointsDeleted),
	)
	return stats, nil
}
