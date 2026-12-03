package standalone

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const (
	defaultWorkerCount    = 4
	initialRetryDelay     = 100 * time.Millisecond
	maxRetryDelay         = 5 * time.Second
	immediateRequeueDelay = 25 * time.Millisecond
)

// DispatchingClient wraps a controller-runtime client.Client (backed by the
// in-memory fake client) and notifies a callback whenever an AutomationRun is
// created, updated, or patched so the standalone RunDispatcher reconciles it
// immediately.
type DispatchingClient struct {
	client.Client
	mu          sync.RWMutex
	onRunChange func(types.NamespacedName)
}

// NewDispatchingClient wraps base so AutomationRun mutations invoke onRunChange.
func NewDispatchingClient(base client.Client, onRunChange func(types.NamespacedName)) *DispatchingClient {
	return &DispatchingClient{
		Client:      base,
		onRunChange: onRunChange,
	}
}

// SetOnRunChange installs or replaces the AutomationRun change callback.
func (c *DispatchingClient) SetOnRunChange(fn func(types.NamespacedName)) {
	c.mu.Lock()
	c.onRunChange = fn
	c.mu.Unlock()
}

func (c *DispatchingClient) notifyRun(obj client.Object) {
	run, ok := obj.(*faberv1beta1.AutomationRun)
	if !ok || run == nil {
		return
	}
	c.mu.RLock()
	fn := c.onRunChange
	c.mu.RUnlock()
	if fn != nil {
		fn(types.NamespacedName{Namespace: run.Namespace, Name: run.Name})
	}
}

// Create delegates to the underlying client, populates API-server metadata
// defaults (UID, CreationTimestamp, Generation) on AutomationRun objects, and
// enqueues created runs for immediate reconciliation.
func (c *DispatchingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if run, ok := obj.(*faberv1beta1.AutomationRun); ok && run != nil {
		if run.UID == "" {
			run.UID = types.UID(uuid.NewString())
		}
		if run.CreationTimestamp.IsZero() {
			run.CreationTimestamp = metav1.NewTime(time.Now().UTC())
		}
		if run.Generation == 0 {
			run.Generation = 1
		}
	}
	if err := c.Client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	c.notifyRun(obj)
	return nil
}

// Update delegates to the underlying client and enqueues updated AutomationRuns.
func (c *DispatchingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := c.Client.Update(ctx, obj, opts...); err != nil {
		return err
	}
	c.notifyRun(obj)
	return nil
}

// Patch delegates to the underlying client and enqueues patched AutomationRuns
// (for example approval, rejection, or cancellation annotations).
func (c *DispatchingClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := c.Client.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	c.notifyRun(obj)
	return nil
}

// RunDispatcher is an in-process workqueue and worker pool that drives
// controller.AutomationRunReconciler without a Kubernetes API watch stream.
type RunDispatcher struct {
	reconciler   reconcile.Reconciler
	onReconciled func(ctx context.Context, key types.NamespacedName)
	workers      int
	logger       *slog.Logger

	mu       sync.Mutex
	cond     *sync.Cond
	queue    []types.NamespacedName
	queued   map[types.NamespacedName]struct{}
	inFlight map[types.NamespacedName]struct{}
	dirty    map[types.NamespacedName]struct{}
	retries  map[types.NamespacedName]int
	timers   map[types.NamespacedName]*time.Timer
	stopped  bool
}

// NewRunDispatcher creates a RunDispatcher with workers concurrent reconcilers.
func NewRunDispatcher(
	reconciler reconcile.Reconciler,
	workers int,
	onReconciled func(ctx context.Context, key types.NamespacedName),
	logger *slog.Logger,
) *RunDispatcher {
	if workers <= 0 {
		workers = defaultWorkerCount
	}
	if logger == nil {
		logger = slog.Default()
	}
	d := &RunDispatcher{
		reconciler:   reconciler,
		onReconciled: onReconciled,
		workers:      workers,
		logger:       logger,
		queued:       make(map[types.NamespacedName]struct{}),
		inFlight:     make(map[types.NamespacedName]struct{}),
		dirty:        make(map[types.NamespacedName]struct{}),
		retries:      make(map[types.NamespacedName]int),
		timers:       make(map[types.NamespacedName]*time.Timer),
	}
	d.cond = sync.NewCond(&d.mu)
	return d
}

// Enqueue adds key to the reconciliation workqueue, coalescing duplicate events
// and marking in-flight keys dirty so no update is ever dropped.
func (d *RunDispatcher) Enqueue(key types.NamespacedName) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if _, active := d.inFlight[key]; active {
		d.dirty[key] = struct{}{}
		return
	}
	if _, exists := d.queued[key]; exists {
		return
	}
	d.queued[key] = struct{}{}
	d.queue = append(d.queue, key)
	d.cond.Signal()
}

// EnqueueAfter schedules key for reconciliation after delay.
func (d *RunDispatcher) EnqueueAfter(key types.NamespacedName, delay time.Duration) {
	if delay <= 0 {
		d.Enqueue(key)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if prev, ok := d.timers[key]; ok {
		prev.Stop()
	}
	d.timers[key] = time.AfterFunc(delay, func() {
		d.mu.Lock()
		delete(d.timers, key)
		stopped := d.stopped
		d.mu.Unlock()
		if !stopped {
			d.Enqueue(key)
		}
	})
}

// Start runs the worker pool until ctx is cancelled and waits for active
// reconciliations to finish.
func (d *RunDispatcher) Start(ctx context.Context) error {
	var wg sync.WaitGroup
	for range d.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.workerLoop(ctx)
		}()
	}

	<-ctx.Done()

	d.mu.Lock()
	d.stopped = true
	for k, t := range d.timers {
		t.Stop()
		delete(d.timers, k)
	}
	d.cond.Broadcast()
	d.mu.Unlock()

	wg.Wait()
	return nil
}

func (d *RunDispatcher) nextKey() (types.NamespacedName, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for len(d.queue) == 0 && !d.stopped {
		d.cond.Wait()
	}
	if d.stopped {
		return types.NamespacedName{}, false
	}
	key := d.queue[0]
	d.queue[0] = types.NamespacedName{}
	d.queue = d.queue[1:]
	delete(d.queued, key)
	d.inFlight[key] = struct{}{}
	return key, true
}

func (d *RunDispatcher) finishKey(key types.NamespacedName, res ctrl.Result, err error) {
	d.mu.Lock()
	delete(d.inFlight, key)
	_, wasDirty := d.dirty[key]
	delete(d.dirty, key)
	stopped := d.stopped

	var retryDelay time.Duration
	if err != nil {
		attempt := d.retries[key]
		d.retries[key] = attempt + 1
		retryDelay = backoffDelay(attempt)
	} else {
		delete(d.retries, key)
	}
	d.mu.Unlock()

	if stopped {
		return
	}
	if wasDirty {
		d.Enqueue(key)
		return
	}
	if err != nil {
		d.logger.Error("standalone automation run reconcile failed; retrying",
			slog.String("namespace", key.Namespace),
			slog.String("name", key.Name),
			slog.Duration("retry_after", retryDelay),
			slog.Any("error", err),
		)
		d.EnqueueAfter(key, retryDelay)
		return
	}
	if res.RequeueAfter > 0 {
		d.EnqueueAfter(key, res.RequeueAfter)
		return
	}
	if res.Requeue { //nolint:staticcheck // controller-runtime still returns Requeue in existing reconcilers
		d.EnqueueAfter(key, immediateRequeueDelay)
	}
}

func (d *RunDispatcher) workerLoop(ctx context.Context) {
	for {
		key, ok := d.nextKey()
		if !ok {
			return
		}
		res, err := d.reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		if err == nil && d.onReconciled != nil && ctx.Err() == nil {
			d.onReconciled(ctx, key)
		}
		d.finishKey(key, res, err)
	}
}

func backoffDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 6 {
		attempt = 6
	}
	delay := initialRetryDelay << attempt
	if delay > maxRetryDelay {
		return maxRetryDelay
	}
	return delay
}
