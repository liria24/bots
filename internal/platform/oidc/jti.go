package oidc

import (
	"container/heap"
	"sync"
	"time"
)

// JTICache is a thread-safe bounded min-heap replay cache for verified JWT IDs (`jti`),
// ordered by earliest expiration so entries retained past clock-skew leeway never evict prematurely.
type JTICache struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	nowFn      func() time.Time
	items      map[string]*jtiEntry
	heap       jtiHeap
	seq        uint64
}

type jtiEntry struct {
	key       string
	expiresAt time.Time
	seq       uint64
	index     int
}

type jtiHeap []*jtiEntry

func (h jtiHeap) Len() int { return len(h) }

func (h jtiHeap) Less(i, j int) bool {
	if !h[i].expiresAt.Equal(h[j].expiresAt) {
		return h[i].expiresAt.Before(h[j].expiresAt)
	}
	return h[i].seq < h[j].seq
}

func (h jtiHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *jtiHeap) Push(x any) {
	ent := x.(*jtiEntry)
	ent.index = len(*h)
	*h = append(*h, ent)
}

func (h *jtiHeap) Pop() any {
	old := *h
	n := len(old)
	ent := old[n-1]
	old[n-1] = nil
	ent.index = -1
	*h = old[:n-1]
	return ent
}

// NewJTICache creates a bounded JTI replay cache with the given capacity and fallback TTL.
func NewJTICache(maxEntries int, ttl time.Duration, nowFn func() time.Time) *JTICache {
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &JTICache{
		maxEntries: maxEntries,
		ttl:        ttl,
		nowFn:      nowFn,
		items:      make(map[string]*jtiEntry, maxEntries),
		heap:       make(jtiHeap, 0, maxEntries),
	}
}

// CheckAndRecord returns true if jti has not been seen (or has expired) and records it
// for the cache's default TTL.
func (c *JTICache) CheckAndRecord(jti string) bool {
	return c.CheckAndRecordUntil(jti, c.nowFn().Add(c.ttl))
}

// CheckAndRecordUntil returns true if key has not been seen (or has expired) and records it
// until expiresAt. Returns false if key is empty or still active in the replay window.
func (c *JTICache) CheckAndRecordUntil(key string, expiresAt time.Time) bool {
	if key == "" {
		return false
	}
	now := c.nowFn()
	if expiresAt.IsZero() {
		expiresAt = now.Add(c.ttl)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.evictExpiredLocked(now)

	if ent, exists := c.items[key]; exists {
		if now.Before(ent.expiresAt) {
			return false
		}
		c.removeEntryLocked(ent)
	}

	if !expiresAt.After(now) {
		return true
	}

	for len(c.items) >= c.maxEntries && len(c.heap) > 0 {
		oldest := c.heap[0]
		c.removeEntryLocked(oldest)
	}

	ent := &jtiEntry{
		key:       key,
		expiresAt: expiresAt,
		seq:       c.seq,
	}
	c.seq++
	heap.Push(&c.heap, ent)
	c.items[key] = ent
	return true
}

// Len returns the current number of entries in the cache.
func (c *JTICache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

func (c *JTICache) evictExpiredLocked(now time.Time) {
	for len(c.heap) > 0 {
		top := c.heap[0]
		if now.Before(top.expiresAt) {
			return
		}
		c.removeEntryLocked(top)
	}
}

func (c *JTICache) removeEntryLocked(ent *jtiEntry) {
	delete(c.items, ent.key)
	if ent.index >= 0 && ent.index < len(c.heap) {
		heap.Remove(&c.heap, ent.index)
	}
}
