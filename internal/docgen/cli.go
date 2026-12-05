package docgen

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/faberops/faber/internal/cli"
)

type cliFlagSpec struct {
	Name    string
	Type    string
	Default string
	Usage   string
}

type cliLeafSpec struct {
	Path        []string
	Synopsis    string
	Description string
}

type cliGroupSpec struct {
	Name        string
	Description string
	HasSubcmds  bool
	Leaves      []cliLeafSpec
}

var cliCommandTree = []cliGroupSpec{
	{
		Name:        "version",
		Description: "Print the `faberctl` version and query `/api/v1/health` on the configured Faber server.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"version"},
				Synopsis:    "faberctl version [flags]",
				Description: "Print CLI version and server health status.",
			},
		},
	},
	{
		Name:        "pilot",
		Description: "Run the bundled read-only Pod readiness pilot and show its scorecard summary.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"pilot"},
				Synopsis:    "faberctl pilot [flags]",
				Description: "Create missing pilot resources, wait for readiness, and trigger the check. Use `-o json` for a machine-readable report.",
			},
			{
				Path:        []string{"pilot", "clean"},
				Synopsis:    "faberctl pilot clean [flags]",
				Description: "Delete only labeled pilot Pods, Playbooks and Automations in the selected namespace. Does not connect to the controller API or delete the namespace.",
			},
		},
	},
	{
		Name:        "status",
		Description: "Summarize controller, autonomy, sandbox, Connector, Automation and run health, optionally waiting until ready with `--wait`.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"status"},
				Synopsis:    "faberctl status [flags]",
				Description: "Show one line per subsystem with OK, WARN, FAIL or SKIP and a fix hint.",
			},
		},
	},
	{
		Name:        "doctor",
		Description: "Diagnose API reachability, auth, `faberops.dev/v1beta1` CRDs, controller RBAC, agent-sandbox, Connectors and egress NetworkPolicies with actionable hints.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"doctor"},
				Synopsis:    "faberctl doctor [flags]",
				Description: "Run every diagnostic check and exit non-zero when any check fails.",
			},
		},
	},
	{
		Name:        "observe",
		Description: "Stream live run events, sandbox verdict digests and trust decisions from `/api/v1/events`, reconnecting from the last event ID.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"observe"},
				Synopsis:    "faberctl observe [flags]",
				Description: "Follow events for every Automation, or filter by `--automation`, `--namespace`, `--run` or `--type`.",
			},
		},
	},
	{
		Name:        "proba",
		Description: "Port-forward the Proba web console Service and print or open its local URL. `faberctl ui` is an alias.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"proba"},
				Synopsis:    "faberctl proba [flags]",
				Description: "Run `kubectl port-forward svc/faber-proba` and keep it open until Ctrl+C.",
			},
		},
	},
	{
		Name:        "overview",
		Description: "Display a compact fleet summary from `/api/v1/overview`.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"overview"},
				Synopsis:    "faberctl overview [flags]",
				Description: "Show active runs, pending approvals, 24h spend, and policy health.",
			},
		},
	},
	{
		Name:        "runs",
		Description: "Inspect, stream, trigger, cancel, approve, or reject remediation runs.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"runs", "list"},
				Synopsis:    "faberctl runs list [flags]",
				Description: "List remediation runs with optional policy, phase, tier, PR state, time window, and limit filters.",
			},
			{
				Path:        []string{"runs", "get"},
				Synopsis:    "faberctl runs get <id> [flags]",
				Description: "Show full run details, step timeline, token usage, and artifacts.",
			},
			{
				Path:        []string{"runs", "watch"},
				Synopsis:    "faberctl runs watch <id> [flags]",
				Description: "Stream live SSE events for a running or completed run.",
			},
			{
				Path:        []string{"runs", "diff"},
				Synopsis:    "faberctl runs diff <id> [flags]",
				Description: "Print the extracted unified diff produced by a Tier 1 run.",
			},
			{
				Path:        []string{"runs", "trigger"},
				Synopsis:    "faberctl runs trigger <automation> [flags]",
				Description: "Trigger an Automation asynchronously or wait for terminal output with `--sync`.",
			},
			{
				Path:        []string{"runs", "cancel"},
				Synopsis:    "faberctl runs cancel <id> [flags]",
				Description: "Cancel an active or queued run.",
			},
			{
				Path:        []string{"runs", "approve"},
				Synopsis:    "faberctl runs approve <id> [flags]",
				Description: "Approve a `WaitingApproval` checkpoint to resume PR or MR creation.",
			},
			{
				Path:        []string{"runs", "reject"},
				Synopsis:    "faberctl runs reject <id> [flags]",
				Description: "Reject a `WaitingApproval` checkpoint and record operator feedback.",
			},
		},
	},
	{
		Name:        "policies",
		Description: "Inspect Automation resources managed by Faber.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"policies", "list"},
				Synopsis:    "faberctl policies list [flags]",
				Description: "List Automation resources across all watched namespaces or one namespace.",
			},
		},
	},
	{
		Name:        "repos",
		Description: "Inspect Repository resources managed by Faber.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"repos", "list"},
				Synopsis:    "faberctl repos list [flags]",
				Description: "List Repository resources across all watched namespaces or one namespace.",
			},
		},
	},
	{
		Name:        "clusters",
		Description: "Inspect TargetCluster resources configured for multi-cluster inspection.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"clusters", "list"},
				Synopsis:    "faberctl clusters list [flags]",
				Description: "List TargetCluster resources with connectivity status and Kubernetes version.",
			},
		},
	},
	{
		Name:        "fleet",
		Description: "Inspect federated spoke clusters and queue remote approval or rejection commands on a Hub.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"fleet", "clusters"},
				Synopsis:    "faberctl fleet clusters [flags]",
				Description: "List federated spoke clusters registered with the Fleet Hub.",
			},
			{
				Path:        []string{"fleet", "runs"},
				Synopsis:    "faberctl fleet runs [flags]",
				Description: "List aggregated remediation runs across federated spoke clusters.",
			},
			{
				Path:        []string{"fleet", "approve"},
				Synopsis:    "faberctl fleet approve <cluster-id> <run-id> [flags]",
				Description: "Queue a remote approval command for a WaitingApproval run on a spoke cluster.",
			},
			{
				Path:        []string{"fleet", "reject"},
				Synopsis:    "faberctl fleet reject <cluster-id> <run-id> [flags]",
				Description: "Queue a remote rejection command for a WaitingApproval run on a spoke cluster.",
			},
		},
	},
	{
		Name:        "audit",
		Description: "Export immutable governance audit events.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"audit", "export"},
				Synopsis:    "faberctl audit export [flags]",
				Description: "Export audit events in JSONL or table format with optional policy, namespace, type, time, and limit filters.",
			},
		},
	},
	{
		Name:        "pause",
		Description: "Pause all remediation runs via the global operator kill switch.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"pause"},
				Synopsis:    "faberctl pause --all [flags]",
				Description: "Activate the global kill switch so no runs start or execute mutating actions.",
			},
		},
	},
	{
		Name:        "resume",
		Description: "Resume remediation runs after pausing the global operator kill switch.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"resume"},
				Synopsis:    "faberctl resume --all [flags]",
				Description: "Deactivate the global kill switch and resume normal remediation execution.",
			},
		},
	},
	{
		Name:        "circuit",
		Description: "Reset an open per-Automation circuit breaker.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"circuit", "reset"},
				Synopsis:    "faberctl circuit reset <automation> [flags]",
				Description: "Clear an open CircuitOpen condition on an Automation so new runs can execute immediately.",
			},
		},
	},
	{
		Name:        "scorecard",
		Description: "Display or export the rolling Shadow Mode scorecard of verified precision, time to brief, pre-check skip rate, model spend, and estimated savings.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"scorecard"},
				Synopsis:    "faberctl scorecard [flags]",
				Description: "Render a text summary, JSON payload, or executive Markdown report (`-o markdown`) of Shadow Mode runs, verified outcomes, pre-check skip rate, and spend.",
			},
		},
	},
	{
		Name:        "learning",
		Description: "Inspect active learning feedback signals and trigger rules pull request proposals.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"learning", "list"},
				Synopsis:    "faberctl learning list [flags]",
				Description: "List recorded active learning signals and synthesized rules proposals.",
			},
			{
				Path:        []string{"learning", "propose"},
				Synopsis:    "faberctl learning propose --repo <name> [flags]",
				Description: "Distill unconsumed feedback signals into a repository rules pull request.",
			},
		},
	},
	{
		Name:        "memory",
		Description: "List, full-text search, and cascading-forget tenant-partitioned operational memory entries.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"memory", "list"},
				Synopsis:    "faberctl memory list [flags]",
				Description: "List operational memory entries with optional namespace, tier, automation, and limit filters.",
			},
			{
				Path:        []string{"memory", "search"},
				Synopsis:    "faberctl memory search <query> [flags]",
				Description: "Run FTS5 or tsvector full-text search over operational memory entries.",
			},
			{
				Path:        []string{"memory", "forget"},
				Synopsis:    "faberctl memory forget <id> [flags]",
				Description: "Perform a cascading forget of a memory entry, its reinforcements, derived children, and FTS index postings.",
			},
		},
	},
	{
		Name:        "upgrades",
		Description: "Inspect soaking dependency observations, active upgrade runs, and version quarantines, quarantine or unquarantine versions, and trigger immediate soak-bypassing upgrades.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"upgrades", "list"},
				Synopsis:    "faberctl upgrades list [flags]",
				Description: "List soaking dependency observations, active upgrade runs, and version quarantines.",
			},
			{
				Path:        []string{"upgrades", "quarantine"},
				Synopsis:    "faberctl upgrades quarantine --repo <repo> --package <pkg> --version <ver> [flags]",
				Description: "Record a version quarantine so dependency scans skip proposing the version.",
			},
			{
				Path:        []string{"upgrades", "unquarantine"},
				Synopsis:    "faberctl upgrades unquarantine <id> [flags]",
				Description: "Remove a version quarantine entry by ID.",
			},
			{
				Path:        []string{"upgrades", "trigger"},
				Synopsis:    "faberctl upgrades trigger --package <pkg> [flags]",
				Description: "Trigger an immediate soak-bypassing upgrade run for a package.",
			},
		},
	},
	{
		Name:        "pack",
		Description: "List, inspect, and render compiled-in Catalog playbooks locally without contacting a cluster.",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"pack", "list"},
				Synopsis:    "faberctl pack list [flags]",
				Description: "List all built-in Catalog playbooks, tiers, categories, and extra RBAC requirements.",
			},
			{
				Path:        []string{"pack", "inspect"},
				Synopsis:    "faberctl pack inspect <name> [flags]",
				Description: "Show playbook details, parameters, safety contract, required Helm RBAC snippet, and rendered Playbook + Automation YAML.",
			},
			{
				Path:        []string{"pack", "render"},
				Synopsis:    "faberctl pack render <name> [flags]",
				Description: "Render Playbook and Automation YAML for a built-in Catalog playbook.",
			},
		},
	},
	{
		Name:        "catalog",
		Description: "Search, inspect, install, diff, upgrade, validate, test, build, and publish Catalog packs (`playbooks`, `connectors`, `signatures`, `validators`).",
		HasSubcmds:  true,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"catalog", "search"},
				Synopsis:    "faberctl catalog search [query] [flags]",
				Description: "Search merged embedded, local, and OCI Catalog packs by query, category, tag, tier, or source.",
			},
			{
				Path:        []string{"catalog", "inspect"},
				Synopsis:    "faberctl catalog inspect <category>/<name> [flags]",
				Description: "Show full Catalog pack metadata, safety contract, parameters, required RBAC, required secrets, and template preview.",
			},
			{
				Path:        []string{"catalog", "install"},
				Synopsis:    "faberctl catalog install <category>/<name> [flags]",
				Description: "Render parameterized provenance-pinned GitOps YAML with RBAC delta summary, optionally applying with `--apply`.",
			},
			{
				Path:        []string{"catalog", "diff"},
				Synopsis:    "faberctl catalog diff <dir> [flags]",
				Description: "Compare installed catalog-pinned YAML files against upstream catalog sources and show unified diffs.",
			},
			{
				Path:        []string{"catalog", "upgrade"},
				Synopsis:    "faberctl catalog upgrade <dir> [flags]",
				Description: "Upgrade outdated catalog-pinned YAML files in place while preserving saved render parameters (supports `--dry-run`).",
			},
			{
				Path:        []string{"catalog", "init"},
				Synopsis:    "faberctl catalog init <dir> [flags]",
				Description: "Scaffold a new Catalog repository with sample playbooks, 5 eval fixtures, and validation workflow.",
			},
			{
				Path:        []string{"catalog", "validate"},
				Synopsis:    "faberctl catalog validate <path> [flags]",
				Description: "Validate a Catalog pack or catalog repository against embedded `faberops.dev/v1beta1` CRD schemas, safety contracts, RBAC rules, and secret hygiene.",
			},
			{
				Path:        []string{"catalog", "test"},
				Synopsis:    "faberctl catalog test <path> [flags]",
				Description: "Validate a Catalog pack or repository and execute all offline eval fixtures under `evals/`.",
			},
			{
				Path:        []string{"catalog", "build"},
				Synopsis:    "faberctl catalog build <dir> [flags]",
				Description: "Build a deterministic Catalog `index.json` manifest (in place or to `--out-dir`) from all packs in a catalog repository.",
			},
			{
				Path:        []string{"catalog", "publish"},
				Synopsis:    "faberctl catalog publish <dir> <oci-ref> [flags]",
				Description: "Package and push a catalog repository or single pack to an OCI v2 registry using `--token` or `FABER_CATALOG_TOKEN`.",
			},
		},
	},
	{
		Name:        "init",
		Description: "Scaffold GitOps onboarding manifests and Helm install commands for Tier 0 or Tier 1 clusters.",
		HasSubcmds:  false,
		Leaves: []cliLeafSpec{
			{
				Path:        []string{"init"},
				Synopsis:    "faberctl init [flags]",
				Description: "Probe cluster capabilities (or run `--offline`) and generate starter GitOps YAML files.",
			},
		},
	},
}

// GenerateCLI renders docs/reference/cli.md directly from faberctl help output
// and flag definitions.
func GenerateCLI() (string, error) {
	rootUsage, err := captureCLIHelp([]string{"help"})
	if err != nil {
		return "", fmt.Errorf("capture root help: %w", err)
	}

	if err := verifyCLICoverage(rootUsage); err != nil {
		return "", err
	}

	// Capture global flags directly from a command that only registers global flags.
	versionHelp, err := captureCLIHelp([]string{"version", "--help"})
	if err != nil {
		return "", fmt.Errorf("capture global flags: %w", err)
	}
	globalFlags := parseFlagHelp(versionHelp)
	if len(globalFlags) == 0 {
		return "", fmt.Errorf("failed to parse global flags from faberctl version --help")
	}
	globalFlagNames := make(map[string]bool, len(globalFlags))
	for _, f := range globalFlags {
		globalFlagNames[f.Name] = true
	}

	var b strings.Builder
	b.WriteString(generatedHeader)
	b.WriteString("# `faberctl` CLI Reference\n\n")
	b.WriteString("This reference is generated directly from `faberctl` command usage and flag definitions in `internal/cli/`. Regenerate it with `make gen-docs`.\n\n")

	b.WriteString("## Usage\n\n")
	b.WriteString("```text\n")
	b.WriteString(strings.TrimRight(rootUsage, "\n"))
	b.WriteString("\n```\n\n")

	b.WriteString("## Global Flags\n\n")
	b.WriteString("Global flags are accepted before or after any subcommand.\n\n")
	b.WriteString("Without `--server` or `FABER_SERVER`, `pilot`, `scorecard`, `doctor` and `status` open a temporary kubectl port-forward to `svc/faber`. Pass `--context` to select the Kubernetes context and `--namespace` to select the controller namespace (default `faber`). Without `--namespace`, the scorecard includes all namespaces.\n\n")
	writeCLIFlagTable(&b, globalFlags)

	b.WriteString("## Environment Variables\n\n")
	b.WriteString("| Variable | Flag | Description |\n")
	b.WriteString("| --- | --- | --- |\n")
	b.WriteString("| `FABER_SERVER` | `--server` | Default Faber HTTP API base URL when `--server` is omitted. |\n")
	b.WriteString("| `FABER_TOKEN` | `--token` | Default Bearer token when `--token` is omitted. |\n")
	b.WriteString("| `FABER_CATALOG_TOKEN` | `--token` | Default OCI registry authentication token (`token` or `user:password`) for `faberctl catalog` OCI operations. |\n\n")

	b.WriteString("## Commands\n\n")
	b.WriteString("| Command | Description |\n")
	b.WriteString("| --- | --- |\n")
	for _, group := range cliCommandTree {
		anchor := githubHeadingSlug("faberctl " + group.Name)
		fmt.Fprintf(&b, "| [`faberctl %s`](#%s) | %s |\n", group.Name, anchor, group.Description)
	}
	b.WriteString("\n")

	for _, group := range cliCommandTree {
		fmt.Fprintf(&b, "## `faberctl %s`\n\n", group.Name)
		b.WriteString(group.Description)
		b.WriteString("\n\n")

		if group.HasSubcmds {
			groupHelp, helpErr := captureCLIHelp([]string{group.Name, "--help"})
			if helpErr != nil {
				return "", fmt.Errorf("capture %s help: %w", group.Name, helpErr)
			}
			b.WriteString("```text\n")
			b.WriteString(strings.ReplaceAll(strings.TrimRight(groupHelp, "\n"), "    \t", "        "))
			b.WriteString("\n```\n\n")
		}

		for _, leaf := range group.Leaves {
			helpArgs := make([]string, 0, len(leaf.Path)+1)
			helpArgs = append(helpArgs, leaf.Path...)
			helpArgs = append(helpArgs, "--help")
			leafHelp, helpErr := captureCLIHelp(helpArgs)
			if helpErr != nil {
				return "", fmt.Errorf("capture %s help: %w", strings.Join(leaf.Path, " "), helpErr)
			}
			allFlags := parseFlagHelp(leafHelp)
			var cmdFlags []cliFlagSpec
			for _, f := range allFlags {
				if !globalFlagNames[f.Name] {
					cmdFlags = append(cmdFlags, f)
				}
			}

			if len(leaf.Path) > 1 {
				fmt.Fprintf(&b, "### `faberctl %s`\n\n", strings.Join(leaf.Path, " "))
				b.WriteString(leaf.Description)
				b.WriteString("\n\n")
			}

			fmt.Fprintf(&b, "**Synopsis**: `%s`\n\n", leaf.Synopsis)
			if len(cmdFlags) > 0 {
				writeCLIFlagTable(&b, cmdFlags)
			} else {
				b.WriteString("Accepts global flags only.\n\n")
			}
		}
	}

	return b.String(), nil
}

func captureCLIHelp(args []string) (string, error) {
	var stdout, stderr bytes.Buffer
	err := cli.Run(context.Background(), args, cli.Options{
		Version: "dev",
		Stdout:  &stdout,
		Stderr:  &stderr,
		EnvLookup: func(string) (string, bool) {
			return "", false
		},
	})
	if err != nil {
		return "", err
	}
	if stdout.Len() > 0 {
		return stdout.String(), nil
	}
	return stderr.String(), nil
}

func verifyCLICoverage(rootUsage string) error {
	documentedGroups := make(map[string]cliGroupSpec, len(cliCommandTree))
	for _, g := range cliCommandTree {
		documentedGroups[g.Name] = g
	}

	inCommands := false
	discoveredTop := map[string]bool{}
	for _, line := range strings.Split(rootUsage, "\n") {
		if strings.TrimSpace(line) == "Commands:" {
			inCommands = true
			continue
		}
		if !inCommands {
			continue
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			inCommands = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		cmd := fields[0]
		if cmd == "help" {
			continue
		}
		discoveredTop[cmd] = true
		if _, ok := documentedGroups[cmd]; !ok {
			return fmt.Errorf("faberctl command %q appears in root help but is missing from docgen cliCommandTree", cmd)
		}
	}

	for name := range documentedGroups {
		if !discoveredTop[name] {
			return fmt.Errorf("docgen cliCommandTree contains command %q not listed in root help", name)
		}
	}

	for _, g := range cliCommandTree {
		if !g.HasSubcmds {
			continue
		}
		helpText, err := captureCLIHelp([]string{g.Name, "--help"})
		if err != nil {
			return fmt.Errorf("capture help for %s: %w", g.Name, err)
		}
		docLeaves := make(map[string]bool, len(g.Leaves))
		for _, l := range g.Leaves {
			if len(l.Path) >= 2 {
				docLeaves[l.Path[1]] = true
			}
		}

		discoveredSub := discoverSubcommands(g.Name, helpText)
		for sub := range discoveredSub {
			if !docLeaves[sub] {
				return fmt.Errorf("faberctl %s subcommand %q appears in help but is missing from docgen cliCommandTree", g.Name, sub)
			}
		}
		for sub := range docLeaves {
			if !discoveredSub[sub] {
				return fmt.Errorf("docgen cliCommandTree contains %s subcommand %q not listed in help", g.Name, sub)
			}
		}
	}

	return nil
}

func discoverSubcommands(group, helpText string) map[string]bool {
	out := map[string]bool{}
	inSub := false
	usagePrefix := "Usage: faberctl " + group + " "
	for _, line := range strings.Split(helpText, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, usagePrefix) {
			rest := strings.TrimPrefix(trimmed, usagePrefix)
			fields := strings.Fields(rest)
			if len(fields) > 0 && !strings.HasPrefix(fields[0], "<") && !strings.HasPrefix(fields[0], "[") {
				out[fields[0]] = true
			}
		}
		if trimmed == "Subcommands:" {
			inSub = true
			continue
		}
		if !inSub {
			continue
		}
		if trimmed == "" {
			continue
		}
		// Continuation lines for a subcommand's flags are deeply indented (e.g. 16 spaces).
		if strings.HasPrefix(line, "    ") {
			continue
		}
		if strings.HasPrefix(line, "  ") {
			fields := strings.Fields(trimmed)
			if len(fields) > 0 && !strings.HasPrefix(fields[0], "-") && !strings.HasPrefix(fields[0], "[") {
				out[fields[0]] = true
			}
		}
	}
	return out
}

var defaultSuffixRE = regexp.MustCompile(`\s+\(default ([^)]+)\)$`)

func parseFlagHelp(helpText string) []cliFlagSpec {
	lines := strings.Split(helpText, "\n")
	var flags []cliFlagSpec
	var cur *cliFlagSpec

	for _, line := range lines {
		if strings.HasPrefix(line, "  -") {
			if cur != nil {
				flags = append(flags, *cur)
			}
			specLine := strings.TrimPrefix(line, "  -")
			// Some short-usage flags appear on the same line separated by tab.
			var inlineUsage string
			if tabIdx := strings.IndexByte(specLine, '\t'); tabIdx >= 0 {
				inlineUsage = strings.TrimSpace(specLine[tabIdx+1:])
				specLine = strings.TrimSpace(specLine[:tabIdx])
			}
			fields := strings.Fields(specLine)
			name := fields[0]
			flagType := "bool"
			if len(fields) > 1 {
				flagType = fields[1]
			}
			cur = &cliFlagSpec{
				Name:  name,
				Type:  flagType,
				Usage: inlineUsage,
			}
			continue
		}
		if cur != nil && strings.HasPrefix(line, "    \t") {
			part := strings.TrimSpace(strings.TrimPrefix(line, "    \t"))
			if cur.Usage == "" {
				cur.Usage = part
			} else {
				cur.Usage += " " + part
			}
		}
	}
	if cur != nil {
		flags = append(flags, *cur)
	}

	for i := range flags {
		f := &flags[i]
		if m := defaultSuffixRE.FindStringSubmatchIndex(f.Usage); m != nil {
			f.Default = f.Usage[m[2]:m[3]]
			f.Usage = strings.TrimSpace(f.Usage[:m[0]])
		} else if f.Type == "bool" {
			f.Default = "false"
		}
	}

	sort.Slice(flags, func(i, j int) bool {
		return flags[i].Name < flags[j].Name
	})
	return flags
}

func writeCLIFlagTable(b *strings.Builder, flags []cliFlagSpec) {
	b.WriteString("| Flag | Type | Default | Description |\n")
	b.WriteString("| --- | --- | --- | --- |\n")
	for _, f := range flags {
		def := "-"
		if f.Default != "" {
			def = "`" + escapeCodeCell(f.Default) + "`"
		}
		fmt.Fprintf(b, "| `--%s` | `%s` | %s | %s |\n",
			escapeTableCell(f.Name),
			escapeTableCell(f.Type),
			def,
			cleanCell(f.Usage),
		)
	}
	b.WriteString("\n")
}
