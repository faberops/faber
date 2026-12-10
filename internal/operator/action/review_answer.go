package action

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// ReviewAnswerStore keeps a durable distinction between a pending attempt and
// confirmed delivery. A recovered attempt reuses the original forge marker.
type ReviewAnswerStore interface {
	ClaimReviewAnswer(ctx context.Context, key, token string, now, until time.Time) (marker string, delivered bool, err error)
	FinishReviewAnswer(ctx context.Context, key, token string, delivered bool) error
}

// ReviewAnswerTracker implements ReviewAnswerStore when no durable store is configured.
type ReviewAnswerTracker struct {
	mu      sync.Mutex
	answers map[string]reviewAnswerLease
}

type reviewAnswerLease struct {
	marker    string
	token     string
	until     time.Time
	delivered bool
}

// NewReviewAnswerTracker returns an in-memory answer tracker.
func NewReviewAnswerTracker() *ReviewAnswerTracker {
	return &ReviewAnswerTracker{answers: make(map[string]reviewAnswerLease)}
}

// ClaimReviewAnswer acquires a lease unless an active lease or confirmation exists.
func (t *ReviewAnswerTracker) ClaimReviewAnswer(_ context.Context, key, token string, now, until time.Time) (string, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	lease := t.answers[key]
	if lease.delivered || now.Before(lease.until) {
		return "", lease.delivered, nil
	}
	if lease.marker == "" {
		lease.marker = token
	}
	lease.token, lease.until = token, until
	t.answers[key] = lease
	return lease.marker, false, nil
}

// FinishReviewAnswer records the result and releases the caller's lease.
func (t *ReviewAnswerTracker) FinishReviewAnswer(_ context.Context, key, token string, delivered bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	lease := t.answers[key]
	if lease.token != token {
		return errors.New("review answer lease no longer held")
	}
	lease.token, lease.until, lease.delivered = "", time.Time{}, delivered
	t.answers[key] = lease
	return nil
}

// The lease outlives the forge attempt. If the process stops, a subsequent
// worker can recover the same marker after the lease expires.
const reviewAnswerLeaseDuration = time.Minute

func deliverReviewComment[T any](
	ctx context.Context,
	st ReviewAnswerStore,
	key string,
	deliver func(context.Context, string, bool) (*T, bool, error),
) (*T, bool, error) {
	if key == "" {
		return deliver(ctx, "", false)
	}
	token := uuid.NewString()
	marker, acquired, delivered, err := waitForReviewAnswerClaim(ctx, st, key, token)
	if err != nil || delivered {
		return nil, delivered, err
	}

	writeCtx, cancel := context.WithDeadline(ctx, acquired.Add(reviewAnswerLeaseDuration/2))
	defer cancel()
	res, found, err := deliver(writeCtx, marker, marker != token)

	// Use a fresh bounded context even when the caller's write was canceled.
	// If finishing also fails, the lease still expires and the marker survives.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	finishErr := st.FinishReviewAnswer(finishCtx, key, token, err == nil)
	return res, found, errors.Join(err, finishErr)
}

// Give a concurrent writer time to finish. Only a confirmed row is a duplicate.
func waitForReviewAnswerClaim(ctx context.Context, st ReviewAnswerStore, key, token string) (string, time.Time, bool, error) {
	waitCtx, cancel := context.WithTimeout(ctx, reviewAnswerLeaseDuration+time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		now := time.Now()
		marker, delivered, err := st.ClaimReviewAnswer(waitCtx, key, token, now, now.Add(reviewAnswerLeaseDuration))
		if err != nil || delivered || marker != "" {
			return marker, now, delivered, err
		}
		select {
		case <-waitCtx.Done():
			return "", time.Time{}, false, waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func findReviewAnswer(ctx context.Context, fc forge.Client, pr int, marker string, review bool) (bool, error) {
	finder, ok := fc.(forge.PRAnswerFinder)
	if !ok {
		return false, errors.New("forge cannot reconcile interrupted pull request answers")
	}
	return finder.FindPRAnswer(ctx, pr, marker, review)
}

func (r *Router) postReview(ctx context.Context, repoKey string, req forge.PRReviewRequest) (*forge.PRReviewResult, bool, error) {
	if req.Event != forge.ReviewEventComment {
		res, err := r.forge.CreatePRReview(ctx, req)
		return res, false, err
	}
	key := reviewAnswerDedupKey(repoKey, req.PRNumber, req.CommitSHA, "review:"+string(req.Event), req.Body, req.Comments)
	return deliverReviewComment(ctx, r.reviewAnswers, key, func(ctx context.Context, marker string, recovering bool) (*forge.PRReviewResult, bool, error) {
		if multiPartForge, ok := r.forge.(forge.PRCommentReviewDelivery); ok && marker != "" {
			return multiPartForge.DeliverPRCommentReview(ctx, req, marker, recovering)
		}
		if recovering {
			found, err := findReviewAnswer(ctx, r.forge, req.PRNumber, marker, true)
			if err != nil || found {
				return nil, found, err
			}
		}
		req.Body = forgetypes.AppendReviewAnswerMarker(req.Body, marker)
		res, err := r.forge.CreatePRReview(ctx, req)
		return res, false, err
	})
}
