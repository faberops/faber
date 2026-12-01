package github_test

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
	forgegithub "github.com/faberops/faber/internal/operator/forge/github"
)

func mustWriteJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode json: %v", err)
	}
}

func TestGitHubForgeClientActions(t *testing.T) {
	t.Parallel()

	var (
		issueCreates    atomic.Int32
		gqlCommits      atomic.Int32
		gqlAutoMerges   atomic.Int32
		restMerges      atomic.Int32
		lastIssueBody   string
		lastCommentBody string
		lastCommitBody  string
		prAuthor        = "renovate[bot]"
		prState         = "open"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/issues":
			mustWriteJSON(t, w, []map[string]any{
				{
					"number":       10,
					"title":        "CVE-2026-0001 in nginx",
					"html_url":     "https://github.com/faberops/demo/pull/10",
					"pull_request": map[string]any{"url": "https://api.github.com/repos/faberops/demo/pulls/10"},
				},
				{
					"number":   11,
					"title":    "Existing Open Alert",
					"html_url": "https://github.com/faberops/demo/issues/11",
				},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/faberops/demo/issues":
			issueCreates.Add(1)
			var req struct {
				Title     string   `json:"title"`
				Body      string   `json:"body"`
				Labels    []string `json:"labels"`
				Assignees []string `json:"assignees"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastIssueBody = req.Body
			if len(req.Labels) != 2 || len(req.Assignees) != 1 {
				http.Error(w, "missing labels or assignees", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{
				"number":   42,
				"html_url": "https://github.com/faberops/demo/issues/42",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/faberops/demo/issues/77/comments":
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastCommentBody = req.Body
			w.WriteHeader(http.StatusCreated)
			mustWriteJSON(t, w, map[string]any{
				"id":       9001,
				"html_url": "https://github.com/faberops/demo/pull/77#issuecomment-9001",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/pulls/77":
			mustWriteJSON(t, w, map[string]any{
				"state":    prState,
				"merged":   false,
				"html_url": "https://github.com/faberops/demo/pull/77",
				"node_id":  "PR_kwDO12345",
				"user":     map[string]any{"login": prAuthor},
				"head":     map[string]any{"sha": "headsha111", "ref": "renovate/nginx-1.x"},
				"base":     map[string]any{"ref": "main"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if strings.Contains(req.Query, "CreateCommitOnBranch") {
				gqlCommits.Add(1)
				inp, ok := req.Variables["input"].(map[string]any)
				if !ok {
					http.Error(w, "missing input", http.StatusBadRequest)
					return
				}
				msg, ok := inp["message"].(map[string]any)
				if !ok {
					http.Error(w, "missing message", http.StatusBadRequest)
					return
				}
				bodyStr, ok := msg["body"].(string)
				if !ok {
					http.Error(w, "missing body", http.StatusBadRequest)
					return
				}
				lastCommitBody = bodyStr
				mustWriteJSON(t, w, map[string]any{
					"data": map[string]any{
						"createCommitOnBranch": map[string]any{
							"commit": map[string]any{
								"oid": "newcommit222",
								"url": "https://github.com/faberops/demo/commit/newcommit222",
								"signature": map[string]any{
									"isValid": true,
									"state":   "VALID",
								},
							},
						},
					},
				})
				return
			}
			if strings.Contains(req.Query, "EnablePullRequestAutoMerge") {
				gqlAutoMerges.Add(1)
				inp, ok := req.Variables["input"].(map[string]any)
				if !ok || inp["pullRequestId"] != "PR_kwDO12345" || inp["mergeMethod"] != "SQUASH" {
					http.Error(w, "unexpected auto-merge input", http.StatusBadRequest)
					return
				}
				mustWriteJSON(t, w, map[string]any{
					"data": map[string]any{
						"enablePullRequestAutoMerge": map[string]any{
							"pullRequest": map[string]any{
								"id":               "PR_kwDO12345",
								"autoMergeRequest": map[string]any{"mergeMethod": "SQUASH"},
							},
						},
					},
				})
				return
			}
			http.Error(w, "unexpected graphql query", http.StatusBadRequest)

		case r.Method == http.MethodPut && r.URL.Path == "/repos/faberops/demo/pulls/77/merge":
			restMerges.Add(1)
			var req struct {
				MergeMethod string `json:"merge_method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.MergeMethod != "squash" {
				http.Error(w, "expected squash", http.StatusBadRequest)
				return
			}
			mustWriteJSON(t, w, map[string]any{
				"sha":    "mergesha333",
				"merged": true,
			})

		default:
			http.Error(w, "unexpected path: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegithub.New(forgegithub.Config{
		Owner:         "faberops",
		Repo:          "demo",
		DefaultBranch: "main",
		Token:         "ghp_secret_token",
		APIBaseURL:    srv.URL,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var fc forge.Client = drv
	ctx := context.Background()

	// 1. CreateIssue with dedupe skips PR with same title and creates a new issue.
	created, err := fc.CreateIssue(ctx, forge.CreateIssueRequest{
		Title:         "CVE-2026-0001 in nginx",
		Body:          "Upgrade nginx to 1.27.5.",
		Labels:        []string{"security", "automated"},
		Assignees:     []string{"jan"},
		DedupeByTitle: true,
		Attribution:   &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("CreateIssue(new): %v", err)
	}
	if created.Deduplicated || created.Number != 42 {
		t.Fatalf("CreateIssue(new) = %+v, want #42 Deduplicated=false", created)
	}
	if !strings.Contains(lastIssueBody, forgetypes.PRFooterAttribution) {
		t.Fatalf("expected FaberOps footer attribution in issue body, got %q", lastIssueBody)
	}

	// 2. CreateIssue with dedupe returns existing open issue without POSTing.
	deduped, err := fc.CreateIssue(ctx, forge.CreateIssueRequest{
		Title:         "Existing Open Alert",
		Body:          "Duplicate body",
		DedupeByTitle: true,
	})
	if err != nil {
		t.Fatalf("CreateIssue(dedupe): %v", err)
	}
	if !deduped.Deduplicated || deduped.Number != 11 {
		t.Fatalf("CreateIssue(dedupe) = %+v, want #11 Deduplicated=true", deduped)
	}
	if issueCreates.Load() != 1 {
		t.Fatalf("expected 1 issue POST, got %d", issueCreates.Load())
	}

	// 3. CommentOnPR posts markdown with attribution footer.
	comment, err := fc.CommentOnPR(ctx, forge.CommentOnPRRequest{
		PRNumber:    77,
		Body:        "## Breaking Change Impact Audit\n\nNo breaking changes detected.",
		Attribution: &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("CommentOnPR: %v", err)
	}
	if comment.ID != 9001 || !strings.Contains(lastCommentBody, forgetypes.PRFooterAttribution) {
		t.Fatalf("CommentOnPR = %+v, body=%q", comment, lastCommentBody)
	}

	diff := &sandbox.DiffResult{
		Additions: []sandbox.FileChange{{Path: "kubernetes/apps/web/helmrelease.yaml", Content: []byte("tag: 1.27.5\n")}},
	}

	// 4. PushToPR fails closed when AllowedAuthors is empty.
	if _, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber: 77,
		Diff:     diff,
	}); err == nil || !strings.Contains(err.Error(), "allowedAuthors") {
		t.Fatalf("expected fail-closed empty allowedAuthors error, got %v", err)
	}

	// 5. PushToPR fails closed when PR author is not in AllowedAuthors.
	if _, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber:       77,
		AllowedAuthors: []string{"dependabot[bot]"},
		Diff:           diff,
	}); err == nil || !strings.Contains(err.Error(), "not in allowedAuthors") {
		t.Fatalf("expected author mismatch error, got %v", err)
	}
	if gqlCommits.Load() != 0 {
		t.Fatalf("expected zero commits on rejected PushToPR, got %d", gqlCommits.Load())
	}

	// 6. PushToPR succeeds when PR author matches AllowedAuthors and appends Co-authored-by.
	pushed, err := fc.PushToPR(ctx, forge.PushToPRRequest{
		PRNumber:       77,
		AllowedAuthors: []string{"renovate[bot]", "dependabot[bot]"},
		Headline:       "fix(nginx): update config for 1.27.5",
		Body:           "Adjusted deprecated directive.",
		Diff:           diff,
		Attribution:    &forge.Attribution{Enabled: true},
	})
	if err != nil {
		t.Fatalf("PushToPR(allowed): %v", err)
	}
	if pushed.CommitSHA != "newcommit222" || !pushed.Verified || pushed.Branch != "renovate/nginx-1.x" {
		t.Fatalf("PushToPR result = %+v", pushed)
	}
	if !strings.Contains(lastCommitBody, "Co-authored-by: FaberOps <noreply@faberops.dev>") {
		t.Fatalf("expected Co-authored-by trailer in commit body, got %q", lastCommitBody)
	}

	// 7. EnableAutoMerge + MergePR.
	am, err := fc.EnableAutoMerge(ctx, forge.AutoMergeRequest{
		PRNumber:    77,
		MergeMethod: forge.MergeMethodSquash,
		CommitTitle: "chore(deps): update nginx",
	})
	if err != nil {
		t.Fatalf("EnableAutoMerge: %v", err)
	}
	if !am.Enabled || am.Merged || gqlAutoMerges.Load() != 1 {
		t.Fatalf("EnableAutoMerge = %+v, calls=%d", am, gqlAutoMerges.Load())
	}

	merged, err := fc.MergePR(ctx, forge.AutoMergeRequest{
		PRNumber:    77,
		MergeMethod: forge.MergeMethodSquash,
	})
	if err != nil {
		t.Fatalf("MergePR: %v", err)
	}
	if !merged.Merged || merged.CommitSHA != "mergesha333" || restMerges.Load() != 1 {
		t.Fatalf("MergePR = %+v, calls=%d", merged, restMerges.Load())
	}
}
