package observability

import (
	"errors"
	"fmt"
	"testing"

	"github.com/faberops/faber/internal/engine/governor"
)

func TestCanonicalGraphStagesOrder(t *testing.T) {
	want := []GraphStage{
		StageSense, StageFilter, StageGather, StageWork,
		StageGate, StageDecide, StageAct, StageVerify,
	}
	if len(CanonicalGraphStages) != len(want) {
		t.Fatalf("got %d stages, want %d", len(CanonicalGraphStages), len(want))
	}
	for i := range want {
		if CanonicalGraphStages[i] != want[i] {
			t.Fatalf("stage[%d] = %q, want %q", i, CanonicalGraphStages[i], want[i])
		}
	}
}

func TestClassifyLoopExit(t *testing.T) {
	if got := ClassifyLoopExit(nil); got != LoopExitGreen {
		t.Fatalf("nil err -> %q, want green", got)
	}
	if got := ClassifyLoopExit(fmt.Errorf("wrap: %w", governor.ErrStalled)); got != LoopExitStall {
		t.Fatalf("ErrStalled -> %q, want stall", got)
	}
	if got := ClassifyLoopExit(fmt.Errorf("wrap: %w", governor.ErrLoopDetected)); got != LoopExitStall {
		t.Fatalf("ErrLoopDetected -> %q, want stall", got)
	}
	if got := ClassifyLoopExit(fmt.Errorf("wrap: %w", governor.ErrMaxStepsExceeded)); got != LoopExitBudget {
		t.Fatalf("ErrMaxStepsExceeded -> %q, want budget", got)
	}
	if got := ClassifyLoopExit(errors.New("transport boom")); got != LoopExitError {
		t.Fatalf("generic err -> %q, want error", got)
	}
}
