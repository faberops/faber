package gitlab_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegitlab "github.com/faberops/faber/internal/operator/forge/gitlab"
)

func mustWriteJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode json: %v", err)
	}
}

func TestGitLabForgeClientActions(t *testing.T) {
	t.Parallel()

	var (
		issueCreates   atomic.Int32
		commitCalls    atomic.Int32
		mergeCalls     atomic.Int32
		lastIssueDesc  string
		lastNoteBody   string
		lastCommitMsg  string
		lastAutoMerge  bool
		lastSquashFlag bool
		mrAuthor       = "renovate[bot]"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "glpat-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		rawPath := r.URL.EscapedPath()

		switch {
		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/issues":
			mustWriteJSON(t, w, []map[string]any{
				{
					"iid":     5,
					"title":   "Existing GitLab Alert",
					"web_url": "https://gitlab.example.com/faberops/demo/-/issues/5",
				},
			})

		case r.Method == http.MethodGet && rawPath == "/api/v4/users":
			mustWriteJSON(t, w, []map[string]any{
				{"id": 101, "username": "jan"},
			})

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/issues":
			issueCreates.Add(1)
			var req struct {
				Title       string  `json:"title"`
				Description string  `json:"description"`
				Labels      string  `json:"labels"`
				AssigneeIDs []int64 `json:"assignee_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastIssueDesc = req.Description
			if req.Labels != "security,automated" || len(req.AssigneeIDs) != 1 || req.AssigneeIDs[0] != 101 {
				http.Error(w, "unexpected issue fields", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{
				"iid":     12,
				"web_url": "https://gitlab.example.com/faberops/demo/-/issues/12",
			})

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests/33/notes":
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastNoteBody = req.Body
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{"id": 505})

		case r.Method == http.MethodGet && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests/33":
			mustWriteJSON(t, w, map[string]any{
				"state":         "opened",
				"sha":           "glhead111",
				"source_branch": "renovate/redis-7.x",
				"target_branch": "main",
				"web_url":       "https://gitlab.example.com/faberops/demo/-/merge_requests/33",
				"author":        map[string]any{"username": mrAuthor},
			})

		case r.Method == http.MethodHead && strings.Contains(rawPath, "/repository/files/"):
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && rawPath == "/api/v4/projects/faberops%2Fdemo/repository/commits":
			commitCalls.Add(1)
			var req struct {
				Branch        string `json:"branch"`
				CommitMessage string `json:"commit_message"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.Branch != "renovate/redis-7.x" {
				http.Error(w, "unexpected branch", http.StatusBadRequest)
				return
			}
			lastCommitMsg = req.CommitMessage
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{"id": "glcommit222"})

		case r.Method == http.MethodPut && rawPath == "/api/v4/projects/faberops%2Fdemo/merge_requests/33/merge":
			mergeCalls.Add(1)
			var req struct {
				Squash                    bool `json:"squash"`
				MergeWhenPipelineSucceeds bool `json:"merge_when_pipeline_succeeds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastAutoMerge = req.MergeWhenPipelineSucceeds
			lastSquashFlag = req.Squash
			state := "merged"
			if req.MergeWhenPipelineSucceeds {
				state = "opened"
			}
			mustWriteJSON(t, w, map[string]any{
				"state":            state,
				"merge_commit_sha": "glmerge333",
			})

		default:
			http.Error(w, "unexpected path: "+r.Method+" "+rawPath, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:       srv.URL,
		Owner:         "faberops",
		Repo:          "demo",
		DefaultBranch: "main",
		Token:         "glpat-secret",
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var fc forge.Client = drv
	ctx := context.Background()

	// 1. CreateIssue (new + dedupe).
	created, err := fc.CreateIssue(ctx, forge.CreateIssueRequest{
		Title:         "New GitLab Issue",
		Body:          "Details here.",
		Labels:        []string{"security", "automated"},
		Assignees:     []string{"jan"},
		DedupeByTitle: true,
		Attribution:   &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("CreateIssue(new): %v", err)
	}
	if created.Deduplicated || created.Number != 12 {
		t.Fatalf("CreateIssue(new) = %+v", created)
	}
	if !strings.Contains(lastIssueDesc, forgetypes.PRFooterAttribution) {
		t.Fatalf("missing footer attribution in description: %q", lastIssueDesc)
	}

	deduped, err := fc.CreateIssue(ctx, forge.CreateIssueRequest{
		Title:         "Existing GitLab Alert",
		DedupeByTitle: true,
	})
	if err != nil {
		t.Fatalf("CreateIssue(dedupe): %v", err)
	}
	if !deduped.Deduplicated || deduped.Number != 5 || issueCreates.Load() != 1 {
		t.Fatalf("CreateIssue(dedupe) = %+v, creates=%d", deduped, issueCreates.Load())
	}

	// 2. CommentOnPR.
	comment, err := fc.CommentOnPR(ctx, forge.CommentOnPRRequest{
		PRNumber:    33,
		Body:        "Impact audit passed.",
		Attribution: &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("CommentOnPR: %v", err)
	}
	if comment.ID != 505 || !strings.Contains(lastNoteBody, forgetypes.PRFooterAttribution) {
		t.Fatalf("CommentOnPR = %+v, body=%q", comment, lastNoteBody)
	}

	// 3. PushToPR author allowlist rejection & success.
	diff := &sandbox.DiffResult{
		Additions: []sandbox.FileChange{{Path: "apps/redis/values.yaml", Content: []byte("tag: 7.4\n")}},
	}
	if _, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber:       33,
		AllowedAuthors: []string{"dependabot[bot]"},
		Diff:           diff,
	}); err == nil || !strings.Contains(err.Error(), "not in allowedAuthors") {
		t.Fatalf("expected author rejection error, got %v", err)
	}
	if commitCalls.Load() != 0 {
		t.Fatalf("expected 0 commits on rejected PushToPR, got %d", commitCalls.Load())
	}

	pushed, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber:       33,
		AllowedAuthors: []string{"renovate[bot]"},
		Headline:       "fix(redis): migrate deprecated flag",
		Body:           "Updated config for Redis 7.4.",
		Diff:           diff,
		Attribution:    &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("PushToPR(allowed): %v", err)
	}
	if pushed.CommitSHA != "glcommit222" || pushed.Author != "renovate[bot]" {
		t.Fatalf("PushToPR = %+v", pushed)
	}
	if !strings.Contains(lastCommitMsg, "Co-authored-by: FaberOps <noreply@faberops.dev>") {
		t.Fatalf("expected Co-authored-by trailer in commit message, got %q", lastCommitMsg)
	}

	// 4. EnableAutoMerge + MergePR.
	am, err := fc.EnableAutoMerge(ctx, forge.AutoMergeRequest{
		PRNumber:    33,
		MergeMethod: forge.MergeMethodSquash,
	})
	if err != nil {
		t.Fatalf("EnableAutoMerge: %v", err)
	}
	if !am.Enabled || am.Merged || !lastAutoMerge || !lastSquashFlag {
		t.Fatalf("EnableAutoMerge = %+v, auto=%v squash=%v", am, lastAutoMerge, lastSquashFlag)
	}

	merged, err := fc.MergePR(ctx, forge.AutoMergeRequest{
		PRNumber:    33,
		MergeMethod: forge.MergeMethodMerge,
	})
	if err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if !merged.Merged || merged.CommitSHA != "glmerge333" || lastAutoMerge || lastSquashFlag || mergeCalls.Load() != 2 {
		t.Fatalf("MergePR = %+v", merged)
	}
}
