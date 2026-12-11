package cli

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const (
	pilotPolicy    = "pilot-pod-readiness"
	pilotPod       = "pilot-ready"
	pilotManagedBy = "app.kubernetes.io/managed-by"
	pilotManager   = "faberctl-pilot"
	pilotWait      = 90 * time.Second
	pilotNextStep  = "faberctl scorecard --days 7"
)

//go:embed pilot.yaml
var pilotYAML string

type pilotReport struct {
	Namespace string           `json:"namespace"`
	Pod       string           `json:"pod"`
	RunID     string           `json:"runId"`
	Result    string           `json:"result"`
	ModelUsed bool             `json:"modelUsed"`
	CostUSD   float64          `json:"costUsd"`
	Scorecard *ShadowScorecard `json:"scorecard"`
	NextStep  string           `json:"nextStep"`
}

func runPilot(ctx context.Context, args []string, cfg *globalConfig, opts Options) error {
	command := "pilot"
	if len(args) > 0 && args[0] == "clean" {
		command = "pilot clean"
		args = args[1:]
	}
	fs := flag.NewFlagSet("faberctl "+command, flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, cfg)
	var namespace, kubeContext string
	fs.StringVar(&namespace, "namespace", cfg.controllerNamespace, "Namespace of the faber release and pilot resources")
	fs.StringVar(&kubeContext, "context", cfg.kubeContext, "Kubernetes context for the controller connection and pilot resources")
	if command == "pilot" {
		fs.Usage = func() {
			writeUsage(opts.Stderr, "Usage: faberctl pilot [flags]\n\nFlags:\n")
			fs.PrintDefaults()
			writeUsage(opts.Stderr, "\nSubcommands:\n  clean [flags]    Delete the labeled pilot resources\n")
		}
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, cfg)
	if fs.NArg() != 0 {
		return fmt.Errorf("%s accepts no positional arguments, got %q", command, fs.Arg(0))
	}
	if problems := validation.IsDNS1123Label(namespace); len(problems) != 0 {
		return fmt.Errorf("invalid --namespace %q: %s", namespace, strings.Join(problems, ", "))
	}

	if cfg.outputErr != nil {
		return cfg.outputErr
	}
	if command == "pilot clean" {
		return cleanPilot(ctx, opts, cfg, namespace, kubeContext)
	}
	if !cfg.serverSet {
		// Helm can return before the controller Pod is ready to port-forward.
		if _, err := pilotKubectl(ctx, opts, namespace, kubeContext, "", "rollout", "status", "deployment/faber", "--timeout="+pilotWait.String()); err != nil {
			return fmt.Errorf("wait for the Faber controller: %w", err)
		}
	}
	return withController(ctx, cfg, opts, namespace, kubeContext, 0, func(client *Client) error {
		return executePilot(ctx, opts, cfg, client, namespace, kubeContext)
	})
}

func executePilot(ctx context.Context, opts Options, cfg *globalConfig, client *Client, namespace, kubeContext string) error {
	if _, err := client.Health(ctx); err != nil {
		return fmt.Errorf("check controller health: %w", err)
	}
	if err := ensurePilotResources(ctx, opts, namespace, kubeContext); err != nil {
		return err
	}
	for _, resource := range []string{"pod/" + pilotPod, "automation/" + pilotPolicy} {
		if _, err := pilotKubectl(ctx, opts, namespace, kubeContext, "", "wait", "--for=condition=Ready", resource, "--timeout="+pilotWait.String()); err != nil {
			return fmt.Errorf("wait for %s: %w", resource, err)
		}
	}
	triggered, _, err := client.TriggerRun(ctx, pilotPolicy, TriggerRunRequest{Namespace: namespace})
	if err != nil {
		return fmt.Errorf("trigger pilot run: %w", err)
	}
	run, err := waitForPilotRun(ctx, client, triggered.RunID)
	if err != nil {
		return err
	}

	var result struct {
		Action         string `json:"action"`
		PreCheckPassed bool   `json:"preCheckPassed"`
	}
	if err := json.Unmarshal([]byte(run.OutputJSON), &result); err != nil {
		return fmt.Errorf("decode pilot run %s result: %w", run.ID, err)
	}
	if !result.PreCheckPassed || result.Action != "noop" || run.CostUSD != 0 ||
		run.InputTokens != 0 || run.OutputTokens != 0 || run.CachedTokens != 0 || run.ReasoningTokens != 0 {
		return fmt.Errorf("pilot run %s did not record a healthy pre-check at zero model cost", run.ID)
	}

	card, _, err := client.GetScorecard(ctx, 7, namespace)
	if err != nil {
		return fmt.Errorf("get pilot scorecard: %w", err)
	}
	return writePilotReport(opts, cfg, pilotReport{
		Namespace: namespace, Pod: pilotPod, RunID: run.ID, Result: "Ready (pre-check passed)",
		CostUSD: run.CostUSD, Scorecard: card, NextStep: pilotNextStep,
	})
}

func ensurePilotResources(ctx context.Context, opts Options, namespace, kubeContext string) error {
	manifest := strings.Replace(pilotYAML, "        namespace: faber\n", "        namespace: "+namespace+"\n", 1)
	var missing []string
	for document := range strings.SplitSeq(manifest, "\n---\n") {
		out, err := pilotKubectl(ctx, opts, namespace, kubeContext, document, "get", "-f", "-", "--ignore-not-found",
			"-o", `jsonpath={.kind}{"/"}{.metadata.name}{" "}{.metadata.labels.`+strings.ReplaceAll(pilotManagedBy, ".", `\.`)+`}`)
		if err != nil {
			return fmt.Errorf("look up pilot resource: %w", err)
		}
		if strings.TrimSpace(out) == "" {
			missing = append(missing, document)
			continue
		}
		resource, manager, _ := strings.Cut(strings.TrimSpace(out), " ")
		if manager != pilotManager {
			return fmt.Errorf("%s already exists and is not managed by faberctl pilot", resource)
		}
	}
	for _, document := range missing {
		// Create instead of updating an object that may have appeared since get.
		if _, err := pilotKubectl(ctx, opts, namespace, kubeContext, document, "create", "-f", "-"); err != nil {
			return fmt.Errorf("create pilot resource: %w", err)
		}
	}
	return nil
}

func cleanPilot(ctx context.Context, opts Options, cfg *globalConfig, namespace, kubeContext string) error {
	out, err := pilotKubectl(ctx, opts, namespace, kubeContext, "", "delete", "automations.faberops.dev,playbooks.faberops.dev,pods",
		"--selector="+pilotManagedBy+"="+pilotManager, "--ignore-not-found", "--timeout="+pilotWait.String(), "-o", "name")
	if err != nil {
		return fmt.Errorf("clean pilot resources: %w", err)
	}
	deleted := strings.Fields(out)
	if cfg.jsonOutput {
		if deleted == nil {
			deleted = []string{}
		}
		return writeJSON(opts.Stdout, map[string]any{"namespace": namespace, "deleted": deleted})
	}
	if len(deleted) == 0 {
		return fprintf(opts.Stdout, "No pilot resources found in %s.\n", namespace)
	}
	return fprintf(opts.Stdout, "Deleted pilot resources in %s:\n%s\n", namespace, strings.Join(deleted, "\n"))
}

func pilotKubectl(ctx context.Context, opts Options, namespace, kubeContext, stdin string, args ...string) (string, error) {
	scoped := []string{"--namespace=" + namespace}
	if kubeContext != "" {
		scoped = append(scoped, "--context="+kubeContext)
	}
	scoped = append(scoped, args...)
	if opts.Kubectl != nil {
		return opts.Kubectl(ctx, stdin, scoped...)
	}
	// #nosec G204 -- kubectl arguments are fixed pilot operations and operator-supplied scope flags
	cmd := exec.CommandContext(ctx, "kubectl", scoped...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", fmt.Errorf("kubectl %s: %w: %s", args[0], err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("kubectl %s: %w", args[0], err)
	}
	return string(out), nil
}

func waitForPilotRun(ctx context.Context, client *Client, id string) (RunRecord, error) {
	if id == "" {
		return RunRecord{}, errors.New("pilot trigger returned no run ID")
	}
	var run RunRecord
	err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, pilotWait, true, func(ctx context.Context) (bool, error) {
		detail, _, err := client.GetRun(ctx, id)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		run = detail.Run
		return faberv1beta1.RunPhase(run.Phase).IsTerminal(), nil
	})
	if err != nil {
		return run, fmt.Errorf("wait for pilot run %s: %w", id, err)
	}
	if run.Phase != string(faberv1beta1.RunPhaseSucceeded) {
		return run, fmt.Errorf("pilot run %s ended in %s: %s", id, run.Phase, run.Error)
	}
	return run, nil
}

func writePilotReport(opts Options, cfg *globalConfig, report pilotReport) error {
	if cfg.jsonOutput {
		return writeJSON(opts.Stdout, report)
	}
	card := report.Scorecard
	shadowRuns := "shadow runs"
	if card.ShadowRuns == 1 {
		shadowRuns = "shadow run"
	}
	return fprintf(opts.Stdout, "Checked Pod readiness: %s/%s\nResult: %s\nNo model was used.\nRun cost: $%.2f\n"+
		"7-day scorecard: %d %s, %.1f%% pre-check skip rate, $%.4f model spend\nNext: %s\n",
		report.Namespace, report.Pod, report.Result, report.CostUSD, card.ShadowRuns, shadowRuns, card.PreCheckSkipRate*100, card.ModelSpendUSD, report.NextStep)
}
