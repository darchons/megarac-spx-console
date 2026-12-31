package kvm

import (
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
