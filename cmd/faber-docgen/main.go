// Command faber-docgen generates CRD API and faberctl CLI reference docs and
// verifies documentation parity, relative links, and prose hygiene.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/faberops/faber/internal/docgen"
)

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "generate":
		return runGenerate(args[1:], stdout, stderr)
	case "check":
		return runCheck(args[1:], stdout, stderr)
	case "sync-version":
		return runSyncVersion(args[1:], stdout, stderr)
	case "bump-version":
		return runBumpVersion(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		printUsage(stderr)
		writef(stderr, "faber-docgen: unknown subcommand %q\n", args[0])
		return 2
	}
}

func runGenerate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("faber-docgen generate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		crdDir      string
		apiOut      string
		cliOut      string
		repoRoot    string
		syncVersion bool
	)
	fs.StringVar(&crdDir, "crd-dir", filepath.Join("config", "crd", "bases"), "Directory containing generated CRD YAML files")
	fs.StringVar(&apiOut, "api-out", filepath.Join("docs", "reference", "api.md"), "Output path for generated CRD API reference")
	fs.StringVar(&cliOut, "cli-out", filepath.Join("docs", "reference", "cli.md"), "Output path for generated faberctl CLI reference")
	fs.StringVar(&repoRoot, "repo-root", ".", "Repository root directory for automatic version sync")
	fs.BoolVar(&syncVersion, "sync-version", false, "Sync Faber version pins in README.md, docs/ and deploy/docker/docker-compose.yml from charts/faber/Chart.yaml")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	apiContent, err := docgen.GenerateAPI(crdDir)
	if err != nil {
		writef(stderr, "faber-docgen: generate API reference: %v\n", err)
		return 1
	}
	if err := writeFile(apiOut, apiContent); err != nil {
		writef(stderr, "faber-docgen: write %s: %v\n", apiOut, err)
		return 1
	}

	cliContent, err := docgen.GenerateCLI()
	if err != nil {
		writef(stderr, "faber-docgen: generate CLI reference: %v\n", err)
		return 1
	}
	if err := writeFile(cliOut, cliContent); err != nil {
		writef(stderr, "faber-docgen: write %s: %v\n", cliOut, err)
		return 1
	}

	if syncVersion {
		chartPath := filepath.Join(repoRoot, "charts", "faber", "Chart.yaml")
		if _, statErr := os.Stat(chartPath); statErr == nil {
			changed, syncErr := docgen.SyncVersions(repoRoot)
			if syncErr != nil {
				writef(stderr, "faber-docgen: sync versions: %v\n", syncErr)
				return 1
			}
			if len(changed) > 0 {
				writef(stdout, "Synced versions in %d file(s)\n", len(changed))
			}
		}
	}

	writef(stdout, "Generated %s and %s\n", apiOut, cliOut)
	return 0
}

func runSyncVersion(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("faber-docgen sync-version", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var repoRoot string
	fs.StringVar(&repoRoot, "repo-root", ".", "Repository root directory")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	changed, err := docgen.SyncVersions(repoRoot)
	if err != nil {
		writef(stderr, "faber-docgen: %v\n", err)
		return 1
	}
	if len(changed) == 0 {
		writef(stdout, "OK: all version pins already match charts/faber/Chart.yaml.\n")
		return 0
	}
	for _, file := range changed {
		writef(stdout, "Updated %s\n", file)
	}
	writef(stdout, "Synced versions in %d file(s).\n", len(changed))
	return 0
}

func runBumpVersion(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("faber-docgen bump-version", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		repoRoot string
		version  string
	)
	fs.StringVar(&repoRoot, "repo-root", ".", "Repository root directory")
	fs.StringVar(&version, "version", "", "Target semver version (for example 1.7.0)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if version == "" {
		writef(stderr, "faber-docgen bump-version: --version is required (for example --version 1.7.0)\n")
		return 2
	}

	chartPath := filepath.Join(repoRoot, "charts", "faber", "Chart.yaml")
	info, err := docgen.BumpChartVersion(chartPath, version)
	if err != nil {
		writef(stderr, "faber-docgen: %v\n", err)
		return 1
	}
	changed, err := docgen.SyncVersions(repoRoot)
	if err != nil {
		writef(stderr, "faber-docgen: %v\n", err)
		return 1
	}
	writef(stdout, "Bumped charts/faber/Chart.yaml to version %s (appVersion %s) and synced %d file(s).\n",
		info.Version, info.AppVersion, len(changed))
	return 0
}

func runCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("faber-docgen check", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var repoRoot string
	fs.StringVar(&repoRoot, "repo-root", ".", "Repository root directory")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	issues := docgen.CheckAll(repoRoot)
	if len(issues) > 0 {
		for _, issue := range issues {
			writef(stderr, "FAIL: %s\n", issue)
		}
		writef(stderr, "faber-docgen: found %d documentation issue(s)\n", len(issues))
		return 1
	}

	writef(stdout, "OK: Helm values parity, chart version parity, relative links, and naming/prose hygiene passed.\n")
	return 0
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o600)
}

func writef(w io.Writer, format string, args ...any) {
	if _, err := fmt.Fprintf(w, format, args...); err != nil {
		return
	}
}

func printUsage(w io.Writer) {
	writef(w, `Usage: faber-docgen <generate|check|sync-version|bump-version> [flags]

Subcommands:
  generate      Generate docs/reference/api.md and docs/reference/cli.md and sync version pins
  check         Verify Helm values parity, version parity, relative links, and prose hygiene
  sync-version  Sync version pins in README.md, docs/ and deploy/docker/docker-compose.yml
  bump-version  Update charts/faber/Chart.yaml to --version X.Y.Z and sync all version pins
`)
}
