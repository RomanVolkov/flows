package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSnapshotCoalescerBurstCollapsesToSingleFlush(t *testing.T) {
	if defaultSnapshotCoalesceWindow != 75*time.Millisecond {
		t.Fatalf("defaultSnapshotCoalesceWindow = %v, want 75ms", defaultSnapshotCoalesceWindow)
	}

	var flushes atomic.Int32
	done := make(chan struct{}, 4)
	c := newSnapshotCoalescer(context.Background(), 40*time.Millisecond, func(context.Context) {
		flushes.Add(1)
		done <- struct{}{}
	})
	defer c.Close()

	for range 50 {
		c.Trigger()
		time.Sleep(300 * time.Microsecond)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for coalesced flush")
	}

	// Verify no spurious trailing double-flush after the window elapses again.
	time.Sleep(100 * time.Millisecond)
	if got := flushes.Load(); got != 1 {
		t.Fatalf("flushes = %d, want 1", got)
	}
}

func TestSnapshotCoalescerTriggerDuringFlushRunsFollowUp(t *testing.T) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var flushes atomic.Int32

	c := newSnapshotCoalescer(context.Background(), 20*time.Millisecond, func(context.Context) {
		n := flushes.Add(1)
		started <- struct{}{}
		if n == 1 {
			<-release
		}
	})
	defer c.Close()

	c.Trigger()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first flush")
	}

	// Trigger arriving while the first flush is running must produce 1 follow-up flush.
	c.Trigger()
	c.Trigger()
	close(release)

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for follow-up flush")
	}

	time.Sleep(80 * time.Millisecond)
	if got := flushes.Load(); got != 2 {
		t.Fatalf("flushes = %d, want 2", got)
	}
}

func TestSnapshotCoalescerFlushNowCancelsPendingAndSerializesInFlight(t *testing.T) {
	t.Run("cancels pending timer", func(t *testing.T) {
		var flushes atomic.Int32
		c := newSnapshotCoalescer(context.Background(), 60*time.Millisecond, func(context.Context) {
			flushes.Add(1)
		})
		defer c.Close()

		c.Trigger()
		time.Sleep(10 * time.Millisecond)

		var resetRan atomic.Bool
		c.FlushNow(func() {
			resetRan.Store(true)
		})

		if !resetRan.Load() {
			t.Fatal("FlushNow did not run callback")
		}
		time.Sleep(120 * time.Millisecond)
		if got := flushes.Load(); got != 0 {
			t.Fatalf("flushes = %d, want 0 after FlushNow cancelled pending trigger", got)
		}
	})

	t.Run("subsequent Trigger after FlushNow still flushes", func(t *testing.T) {
		flushed := make(chan struct{}, 2)
		c := newSnapshotCoalescer(context.Background(), 20*time.Millisecond, func(context.Context) {
			flushed <- struct{}{}
		})
		defer c.Close()

		// Initial Reset (FlushNow) when idle leaves a cancelPending token that
		// must not swallow a later Apply trigger.
		c.FlushNow(func() {})
		c.Trigger()

		select {
		case <-flushed:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for Trigger after FlushNow")
		}
	})

	t.Run("serializes with in-flight flush", func(t *testing.T) {
		flushStarted := make(chan struct{})
		releaseFlush := make(chan struct{})
		var mu sync.Mutex
		var events []string

		c := newSnapshotCoalescer(context.Background(), 10*time.Millisecond, func(context.Context) {
			mu.Lock()
			events = append(events, "apply:start")
			mu.Unlock()
			close(flushStarted)
			<-releaseFlush
			mu.Lock()
			events = append(events, "apply:end")
			mu.Unlock()
		})
		defer c.Close()

		c.Trigger()
		select {
		case <-flushStarted:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for in-flight flush")
		}

		// Queue another trigger while in-flight, then invoke FlushNow (Reset).
		c.Trigger()
		resetDone := make(chan struct{})
		go func() {
			c.FlushNow(func() {
				mu.Lock()
				events = append(events, "reset")
				mu.Unlock()
			})
			close(resetDone)
		}()

		// FlushNow must stay blocked until the in-flight Apply flush completes.
		select {
		case <-resetDone:
			t.Fatal("FlushNow ran concurrently with in-flight flush")
		case <-time.After(30 * time.Millisecond):
		}

		close(releaseFlush)
		select {
		case <-resetDone:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for FlushNow")
		}

		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		want := []string{"apply:start", "apply:end", "reset"}
		if len(events) != len(want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
		for i := range want {
			if events[i] != want[i] {
				t.Fatalf("events = %v, want %v", events, want)
			}
		}
	})
}

func TestSnapshotCoalescerCloseAndContextCancellation(t *testing.T) {
	t.Run("Close stops pending timer and waits for worker", func(t *testing.T) {
		var afterClose atomic.Bool
		var flushes atomic.Int32
		c := newSnapshotCoalescer(context.Background(), 60*time.Millisecond, func(context.Context) {
			flushes.Add(1)
			if afterClose.Load() {
				t.Error("flush called after Close returned")
			}
		})

		c.Trigger()
		time.Sleep(10 * time.Millisecond)
		c.Close()
		afterClose.Store(true)

		// Triggers and FlushNow after Close must be no-ops.
		c.Trigger()
		c.FlushNow(func() {
			t.Error("FlushNow callback ran after Close")
		})

		time.Sleep(100 * time.Millisecond)
		if got := flushes.Load(); got != 0 {
			t.Fatalf("flushes = %d, want 0", got)
		}
	})

	t.Run("Close waits for in-flight flush and cancels its context", func(t *testing.T) {
		started := make(chan struct{})
		var flushExited atomic.Bool

		c := newSnapshotCoalescer(context.Background(), 10*time.Millisecond, func(ctx context.Context) {
			close(started)
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			flushExited.Store(true)
		})

		c.Trigger()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for flush start")
		}

		c.Close()
		if !flushExited.Load() {
			t.Fatal("Close returned before in-flight flush finished")
		}
	})

	t.Run("parent context cancellation stops pending flush", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var flushes atomic.Int32
		c := newSnapshotCoalescer(ctx, 60*time.Millisecond, func(context.Context) {
			flushes.Add(1)
		})

		c.Trigger()
		time.Sleep(10 * time.Millisecond)
		cancel()
		c.Close()

		time.Sleep(100 * time.Millisecond)
		if got := flushes.Load(); got != 0 {
			t.Fatalf("flushes = %d, want 0", got)
		}
	})
}
