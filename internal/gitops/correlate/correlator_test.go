package correlate

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCorrelatorDisabledFastPath(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		emitted     []CorrelatedIncident
		absorbedCnt atomic.Int64
	)

	c := New(Config{
		EmitFn: func(_ context.Context, inc CorrelatedIncident) error {
			mu.Lock()
			emitted = append(emitted, inc)
			mu.Unlock()
			return nil
		},
		OnAbsorbed: func(_, _ string) {
			absorbedCnt.Add(1)
		},
	})

	start := time.Now()
	ev := Event{
		PolicyNamespace:   "faber",
		PolicyName:        "db-healer",
		TriggerSource:     "logQuery",
		Signature:         "SQLSTATE 08006",
		ResourceNamespace: "payments",
		ResourceKind:      "Pod",
		ResourceName:      "payments-api-0",
		Summary:           "connection failure to primary postgres",
		ObservedAt:        start.UTC(),
	}
	err := c.Submit(context.Background(), PolicyCorrelationSpec{
		Enabled: false,
		Window:  30 * time.Second,
	}, ev)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Submit disabled: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("disabled fast-path waited unexpectedly: %v", elapsed)
	}
	if c.PendingGroups() != 0 {
		t.Fatalf("PendingGroups = %d, want 0", c.PendingGroups())
	}
	if absorbedCnt.Load() != 0 {
		t.Fatalf("OnAbsorbed calls = %d, want 0", absorbedCnt.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 1 {
		t.Fatalf("emitted len = %d, want 1", len(emitted))
	}
	inc := emitted[0]
	if inc.AbsorbedCount != 0 {
		t.Fatalf("AbsorbedCount = %d, want 0", inc.AbsorbedCount)
	}
	if inc.PrimaryEvent.ResourceName != "payments-api-0" {
		t.Fatalf("PrimaryEvent.ResourceName = %q, want payments-api-0", inc.PrimaryEvent.ResourceName)
	}
	if len(inc.AffectedWorkloads) != 1 || inc.AffectedWorkloads[0] != "payments/Pod/payments-api-0" {
		t.Fatalf("AffectedWorkloads = %v, want [payments/Pod/payments-api-0]", inc.AffectedWorkloads)
	}
}

func TestCorrelatorCollapses12VictimAppsIntoSingleIncident(t *testing.T) {
	t.Parallel()

	emittedCh := make(chan CorrelatedIncident, 4)
	var absorbedCalls atomic.Int64

	c := New(Config{
		EmitFn: func(_ context.Context, inc CorrelatedIncident) error {
			emittedCh <- inc
			return nil
		},
		OnAbsorbed: func(policy, groupBy string) {
			if policy != "pg-incident-guard" || groupBy != GroupBySignature {
				t.Errorf("unexpected OnAbsorbed(%q, %q)", policy, groupBy)
			}
			absorbedCalls.Add(1)
		},
	})

	spec := PolicyCorrelationSpec{
		Enabled:      true,
		Window:       80 * time.Millisecond,
		GroupBy:      GroupBySignature,
		MaxGroupSize: 20,
	}

	baseTime := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	apps := []struct {
		ns   string
		name string
	}{
		{"checkout", "checkout-api-1"},
		{"billing", "billing-worker-0"},
		{"orders", "orders-svc-2"},
		{"inventory", "inventory-sync-0"},
		{"catalog", "catalog-api-1"},
		{"users", "users-auth-0"},
		{"shipping", "shipping-calc-1"},
		{"notifications", "notify-relay-0"},
		{"analytics", "events-ingest-3"},
		{"search", "search-indexer-0"},
		{"payments", "payments-gateway-1"},
		{"reports", "reports-gen-0"},
	}

	ctx := context.Background()
	for i, app := range apps {
		ev := Event{
			PolicyNamespace:   "faber",
			PolicyName:        "pg-incident-guard",
			TriggerSource:     "logQuery",
			Signature:         "SQLSTATE 08006",
			ResourceNamespace: app.ns,
			ResourceKind:      "Pod",
			ResourceName:      app.name,
			Summary:           fmt.Sprintf("%s failed with SQLSTATE 08006", app.name),
			ObservedAt:        baseTime.Add(time.Duration(i) * time.Millisecond),
		}
		if err := c.Submit(ctx, spec, ev); err != nil {
			t.Fatalf("Submit app %d: %v", i, err)
		}
	}

	var inc CorrelatedIncident
	select {
	case inc = <-emittedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for correlated incident")
	}
	c.Wait()

	// Ensure no duplicate second emission happened.
	select {
	case extra := <-emittedCh:
		t.Fatalf("unexpected extra incident emitted: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	if inc.AbsorbedCount != 11 {
		t.Fatalf("AbsorbedCount = %d, want 11", inc.AbsorbedCount)
	}
	if absorbedCalls.Load() != 11 {
		t.Fatalf("OnAbsorbed calls = %d, want 11", absorbedCalls.Load())
	}
	if inc.GroupBy != GroupBySignature {
		t.Fatalf("GroupBy = %q, want %q", inc.GroupBy, GroupBySignature)
	}
	if inc.GroupKey != "faber/pg-incident-guard|signature:SQLSTATE 08006" {
		t.Fatalf("GroupKey = %q", inc.GroupKey)
	}
	if inc.PrimaryEvent.ResourceName != "checkout-api-1" {
		t.Fatalf("PrimaryEvent.ResourceName = %q, want earliest checkout-api-1", inc.PrimaryEvent.ResourceName)
	}
	if len(inc.Events) != 12 {
		t.Fatalf("len(Events) = %d, want 12", len(inc.Events))
	}
	if len(inc.AffectedWorkloads) != 12 {
		t.Fatalf("len(AffectedWorkloads) = %d, want 12", len(inc.AffectedWorkloads))
	}
	// AffectedWorkloads must be sorted lexicographically.
	if inc.AffectedWorkloads[0] != "analytics/Pod/events-ingest-3" || inc.AffectedWorkloads[11] != "users/Pod/users-auth-0" {
		t.Fatalf("AffectedWorkloads not sorted as expected: %v", inc.AffectedWorkloads)
	}
	if !strings.Contains(inc.Summary, inc.GroupKey) {
		t.Fatalf("Summary missing group key %q: %q", inc.GroupKey, inc.Summary)
	}
	for _, wl := range inc.AffectedWorkloads {
		if !strings.Contains(inc.Summary, wl) {
			t.Fatalf("Summary missing workload %q: %q", wl, inc.Summary)
		}
	}
}

func TestCorrelatorRootCausePrimaryPriority(t *testing.T) {
	t.Parallel()

	var emitted []CorrelatedIncident
	c := New(Config{
		EmitFn: func(_ context.Context, inc CorrelatedIncident) error {
			emitted = append(emitted, inc)
			return nil
		},
	})

	spec := PolicyCorrelationSpec{
		Enabled: true,
		Window:  10 * time.Second,
		GroupBy: GroupBySignature,
	}
	t0 := time.Date(2026, 11, 30, 20, 5, 0, 0, time.UTC)

	// Victim pod reports first, then root-cause StatefulSet reports 50ms later.
	if err := c.Submit(context.Background(), spec, Event{
		PolicyNamespace:   "faber",
		PolicyName:        "db-healer",
		Signature:         "SQLSTATE 08006",
		ResourceNamespace: "apps",
		ResourceKind:      "Pod",
		ResourceName:      "web-0",
		ObservedAt:        t0,
	}); err != nil {
		t.Fatalf("Submit pod: %v", err)
	}
	if err := c.Submit(context.Background(), spec, Event{
		PolicyNamespace:   "faber",
		PolicyName:        "db-healer",
		Signature:         "SQLSTATE 08006",
		ResourceNamespace: "database",
		ResourceKind:      "StatefulSet",
		ResourceName:      "postgres-main",
		ObservedAt:        t0.Add(50 * time.Millisecond),
	}); err != nil {
		t.Fatalf("Submit statefulset: %v", err)
	}

	if err := c.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	c.Wait()

	if len(emitted) != 1 {
		t.Fatalf("emitted len = %d, want 1", len(emitted))
	}
	if emitted[0].PrimaryEvent.ResourceKind != "StatefulSet" || emitted[0].PrimaryEvent.ResourceName != "postgres-main" {
		t.Fatalf("PrimaryEvent = %+v, want StatefulSet/postgres-main", emitted[0].PrimaryEvent)
	}
}

func TestCorrelatorMaxGroupSizeEarlyFlushAndCaps(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		emitted  []CorrelatedIncident
		absorbed atomic.Int64
	)
	c := New(Config{
		EmitFn: func(_ context.Context, inc CorrelatedIncident) error {
			mu.Lock()
			emitted = append(emitted, inc)
			mu.Unlock()
			return nil
		},
		OnAbsorbed: func(_, _ string) {
			absorbed.Add(1)
		},
	})

	// Very long window so only MaxGroupSize can trigger immediate flush.
	spec := PolicyCorrelationSpec{
		Enabled:      true,
		Window:       5 * time.Minute,
		GroupBy:      GroupBySignature,
		MaxGroupSize: 4,
	}

	start := time.Now()
	for i := 0; i < 4; i++ {
		if err := c.Submit(context.Background(), spec, Event{
			PolicyNamespace:   "faber",
			PolicyName:        "oom-watch",
			Signature:         "OOMKilled",
			ResourceNamespace: "prod",
			ResourceKind:      "Pod",
			ResourceName:      fmt.Sprintf("worker-%d", i),
		}); err != nil {
			t.Fatalf("Submit %d: %v", i, err)
		}
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("MaxGroupSize early flush took too long: %v", time.Since(start))
	}
	c.Wait()

	mu.Lock()
	if len(emitted) != 1 {
		mu.Unlock()
		t.Fatalf("emitted len = %d, want 1", len(emitted))
	}
	if emitted[0].AbsorbedCount != 3 {
		mu.Unlock()
		t.Fatalf("AbsorbedCount = %d, want 3", emitted[0].AbsorbedCount)
	}
	mu.Unlock()

	if absorbed.Load() != 3 {
		t.Fatalf("absorbed calls = %d, want 3", absorbed.Load())
	}

	// Verify AffectedWorkloads and Events caps at 50 when MaxGroupSize exceeds 50.
	largeSpec := PolicyCorrelationSpec{
		Enabled:      true,
		Window:       5 * time.Minute,
		GroupBy:      GroupBySignature,
		MaxGroupSize: 65,
	}
	for i := 0; i < 65; i++ {
		if err := c.Submit(context.Background(), largeSpec, Event{
			PolicyNamespace:   "faber",
			PolicyName:        "storm-watch",
			Signature:         "CrashLoopBackOff",
			ResourceNamespace: "prod",
			ResourceKind:      "Pod",
			ResourceName:      fmt.Sprintf("app-%03d", i),
		}); err != nil {
			t.Fatalf("Submit large %d: %v", i, err)
		}
	}
	c.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 2 {
		t.Fatalf("emitted len = %d, want 2", len(emitted))
	}
	largeInc := emitted[1]
	if largeInc.AbsorbedCount != 64 {
		t.Fatalf("large AbsorbedCount = %d, want 64", largeInc.AbsorbedCount)
	}
	if len(largeInc.AffectedWorkloads) != MaxAffectedWorkloads {
		t.Fatalf("len(AffectedWorkloads) = %d, want cap %d", len(largeInc.AffectedWorkloads), MaxAffectedWorkloads)
	}
	if len(largeInc.Events) != MaxStoredEvents {
		t.Fatalf("len(Events) = %d, want cap %d", len(largeInc.Events), MaxStoredEvents)
	}
}

func TestCorrelatorSeparateGroupKeysDoNotCollide(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		emitted []CorrelatedIncident
	)
	c := New(Config{
		EmitFn: func(_ context.Context, inc CorrelatedIncident) error {
			mu.Lock()
			emitted = append(emitted, inc)
			mu.Unlock()
			return nil
		},
	})

	ctx := context.Background()
	longWin := 5 * time.Minute

	// 1. Different signatures under same policy -> 2 distinct groups.
	sigSpec := PolicyCorrelationSpec{Enabled: true, Window: longWin, GroupBy: GroupBySignature}
	for _, sig := range []string{"SQLSTATE 08006", "SQLSTATE 08006", "OOMKilled"} {
		if err := c.Submit(ctx, sigSpec, Event{
			PolicyNamespace:   "faber",
			PolicyName:        "pol-a",
			Signature:         sig,
			ResourceNamespace: "ns-1",
			ResourceKind:      "Pod",
			ResourceName:      "pod-x",
		}); err != nil {
			t.Fatalf("Submit sig %s: %v", sig, err)
		}
	}

	// 2. Same signature under a different policy -> separate group.
	if err := c.Submit(ctx, sigSpec, Event{
		PolicyNamespace:   "faber",
		PolicyName:        "pol-b",
		Signature:         "SQLSTATE 08006",
		ResourceNamespace: "ns-1",
		ResourceKind:      "Pod",
		ResourceName:      "pod-x",
	}); err != nil {
		t.Fatalf("Submit pol-b: %v", err)
	}

	// 3. GroupBy namespace -> ns-alpha and ns-beta do not collide.
	nsSpec := PolicyCorrelationSpec{Enabled: true, Window: longWin, GroupBy: GroupByNamespace}
	for _, ns := range []string{"ns-alpha", "ns-beta"} {
		if err := c.Submit(ctx, nsSpec, Event{
			PolicyNamespace:   "faber",
			PolicyName:        "pol-ns",
			ResourceNamespace: ns,
			ResourceKind:      "Pod",
			ResourceName:      "app-0",
		}); err != nil {
			t.Fatalf("Submit ns %s: %v", ns, err)
		}
	}

	// 4. GroupBy owner -> Deployment/api and StatefulSet/db do not collide.
	ownerSpec := PolicyCorrelationSpec{Enabled: true, Window: longWin, GroupBy: GroupByOwner}
	for _, owner := range []string{"Deployment/api", "StatefulSet/db"} {
		if err := c.Submit(ctx, ownerSpec, Event{
			PolicyNamespace:   "faber",
			PolicyName:        "pol-owner",
			OwnerRef:          owner,
			ResourceNamespace: "prod",
			ResourceKind:      "Pod",
			ResourceName:      "pod-1",
		}); err != nil {
			t.Fatalf("Submit owner %s: %v", owner, err)
		}
	}

	// 5. GroupBy policy -> two different signatures collapse into 1 group.
	polSpec := PolicyCorrelationSpec{Enabled: true, Window: longWin, GroupBy: GroupByPolicy}
	for _, sig := range []string{"sig-1", "sig-2"} {
		if err := c.Submit(ctx, polSpec, Event{
			PolicyNamespace:   "faber",
			PolicyName:        "pol-all",
			Signature:         sig,
			ResourceNamespace: "prod",
			ResourceKind:      "Pod",
			ResourceName:      "pod-" + sig,
		}); err != nil {
			t.Fatalf("Submit pol %s: %v", sig, err)
		}
	}

	if got := c.PendingGroups(); got != 8 {
		t.Fatalf("PendingGroups = %d, want 8", got)
	}
	if err := c.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	c.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 8 {
		t.Fatalf("emitted len = %d, want 8", len(emitted))
	}

	byKey := make(map[string]CorrelatedIncident, len(emitted))
	for _, inc := range emitted {
		byKey[inc.GroupKey] = inc
	}
	if byKey["faber/pol-a|signature:SQLSTATE 08006"].AbsorbedCount != 1 {
		t.Fatalf("expected pol-a SQLSTATE 08006 AbsorbedCount=1, got %+v", byKey["faber/pol-a|signature:SQLSTATE 08006"])
	}
	if byKey["faber/pol-a|signature:OOMKilled"].AbsorbedCount != 0 {
		t.Fatalf("expected pol-a OOMKilled AbsorbedCount=0")
	}
	if byKey["faber/pol-b|signature:SQLSTATE 08006"].AbsorbedCount != 0 {
		t.Fatalf("expected pol-b SQLSTATE 08006 AbsorbedCount=0")
	}
	if byKey["faber/pol-all|policy"].AbsorbedCount != 1 {
		t.Fatalf("expected pol-all AbsorbedCount=1, got %+v", byKey["faber/pol-all|policy"])
	}
}

func TestCorrelatorGracefulContextCancellationFlush(t *testing.T) {
	t.Parallel()

	t.Run("SubmitContextCancelFlushesBufferedGroup", func(t *testing.T) {
		emittedCh := make(chan CorrelatedIncident, 2)
		var emitCtxErr atomic.Value

		c := New(Config{
			EmitFn: func(ctx context.Context, inc CorrelatedIncident) error {
				if err := ctx.Err(); err != nil {
					emitCtxErr.Store(err)
				}
				emittedCh <- inc
				return nil
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		spec := PolicyCorrelationSpec{
			Enabled: true,
			Window:  5 * time.Minute,
			GroupBy: GroupBySignature,
		}
		for i := 0; i < 3; i++ {
			if err := c.Submit(ctx, spec, Event{
				PolicyNamespace:   "faber",
				PolicyName:        "shutdown-pol",
				Signature:         "ERR_CONN_RESET",
				ResourceNamespace: "prod",
				ResourceKind:      "Pod",
				ResourceName:      fmt.Sprintf("svc-%d", i),
			}); err != nil {
				t.Fatalf("Submit %d: %v", i, err)
			}
		}

		cancel()
		c.Wait()

		select {
		case inc := <-emittedCh:
			if inc.AbsorbedCount != 2 {
				t.Fatalf("AbsorbedCount = %d, want 2", inc.AbsorbedCount)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for graceful shutdown flush")
		}
		if v := emitCtxErr.Load(); v != nil {
			t.Fatalf("EmitFn received cancelled context on graceful shutdown: %v", v)
		}
	})

	t.Run("RunLifecycleCancelFlushesWithDetachedSubmitCtx", func(t *testing.T) {
		emittedCh := make(chan CorrelatedIncident, 2)
		c := New(Config{
			EmitFn: func(_ context.Context, inc CorrelatedIncident) error {
				emittedCh <- inc
				return nil
			},
		})

		runCtx, cancelRun := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() {
			runDone <- c.Run(runCtx)
		}()

		// Wait briefly for Run to bind lifecycle stop channel.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			c.mu.Lock()
			bound := c.stopCh != nil
			c.mu.Unlock()
			if bound {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Short-lived request context cancels immediately after Submit (like an HTTP webhook handler)
		// and must NOT prematurely flush the buffered group while lifecycleCtx is active.
		reqCtx, cancelReq := context.WithCancel(context.Background())
		spec := PolicyCorrelationSpec{Enabled: true, Window: 5 * time.Minute, GroupBy: GroupBySignature}
		if err := c.Submit(reqCtx, spec, Event{
			PolicyNamespace:   "faber",
			PolicyName:        "webhook-pol",
			Signature:         "SQLSTATE 08006",
			ResourceNamespace: "prod",
			ResourceKind:      "Pod",
			ResourceName:      "api-0",
		}); err != nil {
			t.Fatalf("Submit with reqCtx: %v", err)
		}
		cancelReq()

		select {
		case inc := <-emittedCh:
			t.Fatalf("request context cancel prematurely flushed incident: %+v", inc)
		case <-time.After(60 * time.Millisecond):
		}

		// Cancelling the manager lifecycle context must flush cleanly.
		cancelRun()
		if err := <-runDone; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}

		select {
		case inc := <-emittedCh:
			if inc.PrimaryEvent.ResourceName != "api-0" {
				t.Fatalf("unexpected primary event: %+v", inc.PrimaryEvent)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for Run shutdown flush")
		}
	})
}

func TestCorrelatorConcurrentSubmitStress(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		emitted        []CorrelatedIncident
		absorbedMetric atomic.Int64
	)

	c := New(Config{
		EmitFn: func(_ context.Context, inc CorrelatedIncident) error {
			mu.Lock()
			emitted = append(emitted, inc)
			mu.Unlock()
			return nil
		},
		OnAbsorbed: func(_, _ string) {
			absorbedMetric.Add(1)
		},
	})

	const (
		workers       = 16
		perWorker     = 25
		totalExpected = workers * perWorker
	)

	spec := PolicyCorrelationSpec{
		Enabled:      true,
		Window:       25 * time.Millisecond,
		GroupBy:      GroupBySignature,
		MaxGroupSize: 10,
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	errCh := make(chan error, totalExpected)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				payload := map[string]any{"worker": workerID, "seq": i}
				ev := Event{
					PolicyNamespace:   "faber",
					PolicyName:        fmt.Sprintf("pol-%d", i%3),
					Signature:         fmt.Sprintf("SIG-%d", i%4),
					ResourceNamespace: fmt.Sprintf("ns-%d", workerID%4),
					ResourceKind:      "Pod",
					ResourceName:      fmt.Sprintf("pod-%d-%d", workerID, i),
					Payload:           payload,
				}
				if err := c.Submit(ctx, spec, ev); err != nil {
					errCh <- err
					return
				}
				// Mutate caller payload map immediately after Submit to verify race-free cloning.
				payload["mutated"] = true
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Submit error: %v", err)
	}

	if err := c.Flush(ctx); err != nil {
		t.Fatalf("Flush after stress: %v", err)
	}
	c.Wait()

	mu.Lock()
	defer mu.Unlock()
	accounted := 0
	totalAbsorbed := 0
	for _, inc := range emitted {
		accounted += 1 + inc.AbsorbedCount
		totalAbsorbed += inc.AbsorbedCount
	}
	if accounted != totalExpected {
		t.Fatalf("accounted events = %d, want %d across %d emitted incidents", accounted, totalExpected, len(emitted))
	}
	if absorbedMetric.Load() != int64(totalAbsorbed) {
		t.Fatalf("OnAbsorbed calls = %d, want %d", absorbedMetric.Load(), totalAbsorbed)
	}
}
