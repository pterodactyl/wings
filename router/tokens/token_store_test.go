package tokens

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gbrlsnchs/jwt/v3"
	"github.com/stretchr/testify/require"
)

// A token is accepted only once.
func TestTokenIsAcceptedOnce(t *testing.T) {
	ts := getTokenStore()
	const key = "token-used-at-once"
	t.Cleanup(func() { ts.cache.Delete(key) })

	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ts.IsValidToken(key) {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), accepted.Load())
}

// The record of a used token outlives the token itself.
func TestTokenRecordOutlivesExpiry(t *testing.T) {
	ts := getTokenStore()
	const key = "token-exp-2h"
	t.Cleanup(func() { ts.cache.Delete(key) })
	exp := jwt.NumericDate(time.Now().Add(2 * time.Hour))

	require.True(t, ts.IsValidTokenUntil(key, exp))
	require.False(t, ts.IsValidTokenUntil(key, exp))

	item, ok := ts.cache.Items()[key]
	require.True(t, ok)
	require.Greater(t, time.Until(time.Unix(0, item.Expiration)), 2*time.Hour)
}

// Tokens without an expiry are still burned for the default period.
func TestTokenWithoutExpiryIsBurned(t *testing.T) {
	ts := getTokenStore()
	const key = "token-no-exp"
	t.Cleanup(func() { ts.cache.Delete(key) })

	require.True(t, ts.IsValidTokenUntil(key, nil))
	require.False(t, ts.IsValidTokenUntil(key, nil))

	item, ok := ts.cache.Items()[key]
	require.True(t, ok)
	require.Greater(t, time.Until(time.Unix(0, item.Expiration)), 59*time.Minute)
}
