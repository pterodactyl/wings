package system

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func MutexLocked(m *sync.RWMutex) bool {
	unlocked := m.TryLock()
	if unlocked {
		m.Unlock()
	}
	return !unlocked
}

func TestSink(t *testing.T) {
	t.Run("On pushes additional channels to a sink", func(t *testing.T) {
		pool := &SinkPool{}
		assert.Empty(t, pool.sinks)

		c1 := make(chan []byte, 1)
		pool.On(c1)

		assert.Len(t, pool.sinks, 1)
		assert.False(t, MutexLocked(&pool.mu))
	})

	t.Run("Off", func(t *testing.T) {
		t.Run("works when no sinks are registered", func(t *testing.T) {
			pool := &SinkPool{}
			ch := make(chan []byte, 1)

			assert.Empty(t, pool.sinks)
			pool.Off(ch)

			assert.Empty(t, pool.sinks)
			assert.False(t, MutexLocked(&pool.mu))
		})

		t.Run("does not remove any sinks when the channel does not match", func(t *testing.T) {
			pool := &SinkPool{}
			ch := make(chan []byte, 1)
			ch2 := make(chan []byte, 1)

			pool.On(ch)
			assert.Len(t, pool.sinks, 1)

			pool.Off(ch2)
			assert.Len(t, pool.sinks, 1)
			assert.Equal(t, ch, pool.sinks[0])
			assert.False(t, MutexLocked(&pool.mu))
		})

		t.Run("removes a channel and maintains the order", func(t *testing.T) {
			pool := &SinkPool{}
			channels := make([]chan []byte, 8)
			for i := 0; i < len(channels); i++ {
				channels[i] = make(chan []byte, 1)
				pool.On(channels[i])
			}

			assert.Len(t, pool.sinks, 8)

			pool.Off(channels[2])
			assert.Len(t, pool.sinks, 7)
			assert.Equal(t, channels[1], pool.sinks[1])
			assert.Equal(t, channels[3], pool.sinks[2])
			assert.False(t, MutexLocked(&pool.mu))
		})

		t.Run("does not panic if a nil channel is provided", func(t *testing.T) {
			pool := &SinkPool{}
			ch := make([]chan []byte, 1)

			require.NotPanics(t, func() {
				pool.On(ch[0])
				pool.Off(ch[0])
			})
			assert.Empty(t, pool.sinks)
		})
	})

	t.Run("Push", func(t *testing.T) {
		t.Run("works when no sinks are registered", func(t *testing.T) {
			pool := &SinkPool{}
			assert.Empty(t, pool.sinks)
			pool.Push([]byte("test"))
			assert.False(t, MutexLocked(&pool.mu))
		})

		t.Run("sends data to every registered sink", func(t *testing.T) {
			pool := &SinkPool{}
			ch1 := make(chan []byte, 1)
			ch2 := make(chan []byte, 1)

			pool.On(ch1)
			pool.On(ch2)

			assert.Len(t, pool.sinks, 2)
			b := []byte("test")
			pool.Push(b)

			assert.False(t, MutexLocked(&pool.mu))
			assert.Equal(t, b, <-ch1)
			assert.Equal(t, b, <-ch2)
			assert.Len(t, pool.sinks, 2)
		})

		t.Run("uses a ring-buffer to avoid blocking when the channel is full", func(t *testing.T) {
			pool := &SinkPool{}
			ch1 := make(chan []byte, 1)
			ch2 := make(chan []byte, 2)
			ch3 := make(chan []byte)

			ch1 <- []byte("pre-test")
			ch2 <- []byte("pre-test")
			ch2 <- []byte("pre-test 2")

			pool.On(ch1)
			pool.On(ch2)
			pool.On(ch3)

			pool.Push([]byte("testing"))
			time.Sleep(time.Millisecond * 20)

			assert.False(t, MutexLocked(&pool.mu))
			assert.Equal(t, []byte("testing"), <-ch1)
			assert.Equal(t, []byte("pre-test 2"), <-ch2)
			assert.Equal(t, []byte("testing"), <-ch2)

			pool.Push([]byte("testing 2"))
			time.Sleep(time.Millisecond * 20)

			assert.False(t, MutexLocked(&pool.mu))
			assert.Equal(t, []byte("testing 2"), <-ch1)
			assert.Equal(t, []byte("testing 2"), <-ch2)
		})

		t.Run("preserves FIFO order on ring-buffer eviction", func(t *testing.T) {
			pool := &SinkPool{}
			ch := make(chan []byte, 4)
			pool.On(ch)

			for i := 0; i < 100; i++ {
				pool.Push([]byte(fmt.Sprintf("iteration %d", i)))
			}

			assert.False(t, MutexLocked(&pool.mu))
			assert.Len(t, ch, 4)
			assert.Equal(t, []byte("iteration 96"), <-ch)
			assert.Equal(t, []byte("iteration 97"), <-ch)
			assert.Equal(t, []byte("iteration 98"), <-ch)
			assert.Equal(t, []byte("iteration 99"), <-ch)
			assert.Empty(t, ch)
		})

		t.Run("handles concurrent pushes safely", func(t *testing.T) {
			pool := &SinkPool{}
			ch := make(chan []byte, 4)
			pool.On(ch)

			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for j := 0; j < 25; j++ {
						pool.Push([]byte(fmt.Sprintf("%d-%d", id, j)))
					}
				}(i)
			}
			wg.Wait()

			assert.Len(t, ch, 4)
		})
	})

	t.Run("Destroy", func(t *testing.T) {
		t.Run("works if no sinks are registered", func(t *testing.T) {
			pool := &SinkPool{}
			pool.Destroy()
			assert.False(t, MutexLocked(&pool.mu))
		})

		t.Run("closes all channels fully", func(t *testing.T) {
			pool := &SinkPool{}
			ch1 := make(chan []byte, 1)
			ch2 := make(chan []byte, 1)

			pool.On(ch1)
			pool.On(ch2)

			assert.Len(t, pool.sinks, 2)
			pool.Destroy()
			assert.Empty(t, pool.sinks)

			_, ok1 := <-ch1
			_, ok2 := <-ch2
			assert.False(t, ok1)
			assert.False(t, ok2)
		})

		t.Run("works when a sink channel is nil", func(t *testing.T) {
			pool := &SinkPool{}
			ch := make([]chan []byte, 2)

			pool.On(ch[0])
			pool.On(ch[1])

			pool.Destroy()
			assert.False(t, MutexLocked(&pool.mu))
		})
	})
}
