package forge

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"testing/quick"
	"time"
)

// Property test for commits 52d8cda and 618840c: PR review approval selection
// and actionable feedback selection must never disagree on the same reviewer
// for headSHA, and reviews from a different head commit SHA must never approve
// or block headSHA.
func TestPropertyPRReviewApprovalSupersedingAndHeadSHAIsolation(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(520800))
	reviewers := []string{"janpuc", "alice", "bob", "carol"}
	states := []string{"APPROVED", "CHANGES_REQUESTED", "COMMENTED", "DISMISSED"}
	shas := []string{"head-current", "head-stale-1", "head-stale-2"}
	baseTime := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	for trial := 0; trial < 200; trial++ {
		n := 1 + rng.Intn(16)
		reviews := make([]PRReviewFeedback, 0, n)
		for i := 0; i < n; i++ {
			reviews = append(reviews, PRReviewFeedback{
				ReviewID:      int64(i + 1),
				Author:        reviewers[rng.Intn(len(reviewers))],
				State:         states[rng.Intn(len(states))],
				Body:          fmt.Sprintf("review-%d", i),
				HeadCommitSHA: shas[rng.Intn(len(shas))],
				SubmittedAt:   baseTime.Add(time.Duration(i) * time.Minute),
			})
		}

		approvers := SelectApprovingReviewers(reviews, "head-current")
		actionable := SelectActionableFeedback(reviews, nil, "head-current")

		approverSet := make(map[string]bool, len(approvers))
		for _, a := range approvers {
			if a.State != "APPROVED" {
				t.Fatalf("trial %d: non-APPROVED review returned by SelectApprovingReviewers: %+v", trial, a)
			}
			if a.HeadCommitSHA != "head-current" {
				t.Fatalf("trial %d: stale SHA %q leaked into approvers", trial, a.HeadCommitSHA)
			}
			key := strings.ToLower(a.Author)
			if approverSet[key] {
				t.Fatalf("trial %d: duplicate approver %q", trial, a.Author)
			}
			approverSet[key] = true
		}

		for _, fb := range actionable {
			if fb.HeadCommitSHA != "head-current" {
				t.Fatalf("trial %d: stale SHA %q leaked into actionable feedback", trial, fb.HeadCommitSHA)
			}
			if approverSet[strings.ToLower(fb.Author)] {
				t.Fatalf("trial %d: author %q is both approved and unresolved CHANGES_REQUESTED on head-current", trial, fb.Author)
			}
		}
	}
}

// Property test for commit 618840c: DeterministicBranchName must NEVER target
// main, master, or the configured defaultBranch for any arbitrary inputs.
func TestPropertyDeterministicBranchNameNeverTargetsDefaultBranch(t *testing.T) {
	t.Parallel()

	cfg := &quick.Config{
		MaxCount: 250,
		Rand:     rand.New(rand.NewSource(618840)),
	}
	prop := func(prefix, policy, dedupe, defaultBranch string) bool {
		if strings.TrimSpace(defaultBranch) == "" {
			defaultBranch = "main"
		}
		branch, err := DeterministicBranchName(prefix, policy, dedupe, defaultBranch)
		if err != nil {
			return true // fail-closed rejection is always safe
		}
		lower := strings.ToLower(strings.TrimSpace(branch))
		if lower == "main" || lower == "master" || lower == strings.ToLower(strings.TrimSpace(defaultBranch)) {
			t.Logf("branch %q targeted forbidden default branch (default=%q)", branch, defaultBranch)
			return false
		}
		if strings.Contains(branch, "..") || strings.ContainsAny(branch, " \t\n\r") {
			t.Logf("branch %q contains invalid git ref characters", branch)
			return false
		}
		return true
	}
	if err := quick.Check(prop, cfg); err != nil {
		t.Fatalf("DeterministicBranchName property violated: %v", err)
	}
}

// Property test for commit 52d8cda: CanTriggerCommand must ONLY accept write,
// maintain, and admin collaborator permissions and fail closed on all others.
func TestPropertyCollaboratorPermissionAllowlistFailClosed(t *testing.T) {
	t.Parallel()

	allowed := map[CollaboratorPermission]bool{
		CollaboratorPermissionWrite:    true,
		CollaboratorPermissionMaintain: true,
		CollaboratorPermissionAdmin:    true,
	}
	for p := range allowed {
		if !CanTriggerCommand(p) {
			t.Fatalf("expected %q to be allowed", p)
		}
	}

	cfg := &quick.Config{
		MaxCount: 300,
		Rand:     rand.New(rand.NewSource(520801)),
	}
	prop := func(raw string) bool {
		p := CollaboratorPermission(raw)
		want := allowed[p]
		return CanTriggerCommand(p) == want
	}
	if err := quick.Check(prop, cfg); err != nil {
		t.Fatalf("CanTriggerCommand allowlist property violated: %v", err)
	}
}
