package forgetypes_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

func TestValidateReviewEventAndSide(t *testing.T) {
	t.Parallel()

	for _, event := range []forgetypes.ReviewEvent{
		forgetypes.ReviewEventComment,
		forgetypes.ReviewEventRequestChanges,
		forgetypes.ReviewEventApprove,
	} {
		if err := forgetypes.ValidateReviewEvent(event); err != nil {
			t.Fatalf("ValidateReviewEvent(%q) = %v, want nil", event, err)
		}
	}
	if err := forgetypes.ValidateReviewEvent(forgetypes.ReviewEvent("MERGE")); err == nil {
		t.Fatal("expected unknown review event to be rejected")
	}

	normalized, err := forgetypes.NormalizeReviewEvent("")
	if err != nil || normalized != forgetypes.ReviewEventComment {
		t.Fatalf("NormalizeReviewEvent(\"\") = %q, %v, want COMMENT", normalized, err)
	}

	side, err := forgetypes.NormalizeReviewSide("")
	if err != nil || side != forgetypes.ReviewSideRight {
		t.Fatalf("NormalizeReviewSide(\"\") = %q, %v, want RIGHT", side, err)
	}
	if _, err := forgetypes.NormalizeReviewSide("middle"); err == nil {
		t.Fatal("expected unknown review side to be rejected")
	}
}

func TestValidatePRReviewRequest(t *testing.T) {
	t.Parallel()

	valid := forgetypes.PRReviewRequest{
		PRNumber:  12,
		CommitSHA: "abc123",
		Body:      "Looks good.",
		Event:     forgetypes.ReviewEventComment,
		Comments: []forgetypes.PRReviewComment{{
			Path: "charts/faber/values.yaml",
			Line: 10,
			Side: forgetypes.ReviewSideRight,
			Body: "Pin the tag.",
		}},
	}
	if err := forgetypes.ValidatePRReviewRequest(valid); err != nil {
		t.Fatalf("ValidatePRReviewRequest(valid) = %v, want nil", err)
	}

	cases := map[string]forgetypes.PRReviewRequest{
		"zero pr number": {PRNumber: 0, CommitSHA: "abc123"},
		"empty sha":      {PRNumber: 1, CommitSHA: "  "},
		"unknown event":  {PRNumber: 1, CommitSHA: "abc123", Event: forgetypes.ReviewEvent("MERGE")},
		"missing path": {PRNumber: 1, CommitSHA: "abc123", Comments: []forgetypes.PRReviewComment{{
			Line: 3,
		}}},
		"line below one": {PRNumber: 1, CommitSHA: "abc123", Comments: []forgetypes.PRReviewComment{{
			Path: "a.yaml",
			Line: 0,
		}}},
		"bad side": {PRNumber: 1, CommitSHA: "abc123", Comments: []forgetypes.PRReviewComment{{
			Path: "a.yaml",
			Line: 2,
			Side: "middle",
		}}},
	}
	for name, req := range cases {
		if err := forgetypes.ValidatePRReviewRequest(req); err == nil {
			t.Fatalf("expected ValidatePRReviewRequest to reject %s", name)
		}
	}
}

func TestRenderReviewCommentBody(t *testing.T) {
	t.Parallel()

	plain := forgetypes.RenderReviewCommentBody(forgetypes.PRReviewComment{Body: "Please pin the tag."})
	if plain != "Please pin the tag." {
		t.Fatalf("RenderReviewCommentBody(plain) = %q", plain)
	}

	withSuggestion := forgetypes.RenderReviewCommentBody(forgetypes.PRReviewComment{
		Body:       "Please pin the tag.",
		Suggestion: "tag: 1.2.3",
	})
	want := "Please pin the tag.\n\n```suggestion\ntag: 1.2.3\n```"
	if withSuggestion != want {
		t.Fatalf("RenderReviewCommentBody(suggestion) = %q, want %q", withSuggestion, want)
	}
}

func TestValidateCommitStatusRequest(t *testing.T) {
	t.Parallel()

	for _, state := range []forgetypes.CommitStatusState{
		forgetypes.CommitStatusStatePending,
		forgetypes.CommitStatusStateSuccess,
		forgetypes.CommitStatusStateFailure,
		forgetypes.CommitStatusStateError,
	} {
		req := forgetypes.CommitStatusRequest{SHA: "abc123", Context: "faber/review", State: state}
		if err := forgetypes.ValidateCommitStatusRequest(req); err != nil {
			t.Fatalf("ValidateCommitStatusRequest(%q) = %v, want nil", state, err)
		}
	}

	if err := forgetypes.ValidateCommitStatusRequest(forgetypes.CommitStatusRequest{Context: "faber/review", State: forgetypes.CommitStatusStateSuccess}); err == nil {
		t.Fatal("expected empty sha to be rejected")
	}
	if err := forgetypes.ValidateCommitStatusRequest(forgetypes.CommitStatusRequest{SHA: "abc123", State: forgetypes.CommitStatusStateSuccess}); err == nil {
		t.Fatal("expected empty context to be rejected")
	}
	if err := forgetypes.ValidateCommitStatusRequest(forgetypes.CommitStatusRequest{SHA: "abc123", Context: "faber/review", State: forgetypes.CommitStatusState("unknown")}); err == nil {
		t.Fatal("expected unknown commit status state to be rejected")
	}
}

func TestTruncateCommitStatusDescription(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 200)
	got := forgetypes.TruncateCommitStatusDescription(long)
	if len(got) != forgetypes.MaxCommitStatusDescriptionLength {
		t.Fatalf("TruncateCommitStatusDescription length = %d, want %d", len(got), forgetypes.MaxCommitStatusDescriptionLength)
	}
	if got := forgetypes.TruncateCommitStatusDescription("  risk 1/5  "); got != "risk 1/5" {
		t.Fatalf("TruncateCommitStatusDescription = %q, want %q", got, "risk 1/5")
	}
}

func TestCanTriggerCommandFailsClosed(t *testing.T) {
	t.Parallel()

	allowed := []forgetypes.CollaboratorPermission{
		forgetypes.CollaboratorPermissionWrite,
		forgetypes.CollaboratorPermissionMaintain,
		forgetypes.CollaboratorPermissionAdmin,
	}
	for _, perm := range allowed {
		if !forgetypes.CanTriggerCommand(perm) {
			t.Fatalf("CanTriggerCommand(%q) = false, want true", perm)
		}
	}

	denied := []forgetypes.CollaboratorPermission{
		forgetypes.CollaboratorPermissionNone,
		forgetypes.CollaboratorPermissionRead,
		forgetypes.CollaboratorPermissionTriage,
		forgetypes.CollaboratorPermission("unknown"),
	}
	for _, perm := range denied {
		if forgetypes.CanTriggerCommand(perm) {
			t.Fatalf("CanTriggerCommand(%q) = true, want false", perm)
		}
	}
}

func TestParseCollaboratorPermissionFailsClosed(t *testing.T) {
	t.Parallel()

	cases := map[string]forgetypes.CollaboratorPermission{
		"admin":    forgetypes.CollaboratorPermissionAdmin,
		"maintain": forgetypes.CollaboratorPermissionMaintain,
		"write":    forgetypes.CollaboratorPermissionWrite,
		"triage":   forgetypes.CollaboratorPermissionTriage,
		"read":     forgetypes.CollaboratorPermissionRead,
		"none":     forgetypes.CollaboratorPermissionNone,
		"":         forgetypes.CollaboratorPermissionNone,
		"weird":    forgetypes.CollaboratorPermissionNone,
	}
	for raw, want := range cases {
		if got := forgetypes.ParseCollaboratorPermission(raw); got != want {
			t.Fatalf("ParseCollaboratorPermission(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestUnsupportedErrorIsTyped(t *testing.T) {
	t.Parallel()

	err := forgetypes.NewUnsupportedError("gitlab", "request changes review")
	if !errors.Is(err, forgetypes.ErrUnsupported) {
		t.Fatalf("NewUnsupportedError is not ErrUnsupported: %v", err)
	}
	if !strings.Contains(err.Error(), "request changes review") {
		t.Fatalf("NewUnsupportedError message missing operation: %v", err)
	}
}
