package gitlab_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	forgegitlab "github.com/faberops/faber/internal/operator/forge/gitlab"
)

func makeTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func writeJSONResp(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode json: %v", err)
	}
}

func writeRawResp(t *testing.T, w http.ResponseWriter, data []byte) {
	t.Helper()
	if _, err := w.Write(data); err != nil {
		t.Errorf("write body: %v", err)
	}
}

func TestGitLabDriverLifecycleAndIdempotency(t *testing.T) {
	t.Parallel()

	const secretToken = "glpat-super-secret-token-value"
	archiveBytes := makeTarGz(t, map[string]string{
		"fleet-main/kubernetes/apps/demo/values.yaml": "replicas: 1\n",
	})

	var (
		mu              sync.Mutex
		branches        = map[string]string{"main": "base-sha-111"}
		filesOnBranch   = map[string]map[string]bool{}
		commitCalls     []map[string]any
		mrCreateCalls   []map[string]any
		mrUpdateCalls   []map[string]any
		openMRs         = map[string]map[string]any{}
		noteCalls       []string
		mrState         = "opened"
		mrClosedCalls   int
		checkedAuth     int
		escapedProjects []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if got := r.Header.Get("PRIVATE-TOKEN"); got != secretToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		checkedAuth++

		esc := r.URL.EscapedPath()
		const projPrefix = "/api/v4/projects/platform%2Fk8s%2Ffleet"
		if !strings.HasPrefix(esc, projPrefix) {
			http.Error(w, "unexpected project path: "+esc, http.StatusNotFound)
			return
		}
		escapedProjects = append(escapedProjects, esc)
		sub := strings.TrimPrefix(esc, projPrefix)

		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(sub, "/repository/branches/"):
			br := strings.TrimPrefix(sub, "/repository/branches/")
			br = strings.ReplaceAll(br, "%2F", "/")
			sha, ok := branches[br]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSONResp(t, w, map[string]any{
				"name":   br,
				"commit": map[string]string{"id": sha},
			})

		case r.Method == http.MethodPost && sub == "/repository/branches":
			var body struct {
				Branch string `json:"branch"`
				Ref    string `json:"ref"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			branches[body.Branch] = branches[body.Ref]
			filesOnBranch[body.Branch] = map[string]bool{}
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{
				"name":   body.Branch,
				"commit": map[string]string{"id": branches[body.Branch]},
			})

		case r.Method == http.MethodGet && sub == "/repository/archive.tar.gz":
			w.Header().Set("Content-Type", "application/gzip")
			writeRawResp(t, w, archiveBytes)

		case r.Method == http.MethodGet && sub == "/repository/commits":
			writeJSONResp(t, w, []map[string]any{
				{
					"id":            "base-sha-111",
					"message":       "chore: update demo values",
					"author_name":   "Jan",
					"author_email":  "jan@example.com",
					"authored_date": "2026-11-28T10:00:00Z",
				},
			})

		case r.Method == http.MethodHead && strings.HasPrefix(sub, "/repository/files/"):
			fp := strings.TrimPrefix(sub, "/repository/files/")
			fp = strings.ReplaceAll(fp, "%2F", "/")
			ref := r.URL.Query().Get("ref")
			if filesOnBranch[ref][fp] {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)

		case r.Method == http.MethodPost && sub == "/repository/commits":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			commitCalls = append(commitCalls, payload)
			br, ok := payload["branch"].(string)
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if filesOnBranch[br] == nil {
				filesOnBranch[br] = map[string]bool{}
			}
			if acts, ok := payload["actions"].([]any); ok {
				for _, rawAct := range acts {
					act, actOK := rawAct.(map[string]any)
					if !actOK {
						continue
					}
					fp, fpOK := act["file_path"].(string)
					if !fpOK {
						continue
					}
					switch act["action"] {
					case "create", "update":
						filesOnBranch[br][fp] = true
					case "delete":
						delete(filesOnBranch[br], fp)
					}
				}
			}
			newSHA := "commit-sha-1"
			if len(commitCalls) > 1 {
				newSHA = "commit-sha-2"
			}
			branches[br] = newSHA
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{"id": newSHA})

		case r.Method == http.MethodGet && sub == "/merge_requests":
			src := r.URL.Query().Get("source_branch")
			if mr, ok := openMRs[src]; ok {
				writeJSONResp(t, w, []map[string]any{mr})
				return
			}
			writeJSONResp(t, w, []map[string]any{})

		case r.Method == http.MethodPost && sub == "/merge_requests":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mrCreateCalls = append(mrCreateCalls, payload)
			src, ok := payload["source_branch"].(string)
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mr := map[string]any{
				"iid":           42,
				"web_url":       "https://gitlab.example.com/platform/k8s/fleet/-/merge_requests/42",
				"state":         "opened",
				"source_branch": src,
			}
			openMRs[src] = mr
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, mr)

		case r.Method == http.MethodPut && sub == "/merge_requests/42":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if payload["state_event"] == "close" {
				mrState = "closed"
				mrClosedCalls++
				writeJSONResp(t, w, map[string]any{
					"iid":     42,
					"web_url": "https://gitlab.example.com/platform/k8s/fleet/-/merge_requests/42",
					"state":   "closed",
				})
				return
			}
			mrUpdateCalls = append(mrUpdateCalls, payload)
			writeJSONResp(t, w, map[string]any{
				"iid":     42,
				"web_url": "https://gitlab.example.com/platform/k8s/fleet/-/merge_requests/42",
				"state":   "opened",
			})

		case r.Method == http.MethodGet && sub == "/merge_requests/42":
			writeJSONResp(t, w, map[string]any{
				"iid":           42,
				"state":         mrState,
				"sha":           "commit-sha-2",
				"source_branch": "agent/flux-fixer/demo-app",
				"web_url":       "https://gitlab.example.com/platform/k8s/fleet/-/merge_requests/42",
			})

		case r.Method == http.MethodGet && sub == "/merge_requests/42/discussions":
			writeJSONResp(t, w, []map[string]any{
				{
					"id": "disc-1",
					"notes": []map[string]any{
						{
							"id":         100,
							"body":       "system event ignored",
							"system":     true,
							"resolvable": false,
							"resolved":   false,
						},
						{
							"id":         101,
							"body":       "Please also bump memory limit",
							"system":     false,
							"resolvable": true,
							"resolved":   false,
							"author":     map[string]string{"username": "reviewer1"},
							"created_at": "2026-11-28T11:00:00Z",
						},
						{
							"id":         102,
							"body":       "Already resolved thread",
							"system":     false,
							"resolvable": true,
							"resolved":   true,
							"author":     map[string]string{"username": "reviewer1"},
							"created_at": "2026-11-28T11:01:00Z",
						},
					},
				},
				{
					"id": "disc-inline",
					"notes": []map[string]any{
						{
							"id":         201,
							"body":       "Use replicas: 3 instead of 2",
							"system":     false,
							"resolvable": true,
							"resolved":   false,
							"author":     map[string]string{"username": "reviewer2"},
							"created_at": "2026-11-28T11:05:00Z",
							"position": map[string]any{
								"new_path": "kubernetes/apps/demo/values.yaml",
								"new_line": 4,
								"head_sha": "commit-sha-2",
							},
						},
					},
				},
			})

		case r.Method == http.MethodPost && sub == "/merge_requests/42/notes":
			var body struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			noteCalls = append(noteCalls, body.Body)
			w.WriteHeader(http.StatusCreated)
			writeJSONResp(t, w, map[string]any{"id": 900})

		default:
			http.Error(w, "unhandled route: "+r.Method+" "+sub, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL:       srv.URL,
		Owner:         "platform/k8s",
		Repo:          "fleet",
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
		Token:         secretToken,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}
	if drv.Provider() != faberv1alpha1.ForgeProviderGitLab {
		t.Fatalf("Provider() = %q, want gitlab", drv.Provider())
	}

	var f forge.Forge = drv
	ctx := context.Background()

	// 1. Bundle fetch.
	bundle, err := f.FetchRepoBundle(ctx, "", []string{"kubernetes/apps/demo/values.yaml"})
	if err != nil {
		t.Fatalf("FetchRepoBundle: %v", err)
	}
	if bundle.BaseCommitSHA != "base-sha-111" || bundle.DefaultBranch != "main" {
		t.Fatalf("unexpected bundle metadata: %+v", bundle)
	}
	if len(bundle.Archive) == 0 || len(bundle.RecentCommits) != 1 {
		t.Fatalf("unexpected bundle contents: archive=%d commits=%d", len(bundle.Archive), len(bundle.RecentCommits))
	}

	// 2. First SyncPullRequest: creates branch, atomic multi-file commit (create+update+delete), opens draft MR with labels.
	res1, err := f.SyncPullRequest(ctx, forge.SyncPRRequest{
		PolicyName: "flux-fixer",
		DedupeKey:  "demo-app",
		RunID:      "run-1",
		Draft:      true,
		Labels:     []string{"type/automation", "faber", "faber"},
		Title:      "fix(demo): bump replicas",
		Summary:    "Updated replicas and removed obsolete manifest",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/demo/values.yaml", Content: []byte("replicas: 2\n"), IsNew: false},
				{Path: "kubernetes/apps/demo/pdb.yaml", Content: []byte("kind: PodDisruptionBudget\n"), IsNew: true},
			},
			Deletions: []sandbox.FileChange{
				{Path: "kubernetes/apps/demo/legacy.yaml"},
			},
		},
	})
	if err != nil {
		t.Fatalf("SyncPullRequest #1: %v", err)
	}
	if res1.Action != observability.PRActionOpened || res1.Status.Number != 42 || res1.Status.CommitSHA != "commit-sha-1" {
		t.Fatalf("unexpected SyncPullRequest #1 result: %+v", res1)
	}

	mu.Lock()
	if len(commitCalls) != 1 {
		t.Fatalf("expected 1 atomic commit call, got %d", len(commitCalls))
	}
	acts, ok := commitCalls[0]["actions"].([]any)
	if !ok || len(acts) != 3 {
		t.Fatalf("expected 3 commit actions, got %v", commitCalls[0]["actions"])
	}
	act0, ok0 := acts[0].(map[string]any)
	act1, ok1 := acts[1].(map[string]any)
	act2, ok2 := acts[2].(map[string]any)
	if !ok0 || !ok1 || !ok2 {
		t.Fatalf("unexpected action shapes: %v", acts)
	}
	if act0["action"] != "update" || act1["action"] != "create" || act2["action"] != "delete" {
		t.Fatalf("unexpected commit action verbs: %v %v %v", act0["action"], act1["action"], act2["action"])
	}
	rawB64, ok := act0["content"].(string)
	if !ok {
		t.Fatalf("expected string base64 content, got %T", act0["content"])
	}
	decoded, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil || string(decoded) != "replicas: 2\n" {
		t.Fatalf("unexpected base64 content: %q err=%v", string(decoded), err)
	}
	if len(mrCreateCalls) != 1 {
		t.Fatalf("expected 1 MR create call, got %d", len(mrCreateCalls))
	}
	if mrCreateCalls[0]["title"] != "Draft: fix(demo): bump replicas" {
		t.Fatalf("draft MR title = %q", mrCreateCalls[0]["title"])
	}
	if mrCreateCalls[0]["labels"] != "type/automation,faber" {
		t.Fatalf("MR labels = %q", mrCreateCalls[0]["labels"])
	}
	mu.Unlock()

	// 3. Second SyncPullRequest on same branch: idempotently updates MR #42 and upgrades existing IsNew file to update.
	res2, err := f.SyncPullRequest(ctx, forge.SyncPRRequest{
		PolicyName: "flux-fixer",
		DedupeKey:  "demo-app",
		RunID:      "run-2",
		Draft:      false,
		Labels:     []string{"type/automation"},
		Title:      "fix(demo): bump replicas to 3",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/demo/pdb.yaml", Content: []byte("kind: PodDisruptionBudget\nminAvailable: 1\n"), IsNew: true},
			},
		},
	})
	if err != nil {
		t.Fatalf("SyncPullRequest #2: %v", err)
	}
	if res2.Action != observability.PRActionUpdated || res2.Status.Number != 42 || res2.Status.CommitSHA != "commit-sha-2" {
		t.Fatalf("unexpected SyncPullRequest #2 result: %+v", res2)
	}
	mu.Lock()
	if len(mrUpdateCalls) != 1 || len(mrCreateCalls) != 1 {
		t.Fatalf("expected 1 create + 1 update, got creates=%d updates=%d", len(mrCreateCalls), len(mrUpdateCalls))
	}
	secondActs, ok := commitCalls[1]["actions"].([]any)
	if !ok || len(secondActs) != 1 {
		t.Fatalf("unexpected second commit actions: %v", commitCalls[1]["actions"])
	}
	secondAct0, ok := secondActs[0].(map[string]any)
	if !ok || secondAct0["action"] != "update" {
		t.Fatalf("expected existing file on branch to use action=update, got %v", secondActs[0])
	}
	mu.Unlock()

	// 4. GetPullRequestInfo, ListPullRequestReviews & ListPullRequestReviewComments.
	info, err := f.GetPullRequestInfo(ctx, 42)
	if err != nil {
		t.Fatalf("GetPullRequestInfo: %v", err)
	}
	if info.State != faberv1alpha1.PullRequestStateOpen || info.HeadSHA != "commit-sha-2" || info.HeadRef != "agent/flux-fixer/demo-app" {
		t.Fatalf("unexpected MR info: %+v", info)
	}

	reviews, err := f.ListPullRequestReviews(ctx, 42)
	if err != nil {
		t.Fatalf("ListPullRequestReviews: %v", err)
	}
	if len(reviews) != 1 || reviews[0].ReviewID != 101 || reviews[0].State != "CHANGES_REQUESTED" || reviews[0].Author != "reviewer1" {
		t.Fatalf("unexpected reviews: %+v", reviews)
	}

	comments, err := f.ListPullRequestReviewComments(ctx, 42)
	if err != nil {
		t.Fatalf("ListPullRequestReviewComments: %v", err)
	}
	if len(comments) != 1 || comments[0].CommentID != 201 || comments[0].Path != "kubernetes/apps/demo/values.yaml" || comments[0].Line != 4 || comments[0].HeadCommitSHA != "commit-sha-2" {
		t.Fatalf("unexpected inline comments: %+v", comments)
	}

	// 5. ClosePullRequestWithComment.
	if err := f.ClosePullRequestWithComment(ctx, 42, "Closing stale MR."); err != nil {
		t.Fatalf("ClosePullRequestWithComment: %v", err)
	}
	closedInfo, err := f.GetPullRequestInfo(ctx, 42)
	if err != nil {
		t.Fatalf("GetPullRequestInfo after close: %v", err)
	}
	if closedInfo.State != faberv1alpha1.PullRequestStateClosed {
		t.Fatalf("state after close = %q, want closed", closedInfo.State)
	}
	mu.Lock()
	if len(noteCalls) != 1 || noteCalls[0] != "Closing stale MR." || mrClosedCalls != 1 {
		t.Fatalf("unexpected close calls: notes=%v closes=%d", noteCalls, mrClosedCalls)
	}
	if checkedAuth == 0 || len(escapedProjects) == 0 {
		t.Fatalf("expected authenticated calls with escaped project path")
	}
	mu.Unlock()
}

type failingRoundTripper struct {
	err error
}

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestGitLabDriverTokenRedaction(t *testing.T) {
	t.Parallel()

	const secret = "glpat-do-not-leak-me-12345"
	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL: "https://gitlab.example.com",
		Owner:   "org",
		Repo:    "repo",
		Token:   secret,
		HTTPClient: &http.Client{
			Transport: failingRoundTripper{
				err: errors.New("dial failed with PRIVATE-TOKEN=" + secret),
			},
		},
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}

	_, err = drv.GetPullRequestInfo(context.Background(), 7)
	if err == nil {
		t.Fatal("expected error from failing transport")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked secret token: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in error, got %q", err.Error())
	}
}

func TestGitLabDriverAttributionCommitAndMRBody(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		commitMessages []string
		mrDescriptions []string
	)

	writeRaw := func(w http.ResponseWriter, body string) {
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/repository/branches/"):
			writeRaw(w, `{"name":"branch","commit":{"id":"abc123"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/repository/commits"):
			var body struct {
				CommitMessage string `json:"commit_message"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			commitMessages = append(commitMessages, body.CommitMessage)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			writeRaw(w, `{"id":"commit-attr-1"}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/merge_requests"):
			writeRaw(w, `[]`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/merge_requests"):
			var body struct {
				Description string `json:"description"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			mrDescriptions = append(mrDescriptions, body.Description)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			writeRaw(w, `{"iid":9,"web_url":"https://gitlab.example.com/org/repo/-/merge_requests/9","state":"opened"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	drv, err := forgegitlab.New(forgegitlab.Config{
		BaseURL: srv.URL,
		Owner:   "org",
		Repo:    "repo",
		Token:   "glpat-attr",
	})
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}

	req := forge.SyncPRRequest{
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
		PolicyName:    "ops",
		DedupeKey:     "gl-attr",
		RunID:         "run-gl-1",
		Title:         "chore(ops): reconcile drift",
		Summary:       "Fixed HelmRelease drift.",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "apps/demo.yaml", Content: []byte("ok: true\n")}},
		},
		Attribution: &forge.Attribution{
			Enabled: true,
			Name:    "FaberOps",
			Email:   "noreply@faberops.dev",
		},
	}
	if _, err := drv.SyncPullRequest(context.Background(), req); err != nil {
		t.Fatalf("SyncPullRequest enabled: %v", err)
	}

	req.Attribution = &forge.Attribution{Enabled: false}
	if _, err := drv.SyncPullRequest(context.Background(), req); err != nil {
		t.Fatalf("SyncPullRequest disabled: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(commitMessages) != 2 || len(mrDescriptions) != 2 {
		t.Fatalf("captured commits=%d mrs=%d, want 2 each", len(commitMessages), len(mrDescriptions))
	}
	const wantTrailer = "\n\nCo-authored-by: FaberOps <noreply@faberops.dev>"
	if !strings.HasSuffix(commitMessages[0], wantTrailer) {
		t.Fatalf("enabled GitLab commit_message missing trailer:\n%q", commitMessages[0])
	}
	if strings.Contains(commitMessages[1], "Co-authored-by:") {
		t.Fatalf("disabled GitLab commit_message unexpectedly included trailer:\n%q", commitMessages[1])
	}
	if !strings.Contains(mrDescriptions[0], "---\n*Automated by [FaberOps](https://faberops.dev)*") {
		t.Fatalf("enabled GitLab MR description missing footer:\n%s", mrDescriptions[0])
	}
	if strings.Contains(mrDescriptions[1], "Automated by [FaberOps]") {
		t.Fatalf("disabled GitLab MR description unexpectedly included footer:\n%s", mrDescriptions[1])
	}
}
