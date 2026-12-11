package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestInitTier0OfflineAndClusterProbe(t *testing.T) {
	ctx := context.Background()

	// 1. Tier 0 offline quickstart (zero Git forge required).
	tier0Dir := filepath.Join(t.TempDir(), "tier0")
	var out, errBuf bytes.Buffer
	if err := Run(ctx, []string{
		"init",
		"--tier0-only",
		"--offline",
		"--namespace", "faber",
		"--model-provider", "openai",
		"--out-dir", tier0Dir,
	}, Options{Stdout: &out, Stderr: &errBuf}); err != nil {
		t.Fatalf("init --tier0-only: %v", err)
	}
	for _, f := range []string{"connector-llm.yaml", "cert-and-secret-watch.yaml", "kustomization.yaml"} {
		if _, err := os.Stat(filepath.Join(tier0Dir, f)); err != nil {
			t.Fatalf("expected generated file %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(tier0Dir, "repository.yaml")); !os.IsNotExist(err) {
		t.Fatal("tier0-only init must not generate repository.yaml")
	}
	connBytes, err := os.ReadFile(filepath.Join(tier0Dir, "connector-llm.yaml"))
	if err != nil {
		t.Fatalf("read connector-llm.yaml: %v", err)
	}
	var llmConn faberv1beta1.Connector
	if err := sigsyaml.UnmarshalStrict(connBytes, &llmConn); err != nil {
		t.Fatalf("UnmarshalStrict connector-llm.yaml: %v\n%s", err, string(connBytes))
	}
	if llmConn.Spec.Type != faberv1beta1.ConnectorTypeLLM || !llmConn.Spec.Default {
		t.Fatalf("unexpected llm connector: %+v", llmConn.Spec)
	}
	if !strings.Contains(out.String(), "extraClusterRules:") {
		t.Fatalf("expected RBAC snippet in output:\n%s", out.String())
	}

	if strings.Contains(out.String(), "sandbox.enabled=true") || strings.Contains(out.String(), "agentSandbox.enabled=true") {
		t.Fatalf("Tier 0 must not enable a sandbox:\n%s", out.String())
	}

	// 2. Live cluster probe recommending Argo CD + cert-manager + observability Connectors.
	argoDir := filepath.Join(t.TempDir(), "argo")
	out.Reset()
	errBuf.Reset()
	probe := func(_ context.Context) (*ClusterCapabilities, error) {
		return &ClusterCapabilities{
			Reachable:          true,
			HasArgoCD:          true,
			HasCertManager:     true,
			PrometheusMCPURL:   "http://prometheus-mcp.ai.svc.cluster.local:8080/mcp",
			VictoriaLogsMCPURL: "http://victoria-logs-mcp.ai.svc.cluster.local:8081/mcp",
		}, nil
	}
	if err := Run(ctx, []string{
		"init",
		"--repo", "my-org/fleet-gitops",
		"--forge", "github",
		"--model-provider", "anthropic",
		"--out-dir", argoDir,
	}, Options{Stdout: &out, Stderr: &errBuf, ClusterProbe: probe}); err != nil {
		t.Fatalf("init with cluster probe: %v", err)
	}
	for _, f := range []string{"connector-llm.yaml", "connector-observability.yaml", "repository.yaml", "cert-and-secret-watch.yaml", "argocd-sync-fixer.yaml", "ops-hygiene.yaml", "kustomization.yaml"} {
		if _, err := os.Stat(filepath.Join(argoDir, f)); err != nil {
			t.Fatalf("expected generated file %s: %v", f, err)
		}
	}
	repoBytes, err := os.ReadFile(filepath.Join(argoDir, "repository.yaml"))
	if err != nil {
		t.Fatalf("read repository.yaml: %v", err)
	}
	var repoObj faberv1beta1.Repository
	if err := sigsyaml.UnmarshalStrict(repoBytes, &repoObj); err != nil {
		t.Fatalf("UnmarshalStrict repository.yaml: %v\n%s", err, string(repoBytes))
	}
	if repoObj.Spec.Forge.Provider != faberv1beta1.ForgeProviderGitHub || repoObj.Spec.Forge.TokenSecretRef == nil {
		t.Fatalf("expected GitHub tokenSecretRef quickstart config, got %+v", repoObj.Spec.Forge)
	}
	if !strings.Contains(out.String(), "--set rbac.argocdReadOnly=true") {
		t.Fatalf("expected Argo CD Helm flag in output:\n%s", out.String())
	}

	for _, want := range []string{"--set agentSandbox.enabled=true", "--set sandbox.enabled=true", "Automations that start suspended: argocd-sync-fixer", "set spec.suspended to false"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("init output missing %q:\n%s", want, out.String())
		}
	}

	// 3. Unreachable cluster gracefully falls back to offline defaults without failing.
	fallbackDir := filepath.Join(t.TempDir(), "fallback")
	out.Reset()
	errBuf.Reset()
	failProbe := func(_ context.Context) (*ClusterCapabilities, error) {
		return nil, errors.New("no kubeconfig")
	}
	if err := Run(ctx, []string{"init", "--repo", "org/repo", "--out-dir", fallbackDir}, Options{Stdout: &out, Stderr: &errBuf, ClusterProbe: failProbe}); err != nil {
		t.Fatalf("init fallback should succeed when probe fails: %v", err)
	}
	if !strings.Contains(errBuf.String(), "continuing with offline defaults") {
		t.Fatalf("expected offline fallback notice on stderr, got:\n%s", errBuf.String())
	}

	// 4. Amazon Bedrock model provider option generates valid Bedrock Connector YAML.
	bedrockDir := filepath.Join(t.TempDir(), "bedrock")
	out.Reset()
	errBuf.Reset()
	if err := Run(ctx, []string{
		"init",
		"--tier0-only",
		"--offline",
		"--namespace", "faber",
		"--model-provider", "bedrock",
		"--out-dir", bedrockDir,
	}, Options{Stdout: &out, Stderr: &errBuf}); err != nil {
		t.Fatalf("init --model-provider bedrock: %v", err)
	}
	bedrockBytes, err := os.ReadFile(filepath.Join(bedrockDir, "connector-llm.yaml"))
	if err != nil {
		t.Fatalf("read bedrock connector-llm.yaml: %v", err)
	}
	var bedrockConn faberv1beta1.Connector
	if err := sigsyaml.UnmarshalStrict(bedrockBytes, &bedrockConn); err != nil {
		t.Fatalf("UnmarshalStrict bedrock connector-llm.yaml: %v\n%s", err, string(bedrockBytes))
	}
	if bedrockConn.Spec.Config["protocol"] != "bedrock" || bedrockConn.Spec.Config["region"] == "" {
		t.Fatalf("unexpected bedrock connector config: %+v", bedrockConn.Spec)
	}
}

func TestInitReportsSuspendedAutomationsWithExistingSandbox(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	probe := func(context.Context) (*ClusterCapabilities, error) {
		return &ClusterCapabilities{Reachable: true, HasFlux: true, HasAgentSandbox: true}, nil
	}
	if err := Run(t.Context(), []string{"init", "--repo", "org/repo", "--out-dir", dir, "--json"},
		Options{Stdout: &out, Stderr: io.Discard, ClusterProbe: probe}); err != nil {
		t.Fatal(err)
	}
	var result InitResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(result.SuspendedAutomations, "flux-failure-fixer") {
		t.Errorf("missing suspended Flux Automation in %+v", result.SuspendedAutomations)
	}
	for _, name := range result.SuspendedAutomations {
		manifest, err := os.ReadFile(filepath.Join(dir, name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(manifest, []byte("\n  suspended: true\n")) {
			t.Errorf("init reported %s as suspended, but its manifest is not", name)
		}
	}
	if !strings.Contains(result.HelmCommand, "--set sandbox.enabled=true") || strings.Contains(result.HelmCommand, "--set agentSandbox.enabled=true") {
		t.Errorf("unexpected Helm command with an existing agent-sandbox controller: %s", result.HelmCommand)
	}
}
