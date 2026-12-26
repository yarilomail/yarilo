package protocol

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/redis/go-redis/v9"
)

// The redis driver of the auth cache (auth.cache.driver: redis, #2789): one
// cache for every yarilo-auth replica, in the token store's Redis, under its
// own key prefix P.
//
//	P l:{passdb key}   a login answer: result, fields, password digest
//	P u:{userdb key}   a user record, or a user the userdb does not know
//	P i:{user}         set of that user's keys, for a flush by user; it
//	                   lists keys that have expired too until it expires
//	                   itself, which only matters where a userdb query reads
//	                   the client's address and an active user collects a key
//	                   per address
//	P users            sorted set of cached users, scored by when their
//	                   last key expires, for a flush by mask or of everything
//
// Every key expires. A positive login answer and a found user record live
// their lifetime plus auth_cache_outage_ttl, the stretch an unreachable passdb
// or userdb may read them in; "t" (fresh until) in the value tells the two
// apart, "s" ends the second, "x" is a token's own expiry. A Redis that does not answer is a miss and a dropped write: the
// lookup goes to the databases and the request does not fail.

var cacheWrites = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "yarilo",
	Subsystem: "auth",
	Name:      "cache_writes_total",
	Help:      "Auth cache writes to Redis by outcome (ok, error).",
}, []string{"result"})

type redisCache struct {
	rdb    redis.UniversalClient
	prefix string
	// opTimeout bounds one exchange with Redis (auth.cache.redis_op_timeout_ms);
	// past it the lookup is a miss.
	opTimeout time.Duration
}

// redisEntry is a cache value in Redis.
type redisEntry struct {
	// FreshUntil is the entry's lifetime, unix ms; past it only an
	// unreachable passdb or userdb may read it, until StaleUntil.
	FreshUntil int64 `json:"t"`
	StaleUntil int64 `json:"s,omitempty"`
	// NotAfter is a token's own expiry, unix ms; nothing answers past it.
	NotAfter int64 `json:"x,omitempty"`
	// A login answer.
	Result   int         `json:"r,omitempty"`
	Fields   [][2]string `json:"f,omitempty"`
	Unknown  bool        `json:"n,omitempty"`
	PassdbID int         `json:"p,omitempty"`
	MAC      []byte      `json:"m,omitempty"`
	// A user record: Found false is a user the userdb does not know.
	Found    bool     `json:"uf,omitempty"`
	Username string   `json:"uu,omitempty"`
	Record   []string `json:"ur,omitempty"`
}

// NewRedisCache returns the redis driver of the auth cache on rdb under
// prefix. digestKey keys the password digests, the same on every replica;
// ttl and negTTL are auth_cache_ttl and auth_cache_negative_ttl. Nothing
// bounds its size but the lifetimes and the Redis server's own memory policy.
func NewRedisCache(rdb redis.UniversalClient, prefix string, digestKey []byte, ttl, negTTL, opTimeout time.Duration) *Cache {
	if rdb == nil || len(digestKey) == 0 {
		return nil
	}
	return &Cache{
		ttl: ttl, negTTL: negTTL, hmacKey: digestKey,
		rds: &redisCache{rdb: rdb, prefix: prefix, opTimeout: opTimeout},
	}
}

func (r *redisCache) loginKey(k string) string  { return r.prefix + "l:" + k }
func (r *redisCache) recordKey(k string) string { return r.prefix + "u:" + k }
func (r *redisCache) indexKey(u string) string  { return r.prefix + "i:" + u }
func (r *redisCache) usersKey() string          { return r.prefix + "users" }

func (r *redisCache) opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), r.opTimeout)
}

// get reads one value; a missing key or an error is a miss, the error counted.
func (r *redisCache) get(key string) (*redisEntry, bool) {
	ctx, cancel := r.opCtx()
	defer cancel()
	raw, err := r.rdb.Get(ctx, key).Bytes()
	if err == redis.Nil {
		return nil, false
	}
	if err != nil {
		cacheLookups.WithLabelValues("error").Inc()
		slog.Debug("auth: cache read failed; going to the database", "err", err)
		return nil, false
	}
	return decodeRedisEntry(raw)
}

func decodeRedisEntry(raw []byte) (*redisEntry, bool) {
	var e redisEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		cacheLookups.WithLabelValues("error").Inc()
		return nil, false
	}
	return &e, true
}

// put writes key for user in one exchange with Redis: the value with its
// expiry, the user's index (never expiring before its longest key), and the
// users set, trimmed of users whose keys have all expired.
func (r *redisCache) put(key string, users []string, e *redisEntry, life time.Duration) {
	// Redis reads a zero expiry as none: a key written so would never go.
	if life <= 0 {
		return
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return
	}
	ctx, cancel := r.opCtx()
	defer cancel()
	now := time.Now()
	until := now.Add(life)
	_, err = r.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, key, raw, life)
		// Each user it is listed under can flush it.
		for _, user := range users {
			idx := r.indexKey(user)
			p.SAdd(ctx, idx, key)
			// NX gives a new index its expiry, GT lengthens an existing one; an
			// index never ends before the keys it lists.
			p.ExpireNX(ctx, idx, life)
			p.ExpireGT(ctx, idx, life)
			p.ZAddGT(ctx, r.usersKey(), redis.Z{Score: float64(until.Unix()), Member: user})
		}
		p.ZRemRangeByScore(ctx, r.usersKey(), "-inf", "("+strconv.FormatInt(now.Unix(), 10))
		return nil
	})
	if err != nil {
		cacheWrites.WithLabelValues("error").Inc()
		slog.Debug("auth: cache write failed; dropped", "err", err)
		return
	}
	cacheWrites.WithLabelValues("ok").Inc()
}

func (c *Cache) redisLookup(key, password string) (*CacheEntry, bool) {
	e, ok := c.rds.get(c.rds.loginKey(key))
	if !ok || e.Found || e.Username != "" {
		cacheLookups.WithLabelValues("miss").Inc()
		return nil, false
	}
	if now := time.Now().UnixMilli(); now > e.FreshUntil || (e.NotAfter > 0 && now >= e.NotAfter) {
		cacheLookups.WithLabelValues("expired").Inc()
		return nil, false
	}
	if !c.readable(Result(e.Result) == ResultOK) {
		cacheLookups.WithLabelValues("miss").Inc()
		return nil, false
	}
	if len(e.MAC) == 0 || !hmac.Equal(e.MAC, c.macPassword(password)) {
		cacheLookups.WithLabelValues("pwd_mismatch").Inc()
		return nil, false
	}
	cacheLookups.WithLabelValues("hit").Inc()
	return e.loginEntry(), true
}

// loginEntry turns a stored login answer back into a cache entry.
func (e *redisEntry) loginEntry() *CacheEntry {
	out := &CacheEntry{Result: Result(e.Result), Unknown: e.Unknown, PassdbID: e.PassdbID}
	if len(e.Fields) > 0 {
		out.Fields = NewFields()
		for _, kv := range e.Fields {
			out.Fields.Set(kv[0], kv[1])
		}
	}
	return out
}

// redisLookupOutage is LookupOutage on the redis driver: any replica answers
// from the entry another one wrote.
func (c *Cache) redisLookupOutage(key, password string) (*CacheEntry, string) {
	e, ok := c.rds.get(c.rds.loginKey(key))
	if !ok || e.Found || e.Username != "" {
		return nil, outageNoEntry
	}
	if Result(e.Result) != ResultOK {
		return nil, outageNegative
	}
	if len(e.MAC) == 0 || !hmac.Equal(e.MAC, c.macPassword(password)) {
		return nil, outageMismatch
	}
	now := time.Now().UnixMilli()
	if e.NotAfter > 0 && now >= e.NotAfter {
		return nil, outageTokenExpired
	}
	if now >= e.StaleUntil {
		return nil, outageTooOld
	}
	return e.loginEntry(), outageOK
}

func (c *Cache) redisInsert(key, username, target, password string, result Result, req *Request) {
	expires, staleUntil, notAfter := c.lifetimes(result, req.NotAfter)
	life := time.Until(staleUntil)
	e := &redisEntry{
		FreshUntil: expires.UnixMilli(), StaleUntil: staleUntil.UnixMilli(),
		Result: int(result), Unknown: req.Unknown, PassdbID: req.PassdbID,
		MAC: c.macPassword(password),
	}
	if !notAfter.IsZero() {
		e.NotAfter = notAfter.UnixMilli()
	}
	if req.Fields != nil {
		req.Fields.Each(func(k, v string) bool {
			e.Fields = append(e.Fields, [2]string{k, v})
			return true
		})
	}
	users := []string{username}
	if target != "" && target != username {
		users = append(users, target)
	}
	c.rds.put(c.rds.loginKey(key), users, e, life)
}

// userdbEntry turns a stored user record back into a lookup result.
func (e *redisEntry) userdbEntry() (*UserInfo, bool) {
	if !e.Found {
		return nil, true
	}
	ui, err := ParseUserInfo(e.Record)
	if err != nil {
		cacheLookups.WithLabelValues("error").Inc()
		return nil, false
	}
	ui.Username = e.Username
	return ui, true
}

func (c *Cache) redisLookupUserdb(key string, useExpired bool) (*UserInfo, bool) {
	e, ok := c.rds.get(c.rds.recordKey(key))
	return c.redisUserdbFrom(e, ok, useExpired)
}

func (c *Cache) redisUserdbFrom(e *redisEntry, ok, useExpired bool) (*UserInfo, bool) {
	if !ok || e.MAC != nil || !c.readable(e.Found) {
		cacheLookups.WithLabelValues("userdb_miss").Inc()
		return nil, false
	}
	if now := time.Now().UnixMilli(); now > e.FreshUntil {
		// Past its lifetime only a found record answers, and only an
		// unreachable userdb, until StaleUntil.
		if !useExpired || !e.Found || now >= e.StaleUntil {
			cacheLookups.WithLabelValues("userdb_expired").Inc()
			return nil, false
		}
	}
	ui, ok := e.userdbEntry()
	if ok {
		cacheLookups.WithLabelValues("userdb_hit").Inc()
	}
	return ui, ok
}

func (c *Cache) redisInsertUserdb(key, username string, ui *UserInfo) {
	life := c.ttl
	if ui == nil {
		life = c.negTTL
	}
	if life <= 0 {
		c.removeUserdb(key)
		return
	}
	e := &redisEntry{FreshUntil: time.Now().Add(life).UnixMilli()}
	e.StaleUntil = e.FreshUntil
	stored := life
	if ui != nil {
		e.Found, e.Username = true, ui.Username
		if s := marshalUserInfo(ui); s != "" {
			e.Record = strings.Split(s, "\t")
		}
		// auth_cache_outage_ttl more, for an unreachable userdb to read.
		stored += c.outageTTL
		e.StaleUntil = time.Now().Add(stored).UnixMilli()
	}
	c.rds.put(c.rds.recordKey(key), []string{username}, e, stored)
}

// flushBatch is how many users one flush step handles: their indexes read in
// one pipeline, their keys removed in another.
const flushBatch = 200

// flushBudget bounds a whole flush; past it the flush stops and says so.
const flushBudget = 30 * time.Second

// redisFlush removes the keys of the users matching masks, or of every
// cached user with none. It walks only the users set, never the keyspace, in
// batches of flushBatch users, two round trips a batch. Any error or the
// budget running out stops it with an error naming what was removed so far:
// a flush that did not finish must not read as done.
func (c *Cache) redisFlush(masks []string) (uint32, error) {
	ctx, cancel := context.WithTimeout(context.Background(), flushBudget)
	defer cancel()
	var removed uint32
	patterns := []string{""}
	if len(masks) > 0 {
		patterns = patterns[:0]
		for _, m := range masks {
			patterns = append(patterns, redisGlob(m))
		}
	}
	// The users first, the whole scan, then the removal: removing members
	// while a scan walks the set may skip some.
	var users []string
	for _, match := range patterns {
		var cursor uint64
		for {
			// ZSCAN yields member and score in turn.
			vals, next, err := c.rds.rdb.ZScan(ctx, c.rds.usersKey(), cursor, match, flushBatch).Result()
			if err != nil {
				return 0, fmt.Errorf("flush incomplete after 0 entries: list users: %w", err)
			}
			for i := 0; i < len(vals); i += 2 {
				users = append(users, vals[i])
			}
			if next == 0 {
				break
			}
			cursor = next
		}
	}
	for start := 0; start < len(users); start += flushBatch {
		n, err := c.flushUsers(ctx, users[start:min(start+flushBatch, len(users))])
		removed += n
		if err != nil {
			return removed, fmt.Errorf("flush incomplete after %d entries: %w", removed, err)
		}
	}
	return removed, nil
}

// flushUsers removes users' keys, indexes and set members: one pipeline reads
// the indexes, one removes everything they list.
func (c *Cache) flushUsers(ctx context.Context, users []string) (uint32, error) {
	if len(users) == 0 {
		return 0, nil
	}
	idx := make([]*redis.StringSliceCmd, len(users))
	if _, err := c.rds.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, u := range users {
			idx[i] = p.SMembers(ctx, c.rds.indexKey(u))
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("read indexes: %w", err)
	}
	var dels []*redis.IntCmd
	members := make([]any, len(users))
	if _, err := c.rds.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for i, u := range users {
			if keys := idx[i].Val(); len(keys) > 0 {
				dels = append(dels, p.Del(ctx, keys...))
			}
			p.Del(ctx, c.rds.indexKey(u))
			members[i] = u
		}
		p.ZRem(ctx, c.rds.usersKey(), members...)
		return nil
	}); err != nil {
		return 0, fmt.Errorf("remove keys: %w", err)
	}
	var n uint32
	for _, d := range dels {
		n += uint32(d.Val())
	}
	return n, nil
}

// redisGlob turns a user mask (`*`, `?`) into a Redis MATCH pattern, quoting
// the characters Redis reads as pattern syntax that a mask means literally.
func redisGlob(mask string) string {
	var b strings.Builder
	for _, r := range mask {
		switch r {
		case '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
