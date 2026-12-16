package server

import (
	"testing"
	"time"

	"github.com/franela/goblin"
)

func TestConsoleThrottle(t *testing.T) {
	g := goblin.Goblin(t)

	g.Describe("ConsoleThrottle", func() {
		g.It("blocks messages once the per-period limit is exceeded", func() {
			t := newConsoleThrottle(1, time.Second)
			g.Assert(t.Allow()).IsTrue()
			g.Assert(t.Allow()).IsFalse()
			g.Assert(t.Allow()).IsFalse()
		})

		g.It("calls strike once per throttled period", func() {
			t := newConsoleThrottle(1, time.Millisecond*50)

			var times int
			t.strike = func() {
				times++
			}

			g.Assert(t.Allow()).IsTrue()
			g.Assert(t.Allow()).IsFalse()
			g.Assert(t.Allow()).IsFalse()
			g.Assert(times).Equal(1)

			time.Sleep(time.Millisecond * 80)
			g.Assert(t.Allow()).IsTrue()
			g.Assert(t.Allow()).IsFalse()
			g.Assert(t.Allow()).IsFalse()
			g.Assert(times).Equal(2)
		})

		g.It("is properly reset", func() {
			t := newConsoleThrottle(10, time.Second)

			for i := 0; i < 10; i++ {
				g.Assert(t.Allow()).IsTrue()
			}
			g.Assert(t.Allow()).IsFalse()
			t.Reset()
			g.Assert(t.Allow()).IsTrue()
		})
	})
}

func BenchmarkConsoleThrottle(b *testing.B) {
	t := newConsoleThrottle(10, time.Millisecond*10)

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		t.Allow()
	}
}
