package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func splitYAMLDocs(raw string) []string {
	parts := strings.Split(raw, "\n---\n")
	var out []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func TestPackListInspectAndRender(t *testing.T) {
	ctx := context.Background()

	// 1. faberctl pack list
	var out, errBuf bytes.Buffer
	if err := Run(ctx, []string{"pack", "list"}, Options{Stdout: &out, Stderr: &errBuf}); err != nil {
		t.Fatalf("pack list: %v", err)
	}
	for _, want := range []string{"cert-and-secret-watch", "flux-failure-fixer", "argocd-sync-fixer", "ops-hygiene", "renovate-cochange-fixer"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("pack list missing %q:\n%s", want, out.String())
		}
	}

	// 2. faberctl pack inspect cert-and-secret-watch --json
	out.Reset()
	errBuf.Reset()
	if err := Run(ctx, []string{"pack", "inspect", "cert-and-secret-watch", "--json"}, Options{Stdout: &out, Stderr: &errBuf}); err != nil {
		t.Fatalf("pack inspect: %v", err)
	}
	var inspected map[string]any
	if err := json.Unmarshal(out.Bytes(), &inspected); err != nil {
		t.Fatalf("unmarshal inspect json: %v", err)
	}
	if inspected["name"] != "cert-and-secret-watch" {
		t.Fatalf("unexpected inspect name: %v", inspected["name"])
	}

	// 3. faberctl pack render cert-and-secret-watch --schedule "0 8 * * *" --tz Europe/Warsaw
	out.Reset()
	errBuf.Reset()
	if err := Run(ctx, []string{"pack", "render", "cert-and-secret-watch", "--namespace", "ops", "--schedule", "0 8 * * *", "--tz", "Europe/Warsaw"}, Options{Stdout: &out, Stderr: &errBuf}); err != nil {
		t.Fatalf("pack render minimal: %v", err)
	}
	docs := splitYAMLDocs(out.String())
	if len(docs) != 2 {
		t.Fatalf("expected 2 YAML docs (Playbook + Automation), got %d:\n%s", len(docs), out.String())
	}
	var pb faberv1beta1.Playbook
	if err := sigsyaml.UnmarshalStrict([]byte(docs[0]), &pb); err != nil {
		t.Fatalf("UnmarshalStrict Playbook: %v\n%s", err, docs[0])
	}
	if pb.Namespace != "ops" || pb.Name != "cert-and-secret-watch" {
		t.Fatalf("unexpected Playbook: ns=%q name=%q", pb.Namespace, pb.Name)
	}
	if len(pb.Spec.Triggers) != 1 || pb.Spec.Triggers[0].Cron == nil || pb.Spec.Triggers[0].Cron.Schedule != "0 8 * * *" || pb.Spec.Triggers[0].Cron.TimeZone != "Europe/Warsaw" {
		t.Fatalf("unexpected cron override: %+v", pb.Spec.Triggers)
	}
	var auto faberv1beta1.Automation
	if err := sigsyaml.UnmarshalStrict([]byte(docs[1]), &auto); err != nil {
		t.Fatalf("UnmarshalStrict Automation: %v\n%s", err, docs[1])
	}
	if auto.Namespace != "ops" || auto.Spec.PlaybookRef == nil || auto.Spec.PlaybookRef.Name != "cert-and-secret-watch" {
		t.Fatalf("unexpected Automation: %+v", auto)
	}
	if !strings.Contains(errBuf.String(), "extraClusterRules:") {
		t.Fatalf("expected required Helm RBAC on stderr, got:\n%s", errBuf.String())
	}

	// 4. faberctl pack render flux-failure-fixer --repo home-ops --expanded
	out.Reset()
	errBuf.Reset()
	if err := Run(ctx, []string{"pack", "render", "flux-failure-fixer", "--repo", "home-ops", "--expanded"}, Options{Stdout: &out, Stderr: &errBuf}); err != nil {
		t.Fatalf("pack render expanded: %v", err)
	}
	docs = splitYAMLDocs(out.String())
	if len(docs) != 2 {
		t.Fatalf("expected 2 YAML docs, got %d:\n%s", len(docs), out.String())
	}
	var fluxPB faberv1beta1.Playbook
	if err := sigsyaml.UnmarshalStrict([]byte(docs[0]), &fluxPB); err != nil {
		t.Fatalf("UnmarshalStrict flux Playbook: %v\n%s", err, docs[0])
	}
	var fluxAuto faberv1beta1.Automation
	if err := sigsyaml.UnmarshalStrict([]byte(docs[1]), &fluxAuto); err != nil {
		t.Fatalf("UnmarshalStrict flux Automation: %v\n%s", err, docs[1])
	}
	if fluxPB.Spec.Prompt == "" || len(fluxAuto.Spec.RepositoryRefs) != 1 || fluxAuto.Spec.RepositoryRefs[0].Name != "home-ops" {
		t.Fatalf("unexpected flux render: promptLen=%d repos=%+v", len(fluxPB.Spec.Prompt), fluxAuto.Spec.RepositoryRefs)
	}
}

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
