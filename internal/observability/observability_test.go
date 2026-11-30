package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestMetricsAllTenFamiliesRegistered(t *testing.T) {
	m := NewMetrics()

	m.IncActiveRuns("ops-hygiene", 1)
	m.RecordRunCompleted("ops-hygiene", "Succeeded", 1, "cron", 12*time.Second, 4)
	m.AddTokens("ops-hygiene", "deepseek", TokenKindInput, 1000)
	m.AddTokens("ops-hygiene", "deepseek", TokenKindCached, 700)
	m.AddTokens("ops-hygiene", "deepseek", TokenKindOutput, 250)
	m.AddTokens("ops-hygiene", "deepseek", TokenKindReasoning, 90)
	m.AddCostUSD("ops-hygiene", "deepseek", 0.012)
	m.IncToolCall("ops-hygiene", "prometheus_query", "ok")
	m.IncPolicyDenial("ops-hygiene", DenialReasonGPUPodProtected)
	m.ObserveSandboxDuration("ops-hygiene", "passed", 5*time.Second)
	m.IncPR("ops-hygiene", PRActionOpened, true)
	m.IncPR("ops-hygiene", PRActionClosed, false)
	m.IncPRFeedbackRun("ops-hygiene", PRFeedbackOutcomeTriggered)
	m.IncApproval("ops-hygiene", "approved")
	m.IncWaitingApprovals("ops-hygiene")
	m.DecWaitingApprovals("ops-hygiene")
	m.IncCircuitBreakerTrip("ops-hygiene", CircuitBreakerScopeGlobal, CircuitBreakerReasonSpendCap24h)
	m.AddStorePrunedRuns(5)
	m.IncNotification("ops-hygiene", "matrix", "waiting_approval", NotificationStatusSent)
	m.IncTriggerDropped("ops-hygiene", TriggerDropReasonQueueFull)
	m.IncTriggerDropped("ops-hygiene", TriggerDropReasonConditionCleared)
	m.ObserveExtractDiffDuration("ops-hygiene", 250*time.Millisecond)
	m.IncVerifierVerdict("ops-hygiene", VerifierVerdictApproved)
	m.IncVerifierVerdict("ops-hygiene", VerifierVerdictRejected)
	m.IncVerifierVerdict("ops-hygiene", VerifierVerdictError)
	m.DecActiveRuns("ops-hygiene", 1)

	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather failed: %v", err)
	}

	got := make(map[string]bool, len(families))
	for _, f := range families {
		got[f.GetName()] = true
	}

	want := []string{
		"faber_runs_total",
		"faber_run_duration_seconds",
		"faber_run_steps",
		"faber_tokens_total",
		"faber_cost_usd_total",
		"faber_tool_calls_total",
		"faber_policy_denials_total",
		"faber_sandbox_duration_seconds",
		"faber_prs_total",
		"faber_active_runs",
		"faber_approvals_total",
		"faber_waiting_approvals",
		"faber_circuit_breaker_trips_total",
		"faber_store_pruned_runs_total",
		"faber_notifications_total",
		"faber_pr_feedback_runs_total",
		"faber_triggers_dropped_total",
		"faber_extract_diff_duration_seconds",
		"faber_verifier_verdicts_total",
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("expected Prometheus metric family %q to be registered", name)
		}
	}

	// Verify /metrics HTTP handler renders Prometheus exposition format.
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, name := range want {
		if !strings.Contains(body, name) {
			t.Errorf("GET /metrics body missing %q", name)
		}
	}
}

func TestStructuredLoggerWithRunAndTraceContext(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(&buf, slog.LevelDebug)

	tp := sdktrace.NewTracerProvider()
	defer func() {
		if err := tp.Shutdown(context.Background()); err != nil {
			t.Errorf("tp.Shutdown failed: %v", err)
		}
	}()

	ctx, span := tp.Tracer("test").Start(context.Background(), "remediation-run")
	defer span.End()

	runLogger := WithRunContext(logger, ctx, RunLogAttrs{
		RunID:     "run-123",
		Policy:    "ops-hygiene",
		DedupeKey: "silences.yaml",
		Step:      3,
	})
	runLogger.Info("step finished")

	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("log output is not valid JSON: %v\nraw: %s", err, buf.String())
	}

	if record["run_id"] != "run-123" {
		t.Errorf("run_id = %v, want run-123", record["run_id"])
	}
	if record["policy"] != "ops-hygiene" {
		t.Errorf("policy = %v, want ops-hygiene", record["policy"])
	}
	if record["dedupe_key"] != "silences.yaml" {
		t.Errorf("dedupe_key = %v, want silences.yaml", record["dedupe_key"])
	}
	if record["step"] != float64(3) {
		t.Errorf("step = %v, want 3", record["step"])
	}
	wantTraceID := span.SpanContext().TraceID().String()
	if record["trace_id"] != wantTraceID {
		t.Errorf("trace_id = %v, want %q", record["trace_id"], wantTraceID)
	}
}

func TestParseLogLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"":        slog.LevelInfo,
		"debug":   slog.LevelDebug,
		"INFO":    slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
	}
	for raw, want := range cases {
		got, err := ParseLogLevel(raw)
		if err != nil {
			t.Fatalf("ParseLogLevel(%q) unexpected error: %v", raw, err)
		}
		if got != want {
			t.Errorf("ParseLogLevel(%q) = %v, want %v", raw, got, want)
		}
	}
	if _, err := ParseLogLevel("verbose"); err == nil {
		t.Fatalf("expected error for unknown log level")
	}
}

func TestInitTracerNoOpWhenEndpointUnset(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")

	tp, shutdown, err := InitTracer(context.Background(), TracerConfig{})
	if err != nil {
		t.Fatalf("InitTracer failed: %v", err)
	}
	if _, ok := tp.(noop.TracerProvider); !ok {
		t.Fatalf("expected noop.TracerProvider when endpoint is unset, got %T", tp)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("noop shutdown failed: %v", err)
	}
}

func TestInitTracerConfiguredEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tp, shutdown, err := InitTracer(context.Background(), TracerConfig{
		ServiceName:    "faber-test",
		ServiceVersion: "v0.0.1-test",
		Endpoint:       srv.URL,
	})
	if err != nil {
		t.Fatalf("InitTracer with endpoint failed: %v", err)
	}
	if _, ok := tp.(*sdktrace.TracerProvider); !ok {
		t.Fatalf("expected *sdktrace.TracerProvider, got %T", tp)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("sdk shutdown failed: %v", err)
	}
}
