package snapcache

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMirrorSteadyAndOddAndTransition(t *testing.T) {
	var gen atomic.Uint64
	gen.Store(2)

	var backing atomic.Int64
	backing.Store(100)

	var builds atomic.Int64
	var midBuildHook func()

	m := NewMirror[int64](
		func() uint64 { return gen.Load() },
		func() (int64, error) {
			builds.Add(1)
			v := backing.Load()
			if midBuildHook != nil {
				midBuildHook()
			}
			return v, nil
		},
	)

	// 1. Steady-state even generation caches on first build and hits O(1) afterwards.
	v, g, err := m.Load()
	if err != nil || v != 100 || g != 2 {
		t.Fatalf("unexpected initial Load: v=%d g=%d err=%v", v, g, err)
	}
	if builds.Load() != 1 {
		t.Fatalf("expected 1 build, got %d", builds.Load())
	}

	v, g, err = m.Load()
	if err != nil || v != 100 || g != 2 {
		t.Fatalf("unexpected cached Load: v=%d g=%d err=%v", v, g, err)
	}
	if builds.Load() != 1 {
		t.Fatalf("expected cached hit with 1 build, got %d", builds.Load())
	}

	// 2. Odd generation (in-flight write) returns value to caller but NEVER caches.
	gen.Store(3)
	backing.Store(200)
	v, g, err = m.Load()
	if err != nil || v != 200 || g != 3 {
		t.Fatalf("unexpected odd Load: v=%d g=%d err=%v", v, g, err)
	}
	if builds.Load() != 2 {
		t.Fatalf("expected 2 builds, got %d", builds.Load())
	}

	// Second load while still odd must rebuild rather than hitting cache.
	backing.Store(205)
	v, g, err = m.Load()
	if err != nil || v != 205 || g != 3 {
		t.Fatalf("unexpected second odd Load: v=%d g=%d err=%v", v, g, err)
	}
	if builds.Load() != 3 {
		t.Fatalf("expected 3 builds (no caching during odd gen), got %d", builds.Load())
	}

	// 3. R-15 critical invariant: build starts at even gen=4 reading pre-commit value 205,
	// while writer runs 4 -> 5 -> 6 and updates backing to 300 before buildFn returns.
	// Mirror MUST NOT pin stale value 205 onto steady generation 6.
	gen.Store(4)
	midBuildHook = func() {
		gen.Store(5)
		backing.Store(300)
		gen.Store(6)
	}
	v, g, err = m.Load()
	midBuildHook = nil
	if err != nil || v != 205 || g&1 != 1 {
		t.Fatalf("unexpected transitional Load (must return odd uncacheable gen): v=%d g=%d err=%v", v, g, err)
	}
	qc := NewQueryCache[string, int64](8)
	qc.Put(g, "k", v)
	if _, ok := qc.Get(6, "k"); ok {
		t.Fatal("transitional Load generation must never populate QueryCache for steady generation 6")
	}

	// Subsequent Load at steady generation 6 MUST rebuild and return fresh 300!
	v, g, err = m.Load()
	if err != nil || v != 300 || g != 6 {
		t.Fatalf("R-15 violation: expected fresh value 300 at gen 6, got v=%d g=%d err=%v", v, g, err)
	}

	// Next Load at generation 6 hits steady cache without rebuilding.
	prevBuilds := builds.Load()
	v, g, err = m.Load()
	if err != nil || v != 300 || g != 6 || builds.Load() != prevBuilds {
		t.Fatalf("expected steady cache hit at gen 6, builds=%d->%d", prevBuilds, builds.Load())
	}
}

func TestMirrorInvalidateAndError(t *testing.T) {
	var gen atomic.Uint64
	gen.Store(2)

	var val atomic.Int64
	val.Store(10)

	var failNext atomic.Bool
	var onBuild func()

	m := NewMirror[int64](
		func() uint64 { return gen.Load() },
		func() (int64, error) {
			if failNext.Load() {
				return 0, errors.New("build failure")
			}
			v := val.Load()
			if onBuild != nil {
				onBuild()
			}
			return v, nil
		},
	)

	// Error is not cached.
	failNext.Store(true)
	if _, _, err := m.Load(); err == nil {
		t.Fatal("expected error from failing buildFn")
	}
	failNext.Store(false)

	v, _, err := m.Load()
	if err != nil || v != 10 {
		t.Fatalf("expected recovery after build error, got v=%d err=%v", v, err)
	}

	// Invalidate forces rebuild even if gen did not change.
	val.Store(20)
	m.Invalidate()
	v, _, err = m.Load()
	if err != nil || v != 20 {
		t.Fatalf("expected 20 after Invalidate, got v=%d err=%v", v, err)
	}

	// Concurrent Invalidate mid-build prevents caching pre-invalidation value.
	m.Invalidate()
	onBuild = func() {
		val.Store(30)
		m.Invalidate()
	}
	v, _, err = m.Load()
	onBuild = nil
	if err != nil || v != 20 {
		t.Fatalf("expected in-flight 20, got v=%d err=%v", v, err)
	}
	// Must rebuild and observe 30 because Invalidate fired during previous build.
	v, _, err = m.Load()
	if err != nil || v != 30 {
		t.Fatalf("expected 30 after mid-build Invalidate, got v=%d err=%v", v, err)
	}
}

func TestMirrorConcurrentSeqlockZeroStaleWindow(t *testing.T) {
	var writeMu sync.Mutex
	var gen atomic.Uint64
	gen.Store(2)
	var committedVal atomic.Uint64
	committedVal.Store(1)

	m := NewMirror[uint64](
		func() uint64 { return gen.Load() },
		func() (uint64, error) {
			// Simulate multi-step read across a slight scheduling window.
			v := committedVal.Load()
			runtime.Gosched()
			return v, nil
		},
	)

	const writers = 4
	const writesPerWriter = 150
	const readers = 12

	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	errCh := make(chan error, readers)

	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					v, _, err := m.Load()
					if err != nil {
						errCh <- err
						return
					}
					if v == 0 {
						errCh <- errors.New("unexpected zero snapshot")
						return
					}
				}
			}
		}()
	}

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			for i := 0; i < writesPerWriter; i++ {
				writeMu.Lock()
				gen.Add(1) // even -> odd (in-flight)
				runtime.Gosched()
				committedVal.Add(1)
				gen.Add(1) // odd -> even (committed steady state)
				writeMu.Unlock()
			}
		}()
	}

	writerWG.Wait()
	close(stopReaders)
	readerWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent reader error: %v", err)
	}

	expectedVal := uint64(1 + writers*writesPerWriter)
	expectedGen := uint64(2 + 2*writers*writesPerWriter)

	gotVal, gotGen, err := m.Load()
	if err != nil {
		t.Fatalf("final Load failed: %v", err)
	}
	if gotGen != expectedGen || gotVal != expectedVal {
		t.Fatalf("stale snapshot pinned after concurrent writes! got (val=%d, gen=%d), want (val=%d, gen=%d)",
			gotVal, gotGen, expectedVal, expectedGen)
	}
}

func TestQueryCacheSemanticsAndConcurrency(t *testing.T) {
	qc := NewQueryCache[string, int](2)

	// Odd generations never cache or hit.
	qc.Put(3, "a", 1)
	if _, ok := qc.Get(3, "a"); ok {
		t.Fatal("odd generation must not cache or hit")
	}

	// Even generation caches up to maxEntries.
	qc.Put(2, "a", 10)
	qc.Put(2, "b", 20)
	if v, ok := qc.Get(2, "a"); !ok || v != 10 {
		t.Fatalf("expected hit a=10, got v=%d ok=%v", v, ok)
	}
	// Updating existing key at maxEntries does not evict others.
	qc.Put(2, "b", 22)
	if v, ok := qc.Get(2, "a"); !ok || v != 10 {
		t.Fatalf("expected a=10 preserved on in-place update, got v=%d ok=%v", v, ok)
	}
	if v, ok := qc.Get(2, "b"); !ok || v != 22 {
		t.Fatalf("expected b=22, got v=%d ok=%v", v, ok)
	}

	// Exceeding maxEntries safely clears old map and stores new entry.
	qc.Put(2, "c", 30)
	if _, ok := qc.Get(2, "a"); ok {
		t.Fatal("expected old entries cleared after exceeding maxEntries")
	}
	if v, ok := qc.Get(2, "c"); !ok || v != 30 {
		t.Fatalf("expected c=30 cached after overflow reset, got v=%d ok=%v", v, ok)
	}

	// Advancing to a newer even generation on Get purges old generation map.
	if _, ok := qc.Get(4, "c"); ok {
		t.Fatal("expected miss on new generation 4")
	}
	if _, ok := qc.Get(2, "c"); ok {
		t.Fatal("expected generation 2 entries purged once generation 4 was observed")
	}

	// Delayed Put from older generation must not clobber newer generation cache.
	qc.Put(6, "fresh", 60)
	qc.Put(4, "stale", 40)
	if v, ok := qc.Get(6, "fresh"); !ok || v != 60 {
		t.Fatalf("stale generation Put clobbered newer generation! got v=%d ok=%v", v, ok)
	}

	// Clear resets everything.
	qc.Clear()
	if _, ok := qc.Get(6, "fresh"); ok {
		t.Fatal("expected miss after Clear()")
	}

	// Concurrent stress test across changing generations.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				gen := uint64(i / 10)
				key := string(rune('a' + (i+id)%5))
				qc.Put(gen, key, i)
				_, _ = qc.Get(gen, key)
			}
		}(g)
	}
	wg.Wait()
}

func TestSingleFlightDeduplication(t *testing.T) {
	sf := NewSingleFlight[int]()
	const workers = 16

	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	results := make([]int, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = sf.Do("same-key", func() (int, error) {
				if calls.Add(1) == 1 {
					close(entered)
				}
				<-release
				return 42, nil
			})
		}(i)
	}

	<-entered
	// Give waiters time to queue on same-key before releasing leader.
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("expected fn called once, got %d", calls.Load())
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || results[i] != 42 {
			t.Fatalf("worker %d got (%d, %v), want (42, nil)", i, results[i], errs[i])
		}
	}
}

func TestSingleFlightPanicPropagation(t *testing.T) {
	var sf SingleFlight[string] // also tests zero-value readiness
	const callers = 10
	const sentinelPanic = "boom-r15-panic"

	leaderStarted := make(chan struct{})
	allQueued := make(chan struct{})
	var readyCount atomic.Int32

	var wg sync.WaitGroup
	panics := make([]any, callers)

	// Launch leader first so deterministic leader enters fn().
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			panics[0] = recover()
		}()
		_, _ = sf.Do("panic-key", func() (string, error) {
			close(leaderStarted)
			<-allQueued
			panic(sentinelPanic)
		})
	}()

	<-leaderStarted

	for i := 1; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			defer func() {
				panics[idx] = recover()
			}()
			if readyCount.Add(1) == callers-1 {
				go func() {
					time.Sleep(10 * time.Millisecond)
					close(allQueued)
				}()
			}
			_, _ = sf.Do("panic-key", func() (string, error) {
				return "unexpected-fallback", nil
			})
		}(i)
	}

	wg.Wait()

	for i, p := range panics {
		if p != sentinelPanic {
			t.Fatalf("caller %d recovered %v, want identical panic %q", i, p, sentinelPanic)
		}
	}

	// Verify key was cleaned up after panic and future calls succeed normally.
	val, err := sf.Do("panic-key", func() (string, error) {
		return "recovered-ok", nil
	})
	if err != nil || val != "recovered-ok" {
		t.Fatalf("subsequent Do after panic failed: val=%q err=%v", val, err)
	}
}

func TestSingleFlightGoexitNeverReturnsZeroNil(t *testing.T) {
	sf := NewSingleFlight[string]()
	const waiters = 6

	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})

	var leaderDone sync.WaitGroup
	leaderDone.Add(1)
	go func() {
		defer leaderDone.Done()
		_, _ = sf.Do("goexit-key", func() (string, error) {
			close(leaderStarted)
			<-releaseLeader
			runtime.Goexit()
			return "", nil
		})
	}()

	<-leaderStarted

	var waiterWG sync.WaitGroup
	vals := make([]string, waiters)
	errs := make([]error, waiters)
	var retryExecs atomic.Int32

	for i := 0; i < waiters; i++ {
		waiterWG.Add(1)
		go func(idx int) {
			defer waiterWG.Done()
			vals[idx], errs[idx] = sf.Do("goexit-key", func() (string, error) {
				retryExecs.Add(1)
				time.Sleep(5 * time.Millisecond)
				return "retried-after-goexit", nil
			})
		}(i)
	}

	time.Sleep(15 * time.Millisecond)
	close(releaseLeader)

	leaderDone.Wait()
	waiterWG.Wait()

	if retryExecs.Load() < 1 {
		t.Fatal("expected waiters to retry fn after leader Goexit")
	}
	for i := 0; i < waiters; i++ {
		if errs[i] != nil || vals[i] != "retried-after-goexit" {
			t.Fatalf("waiter %d got (%q, %v), must never silently receive (\"\", nil)", i, vals[i], errs[i])
		}
	}
}
