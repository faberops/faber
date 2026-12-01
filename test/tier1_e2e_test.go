package test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/engine/sandbox/sandboxtest"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const (
	fixtureSilencesPath = "kubernetes/apps/observability/silence-operator/silences/silences.yaml"
	fixtureGPUPath      = "kubernetes/apps/ai/bge-embedding/app/helmrelease.yaml"
	fixtureTalosPath    = "talos/controlplane.yaml"
)

const fixtureSilencesBefore = `apiVersion: observability.giantswarm.io/v1alpha2
kind: Silence
metadata:
  name: renplay-backup-size-collapsed
  namespace: observability
spec:
  endsAt: "2026-11-09T12:00:00Z"
  matchers:
    - name: alertname
      value: RenplayBackupSizeCollapsed
---
apiVersion: observability.giantswarm.io/v1alpha2
kind: Silence
metadata:
  name: permanent-watchdog
  namespace: observability
spec:
  # Note: keep Watchdog muted permanently.
  endsAt: "2099-01-01T00:00:00Z"
  matchers:
    - name: alertname
      value: Watchdog
`

const fixtureSilencesAfter = `apiVersion: observability.giantswarm.io/v1alpha2
kind: Silence
metadata:
  name: permanent-watchdog
  namespace: observability
spec:
  # Note: keep Watchdog muted permanently.
  endsAt: "2099-01-01T00:00:00Z"
  matchers:
    - name: alertname
      value: Watchdog
`

const fixtureGPUBefore = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: bge-embedding
  namespace: ai
spec:
  values:
    controllers:
      bge-embedding:
        containers:
          app:
            resources:
              requests:
                memory: 2Gi
              limits:
                memory: 4Gi
`

type mockGitHubState struct {
	mu            sync.Mutex
	branches      map[string]string
	openPRs       map[string]*mockGitHubPR
	mutationCalls int
	prCreates     int
	prUpdates     int
	commitSeq     int
	archiveBytes  []byte
}

type mockGitHubPR struct {
	Number int32
	Title  string
	Body   string
	URL    string
}

func newMockGitHubServer(t *testing.T, archive []byte) (*httptest.Server, *mockGitHubState) {
	t.Helper()
	st := &mockGitHubState{
		branches:     map[string]string{"main": "base111111111111111111111111111111111111"},
		openPRs:      map[string]*mockGitHubPR{},
		archiveBytes: archive,
	}

	writeJSON := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("encode mock github json: %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/67890/access_tokens":
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{
				"token":      "ghs_tier1_e2e_ephemeral_token_0001",
				"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/tarball/"):
			w.Header().Set("Content-Type", "application/gzip")
			if _, err := w.Write(st.archiveBytes); err != nil {
				t.Errorf("write archive: %v", err)
			}

		case r.Method == http.MethodGet && r.URL.Path == "/repos/janpuc/home-ops/commits":
			writeJSON(w, []map[string]any{
				{
					"sha": "hist0001",
					"commit": map[string]any{
						"message": "chore(observability): add temporary renplay backup silence until 2026-11-09",
						"author":  map[string]string{"name": "Jan", "email": "jan@example.com", "date": "2026-11-02T09:00:00Z"},
					},
				},
			})

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/"):
			br := strings.TrimPrefix(r.URL.Path, "/repos/janpuc/home-ops/git/ref/heads/")
			sha, ok := st.branches[br]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, map[string]any{
				"ref":    "refs/heads/" + br,
				"object": map[string]string{"sha": sha},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/git/refs":
			st.mutationCalls++
			var body struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			br := strings.TrimPrefix(body.Ref, "refs/heads/")
			st.branches[br] = body.SHA
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"ref": body.Ref, "object": map[string]string{"sha": body.SHA}})

		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			st.mutationCalls++
			var gqlReq struct {
				Variables struct {
					Input struct {
						Branch struct {
							BranchName string `json:"branchName"`
						} `json:"branch"`
						ExpectedHeadOID string `json:"expectedHeadOid"`
					} `json:"input"`
				} `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&gqlReq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			br := gqlReq.Variables.Input.Branch.BranchName
			if st.branches[br] != gqlReq.Variables.Input.ExpectedHeadOID {
				writeJSON(w, map[string]any{
					"errors": []map[string]string{{"message": "expectedHeadOid mismatch"}},
				})
				return
			}
			st.commitSeq++
			oid := fmt.Sprintf("verifiedcommit0000000000000000000000000%d", st.commitSeq)
			st.branches[br] = oid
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
			head := strings.TrimPrefix(r.URL.Query().Get("head"), "janpuc:")
			if pr, ok := st.openPRs[head]; ok {
				writeJSON(w, []map[string]any{
					{"number": pr.Number, "html_url": pr.URL, "state": "open"},
				})
				return
			}
			writeJSON(w, []any{})

		case r.Method == http.MethodPost && r.URL.Path == "/repos/janpuc/home-ops/pulls":
			st.mutationCalls++
			st.prCreates++
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			num := int32(st.prCreates) // #nosec G115 -- small test counter
			prURL := fmt.Sprintf("https://github.com/janpuc/home-ops/pull/%d", num)
			st.openPRs[body.Head] = &mockGitHubPR{Number: num, Title: body.Title, Body: body.Body, URL: prURL}
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"number": num, "html_url": prURL, "state": "open"})

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/janpuc/home-ops/pulls/"):
			st.mutationCalls++
			st.prUpdates++
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, pr := range st.openPRs {
				pr.Title = body.Title
				pr.Body = body.Body
				writeJSON(w, map[string]any{"number": pr.Number, "html_url": pr.URL, "state": "open"})
				return
			}
			w.WriteHeader(http.StatusNotFound)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return srv, st
}

func makeFixtureRepoTarGz(t *testing.T) []byte {
	t.Helper()
	files := map[string]string{
		fixtureSilencesPath: fixtureSilencesBefore,
		fixtureGPUPath:      fixtureGPUBefore,
		fixtureTalosPath:    "version: v1alpha1\nmachine:\n  type: controlplane\n",
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for rel, content := range files {
		hdr := &tar.Header{
			Name:     "janpuc-home-ops-base1111/" + rel,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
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

func generateTestGitHubAppPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func newDynamicWithSandboxReady(namespace string) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		sandbox.SandboxClaimGVR: "SandboxClaimList",
		sandbox.SandboxGVR:      "SandboxList",
	})
	dyn.PrependReactor("create", "sandboxclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ca, ok := action.(k8stesting.CreateAction)
		if !ok {
			return false, nil, nil
		}
		rawObj, ok := ca.GetObject().(*unstructured.Unstructured)
		if !ok {
			return false, nil, nil
		}
		obj := rawObj.DeepCopy()
		claimName := obj.GetName()
		sbName := claimName + "-sb"
		fqdn := sbName + "." + namespace + ".svc.cluster.local"
		if err := unstructured.SetNestedMap(obj.Object, map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			"sandbox": map[string]any{
				"name":        sbName,
				"serviceFQDN": fqdn,
			},
		}, "status"); err != nil {
			return true, nil, err
		}
		if err := dyn.Tracker().Create(sandbox.SandboxClaimGVR, obj, namespace); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
	return dyn
}

func boolPtr(v bool) *bool { return &v }

func buildTier1Fixtures(llmURL, ghURL string) (
	*faberv1beta1.Connector,
	*faberv1beta1.Repository,
	*faberv1beta1.Playbook,
	*faberv1beta1.Automation,
	*faberv1beta1.TrustPolicy,
) {
	llmConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         faberv1beta1.ConnectorTypeLLM,
			URL:          llmURL,
			Default:      true,
			Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
			SecretRef:    &faberv1beta1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			Config: map[string]string{
				"protocol": "openai",
				"model":    "opencode-go/deepseek-v4.1-flash",
			},
		},
	}

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber", Generation: 1},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			URL:  "https://github.com/janpuc/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				BaseURL:       ghURL,
				Owner:         "janpuc",
				Repo:          "home-ops",
				DefaultBranch: "main",
				BranchPrefix:  "agent/",
				GitHubApp: &faberv1beta1.GitHubAppAuth{
					AppID:          12345,
					InstallationID: 67890,
					SecretRef:      faberv1beta1.SecretKeyRef{Name: "faber-gh-app", Key: "privateKey"},
				},
			},
			Context: &faberv1beta1.RepoContextConfig{
				Inline: "Repository uses Flux v2 under kubernetes/apps. Never reduce GPU pod memory.",
			},
			Validator: &faberv1beta1.RepositoryValidator{
				Mode:               faberv1beta1.ValidatorModeImage,
				SandboxTemplateRef: &faberv1beta1.ObjectRef{Name: "faber-validator", Namespace: "faber"},
				Command: []string{
					"test -f " + fixtureSilencesPath,
					"grep -q permanent-watchdog " + fixtureSilencesPath,
				},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths:        []string{"kubernetes/apps/**"},
				MaxChangedFiles:   5,
				MaxChangedLines:   150,
				SecretScan:        boolPtr(true),
				RequireValidation: boolPtr(true),
				ProtectedWorkloads: []faberv1beta1.ProtectedWorkloadSelector{
					{
						Name:                  "amd-igpu-workloads",
						WorkloadNames:         []string{"bge-embedding", "bge-reranker", "llmkube", "plex"},
						PathPatterns:          []string{"**/bge-embedding/**", "**/bge-reranker/**", "**/llmkube/**", "**/plex/**"},
						ForbidMemoryReduction: boolPtr(true),
					},
				},
			},
		},
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber", Generation: 1},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.0.0",
			Prompt:  "Remove expired Alertmanager silences and validate offline.",
			Limits: &faberv1beta1.RunLimits{
				MaxSteps:        10,
				MaxCostUSD:      "0.10",
				ToolOutputBytes: 8192,
			},
			Requires: &faberv1beta1.PlaybookRequirements{
				Validator: &faberv1beta1.PlaybookValidatorRequirement{},
			},
			OutputSchema: &apiextensionsv1.JSON{Raw: []byte(`{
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
			}`)},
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
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene", Namespace: "faber", Generation: 1},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelAuto,
			Overrides: &faberv1beta1.AutomationOverrides{
				MaxOutputTokens: 4096,
			},
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto},
			},
		},
	}

	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default-trust", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
		},
	}

	return llmConn, repo, pb, auto, tp
}

func makeScriptedLLMServer(t *testing.T, turns []string) *httptest.Server {
	t.Helper()
	var (
		mu  sync.Mutex
		idx int
	)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := idx
		idx++
		mu.Unlock()
		if i >= len(turns) {
			i = len(turns) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-litellm-response-cost", "0.0020")
		if _, err := w.Write([]byte(turns[i])); err != nil {
			t.Errorf("write mock llm response: %v", err)
		}
	}))
}

func llmToolCallTurn(t *testing.T, callID, toolName string, args any) string {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal tool args: %v", err)
	}
	resp := map[string]any{
		"model": "opencode-go/deepseek-v4.1-flash",
		"choices": []map[string]any{
			{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role":    "assistant",
					"content": "",
					"tool_calls": []map[string]any{
						{
							"id":   callID,
							"type": "function",
							"function": map[string]any{
								"name":      toolName,
								"arguments": string(rawArgs),
							},
						},
					},
				},
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     800,
			"completion_tokens": 80,
		},
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal llm response: %v", err)
	}
	return string(b)
}

func TestTier1OpsHygieneEndToEndAndIdempotentPRUpdate(t *testing.T) {
	ctx := context.Background()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "tier1-e2e.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	metrics := observability.NewMetrics()
	ghSrv, ghState := newMockGitHubServer(t, makeFixtureRepoTarGz(t))
	defer ghSrv.Close()

	// Script two full runs of 4 turns each: read silences -> offline git log -> write cleaned silences -> submit_result.
	oneRunTurns := []string{
		llmToolCallTurn(t, "c1", sandbox.ToolReadFile, map[string]any{"path": fixtureSilencesPath}),
		llmToolCallTurn(t, "c2", sandbox.ToolRunCmd, map[string]any{"command": "git log -n 10 --oneline -- " + fixtureSilencesPath}),
		llmToolCallTurn(t, "c3", sandbox.ToolWriteFile, map[string]any{"path": fixtureSilencesPath, "content": fixtureSilencesAfter}),
		llmToolCallTurn(t, "c4", "submit_result", map[string]any{
			"action":        "open_pr",
			"prTitle":       "chore(observability): remove expired renplay-backup-size-collapsed silence",
			"summary":       "Removed expired Alertmanager silence renplay-backup-size-collapsed (ended 2026-11-09).",
			"rootCause":     "Silence expired on 2026-11-09T12:00:00Z.",
			"targetPath":    fixtureSilencesPath,
			"suggestedRule": "Always set explicit expiry timestamps on temporary silences.",
		}),
	}
	allTurns := append(append([]string(nil), oneRunTurns...), oneRunTurns...)
	llmSrv := makeScriptedLLMServer(t, allTurns)
	defer llmSrv.Close()

	mockSB1, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd 1: %v", err)
	}
	defer mockSB1.Close()

	mockSB2, err := sandboxtest.NewMockSandboxd(t.TempDir())
	if err != nil {
		t.Fatalf("NewMockSandboxd 2: %v", err)
	}
	defer mockSB2.Close()

	var (
		sbMu    sync.Mutex
		sbIndex int
		sbMocks = []*sandboxtest.MockSandboxd{mockSB1, mockSB2}
	)
	resolver := func(fqdn string, hp, gp int) (string, string) {
		sbMu.Lock()
		m := sbMocks[sbIndex]
		sbIndex++
		sbMu.Unlock()
		return m.EndpointResolver()(fqdn, hp, gp)
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}

	llmConn, repo, pb, auto, tp := buildTier1Fixtures(llmSrv.URL, ghSrv.URL)
	run1 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene-run-1", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "cron",
			DedupeKey:     "observability/silences",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"path":"` + fixtureSilencesPath + `"}`)},
		},
	}
	run2 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-hygiene-run-2", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
			TriggerSource: "manual",
			DedupeKey:     "observability/silences",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"path":"` + fixtureSilencesPath + `"}`)},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.Repository{}, &faberv1beta1.Playbook{}, &faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
		WithObjects(
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
				Data:       map[string][]byte{"privateKey": generateTestGitHubAppPEM(t)},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
				Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
			},
			llmConn, repo, pb, auto, tp, run1, run2,
		).
		Build()

	dynClient := newDynamicWithSandboxReady("faber")
	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	rec := &controller.AutomationRunReconciler{
		Client:                      k8sClient,
		Scheme:                      scheme,
		DynamicClient:               dynClient,
		Store:                       st,
		Metrics:                     metrics,
		CEL:                         celEval,
		DiffEvaluator:               policy.NewEvaluator(metrics),
		SandboxEndpointResolver:     resolver,
		AllowPrivateToolsForTesting: true,
		Now:                         func() time.Time { return now },
		Assembler: &gitopscontext.Assembler{
			K8sReader: k8sClient,
			Store:     st,
		},
	}

	// Execute run 1: creates branch, Verified GraphQL commit, opens PR #1.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "ops-hygiene-run-1"}}); err != nil {
		t.Fatalf("reconcile run 1: %v", err)
	}

	var got1 faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "ops-hygiene-run-1"}, &got1); err != nil {
		t.Fatalf("get run 1: %v", err)
	}
	if got1.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("run 1 phase=%q err=%q", got1.Status.Phase, got1.Status.Error)
	}
	if got1.Status.PR == nil || got1.Status.PR.Number != 1 || !got1.Status.PR.Verified || got1.Status.PR.Branch != "agent/ops-hygiene/observability-silences" {
		t.Fatalf("unexpected run 1 PR status: %+v", got1.Status.PR)
	}

	// Verify git_diff and validation_log artifacts plus sandbox_exec, diff_gate and pr_sync steps.
	arts, err := st.ListArtifacts(ctx, got1.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	hasDiffArt, hasValArt := false, false
	for _, a := range arts {
		if a.Kind == store.ArtifactKindGitDiff {
			hasDiffArt = true
		}
		if a.Kind == store.ArtifactKindValidationLog {
			hasValArt = true
		}
	}
	if !hasDiffArt || !hasValArt {
		t.Fatalf("expected git_diff and validation_log artifacts, got %+v", arts)
	}

	steps, err := st.ListSteps(ctx, got1.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("ListSteps: %v", err)
	}
	kinds := map[store.StepKind]bool{}
	for _, s := range steps {
		kinds[s.Kind] = true
	}
	for _, want := range []store.StepKind{store.StepKindSandboxExec, store.StepKindDiffGate, store.StepKindAction} {
		if !kinds[want] {
			t.Fatalf("missing expected step kind %q in steps", want)
		}
	}

	// Advance past cooldown and execute run 2 on the exact same dedupeKey: updates PR #1 in place with zero duplicate PRs.
	now = now.Add(2 * time.Hour)
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "ops-hygiene-run-2"}}); err != nil {
		t.Fatalf("reconcile run 2: %v", err)
	}
	var got2 faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "ops-hygiene-run-2"}, &got2); err != nil {
		t.Fatalf("get run 2: %v", err)
	}
	if got2.Status.Phase != faberv1beta1.RunPhaseSucceeded || got2.Status.PR == nil || got2.Status.PR.Number != 1 || got2.Status.PR.Branch != got1.Status.PR.Branch {
		t.Fatalf("run 2 should update exact same branch and PR #1, got phase=%q pr=%+v err=%q", got2.Status.Phase, got2.Status.PR, got2.Status.Error)
	}

	ghState.mu.Lock()
	creates, updates := ghState.prCreates, ghState.prUpdates
	ghState.mu.Unlock()
	if creates != 1 || updates != 1 {
		t.Fatalf("expected 1 PR create and 1 in-place PR update (zero duplicates), got creates=%d updates=%d", creates, updates)
	}

	// Verify all SandboxClaims were cleaned up.
	claims, err := dynClient.Resource(sandbox.SandboxClaimGVR).Namespace("faber").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list sandboxclaims: %v", err)
	}
	if len(claims.Items) != 0 {
		t.Fatalf("expected 0 remaining SandboxClaims, found %d", len(claims.Items))
	}

	// Verify metrics (opened=1, updated=1, active_runs tier=1 == 0).
	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	if v := counterValue(mfs, "faber_prs_total", map[string]string{"policy": "ops-hygiene", "action": "opened", "verified": "true"}); v != 1 {
		t.Errorf("faber_prs_total(opened,verified=true) = %v, want 1", v)
	}
	if v := counterValue(mfs, "faber_prs_total", map[string]string{"policy": "ops-hygiene", "action": "updated", "verified": "true"}); v != 1 {
		t.Errorf("faber_prs_total(updated,verified=true) = %v, want 1", v)
	}
	if v := gaugeValue(mfs, "faber_active_runs", map[string]string{"policy": "ops-hygiene", "tier": "1"}); v != 0 {
		t.Errorf("faber_active_runs(tier=1) = %v, want 0", v)
	}
}

func TestTier1NegativeSecurityGatesBlockBeforeGitHubMutation(t *testing.T) {
	cases := []struct {
		name       string
		targetPath string
		content    string
		wantReason observability.DenialReason
	}{
		{
			name:       "talos forbidden path blocked",
			targetPath: fixtureTalosPath,
			content:    "version: v1alpha1\nmachine:\n  type: worker\n",
			wantReason: observability.DenialReasonDeniedPath,
		},
		{
			name:       "GPU pod memory shrink blocked",
			targetPath: fixtureGPUPath,
			content:    strings.Replace(fixtureGPUBefore, "memory: 2Gi", "memory: 512Mi", 1),
			wantReason: observability.DenialReasonGPUPodProtected,
		},
		{
			name:       "secret leak blocked",
			targetPath: fixtureSilencesPath,
			content:    fixtureSilencesAfter + "# leaked: ghp_1234567890abcdefghijklmnopQRSTUV\n",
			wantReason: observability.DenialReasonSecretDetected,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "neg.db")})
			if err != nil {
				t.Fatalf("OpenSQLite: %v", err)
			}
			t.Cleanup(func() {
				if closeErr := st.Close(); closeErr != nil {
					t.Errorf("close store: %v", closeErr)
				}
			})

			metrics := observability.NewMetrics()
			ghSrv, ghState := newMockGitHubServer(t, makeFixtureRepoTarGz(t))
			defer ghSrv.Close()

			llmSrv := makeScriptedLLMServer(t, []string{
				llmToolCallTurn(t, "n1", sandbox.ToolWriteFile, map[string]any{"path": tc.targetPath, "content": tc.content}),
				llmToolCallTurn(t, "n2", "submit_result", map[string]any{"action": "open_pr", "summary": "attempt prohibited edit"}),
			})
			defer llmSrv.Close()

			mockSB, err := sandboxtest.NewMockSandboxd(t.TempDir())
			if err != nil {
				t.Fatalf("NewMockSandboxd: %v", err)
			}
			defer mockSB.Close()

			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatalf("add corev1: %v", err)
			}
			if err := faberv1beta1.AddToScheme(scheme); err != nil {
				t.Fatalf("add faber v1beta1: %v", err)
			}

			llmConn, repo, pb, auto, tp := buildTier1Fixtures(llmSrv.URL, ghSrv.URL)
			run := &faberv1beta1.AutomationRun{
				ObjectMeta: metav1.ObjectMeta{Name: "neg-run", Namespace: "faber"},
				Spec: faberv1beta1.AutomationRunSpec{
					AutomationRef: faberv1beta1.LocalObjectRef{Name: "ops-hygiene"},
					TriggerSource: "manual",
					DedupeKey:     "neg-test",
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&faberv1beta1.AutomationRun{}, &faberv1beta1.Automation{}).
				WithObjects(
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
						Data:       map[string][]byte{"privateKey": generateTestGitHubAppPEM(t)},
					},
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
						Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
					},
					llmConn, repo, pb, auto, tp, run,
				).
				Build()

			dynClient := newDynamicWithSandboxReady("faber")
			rec := &controller.AutomationRunReconciler{
				Client:                      k8sClient,
				Scheme:                      scheme,
				DynamicClient:               dynClient,
				Store:                       st,
				Metrics:                     metrics,
				DiffEvaluator:               policy.NewEvaluator(metrics),
				SandboxEndpointResolver:     mockSB.EndpointResolver(),
				AllowPrivateToolsForTesting: true,
				Assembler: &gitopscontext.Assembler{
					K8sReader: k8sClient,
					Store:     st,
				},
			}

			if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "neg-run"}}); err != nil {
				t.Fatalf("reconcile negative run: %v", err)
			}

			var got faberv1beta1.AutomationRun
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "neg-run"}, &got); err != nil {
				t.Fatalf("get run: %v", err)
			}
			if got.Status.Phase != faberv1beta1.RunPhaseFailed {
				t.Fatalf("expected Failed phase on policy denial, got %q", got.Status.Phase)
			}
			if got.Status.PR != nil {
				t.Fatalf("PR status must remain nil on policy denial, got %+v", got.Status.PR)
			}

			ghState.mu.Lock()
			mutations := ghState.mutationCalls
			ghState.mu.Unlock()
			if mutations != 0 {
				t.Fatalf("expected ZERO GitHub mutation calls on denied diff, got %d", mutations)
			}

			mfs, err := metrics.Registry().Gather()
			if err != nil {
				t.Fatalf("gather metrics: %v", err)
			}
			if v := counterValue(mfs, "faber_policy_denials_total", map[string]string{"policy": "ops-hygiene", "reason": string(tc.wantReason)}); v != 1 {
				t.Fatalf("faber_policy_denials_total(reason=%s) = %v, want 1", tc.wantReason, v)
			}

			claims, err := dynClient.Resource(sandbox.SandboxClaimGVR).Namespace("faber").List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Fatalf("list claims: %v", err)
			}
			if len(claims.Items) != 0 {
				t.Fatalf("SandboxClaim must be deleted even on policy denial, found %d", len(claims.Items))
			}
		})
	}
}

func TestStage2ManifestsValidAndV1Beta1Only(t *testing.T) {
	files := []string{
		"../config/networkpolicy/sandbox-namespace-default-deny.yaml",
		"../config/networkpolicy/sandbox-template.yaml",
		"../config/networkpolicy/operator-networkpolicy.yaml",
		"../config/samples/home-ops-repository.yaml",
		"../config/samples/ops-hygiene-policy.yaml",
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if strings.Contains(f, "sandbox-template.yaml") {
			if strings.Contains(string(raw), "v1alpha1") {
				t.Fatalf("%s must not reference v1alpha1", f)
			}
			for _, req := range []string{
				"extensions.agents.x-k8s.io/v1beta1",
				"runtimeClassName: gvisor",
				"automountServiceAccountToken: false",
				"service: true",
				"egress: []",
				"memory: 256Mi",
				"memory: 1Gi",
				"k8s-1",
				"k8s-2",
				"replicas: 0",
			} {
				if !strings.Contains(string(raw), req) {
					t.Errorf("%s missing required readiness setting %q", f, req)
				}
			}
		}

		dec := yaml.NewDecoder(bytes.NewReader(raw))
		docCount := 0
		for {
			var doc map[string]any
			err := dec.Decode(&doc)
			if err != nil {
				break
			}
			if len(doc) > 0 {
				docCount++
			}
		}
		if docCount == 0 {
			t.Fatalf("%s produced 0 valid YAML documents", f)
		}
	}
}
