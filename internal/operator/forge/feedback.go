package forge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/memory"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultPRSyncInterval is the default polling interval for syncing open PR/MR states.
	DefaultPRSyncInterval = 10 * time.Minute

	prSyncPageSize       = 100
	maxFeedbackItems     = 25
	maxFeedbackBodyBytes = 2000

	labelAutomation    = "faberops.dev/automation"
	labelTriggerSource = "faberops.dev/trigger-source"
)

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

// SelectActionableFeedback filters raw reviews and inline comments down to
// actionable items on headCommitSHA (CHANGES_REQUESTED reviews and inline
// comments whose parent review is not APPROVED, DISMISSED or PENDING).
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

// PRApprovalEvent carries a forge pull request review approval event used to
// approve a WaitingApproval HITL run directly from a pull request review.
type PRApprovalEvent struct {
	Namespace string
	RepoOwner string
	RepoName  string
	PRNumber  int
	HeadSHA   string
	Reviewer  string
	Body      string
	State     string
}

// SelectApprovingReviewers returns the latest decisive APPROVED review per
// reviewer on headCommitSHA. If a reviewer later submitted CHANGES_REQUESTED
// on the same head commit, their earlier approval is superseded.
func SelectApprovingReviewers(reviews []PRReviewFeedback, headCommitSHA string) []PRReviewFeedback {
	headSHA := strings.TrimSpace(headCommitSHA)
	matchesHead := func(itemSHA string) bool {
		s := strings.TrimSpace(itemSHA)
		if headSHA == "" || s == "" {
			return true
		}
		return strings.EqualFold(s, headSHA)
	}

	latestByAuthor := make(map[string]PRReviewFeedback)
	for _, r := range reviews {
		state := strings.ToUpper(strings.TrimSpace(r.State))
		if state != "APPROVED" && state != "CHANGES_REQUESTED" {
			continue
		}
		if !matchesHead(r.HeadCommitSHA) {
			continue
		}
		authorKey := strings.ToLower(strings.TrimSpace(r.Author))
		if authorKey == "" {
			continue
		}
		prev, ok := latestByAuthor[authorKey]
		if !ok || r.SubmittedAt.After(prev.SubmittedAt) || (r.SubmittedAt.Equal(prev.SubmittedAt) && r.ReviewID > prev.ReviewID) {
			cp := r
			cp.State = state
			if cp.HeadCommitSHA == "" {
				cp.HeadCommitSHA = headSHA
			}
			latestByAuthor[authorKey] = cp
		}
	}

	approved := make([]PRReviewFeedback, 0, len(latestByAuthor))
	for _, r := range latestByAuthor {
		if r.State == "APPROVED" {
			approved = append(approved, r)
		}
	}
	sort.Slice(approved, func(i, j int) bool {
		if !approved[i].SubmittedAt.Equal(approved[j].SubmittedAt) {
			return approved[i].SubmittedAt.Before(approved[j].SubmittedAt)
		}
		return approved[i].ReviewID < approved[j].ReviewID
	})
	return approved
}

// PRFeedbackSyncerConfig configures the forge-agnostic PRFeedbackSyncer.
type PRFeedbackSyncerConfig struct {
	Store           store.Store
	K8sClient       client.Client
	ForgeFactory    Factory
	HTTPClient      *http.Client
	Metrics         *observability.Metrics
	Interval        time.Duration
	LearningEnabled bool
	MemoryEnabled   bool
	Logger          *slog.Logger
	Now             func() time.Time
	// OnPRRevert is invoked when a pull request is detected as reverted so the
	// caller can automatically demote earned trust on Automation.status.trust[].
	OnPRRevert func(ctx context.Context, namespace, automationName string, prNumber int, detail string) error
	// OnPRApproval is invoked when an open pull request tied to a WaitingApproval
	// run receives an APPROVED review on the current head SHA.
	OnPRApproval func(ctx context.Context, ev PRApprovalEvent) (bool, error)
}

// PRFeedbackSyncer polls GitHub, GitLab, Forgejo and Gitea for stored runs whose
// PR/MR state is still "open", syncs merged/closed transitions back into store
// and AutomationRun CR status, and triggers bounded pr_feedback follow-up runs
// for automations that enable PR feedback handling.
type PRFeedbackSyncer struct {
	store           store.Store
	k8sClient       client.Client
	forgeFactory    Factory
	httpClient      *http.Client
	metrics         *observability.Metrics
	interval        time.Duration
	learningEnabled bool
	memoryEnabled   bool
	logger          *slog.Logger
	now             func() time.Time
	onPRRevert      func(ctx context.Context, namespace, automationName string, prNumber int, detail string) error
	onPRApproval    func(ctx context.Context, ev PRApprovalEvent) (bool, error)
}

// NewPRFeedbackSyncer constructs a forge-agnostic PRFeedbackSyncer.
func NewPRFeedbackSyncer(cfg PRFeedbackSyncerConfig) (*PRFeedbackSyncer, error) {
	if cfg.Store == nil {
		return nil, errors.New("forge: store is required for PR feedback syncer")
	}
	if cfg.K8sClient == nil {
		return nil, errors.New("forge: k8s client is required for PR feedback syncer")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &PRFeedbackSyncer{
		store:           cfg.Store,
		k8sClient:       cfg.K8sClient,
		forgeFactory:    cfg.ForgeFactory,
		httpClient:      cfg.HTTPClient,
		metrics:         cfg.Metrics,
		interval:        cfg.Interval,
		learningEnabled: cfg.LearningEnabled,
		memoryEnabled:   cfg.MemoryEnabled,
		logger:          logger,
		now:             cfg.Now,
		onPRRevert:      cfg.OnPRRevert,
		onPRApproval:    cfg.OnPRApproval,
	}, nil
}

// Start runs periodic PR/MR sync ticks until ctx is cancelled.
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
	prInfo    PRInfo
}

// SyncOnce executes a single feedback synchronization pass across all stored
// runs with pr_state="open", constructing one Forge driver per repository.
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
			PRState: string(faberv1beta1.PullRequestStateOpen),
			Limit:   prSyncPageSize,
			Offset:  offset,
		})
		if err != nil {
			return nil, fmt.Errorf("forge: list open PR runs: %w", err)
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
	var repo faberv1beta1.Repository
	if err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: key.namespace, Name: key.repoName}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			s.logger.Warn("skip PR sync for missing Repository",
				slog.String("namespace", key.namespace),
				slog.String("repository", key.repoName),
			)
			return nil
		}
		return fmt.Errorf("forge: load Repository %s/%s: %w", key.namespace, key.repoName, err)
	}

	drv, err := s.buildForge(ctx, &repo)
	if err != nil {
		return fmt.Errorf("forge: build driver for %s/%s: %w", key.namespace, key.repoName, err)
	}

	ef := repo.Spec.EffectiveForge()
	learningActive := s.isLearningActive(&repo)
	infoCache := make(map[int]PRInfo)
	stillOpen := make(map[openPRGroupKey]*openPRGroup)
	stillOpenKeys := make([]openPRGroupKey, 0)
	prFaberSHAs := make(map[int]map[string]struct{})
	prLatestRun := make(map[int]store.Run)
	for i := range runs {
		run := runs[i]
		if sha := strings.ToLower(strings.TrimSpace(run.PRCommitSHA)); sha != "" {
			if prFaberSHAs[run.PRNumber] == nil {
				prFaberSHAs[run.PRNumber] = make(map[string]struct{})
			}
			prFaberSHAs[run.PRNumber][sha] = struct{}{}
		}
		if cur, ok := prLatestRun[run.PRNumber]; !ok || isNewerRun(run, cur) {
			prLatestRun[run.PRNumber] = run
		}
	}
	recordedClosed := make(map[int]bool)
	recordedHumanEdit := make(map[int]bool)
	var errs []error

	for i := range runs {
		run := runs[i]
		prInfo, cached := infoCache[run.PRNumber]
		if !cached {
			fetched, fetchErr := drv.GetPullRequestInfo(ctx, run.PRNumber)
			if fetchErr != nil {
				errs = append(errs, fmt.Errorf("forge(%s): fetch PR #%d for %s/%s: %w", drv.Provider(), run.PRNumber, ef.Owner, ef.Repo, fetchErr))
				continue
			}
			prInfo = *fetched
			infoCache[run.PRNumber] = prInfo
		}

		if prInfo.State == faberv1beta1.PullRequestStateMerged || prInfo.State == faberv1beta1.PullRequestStateClosed {
			prevState := run.PRState
			run.PRState = string(prInfo.State)
			if err := s.store.UpdateRun(ctx, &run); err != nil {
				errs = append(errs, fmt.Errorf("forge: update store pr_state for run %q: %w", run.ID, err))
				continue
			}

			s.patchRunCRStatusBestEffort(ctx, run.Namespace, run.Name, prInfo.State)
			s.publishPRStateChanged(ctx, &run, prevState, prInfo.State)

			if run.Phase == string(faberv1beta1.RunPhaseWaitingApproval) {
				nowFn := s.now
				if nowFn == nil {
					nowFn = time.Now
				}
				switch prInfo.State {
				case faberv1beta1.PullRequestStateClosed:
					if _, decErr := s.store.DecideCheckpoint(ctx, run.ID, store.ApprovalDecisionRejected, "github:pr-closed", fmt.Sprintf("PR #%d closed without merge", run.PRNumber), nowFn().UTC()); decErr != nil && !errors.Is(decErr, store.ErrConflict) && !errors.Is(decErr, store.ErrNotFound) {
						s.logger.Warn("reject checkpoint on closed PR failed", slog.String("run_id", run.ID), slog.Any("error", decErr))
					}
				case faberv1beta1.PullRequestStateMerged:
					if _, decErr := s.store.DecideCheckpoint(ctx, run.ID, store.ApprovalDecisionApproved, "github:pr-merged", fmt.Sprintf("PR #%d merged externally", run.PRNumber), nowFn().UTC()); decErr != nil && !errors.Is(decErr, store.ErrConflict) && !errors.Is(decErr, store.ErrNotFound) {
						s.logger.Warn("approve checkpoint on merged PR failed", slog.String("run_id", run.ID), slog.Any("error", decErr))
					}
				}
			}

			if prInfo.State == faberv1beta1.PullRequestStateClosed && s.onPRRevert != nil && strings.TrimSpace(run.PolicyName) != "" {
				if demErr := s.onPRRevert(ctx, run.Namespace, run.PolicyName, run.PRNumber, fmt.Sprintf("PR #%d closed without merge", run.PRNumber)); demErr != nil {
					errs = append(errs, fmt.Errorf("forge: demote trust on closed PR #%d: %w", run.PRNumber, demErr))
				}
			}

			if learningActive {
				latest := prLatestRun[run.PRNumber]
				switch prInfo.State {
				case faberv1beta1.PullRequestStateClosed:
					if !recordedClosed[run.PRNumber] {
						recordedClosed[run.PRNumber] = true
						s.recordClosedPRSignal(ctx, drv, &repo, latest, prInfo)
					}
				case faberv1beta1.PullRequestStateMerged:
					if !recordedHumanEdit[run.PRNumber] {
						recordedHumanEdit[run.PRNumber] = true
						s.recordHumanEditPRSignal(ctx, drv, &repo, latest, prInfo, prFaberSHAs[run.PRNumber])
					}
				}
			}
			continue
		}

		if prInfo.State == faberv1beta1.PullRequestStateOpen {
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

	autoCache := make(map[string]*faberv1beta1.Automation)
	var existingCRs []faberv1beta1.AutomationRun
	crsLoaded := false

	for _, gk := range stillOpenKeys {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}

		auto, loaded := autoCache[gk.policyName]
		if !loaded {
			var fetched faberv1beta1.Automation
			if getErr := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: key.namespace, Name: gk.policyName}, &fetched); getErr != nil {
				if !apierrors.IsNotFound(getErr) {
					errs = append(errs, fmt.Errorf("forge: load Automation %s/%s: %w", key.namespace, gk.policyName, getErr))
				}
				autoCache[gk.policyName] = nil
				continue
			}
			auto = &fetched
			autoCache[gk.policyName] = auto
		}
		if auto == nil || auto.Spec.Suspended {
			continue
		}
		memoryActive := s.memoryEnabled && auto.Spec.Memory
		if !automationRespondsToPRFeedback(auto) && !learningActive && !memoryActive {
			continue
		}

		if !crsLoaded {
			var runList faberv1beta1.AutomationRunList
			if listErr := s.k8sClient.List(ctx, &runList, client.InNamespace(key.namespace)); listErr != nil {
				errs = append(errs, fmt.Errorf("forge: list AutomationRuns in %s: %w", key.namespace, listErr))
				break
			}
			existingCRs = runList.Items
			crsLoaded = true
		}

		created, fbErr := s.syncOpenPRFeedback(ctx, drv, &repo, auto, stillOpen[gk], existingCRs)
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

func automationRespondsToPRFeedback(auto *faberv1beta1.Automation) bool {
	if auto == nil {
		return false
	}
	if auto.Spec.Parameters != nil && strings.EqualFold(strings.TrimSpace(auto.Spec.Parameters["respondToPRFeedback"]), "true") {
		return true
	}
	if auto.Annotations != nil && strings.EqualFold(strings.TrimSpace(auto.Annotations["faberops.dev/respond-to-pr-feedback"]), "true") {
		return true
	}
	return false
}

func (s *PRFeedbackSyncer) syncOpenPRFeedback(
	ctx context.Context,
	drv Forge,
	repo *faberv1beta1.Repository,
	auto *faberv1beta1.Automation,
	grp *openPRGroup,
	existingCRs []faberv1beta1.AutomationRun,
) (*faberv1beta1.AutomationRun, error) {
	latestRun := grp.latestRun
	prNumber := latestRun.PRNumber
	ef := repo.Spec.EffectiveForge()

	branch := strings.TrimSpace(grp.prInfo.HeadRef)
	if branch == "" {
		branch = strings.TrimSpace(latestRun.PRBranch)
	}
	branchPrefix := NormalizeBranchPrefix(ef.BranchPrefix)
	if branch != "" && !strings.HasPrefix(branch, branchPrefix) {
		return nil, nil
	}
	if branch == "" {
		if det, err := DeterministicBranchName(ef.BranchPrefix, auto.Name, latestRun.DedupeKey, ef.DefaultBranch); err == nil {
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

	reviews, err := drv.ListPullRequestReviews(ctx, prNumber)
	if err != nil {
		return nil, fmt.Errorf("forge(%s): list reviews for PR #%d: %w", drv.Provider(), prNumber, err)
	}
	comments, err := drv.ListPullRequestReviewComments(ctx, prNumber)
	if err != nil {
		return nil, fmt.Errorf("forge(%s): list review comments for PR #%d: %w", drv.Provider(), prNumber, err)
	}

	// PR review comments only create sticky learning constraints or Gold memory
	// when they carry an explicit `/faber remember` marker (never offhand remarks).
	allFeedback := make([]PRReviewFeedback, 0, len(reviews)+len(comments))
	allFeedback = append(allFeedback, reviews...)
	allFeedback = append(allFeedback, comments...)
	if s.isLearningActive(repo) {
		s.recordReviewLearningSignals(ctx, repo, auto.Name, latestRun, prNumber, headSHA, allFeedback)
	}
	if s.memoryEnabled && auto != nil && auto.Spec.Memory {
		s.recordPRRememberMemory(ctx, auto, latestRun, prNumber, allFeedback)
	}

	if latestRun.Phase == string(faberv1beta1.RunPhaseWaitingApproval) && s.onPRApproval != nil {
		approvers := SelectApprovingReviewers(reviews, headSHA)
		for _, rev := range approvers {
			handled, appErr := s.onPRApproval(ctx, PRApprovalEvent{
				Namespace: latestRun.Namespace,
				RepoOwner: ef.Owner,
				RepoName:  ef.Repo,
				PRNumber:  prNumber,
				HeadSHA:   headSHA,
				Reviewer:  strings.TrimSpace(rev.Author),
				Body:      strings.TrimSpace(rev.Body),
				State:     "APPROVED",
			})
			if appErr != nil {
				s.logger.Warn("pr review approval handler failed",
					slog.Int("pr", prNumber),
					slog.String("reviewer", rev.Author),
					slog.Any("error", appErr),
				)
				continue
			}
			if handled {
				return nil, nil
			}
		}
	}

	actionable := SelectActionableFeedback(reviews, comments, headSHA)
	if len(actionable) == 0 {
		return nil, nil
	}
	if !automationRespondsToPRFeedback(auto) {
		return nil, nil
	}

	processedReviews, processedComments, processedWatermarks, err := s.loadProcessedFeedback(ctx, auto.Name, prNumber, grp.runIDs, existingCRs)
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
		s.recordFeedbackMetric(auto.Name, observability.PRFeedbackOutcomeSkippedDuplicate)
		s.logger.Info("skipping duplicate PR review feedback",
			slog.String("provider", string(drv.Provider())),
			slog.String("automation", auto.Name),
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
		s.recordFeedbackMetric(auto.Name, observability.PRFeedbackOutcomeSkippedDuplicate)
		s.logger.Info("skipping duplicate PR review feedback watermark",
			slog.String("provider", string(drv.Provider())),
			slog.String("automation", auto.Name),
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

	blocked, reason, err := s.checkFollowUpBudget(ctx, auto, latestRun.DedupeKey, existingCRs, now)
	if err != nil {
		return nil, err
	}
	if blocked {
		s.recordFeedbackMetric(auto.Name, observability.PRFeedbackOutcomeSkippedBudget)
		s.logger.Info("skipping PR review feedback follow-up due to automation budget",
			slog.String("provider", string(drv.Provider())),
			slog.String("automation", auto.Name),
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
		return nil, fmt.Errorf("forge: marshal PR feedback input for PR #%d: %w", prNumber, err)
	}

	annotations := map[string]string{
		faberv1beta1.AnnotationPRFeedbackWatermark: watermark,
		faberv1beta1.AnnotationPRNumber:            strconv.Itoa(prNumber),
	}
	if len(reviewIDs) > 0 {
		annotations[faberv1beta1.AnnotationPRReviewIDs] = joinInt64s(reviewIDs)
	}
	if len(commentIDs) > 0 {
		annotations[faberv1beta1.AnnotationPRCommentIDs] = joinInt64s(commentIDs)
	}

	followUp := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      makePRFeedbackRunName(auto.Name, prNumber),
			Namespace: auto.Namespace,
			Labels: map[string]string{
				labelAutomation:    auto.Name,
				labelTriggerSource: faberv1beta1.TriggerSourcePRFeedback,
			},
			Annotations: annotations,
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: faberv1beta1.TriggerSourcePRFeedback,
			DedupeKey:     latestRun.DedupeKey,
			DryRun:        false,
			Input:         &apiextensionsv1.JSON{Raw: rawInput},
		},
	}
	if err := s.k8sClient.Create(ctx, followUp); err != nil {
		return nil, fmt.Errorf("forge: create pr_feedback AutomationRun for PR #%d: %w", prNumber, err)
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
			PolicyName:  auto.Name,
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

	s.recordFeedbackMetric(auto.Name, observability.PRFeedbackOutcomeTriggered)
	s.logger.Info("triggered follow-up automation run for PR review feedback",
		slog.String("provider", string(drv.Provider())),
		slog.String("automation", auto.Name),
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
	automationName string,
	prNumber int,
	runIDs []string,
	existingCRs []faberv1beta1.AutomationRun,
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
			return nil, nil, nil, fmt.Errorf("forge: list steps for run %q: %w", runID, err)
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
		if cr.Spec.AutomationRef.Name != automationName || cr.Spec.TriggerSource != faberv1beta1.TriggerSourcePRFeedback {
			continue
		}
		if cr.Annotations == nil {
			continue
		}
		if cr.Annotations[faberv1beta1.AnnotationPRNumber] != prNumStr {
			continue
		}
		if wm := strings.TrimSpace(cr.Annotations[faberv1beta1.AnnotationPRFeedbackWatermark]); wm != "" {
			watermarks[wm] = struct{}{}
		}
		for _, id := range parseInt64List(cr.Annotations[faberv1beta1.AnnotationPRReviewIDs]) {
			reviewIDs[id] = struct{}{}
		}
		for _, id := range parseInt64List(cr.Annotations[faberv1beta1.AnnotationPRCommentIDs]) {
			commentIDs[id] = struct{}{}
		}
	}

	return reviewIDs, commentIDs, watermarks, nil
}

func (s *PRFeedbackSyncer) checkFollowUpBudget(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	dedupeKey string,
	existingCRs []faberv1beta1.AutomationRun,
	now time.Time,
) (bool, string, error) {
	var limits *faberv1beta1.RunLimits
	if auto.Spec.Overrides != nil && auto.Spec.Overrides.Limits != nil {
		limits = auto.Spec.Overrides.Limits
	}
	maxConcurrent := 1
	if limits != nil && limits.MaxConcurrent > 0 {
		maxConcurrent = int(limits.MaxConcurrent)
	}

	activeRuns := 0
	for i := range existingCRs {
		cr := &existingCRs[i]
		if cr.Spec.AutomationRef.Name != auto.Name {
			continue
		}
		if !cr.Status.Phase.IsTerminal() {
			if dedupeKey != "" && cr.Spec.DedupeKey == dedupeKey {
				return true, "active_run_for_key", nil
			}
			activeRuns++
		}
	}
	if activeRuns >= maxConcurrent {
		return true, "max_concurrent", nil
	}

	if strings.TrimSpace(dedupeKey) == "" {
		return false, "", nil
	}

	hasCooldown := limits != nil && limits.Cooldown != nil && limits.Cooldown.Duration > 0
	if !hasCooldown {
		return false, "", nil
	}

	cutoff := now.Add(-limits.Cooldown.Duration)
	maxPerKey := 1

	countedKeys := make(map[string]struct{})
	recordRun := func(key, phase string, ts time.Time) {
		if phase == string(faberv1beta1.RunPhaseSkipped) || phase == string(faberv1beta1.RunPhaseCancelled) {
			return
		}
		if ts.IsZero() || ts.Before(cutoff) {
			return
		}
		countedKeys[key] = struct{}{}
	}

	storeRuns, err := s.store.ListRuns(ctx, store.RunFilter{
		PolicyName: auto.Name,
		DedupeKey:  dedupeKey,
		Limit:      200,
	})
	if err != nil {
		return false, "", fmt.Errorf("forge: list runs for %s/%s budget check: %w", auto.Name, dedupeKey, err)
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
		if cr.Spec.AutomationRef.Name != auto.Name || cr.Spec.DedupeKey != dedupeKey {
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
		return true, "cooldown", nil
	}
	return false, "", nil
}

func (s *PRFeedbackSyncer) recordFeedbackMetric(policyName, outcome string) {
	if s.metrics != nil && policyName != "" {
		s.metrics.IncPRFeedbackRun(policyName, outcome)
	}
}

func (s *PRFeedbackSyncer) buildForge(ctx context.Context, repo *faberv1beta1.Repository) (Forge, error) {
	if s.forgeFactory != nil {
		return s.forgeFactory(ctx, repo)
	}
	return NewFromRepository(ctx, s.k8sClient, repo, s.httpClient, s.metrics, s.now)
}

func (s *PRFeedbackSyncer) patchRunCRStatusBestEffort(ctx context.Context, namespace, name string, newState faberv1beta1.PullRequestState) {
	if namespace == "" || name == "" {
		return
	}
	var cr faberv1beta1.AutomationRun
	if err := s.k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &cr); err != nil {
		if !apierrors.IsNotFound(err) {
			s.logger.Warn("load AutomationRun for PR state patch failed",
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
		s.logger.Warn("patch AutomationRun PR state failed",
			slog.String("namespace", namespace),
			slog.String("name", name),
			slog.String("pr_state", string(newState)),
			slog.Any("error", err),
		)
	}
}

func (s *PRFeedbackSyncer) publishPRStateChanged(ctx context.Context, run *store.Run, prevState string, newState faberv1beta1.PullRequestState) {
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

func (s *PRFeedbackSyncer) isLearningActive(repo *faberv1beta1.Repository) bool {
	return s.learningEnabled && repo != nil && repo.Spec.EffectiveLearning().Enabled
}

func (s *PRFeedbackSyncer) recordReviewLearningSignals(
	ctx context.Context,
	repo *faberv1beta1.Repository,
	policyName string,
	latestRun store.Run,
	prNumber int,
	headSHA string,
	items []PRReviewFeedback,
) {
	for _, item := range items {
		directive, ok := memory.ExtractRememberDirective(item.Body)
		if !ok {
			continue
		}
		redacted, _ := memory.Redact(directive)
		body := collapseSingleLine(redacted, 400)
		if body == "" {
			continue
		}
		summary := fmt.Sprintf("PR #%d remembered feedback", prNumber)
		if item.Path != "" {
			if item.Line > 0 {
				summary = fmt.Sprintf("PR #%d inline remembered feedback at %s:%d", prNumber, item.Path, item.Line)
			} else {
				summary = fmt.Sprintf("PR #%d inline remembered feedback at %s", prNumber, item.Path)
			}
		}
		candidate := body
		if item.Path != "" && !strings.Contains(strings.ToLower(candidate), strings.ToLower(item.Path)) {
			candidate = fmt.Sprintf("For %s: %s", item.Path, body)
		}
		fp := learningFingerprint(
			store.LearningSignalSourcePRReview,
			repo.Namespace,
			repo.Name,
			strconv.Itoa(prNumber),
			strconv.FormatInt(item.ReviewID, 10),
			strconv.FormatInt(item.CommentID, 10),
			strings.ToLower(strings.TrimSpace(headSHA)),
		)
		s.recordLearningSignal(ctx, &store.LearningSignal{
			RepoNamespace: repo.Namespace,
			RepoName:      repo.Name,
			PolicyName:    policyName,
			RunID:         latestRun.ID,
			Source:        store.LearningSignalSourcePRReview,
			PRNumber:      prNumber,
			Actor:         strings.TrimSpace(item.Author),
			Summary:       summary,
			RuleCandidate: candidate,
			Fingerprint:   fp,
		})
	}
}

func (s *PRFeedbackSyncer) recordPRRememberMemory(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	latestRun store.Run,
	prNumber int,
	items []PRReviewFeedback,
) {
	if s.store == nil || auto == nil || strings.TrimSpace(auto.Namespace) == "" {
		return
	}
	memSvc, err := memory.NewService(memory.ServiceConfig{
		Store:  s.store,
		Logger: s.logger,
		Now:    s.now,
	})
	if err != nil {
		return
	}
	for _, item := range items {
		if _, _, recErr := memSvc.RecordFromPRRemember(ctx, memory.PRRememberInput{
			TenantNamespace: auto.Namespace,
			AutomationName:  auto.Name,
			RunID:           latestRun.ID,
			PRNumber:        prNumber,
			Path:            item.Path,
			Actor:           item.Author,
			CommentBody:     item.Body,
		}); recErr != nil {
			s.logger.Warn("record /faber remember Gold memory failed",
				slog.String("namespace", auto.Namespace),
				slog.String("automation", auto.Name),
				slog.Int("pr_number", prNumber),
				slog.Any("error", recErr),
			)
		}
	}
}

func (s *PRFeedbackSyncer) recordClosedPRSignal(
	ctx context.Context,
	drv Forge,
	repo *faberv1beta1.Repository,
	run store.Run,
	prInfo PRInfo,
) {
	var note, actor string
	if reviews, err := drv.ListPullRequestReviews(ctx, run.PRNumber); err == nil {
		for i := len(reviews) - 1; i >= 0; i-- {
			if body := collapseSingleLine(reviews[i].Body, 400); body != "" {
				note = body
				actor = strings.TrimSpace(reviews[i].Author)
				break
			}
		}
	}
	if note == "" {
		if comments, err := drv.ListPullRequestReviewComments(ctx, run.PRNumber); err == nil {
			for i := len(comments) - 1; i >= 0; i-- {
				if body := collapseSingleLine(comments[i].Body, 400); body != "" {
					note = body
					actor = strings.TrimSpace(comments[i].Author)
					break
				}
			}
		}
	}

	summary := fmt.Sprintf("PR #%d closed without merge", run.PRNumber)
	var candidate string
	switch {
	case note != "":
		candidate = fmt.Sprintf("Do not repeat closed PR #%d approach: %s", run.PRNumber, note)
	case strings.TrimSpace(run.TargetPath) != "":
		candidate = fmt.Sprintf("Avoid unmerged changes to %s from closed PR #%d (%s)", strings.TrimSpace(run.TargetPath), run.PRNumber, run.PolicyName)
	case strings.TrimSpace(run.RootCause) != "":
		candidate = fmt.Sprintf("Avoid repeating closed PR #%d approach for %s", run.PRNumber, collapseSingleLine(run.RootCause, 200))
	default:
		branch := strings.TrimSpace(prInfo.HeadRef)
		if branch == "" {
			branch = strings.TrimSpace(run.PRBranch)
		}
		candidate = fmt.Sprintf("Avoid repeating unmerged change from closed PR #%d (%s)", run.PRNumber, branch)
	}

	fp := learningFingerprint(
		store.LearningSignalSourcePRClosed,
		repo.Namespace,
		repo.Name,
		strconv.Itoa(run.PRNumber),
		strings.ToLower(strings.TrimSpace(prInfo.HeadSHA)),
	)
	s.recordLearningSignal(ctx, &store.LearningSignal{
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		PolicyName:    run.PolicyName,
		RunID:         run.ID,
		Source:        store.LearningSignalSourcePRClosed,
		PRNumber:      run.PRNumber,
		Actor:         actor,
		Summary:       summary,
		RuleCandidate: candidate,
		Fingerprint:   fp,
	})
}

func (s *PRFeedbackSyncer) recordHumanEditPRSignal(
	ctx context.Context,
	drv Forge,
	repo *faberv1beta1.Repository,
	run store.Run,
	prInfo PRInfo,
	faberSHAs map[string]struct{},
) {
	headSHA := strings.TrimSpace(prInfo.HeadSHA)
	if headSHA == "" || len(faberSHAs) == 0 {
		return
	}
	if _, matchedFaber := faberSHAs[strings.ToLower(headSHA)]; matchedFaber {
		return
	}

	var note, actor string
	if reviews, err := drv.ListPullRequestReviews(ctx, run.PRNumber); err == nil {
		for i := len(reviews) - 1; i >= 0; i-- {
			if body := collapseSingleLine(reviews[i].Body, 300); body != "" {
				note = body
				actor = strings.TrimSpace(reviews[i].Author)
				break
			}
		}
	}

	shortHead := headSHA
	if len(shortHead) > 12 {
		shortHead = shortHead[:12]
	}
	summary := fmt.Sprintf("PR #%d merged after human edits on branch (head %s)", run.PRNumber, shortHead)
	candidate := fmt.Sprintf("Follow human follow-up edits applied before merging PR #%d for policy %s", run.PRNumber, run.PolicyName)
	if strings.TrimSpace(run.TargetPath) != "" {
		candidate = fmt.Sprintf("Follow human follow-up edits on %s from merged PR #%d", strings.TrimSpace(run.TargetPath), run.PRNumber)
	}
	if note != "" {
		candidate = fmt.Sprintf("%s: %s", candidate, note)
	}

	fp := learningFingerprint(
		store.LearningSignalSourcePRHumanEdit,
		repo.Namespace,
		repo.Name,
		strconv.Itoa(run.PRNumber),
		strings.ToLower(headSHA),
	)
	s.recordLearningSignal(ctx, &store.LearningSignal{
		RepoNamespace: repo.Namespace,
		RepoName:      repo.Name,
		PolicyName:    run.PolicyName,
		RunID:         run.ID,
		Source:        store.LearningSignalSourcePRHumanEdit,
		PRNumber:      run.PRNumber,
		Actor:         actor,
		Summary:       summary,
		RuleCandidate: candidate,
		Fingerprint:   fp,
	})
}

func (s *PRFeedbackSyncer) recordLearningSignal(ctx context.Context, sig *store.LearningSignal) {
	if s.store == nil || sig == nil {
		return
	}
	if strings.TrimSpace(sig.ID) == "" {
		sig.ID = uuid.NewString()
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	if sig.CreatedAt.IsZero() {
		sig.CreatedAt = nowFn().UTC()
	}
	created, err := s.store.RecordLearningSignal(ctx, sig)
	if err != nil {
		s.logger.Warn("record learning signal failed",
			slog.String("source", sig.Source),
			slog.String("repo", sig.RepoNamespace+"/"+sig.RepoName),
			slog.Int("pr_number", sig.PRNumber),
			slog.Any("error", err),
		)
		return
	}
	if created && s.metrics != nil {
		s.metrics.IncLearningSignal(sig.Source)
	}
}

func learningFingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:16])
}

func collapseSingleLine(raw string, maxBytes int) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	if maxBytes > 0 && len(joined) > maxBytes {
		joined = strings.TrimSpace(joined[:maxBytes])
	}
	return joined
}
