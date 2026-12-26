package protocol

import (
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// Userdb results share the auth cache with passdb results, as the
// reference's do (docs-internal INTERNALS §44, #2789). A found user lives
// auth_cache_ttl, an unknown one auth_cache_negative_ttl; zero for either
// neither stores nor reads that kind. A userdb that cannot be reached is
// answered from an expired found record for auth_cache_outage_ttl past its
// lifetime; an expired "unknown" never answers, nor does any entry for a
// userdb that answered with an error.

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
// was one, ui nil with hit a user the userdb does not know. Past its lifetime
// only a found record answers, only when useExpired is set, and only until
// auth_cache_outage_ttl has passed too.
func (c *Cache) lookupUserdbEntry(key string, useExpired bool) (ui *UserInfo, hit bool) {
	if c == nil {
		return nil, false
	}
	if c.rds != nil {
		return c.redisLookupUserdb(key, useExpired)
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
	if now := time.Now(); now.After(e.expires) {
		if !now.Before(e.staleUntil) {
			c.removeElement(el)
			c.observeSize()
			cacheLookups.WithLabelValues("userdb_expired").Inc()
			return nil, false
		}
		if !useExpired || e.ui == nil {
			cacheLookups.WithLabelValues("userdb_expired").Inc()
			return nil, false
		}
	}
	if !c.readable(e.ui != nil) {
		cacheLookups.WithLabelValues("userdb_miss").Inc()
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
	if c == nil {
		return
	}
	if c.rds != nil {
		c.redisInsertUserdb(key, username, ui)
		return
	}
	ttl := c.ttl
	if ui == nil {
		ttl = c.negTTL
	}
	if ttl <= 0 {
		// Nothing is kept, and a record kept before must not outlive what
		// the userdb says now: an outage would answer from it.
		c.removeUserdb(key)
		return
	}
	e := &CacheEntry{userdb: true, username: username, expires: time.Now().Add(ttl)}
	e.staleUntil = e.expires
	if ui != nil {
		cp := *ui
		e.ui = &cp
		e.staleUntil = e.expires.Add(c.outageTTL)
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
	return lookupUserdbCachedWith(cache, u, username, v, nil)
}

// userdbPrefetch is a user record read from Redis together with a token.
type userdbPrefetch struct {
	entry *redisEntry
	ok    bool
}

// tokenAlong is a token store that reads one more Redis key in the same
// round trip as a token.
type tokenAlong interface {
	ValidateAlong(tok, key string) (username, sessionID, service string, ok bool, also []byte, alsoOK bool)
}

// lookupUserdbCachedWith is lookupUserdbCached answered from pre, when the
// record was read already, instead of reading the cache again.
func lookupUserdbCachedWith(cache *Cache, u Userdb, username string, v sqlvars.Vars, pre *userdbPrefetch) (*UserInfo, error) {
	key := userdbCacheKey(u, username, v)
	if pre != nil && cache != nil && cache.rds != nil {
		if ui, hit := cache.redisUserdbFrom(pre.entry, pre.ok, false); hit {
			return ui, nil
		}
	} else if ui, hit := cache.lookupUserdbEntry(key, false); hit {
		return ui, nil
	}
	ui, err := LookupUserdb(u, username, v)
	if err != nil {
		return userdbOutageAnswer(cache, key, username, v, err)
	}
	noteBackendAnswers("userdb")
	cache.insertUserdb(key, username, ui)
	return ui, nil
}

// lookupUserdbRule is the userdb check of a login whose userdb query reads
// the request: the userdb is asked every time, so a rule changed in it acts
// at the next login, and what it says is stored under the key the cached
// path uses. An unreachable userdb is answered from an expired found record
// inside the outage window, as the cached path is.
func lookupUserdbRule(cache *Cache, u Userdb, username string, v sqlvars.Vars) (*UserInfo, error) {
	key := userdbCacheKey(u, username, v)
	ui, err := LookupUserdb(u, username, v)
	if err != nil {
		return userdbOutageAnswer(cache, key, username, v, err)
	}
	noteBackendAnswers("userdb")
	cache.insertUserdb(key, username, ui)
	return ui, nil
}

// userdbOutageAnswer answers a userdb lookup that failed: an unreachable
// userdb from an expired found record inside the outage window, anything else
// with the error.
func userdbOutageAnswer(cache *Cache, key, username string, v sqlvars.Vars, err error) (*UserInfo, error) {
	if !IsUnreachable(err) {
		return nil, err
	}
	old, hit := cache.lookupUserdbEntry(key, true)
	if !hit || old == nil {
		outageAnswers.WithLabelValues("userdb", "", outageNoEntry).Inc()
		return nil, err
	}
	outageAnswers.WithLabelValues("userdb", "", outageOK).Inc()
	noteOutageAnswer("userdb", err)
	slog.Debug("auth: userdb unreachable; answering from an expired cache entry",
		"user", username, "service", v.Service, "err", err)
	return old, nil
}

// removeUserdb drops the userdb record under key, if there is one.
func (c *Cache) removeUserdb(key string) {
	if c == nil {
		return
	}
	if c.rds != nil {
		ctx, cancel := c.rds.opCtx()
		defer cancel()
		c.rds.rdb.Del(ctx, c.rds.recordKey(key)) //nolint:errcheck // best effort: the record expires on its own
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		if e := el.Value.(*CacheEntry); e.userdb { //nolint:errcheck // map+LRU only ever hold *CacheEntry
			c.removeElement(el)
			c.observeSize()
		}
	}
}
