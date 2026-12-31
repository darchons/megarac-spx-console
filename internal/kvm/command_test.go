package kvm

import (
	"context"
	"testing"
	"time"
)

// TestNextBackoff pins the reconnect backoff: doubles from the floor,
// caps at the ceiling, never shrinks.
func TestNextBackoff(t *testing.T) {
	cur := reconnectMinBackoff
	want := []time.Duration{4, 8, 16, 32, 60, 60}
	for i, w := range want {
		cur = nextBackoff(cur)
		if cur != w*time.Second {
			t.Fatalf("step %d: backoff = %s, want %ds", i, cur, w)
		}
	}
}

// TestSessionDemand pins viewer gating: wait blocks until acquire, release
// cancels the live session context, re-acquire re-arms.
func TestSessionDemand(t *testing.T) {
	d := newSessionDemand()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- d.wait(ctx) }()
	select {
	case <-done:
		t.Fatal("wait returned before acquire")
	case <-time.After(50 * time.Millisecond):
	}
	d.acquire()
	if !<-done {
		t.Fatal("wait returned false after acquire")
	}
	sctx := d.sessionCtx(ctx)
	d.release()
	if sctx.Err() == nil {
		t.Fatal("release did not cancel session context")
	}
	if d.wanted() {
		t.Fatal("wanted after release")
	}
	// Session context minted while unwanted is cancelled up front.
	if d.sessionCtx(ctx).Err() == nil {
		t.Fatal("sessionCtx while idle not cancelled")
	}
	d.acquire()
	if !d.wait(ctx) || d.sessionCtx(ctx).Err() != nil {
		t.Fatal("re-acquire did not re-arm")
	}
}
