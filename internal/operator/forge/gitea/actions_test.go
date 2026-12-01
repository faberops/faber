package gitea_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	forgegitea "github.com/faberops/faber/internal/operator/forge/gitea"
)

func mustWriteJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode json: %v", err)
	}
}

func TestGiteaForgeClientActions(t *testing.T) {
	t.Parallel()

	var (
		issueCreates  atomic.Int32
		labelAdds     atomic.Int32
		commitCalls   atomic.Int32
		mergeCalls    atomic.Int32
		lastIssueBody string
		lastComment   string
		lastCommitMsg string
		lastMergeDo   string
		lastAutoMerge bool
		prAuthor      = "dependabot[bot]"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token gt-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/faberops/demo/issues":
			mustWriteJSON(t, w, []map[string]any{
				{
					"number":   3,
					"title":    "Existing Forgejo Issue",
					"html_url": "https://git.example.com/faberops/demo/issues/3",
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/faberops/demo/issues":
			issueCreates.Add(1)
			var req struct {
				Title     string   `json:"title"`
				Body      string   `json:"body"`
				Assignees []string `json:"assignees"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastIssueBody = req.Body
			if len(req.Assignees) != 1 || req.Assignees[0] != "jan" {
				http.Error(w, "missing assignee", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{
				"number":   9,
				"html_url": "https://git.example.com/faberops/demo/issues/9",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/faberops/demo/labels":
			mustWriteJSON(t, w, []map[string]any{
				{"id": 10, "name": "security"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/faberops/demo/issues/9/labels":
			labelAdds.Add(1)
			mustWriteJSON(t, w, []map[string]any{
				{"id": 10, "name": "security"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/faberops/demo/issues/21/comments":
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastComment = req.Body
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{
				"id":       404,
				"html_url": "https://git.example.com/faberops/demo/pulls/21#issuecomment-404",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/faberops/demo/pulls/21":
			mustWriteJSON(t, w, map[string]any{
				"state":    "open",
				"merged":   false,
				"html_url": "https://git.example.com/faberops/demo/pulls/21",
				"user":     map[string]any{"login": prAuthor},
				"head":     map[string]any{"sha": "gthead111", "ref": "dependabot/go-1.27"},
				"base":     map[string]any{"ref": "main"},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/faberops/demo/contents/"):
			mustWriteJSON(t, w, map[string]any{"sha": "blobsha111"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/faberops/demo/contents":
			commitCalls.Add(1)
			var req struct {
				Branch  string `json:"branch"`
				Message string `json:"message"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.Branch != "dependabot/go-1.27" {
				http.Error(w, "unexpected branch", http.StatusBadRequest)
				return
			}
			lastCommitMsg = req.Message
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{
				"commit": map[string]any{"sha": "gtcommit222"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/faberops/demo/pulls/21/merge":
			mergeCalls.Add(1)
			var req struct {
				Do                     string `json:"Do"`
				MergeWhenChecksSucceed bool   `json:"merge_when_checks_succeed"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastMergeDo = req.Do
			lastAutoMerge = req.MergeWhenChecksSucceed
			if req.MergeWhenChecksSucceed {
				w.WriteHeader(http.StatusCreated)
				return
			}
			w.WriteHeader(http.StatusOK)

		default:
			http.Error(w, "unexpected path: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitea.New(forgegitea.Config{
		Provider:      faberv1alpha1.ForgeProviderForgejo,
		BaseURL:       srv.URL,
		Owner:         "faberops",
		Repo:          "demo",
		DefaultBranch: "main",
		Token:         "gt-secret",
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var fc forge.Client = drv
	ctx := context.Background()

	// 1. CreateIssue (new + dedupe).
	created, err := fc.CreateIssue(ctx, forge.CreateIssueRequest{
		Title:         "New Forgejo Issue",
		Body:          "Found drift.",
		Labels:        []string{"security"},
		Assignees:     []string{"jan"},
		DedupeByTitle: true,
		Attribution:   &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("CreateIssue(new): %v", err)
	}
	if created.Deduplicated || created.Number != 9 || labelAdds.Load() != 1 {
		t.Fatalf("CreateIssue(new) = %+v, labelAdds=%d", created, labelAdds.Load())
	}
	if !strings.Contains(lastIssueBody, forgetypes.PRFooterAttribution) {
		t.Fatalf("missing footer attribution in body: %q", lastIssueBody)
	}

	deduped, err := fc.CreateIssue(ctx, forge.CreateIssueRequest{
		Title:         "Existing Forgejo Issue",
		DedupeByTitle: true,
	})
	if err != nil {
		t.Fatalf("CreateIssue(dedupe): %v", err)
	}
	if !deduped.Deduplicated || deduped.Number != 3 || issueCreates.Load() != 1 {
		t.Fatalf("CreateIssue(dedupe) = %+v, creates=%d", deduped, issueCreates.Load())
	}

	// 2. CommentOnPR.
	comment, err := fc.CommentOnPR(ctx, forge.CommentOnPRRequest{
		PRNumber:    21,
		Body:        "Breaking Change Impact Audit: safe.",
		Attribution: &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("CommentOnPR: %v", err)
	}
	if comment.ID != 404 || !strings.Contains(lastComment, forgetypes.PRFooterAttribution) {
		t.Fatalf("CommentOnPR = %+v, body=%q", comment, lastComment)
	}

	// 3. PushToPR fail-closed + success.
	diff := &sandbox.DiffResult{
		Additions: []sandbox.FileChange{{Path: "go.mod", Content: []byte("module demo\n")}},
	}
	if _, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber:       21,
		AllowedAuthors: []string{"*"},
		Diff:           diff,
	}); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("expected wildcard rejection error, got %v", err)
	}
	if _, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber:       21,
		AllowedAuthors: []string{"renovate[bot]"},
		Diff:           diff,
	}); err == nil || !strings.Contains(err.Error(), "not in allowedAuthors") {
		t.Fatalf("expected author rejection error, got %v", err)
	}
	if commitCalls.Load() != 0 {
		t.Fatalf("expected 0 commits on rejected PushToPR, got %d", commitCalls.Load())
	}

	pushed, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber:       21,
		AllowedAuthors: []string{"dependabot[bot]"},
		Headline:       "fix(go): tidy module",
		Body:           "Fixed go.mod after bump.",
		Diff:           diff,
		Attribution:    &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("PushToPR(allowed): %v", err)
	}
	if pushed.CommitSHA != "gtcommit222" || pushed.Author != "dependabot[bot]" {
		t.Fatalf("PushToPR = %+v", pushed)
	}
	if !strings.Contains(lastCommitMsg, "Co-authored-by: FaberOps <noreply@faberops.dev>") {
		t.Fatalf("expected Co-authored-by trailer, got %q", lastCommitMsg)
	}

	// 4. EnableAutoMerge + MergePR.
	am, err := fc.EnableAutoMerge(ctx, forge.AutoMergeRequest{
		PRNumber:    21,
		MergeMethod: forge.MergeMethodSquash,
	})
	if err != nil {
		t.Fatalf("EnableAutoMerge: %v", err)
	}
	if !am.Enabled || am.Merged || !lastAutoMerge || lastMergeDo != "squash" {
		t.Fatalf("EnableAutoMerge = %+v, do=%q auto=%v", am, lastMergeDo, lastAutoMerge)
	}

	merged, err := fc.MergePR(ctx, forge.AutoMergeRequest{
		PRNumber:    21,
		MergeMethod: forge.MergeMethodRebase,
	})
	if err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if !merged.Merged || lastAutoMerge || lastMergeDo != "rebase" || mergeCalls.Load() != 2 {
		t.Fatalf("MergePR = %+v", merged)
	}
}
