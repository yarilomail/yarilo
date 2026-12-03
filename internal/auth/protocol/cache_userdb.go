package protocol

import (
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// Userdb results share the auth cache with passdb results, as the
// reference's do (docs-internal INTERNALS §44, #2789). A found user lives
// auth_cache_ttl, an unknown one auth_cache_negative_ttl; zero for either
// neither stores nor reads that kind. A userdb that fails is answered from an
// expired entry when there is one.

// userdbCacheKey names a userdb result: the protocol asking, the canonical
// user, and the client and local addresses when the userdb's query reads them
// (#2227). The U prefix keeps it apart from every passdb key.
func userdbCacheKey(u Userdb, user string, v sqlvars.Vars) string {
	if UserdbUsesRequest(u) {
		return "U\t" + v.Service + "\t" + v.RemoteIP + "\t" + v.LocalIP + "\t" + user
	}
	return "U\t" + v.Service + "\t" + user
}

// lookupUserdbEntry returns a cached userdb result for key: hit says there
// was one, ui nil with hit a user the userdb does not know. An expired entry
// answers only when useExpired is set, and stays for that until evicted.
func (c *Cache) lookupUserdbEntry(key string, useExpired bool) (ui *UserInfo, hit bool) {
	if c == nil || c.bypassed() {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		cacheLookups.WithLabelValues("userdb_miss").Inc()
		return nil, false
	}
	e := el.Value.(*CacheEntry) //nolint:errcheck // map+LRU only ever hold *CacheEntry
	if !e.userdb {
		return nil, false
	}
	if !useExpired && time.Now().After(e.expires) {
		cacheLookups.WithLabelValues("userdb_expired").Inc()
		return nil, false
	}
	c.lru.MoveToFront(el)
	cacheLookups.WithLabelValues("userdb_hit").Inc()
	if e.ui == nil {
		return nil, true
	}
	cp := *e.ui
	return &cp, true
}

// insertUserdb stores a userdb result; ui nil is a user the userdb does not
// know. The record is stored as the userdb returned it, before the default
// mail paths are applied.
func (c *Cache) insertUserdb(key, username string, ui *UserInfo) {
	if c == nil || c.stale.Load() {
		return
	}
	ttl := c.ttl
	if ui == nil {
		ttl = c.negTTL
	}
	if ttl <= 0 {
		return
	}
	e := &CacheEntry{userdb: true, username: username, expires: time.Now().Add(ttl)}
	if ui != nil {
		cp := *ui
		e.ui = &cp
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.removeElement(el)
	}
	size := estimateEntrySize(key, e)
	for c.curSize+size > c.maxSize && c.lru.Len() > 0 {
		c.removeElement(c.lru.Back())
	}
	if size > c.maxSize {
		return
	}
	c.entries[key] = c.lru.PushFront(e)
	c.curSize += size
	c.observeSize()
}

// lookupUserdbCached is LookupUserdb through cache: a fresh entry answers, a
// miss asks the userdb and stores what it says, and a userdb that fails is
// answered from an expired entry when there is one.
func lookupUserdbCached(cache *Cache, u Userdb, username string, v sqlvars.Vars) (*UserInfo, error) {
	key := userdbCacheKey(u, username, v)
	if ui, hit := cache.lookupUserdbEntry(key, false); hit {
		return ui, nil
	}
	ui, err := LookupUserdb(u, username, v)
	if err != nil {
		if old, hit := cache.lookupUserdbEntry(key, true); hit {
			slog.Info("auth: userdb lookup failed; answering from an expired cache entry",
				"user", username, "service", v.Service, "err", err)
			return old, nil
		}
		return nil, err
	}
	cache.insertUserdb(key, username, ui)
	return ui, nil
}
