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
		crdDir string
		apiOut string
		cliOut string
	)
	fs.StringVar(&crdDir, "crd-dir", filepath.Join("config", "crd", "bases"), "Directory containing generated CRD YAML files")
	fs.StringVar(&apiOut, "api-out", filepath.Join("docs", "reference", "api.md"), "Output path for generated CRD API reference")
	fs.StringVar(&cliOut, "cli-out", filepath.Join("docs", "reference", "cli.md"), "Output path for generated faberctl CLI reference")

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

	writef(stdout, "Generated %s and %s\n", apiOut, cliOut)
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
	writef(w, `Usage: faber-docgen <generate|check> [flags]

Subcommands:
  generate  Generate docs/reference/api.md and docs/reference/cli.md
  check     Verify Helm values parity, version parity, relative links, and prose hygiene
`)
}
