package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegithub "github.com/faberops/faber/internal/operator/forge/github"
)

func TestGitHubCreatePRReviewPostsStructuredReview(t *testing.T) {
	t.Parallel()

	var (
		reviewCalls   int
		lastEvent     string
		lastCommitID  string
		lastBody      string
		lastPath      string
		lastLine      int
		lastSide      string
		lastBodyOfCmt string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/repos/faberops/demo/pulls/12/reviews" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		reviewCalls++
		var req struct {
			CommitID string `json:"commit_id"`
			Body     string `json:"body"`
			Event    string `json:"event"`
			Comments []struct {
				Path string `json:"path"`
				Line int    `json:"line"`
				Side string `json:"side"`
				Body string `json:"body"`
			} `json:"comments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastEvent = req.Event
		lastCommitID = req.CommitID
		lastBody = req.Body
		if len(req.Comments) != 1 {
			http.Error(w, "expected one comment", http.StatusBadRequest)
			return
		}
		lastPath = req.Comments[0].Path
		lastLine = req.Comments[0].Line
		lastSide = req.Comments[0].Side
		lastBodyOfCmt = req.Comments[0].Body
		w.WriteHeader(http.StatusOK)
		mustWriteJSON(t, w, map[string]any{
			"id":       555,
			"html_url": "https://github.com/faberops/demo/pull/12#pullrequestreview-555",
			"state":    "COMMENTED",
		})
	}))
	defer srv.Close()

	drv, err := forgegithub.New(forgegithub.Config{
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "ghp_secret_token",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.CreatePRReview(context.Background(), forgetypes.PRReviewRequest{
		PRNumber:  12,
		CommitSHA: "abc123",
		Body:      "Two findings.",
		Event:     forgetypes.ReviewEventComment,
		Comments: []forgetypes.PRReviewComment{{
			Path:       "charts/faber/values.yaml",
			Line:       42,
			Side:       forgetypes.ReviewSideRight,
			Body:       "Pin the tag.",
			Suggestion: "tag: 1.2.3",
		}},
	})
	if err != nil {
		t.Fatalf("CreatePRReview: %v", err)
	}
	if reviewCalls != 1 {
		t.Fatalf("expected one review call, got %d", reviewCalls)
	}
	if res.ID != 555 || res.Event != forgetypes.ReviewEventComment {
		t.Fatalf("unexpected review result: %+v", res)
	}
	if lastEvent != "COMMENT" || lastCommitID != "abc123" || lastBody != "Two findings." {
		t.Fatalf("unexpected review payload: event=%q commit=%q body=%q", lastEvent, lastCommitID, lastBody)
	}
	if lastPath != "charts/faber/values.yaml" || lastLine != 42 || lastSide != "RIGHT" {
		t.Fatalf("unexpected comment anchor: path=%q line=%d side=%q", lastPath, lastLine, lastSide)
	}
	if !strings.Contains(lastBodyOfCmt, "```suggestion\ntag: 1.2.3\n```") {
		t.Fatalf("comment body missing suggestion block: %q", lastBodyOfCmt)
	}
}

func TestGitHubCreatePRReviewRejectsInvalidRequest(t *testing.T) {
	t.Parallel()

	drv, err := forgegithub.New(forgegithub.Config{
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "ghp_secret_token",
		APIBaseURL: "https://api.github.com",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var fc forge.Client = drv

	if _, err := fc.CreatePRReview(context.Background(), forgetypes.PRReviewRequest{PRNumber: 12}); err == nil {
		t.Fatal("expected review without commit sha to be rejected")
	}
}

func TestGitHubSetCommitStatusPublishesStatus(t *testing.T) {
	t.Parallel()

	var (
		statusCalls int
		lastState   string
		lastContext string
		lastDesc    string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/repos/faberops/demo/statuses/abc123" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		statusCalls++
		var req struct {
			State       string `json:"state"`
			Context     string `json:"context"`
			Description string `json:"description"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastState = req.State
		lastContext = req.Context
		lastDesc = req.Description
		w.WriteHeader(http.StatusCreated)
		mustWriteJSON(t, w, map[string]any{
			"id":    77,
			"url":   "https://github.com/faberops/demo/commit/abc123",
			"state": "success",
		})
	}))
	defer srv.Close()

	drv, err := forgegithub.New(forgegithub.Config{
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "ghp_secret_token",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.SetCommitStatus(context.Background(), forgetypes.CommitStatusRequest{
		SHA:         "abc123",
		Context:     "faber/review",
		State:       forgetypes.CommitStatusStateSuccess,
		Description: strings.Repeat("y", 200),
	})
	if err != nil {
		t.Fatalf("SetCommitStatus: %v", err)
	}
	if statusCalls != 1 {
		t.Fatalf("expected one status call, got %d", statusCalls)
	}
	if res.ID != 77 || res.State != forgetypes.CommitStatusStateSuccess {
		t.Fatalf("unexpected commit status result: %+v", res)
	}
	if lastState != "success" || lastContext != "faber/review" {
		t.Fatalf("unexpected commit status payload: state=%q context=%q", lastState, lastContext)
	}
	if len(lastDesc) != forgetypes.MaxCommitStatusDescriptionLength {
		t.Fatalf("expected truncated description of %d chars, got %d", forgetypes.MaxCommitStatusDescriptionLength, len(lastDesc))
	}
}

func TestGitHubCheckCollaboratorPermission(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/faberops/demo/collaborators/admin-user/permission":
			mustWriteJSON(t, w, map[string]any{"permission": "admin"})
		case "/repos/faberops/demo/collaborators/read-user/permission":
			mustWriteJSON(t, w, map[string]any{"permission": "read"})
		case "/repos/faberops/demo/collaborators/missing-user/permission":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegithub.New(forgegithub.Config{
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "ghp_secret_token",
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var fc forge.Client = drv
	ctx := context.Background()

	perm, err := fc.CheckCollaboratorPermission(ctx, "admin-user")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(admin-user): %v", err)
	}
	if perm != forge.CollaboratorPermissionAdmin {
		t.Fatalf("admin-user permission = %q, want admin", perm)
	}
	if !forge.CanTriggerCommand(perm) {
		t.Fatal("admin permission must be allowed to trigger a command")
	}

	perm, err = fc.CheckCollaboratorPermission(ctx, "read-user")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(read-user): %v", err)
	}
	if perm != forge.CollaboratorPermissionRead {
		t.Fatalf("read-user permission = %q, want read", perm)
	}
	if forge.CanTriggerCommand(perm) {
		t.Fatal("read permission must not be allowed to trigger a command")
	}

	perm, err = fc.CheckCollaboratorPermission(ctx, "missing-user")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(missing-user): %v", err)
	}
	if perm != forge.CollaboratorPermissionNone {
		t.Fatalf("missing-user permission = %q, want none", perm)
	}
}

func TestGitHubFindPRAnswerChecksLaterPagesAndIgnoresPendingReviews(t *testing.T) {
	t.Parallel()
	const marker = "original-delivery"
	marked := forgetypes.AppendReviewAnswerMarker("Review result", marker)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		var result []map[string]string
		switch r.URL.Path {
		case "/repos/example/demo/pulls/42/reviews":
			if page == "1" {
				result = []map[string]string{{"body": marked, "state": "PENDING"}}
			}
		case "/repos/example/demo/issues/42/comments":
			switch page {
			case "1":
				result = []map[string]string{{"body": "Unrelated comment"}}
			case "2":
				result = []map[string]string{{"body": marked}}
			}
		default:
			t.Errorf("unexpected lookup path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Errorf("encode answers: %v", err)
		}
	}))
	defer srv.Close()
	drv, err := forgegithub.New(forgegithub.Config{APIBaseURL: srv.URL, Owner: "example", Repo: "demo", Token: "test-token", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := drv.FindPRAnswer(t.Context(), 42, marker, true); err != nil || found {
		t.Fatalf("pending review is not visible, found=%v err=%v", found, err)
	}
	if found, err := drv.FindPRAnswer(t.Context(), 42, marker, false); err != nil || !found {
		t.Fatalf("expected comment on later page, found=%v err=%v", found, err)
	}
}
