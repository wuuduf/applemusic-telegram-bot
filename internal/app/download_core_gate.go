package app

import (
	"context"
	"strings"
	"sync"
)

const maxDownloadCoreConcurrency = 4

// downloadCoreGate limits how many downloads run in the download core
// (manifest handling, decryption, MP4Box/ffmpeg post-processing) at once. With
// the default limit of 1 it behaves exactly like a mutex. With a higher limit
// different items download in parallel, while two downloads of the same item
// (which write the same files) still run one after the other.
type downloadCoreGate struct {
	slots chan struct{}
	keyLocks
}

// keyLocks is a set of locks addressed by name. The zero value is ready to
// use; a lock only exists while someone holds or waits for it.
type keyLocks struct {
	mu   sync.Mutex
	keys map[string]*keyLock
}

type keyLock struct {
	slot    chan struct{}
	waiters int
}

// lock blocks until nobody else holds key and returns the func that releases
// it. onWait (may be nil) is called first when that takes waiting. An empty
// key locks nothing.
func (l *keyLocks) lock(ctx context.Context, key string, onWait func()) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if key == "" {
		return func() {}, nil
	}
	l.mu.Lock()
	entry := l.keys[key]
	if entry == nil {
		if l.keys == nil {
			l.keys = make(map[string]*keyLock)
		}
		entry = &keyLock{slot: make(chan struct{}, 1)}
		l.keys[key] = entry
	}
	entry.waiters++
	l.mu.Unlock()
	select {
	case entry.slot <- struct{}{}:
	default:
		if onWait != nil {
			onWait()
		}
		select {
		case entry.slot <- struct{}{}:
		case <-ctx.Done():
			l.removeWaiter(key, entry)
			return nil, ctx.Err()
		}
	}
	return sync.OnceFunc(func() {
		<-entry.slot
		l.removeWaiter(key, entry)
	}), nil
}

func (l *keyLocks) removeWaiter(key string, entry *keyLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry.waiters--
	if entry.waiters == 0 {
		delete(l.keys, key)
	}
}

func newDownloadCoreGate(limit int) *downloadCoreGate {
	if limit < 1 {
		limit = 1
	}
	if limit > maxDownloadCoreConcurrency {
		limit = maxDownloadCoreConcurrency
	}
	return &downloadCoreGate{slots: make(chan struct{}, limit)}
}

// acquire blocks until the item identified by key may download and returns
// the func that gives the slot back. An empty key only takes a slot.
func (g *downloadCoreGate) acquire(ctx context.Context, key string) (func(), error) {
	// Key before slot: a download waiting for its twin must not hold a slot
	// that another item could use.
	releaseKey, err := g.lock(ctx, strings.TrimSpace(key), nil)
	if err != nil {
		return nil, err
	}
	select {
	case g.slots <- struct{}{}:
	case <-ctx.Done():
		releaseKey()
		return nil, ctx.Err()
	}
	release := sync.OnceFunc(func() {
		<-g.slots
		releaseKey()
	})
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func telegramDownloadConcurrency() int {
	n := Config.TelegramDownloadConcurrency
	if n < 1 {
		return 1
	}
	if n > maxDownloadCoreConcurrency {
		return maxDownloadCoreConcurrency
	}
	return n
}

// acquireDownloadCore takes a download-core slot for one media item. Bots
// built without a gate (tests) get a serial one on first use.
func (b *TelegramBot) acquireDownloadCore(ctx context.Context, mediaType string, mediaID string) (func(), error) {
	if ctx == nil {
		ctx = b.operationContext()
	}
	b.downloadCoreOnce.Do(func() {
		if b.downloadCore == nil {
			b.downloadCore = newDownloadCoreGate(1)
		}
	})
	key := ""
	if strings.TrimSpace(mediaID) != "" {
		key = strings.TrimSpace(mediaType) + ":" + strings.TrimSpace(mediaID)
	}
	return b.downloadCore.acquire(ctx, key)
}
