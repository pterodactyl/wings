package system

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocker(t *testing.T) {
	t.Run("IsLocked", func(t *testing.T) {
		l := NewLocker()
		assert.Equal(t, 1, cap(l.ch))
		assert.False(t, l.IsLocked())

		l.ch <- true
		assert.True(t, l.IsLocked())
		<-l.ch
		assert.False(t, l.IsLocked())

		// Any value in the channel indicates locked state.
		l.ch <- false
		assert.True(t, l.IsLocked())
		assert.Equal(t, 1, cap(l.ch))
	})

	t.Run("Acquire", func(t *testing.T) {
		l := NewLocker()
		require.NoError(t, l.Acquire())
		assert.Equal(t, 1, cap(l.ch))
		assert.Equal(t, 1, len(l.ch))

		err := l.Acquire()
		require.ErrorIs(t, err, ErrLockerLocked)
		assert.Equal(t, 1, cap(l.ch))
		assert.Equal(t, 1, len(l.ch))
	})

	t.Run("TryAcquire", func(t *testing.T) {
		l := NewLocker()
		require.NoError(t, l.TryAcquire(context.Background()))
		assert.Equal(t, 1, len(l.ch))
		assert.True(t, l.IsLocked())

		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*100)
		defer cancel()
		err := l.TryAcquire(ctx)
		require.ErrorIs(t, err, ErrLockerLocked)
		assert.True(t, l.IsLocked())

		ctx2, cancel2 := context.WithTimeout(context.Background(), time.Millisecond*500)
		defer cancel2()
		time.AfterFunc(time.Millisecond*50, func() {
			l.Release()
		})
		require.NoError(t, l.TryAcquire(ctx2))
		assert.True(t, l.IsLocked())
	})

	t.Run("Release", func(t *testing.T) {
		l := NewLocker()
		require.NoError(t, l.Acquire())
		assert.True(t, l.IsLocked())
		l.Release()
		assert.Equal(t, 0, len(l.ch))
		assert.False(t, l.IsLocked())

		// Releasing an already unlocked locker is a no-op.
		l.Release()
		assert.Equal(t, 0, len(l.ch))
		assert.False(t, l.IsLocked())
	})
}
