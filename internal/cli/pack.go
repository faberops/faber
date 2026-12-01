package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/presets"
)

func runPack(_ context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printPackUsage(opts.Stderr)
		return errors.New("pack subcommand is required (list, inspect, render)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printPackUsage(opts.Stdout)
		return nil
	case "list":
		return runPackList(rest, gcfg, opts)
	case "inspect":
		return runPackInspect(rest, gcfg, opts)
	case "render":
		return runPackRender(rest, gcfg, opts)
	default:
		printPackUsage(opts.Stderr)
		return fmt.Errorf("unknown pack subcommand %q", action)
	}
}

func runPackList(args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl pack list", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("pack list accepts no positional arguments, got %q", fs.Arg(0))
	}

	catalog := presets.Catalog("faber", "")
	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"items": catalog,
			"count": len(catalog),
		})
	}

	tw := tabwriter.NewWriter(opts.Stdout, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "NAME\tTIER\tCATEGORY\tEXTRA RBAC\tDESCRIPTION"); err != nil {
		return err
	}
	for _, item := range catalog {
		rbacLabel := "none"
		if len(item.RBACRules) > 0 {
			var parts []string
			for _, r := range item.RBACRules {
				parts = append(parts, strings.Join(r.Resources, ","))
			}
			rbacLabel = strings.Join(parts, ", ")
		}
		if _, err := fmt.Fprintf(tw, "%s\tTier %d\t%s\t%s\t%s\n",
			item.Name, item.Tier, item.Category, rbacLabel, item.Description); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func runPackInspect(args []string, gcfg *globalConfig, opts Options) error {
	name, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl pack inspect", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name, err := requireSingleArg("preset name", name, fs.Args())
	if err != nil {
		return err
	}

	preset, ok := presets.Get(faberv1alpha1.PolicyPreset(name))
	if !ok {
		return fmt.Errorf("unknown policy preset %q (run 'faberctl pack list' to see built-in presets)", name)
	}

	repo := ""
	if preset.Tier == 1 {
		repo = "cluster-gitops"
	}
	sampleYAML, err := presets.RenderYAML(preset.Name, presets.RenderOptions{
		Namespace: "faber",
		Repo:      repo,
	})
	if err != nil {
		return err
	}
	expandedYAML, err := presets.RenderYAML(preset.Name, presets.RenderOptions{
		Namespace: "faber",
		Repo:      repo,
		Expanded:  true,
	})
	if err != nil {
		return err
	}
	rbacSnippet := presets.RenderHelmRBACValues(preset.RBACRules)

	if gcfg.jsonOutput {
		var valProfiles []faberv1alpha1.ValidatorProfile
		if preset.DefaultSpec.Tools.Sandbox != nil {
			valProfiles = preset.DefaultSpec.Tools.Sandbox.ValidationProfiles
		}
		return writeJSON(opts.Stdout, presets.CatalogEntry{
			Name:               preset.Name,
			Title:              preset.Title,
			Description:        preset.Description,
			Tier:               preset.Tier,
			Category:           preset.Category,
			RBACRules:          preset.RBACRules,
			HelmRBACValues:     rbacSnippet,
			SampleYAML:         sampleYAML,
			ExpandedYAML:       expandedYAML,
			Triggers:           preset.DefaultSpec.Triggers,
			ValidationProfiles: valProfiles,
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Preset:       %s (%s)\n", preset.Name, preset.Title)
	fmt.Fprintf(&b, "Tier:         Tier %d\n", preset.Tier)
	fmt.Fprintf(&b, "Category:     %s\n", preset.Category)
	fmt.Fprintf(&b, "Description:  %s\n", preset.Description)
	if preset.DefaultSpec.Limits.MaxCostUSD != "" || preset.DefaultSpec.Limits.MaxSteps > 0 {
		fmt.Fprintf(&b, "Limits:       maxSteps=%d maxCostUsd=%s", preset.DefaultSpec.Limits.MaxSteps, preset.DefaultSpec.Limits.MaxCostUSD)
		if preset.DefaultSpec.Limits.Timeout != nil {
			fmt.Fprintf(&b, " timeout=%s", preset.DefaultSpec.Limits.Timeout.Duration)
		}
		b.WriteString("\n")
	}
	if preset.DefaultSpec.Tools.Sandbox != nil && len(preset.DefaultSpec.Tools.Sandbox.ValidationProfiles) > 0 {
		profs := make([]string, len(preset.DefaultSpec.Tools.Sandbox.ValidationProfiles))
		for i, vp := range preset.DefaultSpec.Tools.Sandbox.ValidationProfiles {
			profs[i] = string(vp)
		}
		fmt.Fprintf(&b, "Validators:   %s\n", strings.Join(profs, ", "))
	}
	if rbacSnippet != "" {
		b.WriteString("\nRequired Helm RBAC (values.yaml):\n")
		b.WriteString(rbacSnippet)
	} else {
		b.WriteString("Extra RBAC:   none required\n")
	}
	b.WriteString("\nMinimal GitOps YAML:\n")
	b.WriteString(sampleYAML)
	_, err = io.WriteString(opts.Stdout, b.String())
	return err
}

func runPackRender(args []string, gcfg *globalConfig, opts Options) error {
	name, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl pack render", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		repo      string
		namespace string
		schedule  string
		tz        string
		expanded  bool
	)
	fs.StringVar(&repo, "repo", "", "Target GitOpsRepository name (optional for Tier 0 presets)")
	fs.StringVar(&namespace, "namespace", "faber", "Target Kubernetes namespace")
	fs.StringVar(&schedule, "schedule", "", "Override 5-field cron schedule")
	fs.StringVar(&tz, "tz", "", "Override IANA time zone (for example Europe/Warsaw)")
	fs.BoolVar(&expanded, "expanded", false, "Render the full expanded standalone MaintenancePolicy YAML")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name, err := requireSingleArg("preset name", name, fs.Args())
	if err != nil {
		return err
	}

	preset, ok := presets.Get(faberv1alpha1.PolicyPreset(name))
	if !ok {
		return fmt.Errorf("unknown policy preset %q (run 'faberctl pack list' to see built-in presets)", name)
	}

	renderRepo := strings.TrimSpace(repo)
	if renderRepo == "" && preset.Tier == 1 {
		renderRepo = "cluster-gitops"
	}

	rendered, err := presets.RenderYAML(preset.Name, presets.RenderOptions{
		Namespace: namespace,
		Repo:      renderRepo,
		Schedule:  schedule,
		TimeZone:  tz,
		Expanded:  expanded,
	})
	if err != nil {
		return err
	}

	if rbacSnippet := presets.RenderHelmRBACValues(preset.RBACRules); rbacSnippet != "" {
		writeUsage(opts.Stderr, fmt.Sprintf("# Required Helm values for preset %s:\n%s", preset.Name, rbacSnippet))
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"preset":         preset.Name,
			"expanded":       expanded,
			"yaml":           rendered,
			"rbacRules":      preset.RBACRules,
			"helmRbacValues": presets.RenderHelmRBACValues(preset.RBACRules),
		})
	}
	_, err = io.WriteString(opts.Stdout, rendered)
	return err
}

func printPackUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl pack <subcommand> [args] [flags]

Subcommands:
  list                                     List built-in policy presets
  inspect <name>                           Show preset details, RBAC, and minimal YAML
  render <name> [--repo <name>]            Render minimal preset YAML (--expanded for full YAML)
                [--namespace faber]
                [--schedule <cron>]
                [--tz <IANA-tz>]
                [--expanded]
`)
}
