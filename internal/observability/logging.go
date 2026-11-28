package observability

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// RunLogAttrs carries standard structured logging fields for VictoriaLogs.
type RunLogAttrs struct {
	RunID     string
	Policy    string
	DedupeKey string
	Step      int
}

// NewLogger constructs a JSON slog.Logger writing RFC3339Nano UTC timestamps.
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				if t, ok := a.Value.Any().(time.Time); ok {
					a.Value = slog.StringValue(t.UTC().Format(time.RFC3339Nano))
				}
			}
			return a
		},
	})
	return slog.New(handler)
}

// ParseLogLevel parses debug, info, warn or error into slog.Level.
func ParseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("observability: unknown log level %q", raw)
	}
}

// WithRunContext returns a child logger decorated with run_id, policy,
// dedupe_key, step and trace_id (when ctx carries a valid OpenTelemetry span).
func WithRunContext(logger *slog.Logger, ctx context.Context, attrs RunLogAttrs) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}
	args := make([]any, 0, 10)
	if attrs.RunID != "" {
		args = append(args, slog.String("run_id", attrs.RunID))
	}
	if attrs.Policy != "" {
		args = append(args, slog.String("policy", attrs.Policy))
	}
	if attrs.DedupeKey != "" {
		args = append(args, slog.String("dedupe_key", attrs.DedupeKey))
	}
	if attrs.Step > 0 {
		args = append(args, slog.Int("step", attrs.Step))
	}
	if ctx != nil {
		sc := trace.SpanFromContext(ctx).SpanContext()
		if sc.IsValid() {
			args = append(args, slog.String("trace_id", sc.TraceID().String()))
		}
	}
	return logger.With(args...)
}
