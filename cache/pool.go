package cache

import (
	"math/bits"
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/zeebo/xxh3"

	"github.com/klinoklaz/dddos/config"
	"github.com/klinoklaz/dddos/misc"
)

// estimated total size in bytes, protected by dups.mu
var totalSizeEst int

type lookup struct {
	table map[Hash][]*Entry
	mu    sync.Mutex
}

// (not concurrent safe, lock l.mu before use)
func (l *lookup) delete(e *Entry) (completely bool) {
	list, ok := l.table[e.digest]
	if !ok {
		return true
	}
	// is it possible same pointer can be
	// saved multiple times?
	del := []int{}
	for i, v := range list {
		if v == e {
			del = append(del, i)
		}
	}
	// can happen in concurrent delete?
	if len(del) == 0 {
		return true
	}
	for i := range slices.Backward(del) {
		list = slices.Delete(list, i, i+1)
	}
	if len(list) > 0 {
		l.table[e.digest] = list
		return false
	} else {
		delete(l.table, e.digest)
		return true
	}
}

// dups is the lookup table that records
// unique body hashes for deduplication
var dups = lookup{
	table: make(map[Hash][]*Entry),
}

type store struct {
	data     map[Hash]*Entry
	mu       sync.RWMutex
	sigEvict chan misc.Void

	evicted   prometheus.Counter
	hit, miss prometheus.Counter
}

// pool is the main cache pool. locking order is before dups
var pool = store{
	data:     make(map[Hash]*Entry),
	sigEvict: make(chan misc.Void, 1),
	hit: misc.PromFac.NewCounter(prometheus.CounterOpts{
		Namespace: misc.MetricNS,
		Name:      "cache_hits_total",
		Help:      "Total times of cache hit",
	}),
	miss: misc.PromFac.NewCounter(prometheus.CounterOpts{
		Namespace: misc.MetricNS,
		Name:      "cache_misses_total",
		Help:      "Total times of cache miss",
	}),
	evicted: misc.PromFac.NewCounter(prometheus.CounterOpts{
		Namespace: misc.MetricNS,
		Name:      "evicted_entries_total",
		Help:      "Total number of evicted cache entries",
	}),
}

func evict() {
	// shrink the pool size to a portion of capacity
	// to prevent constant triggering of eviction
	cfg := config.Cache()
	goal := cfg.Capacity * 4 / 5

	pool.mu.Lock()
	dups.mu.Lock()
	defer func() {
		pool.mu.Unlock()
		dups.mu.Unlock()
	}()
	// the easy way: sort + traverse
	list := make([]*Pair, 0, len(pool.data))
	for k, v := range pool.data {
		if v.admitted() {
			list = append(list, &Pair{k, v})
		}
	}
	slices.SortFunc(list, func(a, b *Pair) int {
		return a.V.cmp(b.V,
			// pass the config local copy,
			// ensure sorting consistency
			cfg.PinNonHTML, cfg.Expire.Val)
	})
	// the actual deletion
	for _, i := range list {
		if !goal.Lt(totalSizeEst) {
			break
		}
		pool.evicted.Inc()
		// bodies may be shared
		if dups.delete(i.V) {
			totalSizeEst -= len(i.V.Body)
		}
		delete(pool.data, i.K)
		// headers aren't shared, gauranteed to be gc'ed
		totalSizeEst -= i.V.hSize()
	}
}

func init() {
	go func() {
		for range pool.sigEvict {
			evict()
		}
	}()
	go advance()
	misc.Watch("cache_pool_size_bytes",
		"Estimated cache pool size in bytes",
		func() float64 {
			dups.mu.Lock()
			defer dups.mu.Unlock()
			return float64(totalSizeEst)
		})
	misc.Watch("cache_entry_count",
		"Number of entries currently in the cache pool",
		func() float64 {
			pool.mu.RLock()
			defer pool.mu.RUnlock()
			return float64(len(pool.data))
		})
}

const (
	Ok = iota
	Miss
	Wait
)

func afterFound(e *Entry) int8 {
	pool.hit.Inc()
	e.hit.count()
	if e.admitted() {
		return Ok
	} else {
		return Wait
	}
}

// Get will coalesce simultaneous cache misses,
// be sure don't leave e uninitialized if it
// returns state Miss
func Get(key Hash) (e *Entry, state int8) {
	pool.mu.RLock()
	e = pool.data[key]
	// direct hit
	if e != nil && !e.expired(
		config.Cache().Expire.Val,
	) {
		pool.mu.RUnlock()
		return e, afterFound(e)
	}
	pool.mu.RUnlock()
	// lazy delete expired entry
	if e != nil {
		Del(key)
	}
	// try again
	pool.mu.Lock()
	e = pool.data[key]
	// created by someone else
	if e != nil {
		pool.mu.Unlock()
		return e, afterFound(e)
	}
	// first request
	e = newEntry()
	pool.data[key] = e
	pool.mu.Unlock()
	pool.miss.Inc()
	return e, Miss
}

func Del(key Hash) {
	pool.mu.Lock()
	dups.mu.Lock()
	defer pool.mu.Unlock()
	defer dups.mu.Unlock()
	e := pool.data[key]
	if e == nil || !e.admitted() {
		return
	}
	delete(pool.data, key)
	totalSizeEst -= e.hSize()
	if dups.delete(e) {
		totalSizeEst -= len(e.Body)
	}
}

// Commit is called after a cache miss (which results in
// new Entry being created) to resolve any inconsistent state
func Commit(p *Pair, admit bool) {
	if !admit {
		close(*p.V.ready.Load())
		pool.mu.Lock()
		delete(pool.data, p.K)
		pool.mu.Unlock()
		return
	}

	defer func() {
		// defered close assumes
		// channel waiters don't hold any lock
		close(*p.V.ready.Load())
		p.V.admit()
	}()
	var sharedBody bool

	dups.mu.Lock()
	defer func() {
		totalSizeEst += p.V.hSize()
		if !sharedBody {
			totalSizeEst += len(p.V.Body)
		}
		// trigger eviction
		if config.Cache().Capacity.Lt(totalSizeEst) {
			select {
			case pool.sigEvict <- misc.VoidVal:
			default:
			}
		}
		dups.mu.Unlock()
	}()
	// if body size is no bigger than pointer size,
	// it's not worth deduplicating by saving a copy of *Entry
	if len(p.V.Body) <= bits.UintSize/8 {
		return
	}
	p.V.digest = xxh3.Hash128(p.V.Body)
	list := dups.table[p.V.digest]
	// merge duplication
	if len(list) > 0 {
		sharedBody = true
		// that's why defer e.ready broadcast
		p.V.Body = list[0].Body
	}
	dups.table[p.V.digest] = append(list, p.V)
}
