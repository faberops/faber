// Command faber-standalone runs Faber without a Kubernetes cluster, driven by
// YAML settings files (faber.yaml and optional faber.d/*.yaml drop-ins).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/standalone"
)

const (
	defaultConfigPath     = "/etc/faber/faber.yaml"
	defaultHealthcheckURL = "http://127.0.0.1:8080/api/v1/health"
	healthcheckTimeout    = 3 * time.Second
)

var version = "dev"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "faber-standalone: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("faber-standalone", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultCfg := strings.TrimSpace(os.Getenv("FABER_CONFIG"))
	if defaultCfg == "" {
		defaultCfg = defaultConfigPath
	}

	var (
		configPath     string
		validateOnly   bool
		scanOnce       bool
		showVersion    bool
		runHealthcheck bool
		healthcheckURL string
	)
	fs.StringVar(&configPath, "config", defaultCfg, "Path to faber.yaml configuration file (or set FABER_CONFIG)")
	fs.BoolVar(&validateOnly, "validate", false, "Validate configuration and secrets, print summary, and exit")
	fs.BoolVar(&scanOnce, "scan-once", false, "Run every configured dependencyScan trigger once, print JSON summary, and exit")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")
	fs.BoolVar(&runHealthcheck, "healthcheck", false, "Probe the local standalone API health endpoint and exit")
	fs.StringVar(&healthcheckURL, "healthcheck-url", defaultHealthcheckURL, "Health endpoint URL used with --healthcheck")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if showVersion {
		_, err := fmt.Fprintf(stdout, "faber-standalone %s\n", version)
		return err
	}

	if runHealthcheck {
		return probeHealth(context.Background(), healthcheckURL)
	}

	bundle, err := standalone.LoadConfig(configPath)
	if err != nil {
		return err
	}

	if validateOnly {
		_, err := io.WriteString(stdout, bundle.Summary())
		return err
	}

	level, err := observability.ParseLogLevel(bundle.Config.Server.LogLevel)
	if err != nil {
		return err
	}
	logger := observability.NewLogger(stdout, level)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app, err := standalone.NewApp(ctx, bundle, standalone.AppOptions{
		Version: version,
		Logger:  logger,
	})
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := app.Close(); closeErr != nil {
			logger.Error("close standalone app failed", slog.Any("error", closeErr))
		}
	}()

	if scanOnce {
		summaries, scanErr := app.RunScanOnce(ctx)
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if encErr := enc.Encode(map[string]any{"scans": summaries}); encErr != nil {
			return encErr
		}
		return scanErr
	}

	sighupCh := make(chan os.Signal, 1)
	signal.Notify(sighupCh, syscall.SIGHUP)
	defer signal.Stop(sighupCh)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sighupCh:
				logger.Info("received SIGHUP; reloading configuration", slog.String("config", configPath))
				reloadCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				if rErr := app.Reload(reloadCtx, configPath); rErr != nil {
					logger.Error("configuration reload failed; keeping previous config", slog.Any("error", rErr))
				}
				cancel()
			}
		}
	}()

	logger.Info("starting faber-standalone",
		slog.String("version", version),
		slog.String("config", bundle.ConfigPath),
		slog.String("namespace", bundle.Config.Namespace),
		slog.String("api_addr", bundle.Config.Server.APIAddr),
		slog.String("store_driver", bundle.Config.Store.Driver),
		slog.Int("automations", len(bundle.Automations)),
	)

	return app.Start(ctx)
}

func probeHealth(ctx context.Context, rawURL string) (err error) {
	target := strings.TrimSpace(rawURL)
	if target == "" {
		target = defaultHealthcheckURL
	}
	probeCtx, cancel := context.WithTimeout(ctx, healthcheckTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build healthcheck request: %w", err)
	}
	httpClient := &http.Client{Timeout: healthcheckTimeout}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck %s failed: %w", target, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close healthcheck response body: %w", closeErr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s returned HTTP %d", target, resp.StatusCode)
	}
	return nil
}
