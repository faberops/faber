package sandbox_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	openshelltypes "github.com/ai-openshell/sdk-go/openshell/v1/types"

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

// TestOpenShellProviderLiveGateway exercises OpenShellProvider end to end against
// a real OpenShell gateway when OPENSHELL_LIVE_GATEWAY is set (for example
// https://127.0.0.1:17670 with mTLS certs in OPENSHELL_MTLS_DIR).
func TestOpenShellProviderLiveGateway(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("OPENSHELL_LIVE_GATEWAY"))
	if endpoint == "" {
		t.Skip("set OPENSHELL_LIVE_GATEWAY to run against a live OpenShell gateway")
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

	metrics := observability.NewMetrics()
	prov, err := sandbox.NewOpenShellProvider(sandbox.OpenShellConfig{
		GatewayAddress: endpoint,
		AuthToken:      os.Getenv("OPENSHELL_AUTH_TOKEN"),
		TLS:            tlsCfg,
		Workspace:      os.Getenv("OPENSHELL_WORKSPACE"),
		Image:          image,
		PolicyName:     "openshell-live-validation",
		Timeout:        60 * time.Second,
		ReadyTimeout:   120 * time.Second,
		Metrics:        metrics,
		RepoBundle: &sandbox.RepoBundle{
			DefaultBranch: "main",
			BaseCommitSHA: "deadbeef1234",
			Files: map[string][]byte{
				"kubernetes/app/deployment.yaml": []byte(strings.Join([]string{
					"apiVersion: apps/v1",
					"kind: Deployment",
					"metadata:",
					"  name: checkout-api",
					"  namespace: demo-app",
					"spec:",
					"  replicas: \"two\"",
					"  selector:",
					"    matchLabels:",
					"      app: checkout-api",
					"  template:",
					"    metadata:",
					"      labels:",
					"        app: checkout-api",
					"    spec:",
					"      containers:",
					"        - name: api",
					"          image: nginx:1.27-alpine",
					"",
				}, "\n")),
			},
			ReadOnlyContextFiles: map[string][]byte{
				"events.json": []byte(`{"reason":"InvalidManifest","field":"spec.replicas"}`),
			},
		},
	})
	if err != nil {
		t.Fatalf("NewOpenShellProvider: %v", err)
	}
	defer func() {
		if cerr := prov.Close(); cerr != nil {
			t.Errorf("prov.Close: %v", cerr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	rawSess, err := prov.Acquire(ctx, "live-openshell-1")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, ok := rawSess.(sandbox.Tier1Session)
	if !ok {
		t.Fatalf("expected sandbox.Tier1Session, got %T", rawSess)
	}
	closed := false
	defer func() {
		if !closed {
			if cerr := sess.Close(context.Background()); cerr != nil {
				t.Errorf("deferred sess.Close: %v", cerr)
			}
		}
	}()
	t.Logf("acquired live OpenShell sandbox: %s", sess.ClaimName())

	// Broken manifest must fail offline kubeconform before the fix.
	preVal, err := sess.RunValidation(ctx, []string{"kubeconform -strict -summary kubernetes/app/deployment.yaml"})
	if err != nil {
		t.Fatalf("pre-fix RunValidation error: %v", err)
	}
	if preVal.Passed {
		t.Fatalf("expected broken manifest to fail kubeconform, got passed with log:\n%s", preVal.Log)
	}
	t.Logf("pre-fix kubeconform rejected broken manifest as expected:\n%s", preVal.Log)

	// Wire tool executors by name.
	toolsByName := make(map[string]func(context.Context, json.RawMessage) (string, bool, error))
	for _, tool := range sess.Tools() {
		tl := tool
		toolsByName[tl.Definition().Name] = func(c context.Context, raw json.RawMessage) (string, bool, error) {
			out, e := tl.Execute(c, raw)
			return out.Content, out.IsError, e
		}
	}

	// Read-only .faber-context/ must reject writes.
	badCtxWrite, err := json.Marshal(map[string]string{
		"path":    ".faber-context/events.json",
		"content": "tampered",
	})
	if err != nil {
		t.Fatalf("marshal badCtxWrite: %v", err)
	}
	if _, isErr, err := toolsByName[sandbox.ToolWriteFile](ctx, badCtxWrite); err == nil && !isErr {
		t.Fatal("expected write to .faber-context/events.json to fail")
	}

	// Write the fixed Deployment manifest inside the OpenShell sandbox.
	fixedManifest := strings.Join([]string{
		"apiVersion: apps/v1",
		"kind: Deployment",
		"metadata:",
		"  name: checkout-api",
		"  namespace: demo-app",
		"spec:",
		"  replicas: 2",
		"  selector:",
		"    matchLabels:",
		"      app: checkout-api",
		"  template:",
		"    metadata:",
		"      labels:",
		"        app: checkout-api",
		"    spec:",
		"      containers:",
		"        - name: api",
		"          image: nginx:1.27-alpine",
		"",
	}, "\n")
	writePayload, err := json.Marshal(map[string]string{
		"path":    "kubernetes/app/deployment.yaml",
		"content": fixedManifest,
	})
	if err != nil {
		t.Fatalf("marshal writePayload: %v", err)
	}
	if out, isErr, err := toolsByName[sandbox.ToolWriteFile](ctx, writePayload); err != nil || isErr {
		t.Fatalf("sandbox_write_file failed: out=%q isErr=%v err=%v", out, isErr, err)
	}

	// Fixed manifest must pass offline kubeconform inside the OpenShell sandbox.
	postVal, err := sess.RunValidation(ctx, []string{"kubeconform -strict -summary kubernetes/app/deployment.yaml"})
	if err != nil || !postVal.Passed {
		t.Fatalf("post-fix RunValidation failed: passed=%v err=%v log=%s", postVal.Passed, err, postVal.Log)
	}
	t.Logf("post-fix kubeconform passed:\n%s", postVal.Log)

	// ExtractDiff must return only the manifest fix and exclude .faber-context/.
	diffRes, err := sess.ExtractDiff(ctx)
	if err != nil {
		t.Fatalf("ExtractDiff: %v", err)
	}
	if diffRes.ChangedFiles != 1 || len(diffRes.Additions) != 1 || diffRes.Additions[0].Path != "kubernetes/app/deployment.yaml" {
		t.Fatalf("unexpected diff: changedFiles=%d additions=%+v deletions=%+v", diffRes.ChangedFiles, diffRes.Additions, diffRes.Deletions)
	}
	if !strings.Contains(diffRes.UnifiedDiff, "+  replicas: 2") {
		t.Fatalf("expected unified diff to contain +  replicas: 2, got:\n%s", diffRes.UnifiedDiff)
	}
	t.Logf("extracted diff:\n%s", diffRes.UnifiedDiff)

	// Close must delete the OpenShell sandbox cleanly.
	if err := sess.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
}
