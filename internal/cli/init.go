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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/catalog"
)

// ClusterCapabilities records CRDs and observability services detected in the
// target Kubernetes cluster during faberctl init.
type ClusterCapabilities struct {
	Reachable          bool   `json:"reachable"`
	HasFlux            bool   `json:"hasFlux"`
	HasArgoCD          bool   `json:"hasArgoCD"`
	HasAgentSandbox    bool   `json:"hasAgentSandbox"`
	HasCertManager     bool   `json:"hasCertManager"`
	HasExternalSecrets bool   `json:"hasExternalSecrets"`
	PrometheusMCPURL   string `json:"prometheusMcpUrl,omitempty"`
	VictoriaLogsMCPURL string `json:"victoriaLogsMcpUrl,omitempty"`
}

// InitResult summarizes generated GitOps onboarding manifests and Helm install hints.
type InitResult struct {
	OutDir               string               `json:"outDir"`
	Namespace            string               `json:"namespace"`
	Tier0Only            bool                 `json:"tier0Only"`
	Offline              bool                 `json:"offline"`
	Capabilities         *ClusterCapabilities `json:"capabilities,omitempty"`
	RecommendedRecipes   []string             `json:"recommendedRecipes"`
	SuspendedAutomations []string             `json:"suspendedAutomations,omitempty"`
	Files                []string             `json:"files"`
	HelmCommand          string               `json:"helmCommand"`
	HelmRBACValues       string               `json:"helmRbacValues,omitempty"`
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
	fs.StringVar(&modelProvider, "model-provider", "openai", "LLM API provider (openai, anthropic, bedrock, custom)")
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

	forgeProv := faberv1beta1.ForgeProvider(strings.ToLower(strings.TrimSpace(forgeProvider)))
	if !forgeProv.IsValid() {
		return fmt.Errorf("unsupported --forge %q (expected github, gitlab, gitea, or forgejo)", forgeProvider)
	}

	modelProv := strings.ToLower(strings.TrimSpace(modelProvider))
	switch modelProv {
	case "openai", "anthropic", "bedrock", "custom":
	default:
		return fmt.Errorf("unsupported --model-provider %q (expected openai, anthropic, bedrock, or custom)", modelProvider)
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

	recommended := selectRecommendedRecipes(caps, tier0Only, repoResourceName != "")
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

	if err := writeManifest("connector-llm.yaml", renderLLMConnectorYAML(ns, modelProv)); err != nil {
		return err
	}

	if caps != nil && (caps.PrometheusMCPURL != "" || caps.VictoriaLogsMCPURL != "") {
		if err := writeManifest("connector-observability.yaml", renderObservabilityConnectorsYAML(ns, caps)); err != nil {
			return err
		}
	}

	if hasRepo {
		if err := writeManifest("repository.yaml", renderRepositoryYAML(ns, repoResourceName, forgeProv, repoOwner, repoName)); err != nil {
			return err
		}
	}

	snap := catalog.EmbeddedCoreCatalog()
	var mergedRBAC catalog.PackRequiredRBAC
	var suspendedAutomations []string
	for _, recipeName := range recommended {
		bundle, ok := snap.Get("playbooks/" + recipeName)
		if !ok {
			continue
		}
		effRBAC := bundle.Pack.EffectiveRequiredRBAC()
		mergedRBAC.Read = append(mergedRBAC.Read, effRBAC.Read...)
		mergedRBAC.Write = append(mergedRBAC.Write, effRBAC.Write...)

		isReadOnly := bundle.Pack.DefaultTrustMode() == catalog.TrustModeObserve
		params := map[string]string{
			"name":      recipeName,
			"namespace": ns,
		}
		if hasRepo && !isReadOnly {
			params["repositoryRef"] = repoResourceName
		}
		if isReadOnly {
			params["modelConnector"] = "default-llm"
		}

		rendered, err := catalog.RenderPack(bundle, params, bundle.SourceRef, bundle.Digest)
		if err != nil {
			return err
		}
		yamlDoc := rendered.YAML
		if !isReadOnly {
			yamlDoc = injectAutomationSuspended(yamlDoc)
			if yamlDoc != rendered.YAML {
				suspendedAutomations = append(suspendedAutomations, params["name"])
			}
		}
		if err := writeManifest(recipeName+".yaml", yamlDoc); err != nil {
			return err
		}
	}

	if err := writeManifest("kustomization.yaml", renderKustomizationYAML(writtenFiles)); err != nil {
		return err
	}

	rbacDelta := catalog.BuildRBACDelta(mergedRBAC)
	helmCmd := buildHelmInstallCommand(ns, tier0Only, caps, recommended)

	result := InitResult{
		OutDir:               dir,
		Namespace:            ns,
		Tier0Only:            tier0Only,
		Offline:              offline,
		Capabilities:         caps,
		RecommendedRecipes:   recommended,
		SuspendedAutomations: suspendedAutomations,
		Files:                writtenFiles,
		HelmCommand:          helmCmd,
		HelmRBACValues:       rbacDelta.HelmRBACValues,
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, result)
	}

	return formatInitResult(opts.Stdout, result, modelProv, forgeProv, hasRepo)
}

func injectAutomationSuspended(raw string) string {
	idx := strings.Index(raw, "kind: Automation")
	if idx < 0 {
		return raw
	}
	specIdx := strings.Index(raw[idx:], "\nspec:\n")
	if specIdx < 0 {
		return raw
	}
	insertAt := idx + specIdx + len("\nspec:\n")
	return raw[:insertAt] + "  suspended: true\n" + raw[insertAt:]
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
		case "extensions.agents.x-k8s.io":
			caps.HasAgentSandbox = true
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

func selectRecommendedRecipes(caps *ClusterCapabilities, tier0Only, hasRepo bool) []string {
	if tier0Only || !hasRepo {
		return []string{"cert-and-secret-watch"}
	}

	var out []string
	if caps != nil && caps.Reachable {
		if caps.HasCertManager || caps.HasExternalSecrets {
			out = append(out, "cert-and-secret-watch")
		}
		if caps.HasFlux {
			out = append(out, "flux-failure-fixer")
		}
		if caps.HasArgoCD {
			out = append(out, "argocd-sync-fixer")
		}
		out = append(out, "ops-hygiene")
		if len(out) == 0 {
			out = append(out, "cert-and-secret-watch", "ops-hygiene")
		}
		return out
	}

	return []string{
		"cert-and-secret-watch",
		"flux-failure-fixer",
		"ops-hygiene",
	}
}

func renderLLMConnectorYAML(namespace, provider string) string {
	if provider == "bedrock" {
		return fmt.Sprintf(`apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: default-llm
  namespace: %s
spec:
  type: llm
  url: https://bedrock-runtime.us-east-1.amazonaws.com
  default: true
  capabilities:
    - read
  secretRef:
    name: faber-llm
    key: apiKey
  config:
    protocol: bedrock
    region: us-east-1
    defaultModel: us.anthropic.claude-sonnet-4-20250514-v1:0
`, namespace)
	}

	var baseURL, protocol, defaultModel string
	switch provider {
	case "anthropic":
		baseURL = "https://api.anthropic.com/v1"
		protocol = "anthropic"
		defaultModel = "claude-sonnet-4-5"
	case "custom":
		baseURL = "http://litellm.ai.svc.cluster.local:4000/v1"
		protocol = "openai"
		defaultModel = "deepseek-chat"
	default:
		baseURL = "https://api.openai.com/v1"
		protocol = "openai"
		defaultModel = "gpt-5-mini"
	}

	return fmt.Sprintf(`apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: default-llm
  namespace: %s
spec:
  type: llm
  url: %s
  default: true
  capabilities:
    - read
  secretRef:
    name: faber-llm
    key: apiKey
  config:
    protocol: %s
    defaultModel: %s
`, namespace, baseURL, protocol, defaultModel)
}

func renderObservabilityConnectorsYAML(namespace string, caps *ClusterCapabilities) string {
	var docs []string
	if caps.PrometheusMCPURL != "" {
		docs = append(docs, fmt.Sprintf(`apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: prometheus-mcp
  namespace: %s
spec:
  type: mcp
  url: %s
  capabilities:
    - read
`, namespace, caps.PrometheusMCPURL))
	}
	if caps.VictoriaLogsMCPURL != "" {
		docs = append(docs, fmt.Sprintf(`apiVersion: faberops.dev/v1beta1
kind: Connector
metadata:
  name: victoria-logs-mcp
  namespace: %s
spec:
  type: mcp
  url: %s
  capabilities:
    - read
`, namespace, caps.VictoriaLogsMCPURL))
	}
	return strings.Join(docs, "---\n")
}

func renderRepositoryYAML(namespace, name string, provider faberv1beta1.ForgeProvider, owner, repo string) string {
	secretName := fmt.Sprintf("faber-%s-token", provider)
	var b strings.Builder
	if provider == faberv1beta1.ForgeProviderGitHub {
		b.WriteString("# Quickstart mode uses a fine-grained PAT in spec.forge.tokenSecretRef.\n")
		b.WriteString("# For production Verified GraphQL commits, upgrade to a GitHub App under spec.forge.githubApp.\n")
	}
	fmt.Fprintf(&b, `apiVersion: faberops.dev/v1beta1
kind: Repository
metadata:
  name: %s
  namespace: %s
spec:
  kind: gitops
  forge:
    provider: %s
`, name, namespace, provider)
	if provider == faberv1beta1.ForgeProviderGitea || provider == faberv1beta1.ForgeProviderForgejo {
		b.WriteString("    baseUrl: https://git.example.com\n")
	}
	fmt.Fprintf(&b, `    owner: %s
    repo: %s
    defaultBranch: main
    branchPrefix: agent/
    tokenSecretRef:
      name: %s
      key: token
  validator:
    mode: image
    sandboxTemplateRef:
      name: faber-validator
      namespace: %s
    profiles:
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

func buildHelmInstallCommand(namespace string, tier0Only bool, caps *ClusterCapabilities, recommended []string) string {
	lines := []string{
		"helm upgrade --install faber oci://ghcr.io/faberops/charts/faber \\",
		fmt.Sprintf("  --namespace %s \\", namespace),
		"  --create-namespace",
	}
	hasArgo := (caps != nil && caps.HasArgoCD)
	for _, p := range recommended {
		if p == "argocd-sync-fixer" {
			hasArgo = true
		}
	}
	if hasArgo {
		lines[len(lines)-1] += " \\"
		lines = append(lines, "  --set rbac.argocdReadOnly=true")
	}
	if !tier0Only {
		lines[len(lines)-1] += " \\"
		if caps == nil || !caps.HasAgentSandbox {
			lines = append(lines, "  --set agentSandbox.enabled=true \\")
		}
		lines = append(lines, "  --set sandbox.enabled=true")
	}
	return strings.Join(lines, "\n")
}

func formatInitResult(w io.Writer, res InitResult, modelProv string, forgeProv faberv1beta1.ForgeProvider, hasRepo bool) error {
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
	if modelProv == "bedrock" {
		fmt.Fprintf(&b, "1. Configure AWS Bedrock credentials (or remove spec.secretRef to use EKS Pod Identity):\n")
		fmt.Fprintf(&b, "   kubectl -n %s create secret generic faber-llm --from-literal=apiKey=<BEDROCK_API_KEY_OR_ACCESS_KEY:SECRET_KEY>\n", res.Namespace)
	} else {
		fmt.Fprintf(&b, "1. Create the LLM API key Secret (%s):\n", modelProv)
		fmt.Fprintf(&b, "   kubectl -n %s create secret generic faber-llm --from-literal=apiKey=<YOUR_API_KEY>\n", res.Namespace)
	}
	if hasRepo {
		fmt.Fprintf(&b, "2. Create the %s API token Secret:\n", forgeProv.DisplayName())
		fmt.Fprintf(&b, "   kubectl -n %s create secret generic faber-%s-token --from-literal=token=<YOUR_TOKEN>\n", res.Namespace, forgeProv)
	}
	b.WriteString("\nHelm install command:\n")
	b.WriteString(res.HelmCommand)
	b.WriteString("\n")
	if !res.Tier0Only && (res.Capabilities == nil || !res.Capabilities.Reachable) {
		b.WriteString("If agent-sandbox is already installed separately, omit --set agentSandbox.enabled=true.\n")
	}
	if res.HelmRBACValues != "" {
		b.WriteString("\nExtra Helm values for recommended recipes (pass with -f values-rbac.yaml):\n")
		b.WriteString(res.HelmRBACValues)
	}
	fmt.Fprintf(&b, "\nApply generated manifests:\n   kubectl apply -k %s\n", res.OutDir)
	if len(res.SuspendedAutomations) > 0 {
		fmt.Fprintf(&b, "\nAutomations that start suspended: %s\n", strings.Join(res.SuspendedAutomations, ", "))
		b.WriteString("After review, set spec.suspended to false on the Automation and reapply or sync the manifests.\n")
	}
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
	cleaned := strings.Trim(b.String(), "-")
	if cleaned == "" {
		return "cluster-gitops"
	}
	if len(cleaned) > 63 {
		cleaned = strings.TrimRight(cleaned[:63], "-")
	}
	return cleaned
}
