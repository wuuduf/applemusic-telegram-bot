package app

import (
	"context"
	"errors"
	"sync"
	"time"
)

// expiringCache keeps the results of repeated Apple Music requests for a short
// time, and lets requests for the same key that arrive together share one. The
// values go to several callers at once, so nobody may modify them. A nil cache
// keeps nothing.
type expiringCache[Value any] struct {
	ttl   time.Duration
	limit int
	keep  func(Value) bool // nil keeps every result; errors are never kept
	now   func() time.Time

	mu      sync.Mutex
	entries map[string]*expiringEntry[Value]
}

type expiringEntry[Value any] struct {
	ready   chan struct{} // closed when value and err are set
	expires time.Time     // zero while loading; guarded by the cache's mu
	value   Value
	err     error
}

// errSharedLoadFailed is what waiting callers get if the load they share panicked.
var errSharedLoadFailed = errors.New("shared request failed")

func newExpiringCache[Value any](ttl time.Duration, limit int, keep func(Value) bool) *expiringCache[Value] {
	return &expiringCache[Value]{ttl: ttl, limit: limit, keep: keep, now: time.Now,
		entries: make(map[string]*expiringEntry[Value])}
}

// get returns the value for key, calling load if there is none. ctx only ends
// the wait for a load that another caller started. That caller may leave first,
// so load must not depend on the context of a single request.
func (cache *expiringCache[Value]) get(ctx context.Context, key string, load func() (Value, error)) (Value, error) {
	if cache == nil {
		return load()
	}
	cache.mu.Lock()
	if entry := cache.entries[key]; entry != nil && (entry.expires.IsZero() || cache.now().Before(entry.expires)) {
		cache.mu.Unlock()
		select {
		case <-entry.ready:
			return entry.value, entry.err
		case <-ctx.Done():
			var none Value
			return none, ctx.Err()
		}
	}
	entry := &expiringEntry[Value]{ready: make(chan struct{}), err: errSharedLoadFailed}
	cache.insertLocked(key, entry)
	cache.mu.Unlock()

	defer func() {
		cache.mu.Lock()
		if entry.err == nil && (cache.keep == nil || cache.keep(entry.value)) {
			entry.expires = cache.now().Add(cache.ttl)
		} else if cache.entries[key] == entry {
			delete(cache.entries, key)
		}
		cache.mu.Unlock()
		close(entry.ready)
	}()
	entry.value, entry.err = load()
	return entry.value, entry.err
}

// put replaces the value for key with one that was loaded elsewhere.
func (cache *expiringCache[Value]) put(key string, value Value) {
	if cache == nil {
		return
	}
	entry := &expiringEntry[Value]{ready: make(chan struct{}), value: value}
	close(entry.ready)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry.expires = cache.now().Add(cache.ttl)
	cache.insertLocked(key, entry)
}

// insertLocked adds an entry. A full cache first drops what has expired, then
// the entry that would expire next. Entries that are still loading stay.
func (cache *expiringCache[Value]) insertLocked(key string, entry *expiringEntry[Value]) {
	if _, replaces := cache.entries[key]; !replaces && len(cache.entries) >= cache.limit {
		now := cache.now()
		var oldestKey string
		var oldest *expiringEntry[Value]
		for other, candidate := range cache.entries {
			if candidate.expires.IsZero() {
				continue
			}
			if !now.Before(candidate.expires) {
				delete(cache.entries, other)
			} else if oldest == nil || candidate.expires.Before(oldest.expires) {
				oldestKey, oldest = other, candidate
			}
		}
		if oldest != nil && len(cache.entries) >= cache.limit {
			delete(cache.entries, oldestKey)
		}
	}
	cache.entries[key] = entry
}
