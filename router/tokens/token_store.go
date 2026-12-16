package tokens

import (
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	tokenMinTTL        = time.Minute * 60
	tokenExpirySkew    = time.Minute
	tokenSweepInterval = time.Minute * 5
)

type TokenStore struct {
	sync.Mutex
	entries   map[string]time.Time
	lastSweep time.Time
}

var (
	_tokens     *TokenStore
	_tokensOnce sync.Once
)

// Returns the global unique token store cache. This is used to validate
// one time token usage by storing any received tokens in a local memory
// map until they are ready to expire.
func getTokenStore() *TokenStore {
	_tokensOnce.Do(func() {
		_tokens = &TokenStore{
			entries:   make(map[string]time.Time),
			lastSweep: time.Now(),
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
func (t *TokenStore) IsValidTokenUntil(token string, exp *jwt.NumericDate) bool {
	now := time.Now()
	ttl := tokenMinTTL
	if exp != nil && !exp.IsZero() {
		if d := exp.Sub(now) + tokenExpirySkew; d > ttl {
			ttl = d
		}
	}

	t.Lock()
	defer t.Unlock()

	if now.Sub(t.lastSweep) >= tokenSweepInterval {
		for k, expiresAt := range t.entries {
			if !now.Before(expiresAt) {
				delete(t.entries, k)
			}
		}
		t.lastSweep = now
	}

	if expiresAt, exists := t.entries[token]; exists && now.Before(expiresAt) {
		return false
	}

	t.entries[token] = now.Add(ttl)
	return true
}

func (t *TokenStore) delete(token string) {
	t.Lock()
	defer t.Unlock()
	delete(t.entries, token)
}

func (t *TokenStore) expiresAt(token string) (time.Time, bool) {
	t.Lock()
	defer t.Unlock()
	exp, ok := t.entries[token]
	return exp, ok
}
