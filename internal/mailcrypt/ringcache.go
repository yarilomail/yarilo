package mailcrypt

import (
	"strings"
	"time"
)

// ringCacheSize bounds each of the ring's maps, the user keys and the folder
// key files: a few hundred bytes an entry, so some tens of MB when full.
const ringCacheSize = 65536

// ringCacheTTL is how long an unwrapped key is kept after it was unwrapped,
// as the file keys are (§14.10); a session holding one keeps its own copy.
const ringCacheTTL = 60 * time.Second

// ringCache is a map bounded by count whose entries go ringCacheTTL after
// they were put, oldest first. The caller holds the ring's lock.
type ringCache[V any] struct {
	limit int
	ttl   time.Duration
	now   func() time.Time

	m     map[string]ringCacheEntry[V]
	order []ringCacheItem // put order, which is expiry order
}

type ringCacheEntry[V any] struct {
	v  V
	at time.Time
}

type ringCacheItem struct {
	key string
	at  time.Time
}

func newRingCache[V any](limit int, ttl time.Duration, now func() time.Time) *ringCache[V] {
	return &ringCache[V]{limit: limit, ttl: ttl, now: now, m: map[string]ringCacheEntry[V]{}}
}

// get answers key's value while it is fresh.
func (c *ringCache[V]) get(key string) (V, bool) {
	e, ok := c.m[key]
	if !ok || !c.now().Before(e.at.Add(c.ttl)) {
		var zero V
		return zero, false
	}
	return e.v, true
}

// put keeps v for key, from now, dropping what expired and, when full, the
// oldest.
func (c *ringCache[V]) put(key string, v V) {
	now := c.now()
	delete(c.m, key)
	for len(c.order) > 0 {
		it := c.order[0]
		e, ok := c.m[it.key]
		live := ok && e.at.Equal(it.at)
		if live && len(c.m) < c.limit && now.Before(e.at.Add(c.ttl)) {
			break
		}
		if live {
			delete(c.m, it.key)
		}
		c.order = c.order[1:]
	}
	c.m[key] = ringCacheEntry[V]{v: v, at: now}
	c.order = append(c.order, ringCacheItem{key: key, at: now})
	// A key put again leaves its old item behind; past twice the bound the
	// order is rebuilt from the live entries.
	if len(c.order) > 2*c.limit {
		kept := c.order[:0]
		for _, it := range c.order {
			if e, ok := c.m[it.key]; ok && e.at.Equal(it.at) {
				kept = append(kept, it)
			}
		}
		c.order = kept
	}
}

func (c *ringCache[V]) remove(key string) { delete(c.m, key) }

// removePrefix drops every entry whose key starts with prefix.
func (c *ringCache[V]) removePrefix(prefix string) {
	for k := range c.m {
		if strings.HasPrefix(k, prefix) {
			delete(c.m, k)
		}
	}
}

func (c *ringCache[V]) len() int { return len(c.m) }
