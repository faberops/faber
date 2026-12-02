package gitea_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegitea "github.com/faberops/faber/internal/operator/forge/gitea"
)

func TestGiteaCreatePRReviewPostsReview(t *testing.T) {
	t.Parallel()

	var (
		reviewCalls int
		lastEvent   string
		lastPath    string
		lastLine    int
		lastSide    string
		lastBody    string
		lastCmtBody string
		lastAuthHdr string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		lastAuthHdr = r.Header.Get("Authorization")
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/infra/platform/pulls/9/reviews" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		reviewCalls++
		var req struct {
			Body     string `json:"body"`
			Event    string `json:"event"`
			Comments []struct {
				Path string `json:"path"`
				Body string `json:"body"`
				Line int    `json:"line"`
				Side string `json:"side"`
			} `json:"comments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastEvent = req.Event
		lastBody = req.Body
		if len(req.Comments) != 1 {
			http.Error(w, "expected one comment", http.StatusBadRequest)
			return
		}
		lastPath = req.Comments[0].Path
		lastLine = req.Comments[0].Line
		lastSide = req.Comments[0].Side
		lastCmtBody = req.Comments[0].Body
		w.WriteHeader(http.StatusOK)
		mustWriteJSON(t, w, map[string]any{"id": 321, "state": "REQUEST_CHANGES"})
	}))
	defer srv.Close()

	drv, err := forgegitea.New(forgegitea.Config{
		Provider:   faberv1beta1.ForgeProviderForgejo,
		BaseURL:    srv.URL,
		Owner:      "infra",
		Repo:       "platform",
		Token:      "forgejo-token",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.CreatePRReview(context.Background(), forgetypes.PRReviewRequest{
		PRNumber:  9,
		CommitSHA: "def456",
		Body:      "One finding.",
		Event:     forgetypes.ReviewEventRequestChanges,
		Comments: []forgetypes.PRReviewComment{{
			Path:       "charts/faber/values.yaml",
			Line:       7,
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
	if res.ID != 321 || res.Event != forgetypes.ReviewEventRequestChanges {
		t.Fatalf("unexpected review result: %+v", res)
	}
	if lastEvent != "REQUEST_CHANGES" || lastBody != "One finding." {
		t.Fatalf("unexpected review payload: event=%q body=%q", lastEvent, lastBody)
	}
	if lastPath != "charts/faber/values.yaml" || lastLine != 7 || lastSide != "RIGHT" {
		t.Fatalf("unexpected comment anchor: path=%q line=%d side=%q", lastPath, lastLine, lastSide)
	}
	if !strings.Contains(lastCmtBody, "```suggestion\ntag: 1.2.3\n```") {
		t.Fatalf("comment body missing suggestion block: %q", lastCmtBody)
	}
	if lastAuthHdr != "token forgejo-token" {
		t.Fatalf("unexpected authorization header: %q", lastAuthHdr)
	}
}

func TestGiteaSetCommitStatusPublishesStatus(t *testing.T) {
	t.Parallel()

	var lastState string
	var lastContext string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/infra/platform/statuses/def456" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		var req struct {
			State   string `json:"state"`
			Context string `json:"context"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastState = req.State
		lastContext = req.Context
		w.WriteHeader(http.StatusCreated)
		mustWriteJSON(t, w, map[string]any{"id": 88, "state": "success"})
	}))
	defer srv.Close()

	drv, err := forgegitea.New(forgegitea.Config{
		BaseURL:    srv.URL,
		Owner:      "infra",
		Repo:       "platform",
		Token:      "forgejo-token",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}
	var fc forge.Client = drv

	res, err := fc.SetCommitStatus(context.Background(), forgetypes.CommitStatusRequest{
		SHA:         "def456",
		Context:     "faber/review",
		State:       forgetypes.CommitStatusStateSuccess,
		Description: "risk 1/5",
	})
	if err != nil {
		t.Fatalf("SetCommitStatus: %v", err)
	}
	if res.ID != 88 || res.State != forgetypes.CommitStatusStateSuccess {
		t.Fatalf("unexpected commit status result: %+v", res)
	}
	if lastState != "success" || lastContext != "faber/review" {
		t.Fatalf("unexpected commit status payload: state=%q context=%q", lastState, lastContext)
	}
}

func TestGiteaCheckCollaboratorPermission(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/repos/infra/platform/collaborators/maintainer/permission":
			mustWriteJSON(t, w, map[string]any{"permission": "maintain"})
		case "/api/v1/repos/infra/platform/collaborators/reader/permission":
			mustWriteJSON(t, w, map[string]any{"permission": "read"})
		case "/api/v1/repos/infra/platform/collaborators/missing/permission":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitea.New(forgegitea.Config{
		BaseURL:    srv.URL,
		Owner:      "infra",
		Repo:       "platform",
		Token:      "forgejo-token",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitea.New: %v", err)
	}
	var fc forge.Client = drv
	ctx := context.Background()

	perm, err := fc.CheckCollaboratorPermission(ctx, "maintainer")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(maintainer): %v", err)
	}
	if perm != forge.CollaboratorPermissionMaintain {
		t.Fatalf("maintainer permission = %q, want maintain", perm)
	}
	if !forge.CanTriggerCommand(perm) {
		t.Fatal("maintain permission must be allowed to trigger a command")
	}

	perm, err = fc.CheckCollaboratorPermission(ctx, "reader")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(reader): %v", err)
	}
	if perm != forge.CollaboratorPermissionRead {
		t.Fatalf("reader permission = %q, want read", perm)
	}

	perm, err = fc.CheckCollaboratorPermission(ctx, "missing")
	if err != nil {
		t.Fatalf("CheckCollaboratorPermission(missing): %v", err)
	}
	if perm != forge.CollaboratorPermissionNone {
		t.Fatalf("missing permission = %q, want none", perm)
	}
}
