package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/faberops/faber/internal/catalog"
)

const defaultSyncInvokeTimeout = 6 * time.Minute

// Options configures a single CLI invocation.
type Options struct {
	Version          string
	Stdout           io.Writer
	Stderr           io.Writer
	EnvLookup        func(string) (string, bool)
	HTTPClient       *http.Client
	ClusterProbe     func(context.Context) (*ClusterCapabilities, error)
	CatalogOCIOpts   *catalog.OCIOptions
	KubectlApplyFunc func(ctx context.Context, yamlDoc string, namespace string) (string, error)
	// Kubectl runs a pilot command with stdin. Nil executes kubectl.
	Kubectl func(ctx context.Context, stdin string, args ...string) (string, error)
	// KubeClient returns a Kubernetes client for status and doctor checks.
	// Nil uses the current kubeconfig.
	KubeClient func(ctx context.Context) (kubernetes.Interface, error)
	// PortForward opens a Kubernetes service port-forward and calls ready with the local
	// URL. Nil runs kubectl port-forward.
	PortForward func(ctx context.Context, req PortForwardRequest, ready func(url string) error) error
	// OpenURL opens a URL in a browser. Nil uses xdg-open or open.
	OpenURL func(ctx context.Context, url string) error
}

type globalConfig struct {
	server              string
	serverSet           bool
	controllerNamespace string
	kubeContext         string
	token               string
	tokenSet            bool
	jsonOutput          bool
	output              string
	outputErr           error
	timeout             time.Duration
	timeoutSet          bool
}

// Run parses arguments and executes one faberctl command.
func Run(ctx context.Context, args []string, opts Options) error {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.EnvLookup == nil {
		opts.EnvLookup = os.LookupEnv
	}
	if strings.TrimSpace(opts.Version) == "" {
		opts.Version = "dev"
	}

	server := envValue(opts.EnvLookup, "FABER_SERVER")
	gcfg := globalConfig{
		server:              server,
		serverSet:           server != "",
		controllerNamespace: defaultFaberNamespace,
		token:               envValue(opts.EnvLookup, "FABER_TOKEN"),
		timeout:             DefaultTimeout,
	}

	topFS := flag.NewFlagSet("faberctl", flag.ContinueOnError)
	topFS.SetOutput(opts.Stderr)
	registerGlobalFlags(topFS, &gcfg)
	topFS.StringVar(&gcfg.controllerNamespace, "controller-namespace", gcfg.controllerNamespace, "Namespace of the controller Service when port-forwarding")
	topFS.StringVar(&gcfg.kubeContext, "kube-context", gcfg.kubeContext, "Kubernetes context for the controller connection")
	topFS.Usage = func() {
		printRootUsage(opts.Stderr)
	}

	if err := topFS.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(topFS, &gcfg)

	rest := topFS.Args()
	if len(rest) == 0 {
		printRootUsage(opts.Stderr)
		return errors.New("subcommand is required")
	}

	subcmd := rest[0]
	subArgs := rest[1:]

	switch subcmd {
	case "help":
		printRootUsage(opts.Stdout)
		return nil
	case "version":
		return runVersion(ctx, subArgs, &gcfg, opts)
	case "pilot":
		return runPilot(ctx, subArgs, &gcfg, opts)
	case "status":
		return runStatus(ctx, subArgs, &gcfg, opts)
	case "doctor":
		return runDoctor(ctx, subArgs, &gcfg, opts)
	case "observe":
		return runObserve(ctx, subArgs, &gcfg, opts)
	case "proba", "ui":
		return runProba(ctx, subArgs, &gcfg, opts)
	case "overview":
		return runOverview(ctx, subArgs, &gcfg, opts)
	case "runs":
		return runRuns(ctx, subArgs, &gcfg, opts)
	case "automations", "policies":
		return runPolicies(ctx, subArgs, &gcfg, opts)
	case "repos":
		return runRepos(ctx, subArgs, &gcfg, opts)
	case "clusters":
		return runClusters(ctx, subArgs, &gcfg, opts)
	case "fleet":
		return runFleet(ctx, subArgs, &gcfg, opts)
	case "audit":
		return runAudit(ctx, subArgs, &gcfg, opts)
	case "pause":
		return runPauseOrResume(ctx, subArgs, &gcfg, opts, true)
	case "resume":
		return runPauseOrResume(ctx, subArgs, &gcfg, opts, false)
	case "circuit":
		return runCircuit(ctx, subArgs, &gcfg, opts)
	case "trust":
		return runTrust(ctx, subArgs, &gcfg, opts)
	case "scorecard":
		return runScorecard(ctx, subArgs, &gcfg, opts)
	case "memory":
		return runMemory(ctx, subArgs, &gcfg, opts)
	case "upgrades":
		return runUpgrades(ctx, subArgs, &gcfg, opts)
	case "catalog":
		return runCatalog(ctx, subArgs, &gcfg, opts)
	case "init":
		return runInit(ctx, subArgs, &gcfg, opts)
	default:
		printRootUsage(opts.Stderr)
		return fmt.Errorf("unknown subcommand %q", subcmd)
	}
}

func registerGlobalFlags(fs *flag.FlagSet, cfg *globalConfig) {
	fs.StringVar(&cfg.server, "server", cfg.server, "Faber HTTP API base URL (env FABER_SERVER)")
	fs.StringVar(&cfg.token, "token", cfg.token, "Optional Bearer token (env FABER_TOKEN)")
	fs.BoolVar(&cfg.jsonOutput, "json", cfg.jsonOutput, "Emit machine-readable JSON output")
	fs.StringVar(&cfg.output, "o", cfg.output, "Output format: text (alias table) or json")
	fs.DurationVar(&cfg.timeout, "timeout", cfg.timeout, "HTTP request timeout")
}

func markTimeoutIfSet(fs *flag.FlagSet, cfg *globalConfig) {
	switch strings.ToLower(strings.TrimSpace(cfg.output)) {
	case "", "text", "table":
		cfg.outputErr = nil
	case "json":
		cfg.jsonOutput = true
		cfg.outputErr = nil
	default:
		cfg.outputErr = fmt.Errorf("invalid output format %q (expected text, table or json)", cfg.output)
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "timeout":
			cfg.timeoutSet = true
		case "token":
			cfg.tokenSet = true
		case "server":
			cfg.serverSet = true
		}
	})
}

func runVersion(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl version", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)
	var clientOnly bool
	fs.BoolVar(&clientOnly, "client", false, "Print the CLI version without connecting to a controller")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if fs.NArg() > 0 {
		return fmt.Errorf("version accepts no positional arguments, got %q", fs.Arg(0))
	}

	if gcfg.outputErr != nil {
		return gcfg.outputErr
	}

	printReport := func(report VersionReport) error {
		if gcfg.jsonOutput {
			return writeJSON(opts.Stdout, report)
		}
		return formatVersion(opts.Stdout, report)
	}
	if clientOnly {
		return printReport(VersionReport{CLIVersion: opts.Version})
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		health, err := client.Health(ctx)
		if printErr := printReport(VersionReport{CLIVersion: opts.Version, Server: client.BaseURL(), Health: health}); printErr != nil {
			return printErr
		}
		return err
	})
}

func runOverview(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl overview", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if fs.NArg() > 0 {
		return fmt.Errorf("overview accepts no positional arguments, got %q", fs.Arg(0))
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		stats, raw, err := client.Overview(ctx)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatOverview(opts.Stdout, stats)
	})
}

func runRuns(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printRunsUsage(opts.Stderr)
		return errors.New("runs subcommand is required (list, get, watch, diff, trigger, retry, cancel, approve, reject)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printRunsUsage(opts.Stdout)
		return nil
	case "list":
		return runRunsList(ctx, rest, gcfg, opts)
	case "get":
		return runRunsGet(ctx, rest, gcfg, opts)
	case "watch":
		return runRunsWatch(ctx, rest, gcfg, opts)
	case "diff":
		return runRunsDiff(ctx, rest, gcfg, opts)
	case "trigger":
		return runRunsTrigger(ctx, rest, gcfg, opts)
	case "retry":
		return runRunsRetry(ctx, rest, gcfg, opts)
	case "cancel":
		return runRunsCancel(ctx, rest, gcfg, opts)
	case "approve":
		return runRunsApproval(ctx, rest, gcfg, opts, true)
	case "reject":
		return runRunsApproval(ctx, rest, gcfg, opts, false)
	default:
		printRunsUsage(opts.Stderr)
		return fmt.Errorf("unknown runs subcommand %q", action)
	}
}

func runRunsList(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl runs list", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		policy  string
		phase   string
		tier    int
		prState string
		since   string
		limit   int
	)
	fs.StringVar(&policy, "policy", "", "Filter by Automation name")
	fs.StringVar(&phase, "phase", "", "Filter by run phase")
	fs.IntVar(&tier, "tier", -1, "Filter by execution tier (0 or 1)")
	fs.StringVar(&prState, "pr-state", "", "Filter by pull request state")
	fs.StringVar(&since, "since", "", "Filter by start window (for example 24h, 7d or RFC3339)")
	fs.IntVar(&limit, "limit", 0, "Maximum number of runs to return (1-500)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if fs.NArg() > 0 {
		return fmt.Errorf("runs list accepts no positional arguments, got %q", fs.Arg(0))
	}

	filter := RunListFilter{
		Policy:  policy,
		Phase:   phase,
		PRState: prState,
		Since:   since,
		Limit:   limit,
	}
	if tier >= 0 {
		t := tier
		filter.Tier = &t
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		res, raw, err := client.ListRuns(ctx, filter)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatRunsList(opts.Stdout, res.Items)
	})
}

func runRunsGet(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	id, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl runs get", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	id, err := requireSingleArg("run id", id, fs.Args())
	if err != nil {
		return err
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		detail, raw, err := client.GetRun(ctx, id)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatRunDetail(opts.Stdout, detail)
	})
}

func runRunsWatch(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	id, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl runs watch", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var afterID int64
	fs.Int64Var(&afterID, "after-id", 0, "Replay persisted events strictly after this event ID")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	id, err := requireSingleArg("run id", id, fs.Args())
	if err != nil {
		return err
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		watchCtx := ctx
		var cancel context.CancelFunc
		if gcfg.timeoutSet && gcfg.timeout > 0 {
			watchCtx, cancel = context.WithTimeout(ctx, gcfg.timeout)
			defer cancel()
		}

		return client.WatchRun(watchCtx, id, afterID, func(ev RunEvent) error {
			if gcfg.jsonOutput {
				raw, marshalErr := json.Marshal(ev)
				if marshalErr != nil {
					return marshalErr
				}
				return fprintf(opts.Stdout, "%s\n", raw)
			}
			return formatWatchEvent(opts.Stdout, ev)
		})
	})
}

func runRunsDiff(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	id, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl runs diff", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	id, err := requireSingleArg("run id", id, fs.Args())
	if err != nil {
		return err
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		diffRes, err := client.GetRunDiff(ctx, id)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeJSON(opts.Stdout, diffRes)
		}
		if _, err := io.WriteString(opts.Stdout, diffRes.Diff); err != nil {
			return err
		}
		if diffRes.Diff != "" && !strings.HasSuffix(diffRes.Diff, "\n") {
			return fprintf(opts.Stdout, "\n")
		}
		return nil
	})
}

func runRunsTrigger(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	policy, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl runs trigger", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		namespace string
		dryRun    bool
		dedupeKey string
		inputStr  string
		inputFile string
		syncMode  bool
	)
	fs.StringVar(&namespace, "namespace", "", "Target Automation namespace")
	fs.BoolVar(&dryRun, "dry-run", false, "Run without mutating external systems")
	fs.StringVar(&dedupeKey, "dedupe-key", "", "Explicit deduplication key")
	fs.StringVar(&inputStr, "input", "", "Inline JSON input object")
	fs.StringVar(&inputFile, "input-file", "", "Path to a JSON input file")
	fs.BoolVar(&syncMode, "sync", false, "Execute synchronously via POST /v1/invoke/{policy}")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	policy, err := requireSingleArg("policy name", policy, fs.Args())
	if err != nil {
		return err
	}

	rawInput, err := loadInputJSON(inputStr, inputFile)
	if err != nil {
		return err
	}

	if syncMode {
		overrideTimeout := time.Duration(0)
		timeoutSeconds := 0
		if gcfg.timeoutSet {
			timeoutSeconds = int(gcfg.timeout.Seconds())
			if timeoutSeconds < 1 {
				timeoutSeconds = 1
			}
		} else {
			overrideTimeout = defaultSyncInvokeTimeout
		}
		return withController(ctx, gcfg, opts, "", "", overrideTimeout, func(client *Client) error {
			resp, raw, err := client.InvokePolicy(ctx, policy, InvokeRequest{
				Namespace:      namespace,
				Input:          rawInput,
				DryRun:         dryRun,
				DedupeKey:      dedupeKey,
				TimeoutSeconds: timeoutSeconds,
			})
			if err != nil {
				return err
			}
			if gcfg.jsonOutput {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatInvokeResponse(opts.Stdout, resp)
		})
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		resp, raw, err := client.TriggerRun(ctx, policy, TriggerRunRequest{
			Namespace: namespace,
			Input:     rawInput,
			DryRun:    dryRun,
			DedupeKey: dedupeKey,
		})
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatTriggerResponse(opts.Stdout, resp)
	})
}

func runRunsCancel(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	id, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl runs cancel", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	id, err := requireSingleArg("run id", id, fs.Args())
	if err != nil {
		return err
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		resp, raw, err := client.CancelRun(ctx, id)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatCancelResponse(opts.Stdout, resp)
	})
}

func runRunsRetry(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	id, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl runs retry", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	id, err := requireSingleArg("run id", id, fs.Args())
	if err != nil {
		return err
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		resp, raw, err := client.RetryRun(ctx, id)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatTriggerResponse(opts.Stdout, resp)
	})
}

func runRunsApproval(ctx context.Context, args []string, gcfg *globalConfig, opts Options, approve bool) error {
	verb := "reject"
	if approve {
		verb = "approve"
	}
	id, flagArgs := extractLeadingPositional(args)
	fs := flag.NewFlagSet("faberctl runs "+verb, flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		actor   string
		comment string
	)
	fs.StringVar(&actor, "actor", "", "Operator identity recorded on the approval decision")
	fs.StringVar(&comment, "comment", "", "Optional rationale recorded on the approval decision")

	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	id, err := requireSingleArg("run id", id, fs.Args())
	if err != nil {
		return err
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		req := ApprovalDecisionRequest{Actor: actor, Comment: comment}
		var (
			resp *ApprovalDecisionResponse
			raw  json.RawMessage
		)
		if approve {
			resp, raw, err = client.ApproveRun(ctx, id, req)
		} else {
			resp, raw, err = client.RejectRun(ctx, id, req)
		}
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatApprovalDecision(opts.Stdout, resp)
	})
}

func runPolicies(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printPoliciesUsage(opts.Stderr)
		return errors.New("policies subcommand is required (list)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printPoliciesUsage(opts.Stdout)
		return nil
	case "list":
		fs := flag.NewFlagSet("faberctl automations list", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var namespace string
		fs.StringVar(&namespace, "namespace", "", "Filter by Kubernetes namespace")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("policies list accepts no positional arguments, got %q", fs.Arg(0))
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			res, raw, err := client.ListPolicies(ctx, namespace)
			if err != nil {
				return err
			}
			if gcfg.jsonOutput {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatPoliciesList(opts.Stdout, res.Items)
		})
	default:
		printPoliciesUsage(opts.Stderr)
		return fmt.Errorf("unknown policies subcommand %q", action)
	}
}

func runRepos(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printReposUsage(opts.Stderr)
		return errors.New("repos subcommand is required (list)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printReposUsage(opts.Stdout)
		return nil
	case "list":
		fs := flag.NewFlagSet("faberctl repos list", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var namespace string
		fs.StringVar(&namespace, "namespace", "", "Filter by Kubernetes namespace")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("repos list accepts no positional arguments, got %q", fs.Arg(0))
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			res, raw, err := client.ListRepositories(ctx, namespace)
			if err != nil {
				return err
			}
			if gcfg.jsonOutput {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatRepositoriesList(opts.Stdout, res.Items)
		})
	default:
		printReposUsage(opts.Stderr)
		return fmt.Errorf("unknown repos subcommand %q", action)
	}
}

func runAudit(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printAuditUsage(opts.Stderr)
		return errors.New("audit subcommand is required (export)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printAuditUsage(opts.Stdout)
		return nil
	case "export":
		fs := flag.NewFlagSet("faberctl audit export", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var (
			policy    string
			namespace string
			eventType string
			since     string
			limit     int
			format    string
		)
		fs.StringVar(&policy, "policy", "", "Filter by Automation name")
		fs.StringVar(&namespace, "namespace", "", "Filter by Kubernetes namespace")
		fs.StringVar(&eventType, "type", "", "Filter by audit event type")
		fs.StringVar(&since, "since", "", "Filter events at or after RFC3339 timestamp or duration (for example 24h)")
		fs.IntVar(&limit, "limit", 0, "Maximum number of audit events to return")
		fs.StringVar(&format, "format", "jsonl", "Output format (jsonl or table)")

		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("audit export accepts no positional arguments, got %q", fs.Arg(0))
		}

		normFormat := strings.ToLower(strings.TrimSpace(format))
		if normFormat != "jsonl" && normFormat != "table" {
			return fmt.Errorf("unsupported --format %q (expected jsonl or table)", format)
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			filter := AuditFilter{
				Policy:    policy,
				Namespace: namespace,
				EventType: eventType,
				Since:     since,
				Limit:     limit,
			}

			if gcfg.jsonOutput {
				_, raw, err := client.ExportAudit(ctx, filter)
				if err != nil {
					return err
				}
				return writeRawJSON(opts.Stdout, raw)
			}

			if normFormat == "jsonl" {
				raw, err := client.ExportAuditJSONL(ctx, filter)
				if err != nil {
					return err
				}
				if _, err := opts.Stdout.Write(raw); err != nil {
					return err
				}
				return nil
			}

			res, _, err := client.ExportAudit(ctx, filter)
			if err != nil {
				return err
			}
			return formatAuditTable(opts.Stdout, res.Items)
		})
	default:
		printAuditUsage(opts.Stderr)
		return fmt.Errorf("unknown audit subcommand %q", action)
	}
}

func loadInputJSON(inline, filePath string) (json.RawMessage, error) {
	inline = strings.TrimSpace(inline)
	filePath = strings.TrimSpace(filePath)
	if inline != "" && filePath != "" {
		return nil, errors.New("--input and --input-file cannot be used together")
	}
	if inline == "" && filePath == "" {
		return nil, nil
	}

	var raw []byte
	if filePath != "" {
		data, err := os.ReadFile(filePath) // #nosec G304 -- operator-supplied JSON input file path
		if err != nil {
			return nil, fmt.Errorf("read input file: %w", err)
		}
		raw = data
	} else {
		raw = []byte(inline)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("input must be valid JSON")
	}
	return json.RawMessage(trimmed), nil
}

// extractLeadingPositional allows both "runs get <id> --json" and "runs get --json <id>".
func extractLeadingPositional(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func requireSingleArg(label, leading string, remaining []string) (string, error) {
	all := make([]string, 0, len(remaining)+1)
	if leading != "" {
		all = append(all, leading)
	}
	all = append(all, remaining...)
	if len(all) == 0 {
		return "", fmt.Errorf("%s is required", label)
	}
	if len(all) > 1 {
		return "", fmt.Errorf("expected a single %s, got %d arguments", label, len(all))
	}
	val := strings.TrimSpace(all[0])
	if val == "" {
		return "", fmt.Errorf("%s is required", label)
	}
	return val, nil
}

func envValue(lookup func(string) (string, bool), key string) string {
	if v, ok := lookup(key); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func writeUsage(w io.Writer, msg string) {
	if _, err := io.WriteString(w, msg); err != nil {
		return
	}
}

func runPauseOrResume(ctx context.Context, args []string, gcfg *globalConfig, opts Options, pause bool) error {
	name := "resume"
	if pause {
		name = "pause"
	}
	fs := flag.NewFlagSet("faberctl "+name, flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		all    bool
		reason string
	)
	fs.BoolVar(&all, "all", false, "Apply global kill switch across all policies and namespaces")
	fs.StringVar(&reason, "reason", "", "Optional operator reason recorded in the audit log")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	if fs.NArg() > 0 {
		return fmt.Errorf("%s accepts no positional arguments, got %q", name, fs.Arg(0))
	}
	if !all {
		return fmt.Errorf("--all is required to %s the global kill switch", name)
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		state, raw, err := client.SetSystemPause(ctx, SystemPauseRequest{
			Paused: pause,
			Reason: strings.TrimSpace(reason),
		})
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatSystemPauseState(opts.Stdout, state)
	})
}

func runCircuit(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printCircuitUsage(opts.Stderr)
		return errors.New("circuit subcommand is required (reset)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printCircuitUsage(opts.Stdout)
		return nil
	case "reset":
		return runCircuitReset(ctx, rest, gcfg, opts)
	default:
		printCircuitUsage(opts.Stderr)
		return fmt.Errorf("unknown circuit subcommand %q", action)
	}
}

func runCircuitReset(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	var leading string
	rem := args
	if len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
		leading = rem[0]
		rem = rem[1:]
	}

	fs := flag.NewFlagSet("faberctl circuit reset", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var namespace string
	fs.StringVar(&namespace, "namespace", "", "Namespace of the Automation resource")

	if err := fs.Parse(rem); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	var targets []string
	if strings.TrimSpace(leading) != "" {
		targets = append(targets, strings.TrimSpace(leading))
	}
	for _, arg := range fs.Args() {
		if trimmed := strings.TrimSpace(arg); trimmed != "" {
			targets = append(targets, trimmed)
		}
	}
	if len(targets) != 1 {
		return errors.New("circuit reset requires <automation>")
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		resp, raw, err := client.ResetCircuit(ctx, targets[0], namespace)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatCircuitReset(opts.Stdout, resp)
	})
}

func runTrust(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printTrustUsage(opts.Stderr)
		return errors.New("trust subcommand is required (promote)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printTrustUsage(opts.Stdout)
		return nil
	case "promote":
		return runTrustPromote(ctx, rest, gcfg, opts)
	default:
		printTrustUsage(opts.Stderr)
		return fmt.Errorf("unknown trust subcommand %q", action)
	}
}

func runTrustPromote(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	var leading string
	rem := args
	if len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
		leading = rem[0]
		rem = rem[1:]
	}

	fs := flag.NewFlagSet("faberctl trust promote", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		namespace  string
		actionName string
		level      string
		reason     string
	)
	fs.StringVar(&namespace, "namespace", "", "Namespace of the Automation resource")
	fs.StringVar(&actionName, "action", "", "Specific Playbook action name to promote (optional)")
	fs.StringVar(&level, "level", "", "Target trust level (HITL, AITL, or Auto; defaults to Automation spec.trust)")
	fs.StringVar(&reason, "reason", "", "Optional rationale recorded in status and audit log")

	if err := fs.Parse(rem); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	var targets []string
	if strings.TrimSpace(leading) != "" {
		targets = append(targets, strings.TrimSpace(leading))
	}
	for _, arg := range fs.Args() {
		if trimmed := strings.TrimSpace(arg); trimmed != "" {
			targets = append(targets, trimmed)
		}
	}
	if len(targets) != 1 {
		return errors.New("trust promote requires <automation>")
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		resp, raw, err := client.PromoteTrust(ctx, targets[0], PromoteTrustRequest{
			Namespace: namespace,
			Action:    actionName,
			Level:     level,
			Reason:    reason,
		})
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatTrustPromote(opts.Stdout, resp)
	})
}

func runScorecard(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	fs := flag.NewFlagSet("faberctl scorecard", flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var (
		days        int
		namespace   string
		kubeContext string
	)
	fs.IntVar(&days, "days", 7, "Rolling lookback window in days (1 to 365)")
	fs.StringVar(&namespace, "namespace", "", "Filter by Kubernetes namespace and forward to that namespace (default faber for the connection)")
	fs.StringVar(&kubeContext, "context", gcfg.kubeContext, "Kubernetes context for the controller connection")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)
	outFormat := strings.ToLower(strings.TrimSpace(gcfg.output))
	if outFormat == "markdown" || outFormat == "md" {
		gcfg.outputErr = nil
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("scorecard accepts no positional arguments, got %q", fs.Arg(0))
	}
	if days < 1 || days > 365 {
		return fmt.Errorf("--days must be between 1 and 365")
	}

	return withController(ctx, gcfg, opts, namespace, kubeContext, 0, func(client *Client) error {
		return writeScorecard(ctx, client, opts, gcfg, outFormat, days, namespace)
	})
}

func writeScorecard(ctx context.Context, client *Client, opts Options, gcfg *globalConfig, outFormat string, days int, namespace string) error {
	if gcfg.jsonOutput {
		outFormat = "json"
	}
	switch outFormat {
	case "", "text", "table":
		card, _, err := client.GetScorecard(ctx, days, namespace)
		if err != nil {
			return err
		}
		return formatScorecard(opts.Stdout, card)
	case "json":
		_, raw, err := client.GetScorecard(ctx, days, namespace)
		if err != nil {
			return err
		}
		return writeRawJSON(opts.Stdout, raw)
	case "markdown", "md":
		md, err := client.GetScorecardMarkdown(ctx, days, namespace)
		if err != nil {
			return err
		}
		_, err = io.WriteString(opts.Stdout, md)
		return err
	default:
		return fmt.Errorf("invalid -o output format %q for scorecard (expected text, json, or markdown)", gcfg.output)
	}
}

func parseOutputFormat(raw string, globalJSON bool) (bool, error) {
	if globalJSON {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "table", "text":
		return false, nil
	case "json":
		return true, nil
	default:
		return false, fmt.Errorf("invalid output format %q (expected text, table or json)", raw)
	}
}

func runClusters(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printClustersUsage(opts.Stderr)
		return errors.New("clusters subcommand is required (list)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printClustersUsage(opts.Stdout)
		return nil
	case "list":
		fs := flag.NewFlagSet("faberctl clusters list", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var namespace string
		fs.StringVar(&namespace, "namespace", "", "Filter by Kubernetes namespace")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("clusters list accepts no positional arguments, got %q", fs.Arg(0))
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			items, raw, err := client.ListClusters(ctx, namespace)
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatClustersList(opts.Stdout, items)
		})
	default:
		printClustersUsage(opts.Stderr)
		return fmt.Errorf("unknown clusters subcommand %q", action)
	}
}

func runFleet(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printFleetUsage(opts.Stderr)
		return errors.New("fleet subcommand is required (clusters, runs, approve, reject)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printFleetUsage(opts.Stdout)
		return nil
	case "clusters":
		fs := flag.NewFlagSet("faberctl fleet clusters", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("fleet clusters accepts no positional arguments, got %q", fs.Arg(0))
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			items, raw, err := client.ListFleetClusters(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatFleetClustersList(opts.Stdout, items)
		})
	case "runs":
		fs := flag.NewFlagSet("faberctl fleet runs", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var (
			clusterID string
			status    string
			policy    string
			namespace string
			limit     int
		)
		fs.StringVar(&clusterID, "cluster", "", "Filter by spoke cluster ID")
		fs.StringVar(&status, "status", "", "Filter by run phase")
		fs.StringVar(&policy, "policy", "", "Filter by Automation name")
		fs.StringVar(&namespace, "namespace", "", "Filter by Kubernetes namespace")
		fs.IntVar(&limit, "limit", 0, "Maximum number of fleet runs to return")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("fleet runs accepts no positional arguments, got %q", fs.Arg(0))
		}
		if limit < 0 {
			return errors.New("--limit must be non-negative")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			items, raw, err := client.ListFleetRuns(ctx, FleetRunsFilter{
				Cluster:   clusterID,
				Status:    status,
				Policy:    policy,
				Namespace: namespace,
				Limit:     limit,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatFleetRunsList(opts.Stdout, items)
		})
	case "approve":
		return runFleetDecision(ctx, rest, gcfg, opts, true)
	case "reject":
		return runFleetDecision(ctx, rest, gcfg, opts, false)
	default:
		printFleetUsage(opts.Stderr)
		return fmt.Errorf("unknown fleet subcommand %q", action)
	}
}

func runFleetDecision(ctx context.Context, args []string, gcfg *globalConfig, opts Options, approve bool) error {
	verb := "reject"
	if approve {
		verb = "approve"
	}

	var leading []string
	rem := args
	for len(leading) < 2 && len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
		leading = append(leading, rem[0])
		rem = rem[1:]
	}

	fs := flag.NewFlagSet("faberctl fleet "+verb, flag.ContinueOnError)
	fs.SetOutput(opts.Stderr)
	registerGlobalFlags(fs, gcfg)

	var reason string
	fs.StringVar(&reason, "reason", "", "Optional review reason or comment")
	if err := fs.Parse(rem); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	markTimeoutIfSet(fs, gcfg)

	positionals := make([]string, 0, len(leading)+fs.NArg())
	positionals = append(positionals, leading...)
	positionals = append(positionals, fs.Args()...)
	if len(positionals) != 2 {
		return fmt.Errorf("fleet %s requires <cluster-id> <run-id>", verb)
	}
	clusterID := strings.TrimSpace(positionals[0])
	runID := strings.TrimSpace(positionals[1])
	if clusterID == "" || runID == "" {
		return fmt.Errorf("fleet %s requires non-empty <cluster-id> <run-id>", verb)
	}

	return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
		cmd, raw, err := client.DecideFleetRun(ctx, clusterID, runID, approve, reason)
		if err != nil {
			return err
		}
		if gcfg.jsonOutput {
			return writeRawJSON(opts.Stdout, raw)
		}
		return formatFleetCommand(opts.Stdout, cmd)
	})
}

func printRootUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl [global flags] <command> [subcommand] [flags]

Global flags:
  --server <url>        Faber API base URL (env FABER_SERVER, otherwise auto port-forward)
  --controller-namespace <name>  Controller Service namespace (default faber)
  --kube-context <name> Kubernetes context for the controller connection (default current context)
  --token <token>       Optional Bearer token (default env FABER_TOKEN)
  -o text|json          Output format, json is the same as --json
  --json                Emit machine-readable JSON output
  --timeout <duration>  HTTP request timeout (default 30s)

Commands:
  version               Print CLI version and query /api/v1/health (use --client for offline output)
  pilot [clean]         Run a read-only Pod readiness pilot or remove its resources
  status                Summarize controller, autonomy, sandbox, Connector and Automation health (--wait)
  doctor                Diagnose controller and resource readiness (use --live to check credentials)
  observe               Stream live runs, verdicts and trust decisions
  proba                 Port-forward the Proba web console and print its URL (alias ui)
  overview              Show compact fleet summary
  runs                  Inspect, stream, trigger, cancel, approve or reject runs
  automations           List Automation resources (alias: policies)
  repos                 List Repository resources
  clusters              List TargetCluster resources
  fleet                 Inspect federated spoke clusters and queue remote decisions
  audit                 Export immutable governance audit logs
  pause                 Pause all runs via the global kill switch (--all)
  resume                Resume runs via the global kill switch (--all)
  circuit               Reset an open Automation circuit breaker
  scorecard             Show Shadow Mode runs, proposed actions and cost summary
  memory                List, search, and cascading-forget operational memory entries
  upgrades              List soaking upgrades, quarantine versions, and trigger immediate upgrades
  catalog               Search, inspect, install, diff, upgrade, validate, test, build, and publish catalog packs
  init                  Scaffold GitOps onboarding manifests and Helm install snippet
  help                  Show this usage summary
`)
}

func printRunsUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl runs <subcommand> [args] [flags]

Subcommands:
  list [--policy] [--phase] [--tier] [--pr-state] [--since] [--limit]
  get <id>
  watch <id> [--after-id]
  diff <id>
  trigger <policy> [--namespace] [--dry-run] [--dedupe-key] [--input '{}'] [--input-file path] [--sync]
  retry <id>
  cancel <id>
  approve <id> [--actor] [--comment]
  reject <id> [--actor] [--comment]
`)
}

func printPoliciesUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl automations list [--namespace <ns>]
`)
}

func printReposUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl repos list [--namespace <ns>]
`)
}

func printClustersUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl clusters list [--namespace <ns>] [-o table|json]
`)
}

func printFleetUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl fleet <subcommand> [args] [flags]

Subcommands:
  clusters [-o table|json]
  runs [--cluster <id>] [--status <status>] [--policy <name>] [--namespace <ns>] [--limit <n>] [-o table|json]
  approve <cluster-id> <run-id> [--reason <text>]
  reject <cluster-id> <run-id> [--reason <text>]
`)
}

func printAuditUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl audit export [--policy <name>] [--namespace <ns>] [--type <eventType>] [--since <RFC3339|duration>] [--limit <n>] [--format jsonl|table]
`)
}

func printCircuitUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl circuit <subcommand> [args] [flags]

Subcommands:
  reset <automation> [--namespace <ns>]
`)
}

func printTrustUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl trust <subcommand> [args] [flags]

Subcommands:
  promote <automation> [--namespace <ns>] [--action <name>] [--level HITL|AITL|Auto] [--reason <text>]
`)
}

func runMemory(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printMemoryUsage(opts.Stderr)
		return errors.New("memory subcommand is required (list, search, or forget)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printMemoryUsage(opts.Stdout)
		return nil
	case "list":
		fs := flag.NewFlagSet("faberctl memory list", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var (
			namespace     string
			tier          string
			automation    string
			includeBronze bool
			limit         int
		)
		fs.StringVar(&namespace, "namespace", "", "Filter by owning Automation tenant namespace")
		fs.StringVar(&tier, "tier", "", "Filter by memory tier (gold, silver, or bronze)")
		fs.StringVar(&automation, "automation", "", "Filter by Automation name")
		fs.BoolVar(&includeBronze, "include-bronze", true, "Include quarantined Bronze entries in output")
		fs.IntVar(&limit, "limit", 0, "Maximum number of memory entries to return (1 to 500)")

		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("memory list accepts no positional arguments, got %q", fs.Arg(0))
		}
		if limit < 0 || limit > 500 {
			return errors.New("--limit must be between 0 and 500")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			resp, raw, err := client.ListMemory(ctx, MemoryQueryOptions{
				Namespace:     namespace,
				Tier:          tier,
				Automation:    automation,
				IncludeBronze: &includeBronze,
				Limit:         limit,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatMemoryList(opts.Stdout, resp)

		})
	case "search":
		var leading string
		rem := rest
		if len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
			leading = rem[0]
			rem = rem[1:]
		}

		fs := flag.NewFlagSet("faberctl memory search", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var (
			namespace     string
			tier          string
			automation    string
			includeBronze bool
			limit         int
		)
		fs.StringVar(&namespace, "namespace", "", "Filter by owning Automation tenant namespace")
		fs.StringVar(&tier, "tier", "", "Filter by memory tier (gold, silver, or bronze)")
		fs.StringVar(&automation, "automation", "", "Filter by Automation name")
		fs.BoolVar(&includeBronze, "include-bronze", true, "Include quarantined Bronze entries in search results")
		fs.IntVar(&limit, "limit", 0, "Maximum number of memory entries to return (1 to 500)")

		if err := fs.Parse(rem); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)

		queryParts := make([]string, 0, 1+fs.NArg())
		if strings.TrimSpace(leading) != "" {
			queryParts = append(queryParts, strings.TrimSpace(leading))
		}
		for _, arg := range fs.Args() {
			if trimmed := strings.TrimSpace(arg); trimmed != "" {
				queryParts = append(queryParts, trimmed)
			}
		}
		query := strings.Join(queryParts, " ")
		if query == "" {
			return errors.New("memory search requires <query>")
		}
		if limit < 0 || limit > 500 {
			return errors.New("--limit must be between 0 and 500")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			resp, raw, err := client.ListMemory(ctx, MemoryQueryOptions{
				Namespace:     namespace,
				Query:         query,
				Tier:          tier,
				Automation:    automation,
				IncludeBronze: &includeBronze,
				Limit:         limit,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatMemoryList(opts.Stdout, resp)

		})
	case "forget":
		var leading string
		rem := rest
		if len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
			leading = rem[0]
			rem = rem[1:]
		}

		fs := flag.NewFlagSet("faberctl memory forget", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		if err := fs.Parse(rem); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)

		var ids []string
		if strings.TrimSpace(leading) != "" {
			ids = append(ids, strings.TrimSpace(leading))
		}
		for _, arg := range fs.Args() {
			if trimmed := strings.TrimSpace(arg); trimmed != "" {
				ids = append(ids, trimmed)
			}
		}
		if len(ids) != 1 {
			return errors.New("memory forget requires <id>")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			resp, raw, err := client.ForgetMemory(ctx, ids[0])
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatMemoryDelete(opts.Stdout, resp)

		})
	default:
		printMemoryUsage(opts.Stderr)
		return fmt.Errorf("unknown memory subcommand %q", action)
	}
}

func printMemoryUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl memory <subcommand> [args] [flags]

Subcommands:
  list [--namespace <ns>] [--tier gold|silver|bronze] [--automation <name>] [--include-bronze=true|false] [--limit <n>]
  search <query> [--namespace <ns>] [--tier gold|silver|bronze] [--automation <name>] [--include-bronze=true|false] [--limit <n>]
  forget <id>
`)
}
