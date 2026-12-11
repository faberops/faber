package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// UpgradesQueryOptions configures GET /api/v1/upgrades filters.
type UpgradesQueryOptions struct {
	Namespace      string
	Repo           string
	PackageName    string
	Manager        string
	IncludeExpired bool
	Limit          int
}

// UpgradeObservationView is one observation entry returned by GET /api/v1/upgrades.
type UpgradeObservationView struct {
	TenantNamespace    string     `json:"tenantNamespace"`
	Repo               string     `json:"repo"`
	Manager            string     `json:"manager"`
	PackageName        string     `json:"packageName"`
	CurrentVersion     string     `json:"currentVersion,omitempty"`
	Version            string     `json:"version"`
	Digest             string     `json:"digest,omitempty"`
	UpdateType         string     `json:"updateType,omitempty"`
	FirstSeenAt        time.Time  `json:"firstSeenAt"`
	ReleasePublishedAt *time.Time `json:"releasePublishedAt,omitempty"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	SoakStatus         string     `json:"soakStatus"`
	SoakRemainingSec   int64      `json:"soakRemainingSeconds"`
	SoakReadyAt        *time.Time `json:"soakReadyAt,omitempty"`
	ClusterHealth      string     `json:"clusterHealth"`
	PreflightReason    string     `json:"preflightReason,omitempty"`
	ExternallyExposed  bool       `json:"externallyExposed,omitempty"`
	ActiveCVEs         []string   `json:"activeCves,omitempty"`
	BypassSoak         bool       `json:"bypassSoak,omitempty"`
	BypassSoakReason   string     `json:"bypassSoakReason,omitempty"`
	AutomationName     string     `json:"automationName,omitempty"`
}

// UpgradeActiveRunView is one active or open-PR upgrade run returned by GET /api/v1/upgrades.
type UpgradeActiveRunView struct {
	RunID         string    `json:"runId"`
	Name          string    `json:"name"`
	Namespace     string    `json:"namespace"`
	Automation    string    `json:"automation"`
	Repo          string    `json:"repo,omitempty"`
	PackageName   string    `json:"packageName,omitempty"`
	UpdateType    string    `json:"updateType,omitempty"`
	Phase         string    `json:"phase"`
	PRURL         string    `json:"prUrl,omitempty"`
	PRNumber      int       `json:"prNumber,omitempty"`
	PRState       string    `json:"prState,omitempty"`
	PRBranch      string    `json:"prBranch,omitempty"`
	VerdictDigest string    `json:"verdictDigest,omitempty"`
	StartedAt     time.Time `json:"startedAt"`
}

// VersionQuarantineView represents a version quarantine record.
type VersionQuarantineView struct {
	ID              string     `json:"id"`
	TenantNamespace string     `json:"tenantNamespace"`
	Repo            string     `json:"repo"`
	PackageName     string     `json:"packageName"`
	Version         string     `json:"version"`
	Reason          string     `json:"reason,omitempty"`
	RunID           string     `json:"runId,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	ExpiresAt       *time.Time `json:"expiresAt,omitempty"`
}

// UpgradesSummary holds summary counts from GET /api/v1/upgrades.
type UpgradesSummary struct {
	Observations int `json:"observations"`
	Soaking      int `json:"soaking"`
	Ready        int `json:"ready"`
	Deferred     int `json:"deferred"`
	ActiveRuns   int `json:"activeRuns"`
	OpenPRs      int `json:"openPrs"`
	Quarantines  int `json:"quarantines"`
}

// UpgradesListResponse is returned by GET /api/v1/upgrades.
type UpgradesListResponse struct {
	Observations []UpgradeObservationView `json:"observations"`
	ActiveRuns   []UpgradeActiveRunView   `json:"activeRuns"`
	Quarantines  []VersionQuarantineView  `json:"quarantines"`
	Summary      UpgradesSummary          `json:"summary"`
}

// UpgradeQuarantineRequest is sent to POST /api/v1/upgrades/quarantine.
type UpgradeQuarantineRequest struct {
	Namespace   string `json:"namespace,omitempty"`
	Repo        string `json:"repo"`
	PackageName string `json:"packageName"`
	Version     string `json:"version"`
	Reason      string `json:"reason,omitempty"`
	TTL         string `json:"ttl,omitempty"`
}

// UpgradeQuarantineDeleteResponse is returned by DELETE /api/v1/upgrades/quarantine/{id}.
type UpgradeQuarantineDeleteResponse struct {
	Status string `json:"status"`
	ID     string `json:"id"`
}

// UpgradeTriggerRequest is sent to POST /api/v1/upgrades/trigger.
type UpgradeTriggerRequest struct {
	Namespace     string `json:"namespace,omitempty"`
	Automation    string `json:"automation,omitempty"`
	Repo          string `json:"repo,omitempty"`
	PackageName   string `json:"packageName"`
	TargetVersion string `json:"targetVersion,omitempty"`
}

// UpgradeTriggerResponse is returned by POST /api/v1/upgrades/trigger.
type UpgradeTriggerResponse struct {
	Status        string `json:"status"`
	Namespace     string `json:"namespace"`
	Automation    string `json:"automation"`
	RunName       string `json:"runName"`
	PackageName   string `json:"packageName"`
	TargetVersion string `json:"targetVersion,omitempty"`
}

// ListUpgrades calls GET /api/v1/upgrades.
func (c *Client) ListUpgrades(ctx context.Context, opts UpgradesQueryOptions) (*UpgradesListResponse, json.RawMessage, error) {
	q := url.Values{}
	if ns := strings.TrimSpace(opts.Namespace); ns != "" {
		q.Set("namespace", ns)
	}
	if repo := strings.TrimSpace(opts.Repo); repo != "" {
		q.Set("repo", repo)
	}
	if pkg := strings.TrimSpace(opts.PackageName); pkg != "" {
		q.Set("package", pkg)
	}
	if mgr := strings.TrimSpace(opts.Manager); mgr != "" {
		q.Set("manager", mgr)
	}
	if opts.IncludeExpired {
		q.Set("includeExpired", "true")
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	raw, err := c.doJSON(ctx, http.MethodGet, "/api/v1/upgrades", q, nil)
	if err != nil {
		return nil, nil, err
	}
	var out UpgradesListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode upgrades response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// AddUpgradeQuarantine calls POST /api/v1/upgrades/quarantine.
func (c *Client) AddUpgradeQuarantine(ctx context.Context, req UpgradeQuarantineRequest) (*VersionQuarantineView, json.RawMessage, error) {
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/upgrades/quarantine", nil, req)
	if err != nil {
		return nil, nil, err
	}
	var out VersionQuarantineView
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode quarantine response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// DeleteUpgradeQuarantine calls DELETE /api/v1/upgrades/quarantine/{id}.
func (c *Client) DeleteUpgradeQuarantine(ctx context.Context, id string) (*UpgradeQuarantineDeleteResponse, json.RawMessage, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return nil, nil, errors.New("quarantine id is required")
	}
	path := "/api/v1/upgrades/quarantine/" + url.PathEscape(trimmed)
	raw, err := c.doJSON(ctx, http.MethodDelete, path, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	var out UpgradeQuarantineDeleteResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode unquarantine response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

// TriggerUpgrade calls POST /api/v1/upgrades/trigger.
func (c *Client) TriggerUpgrade(ctx context.Context, req UpgradeTriggerRequest) (*UpgradeTriggerResponse, json.RawMessage, error) {
	raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/upgrades/trigger", nil, req)
	if err != nil {
		return nil, nil, err
	}
	var out UpgradeTriggerResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("decode trigger upgrade response: %w", err)
	}
	return &out, json.RawMessage(raw), nil
}

func runUpgrades(ctx context.Context, args []string, gcfg *globalConfig, opts Options) error {
	if len(args) == 0 {
		printUpgradesUsage(opts.Stderr)
		return errors.New("upgrades subcommand is required (list, quarantine, unquarantine, or trigger)")
	}
	action := args[0]
	rest := args[1:]

	switch action {
	case "-h", "--help", "help":
		printUpgradesUsage(opts.Stdout)
		return nil

	case "list":
		fs := flag.NewFlagSet("faberctl upgrades list", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var (
			namespace      string
			repo           string
			packageName    string
			manager        string
			includeExpired bool
			limit          int
		)
		fs.StringVar(&namespace, "namespace", "", "Filter by tenant namespace")
		fs.StringVar(&repo, "repo", "", "Filter by repository slug or name")
		fs.StringVar(&packageName, "package", "", "Filter by package name")
		fs.StringVar(&manager, "manager", "", "Filter by dependency manager")
		fs.BoolVar(&includeExpired, "include-expired", false, "Include expired version quarantines")
		fs.IntVar(&limit, "limit", 0, "Maximum items per section (1 to 1000)")

		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("upgrades list accepts no positional arguments, got %q", fs.Arg(0))
		}
		if limit < 0 || limit > 1000 {
			return errors.New("--limit must be between 0 and 1000")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			resp, raw, err := client.ListUpgrades(ctx, UpgradesQueryOptions{
				Namespace:      namespace,
				Repo:           repo,
				PackageName:    packageName,
				Manager:        manager,
				IncludeExpired: includeExpired,
				Limit:          limit,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatUpgradesList(opts.Stdout, resp)

		})
	case "quarantine":
		fs := flag.NewFlagSet("faberctl upgrades quarantine", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var (
			namespace   string
			repo        string
			packageName string
			version     string
			reason      string
			ttl         string
		)
		fs.StringVar(&namespace, "namespace", "", "Target tenant namespace")
		fs.StringVar(&repo, "repo", "", "Repository slug or name (required)")
		fs.StringVar(&packageName, "package", "", "Package name to quarantine (required)")
		fs.StringVar(&version, "version", "", "Version or digest to quarantine (required)")
		fs.StringVar(&reason, "reason", "", "Operator reason for quarantining this version")
		fs.StringVar(&ttl, "ttl", "", "Optional expiration duration (for example 168h)")

		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("upgrades quarantine accepts no positional arguments, got %q", fs.Arg(0))
		}
		if strings.TrimSpace(repo) == "" {
			return errors.New("--repo is required")
		}
		if strings.TrimSpace(packageName) == "" {
			return errors.New("--package is required")
		}
		if strings.TrimSpace(version) == "" {
			return errors.New("--version is required")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			resp, raw, err := client.AddUpgradeQuarantine(ctx, UpgradeQuarantineRequest{
				Namespace:   namespace,
				Repo:        repo,
				PackageName: packageName,
				Version:     version,
				Reason:      reason,
				TTL:         ttl,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return formatUpgradeQuarantine(opts.Stdout, resp)

		})
	case "unquarantine":
		var leading string
		rem := rest
		if len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
			leading = rem[0]
			rem = rem[1:]
		}

		fs := flag.NewFlagSet("faberctl upgrades unquarantine", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		if err := fs.Parse(rem); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		id := strings.TrimSpace(leading)
		if id == "" && fs.NArg() > 0 {
			id = strings.TrimSpace(fs.Arg(0))
		}
		if id == "" {
			return errors.New("quarantine id is required (usage: faberctl upgrades unquarantine <id>)")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			resp, raw, err := client.DeleteUpgradeQuarantine(ctx, id)
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return fprintf(opts.Stdout, "Removed version quarantine %s (%s)\n", emptyDash(resp.ID), emptyDash(resp.Status))

		})
	case "trigger":
		fs := flag.NewFlagSet("faberctl upgrades trigger", flag.ContinueOnError)
		fs.SetOutput(opts.Stderr)
		registerGlobalFlags(fs, gcfg)

		var (
			namespace     string
			automation    string
			repo          string
			packageName   string
			targetVersion string
		)
		fs.StringVar(&namespace, "namespace", "", "Target tenant namespace")
		fs.StringVar(&automation, "automation", "", "Target Automation name (optional when auto-discoverable)")
		fs.StringVar(&repo, "repo", "", "Repository slug or name")
		fs.StringVar(&packageName, "package", "", "Package name to upgrade immediately (required)")
		fs.StringVar(&targetVersion, "version", "", "Optional target version to pin")

		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		markTimeoutIfSet(fs, gcfg)
		if fs.NArg() > 0 {
			return fmt.Errorf("upgrades trigger accepts no positional arguments, got %q", fs.Arg(0))
		}
		if strings.TrimSpace(packageName) == "" {
			return errors.New("--package is required")
		}
		asJSON, err := parseOutputFormat(gcfg.output, gcfg.jsonOutput)
		if err != nil {
			return err
		}

		return withController(ctx, gcfg, opts, "", "", 0, func(client *Client) error {
			resp, raw, err := client.TriggerUpgrade(ctx, UpgradeTriggerRequest{
				Namespace:     namespace,
				Automation:    automation,
				Repo:          repo,
				PackageName:   packageName,
				TargetVersion: targetVersion,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeRawJSON(opts.Stdout, raw)
			}
			return fprintf(opts.Stdout, "Triggered upgrade run %s/%s for %s (automation: %s)\n",
				emptyDash(resp.Namespace), emptyDash(resp.RunName), emptyDash(resp.PackageName), emptyDash(resp.Automation))

		})
	default:
		printUpgradesUsage(opts.Stderr)
		return fmt.Errorf("unknown upgrades subcommand %q", action)
	}
}

func printUpgradesUsage(w io.Writer) {
	writeUsage(w, `Usage: faberctl upgrades <subcommand> [args] [flags]

Subcommands:
  list [--namespace <ns>] [--repo <repo>] [--package <pkg>] [--manager <mgr>] [--include-expired] [--limit <n>]
  quarantine --repo <repo> --package <pkg> --version <ver> [--namespace <ns>] [--reason <text>] [--ttl <duration>]
  unquarantine <id>
  trigger --package <pkg> [--version <ver>] [--automation <name>] [--repo <repo>] [--namespace <ns>]
`)
}

func formatUpgradesList(w io.Writer, resp *UpgradesListResponse) error {
	if resp == nil {
		return nil
	}
	var err error
	err = errors.Join(err, fprintf(w, "Upgrades summary: observations=%d soaking=%d ready=%d deferred=%d activeRuns=%d openPRs=%d quarantines=%d\n",
		resp.Summary.Observations,
		resp.Summary.Soaking,
		resp.Summary.Ready,
		resp.Summary.Deferred,
		resp.Summary.ActiveRuns,
		resp.Summary.OpenPRs,
		resp.Summary.Quarantines,
	))

	if len(resp.Observations) > 0 {
		err = errors.Join(err, fprintf(w, "\nObservations / Soak Queue:\n"))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		err = errors.Join(err, fprintf(tw, "NAMESPACE\tREPO\tPACKAGE\tVERSION\tSOAK\tHEALTH\tNOTES\n"))
		for _, obs := range resp.Observations {
			soak := obs.SoakStatus
			if obs.SoakRemainingSec > 0 {
				soak = fmt.Sprintf("%s (%s)", obs.SoakStatus, (time.Duration(obs.SoakRemainingSec) * time.Second).String())
			}
			notes := obs.PreflightReason
			if notes == "" && obs.BypassSoakReason != "" {
				notes = "bypass:" + obs.BypassSoakReason
			}
			err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				emptyDash(obs.TenantNamespace),
				emptyDash(obs.Repo),
				emptyDash(obs.PackageName),
				emptyDash(obs.Version),
				emptyDash(soak),
				emptyDash(obs.ClusterHealth),
				emptyDash(notes),
			))
		}
		err = errors.Join(err, tw.Flush())
	}

	if len(resp.ActiveRuns) > 0 {
		err = errors.Join(err, fprintf(w, "\nActive Upgrade Runs:\n"))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		err = errors.Join(err, fprintf(tw, "NAMESPACE\tRUN\tPACKAGE\tPHASE\tPR\n"))
		for _, run := range resp.ActiveRuns {
			pr := "-"
			if run.PRURL != "" {
				pr = run.PRURL
			} else if run.PRNumber > 0 {
				pr = fmt.Sprintf("#%d (%s)", run.PRNumber, run.PRState)
			}
			err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				emptyDash(run.Namespace),
				emptyDash(run.Name),
				emptyDash(run.PackageName),
				emptyDash(run.Phase),
				pr,
			))
		}
		err = errors.Join(err, tw.Flush())
	}

	if len(resp.Quarantines) > 0 {
		err = errors.Join(err, fprintf(w, "\nQuarantined Versions:\n"))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		err = errors.Join(err, fprintf(tw, "ID\tNAMESPACE\tREPO\tPACKAGE\tVERSION\tREASON\n"))
		for _, q := range resp.Quarantines {
			err = errors.Join(err, fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
				emptyDash(q.ID),
				emptyDash(q.TenantNamespace),
				emptyDash(q.Repo),
				emptyDash(q.PackageName),
				emptyDash(q.Version),
				emptyDash(q.Reason),
			))
		}
		err = errors.Join(err, tw.Flush())
	}

	return err
}

func formatUpgradeQuarantine(w io.Writer, q *VersionQuarantineView) error {
	if q == nil {
		return nil
	}
	return fprintf(w, "Quarantined %s@%s in %s/%s (id: %s)\n",
		emptyDash(q.PackageName),
		emptyDash(q.Version),
		emptyDash(q.TenantNamespace),
		emptyDash(q.Repo),
		emptyDash(q.ID),
	)
}
