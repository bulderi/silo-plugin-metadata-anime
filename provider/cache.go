package provider

import (
	"sync"
	"time"
)

type ttlEntry[V any] struct {
	value     V
	expiresAt time.Time
}

// ttlCache is a bounded in-memory TTL cache shared by AniList and MAL clients.
type ttlCache[K comparable, V any] struct {
	mu      sync.Mutex
	ttl     time.Duration
	maxSize int
	entries map[K]ttlEntry[V]
}

func newTTLCache[K comparable, V any](ttl time.Duration, maxSize int) *ttlCache[K, V] {
	return &ttlCache[K, V]{
		ttl:     ttl,
		maxSize: maxSize,
		entries: make(map[K]ttlEntry[V], min(maxSize, 256)),
	}
}

func (c *ttlCache[K, V]) get(key K, now time.Time) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !now.Before(entry.expiresAt) {
		var zero V
		return zero, false
	}
	return entry.value, true
}

func (c *ttlCache[K, V]) put(key K, value V, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked(1, now)
	c.entries[key] = ttlEntry[V]{value: value, expiresAt: now.Add(c.ttl)}
}

func (c *ttlCache[K, V]) putBatch(items map[K]V, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked(len(items), now)
	exp := now.Add(c.ttl)
	for k, v := range items {
		c.entries[k] = ttlEntry[V]{value: v, expiresAt: exp}
	}
}

func (c *ttlCache[K, V]) evictLocked(incoming int, now time.Time) {
	if len(c.entries)+incoming <= c.maxSize {
		return
	}
	for k, v := range c.entries {
		if !now.Before(v.expiresAt) {
			delete(c.entries, k)
		}
	}
	if len(c.entries)+incoming > c.maxSize {
		clear(c.entries)
	}
}
