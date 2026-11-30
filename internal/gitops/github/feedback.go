package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultPRSyncInterval is the default polling interval for syncing open PR states from GitHub.
	DefaultPRSyncInterval = 10 * time.Minute

	prSyncPageSize       = 100
	maxFeedbackItems     = 25
	maxFeedbackBodyBytes = 2000

	labelPolicy        = "faberops.dev/policy"
	labelTriggerSource = "faberops.dev/trigger-source"
)

// PullRequestInfo holds the current state, author and head/base metadata of a GitHub pull request.
type PullRequestInfo struct {
	State   faberv1alpha1.PullRequestState
	HeadSHA string
	HeadRef string
	BaseRef string
	Author  string
	NodeID  string
	HTMLURL string
}

// PRFeedbackInput is the compact structured input attached to a pr_feedback follow-up RemediationRun.
type PRFeedbackInput struct {
	PRNumber       int                `json:"prNumber"`
	PRURL          string             `json:"prUrl,omitempty"`
	Branch         string             `json:"branch,omitempty"`
	HeadCommitSHA  string             `json:"headCommitSha,omitempty"`
	ReviewFeedback []PRReviewFeedback `json:"reviewFeedback"`
}

type prFeedbackStepPayload struct {
	PRNumber       int                `json:"prNumber"`
	PRURL          string             `json:"prUrl,omitempty"`
	Branch         string             `json:"branch,omitempty"`
	HeadCommitSHA  string             `json:"headCommitSha,omitempty"`
	Watermark      string             `json:"watermark"`
	ReviewIDs      []int64            `json:"reviewIds,omitempty"`
	CommentIDs     []int64            `json:"commentIds,omitempty"`
	FollowUpRun    string             `json:"followUpRun,omitempty"`
	Outcome        string             `json:"outcome"`
	ReviewFeedback []PRReviewFeedback `json:"reviewFeedback,omitempty"`
}

// GetPullRequestState fetches the current GitHub pull request state and maps it
// onto PullRequestStateOpen, PullRequestStateMerged or PullRequestStateClosed.
func (c *Client) GetPullRequestState(ctx context.Context, token, owner, repo string, number int) (faberv1alpha1.PullRequestState, error) {
	info, err := c.GetPullRequestInfo(ctx, token, owner, repo, number)
	if err != nil {
		return "", err
	}
	return info.State, nil
}

// GetPullRequestInfo fetches the current GitHub pull request state along with
// its head commit SHA, head branch name and HTML URL.
func (c *Client) GetPullRequestInfo(ctx context.Context, token, owner, repo string, number int) (info PullRequestInfo, err error) {
	if number <= 0 {
		return PullRequestInfo{}, errors.New("github: pull request number must be positive")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: build get pull request #%d: %w", number, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: get pull request #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: read pull request #%d response: %w", number, err)
	}
	if resp.StatusCode != http.StatusOK {
		return PullRequestInfo{}, fmt.Errorf("github: get pull request #%d returned HTTP %d", number, resp.StatusCode)
	}

	var parsed struct {
		State    string  `json:"state"`
		Merged   bool    `json:"merged"`
		MergedAt *string `json:"merged_at"`
		HTMLURL  string  `json:"html_url"`
		NodeID   string  `json:"node_id"`
		User     *struct {
			Login string `json:"login"`
		} `json:"user"`
		Head *struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base *struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: decode pull request #%d response: %w", number, err)
	}

	out := PullRequestInfo{
		HTMLURL: strings.TrimSpace(parsed.HTMLURL),
		NodeID:  strings.TrimSpace(parsed.NodeID),
	}
	if parsed.User != nil {
		out.Author = strings.TrimSpace(parsed.User.Login)
	}
	if parsed.Head != nil {
		out.HeadSHA = strings.TrimSpace(parsed.Head.SHA)
		out.HeadRef = strings.TrimSpace(parsed.Head.Ref)
	}
	if parsed.Base != nil {
		out.BaseRef = strings.TrimSpace(parsed.Base.Ref)
	}

	if parsed.Merged || (parsed.MergedAt != nil && strings.TrimSpace(*parsed.MergedAt) != "") {
		out.State = faberv1alpha1.PullRequestStateMerged
		return out, nil
	}
	switch strings.ToLower(strings.TrimSpace(parsed.State)) {
	case "open":
		out.State = faberv1alpha1.PullRequestStateOpen
		return out, nil
	case "closed":
		out.State = faberv1alpha1.PullRequestStateClosed
		return out, nil
	default:
		return PullRequestInfo{}, fmt.Errorf("github: pull request #%d returned unrecognized state %q", number, parsed.State)
	}
}

// SelectActionableFeedback filters raw GitHub reviews and inline review comments
// down to actionable items on headCommitSHA (CHANGES_REQUESTED reviews and
// inline review comments whose parent review is not APPROVED, DISMISSED or PENDING).
func SelectActionableFeedback(reviews, comments []PRReviewFeedback, headCommitSHA string) []PRReviewFeedback {
	headSHA := strings.TrimSpace(headCommitSHA)
	matchesHead := func(itemSHA string) bool {
		s := strings.TrimSpace(itemSHA)
		if headSHA == "" || s == "" {
			return true
		}
		return strings.EqualFold(s, headSHA)
	}

	type authorReview struct {
		state       string
		submittedAt time.Time
		reviewID    int64
	}
	reviewStateByID := make(map[int64]string, len(reviews))
	reviewAuthorByID := make(map[int64]string, len(reviews))
	latestDecisiveByAuthor := make(map[string]authorReview)

	for _, r := range reviews {
		state := strings.ToUpper(strings.TrimSpace(r.State))
		if r.ReviewID > 0 {
			reviewStateByID[r.ReviewID] = state
			reviewAuthorByID[r.ReviewID] = strings.ToLower(strings.TrimSpace(r.Author))
		}
		if !matchesHead(r.HeadCommitSHA) {
			continue
		}
		if state != "CHANGES_REQUESTED" && state != "APPROVED" {
			continue
		}
		authorKey := strings.ToLower(strings.TrimSpace(r.Author))
		if authorKey == "" {
			continue
		}
		prev, ok := latestDecisiveByAuthor[authorKey]
		if !ok || r.SubmittedAt.After(prev.submittedAt) || (r.SubmittedAt.Equal(prev.submittedAt) && r.ReviewID > prev.reviewID) {
			latestDecisiveByAuthor[authorKey] = authorReview{
				state:       state,
				submittedAt: r.SubmittedAt,
				reviewID:    r.ReviewID,
			}
		}
	}

	isAuthorResolved := func(author string) bool {
		key := strings.ToLower(strings.TrimSpace(author))
		if key == "" {
			return false
		}
		dec, ok := latestDecisiveByAuthor[key]
		return ok && dec.state == "APPROVED"
	}

	var selected []PRReviewFeedback
	hasInlineForReview := make(map[int64]bool)

	for _, c := range comments {
		if !matchesHead(c.HeadCommitSHA) {
			continue
		}
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		parentState := reviewStateByID[c.ReviewID]
		if parentState == "APPROVED" || parentState == "DISMISSED" || parentState == "PENDING" {
			continue
		}
		author := strings.TrimSpace(c.Author)
		if author == "" {
			author = reviewAuthorByID[c.ReviewID]
		}
		if isAuthorResolved(author) {
			continue
		}

		state := strings.ToUpper(strings.TrimSpace(c.State))
		if parentState == "CHANGES_REQUESTED" {
			state = "CHANGES_REQUESTED"
		} else if state == "" {
			state = "COMMENTED"
		}

		item := c
		item.State = state
		item.Body = truncateFeedbackBody(body)
		if item.HeadCommitSHA == "" {
			item.HeadCommitSHA = headSHA
		}
		if item.ReviewID > 0 {
			hasInlineForReview[item.ReviewID] = true
		}
		selected = append(selected, item)
	}

	for _, r := range reviews {
		state := strings.ToUpper(strings.TrimSpace(r.State))
		if state != "CHANGES_REQUESTED" || !matchesHead(r.HeadCommitSHA) {
			continue
		}
		if isAuthorResolved(r.Author) {
			continue
		}
		body := strings.TrimSpace(r.Body)
		if body == "" && hasInlineForReview[r.ReviewID] {
			continue
		}
		if body == "" {
			body = "Changes requested by reviewer."
		}
		item := r
		item.State = state
		item.Body = truncateFeedbackBody(body)
		if item.HeadCommitSHA == "" {
			item.HeadCommitSHA = headSHA
		}
		selected = append(selected, item)
	}

	sort.Slice(selected, func(i, j int) bool {
		if !selected[i].SubmittedAt.Equal(selected[j].SubmittedAt) {
			return selected[i].SubmittedAt.Before(selected[j].SubmittedAt)
		}
		if selected[i].ReviewID != selected[j].ReviewID {
			return selected[i].ReviewID < selected[j].ReviewID
		}
		if selected[i].CommentID != selected[j].CommentID {
			return selected[i].CommentID < selected[j].CommentID
		}
		if selected[i].Path != selected[j].Path {
			return selected[i].Path < selected[j].Path
		}
		return selected[i].Line < selected[j].Line
	})

	if len(selected) > maxFeedbackItems {
		selected = selected[len(selected)-maxFeedbackItems:]
	}
	return selected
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
// RemediationRun CR status best-effort, emits pr.state_changed SSE events so
// Layer 3 ListRecentByDedupeKey context assembly never repeats rejected PRs,
// and optionally triggers bounded follow-up RemediationRuns for policies with
// spec.policy.respondToPRFeedback enabled.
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

type openPRGroupKey struct {
	policyName string
	prNumber   int
}

type openPRGroup struct {
	latestRun store.Run
	runIDs    []string
	prInfo    PullRequestInfo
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

	if repo.Spec.GitHub == nil {
		return fmt.Errorf("github: repository %s/%s does not configure spec.github", key.namespace, key.repoName)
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

	infoCache := make(map[int]PullRequestInfo)
	stillOpen := make(map[openPRGroupKey]*openPRGroup)
	stillOpenKeys := make([]openPRGroupKey, 0)
	var errs []error

	for i := range runs {
		run := runs[i]
		prInfo, cached := infoCache[run.PRNumber]
		if !cached {
			fetched, fetchErr := ghClient.GetPullRequestInfo(ctx, token, repo.Spec.GitHub.Owner, repo.Spec.GitHub.Repo, run.PRNumber)
			if fetchErr != nil {
				errs = append(errs, fmt.Errorf("github: fetch PR #%d for %s/%s: %w", run.PRNumber, repo.Spec.GitHub.Owner, repo.Spec.GitHub.Repo, fetchErr))
				continue
			}
			prInfo = fetched
			infoCache[run.PRNumber] = fetched
		}

		if prInfo.State == faberv1alpha1.PullRequestStateMerged || prInfo.State == faberv1alpha1.PullRequestStateClosed {
			prevState := run.PRState
			run.PRState = string(prInfo.State)
			if err := s.store.UpdateRun(ctx, &run); err != nil {
				errs = append(errs, fmt.Errorf("github: update store pr_state for run %q: %w", run.ID, err))
				continue
			}

			s.patchRunCRStatusBestEffort(ctx, run.Namespace, run.Name, prInfo.State)
			s.publishPRStateChanged(ctx, &run, prevState, prInfo.State)
			continue
		}

		if prInfo.State == faberv1alpha1.PullRequestStateOpen {
			gk := openPRGroupKey{policyName: run.PolicyName, prNumber: run.PRNumber}
			grp, exists := stillOpen[gk]
			if !exists {
				grp = &openPRGroup{
					latestRun: run,
					prInfo:    prInfo,
				}
				stillOpen[gk] = grp
				stillOpenKeys = append(stillOpenKeys, gk)
			} else if isNewerRun(run, grp.latestRun) {
				grp.latestRun = run
			}
			grp.runIDs = append(grp.runIDs, run.ID)
		}
	}

	if len(stillOpenKeys) == 0 {
		return errors.Join(errs...)
	}

	sort.Slice(stillOpenKeys, func(i, j int) bool {
		if stillOpenKeys[i].policyName != stillOpenKeys[j].policyName {
			return stillOpenKeys[i].policyName < stillOpenKeys[j].policyName
		}
		return stillOpenKeys[i].prNumber < stillOpenKeys[j].prNumber
	})

	policyCache := make(map[string]*faberv1alpha1.MaintenancePolicy)
	var existingCRs []faberv1alpha1.RemediationRun
	crsLoaded := false

	for _, gk := range stillOpenKeys {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}

		pol, loaded := policyCache[gk.policyName]
		if !loaded {
			var fetched faberv1alpha1.MaintenancePolicy
			if getErr := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: key.namespace, Name: gk.policyName}, &fetched); getErr != nil {
				if !apierrors.IsNotFound(getErr) {
					errs = append(errs, fmt.Errorf("github: load MaintenancePolicy %s/%s: %w", key.namespace, gk.policyName, getErr))
				}
				policyCache[gk.policyName] = nil
				continue
			}
			pol = &fetched
			policyCache[gk.policyName] = pol
		}
		if pol == nil || pol.Spec.Suspended || !pol.Spec.Policy.RespondToPRFeedback {
			continue
		}

		if !crsLoaded {
			var runList faberv1alpha1.RemediationRunList
			if listErr := s.k8sClient.List(ctx, &runList, client.InNamespace(key.namespace)); listErr != nil {
				errs = append(errs, fmt.Errorf("github: list RemediationRuns in %s: %w", key.namespace, listErr))
				break
			}
			existingCRs = runList.Items
			crsLoaded = true
		}

		created, fbErr := s.syncOpenPRFeedback(ctx, ghClient, token, &repo, pol, stillOpen[gk], existingCRs)
		if fbErr != nil {
			errs = append(errs, fbErr)
			continue
		}
		if created != nil {
			existingCRs = append(existingCRs, *created)
		}
	}

	return errors.Join(errs...)
}

func (s *PRFeedbackSyncer) syncOpenPRFeedback(
	ctx context.Context,
	ghClient *Client,
	token string,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	grp *openPRGroup,
	existingCRs []faberv1alpha1.RemediationRun,
) (*faberv1alpha1.RemediationRun, error) {
	latestRun := grp.latestRun
	prNumber := latestRun.PRNumber

	branch := strings.TrimSpace(grp.prInfo.HeadRef)
	if branch == "" {
		branch = strings.TrimSpace(latestRun.PRBranch)
	}
	branchPrefix := normalizeBranchPrefix(repo.Spec.GitHub.BranchPrefix)
	if branch != "" && !strings.HasPrefix(branch, branchPrefix) {
		return nil, nil
	}
	if branch == "" {
		if det, err := DeterministicBranchName(repo.Spec.GitHub.BranchPrefix, policy.Name, latestRun.DedupeKey, repo.Spec.GitHub.DefaultBranch); err == nil {
			branch = det
		}
	}

	headSHA := strings.TrimSpace(grp.prInfo.HeadSHA)
	if headSHA == "" {
		headSHA = strings.TrimSpace(latestRun.PRCommitSHA)
	}
	prURL := strings.TrimSpace(grp.prInfo.HTMLURL)
	if prURL == "" {
		prURL = strings.TrimSpace(latestRun.PRURL)
	}

	reviews, err := ghClient.ListPullRequestReviews(ctx, token, repo.Spec.GitHub.Owner, repo.Spec.GitHub.Repo, prNumber)
	if err != nil {
		return nil, fmt.Errorf("github: list reviews for PR #%d: %w", prNumber, err)
	}
	comments, err := ghClient.ListPullRequestReviewComments(ctx, token, repo.Spec.GitHub.Owner, repo.Spec.GitHub.Repo, prNumber)
	if err != nil {
		return nil, fmt.Errorf("github: list review comments for PR #%d: %w", prNumber, err)
	}

	actionable := SelectActionableFeedback(reviews, comments, headSHA)
	if len(actionable) == 0 {
		return nil, nil
	}

	processedReviews, processedComments, processedWatermarks, err := s.loadProcessedFeedback(ctx, policy.Name, prNumber, grp.runIDs, existingCRs)
	if err != nil {
		return nil, err
	}

	var unprocessed []PRReviewFeedback
	for _, item := range actionable {
		if item.CommentID > 0 {
			if _, seen := processedComments[item.CommentID]; seen {
				continue
			}
		} else if item.ReviewID > 0 {
			if _, seen := processedReviews[item.ReviewID]; seen {
				continue
			}
		}
		unprocessed = append(unprocessed, item)
	}

	if len(unprocessed) == 0 {
		s.recordFeedbackMetric(policy.Name, observability.PRFeedbackOutcomeSkippedDuplicate)
		s.logger.Info("skipping duplicate PR review feedback",
			slog.String("policy", policy.Name),
			slog.Int("pr_number", prNumber),
			slog.String("branch", branch),
			slog.String("head_sha", headSHA),
			slog.String("dedupe_key", latestRun.DedupeKey),
		)
		return nil, nil
	}

	reviewIDs, commentIDs := collectFeedbackIDs(unprocessed)
	watermark := buildFeedbackWatermark(prNumber, headSHA, reviewIDs, commentIDs)
	if _, seen := processedWatermarks[watermark]; seen {
		s.recordFeedbackMetric(policy.Name, observability.PRFeedbackOutcomeSkippedDuplicate)
		s.logger.Info("skipping duplicate PR review feedback watermark",
			slog.String("policy", policy.Name),
			slog.Int("pr_number", prNumber),
			slog.String("watermark", watermark),
			slog.String("dedupe_key", latestRun.DedupeKey),
		)
		return nil, nil
	}

	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	blocked, reason, err := s.checkFollowUpBudget(ctx, policy, latestRun.DedupeKey, existingCRs, now)
	if err != nil {
		return nil, err
	}
	if blocked {
		s.recordFeedbackMetric(policy.Name, observability.PRFeedbackOutcomeSkippedBudget)
		s.logger.Info("skipping PR review feedback follow-up due to policy budget",
			slog.String("policy", policy.Name),
			slog.Int("pr_number", prNumber),
			slog.String("branch", branch),
			slog.String("dedupe_key", latestRun.DedupeKey),
			slog.String("reason", reason),
		)
		return nil, nil
	}

	inputPayload := PRFeedbackInput{
		PRNumber:       prNumber,
		PRURL:          prURL,
		Branch:         branch,
		HeadCommitSHA:  headSHA,
		ReviewFeedback: unprocessed,
	}
	rawInput, err := json.Marshal(inputPayload)
	if err != nil {
		return nil, fmt.Errorf("github: marshal PR feedback input for PR #%d: %w", prNumber, err)
	}

	annotations := map[string]string{
		faberv1alpha1.AnnotationPRFeedbackWatermark: watermark,
		faberv1alpha1.AnnotationPRNumber:            strconv.Itoa(prNumber),
	}
	if len(reviewIDs) > 0 {
		annotations[faberv1alpha1.AnnotationPRReviewIDs] = joinInt64s(reviewIDs)
	}
	if len(commentIDs) > 0 {
		annotations[faberv1alpha1.AnnotationPRCommentIDs] = joinInt64s(commentIDs)
	}

	followUp := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      makePRFeedbackRunName(policy.Name, prNumber),
			Namespace: policy.Namespace,
			Labels: map[string]string{
				labelPolicy:        policy.Name,
				labelTriggerSource: faberv1alpha1.TriggerSourcePRFeedback,
			},
			Annotations: annotations,
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: policy.Name},
			TriggerSource: faberv1alpha1.TriggerSourcePRFeedback,
			DedupeKey:     latestRun.DedupeKey,
			DryRun:        false,
			Input:         &apiextensionsv1.JSON{Raw: rawInput},
		},
	}
	if err := s.k8sClient.Create(ctx, followUp); err != nil {
		return nil, fmt.Errorf("github: create pr_feedback RemediationRun for PR #%d: %w", prNumber, err)
	}

	stepPayload, marshalErr := json.Marshal(prFeedbackStepPayload{
		PRNumber:       prNumber,
		PRURL:          prURL,
		Branch:         branch,
		HeadCommitSHA:  headSHA,
		Watermark:      watermark,
		ReviewIDs:      reviewIDs,
		CommentIDs:     commentIDs,
		FollowUpRun:    followUp.Name,
		Outcome:        observability.PRFeedbackOutcomeTriggered,
		ReviewFeedback: unprocessed,
	})
	if marshalErr == nil {
		if stepErr := s.store.AppendStep(ctx, &store.RunStep{
			RunID:       latestRun.ID,
			Kind:        store.StepKindPRFeedback,
			Name:        fmt.Sprintf("pr_feedback_#%d", prNumber),
			PayloadJSON: string(stepPayload),
		}); stepErr != nil {
			s.logger.Warn("append pr_feedback step failed",
				slog.String("run_id", latestRun.ID),
				slog.Int("pr_number", prNumber),
				slog.Any("error", stepErr),
			)
		}
		if _, pubErr := s.store.Publish(ctx, store.RunEvent{
			RunID:       latestRun.ID,
			PolicyName:  policy.Name,
			Type:        "pr.feedback_received",
			PayloadJSON: string(stepPayload),
		}); pubErr != nil {
			s.logger.Warn("publish pr.feedback_received event failed",
				slog.String("run_id", latestRun.ID),
				slog.Int("pr_number", prNumber),
				slog.Any("error", pubErr),
			)
		}
	}

	s.recordFeedbackMetric(policy.Name, observability.PRFeedbackOutcomeTriggered)
	s.logger.Info("triggered follow-up remediation run for PR review feedback",
		slog.String("policy", policy.Name),
		slog.Int("pr_number", prNumber),
		slog.String("branch", branch),
		slog.String("head_sha", headSHA),
		slog.String("dedupe_key", latestRun.DedupeKey),
		slog.String("follow_up_run", followUp.Name),
		slog.Int("feedback_items", len(unprocessed)),
	)
	return followUp, nil
}

func (s *PRFeedbackSyncer) loadProcessedFeedback(
	ctx context.Context,
	policyName string,
	prNumber int,
	runIDs []string,
	existingCRs []faberv1alpha1.RemediationRun,
) (map[int64]struct{}, map[int64]struct{}, map[string]struct{}, error) {
	reviewIDs := make(map[int64]struct{})
	commentIDs := make(map[int64]struct{})
	watermarks := make(map[string]struct{})

	seenRuns := make(map[string]struct{}, len(runIDs))
	for _, runID := range runIDs {
		if runID == "" {
			continue
		}
		if _, ok := seenRuns[runID]; ok {
			continue
		}
		seenRuns[runID] = struct{}{}
		steps, err := s.store.ListSteps(ctx, runID)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("github: list steps for run %q: %w", runID, err)
		}
		for _, stp := range steps {
			if stp.Kind != store.StepKindPRFeedback || strings.TrimSpace(stp.PayloadJSON) == "" {
				continue
			}
			var p prFeedbackStepPayload
			if err := json.Unmarshal([]byte(stp.PayloadJSON), &p); err != nil {
				continue
			}
			if p.PRNumber != 0 && p.PRNumber != prNumber {
				continue
			}
			if p.Outcome != "" && p.Outcome != observability.PRFeedbackOutcomeTriggered {
				continue
			}
			if p.Watermark != "" {
				watermarks[p.Watermark] = struct{}{}
			}
			for _, id := range p.ReviewIDs {
				if id > 0 {
					reviewIDs[id] = struct{}{}
				}
			}
			for _, id := range p.CommentIDs {
				if id > 0 {
					commentIDs[id] = struct{}{}
				}
			}
		}
	}

	prNumStr := strconv.Itoa(prNumber)
	for i := range existingCRs {
		cr := &existingCRs[i]
		if cr.Spec.PolicyRef.Name != policyName || cr.Spec.TriggerSource != faberv1alpha1.TriggerSourcePRFeedback {
			continue
		}
		if cr.Annotations == nil {
			continue
		}
		if cr.Annotations[faberv1alpha1.AnnotationPRNumber] != prNumStr {
			continue
		}
		if wm := strings.TrimSpace(cr.Annotations[faberv1alpha1.AnnotationPRFeedbackWatermark]); wm != "" {
			watermarks[wm] = struct{}{}
		}
		for _, id := range parseInt64List(cr.Annotations[faberv1alpha1.AnnotationPRReviewIDs]) {
			reviewIDs[id] = struct{}{}
		}
		for _, id := range parseInt64List(cr.Annotations[faberv1alpha1.AnnotationPRCommentIDs]) {
			commentIDs[id] = struct{}{}
		}
	}

	return reviewIDs, commentIDs, watermarks, nil
}

func (s *PRFeedbackSyncer) checkFollowUpBudget(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	dedupeKey string,
	existingCRs []faberv1alpha1.RemediationRun,
	now time.Time,
) (bool, string, error) {
	maxConcurrent := int(policy.Spec.Policy.MaxConcurrent)
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}

	activePolicyRuns := 0
	for i := range existingCRs {
		cr := &existingCRs[i]
		if cr.Spec.PolicyRef.Name != policy.Name {
			continue
		}
		if !cr.Status.Phase.IsTerminal() {
			if dedupeKey != "" && cr.Spec.DedupeKey == dedupeKey {
				return true, "active_run_for_key", nil
			}
			activePolicyRuns++
		}
	}
	if activePolicyRuns >= maxConcurrent {
		return true, "max_concurrent", nil
	}

	if strings.TrimSpace(dedupeKey) == "" {
		return false, "", nil
	}

	hasCooldown := policy.Spec.Policy.Cooldown != nil && policy.Spec.Policy.Cooldown.Duration > 0
	maxPerKey := int(policy.Spec.Policy.MaxRunsPerKey)
	if !hasCooldown && maxPerKey <= 0 {
		return false, "", nil
	}

	var cutoff time.Time
	if hasCooldown {
		cutoff = now.Add(-policy.Spec.Policy.Cooldown.Duration)
		if maxPerKey <= 0 {
			maxPerKey = 1
		}
	}

	countedKeys := make(map[string]struct{})
	recordRun := func(key, phase string, ts time.Time) {
		if phase == string(faberv1alpha1.RunPhaseSkipped) || phase == string(faberv1alpha1.RunPhaseCancelled) {
			return
		}
		if hasCooldown {
			if ts.IsZero() || ts.Before(cutoff) {
				return
			}
		}
		countedKeys[key] = struct{}{}
	}

	storeRuns, err := s.store.ListRuns(ctx, store.RunFilter{
		PolicyName: policy.Name,
		DedupeKey:  dedupeKey,
		Limit:      200,
	})
	if err != nil {
		return false, "", fmt.Errorf("github: list runs for %s/%s budget check: %w", policy.Name, dedupeKey, err)
	}
	for i := range storeRuns {
		r := storeRuns[i]
		ts := r.StartedAt
		if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
			ts = *r.FinishedAt
		}
		key := r.Name
		if key == "" {
			key = r.ID
		}
		recordRun(key, r.Phase, ts)
	}

	for i := range existingCRs {
		cr := &existingCRs[i]
		if cr.Spec.PolicyRef.Name != policy.Name || cr.Spec.DedupeKey != dedupeKey {
			continue
		}
		var ts time.Time
		switch {
		case cr.Status.FinishedAt != nil && !cr.Status.FinishedAt.IsZero():
			ts = cr.Status.FinishedAt.Time
		case cr.Status.StartedAt != nil && !cr.Status.StartedAt.IsZero():
			ts = cr.Status.StartedAt.Time
		case !cr.CreationTimestamp.IsZero():
			ts = cr.CreationTimestamp.Time
		}
		recordRun(cr.Name, string(cr.Status.Phase), ts)
	}

	if len(countedKeys) >= maxPerKey {
		if hasCooldown {
			return true, "cooldown", nil
		}
		return true, "max_runs_per_key", nil
	}
	return false, "", nil
}

func (s *PRFeedbackSyncer) recordFeedbackMetric(policyName, outcome string) {
	if s.metrics != nil && policyName != "" {
		s.metrics.IncPRFeedbackRun(policyName, outcome)
	}
}

func (s *PRFeedbackSyncer) buildClient(ctx context.Context, repo *faberv1alpha1.GitOpsRepository) (*Client, error) {
	if s.clientFactory != nil {
		return s.clientFactory(ctx, repo)
	}
	if repo.Spec.GitHub == nil {
		return nil, fmt.Errorf("github: repository %s/%s missing spec.github", repo.Namespace, repo.Name)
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

func isNewerRun(candidate, current store.Run) bool {
	cTime := candidate.StartedAt
	if candidate.FinishedAt != nil && !candidate.FinishedAt.IsZero() {
		cTime = *candidate.FinishedAt
	}
	curTime := current.StartedAt
	if current.FinishedAt != nil && !current.FinishedAt.IsZero() {
		curTime = *current.FinishedAt
	}
	if !cTime.Equal(curTime) {
		return cTime.After(curTime)
	}
	return candidate.ID > current.ID
}

func normalizeBranchPrefix(prefix string) string {
	p := strings.TrimSpace(prefix)
	if p == "" {
		p = defaultBranchPrefix
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

func truncateFeedbackBody(body string) string {
	if len(body) <= maxFeedbackBodyBytes {
		return body
	}
	return strings.TrimSpace(body[:maxFeedbackBodyBytes])
}

func collectFeedbackIDs(items []PRReviewFeedback) ([]int64, []int64) {
	reviewSet := make(map[int64]struct{})
	commentSet := make(map[int64]struct{})
	for _, item := range items {
		if item.ReviewID > 0 {
			reviewSet[item.ReviewID] = struct{}{}
		}
		if item.CommentID > 0 {
			commentSet[item.CommentID] = struct{}{}
		}
	}
	reviews := make([]int64, 0, len(reviewSet))
	for id := range reviewSet {
		reviews = append(reviews, id)
	}
	sort.Slice(reviews, func(i, j int) bool { return reviews[i] < reviews[j] })

	comments := make([]int64, 0, len(commentSet))
	for id := range commentSet {
		comments = append(comments, id)
	}
	sort.Slice(comments, func(i, j int) bool { return comments[i] < comments[j] })
	return reviews, comments
}

func buildFeedbackWatermark(prNumber int, headSHA string, reviewIDs, commentIDs []int64) string {
	raw := fmt.Sprintf("pr=%d|sha=%s|reviews=%s|comments=%s",
		prNumber, strings.TrimSpace(headSHA), joinInt64s(reviewIDs), joinInt64s(commentIDs))
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:12])
}

func joinInt64s(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

func parseInt64List(raw string) []int64 {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		v, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err == nil && v > 0 {
			out = append(out, v)
		}
	}
	return out
}

func makePRFeedbackRunName(policyName string, prNumber int) string {
	prefix := strings.ToLower(strings.TrimSpace(policyName))
	suffix := fmt.Sprintf("-pr%d-%s", prNumber, strings.ReplaceAll(uuid.NewString(), "-", "")[:8])
	maxPrefix := 63 - len(suffix)
	if maxPrefix < 1 {
		maxPrefix = 1
	}
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	prefix = strings.TrimRight(prefix, "-")
	if prefix == "" {
		prefix = "run"
	}
	return prefix + suffix
}
