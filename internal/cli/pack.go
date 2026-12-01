package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/faberops/faber/internal/catalog"
)

type starterPackSummary struct {
	Name           string             `json:"name"`
	ID             string             `json:"id"`
	Title          string             `json:"title"`
	Description    string             `json:"description"`
	Tier           catalog.Tier       `json:"tier"`
	DefaultTrust   string             `json:"defaultTrust"`
	Tags           []string           `json:"tags,omitempty"`
	RBACRules      []catalog.RBACRule `json:"rbacRules,omitempty"`
	HelmRBACValues string             `json:"helmRbacValues,omitempty"`
	SampleYAML     string             `json:"sampleYaml,omitempty"`
}

func embeddedRecipeBundles() []*catalog.PackBundle {
	snap := catalog.EmbeddedCoreCatalog()
	var out []*catalog.PackBundle
	for _, b := range snap.Bundles {
		if b.Pack.Metadata.Category == catalog.CategoryPlaybooks {
			out = append(out, b.Clone())
		}
	}
	return out
}

func findEmbeddedRecipe(name string) (*catalog.PackBundle, bool) {
	snap := catalog.EmbeddedCoreCatalog()
	norm := strings.TrimPrefix(strings.TrimSpace(name), "playbooks/")
	return snap.Get("playbooks/" + norm)
}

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

	bundles := embeddedRecipeBundles()
	items := make([]starterPackSummary, 0, len(bundles))
	for _, b := range bundles {
		delta := catalog.BuildRBACDelta(b.Pack.EffectiveRequiredRBAC())
		items = append(items, starterPackSummary{
			Name:           b.Pack.Metadata.Name,
			ID:             b.Pack.ID(),
			Title:          b.Pack.Metadata.Title,
			Description:    b.Pack.Metadata.Description,
			Tier:           b.Pack.Spec.Tier,
			DefaultTrust:   b.Pack.DefaultTrustMode(),
			Tags:           b.Pack.Metadata.Tags,
			RBACRules:      delta.Read,
			HelmRBACValues: delta.HelmRBACValues,
		})
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"items": items,
			"count": len(items),
		})
	}

	tw := tabwriter.NewWriter(opts.Stdout, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "NAME\tTIER\tDEFAULT TRUST\tEXTRA RBAC\tDESCRIPTION"); err != nil {
		return err
	}
	for _, item := range items {
		rbacLabel := "none"
		if len(item.RBACRules) > 0 {
			var parts []string
			for _, r := range item.RBACRules {
				parts = append(parts, strings.Join(r.Resources, ","))
			}
			rbacLabel = strings.Join(parts, ", ")
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			item.Name, item.Tier, item.DefaultTrust, rbacLabel, item.Description); err != nil {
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
	name, err := requireSingleArg("pack name", name, fs.Args())
	if err != nil {
		return err
	}

	bundle, ok := findEmbeddedRecipe(name)
	if !ok {
		return fmt.Errorf("unknown starter pack %q (run 'faberctl pack list' to see built-in starter packs)", name)
	}

	params := map[string]string{
		"name":      bundle.Pack.Metadata.Name,
		"namespace": "faber",
	}
	rendered, err := catalog.RenderPack(bundle, params, bundle.SourceRef, bundle.Digest)
	if err != nil {
		return err
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, starterPackSummary{
			Name:           bundle.Pack.Metadata.Name,
			ID:             bundle.Pack.ID(),
			Title:          bundle.Pack.Metadata.Title,
			Description:    bundle.Pack.Metadata.Description,
			Tier:           bundle.Pack.Spec.Tier,
			DefaultTrust:   bundle.Pack.DefaultTrustMode(),
			Tags:           bundle.Pack.Metadata.Tags,
			RBACRules:      rendered.RBACDelta.Read,
			HelmRBACValues: rendered.RBACDelta.HelmRBACValues,
			SampleYAML:     rendered.YAML,
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Pack:         %s (%s)\n", bundle.Pack.Metadata.Name, bundle.Pack.Metadata.Title)
	fmt.Fprintf(&b, "Tier:         %s\n", bundle.Pack.Spec.Tier)
	fmt.Fprintf(&b, "Trust:        %s\n", bundle.Pack.DefaultTrustMode())
	fmt.Fprintf(&b, "Description:  %s\n", bundle.Pack.Metadata.Description)
	if rendered.RBACDelta.HelmRBACValues != "" {
		b.WriteString("\nRequired Helm RBAC (values.yaml):\n")
		b.WriteString(rendered.RBACDelta.HelmRBACValues)
	} else {
		b.WriteString("Extra RBAC:   none required\n")
	}
	b.WriteString("\nRendered v1beta1 YAML:\n")
	b.WriteString(rendered.YAML)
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
	fs.StringVar(&repo, "repo", "", "Target Repository name (optional for read-only packs)")
	fs.StringVar(&namespace, "namespace", "faber", "Target Kubernetes namespace")
	fs.StringVar(&schedule, "schedule", "", "Override 5-field cron schedule")
	fs.StringVar(&tz, "tz", "", "Override IANA time zone (for example Europe/Warsaw)")
	fs.BoolVar(&expanded, "expanded", false, "Render the complete standalone Playbook and Automation YAML")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	name, err := requireSingleArg("pack name", name, fs.Args())
	if err != nil {
		return err
	}

	bundle, ok := findEmbeddedRecipe(name)
	if !ok {
		return fmt.Errorf("unknown starter pack %q (run 'faberctl pack list' to see built-in starter packs)", name)
	}

	params := map[string]string{
		"name":      bundle.Pack.Metadata.Name,
		"namespace": namespace,
	}
	if trimmedRepo := strings.TrimSpace(repo); trimmedRepo != "" {
		for _, p := range bundle.Pack.Spec.Parameters {
			if p.Name == "repositoryRef" {
				params["repositoryRef"] = trimmedRepo
				break
			}
		}
	}

	rendered, err := catalog.RenderPack(bundle, params, bundle.SourceRef, bundle.Digest)
	if err != nil {
		return err
	}

	yamlDoc := applyCronOverrides(rendered.YAML, schedule, tz)

	if rendered.RBACDelta.HelmRBACValues != "" {
		writeUsage(opts.Stderr, fmt.Sprintf("# Required Helm values for pack %s:\n%s", bundle.Pack.Metadata.Name, rendered.RBACDelta.HelmRBACValues))
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"pack":           bundle.Pack.Metadata.Name,
			"expanded":       expanded,
			"yaml":           yamlDoc,
			"rbacRules":      rendered.RBACDelta.Read,
			"helmRbacValues": rendered.RBACDelta.HelmRBACValues,
		})
	}
	_, err = io.WriteString(opts.Stdout, yamlDoc)
	return err
}

func applyCronOverrides(rawYAML, schedule, tz string) string {
	out := rawYAML
	if trimmed := strings.TrimSpace(schedule); trimmed != "" {
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if strings.Contains(line, "schedule:") {
				indent := line[:len(line)-len(strings.TrimLeft(line, " "))]
				lines[i] = fmt.Sprintf("%sschedule: %q", indent, trimmed)
				break
			}
		}
		out = strings.Join(lines, "\n")
	}
	if trimmedTZ := strings.TrimSpace(tz); trimmedTZ != "" {
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if strings.Contains(line, "schedule:") {
				indent := line[:len(line)-len(strings.TrimLeft(line, " "))]
				tzLine := fmt.Sprintf("%stimeZone: %q", indent, trimmedTZ)
				lines = append(lines[:i+1], append([]string{tzLine}, lines[i+1:]...)...)
				break
			}
		}
		out = strings.Join(lines, "\n")
	}
	return out
}

func printPackUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl pack <subcommand> [args] [flags]

Subcommands:
  list                                     List built-in starter packs
  inspect <name>                           Show starter pack details, RBAC, and YAML
  render <name> [--repo <name>]            Render v1beta1 Playbook and Automation YAML
                [--namespace faber]
                [--schedule <cron>]
                [--tz <IANA-tz>]
                [--expanded]
`)
}
