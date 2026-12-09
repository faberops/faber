package test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	openshelltypes "github.com/ai-openshell/sdk-go/openshell/v1/types"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/runner"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	gitopscontext "github.com/faberops/faber/internal/operator/context"
	"github.com/faberops/faber/internal/operator/controller"
	"github.com/faberops/faber/internal/operator/policy"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const openShellKindDeploymentPath = "kubernetes/app/deployment.yaml"

const openShellKindDeploymentBefore = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout-api
  namespace: demo-app
spec:
  replicas: "two"
  selector:
    matchLabels:
      app: checkout-api
  template:
    metadata:
      labels:
        app: checkout-api
    spec:
      containers:
        - name: api
          image: nginx:1.27-alpine
`

const openShellKindDeploymentAfter = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: checkout-api
  namespace: demo-app
spec:
  replicas: 2
  selector:
    matchLabels:
      app: checkout-api
  template:
    metadata:
      labels:
        app: checkout-api
    spec:
      containers:
        - name: api
          image: nginx:1.27-alpine
`

// TestOpenShellKindEndToEnd runs a full Faber AutomationRun reconciliation
// against a real kind cluster while validating the fix inside a real OpenShell
// sandbox on a live OpenShell gateway.
//
// Opt-in via environment variables:
//   - OPENSHELL_LIVE_GATEWAY: gateway endpoint (for example https://127.0.0.1:17670)
//   - OPENSHELL_MTLS_DIR: directory containing ca.crt, tls.crt and tls.key
//   - KUBECONFIG: path to the kind cluster kubeconfig (defaults to ~/.kube/config)
//   - OPENSHELL_LIVE_IMAGE: optional validator image (defaults to ghcr.io/faberops/faber-sandbox:v2.4.9)
func TestOpenShellKindEndToEnd(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("OPENSHELL_LIVE_GATEWAY"))
	if endpoint == "" {
		t.Skip("set OPENSHELL_LIVE_GATEWAY and KUBECONFIG to run against a real kind cluster and live OpenShell gateway")
	}

	kubeconfig := strings.TrimSpace(os.Getenv("KUBECONFIG"))
	if kubeconfig == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("resolve home dir: %v", err)
		}
		kubeconfig = filepath.Join(home, ".kube", "config")
	}
	if _, err := os.Stat(kubeconfig); err != nil {
		t.Skipf("kubeconfig %q not available: %v", kubeconfig, err)
	}

	image := strings.TrimSpace(os.Getenv("OPENSHELL_LIVE_IMAGE"))
	if image == "" {
		image = "ghcr.io/faberops/faber-sandbox:v2.4.9"
	}

	var tlsCfg *openshelltypes.TLSConfig
	if mtlsDir := strings.TrimSpace(os.Getenv("OPENSHELL_MTLS_DIR")); mtlsDir != "" {
		tlsCfg = &openshelltypes.TLSConfig{
			CAFile:   filepath.Join(mtlsDir, "ca.crt"),
			CertFile: filepath.Join(mtlsDir, "tls.crt"),
			KeyFile:  filepath.Join(mtlsDir, "tls.key"),
		}
	}

	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatalf("load kubeconfig %q: %v", kubeconfig, err)
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme corev1: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme appsv1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme faberv1beta1: %v", err)
	}

	k8sClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("create kind k8s client: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// Ensure namespaces exist on the kind cluster.
	for _, ns := range []string{"faber", "demo-app"} {
		nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		if err := k8sClient.Create(ctx, nsObj); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("create namespace %s: %v", ns, err)
		}
	}

	archive := buildOpenShellRepoTarGz(t, map[string]string{
		openShellKindDeploymentPath: openShellKindDeploymentBefore,
	})
	ghSrv, ghState := newMockGitHubServer(t, archive)
	defer ghSrv.Close()

	llmSrv := makeScriptedLLMServer(t, []string{
		llmToolCallTurn(t, "call-1", sandbox.ToolReadFile, map[string]any{
			"path": openShellKindDeploymentPath,
		}),
		llmToolCallTurn(t, "call-2", sandbox.ToolWriteFile, map[string]any{
			"path":    openShellKindDeploymentPath,
			"content": openShellKindDeploymentAfter,
		}),
		llmToolCallTurn(t, "call-3", "submit_result", map[string]any{
			"action":     "open_pr",
			"prTitle":    "fix(demo-app): set checkout-api replicas to integer 2",
			"summary":    "Replaced invalid string spec.replicas with integer 2 and validated offline with kubeconform inside an OpenShell sandbox.",
			"rootCause":  "spec.replicas was quoted as string \"two\" instead of an integer",
			"targetPath": openShellKindDeploymentPath,
		}),
	})
	defer llmSrv.Close()

	applyObject := func(obj client.Object) {
		t.Helper()
		if err := k8sClient.Create(ctx, obj); err != nil {
			if apierrors.IsAlreadyExists(err) {
				if delErr := k8sClient.Delete(ctx, obj); delErr != nil {
					t.Fatalf("delete existing %T %s/%s: %v", obj, obj.GetNamespace(), obj.GetName(), delErr)
				}
				if err := k8sClient.Create(ctx, obj); err != nil {
					t.Fatalf("recreate %T %s/%s: %v", obj, obj.GetNamespace(), obj.GetName(), err)
				}
				return
			}
			t.Fatalf("create %T %s/%s: %v", obj, obj.GetNamespace(), obj.GetName(), err)
		}
	}

	applyObject(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-gh-app", Namespace: "faber"},
		Data:       map[string][]byte{"privateKey": generateTestGitHubAppPEM(t)},
	})
	applyObject(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "faber-litellm", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("litellm-virtual-key")},
	})

	llmConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         faberv1beta1.ConnectorTypeLLM,
			Default:      true,
			URL:          llmSrv.URL,
			Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
			SecretRef:    &faberv1beta1.SecretKeyRef{Name: "faber-litellm", Key: "apiKey"},
			Config: map[string]string{
				"protocol": "openai",
				"model":    "demo-model",
			},
		},
	}
	applyObject(llmConn)

	repo := &faberv1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-gitops", Namespace: "faber"},
		Spec: faberv1beta1.RepositorySpec{
			Kind: faberv1beta1.RepositoryKindGitOps,
			URL:  "https://github.com/janpuc/home-ops",
			Forge: faberv1beta1.ForgeConfig{
				Provider:      faberv1beta1.ForgeProviderGitHub,
				BaseURL:       ghSrv.URL,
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
			Validator: &faberv1beta1.RepositoryValidator{
				Mode: faberv1beta1.ValidatorModeImage,
				SandboxTemplateRef: &faberv1beta1.ObjectRef{
					Name:      "openshell-validator",
					Namespace: "faber",
				},
				Command: []string{
					"kubeconform -strict -summary " + openShellKindDeploymentPath,
				},
				Timeout: &metav1.Duration{Duration: 60 * time.Second},
			},
			Guardrails: faberv1beta1.RepositoryGuardrails{
				AllowPaths:        []string{"kubernetes/**"},
				MaxChangedFiles:   5,
				MaxChangedLines:   100,
				SecretScan:        boolPtr(true),
				RequireValidation: boolPtr(true),
			},
		},
	}
	applyObject(repo)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-deployment-manifest", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Version: "2.0.0",
			Prompt:  "Fix the invalid Deployment manifest and validate offline with kubeconform.",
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
					"targetPath": {"type": "string"}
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
	}
	applyObject(pb)
	pb.Status.VerificationState = faberv1beta1.PlaybookVerificationVerifiedLocal
	if err := k8sClient.Status().Update(ctx, pb); err != nil {
		t.Fatalf("update Playbook status: %v", err)
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-deployment-manifest", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelAuto,
		},
	}
	applyObject(auto)
	auto.Status.Trust = []faberv1beta1.ActionTrustStatus{
		{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto},
	}
	if err := k8sClient.Status().Update(ctx, auto); err != nil {
		t.Fatalf("update Automation status: %v", err)
	}

	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default-trust", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAuto,
		},
	}
	applyObject(tp)

	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "openshell-kind-run-1", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			TriggerSource: "manual",
			DedupeKey:     "demo-app/checkout-api",
			Input:         &apiextensionsv1.JSON{Raw: []byte(`{"path":"` + openShellKindDeploymentPath + `"}`)},
		},
	}
	applyObject(run)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "openshell-kind.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("store Close: %v", cerr)
		}
	}()

	metrics := observability.NewMetrics()
	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	var openShellProviders []*sandbox.OpenShellProvider
	defer func() {
		for _, p := range openShellProviders {
			if cerr := p.Close(); cerr != nil {
				t.Errorf("openshell provider Close: %v", cerr)
			}
		}
	}()

	rec := &controller.AutomationRunReconciler{
		Client:                      k8sClient,
		Scheme:                      scheme,
		Store:                       st,
		Metrics:                     metrics,
		CEL:                         celEval,
		DiffEvaluator:               policy.NewEvaluator(metrics),
		AllowPrivateToolsForTesting: true,
		Assembler: &gitopscontext.Assembler{
			K8sReader: k8sClient,
			Store:     st,
		},
		SandboxFactory: func(_ context.Context, req controller.SandboxBuildRequest) (runner.SandboxProvider, error) {
			prov, err := sandbox.NewOpenShellProvider(sandbox.OpenShellConfig{
				GatewayAddress: endpoint,
				AuthToken:      os.Getenv("OPENSHELL_AUTH_TOKEN"),
				TLS:            tlsCfg,
				Workspace:      os.Getenv("OPENSHELL_WORKSPACE"),
				Image:          image,
				PolicyName:     req.Automation.Name,
				Timeout:        req.Timeout,
				ReadyTimeout:   120 * time.Second,
				RepoBundle:     req.RepoBundle,
				Metrics:        metrics,
				OnExec:         req.OnExec,
			})
			if err != nil {
				return nil, err
			}
			openShellProviders = append(openShellProviders, prov)
			return prov, nil
		},
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: run.Name}, &got); err != nil {
		t.Fatalf("get AutomationRun from kind: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSucceeded {
		t.Fatalf("AutomationRun phase=%q err=%q", got.Status.Phase, got.Status.Error)
	}
	if got.Status.PR == nil || got.Status.PR.Number != 1 || !got.Status.PR.Verified {
		t.Fatalf("unexpected AutomationRun PR status: %+v", got.Status.PR)
	}
	t.Logf("kind AutomationRun %s/%s: phase=%s pr=#%d branch=%s verified=%v",
		got.Namespace, got.Name, got.Status.Phase, got.Status.PR.Number, got.Status.PR.Branch, got.Status.PR.Verified)

	ghState.mu.Lock()
	prCreates := ghState.prCreates
	ghState.mu.Unlock()
	if prCreates != 1 {
		t.Fatalf("expected 1 PR created on mock forge, got %d", prCreates)
	}

	arts, err := st.ListArtifacts(ctx, got.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	var hasDiff, hasVal bool
	for _, a := range arts {
		art, err := st.GetArtifact(ctx, a.ID)
		if err != nil {
			t.Fatalf("GetArtifact(%s): %v", a.ID, err)
		}
		switch a.Kind {
		case store.ArtifactKindGitDiff:
			hasDiff = true
			t.Logf("git_diff artifact:\n%s", string(art.Body))
		case store.ArtifactKindValidationLog:
			hasVal = true
			t.Logf("validation_log artifact:\n%s", string(art.Body))
		}
	}
	if !hasDiff || !hasVal {
		t.Fatalf("expected both git_diff and validation_log artifacts, got hasDiff=%v hasVal=%v", hasDiff, hasVal)
	}
}

func buildOpenShellRepoTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for rel, content := range files {
		data := []byte(content)
		hdr := &tar.Header{
			Name: "repo-main/" + strings.TrimLeft(rel, "/"),
			Mode: 0o644,
			Size: int64(len(data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader %s: %v", rel, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("tar Write %s: %v", rel, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}
