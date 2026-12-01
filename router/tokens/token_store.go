package tokens

import (
	"sync"
	"time"

	"github.com/gbrlsnchs/jwt/v3"
	"github.com/patrickmn/go-cache"
)

const tokenMinTTL = time.Minute * 60
const tokenExpirySkew = time.Minute

type TokenStore struct {
	sync.Mutex
	cache *cache.Cache
}

var (
	_tokens     *TokenStore
	_tokensOnce sync.Once
)

// Returns the global unique token store cache. This is used to validate
// one time token usage by storing any received tokens in a local memory
// cache until they are ready to expire.
func getTokenStore() *TokenStore {
	_tokensOnce.Do(func() {
		_tokens = &TokenStore{
			cache: cache.New(time.Minute*60, time.Minute*5),
		}
	})

	return _tokens
}

// Checks if a token is valid or not.
func (t *TokenStore) IsValidToken(token string) bool {
	return t.IsValidTokenUntil(token, nil)
}

// Checks if a token is valid or not, keeping the record of its use until at
// least the token's own expiry (plus a small skew). Tokens without an expiry
// are kept for the default period.
func (t *TokenStore) IsValidTokenUntil(token string, exp *jwt.Time) bool {
	ttl := tokenMinTTL
	if exp != nil && !exp.IsZero() {
		if d := time.Until(exp.Time) + tokenExpirySkew; d > ttl {
			ttl = d
		}
	}

	t.Lock()
	defer t.Unlock()

	_, exists := t.cache.Get(token)

	if !exists {
		t.cache.Set(token, "", ttl)
	}

	return !exists
}
