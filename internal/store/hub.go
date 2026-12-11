package store

import (
	"context"
	"slices"
	"sync"
)

const defaultSubscriberBuffer = 64

type subscriber struct {
	filter EventFilter
	ch     chan RunEvent
}

// MemoryEventBus fans out published RunEvents to active in-process subscribers
// without blocking publishers when a slow consumer lags behind.
type MemoryEventBus struct {
	mu     sync.RWMutex
	nextID uint64
	subs   map[uint64]*subscriber
	closed bool
}

// NewMemoryEventBus creates a new in-process SSE fan-out hub.
func NewMemoryEventBus() *MemoryEventBus {
	return &MemoryEventBus{
		subs: make(map[uint64]*subscriber),
	}
}

// Subscribe registers a subscriber matching filter. Calling the returned cancel
// function or cancelling ctx unsubscribes and closes the channel.
func (b *MemoryEventBus) Subscribe(ctx context.Context, filter EventFilter) (<-chan RunEvent, func()) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		ch := make(chan RunEvent)
		close(ch)
		return ch, func() {}
	}
	b.nextID++
	id := b.nextID
	sub := &subscriber{
		filter: filter,
		ch:     make(chan RunEvent, defaultSubscriberBuffer),
	}
	b.subs[id] = sub
	b.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			if existing, ok := b.subs[id]; ok {
				delete(b.subs, id)
				close(existing.ch)
			}
			b.mu.Unlock()
		})
	}

	if ctx != nil && ctx.Done() != nil {
		go func() {
			<-ctx.Done()
			cancel()
		}()
	}

	return sub.ch, cancel
}

// Broadcast delivers event to all matching subscribers. Slow subscribers drop
// the event rather than stalling the publisher.
func (b *MemoryEventBus) Broadcast(event RunEvent) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if b.closed {
		return
	}
	for _, sub := range b.subs {
		if !matchesEventFilter(event, sub.filter) {
			continue
		}
		select {
		case sub.ch <- event:
		default:
			// Slow subscriber buffer full: drop event to protect publisher liveness.
		}
	}
}

// Close terminates all active subscriptions and closes their channels.
func (b *MemoryEventBus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return
	}
	b.closed = true
	for id, sub := range b.subs {
		delete(b.subs, id)
		close(sub.ch)
	}
}

func matchesEventFilter(event RunEvent, filter EventFilter) bool {
	if len(filter.Namespaces) > 0 && !slices.Contains(filter.Namespaces, event.Namespace) {
		return false
	}
	if filter.RunID != "" && event.RunID != filter.RunID {
		return false
	}
	if filter.PolicyName != "" && event.PolicyName != filter.PolicyName {
		return false
	}
	if filter.AfterID > 0 && event.ID <= filter.AfterID {
		return false
	}
	return true
}
