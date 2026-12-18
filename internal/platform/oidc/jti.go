package oidc

import (
	"container/list"
	"sync"
	"time"
)

// JTICache is a thread-safe bounded ring/LRU replay cache for verified JWT IDs (`jti`).
type JTICache struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	nowFn      func() time.Time
	items      map[string]*list.Element
	order      *list.List
}

type jtiEntry struct {
	jti       string
	expiresAt time.Time
}

// NewJTICache creates a bounded JTI replay cache with the given capacity and TTL.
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
		items:      make(map[string]*list.Element, maxEntries),
		order:      list.New(),
	}
}

// CheckAndRecord returns true if jti has not been seen (or has expired) and records it.
// Returns false if jti is still active in the replay window or empty.
func (c *JTICache) CheckAndRecord(jti string) bool {
	if jti == "" {
		return false
	}
	now := c.nowFn()

	c.mu.Lock()
	defer c.mu.Unlock()

	c.evictExpiredLocked(now)

	if el, exists := c.items[jti]; exists {
		ent := el.Value.(*jtiEntry)
		if now.Before(ent.expiresAt) {
			return false
		}
		c.removeElementLocked(el)
	}

	for len(c.items) >= c.maxEntries {
		oldest := c.order.Front()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
	}

	el := c.order.PushBack(&jtiEntry{
		jti:       jti,
		expiresAt: now.Add(c.ttl),
	})
	c.items[jti] = el
	return true
}

// Len returns the current number of entries in the cache (including unexpired entries).
func (c *JTICache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

func (c *JTICache) evictExpiredLocked(now time.Time) {
	for {
		front := c.order.Front()
		if front == nil {
			return
		}
		ent := front.Value.(*jtiEntry)
		if now.Before(ent.expiresAt) {
			return
		}
		c.removeElementLocked(front)
	}
}

func (c *JTICache) removeElementLocked(el *list.Element) {
	ent := el.Value.(*jtiEntry)
	delete(c.items, ent.jti)
	c.order.Remove(el)
}
