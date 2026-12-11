package main

import (
	"context"
	"sync"
	"time"
)

const defaultSnapshotCoalesceWindow = 75 * time.Millisecond

// snapshotCoalescer coalesces rapid Apply event triggers into bounded snapshot
// refreshes while strictly serializing Reset publishes against in-flight flushes.
type snapshotCoalescer struct {
	ctx           context.Context
	cancel        context.CancelFunc
	window        time.Duration
	flush         func(context.Context)
	notify        chan struct{}
	cancelPending chan struct{}
	mu            sync.Mutex
	pending       bool
	gen           uint64
	publishMu     sync.Mutex
	wg            sync.WaitGroup
}

func newSnapshotCoalescer(parent context.Context, window time.Duration, flush func(context.Context)) *snapshotCoalescer {
	ctx, cancel := context.WithCancel(parent)
	c := &snapshotCoalescer{
		ctx:           ctx,
		cancel:        cancel,
		window:        window,
		flush:         flush,
		notify:        make(chan struct{}, 1),
		cancelPending: make(chan struct{}, 1),
	}
	c.wg.Add(1)
	go c.run()
	return c
}

// Trigger schedules a coalesced flush. Rapid calls within the coalesce window
// collapse into a single flush; a call during an active flush schedules one
// follow-up flush.
func (c *snapshotCoalescer) Trigger() {
	if c.ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	c.pending = true
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

// FlushNow cancels any pending coalesced trigger and runs fn serialized with
// any in-flight coalesced flush.
func (c *snapshotCoalescer) FlushNow(fn func()) {
	c.publishMu.Lock()
	defer c.publishMu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	c.gen++
	c.pending = false
	c.mu.Unlock()
	select {
	case c.cancelPending <- struct{}{}:
	default:
	}
	fn()
}

// Close stops the worker goroutine and waits for any in-flight flush to finish.
func (c *snapshotCoalescer) Close() {
	c.cancel()
	c.wg.Wait()
}

func (c *snapshotCoalescer) run() {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		hasPending := c.pending
		startGen := c.gen
		c.mu.Unlock()

		if !hasPending {
			select {
			case <-c.ctx.Done():
				return
			case <-c.notify:
				continue
			}
		}

		drainSignal(c.cancelPending)

		c.mu.Lock()
		if !c.pending || c.gen != startGen {
			c.mu.Unlock()
			continue
		}
		c.mu.Unlock()

		if c.window > 0 {
			timer := time.NewTimer(c.window)
			canceled := false
			select {
			case <-c.ctx.Done():
				timer.Stop()
				return
			case <-c.cancelPending:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				canceled = true
			case <-timer.C:
			}
			if canceled {
				continue
			}
		}

		c.publishMu.Lock()
		if c.ctx.Err() != nil {
			c.publishMu.Unlock()
			return
		}
		c.mu.Lock()
		shouldFlush := c.pending && c.gen == startGen
		if shouldFlush {
			c.pending = false
		}
		c.mu.Unlock()
		drainSignal(c.notify)
		if shouldFlush {
			c.flush(c.ctx)
		}
		c.publishMu.Unlock()
	}
}

func drainSignal(ch <-chan struct{}) {
	select {
	case <-ch:
	default:
	}
}
