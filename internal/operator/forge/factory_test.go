package forge_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

func generateTestRSAKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
}

func newForgeTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(s); err != nil {
		t.Fatalf("add faberv1beta1: %v", err)
	}
	return s
}

func TestProbeRepositoryUsesProviderMetadata(t *testing.T) {
	ref := faberv1beta1.SecretKeyRef{Name: "credential", Key: "token"}
	const token = "test-forge-token"
	for _, tc := range []struct {
		name, path, header, auth string
		provider                 faberv1beta1.ForgeProvider
		app                      bool
	}{
		{"GitHub token", "/repos/owner/repo", "Authorization", "Bearer " + token, faberv1beta1.ForgeProviderGitHub, false},
		{"GitHub App", "/repos/owner/repo", "Authorization", "Bearer " + token, faberv1beta1.ForgeProviderGitHub, true},
		{"GitLab", "/api/v4/projects/owner%2Frepo", "PRIVATE-TOKEN", token, faberv1beta1.ForgeProviderGitLab, false},
		{"Gitea", "/api/v1/repos/owner/repo", "Authorization", "token " + token, faberv1beta1.ForgeProviderGitea, false},
		{"Forgejo", "/api/v1/repos/owner/repo", "Authorization", "token " + token, faberv1beta1.ForgeProviderForgejo, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.app && r.URL.Path == "/app/installations/200/access_tokens" {
					if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
						t.Error("expected the signed GitHub App token exchange")
					}
					w.WriteHeader(http.StatusCreated)
					if _, err := w.Write([]byte(`{"token":"test-forge-token","expires_at":"2099-01-01T00:00:00Z"}`)); err != nil {
						t.Error(err)
					}
					return
				}
				if r.Method != http.MethodGet || r.URL.EscapedPath() != tc.path || r.Header.Get(tc.header) != tc.auth {
					t.Errorf("unexpected forge probe: %s %s", r.Method, r.URL.EscapedPath())
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if _, err := w.Write([]byte(`{"id":123}`)); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			data := map[string][]byte{ref.Key: []byte(token)}
			cfg := faberv1beta1.ForgeConfig{Provider: tc.provider, Owner: "owner", Repo: "repo", BaseURL: server.URL, TokenSecretRef: &ref}
			if tc.app {
				cfg.TokenSecretRef = nil
				cfg.GitHubApp = &faberv1beta1.GitHubAppAuth{AppID: 100, InstallationID: 200, SecretRef: ref}
				data[ref.Key] = generateTestRSAKeyPEM(t)
			}
			repo := &faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ops"},
				Spec:       faberv1beta1.RepositorySpec{Forge: cfg},
			}
			cl := fake.NewClientBuilder().WithScheme(newForgeTestScheme(t)).WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: repo.Namespace}, Data: data,
			}).Build()
			if err := forge.ProbeRepository(t.Context(), cl, repo, server.Client()); err != nil {
				t.Fatalf("repository probe failed: %v", err)
			}
		})
	}
}

func TestNewFromRepositoryProvidersAndValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := newForgeTestScheme(t)
	pemBytes := generateTestRSAKeyPEM(t)

	k8s := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gh-app", Namespace: "faber"},
				Data:       map[string][]byte{"pem": pemBytes},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gitlab-pat", Namespace: "faber"},
				Data:       map[string][]byte{"token": []byte("glpat-test-token\n")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "forgejo-pat", Namespace: "faber"},
				Data:       map[string][]byte{"token": []byte("fj-test-token")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "empty-secret", Namespace: "faber"},
				Data:       map[string][]byte{"token": []byte("   ")},
			},
		).
		Build()

	t.Run("githubApp resolves transparently to github driver", func(t *testing.T) {
		repo := &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
			Spec: faberv1beta1.RepositorySpec{
				Forge: faberv1beta1.ForgeConfig{
					Provider: faberv1beta1.ForgeProviderGitHub,
					Owner:    "janpuc",
					Repo:     "home-ops",
					GitHubApp: &faberv1beta1.GitHubAppAuth{
						AppID:          100,
						InstallationID: 200,
						SecretRef:      faberv1beta1.SecretKeyRef{Name: "gh-app", Key: "pem"},
					},
				},
			},
		}
		drv, err := forge.NewFromRepository(ctx, k8s, repo, nil, nil, nil)
		if err != nil {
			t.Fatalf("NewFromRepository githubApp: %v", err)
		}
		if drv.Provider() != faberv1beta1.ForgeProviderGitHub {
			t.Fatalf("Provider() = %q, want github", drv.Provider())
		}
		if !forge.HasCredentials(repo) {
			t.Fatal("HasCredentials() = false, want true")
		}
	})

	t.Run("gitlab resolves cleanly with default gitlab.com base url", func(t *testing.T) {
		repo := &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Name: "fleet", Namespace: "faber"},
			Spec: faberv1beta1.RepositorySpec{
				Forge: faberv1beta1.ForgeConfig{
					Provider:       faberv1beta1.ForgeProviderGitLab,
					Owner:          "platform/team",
					Repo:           "fleet",
					TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "gitlab-pat", Key: "token"},
				},
			},
		}
		drv, err := forge.NewFromRepository(ctx, k8s, repo, nil, nil, nil)
		if err != nil {
			t.Fatalf("NewFromRepository gitlab: %v", err)
		}
		if drv.Provider() != faberv1beta1.ForgeProviderGitLab {
			t.Fatalf("Provider() = %q, want gitlab", drv.Provider())
		}
	})

	t.Run("forgejo and gitea resolve cleanly with baseUrl", func(t *testing.T) {
		for _, prov := range []faberv1beta1.ForgeProvider{faberv1beta1.ForgeProviderForgejo, faberv1beta1.ForgeProviderGitea} {
			repo := &faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "gitops-" + string(prov), Namespace: "faber"},
				Spec: faberv1beta1.RepositorySpec{
					Forge: faberv1beta1.ForgeConfig{
						Provider:       prov,
						BaseURL:        "https://code.example.org",
						Owner:          "infra",
						Repo:           "clusters",
						TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "forgejo-pat", Key: "token"},
					},
				},
			}
			drv, err := forge.NewFromRepository(ctx, k8s, repo, nil, nil, nil)
			if err != nil {
				t.Fatalf("NewFromRepository %s: %v", prov, err)
			}
			if drv.Provider() != prov {
				t.Fatalf("Provider() = %q, want %q", drv.Provider(), prov)
			}
		}
	})

	t.Run("github tokenSecretRef quickstart mode", func(t *testing.T) {
		repo := &faberv1beta1.Repository{
			ObjectMeta: metav1.ObjectMeta{Name: "gh-pat", Namespace: "faber"},
			Spec: faberv1beta1.RepositorySpec{
				Forge: faberv1beta1.ForgeConfig{
					Provider:       faberv1beta1.ForgeProviderGitHub,
					Owner:          "my-org",
					Repo:           "fleet",
					TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "forgejo-pat", Key: "token"},
				},
			},
		}
		if !forge.HasCredentials(repo) {
			t.Fatal("HasCredentials(github tokenSecretRef) = false, want true")
		}
		drv, err := forge.NewFromRepository(ctx, k8s, repo, nil, nil, nil)
		if err != nil {
			t.Fatalf("NewFromRepository github tokenSecretRef: %v", err)
		}
		if drv.Provider() != faberv1beta1.ForgeProviderGitHub {
			t.Fatalf("Provider() = %q, want github", drv.Provider())
		}
	})

	errorCases := []struct {
		name        string
		repo        *faberv1beta1.Repository
		errContains string
	}{
		{
			name:        "nil repository",
			repo:        nil,
			errContains: "repository is required",
		},
		{
			name: "missing provider",
			repo: &faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "empty", Namespace: "faber"},
			},
			errContains: "unsupported provider",
		},
		{
			name: "unsupported provider",
			repo: &faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: "faber"},
				Spec: faberv1beta1.RepositorySpec{
					Forge: faberv1beta1.ForgeConfig{
						Provider: "bitbucket",
						Owner:    "o",
						Repo:     "r",
					},
				},
			},
			errContains: "unsupported provider",
		},
		{
			name: "gitlab missing tokenSecretRef",
			repo: &faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "gl-notok", Namespace: "faber"},
				Spec: faberv1beta1.RepositorySpec{
					Forge: faberv1beta1.ForgeConfig{
						Provider: faberv1beta1.ForgeProviderGitLab,
						Owner:    "o",
						Repo:     "r",
					},
				},
			},
			errContains: "tokenSecretRef is required",
		},
		{
			name: "forgejo missing baseUrl",
			repo: &faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "fj-nobase", Namespace: "faber"},
				Spec: faberv1beta1.RepositorySpec{
					Forge: faberv1beta1.ForgeConfig{
						Provider:       faberv1beta1.ForgeProviderForgejo,
						Owner:          "o",
						Repo:           "r",
						TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "forgejo-pat", Key: "token"},
					},
				},
			},
			errContains: "baseUrl is required",
		},
		{
			name: "empty token secret value",
			repo: &faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "gl-empty", Namespace: "faber"},
				Spec: faberv1beta1.RepositorySpec{
					Forge: faberv1beta1.ForgeConfig{
						Provider:       faberv1beta1.ForgeProviderGitLab,
						Owner:          "o",
						Repo:           "r",
						TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "empty-secret", Key: "token"},
					},
				},
			},
			errContains: "missing or empty key",
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := forge.NewFromRepository(ctx, k8s, tc.repo, nil, nil, nil)
			if err == nil || !strings.Contains(err.Error(), tc.errContains) {
				t.Fatalf("NewFromRepository error = %v, want substring %q", err, tc.errContains)
			}
		})
	}
}

func TestPRFeedbackSyncerWorksWithGitLabMR(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := newForgeTestScheme(t)
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "fb.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode json: %v", err)
		}
	}

	const glToken = "glpat-feedback-sync"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != glToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		esc := r.URL.EscapedPath()
		switch esc {
		case "/api/v4/projects/ops%2Fcluster/merge_requests/11":
			writeJSON(w, map[string]any{
				"iid":           11,
				"state":         "opened",
				"sha":           "mr-head-sha",
				"source_branch": "agent/flux-fixer/app-a",
				"web_url":       "https://gitlab.example.com/ops/cluster/-/merge_requests/11",
			})
		case "/api/v4/projects/ops%2Fcluster/merge_requests/11/discussions":
			writeJSON(w, []map[string]any{
				{
					"id": "d-1",
					"notes": []map[string]any{
						{
							"id":         301,
							"body":       "Set image tag to v1.2.3",
							"system":     false,
							"resolvable": true,
							"resolved":   false,
							"author":     map[string]string{"username": "jan"},
							"created_at": "2026-11-28T13:00:00Z",
							"position": map[string]any{
								"new_path": "kubernetes/apps/app-a/helmrelease.yaml",
								"new_line": 12,
								"head_sha": "mr-head-sha",
							},
						},
					},
				},
			})
		case "/api/v4/projects/ops%2Fcluster/merge_requests/12":
			writeJSON(w, map[string]any{
				"iid":           12,
				"state":         "merged",
				"merged_at":     "2026-11-28T14:00:00Z",
				"sha":           "mr-merged-sha",
				"source_branch": "agent/flux-fixer/app-b",
				"web_url":       "https://gitlab.example.com/ops/cluster/-/merge_requests/12",
			})
		default:
			http.Error(w, "not found: "+esc, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)
	k8s := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gl-sec", Namespace: "faber"},
				Data:       map[string][]byte{"token": []byte(glToken)},
			},
			&faberv1beta1.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "gitlab-ops", Namespace: "faber"},
				Spec: faberv1beta1.RepositorySpec{
					Forge: faberv1beta1.ForgeConfig{
						Provider:       faberv1beta1.ForgeProviderGitLab,
						BaseURL:        srv.URL,
						Owner:          "ops",
						Repo:           "cluster",
						DefaultBranch:  "main",
						BranchPrefix:   "agent/",
						TokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "gl-sec", Key: "token"},
					},
				},
			},
			&faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Name: "flux-fixer", Namespace: "faber"},
				Spec: faberv1beta1.AutomationSpec{
					PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "flux-fixer"},
					RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "gitlab-ops"}},
					Parameters:     map[string]string{"respondToPRFeedback": "true"},
					Overrides: &faberv1beta1.AutomationOverrides{
						Limits: &faberv1beta1.RunLimits{MaxConcurrent: 2},
					},
				},
			},
		).
		Build()

	finished := now.Add(-10 * time.Minute)
	if err := st.CreateRun(ctx, &store.Run{
		ID:          "run-open-mr",
		Namespace:   "faber",
		Name:        "run-open-mr",
		PolicyName:  "flux-fixer",
		RepoName:    "gitlab-ops",
		DedupeKey:   "app-a",
		Phase:       string(faberv1beta1.RunPhaseSucceeded),
		PRNumber:    11,
		PRBranch:    "agent/flux-fixer/app-a",
		PRCommitSHA: "mr-head-sha",
		PRState:     string(faberv1beta1.PullRequestStateOpen),
		StartedAt:   now.Add(-15 * time.Minute),
		FinishedAt:  &finished,
	}); err != nil {
		t.Fatalf("CreateRun open: %v", err)
	}
	if err := st.CreateRun(ctx, &store.Run{
		ID:          "run-merged-mr",
		Namespace:   "faber",
		Name:        "run-merged-mr",
		PolicyName:  "flux-fixer",
		RepoName:    "gitlab-ops",
		DedupeKey:   "app-b",
		Phase:       string(faberv1beta1.RunPhaseSucceeded),
		PRNumber:    12,
		PRBranch:    "agent/flux-fixer/app-b",
		PRCommitSHA: "mr-merged-sha",
		PRState:     string(faberv1beta1.PullRequestStateOpen),
		StartedAt:   now.Add(-15 * time.Minute),
		FinishedAt:  &finished,
	}); err != nil {
		t.Fatalf("CreateRun merged: %v", err)
	}

	syncer, err := forge.NewPRFeedbackSyncer(forge.PRFeedbackSyncerConfig{
		Store:      st,
		K8sClient:  k8s,
		HTTPClient: srv.Client(),
		Interval:   forge.DefaultPRSyncInterval,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewPRFeedbackSyncer: %v", err)
	}

	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce #1: %v", err)
	}

	// Verify merged MR #12 transitioned to merged in store.
	gotMerged, err := st.GetRun(ctx, "run-merged-mr")
	if err != nil {
		t.Fatalf("GetRun merged: %v", err)
	}
	if gotMerged.PRState != string(faberv1beta1.PullRequestStateMerged) {
		t.Fatalf("merged MR store pr_state = %q, want merged", gotMerged.PRState)
	}

	// Verify open MR #11 review feedback triggered exactly one pr_feedback AutomationRun.
	var runs faberv1beta1.AutomationRunList
	if err := k8s.List(ctx, &runs); err != nil {
		t.Fatalf("list AutomationRuns: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected 1 pr_feedback AutomationRun, got %d", len(runs.Items))
	}
	if runs.Items[0].Spec.TriggerSource != faberv1beta1.TriggerSourcePRFeedback {
		t.Fatalf("triggerSource = %q, want pr_feedback", runs.Items[0].Spec.TriggerSource)
	}

	// Second tick must deduplicate via watermark and not create a second run.
	if err := syncer.SyncOnce(ctx); err != nil {
		t.Fatalf("SyncOnce #2: %v", err)
	}
	runs = faberv1beta1.AutomationRunList{}
	if err := k8s.List(ctx, &runs); err != nil {
		t.Fatalf("list AutomationRuns #2: %v", err)
	}
	if len(runs.Items) != 1 {
		t.Fatalf("expected watermark dedupe to keep 1 run, got %d", len(runs.Items))
	}
}
