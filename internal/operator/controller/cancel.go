package controller

import (
	"context"
	"strings"
	"sync"
	"time"
)

const cancelRequestTTL = time.Hour

// RunCanceller cancels an active or queued RemediationRun by its store run ID.
type RunCanceller interface {
	Cancel(runID string) bool
}

// CancelRegistry tracks cancellable execution contexts for in-flight
// RemediationRun reconciliations and remembers pending cancel requests to
// prevent races between API cancellation and reconciler startup.
type CancelRegistry struct {
	mu        sync.Mutex
	active    map[string]context.CancelFunc
	requested map[string]time.Time
}

var _ RunCanceller = (*CancelRegistry)(nil)

// NewCancelRegistry constructs an empty thread-safe CancelRegistry.
func NewCancelRegistry() *CancelRegistry {
	return &CancelRegistry{
		active:    make(map[string]context.CancelFunc),
		requested: make(map[string]time.Time),
	}
}

// Register binds cancelFn to runID while the run is actively executing.
// It returns true if cancellation was already requested before Register ran,
// in which case cancelFn is invoked immediately.
func (c *CancelRegistry) Register(runID string, cancelFn context.CancelFunc) bool {
	if c == nil {
		return false
	}
	id := strings.TrimSpace(runID)
	if id == "" || cancelFn == nil {
		return false
	}

	c.mu.Lock()
	c.pruneExpiredLocked(time.Now())
	_, alreadyCancelled := c.requested[id]
	c.active[id] = cancelFn
	c.mu.Unlock()

	if alreadyCancelled {
		cancelFn()
	}
	return alreadyCancelled
}

// Unregister removes runID from the registry once execution terminates.
func (c *CancelRegistry) Unregister(runID string) {
	if c == nil {
		return
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return
	}
	c.mu.Lock()
	delete(c.active, id)
	delete(c.requested, id)
	c.mu.Unlock()
}

// Cancel marks runID as cancelled and invokes its active context.CancelFunc if
// the run is currently executing. It returns true when an active execution
// context was cancelled.
func (c *CancelRegistry) Cancel(runID string) bool {
	if c == nil {
		return false
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return false
	}

	c.mu.Lock()
	c.pruneExpiredLocked(time.Now())
	c.requested[id] = time.Now()
	cancelFn, ok := c.active[id]
	c.mu.Unlock()

	if ok && cancelFn != nil {
		cancelFn()
		return true
	}
	return false
}

// IsCancelled reports whether Cancel was called for runID.
func (c *CancelRegistry) IsCancelled(runID string) bool {
	if c == nil {
		return false
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ts, ok := c.requested[id]
	if !ok {
		return false
	}
	if time.Since(ts) > cancelRequestTTL {
		delete(c.requested, id)
		return false
	}
	return true
}

func (c *CancelRegistry) pruneExpiredLocked(now time.Time) {
	for id, ts := range c.requested {
		if now.Sub(ts) > cancelRequestTTL {
			if _, running := c.active[id]; !running {
				delete(c.requested, id)
			}
		}
	}
}
