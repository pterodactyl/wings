package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestConsoleThrottle(t *testing.T) {
	t.Run("blocks messages once the per-period limit is exceeded", func(t *testing.T) {
		ct := newConsoleThrottle(1, time.Second)
		assert.True(t, ct.Allow())
		assert.False(t, ct.Allow())
		assert.False(t, ct.Allow())
	})

	t.Run("calls strike once per throttled period", func(t *testing.T) {
		ct := newConsoleThrottle(1, time.Millisecond*50)

		var times int
		ct.strike = func() {
			times++
		}

		assert.True(t, ct.Allow())
		assert.False(t, ct.Allow())
		assert.False(t, ct.Allow())
		assert.Equal(t, 1, times)

		time.Sleep(time.Millisecond * 80)
		assert.True(t, ct.Allow())
		assert.False(t, ct.Allow())
		assert.False(t, ct.Allow())
		assert.Equal(t, 2, times)
	})

	t.Run("is properly reset", func(t *testing.T) {
		ct := newConsoleThrottle(10, time.Second)

		for i := 0; i < 10; i++ {
			assert.True(t, ct.Allow())
		}
		assert.False(t, ct.Allow())
		ct.Reset()
		assert.True(t, ct.Allow())
	})
}

func TestConsoleThrottleAllowBytes(t *testing.T) {
	// Budget of 4 line units per second.
	ct := newConsoleThrottle(4, time.Second)
	var strikes int
	ct.strike = func() { strikes++ }

	// Lines up to 1024 bytes consume 1 unit.
	if !ct.AllowBytes(1024) {
		t.Fatal("expected 1024-byte line (1 unit) to be allowed")
	}
	// A 2049-byte line consumes ceil(2049/1024) = 3 units (total 4 of 4).
	if !ct.AllowBytes(2049) {
		t.Fatal("expected 2049-byte line (3 units) to fit in remaining budget")
	}
	// Next line exceeds budget and triggers strike exactly once.
	if ct.AllowBytes(1) {
		t.Fatal("expected line after budget exhaustion to be throttled")
	}
	if ct.AllowBytes(1) {
		t.Fatal("expected subsequent line to remain throttled")
	}
	if strikes != 1 {
		t.Fatalf("expected strike to fire once while throttled, got %d", strikes)
	}

	// Resetting restores capacity, and a single oversized line (> budget) is rejected.
	ct.Reset()
	if ct.AllowBytes(5000) {
		t.Fatal("expected 5000-byte line (5 units > 4 limit) to be throttled")
	}
}

func BenchmarkConsoleThrottle(b *testing.B) {
	ct := newConsoleThrottle(10, time.Millisecond*10)

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		ct.Allow()
	}
}
