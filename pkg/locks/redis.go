package locks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

// RedisBackend stores lock state in Redis. Used by remote mode in backend
// deployments where multiple yarilo-locks replicas must share a state view
// for HA. Atomic acquisition via SET NX EX, atomic ownership-checked
// release/renew via Lua to avoid lost-update races between concurrent owners.
type RedisBackend struct {
	rdb       redis.UniversalClient
	keyPrefix string
	chPrefix  string
	wakes     *wakeHub
}

// RedisOption tunes the backend at construction time.
type RedisOption func(*RedisBackend)

// WithKeyPrefix overrides the Redis key prefix used for lock state.
// Default: "yarilo:locks:". Keys take the form "<prefix><lockID>".
func WithKeyPrefix(p string) RedisOption {
	return func(b *RedisBackend) { b.keyPrefix = p }
}

// WithChannelPrefix overrides the Redis channel prefix used for events.
// Default: "yarilo:events:". Channels take the form "<prefix><resource>".
func WithChannelPrefix(p string) RedisOption {
	return func(b *RedisBackend) { b.chPrefix = p }
}

// NewRedisBackend wraps a redis client. The caller owns the client lifecycle
// outside of Close, which closes the wrapped client.
func NewRedisBackend(rdb redis.UniversalClient, opts ...RedisOption) *RedisBackend {
	b := &RedisBackend{
		rdb:       rdb,
		keyPrefix: "yarilo:locks:",
		chPrefix:  "yarilo:events:",
	}
	for _, opt := range opts {
		opt(b)
	}
	b.wakes = newWakeHub(rdb, b.wakeChannel(""))
	return b
}

// RegisterMetrics puts the backend's own counters on r.
func (b *RedisBackend) RegisterMetrics(r prometheus.Registerer) {
	r.MustRegister(b.wakes.resubscribed)
}

// ListenWakes takes the replica's release subscription now rather than at
// the first waiting acquire. A store not yet reachable is not an error here:
// the first wait subscribes instead.
func (b *RedisBackend) ListenWakes(ctx context.Context) error {
	return b.wakes.start(ctx)
}

// lockValue is the stored value: "<resource>|<owner>|<kind>", kind ∈
// {"x","s"} (exclusive/shared). Used to enforce owner-checked release/renew
// (an owner cannot release another owner's lock that happened to take the
// same ID - even though IDs are random 16-byte, this defends against ID
// forgery in a multi-tenant deployment), and to route Release/Renew to the
// correct secondary index (resKey vs sharedKey) without the caller having to
// track kind itself. The reverse split is performed server-side in the Lua
// scripts (string.find on '|').
// lockValue is resource|owner|kind|site. The site was appended rather than
// inserted so a value written before #1676 still parses, with an empty site.
// lockValue is resource|owner|kind|site|peer; the script appends |since_ms
// from the store's clock (#3092).
func lockValue(resource, owner, kind, site, peer string) string {
	return resource + "|" + owner + "|" + kind + "|" + site + "|" + peer
}

// resKey for the secondary index "resource → lockID" - the exclusive holder,
// at most one per resource at a time. Stored as a sibling key with the same TTL.
func (b *RedisBackend) resKey(resource string) string {
	return b.keyPrefix + "res:" + resource
}

// sharedKey for the secondary index of shared holders on resource: a ZSET
// with member=lockID, score=expiry_ms - lets AcquireExclusive atomically
// prune expired shared holders (ZREMRANGEBYSCORE) and check ZCARD without a
// per-member TTL sweeper.
func (b *RedisBackend) sharedKey(resource string) string {
	return b.keyPrefix + "shared:" + resource
}

func (b *RedisBackend) lockKey(lockID string) string {
	return b.keyPrefix + "id:" + lockID
}

func (b *RedisBackend) channel(resource string) string {
	return b.chPrefix + resource
}

// luaParseOwnerAndKind is shared Lua source (inlined into each script, Redis
// scripts cannot cross-call each other) that splits a "resource|owner|kind"
// lockValue into its three parts.
const luaParseValue = `
local function parseValue(v)
  local sep1 = string.find(v, "|", 1, true)
  if not sep1 then return nil, nil, nil end
  local resource = string.sub(v, 1, sep1 - 1)
  local rest = string.sub(v, sep1 + 1)
  local sep2 = string.find(rest, "|", 1, true)
  if not sep2 then return resource, rest, "x" end
  local owner = string.sub(rest, 1, sep2 - 1)
  local tail = string.sub(rest, sep2 + 1)
  local sep3 = string.find(tail, "|", 1, true)
  if not sep3 then return resource, owner, tail, "" end
  local kind, more = string.sub(tail, 1, sep3 - 1), string.sub(tail, sep3 + 1)
  local sep4 = string.find(more, "|", 1, true)
  if not sep4 then return resource, owner, kind, more end
  local site, stamp = string.sub(more, 1, sep4 - 1), string.sub(more, sep4 + 1)
  local sep5 = string.find(stamp, "|", 1, true)
  if not sep5 then return resource, owner, kind, site, stamp, "" end
  return resource, owner, kind, site, string.sub(stamp, 1, sep5 - 1), string.sub(stamp, sep5 + 1)
end
local function nowMs()
  local t = redis.call("TIME")
  return tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end
-- holderOf is what a refusal names: owner, site, peer, and the age of the hold
-- in ms, empty for a value written before the stamp travelled (#3092).
local function holderOf(v)
  if not v then return "", "", "", "" end
  local _, o, _, st, pr, since = parseValue(v)
  local held = ""
  if since and since ~= "" and tonumber(since) then held = string.format("%.0f", nowMs() - tonumber(since)) end
  return o or "", st or "", pr or "", held
end
local function stamped(v) return v .. "|" .. string.format("%.0f", nowMs()) end
-- leaveLine takes a ticket out of the line and names whoever now stands
-- first, in the same step, so the hand-off is not a second round trip.
local function leaveLine(qkey, ticket, wakeCh)
  if ticket == "" then return end
  if redis.call("ZREM", qkey, ticket) == 0 then return end
  local nxt = redis.call("ZRANGE", qkey, 0, 0)
  if nxt[1] then redis.call("PUBLISH", wakeCh, nxt[1]) end
end
-- joinLine drops abandoned tickets, adds this one, and answers how many
-- stand ahead of it.
local function joinLine(qkey, ticket, windowMs)
  redis.call("ZREMRANGEBYSCORE", qkey, "-inf", nowMs() - tonumber(windowMs))
  redis.call("ZADD", qkey, "NX", nowMs(), ticket)
  return redis.call("ZRANK", qkey, ticket)
end
`

// acquireScript takes the exclusive lock: it fails if either the resource
// index key (another exclusive holder) or the resource's shared ZSET
// (any live shared holder) is non-empty, pruning expired shared members
// first so a stale, never-released entry cannot wedge every future
// exclusive Acquire.
//
//	KEYS[1] = resource index key   (yarilo:locks:res:<resource>)
//	KEYS[2] = lock id key          (yarilo:locks:id:<lockID>)
//	KEYS[3] = shared ZSET key      (yarilo:locks:shared:<resource>)
//	ARGV[1] = lockID
//	ARGV[2] = lockValue (resource|owner|x)
//	ARGV[3] = ttl_ms
//	ARGV[4] = key prefix (to reach a shared holder's id key)
//	ARGV[5] = the caller's ticket in the line, or ""
//	ARGV[6] = the resource's release channel
//
//	returns {"OK"} on success, or {"BUSY", <current_owner>} on contention. A
//	grant takes the ticket out of the line and hands the turn on.
const acquireBody = `
-- The queue is a right: only its head may take the lock, and a caller with no
-- ticket waits behind anyone who has one (#1809).
local head = redis.call("ZRANGE", KEYS[4], 0, 0)
if head[1] and head[1] ~= ARGV[5] then
  return {"BUSY", "queued:" .. head[1], "queued"}
end
local existing = redis.call("GET", KEYS[1])
if existing then
  local o, st, pr, held = holderOf(redis.call("GET", KEYS[1] .. ":val"))
  return {"BUSY", o, st, pr, held}
end
redis.call("ZREMRANGEBYSCORE", KEYS[3], "-inf", nowMs())
local sharedCount = redis.call("ZCARD", KEYS[3])
if sharedCount > 0 then
  -- Name one of the readers and say how many there are. The members are in
  -- hand, and a refusal that names nobody was 17% of them (#1652).
  local first = redis.call("ZRANGE", KEYS[3], 0, 0)
  local who, site, pr, held = "", "", "", ""
  if first[1] then who, site, pr, held = holderOf(redis.call("GET", ARGV[4] .. "id:" .. first[1])) end
  if sharedCount > 1 then
    who = who .. " +" .. tostring(sharedCount - 1)
  end
  return {"BUSY", who, site, pr, held}
end
local val = stamped(ARGV[2])
redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[3])
redis.call("SET", KEYS[1] .. ":val", val, "PX", ARGV[3])
redis.call("SET", KEYS[2], val, "PX", ARGV[3])
leaveLine(KEYS[4], ARGV[5], ARGV[6])
return {"OK"}
`

var acquireScript = redis.NewScript(luaParseValue + "local function take()\n" + acquireBody + "end\nreturn take()\n")

// joinAcquireScript is enqueueScript and acquireScript in one step: the
// contender joins the line and, standing first, tries at once. ARGV[7] is the
// abandon window in ms.
var joinAcquireScript = redis.NewScript(luaParseValue + "local function take()\n" + acquireBody + "end\n" + joinAndTake)

// acquireSharedScript takes a shared lock: it only fails if the resource's
// exclusive holder key is present. Any number of shared holders may coexist,
// tracked as ZSET members (score = expiry_ms) so exclusive Acquire can prune
// and count them without a per-member TTL sweeper.
//
//	KEYS[1] = resource index key
//	KEYS[2] = lock id key
//	KEYS[3] = shared ZSET key
//	ARGV[1] = lockID
//	ARGV[2] = lockValue (resource|owner|s)
//	ARGV[3] = ttl_ms
//
//	returns {"OK"} on success, or {"BUSY", <current_owner>} on contention.
const acquireSharedBody = `
local head = redis.call("ZRANGE", KEYS[4], 0, 0)
if head[1] and head[1] ~= ARGV[5] then
  return {"BUSY", "queued:" .. head[1], "queued"}
end
local existing = redis.call("GET", KEYS[1])
if existing then
  local o, st, pr, held = holderOf(redis.call("GET", KEYS[1] .. ":val"))
  return {"BUSY", o, st, pr, held}
end
redis.call("ZADD", KEYS[3], nowMs() + tonumber(ARGV[3]), ARGV[1])
redis.call("SET", KEYS[2], stamped(ARGV[2]), "PX", ARGV[3])
leaveLine(KEYS[4], ARGV[5], ARGV[6])
return {"OK"}
`

var acquireSharedScript = redis.NewScript(luaParseValue + "local function take()\n" + acquireSharedBody + "end\nreturn take()\n")

var joinAcquireSharedScript = redis.NewScript(luaParseValue + "local function take()\n" + acquireSharedBody + "end\n" + joinAndTake)

// joinAndTake answers {"QUEUED", rank} for a contender with others ahead of
// it, and otherwise what take answers.
const joinAndTake = `
local rank = joinLine(KEYS[4], ARGV[5], ARGV[7])
if rank > 0 then return {"QUEUED", rank} end
return take()
`

// releaseScript deletes the lock by ID, routing to the exclusive resource
// index or the shared ZSET depending on the lockValue's kind field,
// validating that the resource-index still points at the same ID for the
// exclusive case.
//
//	KEYS[1] = lock id key
//	ARGV[1] = lockID
//	ARGV[2] = key prefix (to build resource/shared index keys from lockValue)
//	ARGV[3] = release channel prefix; the resource follows it
//
//	returns {1, resource, next ticket} on success, 0 if not found.
const releaseBody = `
local v = redis.call("GET", KEYS[1])
if not v then return 0 end
local resource, _, kind = parseValue(v)
if not resource then return 0 end
if kind == "s" then
  redis.call("ZREM", ARGV[2] .. "shared:" .. resource, ARGV[1])
else
  local resKey = ARGV[2] .. "res:" .. resource
  local current = redis.call("GET", resKey)
  if current == ARGV[1] then
    redis.call("DEL", resKey)
    redis.call("DEL", resKey .. ":val")
  end
end
redis.call("DEL", KEYS[1])
local next_up = redis.call("ZRANGE", ARGV[2] .. "q:" .. resource, 0, 0)
-- Every replica hears it, not only the one the holder was connected to: a
-- contender waiting elsewhere is woken by this and nothing else (#1821).
redis.call("PUBLISH", ARGV[3] .. resource, next_up[1] or "")
return {1, resource, next_up[1] or ""}
`

var releaseScript = redis.NewScript(luaParseValue + releaseBody)

// publishFrom publishes the (channel, message) pairs in ARGV from index n on.
const publishFrom = `
local function publishFrom(n)
  for i = n, #ARGV, 2 do redis.call("PUBLISH", ARGV[i], ARGV[i + 1]) end
end
`

// acquireEmitScript publishes the events in ARGV[7..] (channel, message), then
// runs acquireScript's body: one exchange for an event and the lock that
// follows it (#2787).
var acquireEmitScript = redis.NewScript(luaParseValue + publishFrom + "local function take()\n" + acquireBody + "end\npublishFrom(7)\nreturn take()\n")

// releaseEmitScript runs releaseScript's body, then publishes the events in
// ARGV[4..], whether or not the lock was still there.
var releaseEmitScript = redis.NewScript(luaParseValue + publishFrom + "local function release()\n" + releaseBody + "end\nlocal r = release()\npublishFrom(4)\nreturn r\n")

// renewScript extends the TTL, routing to the exclusive resource index or
// the shared ZSET member's score depending on the lockValue's kind field.
//
//	KEYS[1] = lock id key
//	ARGV[1] = lockID
//	ARGV[2] = ttl_ms
//	ARGV[3] = key prefix
//
//	returns 1 on success, 0 if expired.
var renewScript = redis.NewScript(luaParseValue + `
local v = redis.call("GET", KEYS[1])
if not v then return 0 end
local resource, _, kind = parseValue(v)
if not resource then return 0 end
if kind == "s" then
  local sharedKey = ARGV[3] .. "shared:" .. resource
  local score = redis.call("ZSCORE", sharedKey, ARGV[1])
  if not score then return 0 end
  redis.call("ZADD", sharedKey, nowMs() + tonumber(ARGV[2]), ARGV[1])
  redis.call("PEXPIRE", KEYS[1], ARGV[2])
  return 1
end
local resKey = ARGV[3] .. "res:" .. resource
local current = redis.call("GET", resKey)
if current ~= ARGV[1] then return 0 end
redis.call("PEXPIRE", resKey, ARGV[2])
redis.call("PEXPIRE", resKey .. ":val", ARGV[2])
redis.call("PEXPIRE", KEYS[1], ARGV[2])
return 1
`)

// Acquire implements Backend.
func (b *RedisBackend) Acquire(ctx context.Context, resource, owner, site, ticket string, ttl time.Duration) (string, Holder, error) {
	if resource == "" || owner == "" {
		return "", Holder{}, fmt.Errorf("locks/redis: resource and owner must be non-empty")
	}
	id, err := randID()
	if err != nil {
		return "", Holder{}, fmt.Errorf("locks/redis: generate id: %w", err)
	}
	res, err := acquireScript.Run(ctx, b.rdb,
		[]string{b.resKey(resource), b.lockKey(id), b.sharedKey(resource), b.queueKey(resource)},
		id, lockValue(resource, owner, "x", site, peerFrom(ctx)), ttl.Milliseconds(), b.keyPrefix, ticket, b.wakeChannel(resource),
	).Result()
	if err != nil {
		return "", Holder{}, fmt.Errorf("locks/redis: acquire: %w", err)
	}
	return parseAcquireResult(res, id)
}

// AcquireShared implements Backend.
func (b *RedisBackend) AcquireShared(ctx context.Context, resource, owner, site, ticket string, ttl time.Duration) (string, Holder, error) {
	if resource == "" || owner == "" {
		return "", Holder{}, fmt.Errorf("locks/redis: resource and owner must be non-empty")
	}
	id, err := randID()
	if err != nil {
		return "", Holder{}, fmt.Errorf("locks/redis: generate id: %w", err)
	}
	res, err := acquireSharedScript.Run(ctx, b.rdb,
		[]string{b.resKey(resource), b.lockKey(id), b.sharedKey(resource), b.queueKey(resource)},
		id, lockValue(resource, owner, "s", site, peerFrom(ctx)), ttl.Milliseconds(), b.keyPrefix, ticket, b.wakeChannel(resource),
	).Result()
	if err != nil {
		return "", Holder{}, fmt.Errorf("locks/redis: acquire shared: %w", err)
	}
	return parseAcquireResult(res, id)
}

func parseAcquireResult(res interface{}, id string) (string, Holder, error) {
	arr, ok := res.([]interface{})
	if !ok || len(arr) == 0 {
		return "", Holder{}, fmt.Errorf("locks/redis: malformed acquire response: %w", ErrProtocol)
	}
	switch arr[0] {
	case "OK":
		return id, Holder{}, nil
	case "BUSY":
		return "", holderFromScript(arr), ErrBusy
	}
	return "", Holder{}, fmt.Errorf("locks/redis: unexpected acquire response %v", arr)
}

// holderFromScript reads {"BUSY", owner, site, peer, held_ms}; a missing site
// was written before it travelled, or by a client that sent none.
func holderFromScript(arr []interface{}) Holder {
	f := make([]string, len(arr))
	for i, v := range arr {
		f[i], _ = v.(string)
	}
	return parseBusy(f)
}

// Release implements Backend.
func (b *RedisBackend) Release(ctx context.Context, lockID string) error {
	res, err := releaseScript.Run(ctx, b.rdb,
		[]string{b.lockKey(lockID)},
		lockID, b.keyPrefix, b.wakeChannel(""),
	).Result()
	if err != nil {
		return fmt.Errorf("locks/redis: release: %w", err)
	}
	if fields, _ := res.([]interface{}); len(fields) != 3 {
		return ErrNotFound
	}
	return nil
}

// eventArgs is evs as the (channel, message) pairs the emit scripts publish.
func (b *RedisBackend) eventArgs(evs []Event) []any {
	out := make([]any, 0, 2*len(evs))
	for _, e := range evs {
		out = append(out, b.channel(e.Resource), string(e.Type)+"\t"+e.Payload)
	}
	return out
}

// AcquireEmit implements Backend.
func (b *RedisBackend) AcquireEmit(ctx context.Context, resource, owner, site string, ttl time.Duration, evs []Event) (string, Holder, error) {
	if resource == "" || owner == "" {
		return "", Holder{}, fmt.Errorf("locks/redis: resource and owner must be non-empty")
	}
	id, err := randID()
	if err != nil {
		return "", Holder{}, fmt.Errorf("locks/redis: generate id: %w", err)
	}
	args := append([]any{id, lockValue(resource, owner, "x", site, peerFrom(ctx)), ttl.Milliseconds(), b.keyPrefix, "", b.wakeChannel(resource)}, b.eventArgs(evs)...)
	res, err := acquireEmitScript.Run(ctx, b.rdb,
		[]string{b.resKey(resource), b.lockKey(id), b.sharedKey(resource), b.queueKey(resource)}, args...,
	).Result()
	if err != nil {
		return "", Holder{}, fmt.Errorf("locks/redis: acquire: %w", err)
	}
	return parseAcquireResult(res, id)
}

// ReleaseEmit implements Backend.
func (b *RedisBackend) ReleaseEmit(ctx context.Context, lockID string, evs []Event) error {
	args := append([]any{lockID, b.keyPrefix, b.wakeChannel("")}, b.eventArgs(evs)...)
	res, err := releaseEmitScript.Run(ctx, b.rdb, []string{b.lockKey(lockID)}, args...).Result()
	if err != nil {
		return fmt.Errorf("locks/redis: release: %w", err)
	}
	if fields, _ := res.([]interface{}); len(fields) != 3 {
		return ErrNotFound
	}
	return nil
}

// Renew implements Backend.
func (b *RedisBackend) Renew(ctx context.Context, lockID string, ttl time.Duration) error {
	res, err := renewScript.Run(ctx, b.rdb,
		[]string{b.lockKey(lockID)},
		lockID, ttl.Milliseconds(), b.keyPrefix,
	).Result()
	if err != nil {
		return fmt.Errorf("locks/redis: renew: %w", err)
	}
	if n, _ := res.(int64); n != 1 {
		return ErrExpired
	}
	return nil
}

// Publish implements Backend.
func (b *RedisBackend) Publish(ctx context.Context, resource string, t EventType, payload string) error {
	if err := b.rdb.Publish(ctx, b.channel(resource), string(t)+"\t"+payload).Err(); err != nil {
		return fmt.Errorf("locks/redis: publish: %w", err)
	}
	return nil
}

// PublishAll implements Backend: one pipeline, which Redis runs in order.
func (b *RedisBackend) PublishAll(ctx context.Context, evs []Event) []error {
	pipe := b.rdb.Pipeline()
	cmds := make([]*redis.IntCmd, len(evs))
	for i, e := range evs {
		cmds[i] = pipe.Publish(ctx, b.channel(e.Resource), string(e.Type)+"\t"+e.Payload)
	}
	_, _ = pipe.Exec(ctx)
	errs := make([]error, len(evs))
	for i, c := range cmds {
		if err := c.Err(); err != nil {
			errs[i] = fmt.Errorf("locks/redis: publish: %w", err)
		}
	}
	return errs
}

// Subscribe implements Backend. The cancel function must be called to release
// the underlying Redis subscription goroutine.
func (b *RedisBackend) Subscribe(ctx context.Context, resource string) (<-chan Event, func(), error) {
	sub := b.rdb.Subscribe(ctx, b.channel(resource))
	if _, err := sub.Receive(ctx); err != nil {
		_ = sub.Close()
		return nil, nil, fmt.Errorf("locks/redis: subscribe %q: %w", resource, err)
	}
	out := make(chan Event, 32)
	done := make(chan struct{})
	go func() {
		defer close(out)
		ch := sub.Channel()
		for {
			select {
			case msg, ok := <-ch:
				if !ok {
					return
				}
				typ, payload, _ := strings.Cut(msg.Payload, "\t")
				select {
				case out <- Event{Resource: resource, Type: EventType(typ), Payload: payload}:
				case <-done:
					return
				}
			case <-done:
				return
			}
		}
	}()
	cancel := func() {
		close(done)
		_ = sub.Close()
	}
	return out, cancel, nil
}

// IncrementCounter implements Backend via INCRBY. Missing keys
// are initialised to 0 by Redis automatically before applying
// delta. Counter keys live under "<keyPrefix>counter:<key>" so
// they never collide with lock state keys.
func (b *RedisBackend) IncrementCounter(ctx context.Context, key string, delta int64) (int64, error) {
	if key == "" {
		return 0, fmt.Errorf("locks/redis: counter key must be non-empty")
	}
	v, err := b.rdb.IncrBy(ctx, b.counterKey(key), delta).Result()
	if err != nil {
		return 0, fmt.Errorf("locks/redis: counter incr %s: %w", key, err)
	}
	return v, nil
}

func (b *RedisBackend) counterKey(key string) string {
	return b.keyPrefix + "counter:" + key
}

// Close implements Backend. Closes the wrapped Redis client.
func (b *RedisBackend) Close() error {
	b.wakes.close()
	if err := b.rdb.Close(); err != nil && !errors.Is(err, redis.ErrClosed) {
		return fmt.Errorf("locks/redis: close: %w", err)
	}
	return nil
}

// Generation names the lock state Redis keeps, created by the first server to
// ask: it survives a lock service restart and changes only when the keys go.
func (b *RedisBackend) Generation(ctx context.Context) (string, error) {
	key := b.keyPrefix + "generation"
	if err := b.rdb.SetNX(ctx, key, NewID(), 0).Err(); err != nil {
		return "", err
	}
	return b.rdb.Get(ctx, key).Result()
}

// holderScript names who holds a resource, reading only: the exclusive holder,
// else the first live reader and how many more there are.
var holderScript = redis.NewScript(luaParseValue + `
if redis.call("GET", KEYS[1]) then
  return {"BUSY", holderOf(redis.call("GET", KEYS[1] .. ":val"))}
end
local now = nowMs()
local n = redis.call("ZCOUNT", KEYS[2], now, "+inf")
if n == 0 then return {} end
local first = redis.call("ZRANGEBYSCORE", KEYS[2], now, "+inf", "LIMIT", 0, 1)
local o, st, pr, held = holderOf(redis.call("GET", ARGV[1] .. "id:" .. first[1]))
if n > 1 then o = o .. " +" .. tostring(n - 1) end
return {"BUSY", o, st, pr, held}
`)

// HolderOf implements holderReader.
func (b *RedisBackend) HolderOf(ctx context.Context, resource string) (Holder, error) {
	res, err := holderScript.Run(ctx, b.rdb, []string{b.resKey(resource), b.sharedKey(resource)}, b.keyPrefix).Result()
	if err != nil {
		return Holder{}, fmt.Errorf("locks/redis: holder: %w", err)
	}
	arr, _ := res.([]interface{})
	if len(arr) == 0 {
		return Holder{}, nil
	}
	return holderFromScript(arr), nil
}
