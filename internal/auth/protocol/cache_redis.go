package protocol

import (
	"context"
	"crypto/hmac"
	"encoding/json"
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
//	P i:{user}         set of that user's keys, for a flush by user
//	P users            sorted set of cached users, scored by when their
//	                   last key expires, for a flush by mask or of everything
//
// Every key expires. A user record lives its lifetime plus one more as the
// fallback a failing userdb may use; "fresh_until" in the value tells the two
// apart. A Redis that does not answer is a miss and a dropped write: the
// lookup goes to the databases and the request does not fail.

// redisOpTimeout bounds one exchange with Redis; past it the lookup is a miss.
const redisOpTimeout = 500 * time.Millisecond

var cacheWrites = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "yarilo",
	Subsystem: "auth",
	Name:      "cache_writes_total",
	Help:      "Auth cache writes to Redis by outcome (ok, error).",
}, []string{"result"})

type redisCache struct {
	rdb    redis.UniversalClient
	prefix string
}

// redisEntry is a cache value in Redis.
type redisEntry struct {
	// FreshUntil is the entry's lifetime, unix ms; past it only a failing
	// userdb may read it.
	FreshUntil int64 `json:"t"`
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
func NewRedisCache(rdb redis.UniversalClient, prefix string, digestKey []byte, ttl, negTTL time.Duration) *Cache {
	if rdb == nil || len(digestKey) == 0 {
		return nil
	}
	return &Cache{
		ttl: ttl, negTTL: negTTL, hmacKey: digestKey,
		rds: &redisCache{rdb: rdb, prefix: prefix},
	}
}

func (r *redisCache) loginKey(k string) string  { return r.prefix + "l:" + k }
func (r *redisCache) recordKey(k string) string { return r.prefix + "u:" + k }
func (r *redisCache) indexKey(u string) string  { return r.prefix + "i:" + u }
func (r *redisCache) usersKey() string          { return r.prefix + "users" }

func opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), redisOpTimeout)
}

// get reads one value; a missing key or an error is a miss, the error counted.
func (r *redisCache) get(key string) (*redisEntry, bool) {
	ctx, cancel := opCtx()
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
func (r *redisCache) put(key, user string, e *redisEntry, life time.Duration) {
	raw, err := json.Marshal(e)
	if err != nil {
		return
	}
	ctx, cancel := opCtx()
	defer cancel()
	now := time.Now()
	until := now.Add(life)
	idx := r.indexKey(user)
	_, err = r.rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, key, raw, life)
		p.SAdd(ctx, idx, key)
		// NX gives a new index its expiry, GT lengthens an existing one; an
		// index never ends before the keys it lists.
		p.ExpireNX(ctx, idx, life)
		p.ExpireGT(ctx, idx, life)
		p.ZAddGT(ctx, r.usersKey(), redis.Z{Score: float64(until.Unix()), Member: user})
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
	if time.Now().UnixMilli() > e.FreshUntil {
		cacheLookups.WithLabelValues("expired").Inc()
		return nil, false
	}
	if len(e.MAC) == 0 || !hmac.Equal(e.MAC, c.macPassword(password)) {
		cacheLookups.WithLabelValues("pwd_mismatch").Inc()
		return nil, false
	}
	cacheLookups.WithLabelValues("hit").Inc()
	out := &CacheEntry{Result: Result(e.Result), Unknown: e.Unknown, PassdbID: e.PassdbID}
	if len(e.Fields) > 0 {
		out.Fields = NewFields()
		for _, kv := range e.Fields {
			out.Fields.Set(kv[0], kv[1])
		}
	}
	return out, true
}

func (c *Cache) redisInsert(key, username, password string, result Result, req *Request) {
	life := c.ttl
	if result != ResultOK {
		life = c.negTTL
	}
	e := &redisEntry{
		FreshUntil: time.Now().Add(life).UnixMilli(),
		Result:     int(result), Unknown: req.Unknown, PassdbID: req.PassdbID,
		MAC: c.macPassword(password),
	}
	if req.Fields != nil {
		req.Fields.Each(func(k, v string) bool {
			e.Fields = append(e.Fields, [2]string{k, v})
			return true
		})
	}
	c.rds.put(c.rds.loginKey(key), username, e, life)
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
	if !ok || e.MAC != nil {
		cacheLookups.WithLabelValues("userdb_miss").Inc()
		return nil, false
	}
	if !useExpired && time.Now().UnixMilli() > e.FreshUntil {
		cacheLookups.WithLabelValues("userdb_expired").Inc()
		return nil, false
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
		return
	}
	e := &redisEntry{FreshUntil: time.Now().Add(life).UnixMilli()}
	stored := life
	if ui != nil {
		e.Found, e.Username = true, ui.Username
		if s := marshalUserInfo(ui); s != "" {
			e.Record = strings.Split(s, "\t")
		}
		// One lifetime more, for a failing userdb to read.
		stored += c.ttl
	}
	c.rds.put(c.rds.recordKey(key), username, e, stored)
}

// redisFlush removes the keys of the users matching masks, or of every
// cached user with none. It walks only the users set, never the keyspace.
func (c *Cache) redisFlush(masks []string) uint32 {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var users []string
	collect := func(match string) {
		// ZSCAN yields member and score in turn: keep every other value.
		it := c.rds.rdb.ZScan(ctx, c.rds.usersKey(), 0, match, 500).Iterator()
		member := true
		for v := range it.Vals(ctx) {
			if member {
				users = append(users, v)
			}
			member = !member
		}
		if err := it.Err(); err != nil {
			slog.Debug("auth: cache flush could not list users", "err", err)
		}
	}
	if len(masks) == 0 {
		collect("")
	} else {
		for _, m := range masks {
			collect(redisGlob(m))
		}
	}
	var removed uint32
	for _, u := range users {
		keys, err := c.rds.rdb.SMembers(ctx, c.rds.indexKey(u)).Result()
		if err != nil {
			continue
		}
		var n *redis.IntCmd
		_, err = c.rds.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
			if len(keys) > 0 {
				n = p.Del(ctx, keys...)
			}
			p.Del(ctx, c.rds.indexKey(u))
			p.ZRem(ctx, c.rds.usersKey(), u)
			return nil
		})
		if err == nil && n != nil {
			removed += uint32(n.Val())
		}
	}
	return removed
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
