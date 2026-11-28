package eval

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
)

// WriteTable formats a concise human-readable benchmark summary table to w.
func WriteTable(w io.Writer, report *SuiteReport) error {
	if report == nil {
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "CASE\tMODEL\tSTATUS\tSTEPS\tCACHE HIT\tCOST USD\tDURATION\tASSERTIONS"); err != nil {
		return err
	}
	for _, c := range report.Cases {
		status := "PASS"
		if !c.Passed {
			status = "FAIL"
		}
		totalAsserts := c.AssertionsPass + c.AssertionsFail
		if _, err := fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%d\t%.1f%%\t$%.6f\t%dms\t%d/%d\n",
			c.Name,
			c.Model,
			status,
			c.Steps,
			c.CacheHitPct,
			c.CostUSD,
			c.DurationMs,
			c.AssertionsPass,
			totalAsserts,
		); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	mode := "offline-mock"
	if report.LiveMode {
		mode = "live"
	}
	if _, err := fmt.Fprintf(
		w,
		"\nSummary (%s): %d/%d passed, %d steps, avg cache hit %.1f%%, total cost $%.6f, duration %dms\n",
		mode,
		report.PassedCases,
		report.TotalCases,
		report.TotalSteps,
		report.AvgCacheHit,
		report.TotalCostUSD,
		report.DurationMs,
	); err != nil {
		return err
	}

	for _, c := range report.Cases {
		if c.Passed {
			continue
		}
		if _, err := fmt.Fprintf(w, "\nFAIL %s (phase=%s):\n", c.Name, c.Phase); err != nil {
			return err
		}
		if c.Error != "" {
			if _, err := fmt.Fprintf(w, "  error: %s\n", c.Error); err != nil {
				return err
			}
		}
		for _, a := range c.Assertions {
			if !a.Passed {
				if _, err := fmt.Fprintf(w, "  - [%s] %s\n", a.Name, a.Message); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// WriteJSON encodes the SuiteReport as indented JSON for CI and A/B comparisons.
func WriteJSON(w io.Writer, report *SuiteReport) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}
