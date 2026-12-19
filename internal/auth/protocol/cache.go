package protocol

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"hash"
	"strings"
	"sync"
	"time"
)

// Cache is a bytes-bounded LRU for verified auth lookups.
// Each entry stores a keyed digest of the password that produced it,
// compared in constant time on lookup; mismatch is a miss, so a
// negative entry only matches the same wrong password. The digest
// key is per-process random, never persisted.
type Cache struct {
	mu      sync.Mutex
	maxSize int64
	curSize int64
	ttl     time.Duration
	negTTL  time.Duration
	// outageTTL is auth_cache_outage_ttl: how long past ttl a positive entry
	// may still answer a login whose passdb is unreachable. 0: never.
	outageTTL time.Duration
	entries   map[string]*list.Element
	lru       *list.List
	hmacKey   []byte
	// rds is the redis driver; nil is the in-process one (#2789).
	rds *redisCache
	// telemetry counters
	hits   uint64
	misses uint64
}

// CacheEntry is the cached passdb result. Both OK and Fail entries
// carry the password digest; an empty digest is treated as a miss
// so an unset entry fails safe.
type CacheEntry struct {
	Result Result
	Fields *Fields
	// Unknown is a negative entry for a user no passdb knows.
	Unknown bool
	// PassdbID is the place of the passdb that answered.
	PassdbID int
	pwdMAC   []byte
	username string // for selective flush by user mask
	// target is the user a master logs in as: a flush of either name
	// removes the entry (#2807).
	target  string
	expires time.Time
	// staleUntil is how long a positive entry is kept past expires, for an
	// outage to read: expires plus auth_cache_outage_ttl, never past notAfter.
	staleUntil time.Time
	// notAfter is the credential's own end, a token's expiry; zero for none.
	notAfter time.Time
	// userdb marks a userdb result (#2789): ui is the record, nil for a user
	// the userdb does not know.
	userdb bool
	ui     *UserInfo
}

// NewCache returns a Cache bounded by sizeBytes. Non-positive
// sizeBytes returns nil; all methods no-op on a nil Cache.
// ttl=0 disables positive caching, negTTL=0 negative caching.
func NewCache(sizeBytes int64, ttl, negTTL time.Duration) *Cache {
	if sizeBytes <= 0 {
		return nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		// no RNG, digests would be precomputable; refuse to construct
		return nil
	}
	return &Cache{
		maxSize: sizeBytes,
		ttl:     ttl,
		negTTL:  negTTL,
		entries: make(map[string]*list.Element),
		lru:     list.New(),
		hmacKey: key,
	}
}

// macPassword digests plain under the per-cache random key;
// a memory dump reveals digests, never plain passwords.
func (c *Cache) macPassword(plain string) []byte {
	var h hash.Hash = hmac.New(sha256.New, c.hmacKey)
	h.Write([]byte(plain))
	return h.Sum(nil)
}

// estimateEntrySize approximates an entry's memory weight for the
// byte budget. Ignores some pointer/map overhead.
func estimateEntrySize(key string, e *CacheEntry) int64 {
	n := int64(96) // fixed: list element + map slot + struct headers
	n += int64(len(key))
	n += int64(len(e.username)) + int64(len(e.target))
	n += int64(len(e.pwdMAC))
	if e.ui != nil {
		e.ui.VisitFields(func(k, v string) {
			n += int64(len(k)) + int64(len(v)) + 16
		})
		n += int64(len(e.ui.Username)) + 64
	}
	if e.Fields != nil {
		e.Fields.Each(func(k, v string) bool {
			n += int64(len(k)) + int64(len(v)) + 16
			return true
		})
	}
	return n
}

// Lookup returns the entry for key if it is unexpired and the
// password digest matches. Expired entries are evicted on touch.
// Returns (nil, false) on miss or password mismatch.
func (c *Cache) Lookup(key, password string) (*CacheEntry, bool) {
	if c == nil {
		return nil, false
	}
	if c.rds != nil {
		e, hit := c.redisLookup(key, password)
		// This pod's own count: the entries are shared, the lookups are not.
		c.mu.Lock()
		if hit {
			c.hits++
		} else {
			c.misses++
		}
		c.mu.Unlock()
		return e, hit
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.entries[key]
	if !ok {
		c.misses++
		cacheLookups.WithLabelValues("miss").Inc()
		c.observeSize()
		return nil, false
	}
	e := el.Value.(*CacheEntry) //nolint:errcheck // map+LRU only ever hold *CacheEntry
	if now := time.Now(); now.After(e.expires) {
		// A positive entry stays for an outage to read until staleUntil.
		if !now.Before(e.staleUntil) {
			c.removeElement(el)
		}
		c.misses++
		cacheLookups.WithLabelValues("expired").Inc()
		c.observeSize()
		return nil, false
	}
	// verify the digest on negative entries too, so a wrong-password
	// entry can't block the correct password; constant-time compare
	if len(e.pwdMAC) == 0 || !hmac.Equal(e.pwdMAC, c.macPassword(password)) {
		c.misses++
		cacheLookups.WithLabelValues("pwd_mismatch").Inc()
		c.observeSize()
		return nil, false
	}
	if !c.readable(e.Result == ResultOK) {
		c.misses++
		cacheLookups.WithLabelValues("miss").Inc()
		return nil, false
	}
	c.lru.MoveToFront(el)
	c.hits++
	cacheLookups.WithLabelValues("hit").Inc()
	c.observeSize()
	return e, true
}

// readable reports whether an entry of that kind may answer: a lifetime of 0
// neither stores nor reads it. An entry written under an earlier, longer
// lifetime is still in a shared cache after the setting goes to 0, and must
// not answer then (#2789).
func (c *Cache) readable(positive bool) bool {
	if positive {
		return c.ttl > 0
	}
	return c.negTTL > 0
}

// observeSize publishes the fill gauges. Called with c.mu held.
func (c *Cache) observeSize() {
	cacheEntries.Set(float64(len(c.entries)))
	cacheBytes.Set(float64(c.curSize))
	cacheMaxBytes.Set(float64(c.maxSize))
}

// Insert stores an entry under key. The plain password is digested
// before storage, for negative entries too. fields is stored by
// reference; the caller must not mutate it after Insert returns.
func (c *Cache) Insert(key, username, password string, result Result, fields *Fields) {
	c.insert(key, username, "", password, result, &Request{Fields: fields})
}

// InsertMaster stores the answer to master logging in as target. A flush of
// either name removes it: the master's sweeps every login it made as anyone,
// the target's every login made as them (#2807).
func (c *Cache) InsertMaster(key, master, target, password string, result Result, fields *Fields) {
	c.insert(key, master, target, password, result, &Request{Fields: fields})
}

// InsertFail stores a negative entry, remembering whether no passdb knew the
// user: the policy server is told which kind of failure it was.
func (c *Cache) InsertFail(key, username, password string, fields *Fields, unknown bool) {
	c.insert(key, username, "", password, ResultFail, &Request{Fields: fields, Unknown: unknown})
}

// InsertFrom stores what a chain run left in req: its fields, whether no
// passdb knew the user, and which one answered.
func (c *Cache) InsertFrom(key, username, password string, result Result, req *Request) {
	c.insert(key, username, "", password, result, req)
}

func (c *Cache) insert(key, username, target, password string, result Result, req *Request) {
	fields, unknown := req.Fields, req.Unknown
	if c == nil {
		return
	}
	if result == ResultOK && c.ttl <= 0 {
		return
	}
	if result == ResultFail && c.negTTL <= 0 {
		return
	}
	if c.rds != nil {
		// No downgrade guard here: a wrong password's entry over a right one
		// costs the right one a passdb lookup on its next login, its digest
		// not matching, and nothing more.
		c.redisInsert(key, username, target, password, result, req)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.entries[key]; ok {
		// Never downgrade a cached OK to Fail: a single mistyped
		// password would otherwise lock out the correct one for
		// the neg-TTL window.
		existing := el.Value.(*CacheEntry) //nolint:errcheck // map+LRU only ever hold *CacheEntry
		if result == ResultFail && existing.Result == ResultOK {
			return
		}
		c.removeElement(el)
	}

	e := &CacheEntry{
		Result:   result,
		Fields:   fields,
		Unknown:  unknown,
		PassdbID: req.PassdbID,
		username: username,
		target:   target,
	}
	// Negative entries remember which password failed, so only that
	// password short-circuits on lookup.
	e.pwdMAC = c.macPassword(password)
	e.expires, e.staleUntil, e.notAfter = c.lifetimes(result, req.NotAfter)

	size := estimateEntrySize(key, e)
	// Evict from the back of the LRU until the new entry fits.
	for c.curSize+size > c.maxSize && c.lru.Len() > 0 {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		c.removeElement(oldest)
	}
	if size > c.maxSize {
		// oversized entry: skip rather than flush the whole cache
		return
	}

	el := c.lru.PushFront(e)
	c.entries[key] = el
	c.curSize += size
	c.observeSize()
}

// SetOutageTTL sets auth_cache_outage_ttl: how long past its lifetime a
// positive entry may answer a login whose passdb is unreachable. 0 turns
// that off.
func (c *Cache) SetOutageTTL(d time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outageTTL = max(d, 0)
}

// lifetimes returns when an entry of that result stops answering a login,
// how long it is kept for an outage, and the credential's own end. A
// negative entry is never kept for an outage, and nothing answers past
// notAfter.
func (c *Cache) lifetimes(result Result, notAfter time.Time) (expires, staleUntil, end time.Time) {
	now := time.Now()
	if result != ResultOK {
		expires = now.Add(c.negTTL)
		return expires, expires, notAfter
	}
	expires = now.Add(c.ttl)
	staleUntil = expires.Add(c.outageTTL)
	if !notAfter.IsZero() {
		if notAfter.Before(expires) {
			expires = notAfter
		}
		if notAfter.Before(staleUntil) {
			staleUntil = notAfter
		}
	}
	return expires, staleUntil, notAfter
}

// Outage results, the result label of yarilo_auth_cache_outage_answers_total.
const (
	outageOK           = "ok"
	outageMismatch     = "refused_mismatch"
	outageNegative     = "refused_negative"
	outageTooOld       = "refused_too_old"
	outageTokenExpired = "refused_token_expired"
	outageNoEntry      = "no_entry"
)

// LookupOutage answers a login whose passdb could not be reached from an
// expired positive entry: the password must match its digest, the entry
// must be within auth_cache_outage_ttl past its lifetime, and a token's own
// expiry must not have passed. It never answers with a negative entry, so an
// outage confirms no failure the passdb did not just give. The string is the
// outcome, for the counter; empty when the setting is off.
func (c *Cache) LookupOutage(key, password string) (*CacheEntry, string) {
	if c == nil || c.outageTTL <= 0 || c.ttl <= 0 {
		return nil, ""
	}
	if c.rds != nil {
		return c.redisLookupOutage(key, password)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, outageNoEntry
	}
	e := el.Value.(*CacheEntry) //nolint:errcheck // map+LRU only ever hold *CacheEntry
	if e.userdb {
		return nil, outageNoEntry
	}
	if e.Result != ResultOK {
		return nil, outageNegative
	}
	if len(e.pwdMAC) == 0 || !hmac.Equal(e.pwdMAC, c.macPassword(password)) {
		return nil, outageMismatch
	}
	now := time.Now()
	if !e.notAfter.IsZero() && !now.Before(e.notAfter) {
		return nil, outageTokenExpired
	}
	if !now.Before(e.staleUntil) {
		c.removeElement(el)
		c.observeSize()
		return nil, outageTooOld
	}
	c.lru.MoveToFront(el)
	return e, outageOK
}

// removeElement removes el from both indices and adjusts curSize.
// Caller must hold the mutex.
func (c *Cache) removeElement(el *list.Element) {
	e := el.Value.(*CacheEntry) //nolint:errcheck // map+LRU only ever hold *CacheEntry
	// key lives only in the entries map; find it by scan
	for k, v := range c.entries {
		if v == el {
			c.curSize -= estimateEntrySize(k, e)
			delete(c.entries, k)
			break
		}
	}
	c.lru.Remove(el)
}

// Remove deletes a single key. Returns true if an entry existed.
func (c *Cache) Remove(key string) bool {
	if c == nil {
		return false
	}
	if c.rds != nil {
		ctx, cancel := c.rds.opCtx()
		defer cancel()
		n, _ := c.rds.rdb.Del(ctx, c.rds.loginKey(key)).Result()
		return n > 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return false
	}
	c.removeElement(el)
	return true
}

// Clear evicts every entry. Returns how many were removed.
func (c *Cache) Clear() uint32 {
	if c == nil {
		return 0
	}
	if c.rds != nil {
		n, _ := c.redisFlush(nil)
		return n
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n := uint32(len(c.entries))
	c.entries = make(map[string]*list.Element)
	c.lru = list.New()
	c.curSize = 0
	return n
}

// ClearByUserMask evicts entries whose username matches any mask
// (`*` = any run, `?` = one char). Empty masks means full flush.
func (c *Cache) ClearByUserMask(masks []string) uint32 {
	if c == nil {
		return 0
	}
	if len(masks) == 0 {
		return c.Clear()
	}
	if c.rds != nil {
		n, _ := c.redisFlush(masks)
		return n
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	var removed uint32
	for k, el := range c.entries {
		e := el.Value.(*CacheEntry) //nolint:errcheck // map+LRU only ever hold *CacheEntry
		for _, m := range masks {
			if userMaskMatch(m, e.username) || (e.target != "" && userMaskMatch(m, e.target)) {
				c.curSize -= estimateEntrySize(k, e)
				delete(c.entries, k)
				c.lru.Remove(el)
				removed++
				break
			}
		}
	}
	return removed
}

// userMaskMatch implements `*` / `?` glob matching.
// UserMaskMatch is the cache flush's user mask: `*` and `?` as globs, any
// other mask the name itself.
func UserMaskMatch(mask, name string) bool { return userMaskMatch(mask, name) }

func userMaskMatch(mask, name string) bool {
	if mask == "*" {
		return true
	}
	if !strings.ContainsAny(mask, "*?") {
		return mask == name
	}
	return globMatch(mask, name)
}

func globMatch(pattern, s string) bool {
	for len(pattern) > 0 {
		switch pattern[0] {
		case '*':
			// compress star runs
			for len(pattern) > 0 && pattern[0] == '*' {
				pattern = pattern[1:]
			}
			if len(pattern) == 0 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if globMatch(pattern, s[i:]) {
					return true
				}
			}
			return false
		case '?':
			if len(s) == 0 {
				return false
			}
			pattern, s = pattern[1:], s[1:]
		default:
			if len(s) == 0 || pattern[0] != s[0] {
				return false
			}
			pattern, s = pattern[1:], s[1:]
		}
	}
	return len(s) == 0
}

// Stats returns hit / miss / size counters. sizeBytes is the
// byte estimate, not entry count.
func (c *Cache) Stats() (hits, misses uint64, sizeBytes, entryCount int64) {
	if c == nil || c.rds != nil {
		return 0, 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.curSize, int64(len(c.entries))
}

// MakeCacheKey builds the canonical cache key for a (service, user)
// lookup; shared by the wire layer and in-process auth so their
// cache hits are interchangeable.
func MakeCacheKey(service, username string) string {
	return fmt.Sprintf("%s\t%s", service, username)
}

// Flush is ClearByUserMask that reports a flush the redis driver could not
// finish: what it removed, and why the rest stayed. The memory driver always
// finishes.
func (c *Cache) Flush(masks []string) (uint32, error) {
	if c == nil {
		return 0, nil
	}
	if c.rds != nil {
		return c.redisFlush(masks)
	}
	return c.ClearByUserMask(masks), nil
}
