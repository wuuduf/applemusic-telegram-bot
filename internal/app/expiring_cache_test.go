package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExpiringCacheKeepsResultsUntilTheyExpire(t *testing.T) {
	cache := newExpiringCache(time.Minute, 8, func(value int) bool { return value != 0 })
	now := time.Now()
	cache.now = func() time.Time { return now }
	loads := 0
	get := func(value int, err error) int {
		got, gotErr := cache.get(context.Background(), "key", func() (int, error) { loads++; return value, err })
		if !errors.Is(gotErr, err) {
			t.Fatalf("error = %v, want %v", gotErr, err)
		}
		return got
	}

	failure := errors.New("offline")
	get(1, failure)
	get(0, nil) // rejected by keep
	if got := get(2, nil); got != 2 || loads != 3 {
		t.Fatalf("got %d after %d loads: errors and rejected values must not be kept", got, loads)
	}
	now = now.Add(time.Minute - time.Second)
	if got := get(3, nil); got != 2 || loads != 3 {
		t.Fatalf("got %d after %d loads, want the kept value", got, loads)
	}
	now = now.Add(time.Second)
	if got := get(4, nil); got != 4 || loads != 4 {
		t.Fatalf("got %d after %d loads, want a new value after the TTL", got, loads)
	}
	cache.put("key", 5)
	if got := get(6, nil); got != 5 || loads != 4 {
		t.Fatalf("got %d after %d loads, want the value that was put", got, loads)
	}
}

func TestExpiringCacheSharesOneLoad(t *testing.T) {
	cache := newExpiringCache[int](time.Minute, 8, nil)
	started, release := make(chan struct{}), make(chan struct{})
	var loads atomic.Int32
	load := func() (int, error) {
		if loads.Add(1) == 1 {
			close(started)
		}
		<-release
		return 7, nil
	}
	var group sync.WaitGroup
	results := make([]int, 10)
	group.Go(func() { results[0], _ = cache.get(context.Background(), "key", load) })
	<-started
	for index := range results[1:] {
		group.Go(func() { results[index+1], _ = cache.get(context.Background(), "key", load) })
	}
	// A caller that gives up neither blocks nor disturbs the others.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cache.get(canceled, "key", load); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller got %v", err)
	}
	// An older load that ends after put must not replace the newer value.
	cache.put("key", 8)
	close(release)
	group.Wait()
	for index, result := range results {
		if result != 7 && result != 8 {
			t.Fatalf("caller %d got %d", index, result)
		}
	}
	if got, _ := cache.get(context.Background(), "key", load); got != 8 || loads.Load() != 1 {
		t.Fatalf("got %d after %d loads, want the newer value and one load", got, loads.Load())
	}
}

func TestExpiringCacheSurvivesPanic(t *testing.T) {
	cache := newExpiringCache[int](time.Minute, 8, nil)
	started, release, recovered := make(chan struct{}), make(chan struct{}), make(chan any)
	go func() {
		defer func() { recovered <- recover() }()
		_, _ = cache.get(context.Background(), "key", func() (int, error) {
			close(started)
			<-release
			panic("broken")
		})
	}()
	<-started
	waiting := make(chan error)
	go func() {
		_, err := cache.get(context.Background(), "key", func() (int, error) { return 1, nil })
		waiting <- err
	}()
	time.Sleep(20 * time.Millisecond) // let the second caller join
	close(release)
	if got := <-recovered; got != "broken" {
		t.Fatalf("recovered %v", got)
	}
	if err := <-waiting; err != nil && !errors.Is(err, errSharedLoadFailed) {
		t.Fatalf("waiting caller got %v", err)
	}
	if got, err := cache.get(context.Background(), "key", func() (int, error) { return 1, nil }); got != 1 || err != nil {
		t.Fatalf("after the panic: %d, %v", got, err)
	}
}

func TestExpiringCacheStaysWithinLimit(t *testing.T) {
	cache := newExpiringCache[int](time.Minute, 3, nil)
	now := time.Now()
	cache.now = func() time.Time { return now }
	for index := range 5 {
		cache.put(fmt.Sprint(index), index)
		now = now.Add(time.Second)
	}
	if len(cache.entries) != 3 || cache.entries["0"] != nil || cache.entries["1"] != nil {
		t.Fatalf("the oldest entries must go first: %v", cache.entries)
	}
	now = now.Add(time.Hour)
	cache.put("new", 1)
	if len(cache.entries) != 1 {
		t.Fatalf("expired entries stayed: %v", cache.entries)
	}

	var none *expiringCache[int]
	none.put("key", 1)
	if got, err := none.get(context.Background(), "key", func() (int, error) { return 2, nil }); got != 2 || err != nil {
		t.Fatalf("nil cache returned %d, %v", got, err)
	}
}
