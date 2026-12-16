package system

import (
	"context"
	"sync"
	"time"
)

// revocationRetention is how long per-key revocation timestamps are retained
// to cover in-flight handshakes that started before Cancel was called.
const revocationRetention = 10 * time.Minute

type ctxHolder struct {
	ctx    context.Context
	cancel context.CancelFunc
	refs   int
}

type ContextBag struct {
	mu         sync.Mutex
	ctx        context.Context
	items      map[string]ctxHolder
	revoked    map[string]time.Time
	revokedAll time.Time
}

func NewContextBag(ctx context.Context) *ContextBag {
	return &ContextBag{
		ctx:     ctx,
		items:   make(map[string]ctxHolder),
		revoked: make(map[string]time.Time),
	}
}

func (cb *ContextBag) contextLocked(key string) context.Context {
	h, ok := cb.items[key]
	if !ok {
		ctx, cancel := context.WithCancel(cb.ctx) //nolint:gosec // cancel is stored and called by Release, Cancel, or CancelAll
		h = ctxHolder{ctx: ctx, cancel: cancel}
	}
	h.refs++
	cb.items[key] = h

	return h.ctx
}

// Context returns a context for the given key. If a value already exists in the
// internal map it is returned, otherwise a new cancelable context is returned.
// This context is shared between all callers until the cancel function is called
// by calling Cancel or CancelAll.
func (cb *ContextBag) Context(key string) context.Context {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	return cb.contextLocked(key)
}

// ContextSince returns a context for key unless key (or all keys) was canceled
// at or after since. When since is zero, no prior cancellation check is applied.
func (cb *ContextBag) ContextSince(key string, since time.Time) (context.Context, bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if !since.IsZero() {
		if !cb.revokedAll.IsZero() && !cb.revokedAll.Before(since) {
			return nil, false
		}
		if t, ok := cb.revoked[key]; ok && !t.Before(since) {
			return nil, false
		}
	}

	return cb.contextLocked(key), true
}

// Release decrements the reference count for key if ctx is still the active
// context for that key, canceling and removing it once no holders remain.
func (cb *ContextBag) Release(key string, ctx context.Context) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	h, ok := cb.items[key]
	if !ok || h.ctx != ctx {
		return
	}
	h.refs--
	if h.refs <= 0 {
		h.cancel()
		delete(cb.items, key)
		return
	}
	cb.items[key] = h
}

func (cb *ContextBag) Cancel(key string) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := time.Now()
	if cb.revoked == nil {
		cb.revoked = make(map[string]time.Time)
	}
	cutoff := now.Add(-revocationRetention)
	for k, t := range cb.revoked {
		if t.Before(cutoff) {
			delete(cb.revoked, k)
		}
	}
	cb.revoked[key] = now

	if v, ok := cb.items[key]; ok {
		v.cancel()
		delete(cb.items, key)
	}
}

func (cb *ContextBag) CancelAll() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.revokedAll = time.Now()
	for _, v := range cb.items {
		v.cancel()
	}

	cb.items = make(map[string]ctxHolder)
	cb.revoked = make(map[string]time.Time)
}
