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

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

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
	var pol faberv1alpha1.MaintenancePolicy
	if err := sigsyaml.UnmarshalStrict(out.Bytes(), &pol); err != nil {
		t.Fatalf("UnmarshalStrict minimal render: %v\n%s", err, out.String())
	}
	if pol.Namespace != "ops" || pol.Spec.Preset != faberv1alpha1.PolicyPresetCertAndSecretWatch {
		t.Fatalf("unexpected minimal policy: ns=%q preset=%q", pol.Namespace, pol.Spec.Preset)
	}
	if len(pol.Spec.Triggers) != 1 || pol.Spec.Triggers[0].Cron == nil || pol.Spec.Triggers[0].Cron.Schedule != "0 8 * * *" || pol.Spec.Triggers[0].Cron.TimeZone != "Europe/Warsaw" {
		t.Fatalf("unexpected cron override: %+v", pol.Spec.Triggers)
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
	var expanded faberv1alpha1.MaintenancePolicy
	if err := sigsyaml.UnmarshalStrict(out.Bytes(), &expanded); err != nil {
		t.Fatalf("UnmarshalStrict expanded render: %v\n%s", err, out.String())
	}
	if expanded.Spec.Preset != "" || expanded.Spec.SystemPrompt == "" || expanded.Spec.RepositoryRef.Name != "home-ops" {
		t.Fatalf("unexpected expanded policy: preset=%q repo=%q promptLen=%d", expanded.Spec.Preset, expanded.Spec.RepositoryRef.Name, len(expanded.Spec.SystemPrompt))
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
	for _, f := range []string{"modelprofile.yaml", "cert-and-secret-watch.yaml", "kustomization.yaml"} {
		if _, err := os.Stat(filepath.Join(tier0Dir, f)); err != nil {
			t.Fatalf("expected generated file %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(tier0Dir, "gitopsrepository.yaml")); !os.IsNotExist(err) {
		t.Fatal("tier0-only init must not generate gitopsrepository.yaml")
	}
	if !strings.Contains(out.String(), "extraClusterRules:") {
		t.Fatalf("expected RBAC snippet in output:\n%s", out.String())
	}

	// 2. Live cluster probe recommending Argo CD + cert-manager + ToolProfile.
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
	for _, f := range []string{"modelprofile.yaml", "toolprofile.yaml", "gitopsrepository.yaml", "cert-and-secret-watch.yaml", "argocd-sync-fixer.yaml", "ops-hygiene.yaml", "kustomization.yaml"} {
		if _, err := os.Stat(filepath.Join(argoDir, f)); err != nil {
			t.Fatalf("expected generated file %s: %v", f, err)
		}
	}
	repoBytes, err := os.ReadFile(filepath.Join(argoDir, "gitopsrepository.yaml"))
	if err != nil {
		t.Fatalf("read gitopsrepository.yaml: %v", err)
	}
	var repoObj faberv1alpha1.GitOpsRepository
	if err := sigsyaml.UnmarshalStrict(repoBytes, &repoObj); err != nil {
		t.Fatalf("UnmarshalStrict gitopsrepository.yaml: %v\n%s", err, string(repoBytes))
	}
	if repoObj.Spec.Forge == nil || repoObj.Spec.Forge.Provider != faberv1alpha1.ForgeProviderGitHub || repoObj.Spec.Forge.TokenSecretRef == nil {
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
}
