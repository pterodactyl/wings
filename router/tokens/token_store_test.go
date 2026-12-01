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
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if getTokenStore().IsValidToken("token-used-at-once") {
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
	exp := jwt.NumericDate(time.Now().Add(2 * time.Hour))

	require.True(t, ts.IsValidTokenUntil("token-exp-2h", exp))
	require.False(t, ts.IsValidTokenUntil("token-exp-2h", exp))

	item, ok := ts.cache.Items()["token-exp-2h"]
	require.True(t, ok)
	require.Greater(t, time.Until(time.Unix(0, item.Expiration)), 2*time.Hour)
}

// Tokens without an expiry are still burned for the default period.
func TestTokenWithoutExpiryIsBurned(t *testing.T) {
	ts := getTokenStore()

	require.True(t, ts.IsValidTokenUntil("token-no-exp", nil))
	require.False(t, ts.IsValidTokenUntil("token-no-exp", nil))

	item, ok := ts.cache.Items()["token-no-exp"]
	require.True(t, ok)
	require.Greater(t, time.Until(time.Unix(0, item.Expiration)), 59*time.Minute)
}
