package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
)

func TestFormatTurnBudgetNotice(t *testing.T) {
	t.Parallel()

	gov := governor.New(governor.Config{MaxSteps: 10, WallTimeout: 10 * time.Minute})
	if got := formatTurnBudgetNotice(context.Background(), gov); got != "" {
		t.Fatalf("expected empty notice at step 0/10, got %q", got)
	}

	for range 6 {
		gov.RecordTurn(llm.Usage{})
	}
	got := formatTurnBudgetNotice(context.Background(), gov)
	if !strings.Contains(got, "turn 7/10") || !strings.Contains(got, "submit_result") {
		t.Fatalf("expected step budget notice at 60%% threshold, got %q", got)
	}

	govTime := governor.New(governor.Config{MaxSteps: 50, WallTimeout: 10 * time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	gotTime := formatTurnBudgetNotice(ctx, govTime)
	if !strings.Contains(gotTime, "remaining") || !strings.Contains(gotTime, "submit_result") {
		t.Fatalf("expected time budget notice under 2m remaining, got %q", gotTime)
	}
}
