package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/observability"
	"github.com/janpuc/faber/internal/store"
)

const (
	// DefaultPRSyncInterval is the default polling interval for syncing open PR states from GitHub.
	DefaultPRSyncInterval = 10 * time.Minute

	prSyncPageSize = 100
)

// GetPullRequestState fetches the current GitHub pull request state and maps it
// onto PullRequestStateOpen, PullRequestStateMerged or PullRequestStateClosed.
func (c *Client) GetPullRequestState(ctx context.Context, token, owner, repo string, number int) (state faberv1alpha1.PullRequestState, err error) {
	if number <= 0 {
		return "", errors.New("github: pull request number must be positive")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("github: build get pull request #%d: %w", number, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: get pull request #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("github: read pull request #%d response: %w", number, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github: get pull request #%d returned HTTP %d", number, resp.StatusCode)
	}

	var parsed struct {
		State    string  `json:"state"`
		Merged   bool    `json:"merged"`
		MergedAt *string `json:"merged_at"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("github: decode pull request #%d response: %w", number, err)
	}

	if parsed.Merged || (parsed.MergedAt != nil && strings.TrimSpace(*parsed.MergedAt) != "") {
		return faberv1alpha1.PullRequestStateMerged, nil
	}
	switch strings.ToLower(strings.TrimSpace(parsed.State)) {
	case "open":
		return faberv1alpha1.PullRequestStateOpen, nil
	case "closed":
		return faberv1alpha1.PullRequestStateClosed, nil
	default:
		return "", fmt.Errorf("github: pull request #%d returned unrecognized state %q", number, parsed.State)
	}
}

// PRFeedbackSyncerConfig configures PRFeedbackSyncer.
type PRFeedbackSyncerConfig struct {
	Store         store.Store
	K8sClient     client.Client
	ClientFactory func(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (*Client, error)
	HTTPClient    *http.Client
	Metrics       *observability.Metrics
	Interval      time.Duration
	Logger        *slog.Logger
	Now           func() time.Time
}

// PRFeedbackSyncer polls GitHub for stored runs whose PR state is still "open",
// syncs merged/closed transitions back into internal/store, patches the
// RemediationRun CR status best-effort and emits pr.state_changed SSE events so
// Layer 3 ListRecentByDedupeKey context assembly never repeats rejected PRs.
// It implements controller-runtime's manager.Runnable interface.
type PRFeedbackSyncer struct {
	store         store.Store
	k8sClient     client.Client
	clientFactory func(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (*Client, error)
	httpClient    *http.Client
	metrics       *observability.Metrics
	interval      time.Duration
	logger        *slog.Logger
	now           func() time.Time
}

// NewPRFeedbackSyncer constructs a PRFeedbackSyncer.
func NewPRFeedbackSyncer(cfg PRFeedbackSyncerConfig) (*PRFeedbackSyncer, error) {
	if cfg.Store == nil {
		return nil, errors.New("github: store is required for PR feedback syncer")
	}
	if cfg.K8sClient == nil {
		return nil, errors.New("github: k8s client is required for PR feedback syncer")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &PRFeedbackSyncer{
		store:         cfg.Store,
		k8sClient:     cfg.K8sClient,
		clientFactory: cfg.ClientFactory,
		httpClient:    cfg.HTTPClient,
		metrics:       cfg.Metrics,
		interval:      cfg.Interval,
		logger:        logger,
		now:           cfg.Now,
	}, nil
}

// Start runs periodic PR state sync ticks until ctx is cancelled. When Interval
// is zero or negative, syncing is disabled and Start waits for shutdown.
func (s *PRFeedbackSyncer) Start(ctx context.Context) error {
	if s.interval <= 0 {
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
			if err := s.SyncOnce(tickCtx); err != nil {
				s.logger.Warn("pr feedback sync tick completed with errors", slog.Any("error", err))
			}
			cancel()
		}
	}
}

type repoGroupKey struct {
	namespace string
	repoName  string
}

// SyncOnce executes a single feedback synchronization pass across all stored
// runs with pr_state="open", minting at most one installation token per repo.
func (s *PRFeedbackSyncer) SyncOnce(ctx context.Context) error {
	openRuns, err := s.listAllOpenPRRuns(ctx)
	if err != nil {
		return err
	}
	if len(openRuns) == 0 {
		return nil
	}

	grouped := make(map[repoGroupKey][]store.Run)
	keys := make([]repoGroupKey, 0)
	for _, run := range openRuns {
		if run.PRNumber <= 0 || strings.TrimSpace(run.RepoName) == "" {
			continue
		}
		k := repoGroupKey{namespace: run.Namespace, repoName: run.RepoName}
		if _, exists := grouped[k]; !exists {
			keys = append(keys, k)
		}
		grouped[k] = append(grouped[k], run)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].namespace != keys[j].namespace {
			return keys[i].namespace < keys[j].namespace
		}
		return keys[i].repoName < keys[j].repoName
	})

	var errs []error
	for _, k := range keys {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if err := s.syncRepoGroup(ctx, k, grouped[k]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *PRFeedbackSyncer) listAllOpenPRRuns(ctx context.Context) ([]store.Run, error) {
	var all []store.Run
	offset := 0
	for {
		batch, err := s.store.ListRuns(ctx, store.RunFilter{
			PRState: string(faberv1alpha1.PullRequestStateOpen),
			Limit:   prSyncPageSize,
			Offset:  offset,
		})
		if err != nil {
			return nil, fmt.Errorf("github: list open PR runs: %w", err)
		}
		all = append(all, batch...)
		if len(batch) < prSyncPageSize {
			break
		}
		offset += len(batch)
	}
	return all, nil
}

func (s *PRFeedbackSyncer) syncRepoGroup(ctx context.Context, key repoGroupKey, runs []store.Run) error {
	var repo faberv1alpha1.GitOpsRepository
	if err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: key.namespace, Name: key.repoName}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			s.logger.Warn("skip PR sync for missing GitOpsRepository",
				slog.String("namespace", key.namespace),
				slog.String("repository", key.repoName),
			)
			return nil
		}
		return fmt.Errorf("github: load GitOpsRepository %s/%s: %w", key.namespace, key.repoName, err)
	}

	ghClient, err := s.buildClient(ctx, &repo)
	if err != nil {
		return fmt.Errorf("github: build client for %s/%s: %w", key.namespace, key.repoName, err)
	}

	// Mint a single installation token per repository per sync tick.
	token, _, err := ghClient.MintInstallationToken(ctx, repo.Spec.GitHub.Repo)
	if err != nil {
		return fmt.Errorf("github: mint token for %s/%s: %w", repo.Spec.GitHub.Owner, repo.Spec.GitHub.Repo, err)
	}

	stateCache := make(map[int]faberv1alpha1.PullRequestState)
	var errs []error

	for i := range runs {
		run := runs[i]
		prState, cached := stateCache[run.PRNumber]
		if !cached {
			fetched, fetchErr := ghClient.GetPullRequestState(ctx, token, repo.Spec.GitHub.Owner, repo.Spec.GitHub.Repo, run.PRNumber)
			if fetchErr != nil {
				errs = append(errs, fmt.Errorf("github: fetch PR #%d for %s/%s: %w", run.PRNumber, repo.Spec.GitHub.Owner, repo.Spec.GitHub.Repo, fetchErr))
				continue
			}
			prState = fetched
			stateCache[run.PRNumber] = fetched
		}

		if prState != faberv1alpha1.PullRequestStateMerged && prState != faberv1alpha1.PullRequestStateClosed {
			continue
		}

		prevState := run.PRState
		run.PRState = string(prState)
		if err := s.store.UpdateRun(ctx, &run); err != nil {
			errs = append(errs, fmt.Errorf("github: update store pr_state for run %q: %w", run.ID, err))
			continue
		}

		s.patchRunCRStatusBestEffort(ctx, run.Namespace, run.Name, prState)
		s.publishPRStateChanged(ctx, &run, prevState, prState)
	}

	return errors.Join(errs...)
}

func (s *PRFeedbackSyncer) buildClient(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (*Client, error) {
	if s.clientFactory != nil {
		return s.clientFactory(ctx, repo)
	}
	ref := repo.Spec.GitHub.PrivateKeySecretRef
	var sec corev1.Secret
	if err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: ref.Name}, &sec); err != nil {
		return nil, fmt.Errorf("read GitHub App private key secret %s/%s: %w", repo.Namespace, ref.Name, err)
	}
	pemBytes, ok := sec.Data[ref.Key]
	if !ok || len(pemBytes) == 0 {
		return nil, fmt.Errorf("GitHub App secret %s/%s missing key %q", repo.Namespace, ref.Name, ref.Key)
	}
	return NewClient(ClientConfig{
		AppID:          repo.Spec.GitHub.AppID,
		InstallationID: repo.Spec.GitHub.InstallationID,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     repo.Spec.GitHub.APIBaseURL,
		HTTPClient:     s.httpClient,
		Metrics:        s.metrics,
		Now:            s.now,
	})
}

func (s *PRFeedbackSyncer) patchRunCRStatusBestEffort(ctx context.Context, namespace, name string, newState faberv1alpha1.PullRequestState) {
	if namespace == "" || name == "" {
		return
	}
	var cr faberv1alpha1.RemediationRun
	if err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &cr); err != nil {
		if !apierrors.IsNotFound(err) {
			s.logger.Warn("load RemediationRun for PR state patch failed",
				slog.String("namespace", namespace),
				slog.String("name", name),
				slog.Any("error", err),
			)
		}
		return
	}
	if cr.Status.PR == nil || cr.Status.PR.State == newState {
		return
	}
	patch := client.MergeFrom(cr.DeepCopy())
	cr.Status.PR.State = newState
	if err := s.k8sClient.Status().Patch(ctx, &cr, patch); err != nil {
		s.logger.Warn("patch RemediationRun PR state failed",
			slog.String("namespace", namespace),
			slog.String("name", name),
			slog.String("pr_state", string(newState)),
			slog.Any("error", err),
		)
	}
}

func (s *PRFeedbackSyncer) publishPRStateChanged(ctx context.Context, run *store.Run, prevState string, newState faberv1alpha1.PullRequestState) {
	payload, err := json.Marshal(map[string]any{
		"prNumber":      run.PRNumber,
		"prUrl":         run.PRURL,
		"prBranch":      run.PRBranch,
		"previousState": prevState,
		"state":         string(newState),
	})
	if err != nil {
		return
	}
	if _, err := s.store.Publish(ctx, store.RunEvent{
		RunID:       run.ID,
		PolicyName:  run.PolicyName,
		Type:        "pr.state_changed",
		PayloadJSON: string(payload),
	}); err != nil {
		s.logger.Warn("publish pr.state_changed event failed",
			slog.String("run_id", run.ID),
			slog.Any("error", err),
		)
	}
}
