package snapcache

import (
	"errors"
	"sync"
	"sync/atomic"
)

const defaultQueryCacheMaxEntries = 256

type mirrorSlot[T any] struct {
	gen uint64
	inv uint64
	val T
}

// Mirror maintains an atomic read-mostly snapshot synchronized via an
// even-steady / odd-in-flight Seqlock generation counter.
//
// Steady-state invariant (R-15 defense):
// A freshly built snapshot is published to the lock-free atomic pointer ONLY
// when the generation observed before and after buildFn is identical and even
// (b1&1 == 0 && b1 == b2) and no concurrent Invalidate occurred. If a write
// transaction is in flight (odd generation) or commits during buildFn, the
// snapshot is returned to the caller without caching, preventing pre-commit
// stale reads from ever being pinned to a post-commit generation.
type Mirror[T any] struct {
	genFn   func() uint64
	buildFn func() (T, error)

	ptr    atomic.Pointer[mirrorSlot[T]]
	invSeq atomic.Uint64
	mu     sync.Mutex
}

// NewMirror constructs a Seqlock-guarded atomic snapshot mirror.
func NewMirror[T any](genFn func() uint64, buildFn func() (T, error)) *Mirror[T] {
	if genFn == nil {
		genFn = func() uint64 { return 0 }
	}
	if buildFn == nil {
		buildFn = func() (T, error) {
			var zero T
			return zero, errors.New("snapcache: nil mirror buildFn")
		}
	}
	return &Mirror[T]{
		genFn:   genFn,
		buildFn: buildFn,
	}
}

// Load returns the snapshot for the current generation in O(1) without locking
// when the cached snapshot matches an even steady-state generation; otherwise
// it serializes rebuilding and conditionally caches the result.
func (m *Mirror[T]) Load() (T, uint64, error) {
	inv := m.invSeq.Load()
	g1 := m.genFn()
	if cur := m.ptr.Load(); cur != nil && g1&1 == 0 && cur.gen == g1 && cur.inv == inv {
		return cur.val, cur.gen, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	inv = m.invSeq.Load()
	g1 = m.genFn()
	if cur := m.ptr.Load(); cur != nil && g1&1 == 0 && cur.gen == g1 && cur.inv == inv {
		return cur.val, cur.gen, nil
	}

	// Drop obsolete slot before rebuilding so old snapshot memory can be reclaimed
	// and non-monotonic mock generators in tests never hit stale entries.
	m.ptr.Store(nil)

	inv1 := m.invSeq.Load()
	b1 := m.genFn()
	val, err := m.buildFn()
	if err != nil {
		var zero T
		return zero, 0, err
	}
	b2 := m.genFn()
	inv2 := m.invSeq.Load()

	if b1&1 == 0 && b1 == b2 && inv1 == inv2 {
		m.ptr.Store(&mirrorSlot[T]{
			gen: b1,
			inv: inv1,
			val: val,
		})
		return val, b1, nil
	}
	// Build straddled an in-flight write or concurrent commit/invalidation:
	// mark the returned generation odd so downstream QueryCaches never pin
	// this transient pre-commit value onto the new even generation b2.
	return val, b2 | 1, nil
}

// Invalidate clears the cached snapshot pointer immediately without blocking
// on an in-flight rebuild, and prevents any concurrent in-flight build from
// publishing a pre-invalidation snapshot.
func (m *Mirror[T]) Invalidate() {
	m.invSeq.Add(1)
	m.ptr.Store(nil)
}

// QueryCache caches derived query results scoped to a single even steady-state
// generation. Odd generations never hit or populate the cache; advancing to a
// newer even generation or exceeding maxEntries automatically clears old entries.
type QueryCache[K comparable, V any] struct {
	maxEntries int

	mu     sync.RWMutex
	gen    uint64
	hasGen bool
	items  map[K]V
}

// NewQueryCache creates a generation-scoped query cache bounded by maxEntries.
func NewQueryCache[K comparable, V any](maxEntries int) *QueryCache[K, V] {
	if maxEntries <= 0 {
		maxEntries = defaultQueryCacheMaxEntries
	}
	return &QueryCache[K, V]{
		maxEntries: maxEntries,
		items:      make(map[K]V),
	}
}

// Get looks up key at steady-state generation gen.
// If gen is odd or differs from the cached generation, it reports a miss;
// if gen has advanced to a newer even generation, old entries are purged.
func (c *QueryCache[K, V]) Get(gen uint64, key K) (V, bool) {
	var zero V
	if gen&1 == 1 {
		return zero, false
	}

	c.mu.RLock()
	if c.hasGen && c.gen == gen {
		val, ok := c.items[key]
		c.mu.RUnlock()
		return val, ok
	}
	needPurge := c.hasGen && gen > c.gen && len(c.items) > 0
	c.mu.RUnlock()

	if needPurge {
		c.mu.Lock()
		if c.hasGen && gen > c.gen {
			c.items = make(map[K]V)
			c.gen = gen
		}
		c.mu.Unlock()
	}
	return zero, false
}

// Put stores key -> val for even steady-state generation gen.
// Odd generations and delayed writes from older generations are ignored.
func (c *QueryCache[K, V]) Put(gen uint64, key K, val V) {
	if gen&1 == 1 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.hasGen && gen < c.gen {
		return
	}
	if !c.hasGen || gen > c.gen {
		c.items = make(map[K]V)
		c.gen = gen
		c.hasGen = true
	}
	if _, exists := c.items[key]; !exists && len(c.items) >= c.maxEntries {
		c.items = make(map[K]V)
	}
	c.items[key] = val
}

// Clear removes all cached entries and resets generation tracking.
func (c *QueryCache[K, V]) Clear() {
	c.mu.Lock()
	c.items = make(map[K]V)
	c.gen = 0
	c.hasGen = false
	c.mu.Unlock()
}

type sfCall[V any] struct {
	wg       sync.WaitGroup
	val      V
	err      error
	panicked bool
	panicVal any
	goexited bool
}

// SingleFlight suppresses duplicate concurrent executions for the same key while
// propagating leader panics to all waiters and retrying waiters cleanly if the
// leader terminates via runtime.Goexit(). The zero value is ready for use.
type SingleFlight[V any] struct {
	mu sync.Mutex
	m  map[string]*sfCall[V]
}

// NewSingleFlight constructs a ready-to-use SingleFlight group.
func NewSingleFlight[V any]() *SingleFlight[V] {
	return &SingleFlight[V]{
		m: make(map[string]*sfCall[V]),
	}
}

// Do executes fn once for concurrent callers sharing key and shares the result.
// If the leader panics with p, all concurrent waiters are woken and re-panic
// with p. If the leader calls runtime.Goexit(), remaining waiters retry rather
// than silently receiving a zero value with nil error.
func (sf *SingleFlight[V]) Do(key string, fn func() (V, error)) (V, error) {
	for {
		sf.mu.Lock()
		if sf.m == nil {
			sf.m = make(map[string]*sfCall[V])
		}
		if c, ok := sf.m[key]; ok {
			sf.mu.Unlock()
			c.wg.Wait()
			if c.panicked {
				panic(c.panicVal)
			}
			if c.goexited {
				continue
			}
			return c.val, c.err
		}
		c := &sfCall[V]{}
		c.wg.Add(1)
		sf.m[key] = c
		sf.mu.Unlock()

		sf.doCall(c, key, fn)
		return c.val, c.err
	}
}

// Forget removes key from active tracking so subsequent calls execute independently.
func (sf *SingleFlight[V]) Forget(key string) {
	sf.mu.Lock()
	delete(sf.m, key)
	sf.mu.Unlock()
}

func (sf *SingleFlight[V]) doCall(c *sfCall[V], key string, fn func() (V, error)) {
	normalReturn := false
	recovered := false

	defer func() {
		if !normalReturn && !recovered {
			c.goexited = true
		}

		sf.mu.Lock()
		if sf.m[key] == c {
			delete(sf.m, key)
		}
		sf.mu.Unlock()
		c.wg.Done()

		if c.panicked {
			panic(c.panicVal)
		}
	}()

	func() {
		defer func() {
			if !normalReturn {
				if r := recover(); r != nil {
					c.panicked = true
					c.panicVal = r
				}
			}
		}()

		c.val, c.err = fn()
		normalReturn = true
	}()

	if !normalReturn {
		recovered = true
	}
}
