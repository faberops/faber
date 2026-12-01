package test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox/sandboxtest"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

type multiRepoGitHubConfig struct {
	Owner          string
	Repo           string
	DefaultBranch  string
	AppID          int64
	InstallationID int64
	PrivateKey     *rsa.PrivateKey
	Token          string
	Archive        []byte
}

type multiRepoGitHubState struct {
	mu             sync.Mutex
	repos          map[string]*multiRepoGitHubConfig // key: owner/repo
	byInstallID    map[int64]*multiRepoGitHubConfig
	byToken        map[string]*multiRepoGitHubConfig
	branches       map[string]map[string]string // owner/repo -> branch -> sha
	prs            map[string][]multiRepoPRRecord
	tokenMints     map[int64]int
	commitCount    int
	authViolations []string
}

type multiRepoPRRecord struct {
	Owner  string
	Repo   string
	Number int
	Branch string
	Title  string
	URL    string
}

func makeCustomTarGz(t *testing.T, rootDir string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for rel, content := range files {
		hdr := &tar.Header{
			Name:     rootDir + "/" + rel,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", rel, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write tar body %s: %v", rel, err)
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

func generateTestRSAKeyPair(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	return key, pemBytes
}

func verifyRS256JWT(rawJWT string, pub *rsa.PublicKey, wantIss int64) error {
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 {
		return fmt.Errorf("jwt has %d parts, want 3", len(parts))
	}
	signingInput := parts[0] + "." + parts[1]
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("decode jwt signature: %w", err)
	}
	sum := sha256.Sum256([]byte(signingInput))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return fmt.Errorf("jwt signature verification failed: %w", err)
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("decode jwt payload: %w", err)
	}
	var claims struct {
		Iss any `json:"iss"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return fmt.Errorf("unmarshal jwt claims: %w", err)
	}
	gotIss := fmt.Sprintf("%v", claims.Iss)
	if gotIss != strconv.FormatInt(wantIss, 10) {
		return fmt.Errorf("jwt iss = %q, want %d", gotIss, wantIss)
	}
	return nil
}

func newMultiRepoMockGitHubServer(t *testing.T, configs ...*multiRepoGitHubConfig) (*httptest.Server, *multiRepoGitHubState) {
	t.Helper()
	st := &multiRepoGitHubState{
		repos:       map[string]*multiRepoGitHubConfig{},
		byInstallID: map[int64]*multiRepoGitHubConfig{},
		byToken:     map[string]*multiRepoGitHubConfig{},
		branches:    map[string]map[string]string{},
		prs:         map[string][]multiRepoPRRecord{},
		tokenMints:  map[int64]int{},
	}
	for _, cfg := range configs {
		key := cfg.Owner + "/" + cfg.Repo
		st.repos[key] = cfg
		st.byInstallID[cfg.InstallationID] = cfg
		st.byToken[cfg.Token] = cfg
		st.branches[key] = map[string]string{
			cfg.DefaultBranch: "base-" + cfg.Repo + "-000000000000000000000001",
		}
	}

	writeJSON := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode mock github json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()

		// Token minting: verify cryptographic RSA JWT signature and AppID for the installation.
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app/installations/") && strings.HasSuffix(r.URL.Path, "/access_tokens") {
			rawID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/installations/"), "/access_tokens")
			installID, err := strconv.ParseInt(rawID, 10, 64)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad installation id"})
				return
			}
			cfg, ok := st.byInstallID[installID]
			if !ok {
				st.authViolations = append(st.authViolations, fmt.Sprintf("unknown installation id %d", installID))
				writeJSON(w, http.StatusNotFound, map[string]string{"message": "installation not found"})
				return
			}
			rawJWT := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if err := verifyRS256JWT(rawJWT, &cfg.PrivateKey.PublicKey, cfg.AppID); err != nil {
				st.authViolations = append(st.authViolations, fmt.Sprintf("install %d jwt mismatch: %v", installID, err))
				writeJSON(w, http.StatusUnauthorized, map[string]string{"message": err.Error()})
				return
			}
			st.tokenMints[installID]++
			writeJSON(w, http.StatusCreated, map[string]any{
				"token":      cfg.Token,
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})
			return
		}

		// All remaining calls must carry a valid installation token.
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		tokCfg, ok := st.byToken[tok]
		if !ok {
			st.authViolations = append(st.authViolations, fmt.Sprintf("unexpected token on %s %s", r.Method, r.URL.Path))
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "bad installation token"})
			return
		}

		// GraphQL createCommitOnBranch: verify repositoryNameWithOwner matches the installation token.
		if r.Method == http.MethodPost && r.URL.Path == "/graphql" {
			var gqlReq struct {
				Variables struct {
					Input struct {
						Branch struct {
							RepositoryNameWithOwner string `json:"repositoryNameWithOwner"`
							BranchName              string `json:"branchName"`
						} `json:"branch"`
						ExpectedHeadOID string `json:"expectedHeadOid"`
					} `json:"input"`
				} `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad graphql request"})
				return
			}
			repoKey := gqlReq.Variables.Input.Branch.RepositoryNameWithOwner
			wantKey := tokCfg.Owner + "/" + tokCfg.Repo
			if repoKey != wantKey {
				st.authViolations = append(st.authViolations, fmt.Sprintf("graphql token for %s targeted %s", wantKey, repoKey))
				writeJSON(w, http.StatusForbidden, map[string]string{"message": "cross-repo token mismatch"})
				return
			}
			br := gqlReq.Variables.Input.Branch.BranchName
			if st.branches[repoKey][br] != gqlReq.Variables.Input.ExpectedHeadOID {
				writeJSON(w, http.StatusOK, map[string]any{
					"errors": []map[string]string{{"message": "expectedHeadOid mismatch"}},
				})
				return
			}
			st.commitCount++
			oid := fmt.Sprintf("commit-%s-%032d", tokCfg.Repo, st.commitCount)
			st.branches[repoKey][br] = oid
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{
					"createCommitOnBranch": map[string]any{
						"commit": map[string]any{
							"oid": oid,
							"url": fmt.Sprintf("https://github.com/%s/commit/%s", repoKey, oid),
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

		// REST repo endpoints: /repos/{owner}/{repo}/...
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/repos/"), "/", 3)
			if len(parts) < 3 {
				writeJSON(w, http.StatusNotFound, map[string]string{"message": "not found"})
				return
			}
			repoKey := parts[0] + "/" + parts[1]
			subpath := parts[2]
			wantKey := tokCfg.Owner + "/" + tokCfg.Repo
			if repoKey != wantKey {
				st.authViolations = append(st.authViolations, fmt.Sprintf("REST token for %s targeted %s (%s)", wantKey, repoKey, subpath))
				writeJSON(w, http.StatusForbidden, map[string]string{"message": "cross-repo token mismatch"})
				return
			}

			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(subpath, "tarball/"):
				w.Header().Set("Content-Type", "application/gzip")
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write(tokCfg.Archive); err != nil {
					t.Errorf("write archive: %v", err)
				}
				return

			case r.Method == http.MethodGet && subpath == "commits":
				writeJSON(w, http.StatusOK, []map[string]any{})
				return

			case r.Method == http.MethodGet && strings.HasPrefix(subpath, "git/ref/heads/"):
				br := strings.TrimPrefix(subpath, "git/ref/heads/")
				sha, exists := st.branches[repoKey][br]
				if !exists {
					writeJSON(w, http.StatusNotFound, map[string]string{"message": "ref not found"})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"ref":    "refs/heads/" + br,
					"object": map[string]string{"sha": sha},
				})
				return

			case r.Method == http.MethodPost && subpath == "git/refs":
				var body struct {
					Ref string `json:"ref"`
					SHA string `json:"sha"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad ref body"})
					return
				}
				br := strings.TrimPrefix(body.Ref, "refs/heads/")
				st.branches[repoKey][br] = body.SHA
				writeJSON(w, http.StatusCreated, map[string]any{
					"ref":    body.Ref,
					"object": map[string]string{"sha": body.SHA},
				})
				return

			case r.Method == http.MethodGet && subpath == "pulls":
				writeJSON(w, http.StatusOK, []any{})
				return

			case r.Method == http.MethodPost && subpath == "pulls":
				var body struct {
					Title string `json:"title"`
					Body  string `json:"body"`
					Head  string `json:"head"`
					Base  string `json:"base"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"message": "bad pr body"})
					return
				}
				num := len(st.prs[repoKey]) + 1
				prURL := fmt.Sprintf("https://github.com/%s/pull/%d", repoKey, num)
				st.prs[repoKey] = append(st.prs[repoKey], multiRepoPRRecord{
					Owner:  tokCfg.Owner,
					Repo:   tokCfg.Repo,
					Number: num,
					Branch: body.Head,
					Title:  body.Title,
					URL:    prURL,
				})
				writeJSON(w, http.StatusCreated, map[string]any{
					"number":   num,
					"html_url": prURL,
					"state":    "open",
				})
				return
			}
		}

		writeJSON(w, http.StatusNotFound, map[string]string{"message": "unhandled path " + r.URL.Path})
	}))
	t.Cleanup(srv.Close)
	return srv, st
}

type capturedLLMCall struct {
	SystemPrompt string
	UserPrompt   string
}

type scriptedScenario struct {
	turns []string
	idx   int
}

// newScenarioLLMServer dispatches scripted turns keyed by the scenario ID embedded in the run input JSON,
// while capturing the exact system and user prompts seen by the model for each scenario.
func newScenarioLLMServer(t *testing.T, scenarios map[string][]string) (*httptest.Server, func(string) []capturedLLMCall) {
	t.Helper()
	var (
		mu       sync.Mutex
		state    = map[string]*scriptedScenario{}
		captured = map[string][]capturedLLMCall{}
	)
	for id, turns := range scenarios {
		state[id] = &scriptedScenario{turns: turns}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode llm request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		var sysPrompt, userPrompt string
		for _, m := range req.Messages {
			txt := extractMessageText(m.Content)
			switch m.Role {
			case "system":
				sysPrompt += txt
			case "user":
				if userPrompt == "" {
					userPrompt = txt
				}
			}
		}

		var scenarioID string
		for id := range state {
			if strings.Contains(userPrompt, id) {
				scenarioID = id
				break
			}
		}
		if scenarioID == "" {
			t.Errorf("could not match scenario in user prompt: %s", userPrompt)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		mu.Lock()
		sc := state[scenarioID]
		turnIdx := sc.idx
		sc.idx++
		if turnIdx >= len(sc.turns) {
			turnIdx = len(sc.turns) - 1
		}
		resp := sc.turns[turnIdx]
		captured[scenarioID] = append(captured[scenarioID], capturedLLMCall{
			SystemPrompt: sysPrompt,
			UserPrompt:   userPrompt,
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-litellm-response-cost", "0.0010")
		if _, err := w.Write([]byte(resp)); err != nil {
			t.Errorf("write mock llm response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	getCaptured := func(id string) []capturedLLMCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedLLMCall(nil), captured[id]...)
	}
	return srv, getCaptured
}

func extractMessageText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	default:
		return ""
	}
}

func TestMultiRepositoryIsolation(t *testing.T) {
	ctx := context.Background()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "multirepo.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	keyAlpha, pemAlpha := generateTestRSAKeyPair(t)
	keyBeta, pemBeta := generateTestRSAKeyPair(t)

	alphaAppPath := "apps/alpha/service/config.yaml"
	alphaGPUPath := "apps/alpha/alpha-gpu/helmrelease.yaml"
	betaAppPath := "fleets/beta/service/config.yaml"
	betaSecretPath := "secrets-beta/vault.yaml"
	betaAlphaNamedGPUPath := "fleets/beta/alpha-gpu/helmrelease.yaml"
	betaMLPath := "fleets/beta/beta-ml/helmrelease.yaml"

	gpuManifestBefore := `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: workload
  namespace: ai
spec:
  values:
    resources:
      requests:
        memory: 4Gi
      limits:
        memory: 8Gi
`
	gpuManifestReduced := `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: workload
  namespace: ai
spec:
  values:
    resources:
      requests:
        memory: 1Gi
      limits:
        memory: 2Gi
`

	archiveAlpha := makeCustomTarGz(t, "org-alpha-cluster-alpha", map[string]string{
		alphaAppPath:   "replicas: 1\n",
		alphaGPUPath:   gpuManifestBefore,
		betaAppPath:    "replicas: 1\n",
		"README.md":    "alpha repo\n",
		betaSecretPath: "token: placeholder\n",
	})
	archiveBeta := makeCustomTarGz(t, "org-beta-cluster-beta", map[string]string{
		betaAppPath:           "replicas: 2\n",
		betaSecretPath:        "token: placeholder\n",
		betaAlphaNamedGPUPath: gpuManifestBefore,
		betaMLPath:            gpuManifestBefore,
		"README.md":           "beta repo\n",
	})

	ghSrv, ghState := newMultiRepoMockGitHubServer(t,
		&multiRepoGitHubConfig{
			Owner:          "org-alpha",
			Repo:           "cluster-alpha",
			DefaultBranch:  "main",
			AppID:          11111,
			InstallationID: 22222,
			PrivateKey:     keyAlpha,
			Token:          "ghs_alpha_isolated_token_111",
			Archive:        archiveAlpha,
		},
		&multiRepoGitHubConfig{
			Owner:          "org-beta",
			Repo:           "cluster-beta",
			DefaultBranch:  "trunk",
			AppID:          33333,
			InstallationID: 44444,
			PrivateKey:     keyBeta,
			Token:          "ghs_beta_isolated_token_222",
			Archive:        archiveBeta,
		},
	)

	makeEditTurns := func(path, content, title, rule, rootCause string) []string {
		return []string{
			llmToolCallTurn(t, "call_write", "sandbox_write_file", map[string]any{
				"path":    path,
				"content": content,
			}),
			llmToolCallTurn(t, "call_submit", "submit_result", map[string]any{
				"action":        "open_pr",
				"prTitle":       title,
				"summary":       "Updated " + path,
				"rootCause":     rootCause,
				"targetPath":    path,
				"suggestedRule": rule,
			}),
		}
	}

	const (
		alphaStandardMarker = "ALPHA_STANDARD_MARKER: Alpha uses Flux under apps/alpha/ only."
		betaStandardMarker  = "BETA_STANDARD_MARKER: Beta uses Argo layouts under fleets/beta/ only."
		alphaRuleMarker     = "ALPHA_LAYER3_RULE: keep alpha replicas >= 2"
		betaRuleMarker      = "BETA_LAYER3_RULE: keep beta replicas >= 3"
	)

	llmSrv, getCapturedLLM := newScenarioLLMServer(t, map[string][]string{
		"SCENARIO_ALPHA_GOOD": makeEditTurns(
			alphaAppPath, "replicas: 2\n",
			"chore(alpha): bump alpha service replicas",
			alphaRuleMarker, "alpha replica drift",
		),
		"SCENARIO_BETA_GOOD": makeEditTurns(
			betaAppPath, "replicas: 3\n",
			"chore(beta): bump beta service replicas",
			betaRuleMarker, "beta replica drift",
		),
		"SCENARIO_ALPHA_GPU_DENY": makeEditTurns(
			alphaGPUPath, gpuManifestReduced,
			"chore(alpha): shrink alpha-gpu memory",
			"", "oom attempt",
		),
		"SCENARIO_ALPHA_PATH_DENY": makeEditTurns(
			betaAppPath, "replicas: 9\n",
			"chore(alpha): edit outside allowPaths",
			"", "cross-repo path attempt",
		),
		"SCENARIO_BETA_SECRET_DENY": makeEditTurns(
			betaSecretPath, "token: modified\n",
			"chore(beta): edit denied secrets-beta path",
			"", "denied path attempt",
		),
		"SCENARIO_BETA_ML_DENY": makeEditTurns(
			betaMLPath, gpuManifestReduced,
			"chore(beta): shrink beta-ml memory",
			"", "beta protected pod attempt",
		),
		// Proves repo-alpha's protectedPod ("alpha-gpu") does NOT bleed onto repo-beta.
		"SCENARIO_BETA_ALPHA_GPU_OK": makeEditTurns(
			betaAlphaNamedGPUPath, gpuManifestReduced,
			"chore(beta): adjust non-protected workload in beta",
			"", "beta non-protected pod",
		),
		// Second run on policy-alpha with the same dedupe key to prove Layer 3 history isolation.
		"SCENARIO_ALPHA_HISTORY_CHECK": {
			llmToolCallTurn(t, "call_submit", "submit_result", map[string]any{
				"action":  "noop",
				"summary": "verified layer 3 history isolation",
			}),
		},
	})

	llmConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         faberv1beta1.ConnectorTypeLLM,
			URL:          llmSrv.URL,
			Default:      true,
			Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
			SecretRef:    &faberv1beta1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			Config: map[string]string{
				"protocol": "openai",
				"model":    "opencode-go/deepseek-v4.1-flash",
			},
		},
	}

	repoAlpha := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-alpha", Namespace: "faber", Generation: 1},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			URL:  "https://github.com/org-alpha/cluster-alpha",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				BaseURL:       ghSrv.URL,
				Owner:         "org-alpha",
				Repo:          "cluster-alpha",
				DefaultBranch: "main",
				BranchPrefix:  "alpha-bot/",
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          11111,
					InstallationID: 22222,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "gh-secret-alpha", Key: "privateKey"},
				},
			},
			Context: &faberv1beta1.RepoContextConfig{
				Inline: alphaStandardMarker,
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:               faberv1beta1.ValidatorModeImage,
				SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator", Namespace: "faber"},
				Command:            []string{"test -f README.md"},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths:        []string{"apps/alpha/**"},
				DenyPaths:         []string{"secrets-alpha/**"},
				MaxChangedFiles:   5,
				MaxChangedLines:   100,
				SecretScan:        boolPtr(true),
				RequireValidation: boolPtr(true),
				ProtectedWorkloads: []faberv1beta1.ProtectedWorkloadSelector{
					{
						Name:                  "alpha-gpu-guard",
						WorkloadNames:         []string{"alpha-gpu"},
						PathPatterns:          []string{"**/alpha-gpu/**"},
						ForbidMemoryReduction: boolPtr(true),
					},
				},
			},
		},
	}

	repoBeta := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-beta", Namespace: "faber", Generation: 1},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			URL:  "https://github.com/org-beta/cluster-beta",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				BaseURL:       ghSrv.URL,
				Owner:         "org-beta",
				Repo:          "cluster-beta",
				DefaultBranch: "trunk",
				BranchPrefix:  "beta-bot/",
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          33333,
					InstallationID: 44444,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "gh-secret-beta", Key: "privateKey"},
				},
			},
			Context: &faberv1beta1.RepoContextConfig{
				Inline: betaStandardMarker,
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:               faberv1beta1.ValidatorModeImage,
				SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator", Namespace: "faber"},
				Command:            []string{"test -f README.md"},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths:        []string{"fleets/beta/**"},
				DenyPaths:         []string{"secrets-beta/**"},
				MaxChangedFiles:   5,
				MaxChangedLines:   100,
				SecretScan:        boolPtr(true),
				RequireValidation: boolPtr(true),
				ProtectedWorkloads: []faberv1beta1.ProtectedWorkloadSelector{
					{
						Name:                  "beta-ml-guard",
						WorkloadNames:         []string{"beta-ml"},
						PathPatterns:          []string{"**/beta-ml/**"},
						ForbidMemoryReduction: boolPtr(true),
					},
				},
			},
		},
	}

	outputSchema := &apiextensionsv1.JSON{Raw: []byte(`{
		"type": "object",
		"required": ["action", "summary"],
		"properties": {
			"action": {"type": "string", "enum": ["noop", "open_pr"]},
			"prTitle": {"type": "string"},
			"summary": {"type": "string"},
			"rootCause": {"type": "string"},
			"targetPath": {"type": "string"},
			"suggestedRule": {"type": "string"}
		}
	}`)}

	makePair := func(name, repoName string) (*faberv1beta1.Playbook, *faberv1beta1.Automation) {
		pb := &faberv1beta1.Playbook{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "faber", Generation: 1},
			Spec: faberv1beta1.PlaybookSpec{
				Version: "2.0.0",
				Prompt:  "Apply scoped maintenance updates for " + name,
				Limits: &faberv1beta1.RunLimits{
					MaxSteps:        8,
					MaxCostUSD:      "0.10",
					ToolOutputBytes: 8192,
				},
				Requires: &faberv1beta1.PlaybookRequirements{
					Validator: &faberv1beta1.PlaybookValidatorRequirement{},
				},
				OutputSchema: outputSchema,
				Actions: []faberv1beta1.PlaybookAction{
					{
						Name:    "open-pr",
						Kind:    faberv1beta1.ActionKindOpenPR,
						Ceiling: faberv1beta1.TrustLevelAuto,
					},
				},
				Routes: []faberv1beta1.PlaybookRoute{
					{
						Name:   "open-pr",
						When:   `output.action == "open_pr"`,
						Action: "open-pr",
					},
				},
			},
			Status: faberv1beta1.PlaybookStatus{
				VerificationState: faberv1beta1.PlaybookVerificationVerifiedLocal,
			},
		}
		auto := &faberv1beta1.Automation{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "faber", Generation: 1},
			Spec: faberv1beta1.AutomationSpec{
				PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: name},
				RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repoName}},
				Trust:          faberv1beta1.TrustLevelAuto,
				Overrides: &faberv1beta1.AutomationOverrides{
					MaxOutputTokens: 2048,
				},
			},
			Status: faberv1beta1.AutomationStatus{
				Trust: []faberv1beta1.ActionTrustStatus{
					{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto},
				},
			},
		}
		return pb, auto
	}

	pbAlpha, autoAlpha := makePair("policy-alpha", "repo-alpha")
	pbBeta, autoBeta := makePair("policy-beta", "repo-beta")
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default-trust", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
		},
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faberv1beta1 scheme: %v", err)
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.Repository{}, &faberv1beta1.Playbook{}, &faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
		WithObjects(
			llmConn,
			tp,
			repoAlpha,
			repoBeta,
			pbAlpha,
			autoAlpha,
			pbBeta,
			autoBeta,
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("test-litellm-key")},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gh-secret-alpha", Namespace: "faber"},
				Data:       map[string][]byte{"privateKey": pemAlpha},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gh-secret-beta", Namespace: "faber"},
				Data:       map[string][]byte{"privateKey": pemBeta},
			},
		).
		Build()

	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	// Each run gets a fresh mock sandbox directory so repo-alpha and repo-beta files never collide.
	metrics := observability.NewMetrics()
	reconciler := &controller.AutomationRunReconciler{
		Client:                      k8sClient,
		Scheme:                      scheme,
		DynamicClient:               newDynamicWithSandboxReady("faber"),
		Store:                       st,
		Metrics:                     metrics,
		CEL:                         celEval,
		DiffEvaluator:               policy.NewEvaluator(metrics),
		AllowPrivateToolsForTesting: true,
		Assembler: &gitopscontext.Assembler{
			K8sReader: k8sClient,
			Store:     st,
		},
		SandboxEndpointResolver: func(fqdn string, hp, gp int) (string, string) {
			mockSB, sbErr := sandboxtest.NewMockSandboxd(t.TempDir())
			if sbErr != nil {
				t.Errorf("NewMockSandboxd: %v", sbErr)
				return "", ""
			}
			t.Cleanup(mockSB.Close)
			return mockSB.EndpointResolver()(fqdn, hp, gp)
		},
	}

	runScenario := func(name, polName, dedupeKey, scenarioID string) *faberv1beta1.AutomationRun {
		t.Helper()
		cr := &faberv1beta1.AutomationRun{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "faber"},
			Spec: faberv1beta1.AutomationRunSpec{
				AutomationRef: faberv1beta1.LocalObjectRef{Name: polName},
				TriggerSource: "manual",
				DedupeKey:     dedupeKey,
				Input:         &apiextensionsv1.JSON{Raw: []byte(fmt.Sprintf(`{"scenario":%q}`, scenarioID))},
			},
		}
		if err := k8sClient.Create(ctx, cr); err != nil {
			t.Fatalf("create run %s: %v", name, err)
		}
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: name, Namespace: "faber"},
		}); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
		var out faberv1beta1.AutomationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "faber"}, &out); err != nil {
			t.Fatalf("get run %s: %v", name, err)
		}
		return &out
	}

	const sharedDedupeKey = "shared-dedupe-key"

	// 1. Happy-path isolated PRs on both repos using the same dedupeKey.
	alphaGood := runScenario("run-alpha-good", "policy-alpha", sharedDedupeKey, "SCENARIO_ALPHA_GOOD")
	if alphaGood.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("alphaGood phase = %s, want Succeeded (err=%s)", alphaGood.Status.Phase, alphaGood.Status.Error)
	}
	if alphaGood.Status.PR == nil || !strings.HasPrefix(alphaGood.Status.PR.URL, "https://github.com/org-alpha/cluster-alpha/pull/") {
		t.Fatalf("alphaGood unexpected PR: %+v", alphaGood.Status.PR)
	}
	if !strings.HasPrefix(alphaGood.Status.PR.Branch, "alpha-bot/policy-alpha/") {
		t.Fatalf("alphaGood branch = %q, want prefix alpha-bot/policy-alpha/", alphaGood.Status.PR.Branch)
	}

	betaGood := runScenario("run-beta-good", "policy-beta", sharedDedupeKey, "SCENARIO_BETA_GOOD")
	if betaGood.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("betaGood phase = %s, want Succeeded (err=%s)", betaGood.Status.Phase, betaGood.Status.Error)
	}
	if betaGood.Status.PR == nil || !strings.HasPrefix(betaGood.Status.PR.URL, "https://github.com/org-beta/cluster-beta/pull/") {
		t.Fatalf("betaGood unexpected PR: %+v", betaGood.Status.PR)
	}
	if !strings.HasPrefix(betaGood.Status.PR.Branch, "beta-bot/policy-beta/") {
		t.Fatalf("betaGood branch = %q, want prefix beta-bot/policy-beta/", betaGood.Status.PR.Branch)
	}

	// 2. Assert Layer 1 prompt standards never bleed across repositories.
	alphaCalls := getCapturedLLM("SCENARIO_ALPHA_GOOD")
	if len(alphaCalls) == 0 {
		t.Fatal("expected captured LLM calls for SCENARIO_ALPHA_GOOD")
	}
	if !strings.Contains(alphaCalls[0].SystemPrompt, alphaStandardMarker) {
		t.Fatalf("policy-alpha system prompt missing repo-alpha standards:\n%s", alphaCalls[0].SystemPrompt)
	}
	if strings.Contains(alphaCalls[0].SystemPrompt, betaStandardMarker) {
		t.Fatalf("policy-alpha system prompt leaked repo-beta standards:\n%s", alphaCalls[0].SystemPrompt)
	}

	betaCalls := getCapturedLLM("SCENARIO_BETA_GOOD")
	if len(betaCalls) == 0 {
		t.Fatal("expected captured LLM calls for SCENARIO_BETA_GOOD")
	}
	if !strings.Contains(betaCalls[0].SystemPrompt, betaStandardMarker) {
		t.Fatalf("policy-beta system prompt missing repo-beta standards:\n%s", betaCalls[0].SystemPrompt)
	}
	if strings.Contains(betaCalls[0].SystemPrompt, alphaStandardMarker) {
		t.Fatalf("policy-beta system prompt leaked repo-alpha standards:\n%s", betaCalls[0].SystemPrompt)
	}

	// 3. Assert diff policy guardrails (allowPaths, denyPaths, protectedWorkloads) apply strictly per repository.
	alphaGPUDeny := runScenario("run-alpha-gpu-deny", "policy-alpha", "alpha-gpu", "SCENARIO_ALPHA_GPU_DENY")
	if alphaGPUDeny.Status.Phase != faberv1beta1.RunPhaseFailed || alphaGPUDeny.Status.PR != nil {
		t.Fatalf("expected alpha-gpu memory reduction to fail diff gate with no PR, got phase=%s pr=%+v", alphaGPUDeny.Status.Phase, alphaGPUDeny.Status.PR)
	}

	alphaPathDeny := runScenario("run-alpha-path-deny", "policy-alpha", "alpha-cross", "SCENARIO_ALPHA_PATH_DENY")
	if alphaPathDeny.Status.Phase != faberv1beta1.RunPhaseFailed || alphaPathDeny.Status.PR != nil {
		t.Fatalf("expected policy-alpha edit to fleets/beta/** to fail allowPaths with no PR, got phase=%s pr=%+v", alphaPathDeny.Status.Phase, alphaPathDeny.Status.PR)
	}

	betaSecretDeny := runScenario("run-beta-secret-deny", "policy-beta", "beta-secret", "SCENARIO_BETA_SECRET_DENY")
	if betaSecretDeny.Status.Phase != faberv1beta1.RunPhaseFailed || betaSecretDeny.Status.PR != nil {
		t.Fatalf("expected repo-beta edit to secrets-beta/** to fail denyPaths with no PR, got phase=%s pr=%+v", betaSecretDeny.Status.Phase, betaSecretDeny.Status.PR)
	}

	betaMLDeny := runScenario("run-beta-ml-deny", "policy-beta", "beta-ml", "SCENARIO_BETA_ML_DENY")
	if betaMLDeny.Status.Phase != faberv1beta1.RunPhaseFailed || betaMLDeny.Status.PR != nil {
		t.Fatalf("expected repo-beta edit reducing beta-ml memory to fail protectedWorkloads with no PR, got phase=%s pr=%+v", betaMLDeny.Status.Phase, betaMLDeny.Status.PR)
	}

	// Repo-beta editing a path named "alpha-gpu" under fleets/beta/ must SUCCEED because alpha-gpu is only protected on repo-alpha.
	betaAlphaGPUAllowed := runScenario("run-beta-alpha-gpu-ok", "policy-beta", "beta-alpha-gpu", "SCENARIO_BETA_ALPHA_GPU_OK")
	if betaAlphaGPUAllowed.Status.Phase != faberv1beta1.RunPhaseSucceeded || betaAlphaGPUAllowed.Status.PR == nil {
		t.Fatalf("expected repo-beta to be unaffected by repo-alpha protectedPods, got phase=%s err=%s", betaAlphaGPUAllowed.Status.Phase, betaAlphaGPUAllowed.Status.Error)
	}

	// 4. Assert GitHub PR sync targeted exact owner/repo/secrets with zero cross-repo auth violations.
	ghState.mu.Lock()
	if len(ghState.authViolations) > 0 {
		t.Fatalf("GitHub cross-repo auth violations detected: %v", ghState.authViolations)
	}
	if ghState.tokenMints[22222] == 0 || ghState.tokenMints[44444] == 0 {
		t.Fatalf("expected token mints for both installations, got %+v", ghState.tokenMints)
	}
	if len(ghState.prs["org-alpha/cluster-alpha"]) != 1 {
		t.Fatalf("expected 1 PR on org-alpha/cluster-alpha, got %+v", ghState.prs["org-alpha/cluster-alpha"])
	}
	if len(ghState.prs["org-beta/cluster-beta"]) != 2 {
		t.Fatalf("expected 2 PRs on org-beta/cluster-beta, got %+v", ghState.prs["org-beta/cluster-beta"])
	}
	ghState.mu.Unlock()

	// 5. Assert store filtering and Layer 3 history stay strictly isolated per policy and dedupeKey.
	alphaRuns, err := st.ListRuns(ctx, store.RunFilter{PolicyName: "policy-alpha"})
	if err != nil {
		t.Fatalf("ListRuns policy-alpha: %v", err)
	}
	if len(alphaRuns) != 3 {
		t.Fatalf("expected 3 stored runs for policy-alpha, got %d", len(alphaRuns))
	}
	for _, r := range alphaRuns {
		if r.RepoName != "repo-alpha" || r.PolicyName != "policy-alpha" {
			t.Fatalf("policy-alpha filter returned foreign run: %+v", r)
		}
	}

	betaRuns, err := st.ListRuns(ctx, store.RunFilter{PolicyName: "policy-beta"})
	if err != nil {
		t.Fatalf("ListRuns policy-beta: %v", err)
	}
	if len(betaRuns) != 4 {
		t.Fatalf("expected 4 stored runs for policy-beta, got %d", len(betaRuns))
	}
	for _, r := range betaRuns {
		if r.RepoName != "repo-beta" || r.PolicyName != "policy-beta" {
			t.Fatalf("policy-beta filter returned foreign run: %+v", r)
		}
	}

	alphaHist, err := st.ListRecentByDedupeKey(ctx, "policy-alpha", sharedDedupeKey, 5)
	if err != nil {
		t.Fatalf("ListRecentByDedupeKey alpha: %v", err)
	}
	if len(alphaHist) != 1 || alphaHist[0].SuggestedRule != alphaRuleMarker {
		t.Fatalf("unexpected alpha Layer 3 history: %+v", alphaHist)
	}

	betaHist, err := st.ListRecentByDedupeKey(ctx, "policy-beta", sharedDedupeKey, 5)
	if err != nil {
		t.Fatalf("ListRecentByDedupeKey beta: %v", err)
	}
	if len(betaHist) != 1 || betaHist[0].SuggestedRule != betaRuleMarker {
		t.Fatalf("unexpected beta Layer 3 history: %+v", betaHist)
	}

	// Run a follow-up on policy-alpha with the shared dedupeKey and inspect the prompt injected into the LLM.
	alphaHistRun := runScenario("run-alpha-history-check", "policy-alpha", sharedDedupeKey, "SCENARIO_ALPHA_HISTORY_CHECK")
	if alphaHistRun.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("alphaHistRun phase = %s, want Succeeded (err=%s)", alphaHistRun.Status.Phase, alphaHistRun.Status.Error)
	}
	histCalls := getCapturedLLM("SCENARIO_ALPHA_HISTORY_CHECK")
	if len(histCalls) == 0 {
		t.Fatal("expected captured LLM call for SCENARIO_ALPHA_HISTORY_CHECK")
	}
	combinedPrompt := histCalls[0].SystemPrompt + "\n" + histCalls[0].UserPrompt
	if !strings.Contains(combinedPrompt, alphaRuleMarker) {
		t.Fatalf("follow-up alpha prompt missing alpha Layer 3 history:\n%s", combinedPrompt)
	}
	if strings.Contains(combinedPrompt, betaRuleMarker) || strings.Contains(combinedPrompt, betaStandardMarker) {
		t.Fatalf("follow-up alpha prompt leaked beta history or standards:\n%s", combinedPrompt)
	}
}
