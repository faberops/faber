package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/eval"
)

func TestCLIGoldenFixturesTableAndJSON(t *testing.T) {
	t.Parallel()

	fixturesDir := filepath.Join("..", "..", "test", "eval", "fixtures")

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"--fixtures", fixturesDir}, &stdout, &stderr); err != nil {
		t.Fatalf("run table mode failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"ops-hygiene-expired-silence",
		"ops-hygiene-gpu-guard-denial",
		"ops-hygiene-talos-denial",
		"flux-failure-fixer-manifest-fix",
		"alert-triage-readonly-noop",
		"argocd-sync-fixer",
		"precheck-healthy-noop",
		"codemode-multi-tool",
		"rw-k8s-action-hitl-rollback",
		"active-learning-rules-pr",
		"cross-service-correlation-burst",
		"ownership-acl-multi-approval",
		"multicluster-and-fleet-sync",
		"catalog-rw-recipe-safety-refusal",
		"14/14 passed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("CLI table output missing %q:\n%s", want, out)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), []string{
		"--fixtures", fixturesDir,
		"--json",
		"--model", "minimax/MiniMax-M3.1-Flash",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("run json mode failed: %v\nstderr:\n%s", err, stderr.String())
	}

	var report eval.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal CLI JSON output: %v\nraw:\n%s", err, stdout.String())
	}
	if report.TotalCases != 14 || report.PassedCases != 14 || report.FailedCases != 0 {
		t.Fatalf("JSON report got %d/%d passed, want 14/14", report.PassedCases, report.TotalCases)
	}
	if report.Model != "minimax/MiniMax-M3.1-Flash" {
		t.Fatalf("JSON report model = %q, want minimax/MiniMax-M3.1-Flash", report.Model)
	}
	for _, c := range report.Cases {
		if c.Model != "minimax/MiniMax-M3.1-Flash" {
			t.Fatalf("case %s model = %q, want minimax/MiniMax-M3.1-Flash", c.Name, c.Model)
		}
	}
}

func TestCLIFilterAndErrorHandling(t *testing.T) {
	t.Parallel()

	fixturesDir := filepath.Join("..", "..", "test", "eval", "fixtures")

	// Filter to a single fixture.
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{
		"--fixtures", fixturesDir,
		"--filter", "gpu-guard",
		"--json",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("filtered run failed: %v", err)
	}
	var report eval.SuiteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode filtered report: %v", err)
	}
	if report.TotalCases != 1 || report.Cases[0].Name != "ops-hygiene-gpu-guard-denial" {
		t.Fatalf("unexpected filtered report: %+v", report)
	}

	// Missing --fixtures flag returns error.
	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), []string{}, &stdout, &stderr); err == nil {
		t.Fatal("expected error when --fixtures is omitted")
	}

	// Unsupported protocol returns error.
	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), []string{
		"--fixtures", fixturesDir,
		"--protocol", "invalid-proto",
	}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for invalid --protocol")
	}

	// Failing assertion fixture returns non-nil error and prints FAIL details.
	tmpDir := t.TempDir()
	failFixture := filepath.Join(tmpDir, "fail-case.yaml")
	polAbs, err := filepath.Abs(filepath.Join("..", "..", "deploy", "home-ops", "faber", "policies", "alert-triage.yaml"))
	if err != nil {
		t.Fatalf("abs policy path: %v", err)
	}
	body := "name: failing-assertion\n" +
		"policyPath: " + polAbs + "\n" +
		"scriptedTurns:\n" +
		"  - toolCalls:\n" +
		"      - name: submit_result\n" +
		"        arguments:\n" +
		"          severity: info\n" +
		"          rootCause: ok\n" +
		"          affectedWorkloads: []\n" +
		"          recommendedAction: none\n" +
		"          summary: ok\n" +
		"          action: noop\n" +
		"assertions:\n" +
		"  expectedAction: notify\n"
	if err := os.WriteFile(failFixture, []byte(body), 0o600); err != nil {
		t.Fatalf("write failing fixture: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	err = run(context.Background(), []string{"--fixtures", failFixture}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected non-nil error when eval assertions fail")
	}
	if !strings.Contains(stdout.String(), "FAIL failing-assertion") {
		t.Fatalf("expected FAIL details in stdout, got:\n%s", stdout.String())
	}
}
