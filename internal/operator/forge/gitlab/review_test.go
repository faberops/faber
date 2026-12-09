package gitlab_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegitlab "github.com/faberops/faber/internal/operator/forge/gitlab"
)

func TestGitLabCreatePRReviewPostsDiscussionsAndApproves(t *testing.T) {
	t.Parallel()

	var (
		discussionCalls int
		approveCalls    int
		lastPositions   []map[string]any
		lastBodies      []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "glpat-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		rawPath := r.URL.EscapedPath()

		switch {
		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests/33":
			mustWriteJSON(t, w, map[string]any{
				"iid": 33,
				"diff_refs": map[string]any{
					"base_sha":  "base123",
					"head_sha":  "head123",
					"start_sha": "start123",
				},
			})

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests/33/discussions":
			discussionCalls++
			var req struct {
				Body     string         `json:"body"`
				Position map[string]any `json:"position"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastBodies = append(lastBodies, req.Body)
			if req.Position != nil {
				lastPositions = append(lastPositions, req.Position)
			}
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{
				"id": "discussion-" + strings.TrimSpace(req.Body),
				"notes": []map[string]any{
					{"id": 900 + discussionCalls},
				},
			})

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests/33/approve":
			approveCalls++
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{"id": 33, "state": "opened"})

		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:    srv.URL,
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "glpat-secret",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.CreatePRReview(context.Background(), forgetypes.PRReviewRequest{
		PRNumber:  33,
		CommitSHA: "head123",
		Body:      "One finding.",
		Event:     forgetypes.ReviewEventApprove,
		Comments: []forgetypes.PRReviewComment{{
			Path: "charts/faber/values.yaml",
			Line: 12,
			Side: forgetypes.ReviewSideRight,
			Body: "Pin the tag.",
		}},
	})
	if err != nil {
		t.Fatalf("CreatePRReview: %v", err)
	}
	if res.Event != forgetypes.ReviewEventApprove {
		t.Fatalf("unexpected review event: %q", res.Event)
	}
	if discussionCalls != 2 {
		t.Fatalf("expected one note and one inline discussion, got %d", discussionCalls)
	}
	if approveCalls != 1 {
		t.Fatalf("expected one approve call, got %d", approveCalls)
	}
	if len(lastPositions) != 1 {
		t.Fatalf("expected one anchored discussion, got %d", len(lastPositions))
	}
	position := lastPositions[0]
	if position["new_path"] != "charts/faber/values.yaml" || position["new_line"] != float64(12) {
		t.Fatalf("unexpected discussion position: %+v", position)
	}
	if position["base_sha"] != "base123" || position["head_sha"] != "head123" {
		t.Fatalf("unexpected discussion diff refs: %+v", position)
	}
}

func TestGitLabCreatePRReviewRejectsRequestChanges(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unexpected request", http.StatusNotFound)
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:    srv.URL,
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "glpat-secret",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	var fc forge.Client = drv

	_, err = fc.CreatePRReview(context.Background(), forgetypes.PRReviewRequest{
		PRNumber:  33,
		CommitSHA: "head123",
		Body:      "Needs work.",
		Event:     forgetypes.ReviewEventRequestChanges,
	})
	if err == nil {
		t.Fatal("expected request changes review to be rejected")
	}
	if !errors.Is(err, forge.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}
}

func TestGitLabSetCommitStatusMapsStates(t *testing.T) {
	t.Parallel()

	var lastState string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "glpat-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.EscapedPath() != "/api/v4/projects/faberops%2Fdemo/statuses/abc123" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		var req struct {
			State string `json:"state"`
			Name  string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastState = req.State
		if req.Name != "faber/review" {
			http.Error(w, "unexpected status name", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		mustWriteJSON(t, w, map[string]any{"id": 4242, "sha": "abc123", "status": "failed"})
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:    srv.URL,
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "glpat-secret",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.SetCommitStatus(context.Background(), forgetypes.CommitStatusRequest{
		SHA:         "abc123",
		Context:     "faber/review",
		State:       forgetypes.CommitStatusStateError,
		Description: "risk 3/5",
	})
	if err != nil {
		t.Fatalf("SetCommitStatus: %v", err)
	}
	if res.ID != 4242 {
		t.Fatalf("unexpected commit status result: %+v", res)
	}
	if lastState != "failed" {
		t.Fatalf("expected gitlab failed state, got %q", lastState)
	}
}

func TestGitLabCheckCollaboratorPermission(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "glpat-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/faberops%2Fdemo/members/all/owner":
			mustWriteJSON(t, w, map[string]any{"access_level": 50})
		case "/api/v4/projects/faberops%2Fdemo/members/all/developer":
			mustWriteJSON(t, w, map[string]any{"access_level": 30})
		case "/api/v4/projects/faberops%2Fdemo/members/all/guest":
			mustWriteJSON(t, w, map[string]any{"access_level": 10})
		case "/api/v4/projects/faberops%2Fdemo/members/all/missing":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:    srv.URL,
		Owner:      "faberops",
		Repo:       "demo",
		Token:      "glpat-secret",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	var fc forge.Client = drv
	ctx := context.Background()

	perm, err := fc.CheckCollaboratorPermission(ctx, "owner")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(owner): %v", err)
	}
	if perm != forge.CollaboratorPermissionAdmin {
		t.Fatalf("owner permission = %q, want admin", perm)
	}

	perm, err = fc.CheckCollaboratorPermission(ctx, "developer")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(developer): %v", err)
	}
	if perm != forge.CollaboratorPermissionWrite {
		t.Fatalf("developer permission = %q, want write", perm)
	}

	perm, err = fc.CheckCollaboratorPermission(ctx, "guest")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(guest): %v", err)
	}
	if perm != forge.CollaboratorPermissionRead {
		t.Fatalf("guest permission = %q, want read", perm)
	}
	if forge.CanTriggerCommand(perm) {
		t.Fatal("guest permission must not be allowed to trigger a command")
	}

	perm, err = fc.CheckCollaboratorPermission(ctx, "missing")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(missing): %v", err)
	}
	if perm != forge.CollaboratorPermissionNone {
		t.Fatalf("missing permission = %q, want none", perm)
	}
}

func TestGitLabRecoversPartiallyDeliveredCommentReview(t *testing.T) {
	t.Parallel()
	const marker = "original-delivery"
	summaryMarker := fmt.Sprintf("%x", sha256.Sum256([]byte(marker+":0")))
	inlineMarker := fmt.Sprintf("%x", sha256.Sum256([]byte(marker+":1")))
	const mr = "/api/v4/projects/example%2Fdemo/merge_requests/42"
	posted := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.EscapedPath() == mr+"/discussions":
			if r.URL.Query().Get("page") != "1" {
				mustWriteJSON(t, w, []any{})
				return
			}
			mustWriteJSON(t, w, []any{map[string]any{"notes": []any{
				map[string]any{"id": 11, "body": forgetypes.AppendReviewAnswerMarker("Review summary", summaryMarker)},
			}}})
		case r.Method == http.MethodGet && r.URL.EscapedPath() == mr:
			mustWriteJSON(t, w, map[string]any{"diff_refs": map[string]string{
				"base_sha": "base", "head_sha": "abcd1234", "start_sha": "start",
			}})
		case r.Method == http.MethodPost && r.URL.EscapedPath() == mr+"/discussions":
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode discussion: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			posted <- request
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{"notes": []any{map[string]any{"id": 12}}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	drv, err := forgegitlab.New(forgegitlab.Config{BaseURL: srv.URL, Owner: "example", Repo: "demo", Token: "test-token", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	res, duplicate, err := drv.DeliverPRCommentReview(t.Context(), forge.PRReviewRequest{
		PRNumber:  42,
		CommitSHA: "abcd1234",
		Event:     forge.ReviewEventComment,
		Body:      "Review summary",
		Comments:  []forge.PRReviewComment{{Path: "manifest.yaml", Line: 1, Body: "Missing a limit."}},
	}, marker, true)
	if err != nil || duplicate || res == nil || res.ID != 11 || len(posted) != 1 {
		t.Fatalf("expected the missing inline discussion only, res=%+v duplicate=%v posts=%d err=%v", res, duplicate, len(posted), err)
	}
	inline := <-posted
	if body, ok := inline["body"].(string); !ok || !forgetypes.HasReviewAnswerMarker(body, inlineMarker) || inline["position"] == nil {
		t.Fatalf("expected marked inline discussion, got %+v", inline)
	}
}
