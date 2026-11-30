package learning

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

// SweeperConfig configures the periodic Sweeper runnable.
type SweeperConfig struct {
	Service         *Service
	K8sReader       client.Reader
	WatchNamespaces []string
	Interval        time.Duration
	Enabled         bool
	Audit           *observability.AuditLogger
	Logger          *slog.Logger
}

// Sweeper periodically scans GitOpsRepositories and triggers active
// learning rule proposals via Service when eligible.
type Sweeper struct {
	service         *Service
	k8sReader       client.Reader
	watchNamespaces []string
	interval        time.Duration
	enabled         bool
	audit           *observability.AuditLogger
	logger          *slog.Logger
}

var (
	_ manager.Runnable               = (*Sweeper)(nil)
	_ manager.LeaderElectionRunnable = (*Sweeper)(nil)
)

// NewSweeper constructs a leader-elected active learning Sweeper.
func NewSweeper(cfg SweeperConfig) (*Sweeper, error) {
	if cfg.Service == nil {
		return nil, errors.New("learning: service is required for sweeper")
	}
	if cfg.K8sReader == nil {
		return nil, errors.New("learning: k8s reader is required for sweeper")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var watchNS []string
	for _, ns := range cfg.WatchNamespaces {
		if trimmed := strings.TrimSpace(ns); trimmed != "" {
			watchNS = append(watchNS, trimmed)
		}
	}
	return &Sweeper{
		service:         cfg.Service,
		k8sReader:       cfg.K8sReader,
		watchNamespaces: watchNS,
		interval:        cfg.Interval,
		enabled:         cfg.Enabled,
		audit:           cfg.Audit,
		logger:          logger,
	}, nil
}

// NeedLeaderElection returns true so only the active leader replica opens
// automated learning rule pull requests in HA deployments.
func (s *Sweeper) NeedLeaderElection() bool {
	return true
}

// Start runs periodic active learning sweeps until ctx is cancelled.
// When disabled or when interval <= 0, it blocks cleanly until ctx is cancelled.
func (s *Sweeper) Start(ctx context.Context) error {
	if !s.enabled || !s.service.Enabled() || s.interval <= 0 {
		<-ctx.Done()
		return nil
	}

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			tickCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			if err := s.SweepOnce(tickCtx); err != nil {
				s.logger.Warn("learning sweep completed with errors", slog.Any("error", err))
			}
			cancel()
		}
	}
}

// SweepOnce scans all watched GitOpsRepositories once and proposes rules PRs
// for every repository that meets its learning thresholds.
func (s *Sweeper) SweepOnce(ctx context.Context) error {
	if !s.enabled || !s.service.Enabled() {
		return nil
	}

	repos, err := s.listRepositories(ctx)
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		return nil
	}

	sort.Slice(repos, func(i, j int) bool {
		if repos[i].Namespace != repos[j].Namespace {
			return repos[i].Namespace < repos[j].Namespace
		}
		return repos[i].Name < repos[j].Name
	})

	var errs []error
	for i := range repos {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		repo := &repos[i]
		if !repo.Spec.EffectiveLearning().Enabled {
			continue
		}
		res, propErr := s.service.ProposeForRepository(ctx, ProposeRequest{
			RepoNamespace: repo.Namespace,
			RepoName:      repo.Name,
			Force:         false,
		})
		if propErr != nil {
			errs = append(errs, propErr)
			continue
		}
		if res != nil && res.Status == store.LearningProposalStatusPROpened && res.Proposal != nil {
			s.audit.Record(observability.AuditEvent{
				EventType: observability.AuditEventLearningProposed,
				Namespace: repo.Namespace,
				Actor:     "learning-sweeper",
				Outcome:   res.Status,
				PRURL:     res.Proposal.PRURL,
				Details: map[string]any{
					"repository":  repo.Name,
					"proposalId":  res.Proposal.ID,
					"rulesFile":   res.Proposal.RulesFile,
					"prNumber":    res.Proposal.PRNumber,
					"signalCount": len(res.Proposal.SignalIDs),
					"force":       false,
				},
			})
		}
	}
	return errors.Join(errs...)
}

func (s *Sweeper) listRepositories(ctx context.Context) ([]faberv1alpha1.GitOpsRepository, error) {
	if len(s.watchNamespaces) == 0 {
		var list faberv1alpha1.GitOpsRepositoryList
		if err := s.k8sReader.List(ctx, &list); err != nil {
			return nil, err
		}
		return list.Items, nil
	}
	var all []faberv1alpha1.GitOpsRepository
	for _, ns := range s.watchNamespaces {
		var list faberv1alpha1.GitOpsRepositoryList
		if err := s.k8sReader.List(ctx, &list, client.InNamespace(ns)); err != nil {
			return nil, err
		}
		all = append(all, list.Items...)
	}
	return all, nil
}
