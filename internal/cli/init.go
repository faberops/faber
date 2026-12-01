package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/presets"
)

// ClusterCapabilities records CRDs and observability services detected in the
// target Kubernetes cluster during faberctl init.
type ClusterCapabilities struct {
	Reachable          bool   `json:"reachable"`
	HasFlux            bool   `json:"hasFlux"`
	HasArgoCD          bool   `json:"hasArgoCD"`
	HasCertManager     bool   `json:"hasCertManager"`
	HasExternalSecrets bool   `json:"hasExternalSecrets"`
	PrometheusMCPURL   string `json:"prometheusMcpUrl,omitempty"`
	VictoriaLogsMCPURL string `json:"victoriaLogsMcpUrl,omitempty"`
}

// InitResult summarizes generated GitOps onboarding manifests and Helm install hints.
type InitResult struct {
	OutDir             string                       `json:"outDir"`
	Namespace          string                       `json:"namespace"`
	Tier0Only          bool                         `json:"tier0Only"`
	Offline            bool                         `json:"offline"`
	Capabilities       *ClusterCapabilities         `json:"capabilities,omitempty"`
	RecommendedPresets []faberv1alpha1.PolicyPreset `json:"recommendedPresets"`
	Files              []string                     `json:"files"`
	HelmCommand        string                       `json:"helmCommand"`
	HelmRBACValues     string                       `json:"helmRbacValues,omitempty"`
}

func runInit(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl init", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		repoSpec      string
		forgeProvider string
		tier0Only     bool
		outDir        string
		namespace     string
		modelProvider string
		offline       bool
	)
	fs.StringVar(&repoSpec, "repo", "", "Git repository coordinates in owner/repo format (for example my-org/cluster-gitops)")
	fs.StringVar(&forgeProvider, "forge", "github", "Git forge provider (github, gitlab, gitea, forgejo)")
	fs.BoolVar(&tier0Only, "tier0-only", false, "Generate Tier 0 read-only manifests with zero Git forge or sandbox requirements")
	fs.StringVar(&outDir, "out-dir", "./faber-gitops", "Output directory for generated GitOps manifests")
	fs.StringVar(&namespace, "namespace", "faber", "Target Kubernetes namespace")
	fs.StringVar(&modelProvider, "model-provider", "openai", "LLM API provider (openai, anthropic, custom)")
	fs.BoolVar(&offline, "offline", false, "Skip live Kubernetes cluster probing and use flags only")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("init accepts no positional arguments, got %q", fs.Arg(0))
	}

	ns := strings.TrimSpace(namespace)
	if ns == "" {
		ns = "faber"
	}
	dir := strings.TrimSpace(outDir)
	if dir == "" {
		dir = "./faber-gitops"
	}

	forgeProv := faberv1alpha1.ForgeProvider(strings.ToLower(strings.TrimSpace(forgeProvider)))
	if !forgeProv.IsValid() {
		return fmt.Errorf("unsupported --forge %q (expected github, gitlab, gitea, or forgejo)", forgeProvider)
	}

	modelProv := strings.ToLower(strings.TrimSpace(modelProvider))
	switch modelProv {
	case "openai", "anthropic", "custom":
	default:
		return fmt.Errorf("unsupported --model-provider %q (expected openai, anthropic, or custom)", modelProvider)
	}

	var repoOwner, repoName, repoResourceName string
	if trimmed := strings.Trim(strings.TrimSpace(repoSpec), "/"); trimmed != "" {
		idx := strings.LastIndex(trimmed, "/")
		if idx <= 0 || idx == len(trimmed)-1 {
			return fmt.Errorf("invalid --repo %q (expected owner/repo format)", repoSpec)
		}
		repoOwner = trimmed[:idx]
		repoName = trimmed[idx+1:]
		repoResourceName = sanitizeK8sName(repoName)
	}

	var caps *ClusterCapabilities
	if !offline {
		probeFn := opts.ClusterProbe
		if probeFn == nil {
			probeFn = probeClusterCapabilities
		}
		probed, probeErr := probeFn(ctx)
		if probeErr != nil {
			writeUsage(opts.Stderr, fmt.Sprintf("Note: cluster probe unavailable (%v), continuing with offline defaults.\n", probeErr))
		} else {
			caps = probed
		}
	}

	recommended := selectRecommendedPresets(caps, tier0Only, repoResourceName != "")
	hasRepo := !tier0Only && repoResourceName != ""

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create output directory %q: %w", dir, err)
	}

	var writtenFiles []string
	writeManifest := func(filename, content string) error {
		full := filepath.Join(dir, filename)
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			return fmt.Errorf("write %s: %w", full, err)
		}
		writtenFiles = append(writtenFiles, filename)
		return nil
	}

	if err := writeManifest("modelprofile.yaml", renderModelProfileYAML(ns, modelProv)); err != nil {
		return err
	}

	toolProfileName := ""
	if caps != nil && (caps.PrometheusMCPURL != "" || caps.VictoriaLogsMCPURL != "") {
		toolProfileName = "observability-readonly"
		if err := writeManifest("toolprofile.yaml", renderToolProfileYAML(ns, toolProfileName, caps)); err != nil {
			return err
		}
	}

	if hasRepo {
		if err := writeManifest("gitopsrepository.yaml", renderGitOpsRepositoryYAML(ns, repoResourceName, forgeProv, repoOwner, repoName, toolProfileName)); err != nil {
			return err
		}
	}

	var selectedPresetObjs []presets.Preset
	for _, pname := range recommended {
		p, ok := presets.Get(pname)
		if !ok {
			continue
		}
		selectedPresetObjs = append(selectedPresetObjs, p)

		renderOpts := presets.RenderOptions{
			Namespace: ns,
		}
		if hasRepo {
			renderOpts.Repo = repoResourceName
		} else {
			renderOpts.ModelProfile = "default-model"
		}
		if p.Tier == 1 {
			suspended := true
			renderOpts.Suspended = &suspended
		}
		rendered, err := presets.RenderYAML(p.Name, renderOpts)
		if err != nil {
			return err
		}
		if err := writeManifest(string(p.Name)+".yaml", rendered); err != nil {
			return err
		}
	}

	if err := writeManifest("kustomization.yaml", renderKustomizationYAML(writtenFiles)); err != nil {
		return err
	}

	mergedRBAC := presets.MergeRBACRules(selectedPresetObjs)
	rbacSnippet := presets.RenderHelmRBACValues(mergedRBAC)
	helmCmd := buildHelmInstallCommand(ns, tier0Only, caps, recommended)

	result := InitResult{
		OutDir:             dir,
		Namespace:          ns,
		Tier0Only:          tier0Only,
		Offline:            offline,
		Capabilities:       caps,
		RecommendedPresets: recommended,
		Files:              writtenFiles,
		HelmCommand:        helmCmd,
		HelmRBACValues:     rbacSnippet,
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, result)
	}

	return formatInitResult(opts.Stdout, result, modelProv, forgeProv, hasRepo)
}

func probeClusterCapabilities(ctx context.Context) (*ClusterCapabilities, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	clientCfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
	restCfg, err := clientCfg.ClientConfig()
	if err != nil {
		return nil, err
	}
	restCfg.Timeout = 5 * time.Second

	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	groups, err := cs.Discovery().ServerGroups()
	if err != nil {
		return nil, err
	}

	caps := &ClusterCapabilities{Reachable: true}
	for _, g := range groups.Groups {
		switch g.Name {
		case "kustomize.toolkit.fluxcd.io", "helm.toolkit.fluxcd.io":
			caps.HasFlux = true
		case "argoproj.io":
			caps.HasArgoCD = true
		case "cert-manager.io":
			caps.HasCertManager = true
		case "external-secrets.io":
			caps.HasExternalSecrets = true
		}
	}

	// Best-effort service discovery for MCP observability endpoints.
	if svcs, svcErr := cs.CoreV1().Services(metav1.NamespaceAll).List(probeCtx, metav1.ListOptions{}); svcErr == nil {
		for i := range svcs.Items {
			svc := &svcs.Items[i]
			lower := strings.ToLower(svc.Name)
			port := int32(8080)
			if len(svc.Spec.Ports) > 0 && svc.Spec.Ports[0].Port > 0 {
				port = svc.Spec.Ports[0].Port
			}
			if caps.PrometheusMCPURL == "" && strings.Contains(lower, "prometheus") && strings.Contains(lower, "mcp") {
				caps.PrometheusMCPURL = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/mcp", svc.Name, svc.Namespace, port)
			}
			if caps.VictoriaLogsMCPURL == "" && strings.Contains(lower, "victoria-logs") && strings.Contains(lower, "mcp") {
				caps.VictoriaLogsMCPURL = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/mcp", svc.Name, svc.Namespace, port)
			}
		}
	}

	return caps, nil
}

func selectRecommendedPresets(caps *ClusterCapabilities, tier0Only, hasRepo bool) []faberv1alpha1.PolicyPreset {
	if tier0Only || !hasRepo {
		return []faberv1alpha1.PolicyPreset{faberv1alpha1.PolicyPresetCertAndSecretWatch}
	}

	var out []faberv1alpha1.PolicyPreset
	if caps != nil && caps.Reachable {
		if caps.HasCertManager || caps.HasExternalSecrets {
			out = append(out, faberv1alpha1.PolicyPresetCertAndSecretWatch)
		}
		if caps.HasFlux {
			out = append(out, faberv1alpha1.PolicyPresetFluxFailureFixer)
		}
		if caps.HasArgoCD {
			out = append(out, faberv1alpha1.PolicyPresetArgoCDSyncFixer)
		}
		out = append(out, faberv1alpha1.PolicyPresetOpsHygiene)
		if len(out) == 0 {
			out = append(out, faberv1alpha1.PolicyPresetCertAndSecretWatch, faberv1alpha1.PolicyPresetOpsHygiene)
		}
		return out
	}

	return []faberv1alpha1.PolicyPreset{
		faberv1alpha1.PolicyPresetCertAndSecretWatch,
		faberv1alpha1.PolicyPresetFluxFailureFixer,
		faberv1alpha1.PolicyPresetOpsHygiene,
	}
}

func renderModelProfileYAML(namespace, provider string) string {
	var baseURL, protocol, primary string
	switch provider {
	case "anthropic":
		baseURL = "https://api.anthropic.com/v1"
		protocol = "anthropic"
		primary = "claude-sonnet-4-5"
	case "custom":
		baseURL = "http://litellm.ai.svc.cluster.local:4000/v1"
		protocol = "openai"
		primary = "deepseek-chat"
	default:
		baseURL = "https://api.openai.com/v1"
		protocol = "openai"
		primary = "gpt-5-mini"
	}

	return fmt.Sprintf(`apiVersion: faberops.dev/v1alpha1
kind: ModelProfile
metadata:
  name: default-model
  namespace: %s
spec:
  endpoint:
    baseUrl: %s
    protocol: %s
    apiKeySecretRef:
      name: faber-llm
      key: apiKey
  primary: %s
  defaultLimits:
    maxSteps: 20
    maxCostUsd: "0.20"
    timeout: 5m
    toolOutputBytes: 16384
`, namespace, baseURL, protocol, primary)
}

func renderToolProfileYAML(namespace, name string, caps *ClusterCapabilities) string {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: faberops.dev/v1alpha1
kind: ToolProfile
metadata:
  name: %s
  namespace: %s
spec:
  mcp:
`, name, namespace)
	if caps.PrometheusMCPURL != "" {
		fmt.Fprintf(&b, "    - name: prometheus\n      url: %s\n", caps.PrometheusMCPURL)
	}
	if caps.VictoriaLogsMCPURL != "" {
		fmt.Fprintf(&b, "    - name: victoria-logs\n      url: %s\n", caps.VictoriaLogsMCPURL)
	}
	return b.String()
}

func renderGitOpsRepositoryYAML(namespace, name string, provider faberv1alpha1.ForgeProvider, owner, repo, toolProfileName string) string {
	secretName := fmt.Sprintf("faber-%s-token", provider)
	var b strings.Builder
	if provider == faberv1alpha1.ForgeProviderGitHub {
		b.WriteString("# Quickstart mode uses a fine-grained PAT in spec.forge.tokenSecretRef.\n")
		b.WriteString("# For production Verified GraphQL commits, upgrade to a GitHub App under spec.github.\n")
	}
	fmt.Fprintf(&b, `apiVersion: faberops.dev/v1alpha1
kind: GitOpsRepository
metadata:
  name: %s
  namespace: %s
spec:
  defaultModelProfileRef:
    name: default-model
`, name, namespace)
	if toolProfileName != "" {
		fmt.Fprintf(&b, "  defaultToolProfileRefs:\n    - name: %s\n", toolProfileName)
	}
	fmt.Fprintf(&b, "  forge:\n    provider: %s\n", provider)
	if provider == faberv1alpha1.ForgeProviderGitea || provider == faberv1alpha1.ForgeProviderForgejo {
		b.WriteString("    baseUrl: https://git.example.com\n")
	}
	fmt.Fprintf(&b, `    owner: %s
    repo: %s
    defaultBranch: main
    branchPrefix: agent/
    tokenSecretRef:
      name: %s
      key: token
  validation:
    sandboxTemplateRef:
      name: faber-validator
      namespace: %s
    validationProfiles:
      - kubeconform
  guardrails:
    maxChangedFiles: 10
    maxChangedLines: 250
`, owner, repo, secretName, namespace)
	return b.String()
}

func renderKustomizationYAML(resources []string) string {
	var b strings.Builder
	b.WriteString("apiVersion: kustomize.config.k8s.io/v1beta1\n")
	b.WriteString("kind: Kustomization\n")
	b.WriteString("resources:\n")
	for _, r := range resources {
		fmt.Fprintf(&b, "  - %s\n", r)
	}
	return b.String()
}

func buildHelmInstallCommand(namespace string, tier0Only bool, caps *ClusterCapabilities, recommended []faberv1alpha1.PolicyPreset) string {
	lines := []string{
		"helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \\",
		fmt.Sprintf("  --namespace %s \\", namespace),
		"  --create-namespace",
	}
	hasArgo := (caps != nil && caps.HasArgoCD)
	for _, p := range recommended {
		if p == faberv1alpha1.PolicyPresetArgoCDSyncFixer {
			hasArgo = true
		}
	}
	if hasArgo {
		lines[len(lines)-1] += " \\"
		lines = append(lines, "  --set rbac.argocdReadOnly=true")
	}
	if !tier0Only {
		lines[len(lines)-1] += " \\"
		lines = append(lines, "  --set sandbox.enabled=true")
	}
	return strings.Join(lines, "\n")
}

func formatInitResult(w io.Writer, res InitResult, modelProv string, forgeProv faberv1alpha1.ForgeProvider, hasRepo bool) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Generated faber GitOps manifests in %s (namespace %s)\n", res.OutDir, res.Namespace)
	if res.Capabilities != nil && res.Capabilities.Reachable {
		var detected []string
		if res.Capabilities.HasFlux {
			detected = append(detected, "Flux")
		}
		if res.Capabilities.HasArgoCD {
			detected = append(detected, "Argo CD")
		}
		if res.Capabilities.HasCertManager {
			detected = append(detected, "cert-manager")
		}
		if res.Capabilities.HasExternalSecrets {
			detected = append(detected, "ExternalSecrets")
		}
		if res.Capabilities.PrometheusMCPURL != "" {
			detected = append(detected, "prometheus-mcp")
		}
		if res.Capabilities.VictoriaLogsMCPURL != "" {
			detected = append(detected, "victoria-logs-mcp")
		}
		if len(detected) > 0 {
			fmt.Fprintf(&b, "Detected cluster stack: %s\n", strings.Join(detected, ", "))
		}
	} else {
		b.WriteString("Mode: offline defaults\n")
	}

	b.WriteString("\nFiles written:\n")
	for _, f := range res.Files {
		fmt.Fprintf(&b, "  - %s\n", filepath.Join(res.OutDir, f))
	}

	b.WriteString("\nNext steps:\n")
	fmt.Fprintf(&b, "1. Create the LLM API key Secret (%s):\n", modelProv)
	fmt.Fprintf(&b, "   kubectl -n %s create secret generic faber-llm --from-literal=apiKey=<YOUR_API_KEY>\n", res.Namespace)
	if hasRepo {
		fmt.Fprintf(&b, "2. Create the %s API token Secret:\n", forgeProv.DisplayName())
		fmt.Fprintf(&b, "   kubectl -n %s create secret generic faber-%s-token --from-literal=token=<YOUR_TOKEN>\n", res.Namespace, forgeProv)
	}
	b.WriteString("\nHelm install command:\n")
	b.WriteString(res.HelmCommand)
	b.WriteString("\n")
	if res.HelmRBACValues != "" {
		b.WriteString("\nExtra Helm values for recommended presets (pass with -f values-rbac.yaml):\n")
		b.WriteString(res.HelmRBACValues)
	}
	fmt.Fprintf(&b, "\nApply generated manifests:\n   kubectl apply -k %s\n", res.OutDir)
	_, err := io.WriteString(w, b.String())
	return err
}

func sanitizeK8sName(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "cluster-gitops"
	}
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}
