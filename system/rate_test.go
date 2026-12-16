package system

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRate(t *testing.T) {
	t.Run("properly rate limits a bucket", func(t *testing.T) {
		r := NewRate(10, time.Millisecond*100)

		for i := 0; i < 100; i++ {
			ok := r.Try()
			if i < 10 && !ok {
				t.Fatalf("should have allowed take on try %d", i)
			} else if i >= 10 && ok {
				t.Fatalf("should have blocked take on try %d", i)
			}
		}
	})

	t.Run("handles rate limiting in chunks", func(t *testing.T) {
		var out []int
		r := NewRate(12, time.Millisecond*10)

		for i := 0; i < 100; i++ {
			if i%20 == 0 {
				time.Sleep(time.Millisecond * 10)
			}
			if r.Try() {
				out = append(out, i)
			}
		}

		assert.Len(t, out, 60)
		assert.Equal(t, 0, out[0])
		assert.Equal(t, 20, out[12])
		assert.Equal(t, 91, out[len(out)-1])
	})

	t.Run("resets back to zero when called", func(t *testing.T) {
		r := NewRate(10, time.Second)
		for i := 0; i < 100; i++ {
			if i%10 == 0 {
				r.Reset()
			}
			assert.True(t, r.Try())
		}
		assert.False(t, r.Try(), "final attempt should not allow taking")
	})
}

func BenchmarkRate_Try(b *testing.B) {
	r := NewRate(10, time.Millisecond*100)

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r.Try()
	}
}
