package github_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
	"github.com/faberops/faber/internal/operator/forge/github"
)

func TestMergePRPreservesRefusal(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			const token = "secret-test-token"
			cause := "Repository rule violations found"
			if status == http.StatusConflict {
				cause = "Base branch was modified"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodPut || req.URL.Path != "/repos/example/project/pulls/7/merge" {
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				w.WriteHeader(status)
				if err := json.NewEncoder(w).Encode(map[string]string{"message": cause + " " + token}); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			defer srv.Close()
			driver, err := github.New(github.Config{Owner: "example", Repo: "project", Token: token, APIBaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = driver.MergePR(context.Background(), forgetypes.AutoMergeRequest{PRNumber: 7, MergeMethod: forgetypes.MergeMethodSquash})
			var httpErr *forgetypes.HTTPError
			if !errors.As(err, &httpErr) || httpErr.StatusCode != status || !strings.Contains(err.Error(), cause) ||
				strings.Contains(err.Error(), token) || strings.Contains(string(httpErr.Body), token) {
				t.Fatalf("merge error did not preserve sanitized forge response: %v", err)
			}
			if got, want := errors.Is(err, forgetypes.ErrMergeNotReady), status != http.StatusInternalServerError; got != want {
				t.Fatalf("merge refusal = %t, want %t", got, want)
			}
		})
	}
}

func generateTestRSAKey(t *testing.T, pkcs8 bool) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	if pkcs8 {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal pkcs8: %v", err)
		}
		return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func TestMintAppJWTRS256Verification(t *testing.T) {
	for _, pkcs8 := range []bool{false, true} {
		key, pemBytes := generateTestRSAKey(t, pkcs8)
		parsed, err := github.ParseRSAPrivateKey(pemBytes)
		if err != nil {
			t.Fatalf("ParseRSAPrivateKey(pkcs8=%v): %v", pkcs8, err)
		}

		now := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
		tok, err := github.MintAppJWT(4242, parsed, now)
		if err != nil {
			t.Fatalf("MintAppJWT: %v", err)
		}
		parts := strings.Split(tok, ".")
		if len(parts) != 3 {
			t.Fatalf("invalid jwt format: %q", tok)
		}

		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			t.Fatalf("decode signature: %v", err)
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
			t.Fatalf("RS256 signature verification failed: %v", err)
		}

		claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Fatalf("decode claims: %v", err)
		}
		var claims map[string]any
		if err := json.Unmarshal(claimsBytes, &claims); err != nil {
			t.Fatalf("unmarshal claims: %v", err)
		}
		if claims["iss"] != "4242" {
			t.Fatalf("iss = %v, want 4242", claims["iss"])
		}
	}
}

func TestDeterministicBranchAndMainRefusal(t *testing.T) {
	br, err := github.DeterministicBranchName("agent/", "ops-hygiene", "observability/silences:2026", "main")
	if err != nil {
		t.Fatalf("DeterministicBranchName: %v", err)
	}
	if br != "agent/ops-hygiene/observability-silences-2026" {
		t.Fatalf("unexpected branch: %q", br)
	}

	for _, bad := range []string{"main", "MAIN", "master", "", "../escape", "refs/heads/foo"} {
		if err := github.ValidateTargetBranch(bad, "main"); err == nil {
			t.Fatalf("expected refusal for branch %q", bad)
		}
	}
	if err := github.ValidateTargetBranch("production", "production"); err == nil {
		t.Fatal("expected refusal for custom defaultBranch")
	}
}

func TestSyncPullRequestSignedGraphQLIdempotentAndDryRun(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	var (
		mu       sync.Mutex
		branches = map[string]string{"main": "base000000000000000000000000000000000001"}
		openPRs  = map[string]*struct {
			Number int32
			Title  string
			Body   string
			URL    string
		}{}
		tokenExchanges    int
		gqlCommits        int
		prCreates         int
		prUpdates         int
		lastGQLAdditions  []map[string]string
		lastGQLDeletions  []map[string]string
		nextCommitCounter int
		returnVerified    = true
	)

	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			tokenExchanges++
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_ephemeral_test_token_1234567890",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/"):
			if r.Header.Get("Authorization") != "Bearer ghs_ephemeral_test_token_1234567890" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			br := strings.TrimPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/")
			sha, ok := branches[br]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, map[string]any{
				"ref":    "refs/heads/" + br,
				"object": map[string]string{"sha": sha},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/git/refs":
			var body struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			br := strings.TrimPrefix(body.Ref, "refs/heads/")
			branches[br] = body.SHA
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"ref": body.Ref, "object": map[string]string{"sha": body.SHA}})

		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			if r.Header.Get("Authorization") != "Bearer ghs_ephemeral_test_token_1234567890" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var gqlReq struct {
				Query     string `json:"query"`
				Variables struct {
					Input struct {
						Branch struct {
							RepositoryNameWithOwner string `json:"repositoryNameWithOwner"`
							BranchName              string `json:"branchName"`
						} `json:"branch"`
						ExpectedHeadOID string `json:"expectedHeadOid"`
						FileChanges     struct {
							Additions []map[string]string `json:"additions"`
							Deletions []map[string]string `json:"deletions"`
						} `json:"fileChanges"`
					} `json:"input"`
				} `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			in := gqlReq.Variables.Input
			if branches[in.Branch.BranchName] != in.ExpectedHeadOID {
				writeJSON(w, map[string]any{
					"errors": []map[string]string{{"message": "expectedHeadOid mismatch"}},
				})
				return
			}
			gqlCommits++
			nextCommitCounter++
			lastGQLAdditions = in.FileChanges.Additions
			lastGQLDeletions = in.FileChanges.Deletions
			newOID := "signed000000000000000000000000000000000" + string(rune('0'+nextCommitCounter))
			branches[in.Branch.BranchName] = newOID
			writeJSON(w, map[string]any{
				"data": map[string]any{
					"createCommitOnBranch": map[string]any{
						"commit": map[string]any{
							"oid": newOID,
							"url": "https://github.com/janpuc/home-ops/commit/" + newOID,
							"signature": map[string]any{
								"isValid": returnVerified,
								"state":   "VALID",
							},
						},
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls":
			head := strings.TrimPrefix(r.URL.Query().Get("head"), "janpuc:")
			if pr, ok := openPRs[head]; ok {
				writeJSON(w, []map[string]any{
					{"number": pr.Number, "html_url": pr.URL, "state": "open"},
				})
				return
			}
			writeJSON(w, []any{})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/pulls":
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			prCreates++
			num := int32(41 + prCreates)
			prURL := "https://github.com/janpuc/home-ops/pull/42"
			openPRs[body.Head] = &struct {
				Number int32
				Title  string
				Body   string
				URL    string
			}{Number: num, Title: body.Title, Body: body.Body, URL: prURL}
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"number": num, "html_url": prURL, "state": "open"})

		case r.Method == http.MethodPatch && r.URL.Path == "/repos/janpuc/home-ops/pulls/42":
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			prUpdates++
			for _, pr := range openPRs {
				if pr.Number == 42 {
					pr.Title = body.Title
					pr.Body = body.Body
					writeJSON(w, map[string]any{"number": pr.Number, "html_url": pr.URL, "state": "open"})
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/tarball/"):
			w.Header().Set("Content-Type", "application/gzip")
			if _, err := w.Write([]byte("fake-tarball")); err != nil {
				t.Errorf("write tarball: %v", err)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/commits":
			writeJSON(w, []map[string]any{
				{
					"sha": "hist123",
					"commit": map[string]any{
						"message": "fix(silences): add temporary silence",
						"author":  map[string]string{"name": "Jan", "email": "jan@example.com", "date": "2026-11-09T10:00:00Z"},
					},
				},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	metrics := observability.NewMetrics()
	client, err := github.NewClient(github.ClientConfig{
		AppID:          12345,
		InstallationID: 999,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     srv.URL,
		Metrics:        metrics,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 1. FetchRepoBundle downloads archive and Layer 2 commit history.
	bundle, err := client.FetchRepoBundle(ctx, "janpuc", "home-ops", "main", []string{"kubernetes/apps/observability/silences.yaml"})
	if err != nil {
		t.Fatalf("FetchRepoBundle: %v", err)
	}
	if string(bundle.Archive) != "fake-tarball" || len(bundle.RecentCommits) != 1 || bundle.RecentCommits[0].SHA != "hist123" {
		t.Fatalf("unexpected bundle: %+v", bundle)
	}

	req := github.SyncPRRequest{
		Owner:         "janpuc",
		Repo:          "home-ops",
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
		PolicyName:    "ops-hygiene",
		DedupeKey:     "observability/silences",
		RunID:         "run-1",
		Title:         "chore(ops-hygiene): prune expired alertmanager silence",
		Summary:       "Removed expired silence renplay-backup-size-collapsed.",
		RootCause:     "Silence ended on 2026-11-09.",
		SuggestedRule: "Always annotate temporary silences with expiry date.",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{
				{Path: "kubernetes/apps/observability/silences.yaml", Content: []byte("silences: []\n")},
			},
			Deletions: []sandbox.FileChange{
				{Path: "kubernetes/apps/observability/old.yaml", IsDeleted: true},
			},
		},
		Validation: &sandbox.ValidationResult{
			Passed:   true,
			Commands: []sandbox.ValidationCommandResult{{Command: "flate build", ExitCode: 0, Duration: "120ms"}},
		},
	}

	// 2. DryRun skips all mutations.
	dryReq := req
	dryReq.DryRun = true
	dryRes, err := client.SyncPullRequest(ctx, dryReq)
	if err != nil {
		t.Fatalf("SyncPullRequest dryRun: %v", err)
	}
	if dryRes.Status.State != faberv1beta1.PullRequestStateSkipped || dryRes.Action != observability.PRActionSkipped {
		t.Fatalf("unexpected dryRun result: %+v", dryRes)
	}
	if gqlCommits != 0 || prCreates != 0 {
		t.Fatalf("dryRun must make zero mutations, got commits=%d prs=%d", gqlCommits, prCreates)
	}

	// 3. First real run opens PR #42 with Verified GraphQL commit (additions + deletions).
	res1, err := client.SyncPullRequest(ctx, req)
	if err != nil {
		t.Fatalf("SyncPullRequest run 1: %v", err)
	}
	if res1.Action != observability.PRActionOpened || res1.Status.Number != 42 || !res1.Status.Verified {
		t.Fatalf("unexpected run 1 PR status: %+v", res1)
	}
	if len(lastGQLAdditions) != 1 || len(lastGQLDeletions) != 1 {
		t.Fatalf("expected 1 addition and 1 deletion, got adds=%v dels=%v", lastGQLAdditions, lastGQLDeletions)
	}
	decodedAdd, err := base64.StdEncoding.DecodeString(lastGQLAdditions[0]["contents"])
	if err != nil || string(decodedAdd) != "silences: []\n" {
		t.Fatalf("unexpected base64 addition content: %q err=%v", string(decodedAdd), err)
	}

	// Verify structured PR body includes validation summary and suggestedRule.
	br := res1.Status.Branch
	if !strings.Contains(openPRs[br].Body, "Always annotate temporary silences") || !strings.Contains(openPRs[br].Body, "flate build") {
		t.Fatalf("PR body missing expected sections:\n%s", openPRs[br].Body)
	}

	// 4. Second run on the same dedupeKey updates PR #42 in place with zero duplicate PRs.
	req.RunID = "run-2"
	res2, err := client.SyncPullRequest(ctx, req)
	if err != nil {
		t.Fatalf("SyncPullRequest run 2: %v", err)
	}
	if res2.Action != observability.PRActionUpdated || res2.Status.Number != 42 || !res2.Status.Verified {
		t.Fatalf("unexpected run 2 PR status: %+v", res2)
	}
	if prCreates != 1 || prUpdates != 1 || gqlCommits != 2 {
		t.Fatalf("expected 1 create, 1 update, 2 commits; got creates=%d updates=%d commits=%d", prCreates, prUpdates, gqlCommits)
	}

	// 5. Direct CreateCommitOnBranch unconditionally refuses main.
	if _, err := client.CreateCommitOnBranch(ctx, "tok", github.CreateCommitRequest{
		Owner:           "janpuc",
		Repo:            "home-ops",
		Branch:          "main",
		DefaultBranch:   "main",
		ExpectedHeadOID: "abc",
		Headline:        "bad",
	}); err == nil {
		t.Fatal("expected CreateCommitOnBranch to refuse main branch")
	}

	// 6. Verify faber_prs_total metrics recorded skipped, opened and updated accurately.
	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	checkPRMetric(t, mfs, "ops-hygiene", "skipped", "false", 1)
	checkPRMetric(t, mfs, "ops-hygiene", "opened", "true", 1)
	checkPRMetric(t, mfs, "ops-hygiene", "updated", "true", 1)
	if tokenExchanges < 3 {
		t.Fatalf("expected fresh installation token per call, got %d", tokenExchanges)
	}
}

func TestSyncPullRequestDraftLabelsAndVerifierBody(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	var (
		mu              sync.Mutex
		branches        = map[string]string{"main": "base000000000000000000000000000000000001"}
		openPR          bool
		createdDraft    *bool
		createdBody     string
		labelCalls      [][]string
		nextCommitIndex int
	)

	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_draft_labels_token",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/"):
			br := strings.TrimPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/")
			sha, ok := branches[br]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, map[string]any{"ref": "refs/heads/" + br, "object": map[string]string{"sha": sha}})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/git/refs":
			var body struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			branches[strings.TrimPrefix(body.Ref, "refs/heads/")] = body.SHA
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"ref": body.Ref, "object": map[string]string{"sha": body.SHA}})

		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			nextCommitIndex++
			var gqlReq struct {
				Variables struct {
					Input struct {
						Branch struct {
							BranchName string `json:"branchName"`
						} `json:"branch"`
					} `json:"input"`
				} `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			oid := "verified0000000000000000000000000000000" + string(rune('0'+nextCommitIndex))
			branches[gqlReq.Variables.Input.Branch.BranchName] = oid
			writeJSON(w, map[string]any{
				"data": map[string]any{
					"createCommitOnBranch": map[string]any{
						"commit": map[string]any{
							"oid": oid,
							"url": "https://github.com/janpuc/home-ops/commit/" + oid,
							"signature": map[string]any{
								"isValid": true,
								"state":   "VALID",
							},
						},
					},
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls":
			if openPR {
				writeJSON(w, []map[string]any{{"number": 77, "html_url": "https://github.com/janpuc/home-ops/pull/77", "state": "open"}})
				return
			}
			writeJSON(w, []any{})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/pulls":
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Draft *bool  `json:"draft"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			openPR = true
			createdDraft = body.Draft
			createdBody = body.Body
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"number": 77, "html_url": "https://github.com/janpuc/home-ops/pull/77", "state": "open"})

		case r.Method == http.MethodPatch && r.URL.Path == "/repos/janpuc/home-ops/pulls/77":
			writeJSON(w, map[string]any{"number": 77, "html_url": "https://github.com/janpuc/home-ops/pull/77", "state": "open"})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/issues/77/labels":
			var body struct {
				Labels []string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			labelCalls = append(labelCalls, body.Labels)
			writeJSON(w, []map[string]any{{"name": "skip-kritika"}})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := github.NewClient(github.ClientConfig{
		AppID:          12345,
		InstallationID: 999,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	req := github.SyncPRRequest{
		Owner:           "janpuc",
		Repo:            "home-ops",
		DefaultBranch:   "main",
		BranchPrefix:    "agent/",
		PolicyName:      "ops-hygiene",
		DedupeKey:       "smoke/test",
		RunID:           "run-draft-1",
		Draft:           true,
		Labels:          []string{"skip-kritika", " faber ", "", "skip-kritika"},
		Title:           "chore(smoke): draft smoke test PR",
		Summary:         "Draft smoke test diff.",
		VerifierModel:   "deepseek-v4-pro",
		VerifierSummary: "Verified diff removes only expired silence without touching permanent rules.",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "kubernetes/apps/observability/silences.yaml", Content: []byte("ok: true\n")}},
		},
	}

	res1, err := client.SyncPullRequest(ctx, req)
	if err != nil {
		t.Fatalf("SyncPullRequest open: %v", err)
	}
	if res1.Action != observability.PRActionOpened || res1.Status.Number != 77 {
		t.Fatalf("unexpected open result: %+v", res1)
	}
	if createdDraft == nil || !*createdDraft {
		t.Fatalf("expected draft=true in POST /pulls payload, got %v", createdDraft)
	}
	if !strings.Contains(createdBody, "## Independent Verifier") || !strings.Contains(createdBody, "Verified diff removes only expired silence") {
		t.Fatalf("expected Independent Verifier section in PR body:\n%s", createdBody)
	}

	// Update existing PR must re-apply labels idempotently.
	req.RunID = "run-draft-2"
	res2, err := client.SyncPullRequest(ctx, req)
	if err != nil {
		t.Fatalf("SyncPullRequest update: %v", err)
	}
	if res2.Action != observability.PRActionUpdated {
		t.Fatalf("expected updated action, got %q", res2.Action)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(labelCalls) != 2 {
		t.Fatalf("expected 2 label sync calls (open + update), got %d", len(labelCalls))
	}
	for i, got := range labelCalls {
		if len(got) != 2 || got[0] != "skip-kritika" || got[1] != "faber" {
			t.Fatalf("label call %d = %v, want [skip-kritika faber]", i, got)
		}
	}
}

func checkPRMetric(t *testing.T, mfs []*dto.MetricFamily, policyName, action, verified string, want float64) {
	t.Helper()
	for _, mf := range mfs {
		if mf.GetName() != "faber_prs_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			if got["policy"] == policyName && got["action"] == action && got["verified"] == verified {
				if m.GetCounter().GetValue() != want {
					t.Fatalf("faber_prs_total{%s,%s,%s} = %v, want %v", policyName, action, verified, m.GetCounter().GetValue(), want)
				}
				return
			}
		}
	}
	t.Fatalf("missing faber_prs_total{%s,%s,%s}", policyName, action, verified)
}

func TestListPullRequestReviewsAndReviewComments(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/42/reviews":
			writeJSON(w, []map[string]any{
				{
					"id":           100,
					"user":         map[string]any{"login": "kritika[bot]"},
					"state":        "CHANGES_REQUESTED",
					"body":         "Old commit finding.",
					"submitted_at": "2026-11-28T17:00:00Z",
					"commit_id":    "sha-old",
				},
				{
					"id":           101,
					"user":         map[string]any{"login": "kritika[bot]"},
					"state":        "CHANGES_REQUESTED",
					"body":         "Please preserve permanent alert silences.",
					"submitted_at": "2026-11-28T18:00:00Z",
					"commit_id":    "sha-head",
				},
				{
					"id":           102,
					"user":         map[string]any{"login": "janpuc"},
					"state":        "APPROVED",
					"body":         "Looks good to me.",
					"submitted_at": "2026-11-28T18:05:00Z",
					"commit_id":    "sha-head",
				},
				{
					"id":           103,
					"user":         map[string]any{"login": "reviewer-a"},
					"state":        "CHANGES_REQUESTED",
					"body":         "Temporary concern.",
					"submitted_at": "2026-11-28T18:01:00Z",
					"commit_id":    "sha-head",
				},
				{
					"id":           104,
					"user":         map[string]any{"login": "reviewer-a"},
					"state":        "APPROVED",
					"body":         "Resolved after checking.",
					"submitted_at": "2026-11-28T18:06:00Z",
					"commit_id":    "sha-head",
				},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/pulls/42/comments":
			writeJSON(w, []map[string]any{
				{
					"id":                     201,
					"pull_request_review_id": 101,
					"user":                   map[string]any{"login": "kritika[bot]"},
					"path":                   "kubernetes/apps/observability/silences.yaml",
					"line":                   42,
					"body":                   "Do not drop silence tagged permanent.",
					"commit_id":              "sha-head",
					"created_at":             "2026-11-28T18:00:02Z",
				},
				{
					"id":                     202,
					"pull_request_review_id": 102,
					"user":                   map[string]any{"login": "janpuc"},
					"path":                   "kubernetes/apps/observability/silences.yaml",
					"original_line":          10,
					"body":                   "Nice cleanup!",
					"original_commit_id":     "sha-head",
					"created_at":             "2026-11-28T18:05:01Z",
				},
				{
					"id":                     203,
					"pull_request_review_id": 0,
					"user":                   map[string]any{"login": "human-dev"},
					"path":                   "kubernetes/apps/observability/kustomization.yaml",
					"original_line":          7,
					"body":                   "Keep resources sorted alphabetically.",
					"commit_id":              "sha-head",
					"created_at":             "2026-11-28T18:07:00Z",
				},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := github.NewClient(github.ClientConfig{
		AppID:          12345,
		InstallationID: 999,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	reviews, err := client.ListPullRequestReviews(ctx, "tok", "janpuc", "home-ops", 42)
	if err != nil {
		t.Fatalf("ListPullRequestReviews: %v", err)
	}
	if len(reviews) != 5 {
		t.Fatalf("len(reviews) = %d, want 5", len(reviews))
	}
	if reviews[1].ReviewID != 101 || reviews[1].Author != "kritika[bot]" || reviews[1].State != "CHANGES_REQUESTED" || reviews[1].HeadCommitSHA != "sha-head" {
		t.Fatalf("unexpected review[1]: %+v", reviews[1])
	}

	comments, err := client.ListPullRequestReviewComments(ctx, "tok", "janpuc", "home-ops", 42)
	if err != nil {
		t.Fatalf("ListPullRequestReviewComments: %v", err)
	}
	if len(comments) != 3 {
		t.Fatalf("len(comments) = %d, want 3", len(comments))
	}
	if comments[0].ReviewID != 101 || comments[0].CommentID != 201 || comments[0].Path != "kubernetes/apps/observability/silences.yaml" || comments[0].Line != 42 {
		t.Fatalf("unexpected comment[0]: %+v", comments[0])
	}
	if comments[2].ReviewID != 203 || comments[2].Line != 7 || comments[2].State != "COMMENTED" {
		t.Fatalf("unexpected comment[2]: %+v", comments[2])
	}
}

func TestClosePullRequestWithComment(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	var (
		mu             sync.Mutex
		tokenExchanges int
		postedComments []string
		patchedStates  []string
	)
	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			tokenExchanges++
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_close_token",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/issues/55/comments":
			var body struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			postedComments = append(postedComments, body.Body)
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"id": 1, "body": body.Body})

		case r.Method == http.MethodPatch && r.URL.Path == "/repos/janpuc/home-ops/pulls/55":
			var body struct {
				State string `json:"state"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			patchedStates = append(patchedStates, body.State)
			writeJSON(w, map[string]any{"number": 55, "state": body.State})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := github.NewClient(github.ClientConfig{
		AppID:          12345,
		InstallationID: 999,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	const note = "Closing stale PR: follow-up run confirmed no changes are needed."
	if err := client.ClosePullRequestWithComment(ctx, "", "janpuc", "home-ops", 55, note); err != nil {
		t.Fatalf("ClosePullRequestWithComment: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if tokenExchanges != 1 {
		t.Fatalf("tokenExchanges = %d, want 1", tokenExchanges)
	}
	if len(postedComments) != 1 || postedComments[0] != note {
		t.Fatalf("postedComments = %v, want [%q]", postedComments, note)
	}
	if len(patchedStates) != 1 || patchedStates[0] != "closed" {
		t.Fatalf("patchedStates = %v, want [closed]", patchedStates)
	}
}

func TestSyncPullRequestAttributionGraphQLCommitAndPRBody(t *testing.T) {
	ctx := context.Background()
	_, pemBytes := generateTestRSAKey(t, false)

	var (
		mu          sync.Mutex
		commitTexts []string
		prBodies    []string
	)
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_attr_token",
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/git/ref/heads/main":
			writeJSON(w, map[string]any{"object": map[string]any{"sha": "base111"}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/faberops/demo/git/ref/heads/agent/"):
			writeJSON(w, map[string]any{"object": map[string]any{"sha": "head222"}})
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var body struct {
				Variables struct {
					Input struct {
						Message struct {
							Headline string `json:"headline"`
							Body     string `json:"body"`
						} `json:"message"`
					} `json:"input"`
				} `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			commitTexts = append(commitTexts, body.Variables.Input.Message.Body)
			mu.Unlock()
			writeJSON(w, map[string]any{
				"data": map[string]any{
					"createCommitOnBranch": map[string]any{
						"commit": map[string]any{
							"oid": "verified999",
							"url": "https://github.com/faberops/demo/commit/verified999",
							"signature": map[string]any{
								"isValid": true,
								"state":   "VALID",
							},
						},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/faberops/demo/pulls":
			writeJSON(w, []any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/faberops/demo/pulls":
			var body struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			prBodies = append(prBodies, body.Body)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"number": 12, "html_url": "https://github.com/faberops/demo/pull/12", "state": "open"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := github.NewClient(github.ClientConfig{
		AppID:          12345,
		InstallationID: 999,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     srv.URL,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	baseReq := github.SyncPRRequest{
		Owner:         "faberops",
		Repo:          "demo",
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
		PolicyName:    "ops-hygiene",
		DedupeKey:     "attr-test",
		RunID:         "run-attr-1",
		Title:         "chore(ops-hygiene): remove expired silence",
		Summary:       "Removed expired Alertmanager silence.",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "kubernetes/apps/demo.yaml", Content: []byte("ok: true\n")}},
		},
	}

	// 1. Enabled attribution appends Co-authored-by and PR footer while keeping Verified GraphQL signature.
	enabledReq := baseReq
	enabledReq.Attribution = &github.Attribution{
		Enabled: true,
		Name:    "FaberOps",
		Email:   "noreply@faberops.dev",
	}
	resEnabled, err := client.SyncPullRequest(ctx, enabledReq)
	if err != nil {
		t.Fatalf("SyncPullRequest enabled: %v", err)
	}
	if !resEnabled.Status.Verified {
		t.Fatalf("expected Verified=true to be preserved on GraphQL commit")
	}

	// 2. Duplicate Co-authored-by already present in summary is not duplicated.
	dedupReq := enabledReq
	dedupReq.Summary = "Removed expired silence.\n\nCo-authored-by: FaberOps <noreply@faberops.dev>"
	if _, err := client.SyncPullRequest(ctx, dedupReq); err != nil {
		t.Fatalf("SyncPullRequest dedup: %v", err)
	}

	// 3. Disabled attribution omits both trailer and PR footer.
	disabledReq := baseReq
	disabledReq.Attribution = &github.Attribution{
		Enabled: false,
		Name:    "FaberOps",
		Email:   "noreply@faberops.dev",
	}
	if _, err := client.SyncPullRequest(ctx, disabledReq); err != nil {
		t.Fatalf("SyncPullRequest disabled: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(commitTexts) != 3 || len(prBodies) != 3 {
		t.Fatalf("captured commits=%d prs=%d, want 3 each", len(commitTexts), len(prBodies))
	}

	const wantTrailer = "Co-authored-by: FaberOps <noreply@faberops.dev>"
	if !strings.HasSuffix(commitTexts[0], "\n\n"+wantTrailer) {
		t.Fatalf("enabled commit body missing blank-line-separated trailer:\n%q", commitTexts[0])
	}
	if strings.Count(commitTexts[1], wantTrailer) != 1 {
		t.Fatalf("dedup commit body duplicated trailer:\n%q", commitTexts[1])
	}
	if strings.Contains(commitTexts[2], "Co-authored-by:") {
		t.Fatalf("disabled commit body unexpectedly included trailer:\n%q", commitTexts[2])
	}

	const wantFooter = "---\n*Automated by [FaberOps](https://faberops.dev)*"
	if !strings.Contains(prBodies[0], wantFooter) {
		t.Fatalf("enabled PR body missing footer:\n%s", prBodies[0])
	}
	if strings.Contains(prBodies[2], "Automated by [FaberOps]") || strings.Contains(prBodies[2], "\n---\n") {
		t.Fatalf("disabled PR body unexpectedly included footer:\n%s", prBodies[2])
	}
}

func TestSyncPullRequestSkipsEmptyCommitWhenBranchMatchesDiff(t *testing.T) {
	t.Parallel()

	_, pemBytes := generateTestRSAKey(t, false)
	var gqlCommits int
	wantContent := []byte("image: ghcr.io/plexinc/pms-docker:1.43.6\n")
	encodedContent := base64.StdEncoding.EncodeToString(wantContent)

	writeBody := func(w http.ResponseWriter, body string) {
		if _, wErr := w.Write([]byte(body)); wErr != nil {
			t.Errorf("write mock response: %v", wErr)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations/99/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		writeBody(w, `{"token":"ghs_idemp_tok","expires_at":"2099-01-01T00:00:00Z"}`)
	})
	mux.HandleFunc("/repos/janpuc/home-ops/git/ref/heads/main", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `{"object":{"sha":"base000"}}`)
	})
	mux.HandleFunc("/repos/janpuc/home-ops/git/ref/heads/", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `{"object":{"sha":"head111"}}`)
	})
	mux.HandleFunc("/repos/janpuc/home-ops/contents/kubernetes/apps/media/plex.yaml", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ref") != "head111" {
			http.NotFound(w, r)
			return
		}
		writeBody(w, `{"type":"file","encoding":"base64","content":"`+encodedContent+`"}`)
	})
	mux.HandleFunc("/repos/janpuc/home-ops/contents/kubernetes/apps/media/old.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("/repos/janpuc/home-ops/commits/head111", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `{"commit":{"verification":{"verified":true}}}`)
	})
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, _ *http.Request) {
		gqlCommits++
		writeBody(w, `{"data":{"createCommitOnBranch":{"commit":{"oid":"head222","signature":{"isValid":true,"state":"VALID"}}}}}`)
	})
	mux.HandleFunc("/repos/janpuc/home-ops/pulls", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeBody(w, `[{"number":2055,"html_url":"https://github.com/janpuc/home-ops/pull/2055","state":"open"}]`)
			return
		}
		http.Error(w, "unexpected create", http.StatusInternalServerError)
	})
	mux.HandleFunc("/repos/janpuc/home-ops/pulls/2055", func(w http.ResponseWriter, _ *http.Request) {
		writeBody(w, `{"number":2055,"html_url":"https://github.com/janpuc/home-ops/pull/2055","state":"open"}`)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client, err := github.NewClient(github.ClientConfig{
		AppID:          12345,
		InstallationID: 99,
		PrivateKeyPEM:  pemBytes,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := client.SyncPullRequest(context.Background(), github.SyncPRRequest{
		Owner:         "janpuc",
		Repo:          "home-ops",
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
		PolicyName:    "gitops-dependency-upgrader",
		DedupeKey:     "upgrade/plex-next",
		RunID:         "run-retry-1",
		Title:         "chore(deps): update plex-next to 1.43.6",
		Summary:       "Retry must not write an empty second commit.",
		Diff: &sandbox.DiffResult{
			Additions: []sandbox.FileChange{{Path: "kubernetes/apps/media/plex.yaml", Content: wantContent}},
			Deletions: []sandbox.FileChange{{Path: "kubernetes/apps/media/old.yaml", IsDeleted: true}},
		},
	})
	if err != nil {
		t.Fatalf("SyncPullRequest: %v", err)
	}
	if gqlCommits != 0 {
		t.Fatalf("expected 0 GraphQL commits when branch already matches diff, got %d", gqlCommits)
	}
	if res.Status.CommitSHA != "head111" || !res.Status.Verified || res.Status.Number != 2055 {
		t.Fatalf("unexpected idempotent PR status: %+v", res.Status)
	}
}
