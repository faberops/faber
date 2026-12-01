package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/faberops/faber/internal/catalog"
	"github.com/faberops/faber/internal/eval"
)

type cliStringListFlag []string

func (f *cliStringListFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *cliStringListFlag) Set(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return errors.New("value must not be empty")
	}
	*f = append(*f, trimmed)
	return nil
}

type cliParamSetFlag []string

func (f *cliParamSetFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *cliParamSetFlag) Set(value string) error {
	k, _, ok := strings.Cut(value, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return fmt.Errorf("invalid --set value %q (expected key=value)", value)
	}
	*f = append(*f, value)
	return nil
}

func (f cliParamSetFlag) toMap() map[string]string {
	if len(f) == 0 {
		return nil
	}
	out := make(map[string]string, len(f))
	for _, entry := range f {
		k, v, _ := strings.Cut(entry, "=")
		out[strings.TrimSpace(k)] = v
	}
	return out
}

func runCatalog(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printCatalogUsage(opts.Stderr)
		return errors.New("catalog subcommand is required")
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "-h", "--help", "help":
		printCatalogUsage(opts.Stdout)
		return nil
	case "search":
		return runCatalogSearch(ctx, rest, gcfg, opts)
	case "inspect":
		return runCatalogInspect(ctx, rest, gcfg, opts)
	case "install":
		return runCatalogInstall(ctx, rest, gcfg, opts)
	case "diff":
		return runCatalogDiff(ctx, rest, gcfg, opts)
	case "upgrade":
		return runCatalogUpgrade(ctx, rest, gcfg, opts)
	case "init":
		return runCatalogInit(rest, gcfg, opts)
	case "validate":
		//nolint:contextcheck // catalog.ValidatePackDir and ValidateCatalogDir are synchronous local validators without context parameters.
		return runCatalogValidate(rest, gcfg, opts)
	case "test":
		return runCatalogTest(ctx, rest, gcfg, opts)
	case "build":
		return runCatalogBuild(rest, gcfg, opts)
	case "publish":
		return runCatalogPublish(ctx, rest, gcfg, opts)
	default:
		printCatalogUsage(opts.Stderr)
		return fmt.Errorf("unknown catalog subcommand %q", sub)
	}
}

func runCatalogSearch(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	leadingQuery, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog search", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		categoryStr string
		tag         string
		tierStr     string
		sources     cliStringListFlag
	)
	fs.StringVar(&categoryStr, "category", "", "Filter by catalog category (playbooks, connectors, signatures, validators)")
	fs.StringVar(&tag, "tag", "", "Filter by pack tag")
	fs.StringVar(&tierStr, "tier", "", "Filter by maturity tier (verified, community, experimental)")
	fs.Var(&sources, "source", "Repeatable external catalog source (oci://, dir://, local path, or source name)")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	asJSON, err := resolveCatalogOutputJSON(gcfg.output, gcfg.jsonOutput)
	if err != nil {
		return err
	}

	var cat catalog.Category
	if strings.TrimSpace(categoryStr) != "" {
		cat = catalog.Category(strings.ToLower(strings.TrimSpace(categoryStr)))
		if !catalog.IsValidCategory(cat) {
			return fmt.Errorf("invalid --category %q (expected playbooks, connectors, signatures, or validators)", categoryStr)
		}
	}

	var tier catalog.Tier
	if strings.TrimSpace(tierStr) != "" {
		tier = catalog.Tier(strings.ToLower(strings.TrimSpace(tierStr)))
		if !catalog.IsValidTier(tier) {
			return fmt.Errorf("invalid --tier %q (expected verified, community, or experimental)", tierStr)
		}
	}

	queryParts := make([]string, 0, len(fs.Args())+1)
	if strings.TrimSpace(leadingQuery) != "" {
		queryParts = append(queryParts, strings.TrimSpace(leadingQuery))
	}
	for _, arg := range fs.Args() {
		if trimmed := strings.TrimSpace(arg); trimmed != "" {
			queryParts = append(queryParts, trimmed)
		}
	}
	query := strings.Join(queryParts, " ")

	mgr, sourceFilter, err := newCLICatalogManager(sources, opts)
	if err != nil {
		return err
	}

	entries, err := mgr.Search(ctx, catalog.SearchFilter{
		Query:    query,
		Category: cat,
		Tag:      strings.TrimSpace(tag),
		Tier:     tier,
		Source:   sourceFilter,
	})
	if err != nil {
		return err
	}
	if entries == nil {
		entries = make([]catalog.IndexEntry, 0)
	}

	if asJSON {
		return writeJSON(opts.Stdout, map[string]any{
			"items":   entries,
			"count":   len(entries),
			"sources": mgr.Sources(),
		})
	}

	tw := tabwriter.NewWriter(opts.Stdout, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "ID\tVERSION\tTIER\tTRUST\tSOURCE\tDESCRIPTION"); err != nil {
		return err
	}
	for _, entry := range entries {
		trust := entry.DefaultTrustMode
		if trust == "" {
			trust = "-"
		}
		src := entry.Source
		if src == "" {
			src = catalog.EmbeddedSourceName
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			entry.ID, entry.Version, entry.Tier, trust, src, entry.Description); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func runCatalogInspect(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	packID, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog inspect", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var sources cliStringListFlag
	fs.Var(&sources, "source", "Repeatable external catalog source (oci://, dir://, or local path)")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	asJSON, err := resolveCatalogOutputJSON(gcfg.output, gcfg.jsonOutput)
	if err != nil {
		return err
	}
	packID, err = requireSingleArg("pack id (<category>/<name>)", packID, fs.Args())
	if err != nil {
		return err
	}

	mgr, _, err := newCLICatalogManager(sources, opts)
	if err != nil {
		return err
	}
	bundle, err := mgr.GetPack(ctx, packID)
	if err != nil {
		return err
	}

	rbacDelta := previewCLIRBACDelta(bundle)
	params := bundle.Pack.Spec.Parameters
	if params == nil {
		params = make([]catalog.PackParameter, 0)
	}
	secrets := bundle.Pack.Spec.RequiredSecrets
	if secrets == nil {
		secrets = make([]string, 0)
	}

	if asJSON {
		return writeJSON(opts.Stdout, map[string]any{
			"id":               bundle.Pack.ID(),
			"name":             bundle.Pack.Metadata.Name,
			"category":         bundle.Pack.Metadata.Category,
			"version":          bundle.Pack.Metadata.Version,
			"title":            bundle.Pack.Metadata.Title,
			"description":      bundle.Pack.Metadata.Description,
			"tags":             bundle.Pack.Metadata.Tags,
			"maintainers":      bundle.Pack.Metadata.Maintainers,
			"minFaberVersion":  bundle.Pack.Spec.MinFaberVersion,
			"tier":             bundle.Pack.Spec.Tier,
			"defaultTrustMode": bundle.Pack.DefaultTrustMode(),
			"dependsOn":        bundle.Pack.Spec.DependsOn,
			"safety":           bundle.Pack.Spec.Safety,
			"evals":            bundle.Pack.Spec.Evals,
			"fixturesDigest":   bundle.FixturesDigest,
			"connector":        bundle.Pack.Spec.Connector,
			"signature":        bundle.Pack.Spec.Signature,
			"validator":        bundle.Pack.Spec.Validator,
			"parameters":       params,
			"requiredRBAC":     bundle.Pack.EffectiveRequiredRBAC(),
			"requiredSecrets":  secrets,
			"rbacDelta":        rbacDelta,
			"templateYaml":     bundle.TemplateYAML,
			"readmeMd":         bundle.ReadmeMD,
			"source":           bundle.Source,
			"sourceRef":        bundle.SourceRef,
			"digest":           bundle.Digest,
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Pack:          %s (%s)\n", bundle.Pack.ID(), bundle.Pack.Metadata.Title)
	fmt.Fprintf(&b, "Version:       %s\n", bundle.Pack.Metadata.Version)
	fmt.Fprintf(&b, "Category:      %s\n", bundle.Pack.Metadata.Category)
	fmt.Fprintf(&b, "Tier:          %s\n", bundle.Pack.Spec.Tier)
	if trustMode := bundle.Pack.DefaultTrustMode(); trustMode != "" {
		fmt.Fprintf(&b, "Trust Mode:    %s\n", trustMode)
	}
	if s := bundle.Pack.Spec.Safety; s != nil {
		fmt.Fprintf(&b, "Ceiling:       %s\n", s.Ceiling)
		if s.Rollback != nil && s.Rollback.Strategy != "" {
			fmt.Fprintf(&b, "Rollback:      %s\n", s.Rollback.Strategy)
		}
	}
	if bundle.FixturesDigest != "" {
		fmt.Fprintf(&b, "Fixtures:      %s\n", bundle.FixturesDigest)
	}
	if c := bundle.Pack.Spec.Connector; c != nil {
		fmt.Fprintf(&b, "Connector:     %s (%s, capabilities=%s)\n", c.Type, c.Priority, strings.Join(c.Capabilities, ","))
	}
	if sig := bundle.Pack.Spec.Signature; sig != nil {
		fmt.Fprintf(&b, "Sources:       %s\n", strings.Join(sig.Sources, ", "))
	}
	if v := bundle.Pack.Spec.Validator; v != nil {
		fmt.Fprintf(&b, "Validator:     %s (%s)\n", v.Variant, v.Image)
	}
	if bundle.Source != "" {
		fmt.Fprintf(&b, "Source:        %s\n", bundle.Source)
	}
	if bundle.SourceRef != "" {
		fmt.Fprintf(&b, "Source Ref:    %s\n", bundle.SourceRef)
	}
	if bundle.Digest != "" {
		fmt.Fprintf(&b, "Digest:        %s\n", bundle.Digest)
	}
	fmt.Fprintf(&b, "Description:   %s\n", bundle.Pack.Metadata.Description)
	if len(bundle.Pack.Metadata.Tags) > 0 {
		fmt.Fprintf(&b, "Tags:          %s\n", strings.Join(bundle.Pack.Metadata.Tags, ", "))
	}
	if len(secrets) > 0 {
		fmt.Fprintf(&b, "Secrets:       %s\n", strings.Join(secrets, ", "))
	}

	if len(params) > 0 {
		b.WriteString("\nParameters:\n")
		for _, p := range params {
			reqLabel := "optional"
			if p.Required {
				reqLabel = "required"
			}
			line := fmt.Sprintf("  - %s (%s", p.Name, reqLabel)
			if p.Default != "" {
				line += ", default=" + p.Default
			}
			if len(p.Enum) > 0 {
				line += ", enum=" + strings.Join(p.Enum, "|")
			}
			line += ")"
			if p.Description != "" {
				line += ": " + p.Description
			}
			b.WriteString(line + "\n")
		}
	}

	writeRBACDeltaSummary(&b, rbacDelta)

	b.WriteString("\nTemplate Preview:\n")
	b.WriteString(bundle.TemplateYAML)
	if !strings.HasSuffix(bundle.TemplateYAML, "\n") {
		b.WriteString("\n")
	}

	_, err = io.WriteString(opts.Stdout, b.String())
	return err
}

func runCatalogInstall(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	packID, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog install", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		setFlags  cliParamSetFlag
		namespace string
		outDir    string
		sources   cliStringListFlag
		applyFlag bool
	)
	fs.Var(&setFlags, "set", "Repeatable pack parameter override in key=val format")
	fs.StringVar(&namespace, "namespace", "", "Target namespace parameter override when supported by the pack")
	fs.StringVar(&outDir, "out-dir", "", "Directory to write declarative GitOps YAML into (defaults to stdout)")
	fs.Var(&sources, "source", "Repeatable external catalog source (oci://, dir://, or local path)")
	fs.BoolVar(&applyFlag, "apply", false, "Apply the rendered YAML directly to the cluster with kubectl apply (default writes declarative YAML only)")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	packID, err := requireSingleArg("pack id (<category>/<name>)", packID, fs.Args())
	if err != nil {
		return err
	}

	mgr, _, err := newCLICatalogManager(sources, opts)
	if err != nil {
		return err
	}
	bundle, err := mgr.GetPack(ctx, packID)
	if err != nil {
		return err
	}

	params := setFlags.toMap()
	if params == nil {
		params = make(map[string]string)
	}
	trimmedNS := strings.TrimSpace(namespace)
	if trimmedNS != "" && strings.TrimSpace(params["namespace"]) == "" && cliPackHasParameter(bundle.Pack, "namespace") {
		params["namespace"] = trimmedNS
	}

	rendered, err := catalog.RenderPack(bundle, params, bundle.SourceRef, bundle.Digest)
	if err != nil {
		return err
	}

	var writtenPath string
	trimmedOutDir := strings.TrimSpace(outDir)
	if trimmedOutDir != "" {
		cleanOutDir := filepath.Clean(trimmedOutDir)
		if err := os.MkdirAll(cleanOutDir, 0o750); err != nil {
			return fmt.Errorf("create output directory %s: %w", cleanOutDir, err)
		}
		fileName := fmt.Sprintf("%s-%s.yaml", bundle.Pack.Metadata.Category, bundle.Pack.Metadata.Name)
		writtenPath = filepath.Join(cleanOutDir, fileName)
		if err := writeCLIFileAtomic(writtenPath, []byte(rendered.YAML), 0o600); err != nil {
			return fmt.Errorf("write rendered pack %s: %w", writtenPath, err)
		}
	}

	var applyOutput string
	if applyFlag {
		applyOutput, err = applyCatalogYAML(ctx, rendered.YAML, trimmedNS, opts)
		if err != nil {
			return err
		}
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"packId":          rendered.PackID,
			"version":         rendered.Version,
			"pinnedRef":       rendered.PinnedRef,
			"digest":          rendered.Digest,
			"filePath":        writtenPath,
			"applied":         applyFlag,
			"applyOutput":     applyOutput,
			"rbacDelta":       rendered.RBACDelta,
			"requiredSecrets": bundle.Pack.Spec.RequiredSecrets,
			"yaml":            rendered.YAML,
		})
	}

	var summary strings.Builder
	fmt.Fprintf(&summary, "Pack:        %s@%s\n", rendered.PackID, rendered.Version)
	fmt.Fprintf(&summary, "Pinned Ref:  %s\n", rendered.PinnedRef)
	if writtenPath != "" {
		fmt.Fprintf(&summary, "Written:     %s\n", writtenPath)
	}
	if len(bundle.Pack.Spec.RequiredSecrets) > 0 {
		fmt.Fprintf(&summary, "Secrets:     %s\n", strings.Join(bundle.Pack.Spec.RequiredSecrets, ", "))
	}
	writeRBACDeltaSummary(&summary, rendered.RBACDelta)
	if applyFlag {
		fmt.Fprintf(&summary, "\nApplied to cluster:\n%s\n", strings.TrimSpace(applyOutput))
	}

	if writtenPath != "" {
		_, err = io.WriteString(opts.Stdout, summary.String())
		return err
	}

	// Keep stdout pure declarative YAML when streaming to stdout, and emit the RBACDelta summary on stderr.
	if _, err := io.WriteString(opts.Stderr, summary.String()); err != nil {
		return err
	}
	_, err = io.WriteString(opts.Stdout, rendered.YAML)
	return err
}

func runCatalogDiff(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	dir, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog diff", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var sources cliStringListFlag
	fs.Var(&sources, "source", "Repeatable external catalog source (oci://, dir://, or local path)")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	dir, err := requireSingleArg("directory", dir, fs.Args())
	if err != nil {
		return err
	}

	mgr, _, err := newCLICatalogManager(sources, opts)
	if err != nil {
		return err
	}
	entries, err := catalog.DiffInstalledDir(ctx, dir, mgr)
	if err != nil {
		return err
	}
	if entries == nil {
		entries = make([]catalog.DiffEntry, 0)
	}

	updates := 0
	for _, e := range entries {
		if e.UpgradeAvailable {
			updates++
		}
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"dir":              filepath.Clean(dir),
			"entries":          entries,
			"count":            len(entries),
			"updatesAvailable": updates,
		})
	}

	if len(entries) == 0 {
		_, err = fmt.Fprintf(opts.Stdout, "No catalog-managed YAML files found in %s\n", filepath.Clean(dir))
		return err
	}

	var b strings.Builder
	for _, e := range entries {
		switch {
		case e.Error != "":
			fmt.Fprintf(&b, "%s (%s): error: %s\n", e.RelPath, e.PackID, e.Error)
		case !e.UpgradeAvailable:
			fmt.Fprintf(&b, "%s (%s@%s): up to date\n", e.RelPath, e.PackID, e.InstalledVersion)
		default:
			fmt.Fprintf(&b, "%s (%s): upgrade available %s -> %s\n", e.RelPath, e.PackID, e.InstalledVersion, e.AvailableVersion)
			if e.UnifiedDiff != "" {
				b.WriteString(e.UnifiedDiff)
				if !strings.HasSuffix(e.UnifiedDiff, "\n") {
					b.WriteString("\n")
				}
			}
		}
	}
	_, err = io.WriteString(opts.Stdout, b.String())
	return err
}

func runCatalogUpgrade(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	dir, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog upgrade", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		sources cliStringListFlag
		dryRun  bool
	)
	fs.Var(&sources, "source", "Repeatable external catalog source (oci://, dir://, or local path)")
	fs.BoolVar(&dryRun, "dry-run", false, "Preview available upgrades without modifying files on disk")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	dir, err := requireSingleArg("directory", dir, fs.Args())
	if err != nil {
		return err
	}

	mgr, _, err := newCLICatalogManager(sources, opts)
	if err != nil {
		return err
	}
	entries, err := catalog.UpgradeInstalledDir(ctx, dir, mgr, catalog.UpgradeOptions{DryRun: dryRun})
	if err != nil {
		return err
	}
	if entries == nil {
		entries = make([]catalog.DiffEntry, 0)
	}

	updates := 0
	upgraded := 0
	for _, e := range entries {
		if e.UpgradeAvailable {
			updates++
		}
		if e.Upgraded {
			upgraded++
		}
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"dir":              filepath.Clean(dir),
			"dryRun":           dryRun,
			"entries":          entries,
			"count":            len(entries),
			"updatesAvailable": updates,
			"upgraded":         upgraded,
		})
	}

	if len(entries) == 0 {
		_, err = fmt.Fprintf(opts.Stdout, "No catalog-managed YAML files found in %s\n", filepath.Clean(dir))
		return err
	}

	var b strings.Builder
	for _, e := range entries {
		switch {
		case e.Error != "":
			fmt.Fprintf(&b, "%s (%s): error: %s\n", e.RelPath, e.PackID, e.Error)
		case !e.UpgradeAvailable:
			fmt.Fprintf(&b, "%s (%s@%s): up to date\n", e.RelPath, e.PackID, e.InstalledVersion)
		case dryRun:
			fmt.Fprintf(&b, "%s (%s): would upgrade %s -> %s (dry-run)\n", e.RelPath, e.PackID, e.InstalledVersion, e.AvailableVersion)
			if e.UnifiedDiff != "" {
				b.WriteString(e.UnifiedDiff)
				if !strings.HasSuffix(e.UnifiedDiff, "\n") {
					b.WriteString("\n")
				}
			}
		default:
			fmt.Fprintf(&b, "%s (%s): upgraded %s -> %s\n", e.RelPath, e.PackID, e.InstalledVersion, e.AvailableVersion)
		}
	}
	_, err = io.WriteString(opts.Stdout, b.String())
	return err
}

func runCatalogInit(args []string, gcfg *globalConfig, opts Options) error {
	dir, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog init", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var name string
	fs.StringVar(&name, "name", "", "Catalog repository name (defaults to directory basename)")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	dir, err := requireSingleArg("directory", dir, fs.Args())
	if err != nil {
		return err
	}
	cleanDir := filepath.Clean(dir)
	effectiveName := strings.TrimSpace(name)
	if effectiveName == "" {
		effectiveName = filepath.Base(cleanDir)
	}
	if err := catalog.InitCatalogRepo(cleanDir, effectiveName); err != nil {
		return err
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"dir":    cleanDir,
			"name":   effectiveName,
			"status": "initialized",
		})
	}

	_, err = fmt.Fprintf(opts.Stdout, "Initialized catalog repository %q at %s\nNext steps:\n  faberctl catalog validate %s\n  faberctl catalog test %s\n  faberctl catalog build %s\n",
		effectiveName, cleanDir, cleanDir, cleanDir, cleanDir)
	return err
}

func runCatalogValidate(args []string, gcfg *globalConfig, opts Options) error {
	targetPath, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog validate", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	targetPath, err := requireSingleArg("path", targetPath, fs.Args())
	if err != nil {
		return err
	}
	cleanPath := filepath.Clean(targetPath)

	if isSinglePackDir(cleanPath) {
		res, err := catalog.ValidatePackDir(cleanPath)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			if err := writeJSON(opts.Stdout, res); err != nil {
				return err
			}
			return res.Err()
		}
		if res.Valid() {
			_, err = fmt.Fprintf(opts.Stdout, "Catalog pack %s at %s is valid\n", res.PackID, cleanPath)
			return err
		}
		return res.Err()
	}

	repoRes, err := catalog.ValidateCatalogDir(cleanPath)
	if err != nil {
		return err
	}
	if gcfg.jsonOutput {
		if err := writeJSON(opts.Stdout, repoRes); err != nil {
			return err
		}
		return repoRes.Err()
	}
	if repoRes.Valid() {
		_, err = fmt.Fprintf(opts.Stdout, "Catalog repository at %s is valid (%d pack(s) validated: %d playbooks, %d connectors, %d signatures, %d validators)\n",
			cleanPath,
			len(repoRes.Packs),
			repoRes.Categories[string(catalog.CategoryPlaybooks)],
			repoRes.Categories[string(catalog.CategoryConnectors)],
			repoRes.Categories[string(catalog.CategorySignatures)],
			repoRes.Categories[string(catalog.CategoryValidators)],
		)
		return err
	}
	return repoRes.Err()
}

func runCatalogTest(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	targetPath, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog test", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	targetPath, err := requireSingleArg("path", targetPath, fs.Args())
	if err != nil {
		return err
	}
	cleanPath := filepath.Clean(targetPath)

	var evalDirs []string
	if isSinglePackDir(cleanPath) {
		//nolint:contextcheck // catalog.ValidatePackDir is a synchronous local validator without a context parameter.
		valRes, valErr := catalog.ValidatePackDir(cleanPath)
		if valErr != nil {
			return valErr
		}
		if !valRes.Valid() {
			return valRes.Err()
		}
		if dir := filepath.Join(cleanPath, "evals"); dirExists(dir) {
			evalDirs = append(evalDirs, dir)
		}
	} else {
		//nolint:contextcheck // catalog.ValidateCatalogDir is a synchronous local validator without a context parameter.
		repoRes, valErr := catalog.ValidateCatalogDir(cleanPath)
		if valErr != nil {
			return valErr
		}
		if !repoRes.Valid() {
			return repoRes.Err()
		}
		bundles, _, loadErr := catalog.LoadCatalogDir(cleanPath)
		if loadErr != nil {
			return loadErr
		}
		for _, b := range bundles {
			dir := filepath.Join(cleanPath, filepath.FromSlash(b.Path), "evals")
			if dirExists(dir) {
				evalDirs = append(evalDirs, dir)
			}
		}
	}
	sort.Strings(evalDirs)

	var allCases []eval.Case
	for _, evalDir := range evalDirs {
		cases, loadErr := eval.LoadFixtures(evalDir)
		if loadErr != nil {
			if strings.Contains(loadErr.Error(), "no eval fixture files found") {
				continue
			}
			return fmt.Errorf("load eval fixtures from %s: %w", evalDir, loadErr)
		}
		allCases = append(allCases, cases...)
	}

	if len(allCases) == 0 {
		if gcfg.jsonOutput {
			return writeJSON(opts.Stdout, map[string]any{
				"path":            cleanPath,
				"validationValid": true,
				"totalCases":      0,
				"passedCases":     0,
				"failedCases":     0,
				"cases":           []any{},
			})
		}
		_, err = fmt.Fprintf(opts.Stdout, "Catalog validation passed at %s (no eval fixtures found under evals/)\n", cleanPath)
		return err
	}

	report, err := eval.RunSuite(ctx, allCases, eval.RunOptions{})
	if err != nil {
		return fmt.Errorf("run catalog eval suite: %w", err)
	}

	if gcfg.jsonOutput {
		if err := eval.WriteJSON(opts.Stdout, report); err != nil {
			return err
		}
	} else {
		if err := eval.WriteTable(opts.Stdout, report); err != nil {
			return err
		}
	}
	if report.FailedCases > 0 {
		return fmt.Errorf("catalog eval suite failed: %d/%d cases failed", report.FailedCases, report.TotalCases)
	}
	return nil
}

func runCatalogBuild(args []string, gcfg *globalConfig, opts Options) error {
	dir, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl catalog build", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		outIndex string
		outDir   string
		name     string
		version  string
	)
	fs.StringVar(&outIndex, "out-index", "", "Optional output file path for generated index.json (defaults to <dir>/index.json)")
	fs.StringVar(&outDir, "out-dir", "", "Optional output directory to write index.json into without modifying <dir>")
	fs.StringVar(&name, "name", "", "Optional catalog name recorded in index.json (defaults to directory basename)")
	fs.StringVar(&version, "version", "", "Optional catalog version recorded in index.json")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	dir, err := requireSingleArg("directory", dir, fs.Args())
	if err != nil {
		return err
	}
	cleanDir := filepath.Clean(dir)
	catalogName := strings.TrimSpace(name)
	if catalogName == "" {
		catalogName = filepath.Base(cleanDir)
	}

	targetIndex := strings.TrimSpace(outIndex)
	if targetIndex == "" && strings.TrimSpace(outDir) != "" {
		targetIndex = filepath.Join(filepath.Clean(strings.TrimSpace(outDir)), "index.json")
	}

	var (
		idx     *catalog.Index
		outPath string
	)
	if targetIndex == "" {
		idx, err = catalog.WriteIndexFile(cleanDir, catalogName, strings.TrimSpace(version))
		if err != nil {
			return err
		}
		outPath = filepath.Join(cleanDir, "index.json")
	} else {
		bundles, _, loadErr := catalog.LoadCatalogDir(cleanDir)
		if loadErr != nil {
			return loadErr
		}
		idx = catalog.BuildIndex(catalogName, strings.TrimSpace(version), bundles)
		raw, marshalErr := catalog.MarshalIndex(idx)
		if marshalErr != nil {
			return marshalErr
		}
		outPath = filepath.Clean(targetIndex)
		if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
			return fmt.Errorf("create output directory for %s: %w", outPath, err)
		}
		if err := writeCLIFileAtomic(outPath, raw, 0o600); err != nil {
			return fmt.Errorf("write index %s: %w", outPath, err)
		}
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, map[string]any{
			"outIndex": outPath,
			"index":    idx,
		})
	}
	_, err = fmt.Fprintf(opts.Stdout, "Built catalog index %s (%d pack(s): %d playbooks, %d connectors, %d signatures, %d validators)\n",
		outPath,
		len(idx.Packs),
		idx.Categories[string(catalog.CategoryPlaybooks)],
		idx.Categories[string(catalog.CategoryConnectors)],
		idx.Categories[string(catalog.CategorySignatures)],
		idx.Categories[string(catalog.CategoryValidators)],
	)
	return err
}

func runCatalogPublish(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	leading, flagArgs := extractLeadingPositionals(args, 2)
	fs := flag.NewFlagSet("faberctl catalog publish", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	allArgs := make([]string, 0, len(leading)+len(fs.Args()))
	allArgs = append(allArgs, leading...)
	allArgs = append(allArgs, fs.Args()...)
	if len(allArgs) != 2 {
		return fmt.Errorf("expected <dir> and <oci-ref>, got %d argument(s)", len(allArgs))
	}
	dir := strings.TrimSpace(allArgs[0])
	ociRef := strings.TrimSpace(allArgs[1])
	if dir == "" || ociRef == "" {
		return errors.New("both <dir> and <oci-ref> are required")
	}

	var rawToken string
	if gcfg.tokenSet {
		rawToken = strings.TrimSpace(gcfg.token)
	} else {
		rawToken = strings.TrimSpace(envOrDefault(opts.EnvLookup, "FABER_CATALOG_TOKEN", ""))
	}
	auth := parseCLICatalogAuth(rawToken)

	ociOpts := catalog.OCIOptions{
		Timeout: gcfg.timeout,
		Auth:    auth,
	}
	if opts.CatalogOCIOpts != nil {
		ociOpts = *opts.CatalogOCIOpts
		if auth != (catalog.RegistryAuth{}) {
			ociOpts.Auth = auth
		}
	}
	client := catalog.NewOCIClient(ociOpts)
	res, err := client.PushCatalogBundle(ctx, dir, ociRef, auth)
	if err != nil {
		return err
	}

	if gcfg.jsonOutput {
		return writeJSON(opts.Stdout, res)
	}
	_, err = fmt.Fprintf(opts.Stdout, "Published catalog artifact\n  Ref:     %s\n  Digest:  %s\n  Packs:   %d\n  Bytes:   %d\n",
		res.Ref, res.Digest, res.PackCount, res.SizeBytes)
	return err
}

func newCLICatalogManager(rawSources []string, opts Options) (*catalog.CatalogManager, string, error) {
	rawToken := strings.TrimSpace(envOrDefault(opts.EnvLookup, "FABER_CATALOG_TOKEN", ""))
	auth := parseCLICatalogAuth(rawToken)

	ociOpts := catalog.OCIOptions{Auth: auth}
	if opts.CatalogOCIOpts != nil {
		ociOpts = *opts.CatalogOCIOpts
		if auth != (catalog.RegistryAuth{}) && ociOpts.Auth == (catalog.RegistryAuth{}) {
			ociOpts.Auth = auth
		}
	}

	var (
		configs      []catalog.SourceConfig
		sourceFilter string
	)
	for _, raw := range rawSources {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		lower := strings.ToLower(s)
		if lower == catalog.EmbeddedSourceName || lower == catalog.EmbeddedSourceRef {
			sourceFilter = catalog.EmbeddedSourceName
			continue
		}
		if strings.Contains(s, "://") || dirExists(s) {
			configs = append(configs, catalog.SourceConfig{
				URL:                    s,
				Auth:                   auth,
				AllowPrivateRegistries: ociOpts.AllowPrivateRegistries,
				AllowLoopback:          ociOpts.AllowLoopback,
				AllowPlainHTTP:         ociOpts.AllowPlainHTTP,
			})
			continue
		}
		sourceFilter = s
	}

	mgr, err := catalog.NewCatalogManager(catalog.ManagerOptions{
		Sources:    configs,
		OCIOptions: ociOpts,
	})
	if err != nil {
		return nil, "", err
	}
	return mgr, sourceFilter, nil
}

func parseCLICatalogAuth(raw string) catalog.RegistryAuth {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return catalog.RegistryAuth{}
	}
	if user, pass, ok := strings.Cut(trimmed, ":"); ok && user != "" && pass != "" && !strings.ContainsAny(user, " \t") {
		return catalog.RegistryAuth{
			Username: user,
			Password: pass,
		}
	}
	return catalog.RegistryAuth{BearerToken: trimmed}
}

func resolveCatalogOutputJSON(rawFormat string, globalJSON bool) (bool, error) {
	if globalJSON {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(rawFormat)) {
	case "", "table", "text":
		return false, nil
	case "json":
		return true, nil
	default:
		return false, fmt.Errorf("invalid -o output format %q (expected table or json)", rawFormat)
	}
}

func extractLeadingPositionals(args []string, maxCount int) ([]string, []string) {
	var pos []string
	i := 0
	for i < len(args) && len(pos) < maxCount && !strings.HasPrefix(args[i], "-") {
		pos = append(pos, args[i])
		i++
	}
	return pos, args[i:]
}

func previewCLIRBACDelta(bundle *catalog.PackBundle) catalog.RBACDelta {
	sampleParams := make(map[string]string, len(bundle.Pack.Spec.Parameters))
	for _, p := range bundle.Pack.Spec.Parameters {
		switch {
		case p.Default != "":
			sampleParams[p.Name] = p.Default
		case len(p.Enum) > 0:
			sampleParams[p.Name] = p.Enum[0]
		case p.Required:
			sampleParams[p.Name] = "example-" + p.Name
		}
	}
	if rendered, err := catalog.RenderPack(bundle, sampleParams, bundle.SourceRef, bundle.Digest); err == nil {
		return rendered.RBACDelta
	}
	eff := bundle.Pack.EffectiveRequiredRBAC()
	return catalog.RBACDelta{
		Read:  eff.Read,
		Write: eff.Write,
	}
}

func writeRBACDeltaSummary(b *strings.Builder, delta catalog.RBACDelta) {
	if delta.IsEmpty() {
		b.WriteString("RBAC Delta:    none required\n")
		return
	}
	b.WriteString("\nRBAC Delta:\n")
	for _, r := range delta.Read {
		fmt.Fprintf(b, "  read:  apiGroups=[%s] resources=[%s] verbs=[%s]\n",
			strings.Join(r.APIGroups, ","), strings.Join(r.Resources, ","), strings.Join(r.Verbs, ","))
	}
	for _, r := range delta.Write {
		fmt.Fprintf(b, "  write: apiGroups=[%s] resources=[%s] verbs=[%s]\n",
			strings.Join(r.APIGroups, ","), strings.Join(r.Resources, ","), strings.Join(r.Verbs, ","))
	}
	if delta.HelmRBACValues != "" {
		b.WriteString("\nRequired Helm RBAC (values.yaml):\n")
		b.WriteString(delta.HelmRBACValues)
	}
}

func cliPackHasParameter(pack catalog.CatalogPack, name string) bool {
	for _, p := range pack.Spec.Parameters {
		if p.Name == name {
			return true
		}
	}
	return false
}

func applyCatalogYAML(ctx context.Context, yamlDoc, namespace string, opts Options) (string, error) {
	if opts.KubectlApplyFunc != nil {
		return opts.KubectlApplyFunc(ctx, yamlDoc, namespace)
	}
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(yamlDoc)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("kubectl apply failed: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func isSinglePackDir(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "pack.yaml"))
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func writeCLIFileAtomic(path string, data []byte, perm os.FileMode) (retErr error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".faberctl-catalog-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, rmErr)
			}
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		if closeErr := tmp.Close(); closeErr != nil {
			return fmt.Errorf("chmod %s: %w (close: %w)", tmpPath, err, closeErr)
		}
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		if closeErr := tmp.Close(); closeErr != nil {
			return fmt.Errorf("write %s: %w (close: %w)", tmpPath, err, closeErr)
		}
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func printCatalogUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl catalog <subcommand> [args] [flags]

Subcommands:
  search [query] [--category <cat>] [--tag <tag>] [--tier <tier>] [--source <ref>] [-o table|json]
  inspect <category>/<name> [--source <ref>] [-o table|json]
  install <category>/<name> [--set key=val] [--namespace <ns>] [--out-dir <dir>] [--source <ref>] [--apply]
  diff <dir> [--source <ref>]
  upgrade <dir> [--source <ref>] [--dry-run]
  init <dir> [--name <name>]
  validate <path>
  test <path>
  build <dir> [--out-dir <dir>] [--out-index <file>]
  publish <dir> <oci-ref> [--token <token>]
`)
}
