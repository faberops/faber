// Command faber-eval runs offline incident replay fixtures and optional live
// model A/B benchmarks against the real faber engine, context assembler,
// governors, schema validator and hard diff policy gates.
package main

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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/eval"
)

type cliConfig struct {
	fixtures              string
	policyPath            string
	repoPath              string
	liveEndpoint          string
	protocol              string
	awsRegion             string
	model                 string
	apiKeyEnv             string
	concurrency           int
	trials                int
	timeout               time.Duration
	trajectoryOut         string
	ignoreFixtureMaxSteps bool
	jsonOutput            bool
	filter                string
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "faber-eval: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) (retErr error) {
	cfg, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}

	cases, err := eval.LoadFixtures(cfg.fixtures)
	if err != nil {
		return err
	}

	if f := strings.TrimSpace(cfg.filter); f != "" {
		filtered := make([]eval.Case, 0, len(cases))
		for _, c := range cases {
			if strings.Contains(strings.ToLower(c.Name), strings.ToLower(f)) {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			return fmt.Errorf("no eval cases matched filter %q", f)
		}
		cases = filtered
	}

	var (
		pbOverride   *faberv1beta1.Playbook
		autoOverride *faberv1beta1.Automation
		repoOverride *faberv1beta1.Repository
	)
	if strings.TrimSpace(cfg.policyPath) != "" {
		pbOverride, autoOverride, err = eval.LoadPlaybookAndAutomation(cfg.policyPath)
		if err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.repoPath) != "" {
		repoOverride, err = eval.LoadRepository(cfg.repoPath)
		if err != nil {
			return err
		}
	}

	proto := llm.Protocol(strings.ToLower(strings.TrimSpace(cfg.protocol)))
	isBedrock := proto == llm.ProtocolBedrock || proto == "aws-bedrock" || proto == "bedrock-converse"
	if proto != "" && proto != llm.ProtocolOpenAI && proto != llm.ProtocolAnthropic && !isBedrock {
		return fmt.Errorf("unsupported --protocol %q (want openai, anthropic, or bedrock)", cfg.protocol)
	}

	apiKey := ""
	if isBedrock {
		if envName := strings.TrimSpace(cfg.apiKeyEnv); envName != "" {
			apiKey = strings.TrimSpace(os.Getenv(envName))
		}
		if apiKey == "" {
			apiKey = strings.TrimSpace(os.Getenv("AWS_BEARER_TOKEN_BEDROCK"))
		}
	} else if strings.TrimSpace(cfg.liveEndpoint) != "" {
		apiKey = resolveAPIKey(cfg.apiKeyEnv)
		if apiKey == "" {
			return fmt.Errorf("live mode requires an API key in %s (or LITELLM_API_KEY / OPENAI_API_KEY)", cfg.apiKeyEnv)
		}
	}

	var (
		trajSink eval.TrajectorySink
		trajFile *os.File
	)
	if outPath := strings.TrimSpace(cfg.trajectoryOut); outPath != "" {
		if mkErr := os.MkdirAll(filepath.Dir(outPath), 0o750); mkErr != nil {
			return fmt.Errorf("create trajectory output directory: %w", mkErr)
		}
		cleanPath := filepath.Clean(outPath)
		f, openErr := os.OpenFile(cleanPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- operator-supplied CLI output path
		if openErr != nil {
			return fmt.Errorf("open trajectory output %q: %w", outPath, openErr)
		}
		trajFile = f
		defer func() {
			if closeErr := trajFile.Close(); closeErr != nil && retErr == nil {
				retErr = fmt.Errorf("close trajectory file: %w", closeErr)
			}
		}()
		trajSink = eval.NewJSONLTrajectorySink(trajFile)
	}

	report, err := eval.RunSuite(ctx, cases, eval.RunOptions{
		Playbook:              pbOverride,
		Automation:            autoOverride,
		Repository:            repoOverride,
		Model:                 cfg.model,
		LiveEndpoint:          cfg.liveEndpoint,
		Protocol:              proto,
		AWSRegion:             cfg.awsRegion,
		APIKey:                apiKey,
		Concurrency:           cfg.concurrency,
		Trials:                cfg.trials,
		CaseTimeout:           cfg.timeout,
		TrajectorySink:        trajSink,
		IgnoreFixtureMaxSteps: cfg.ignoreFixtureMaxSteps,
	})
	if err != nil {
		return err
	}

	if cfg.jsonOutput {
		if err := eval.WriteJSON(stdout, report); err != nil {
			return err
		}
	} else {
		if err := eval.WriteTable(stdout, report); err != nil {
			return err
		}
	}

	if report.FailedCases > 0 {
		return fmt.Errorf("%d of %d eval case(s) failed", report.FailedCases, report.TotalCases)
	}
	return nil
}

func parseFlags(args []string, stderr io.Writer) (cliConfig, error) {
	var cfg cliConfig
	fs := flag.NewFlagSet("faber-eval", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&cfg.fixtures, "fixtures", "", "Path to eval fixture YAML/JSON file or directory")
	fs.StringVar(&cfg.policyPath, "policy", "", "Optional Playbook/Automation YAML override applied to all cases")
	fs.StringVar(&cfg.repoPath, "repository", "", "Optional Repository YAML override applied to all cases")
	fs.StringVar(&cfg.liveEndpoint, "live-endpoint", "", "Optional live LLM API base URL (for example LiteLLM) for real model A/B runs")
	fs.StringVar(&cfg.protocol, "protocol", "openai", "LLM API wire protocol for live mode (openai, anthropic, or bedrock)")
	fs.StringVar(&cfg.awsRegion, "aws-region", "", "AWS region for --protocol bedrock (defaults to AWS_REGION or FABER_AWS_REGION)")
	fs.StringVar(&cfg.model, "model", "", "Optional model identifier override (for example nvidia.nemotron-super-3-120b)")
	fs.StringVar(&cfg.apiKeyEnv, "api-key-env", "FABER_EVAL_API_KEY", "Environment variable holding the API key for --live-endpoint")
	fs.IntVar(&cfg.concurrency, "concurrency", 1, "Number of eval cases to execute concurrently")
	fs.IntVar(&cfg.trials, "trials", 1, "Number of independent trials per eval case (k > 1 enables pass^k and pass@k reliability scoring)")
	fs.DurationVar(&cfg.timeout, "timeout", 0, "Optional per-trial timeout override (for example 120s)")
	fs.StringVar(&cfg.trajectoryOut, "trajectory-out", "", "Optional JSONL output path to record full per-trial trajectories (messages, tools, diff, assertions)")
	fs.BoolVar(&cfg.ignoreFixtureMaxSteps, "ignore-fixture-max-steps", false, "Skip fixture-level scripted maxSteps assertions while still enforcing the Playbook spec.limits.maxSteps governor")
	fs.BoolVar(&cfg.jsonOutput, "json", false, "Emit machine-readable JSON benchmark report")
	fs.StringVar(&cfg.filter, "filter", "", "Optional case name substring filter")

	if err := fs.Parse(args); err != nil {
		return cliConfig{}, err
	}
	if strings.TrimSpace(cfg.fixtures) == "" {
		return cliConfig{}, errors.New("--fixtures path is required")
	}
	if cfg.concurrency < 1 {
		return cliConfig{}, errors.New("--concurrency must be >= 1")
	}
	if cfg.trials < 1 {
		return cliConfig{}, errors.New("--trials must be >= 1")
	}
	return cfg, nil
}

func resolveAPIKey(envName string) string {
	candidates := []string{
		strings.TrimSpace(envName),
		"LITELLM_API_KEY",
		"OPENAI_API_KEY",
	}
	for _, name := range candidates {
		if name == "" {
			continue
		}
		if val := strings.TrimSpace(os.Getenv(name)); val != "" {
			return val
		}
	}
	return ""
}
