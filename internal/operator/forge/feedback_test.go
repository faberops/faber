package forge_test

import (
	"testing"
	"time"

	"github.com/faberops/faber/internal/operator/forge"
)

func TestSelectActionableFeedback(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 11, 28, 18, 0, 0, 0, time.UTC)
	reviews := []forge.PRReviewFeedback{
		{
			ReviewID:      100,
			Author:        "kritika[bot]",
			State:         "CHANGES_REQUESTED",
			Body:          "Old commit review.",
			HeadCommitSHA: "sha-old",
			SubmittedAt:   base,
		},
		{
			ReviewID:      101,
			Author:        "kritika[bot]",
			State:         "CHANGES_REQUESTED",
			Body:          "Please tighten the regex.",
			HeadCommitSHA: "sha-head",
			SubmittedAt:   base.Add(2 * time.Minute),
		},
		{
			ReviewID:      102,
			Author:        "human-reviewer",
			State:         "APPROVED",
			Body:          "LGTM",
			HeadCommitSHA: "sha-head",
			SubmittedAt:   base.Add(3 * time.Minute),
		},
		{
			ReviewID:      103,
			Author:        "second-reviewer",
			State:         "CHANGES_REQUESTED",
			Body:          "Fix indentation.",
			HeadCommitSHA: "sha-head",
			SubmittedAt:   base.Add(4 * time.Minute),
		},
		{
			ReviewID:      104,
			Author:        "second-reviewer",
			State:         "APPROVED",
			Body:          "Fixed now.",
			HeadCommitSHA: "sha-head",
			SubmittedAt:   base.Add(5 * time.Minute),
		},
	}
	comments := []forge.PRReviewFeedback{
		{
			ReviewID:      101,
			CommentID:     201,
			Author:        "kritika[bot]",
			Path:          "kubernetes/apps/observability/silences.yaml",
			Line:          42,
			Body:          "Missing namespace matcher.",
			HeadCommitSHA: "sha-head",
			SubmittedAt:   base.Add(2*time.Minute + time.Second),
		},
		{
			ReviewID:      102,
			CommentID:     202,
			Author:        "human-reviewer",
			Path:          "kubernetes/apps/observability/silences.yaml",
			Line:          10,
			Body:          "Nice cleanup!",
			HeadCommitSHA: "sha-head",
			SubmittedAt:   base.Add(3*time.Minute + time.Second),
		},
		{
			ReviewID:      203,
			CommentID:     203,
			Author:        "human-dev",
			State:         "COMMENTED",
			Path:          "kubernetes/apps/observability/kustomization.yaml",
			Line:          7,
			Body:          "Keep resources sorted alphabetically.",
			HeadCommitSHA: "sha-head",
			SubmittedAt:   base.Add(6 * time.Minute),
		},
	}

	actionable := forge.SelectActionableFeedback(reviews, comments, "sha-head")
	if len(actionable) != 3 {
		t.Fatalf("len(actionable) = %d, want 3: %+v", len(actionable), actionable)
	}
	if actionable[0].ReviewID != 101 || actionable[0].CommentID != 0 || actionable[0].State != "CHANGES_REQUESTED" {
		t.Fatalf("unexpected actionable[0]: %+v", actionable[0])
	}
	if actionable[1].ReviewID != 101 || actionable[1].CommentID != 201 || actionable[1].State != "CHANGES_REQUESTED" || actionable[1].Line != 42 {
		t.Fatalf("unexpected actionable[1]: %+v", actionable[1])
	}
	if actionable[2].CommentID != 203 || actionable[2].State != "COMMENTED" || actionable[2].Path != "kubernetes/apps/observability/kustomization.yaml" {
		t.Fatalf("unexpected actionable[2]: %+v", actionable[2])
	}
}
