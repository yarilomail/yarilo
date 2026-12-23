package warden

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/yarilomail/yarilo/v2/internal/connlimit"
)

// StateBackend is warden's pluggable shared-state store: in-memory (default,
// standalone and tests) or Redis (state survives pod restarts, shared across
// replicas).
type StateBackend interface {
	// PenaltyLookup returns the auth-failure count for ip and a status for
	// metrics: "hit", "miss", or "expired". Redis cannot distinguish an expired
	// key from a missing one and reports "miss" for both.
	PenaltyLookup(ip string) (count int, status string)
	// PenaltyUpdate sets the count for ip; count <= 0 clears the entry.
	PenaltyUpdate(ip string, count int)
	// PenaltySweep drops entries older than the decay window. Memory-only; the
	// Redis backend relies on key TTL and no-ops.
	PenaltySweep(now time.Time)
	// PenaltyClear removes ip's entry and returns the count it held, 0 when
	// there was none: the admin unblock, which has to say what it cleared.
	PenaltyClear(ip string) (int, error)
	// ReconcileUser takes user's connection counters, per address and from
	// every address, down to the user's live sessions now, as Maintain does
	// for every counter on its sweep. Returns how many it took off.
	ReconcileUser(user string) (int, error)

	// SessionConnect registers a session and enforces the per-user@IP limit
	// atomically. ok=false with err==nil means the limit is reached; err!=nil is
	// a backend error and the caller fails open - a Redis error is not a limit
	// rejection.
	SessionConnect(id, user, ip, service string) (ok bool, err error)
	// SessionConnectLimits is SessionConnect against the user's own limits from
	// the userdb (#2460).
	SessionConnectLimits(id, user, ip, service string, l UserLimits) (ok bool, err error)
	// SessionDisconnect removes a session and frees its limit slot. Idempotent:
	// a duplicate call must not drive the counter negative.
	SessionDisconnect(id, user, ip string)
	// SessionTTL is how long a session lives without a renewal.
	SessionTTL() time.Duration
	// SessionTouch renews a session's liveness. Returns false when the session
	// is unknown (already reaped) so the caller can re-register.
	SessionTouch(id string) (known bool)
	// SessionSetFolder / SessionSetBackend update session metadata; false for an
	// unknown id.
	SessionSetFolder(id, folder string) (known bool)
	SessionSetBackend(id, backend string) (known bool)
	// SessionList returns a snapshot of all sessions.
	SessionList() []*SessionInfo
	// SessionLookupCount counts live sessions for (user, service); empty service
	// matches any.
	SessionLookupCount(user, service string) int
	// SessionCount returns the total number of tracked sessions.
	SessionCount() int

	// Maintain runs periodic upkeep: memory sweeps stale sessions and penalties;
	// Redis reconciles the connection counters from live session keys.
	Maintain(now time.Time)

	// Emit publishes payload to channel for current subscribers. Best-effort /
	// at-most-once: events during a subscriber reconnect are lost, a full outbox
	// is dropped. Not a correctness guarantee - the director's confirmed kill
	// holds LOOKUP until the session count is zero; a kick only speeds teardown.
	Emit(channel, payload string) error
	// Subscribe returns payloads for the named channel until ctx is cancelled,
	// then closes the channel. The Redis backend auto-reconnects on a Redis blip;
	// the login-pod↔warden transport is the caller's own reconnect concern.
	Subscribe(ctx context.Context, channel string) (<-chan string, error)

	// Dump returns an admin snapshot: counters (with live tally, so drift is
	// visible) and penalties (with remaining TTL).
	Dump() (*StateDump, error)

	// Close releases backend resources. Memory returns nil.
	Close() error
}

// StateDump is the admin snapshot returned by Dump.
type StateDump struct {
	Counters  []CounterStat `json:"counters"`
	Penalties []PenaltyStat `json:"penalties"`
}

// CounterStat is one per-user@IP connection counter with the live session
// tally for the same key. Counter - Live > 0 is a leaked counter; 0 in steady
// state.
type CounterStat struct {
	Service string `json:"service"`
	UserIP  string `json:"user_ip"`
	Counter int    `json:"counter"`
	Live    int    `json:"live"`
}

// PenaltyStat is one per-IP auth-failure penalty with its remaining TTL in
// seconds (-1 when unknown).
type PenaltyStat struct {
	IP      string `json:"ip"`
	Count   int    `json:"count"`
	TTLSecs int    `json:"ttl_secs"`
}

// penaltyEntry is the memory backend's per-IP auth-fail counter; swept when
// lastUpdate is older than the decay window.
type penaltyEntry struct {
	count      int
	lastUpdate time.Time
}

// memoryBackend is the in-process StateBackend.
type memoryBackend struct {
	decay      time.Duration
	sessionTTL time.Duration
	outbox     int // events pending for a slow subscriber; Emit drops past it
	limits     ConnLimits

	mu        sync.Mutex
	limiters  map[string]*connlimit.Limiter // by protocol, per user and IP
	userLims  map[string]*connlimit.Limiter // by protocol, per user from every IP
	penalties map[string]*penaltyEntry
	sessions  map[string]*SessionInfo

	// subsMu guards subs (channel name → subscriber outboxes). Sends happen
	// under this lock so an unsubscribe close cannot race a send.
	subsMu sync.Mutex
	subs   map[string][]chan string
}

// ConnLimits is the per-user-and-IP connection limit of each protocol, counted
// apart (#2457); a protocol it does not name takes Default. 0 is unlimited.
type ConnLimits struct {
	Default   int
	Protocols map[string]int
}

// For is the limit of one protocol.
func (l ConnLimits) For(service string) int {
	if n, ok := l.Protocols[protocolKey(service)]; ok {
		return n
	}
	return l.Default
}

// UserLimits are a user's own connection limits from the userdb, nil where it
// set none: UserIP replaces the protocol's per-address limit, User caps the
// user's connections of the protocol from every address. 0 is unlimited.
type UserLimits struct {
	UserIP, User *int
}

// userIP is the per-address limit for this user.
func (l UserLimits) userIP(configured int) int {
	if l.UserIP != nil {
		return *l.UserIP
	}
	return configured
}

// user is the across-addresses limit; none is unlimited.
func (l UserLimits) user() int {
	if l.User != nil {
		return *l.User
	}
	return 0
}

// protocolKey is the spelling a protocol is counted and stored under.
func protocolKey(service string) string { return strings.ToLower(service) }

func newMemoryBackend(t Tuning, limits ConnLimits) *memoryBackend {
	return &memoryBackend{
		decay:      t.PenaltyDecay,
		sessionTTL: t.SessionTTL,
		outbox:     t.SubscriberOutbox,
		limits:     limits,
		limiters:   make(map[string]*connlimit.Limiter),
		userLims:   make(map[string]*connlimit.Limiter),
		penalties:  make(map[string]*penaltyEntry),
		sessions:   make(map[string]*SessionInfo),
		subs:       make(map[string][]chan string),
	}
}

// limiter is the protocol's own counter; the caller holds b.mu.
func (b *memoryBackend) limiter(service string) *connlimit.Limiter {
	key := protocolKey(service)
	l, ok := b.limiters[key]
	if !ok {
		l = connlimit.New(b.limits.For(key))
		b.limiters[key] = l
	}
	return l
}

// userLimiter counts a user's connections of one protocol from every address;
// the caller holds b.mu.
func (b *memoryBackend) userLimiter(service string) *connlimit.Limiter {
	key := protocolKey(service)
	l, ok := b.userLims[key]
	if !ok {
		l = connlimit.New(0)
		b.userLims[key] = l
	}
	return l
}

func (b *memoryBackend) SessionConnect(id, user, ip, service string) (bool, error) {
	return b.SessionConnectLimits(id, user, ip, service, UserLimits{})
}

func (b *memoryBackend) SessionConnectLimits(id, user, ip, service string, l UserLimits) (bool, error) {
	now := time.Now().UTC()
	// A retried CONNECT for an already-registered id refreshes without taking a
	// second limiter slot.
	b.mu.Lock()
	if sess, exists := b.sessions[id]; exists {
		sess.lastSeen = now
		b.mu.Unlock()
		return true, nil
	}
	lim, all := b.limiter(service), b.userLimiter(service)
	b.mu.Unlock()

	if !lim.AcquireMax(user, ip, l.userIP(b.limits.For(service))) {
		return false, nil
	}
	if !all.AcquireMax(user, "", l.user()) {
		lim.Release(user, ip)
		return false, nil
	}
	b.mu.Lock()
	if sess, exists := b.sessions[id]; exists {
		// Lost a race with a concurrent same-id CONNECT - undo the extra slots.
		sess.lastSeen = now
		b.mu.Unlock()
		lim.Release(user, ip)
		all.Release(user, "")
		return true, nil
	}
	b.sessions[id] = &SessionInfo{ID: id, User: user, IP: ip, Service: service, ConnectedAt: now, lastSeen: now}
	sessions.Set(float64(len(b.sessions)))
	b.mu.Unlock()
	return true, nil
}

func (b *memoryBackend) SessionDisconnect(id, user, ip string) {
	b.mu.Lock()
	sess, existed := b.sessions[id]
	delete(b.sessions, id)
	sessions.Set(float64(len(b.sessions)))
	var lim, all *connlimit.Limiter
	if existed {
		lim, all = b.limiter(sess.Service), b.userLimiter(sess.Service)
	}
	b.mu.Unlock()
	// Release only if the session existed, so a duplicate DISCONNECT cannot free
	// a slot twice.
	if existed {
		lim.Release(user, ip)
		all.Release(user, "")
	}
}

func (b *memoryBackend) SessionTTL() time.Duration { return b.sessionTTL }

func (b *memoryBackend) SessionTouch(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	sess, ok := b.sessions[id]
	if ok {
		sess.lastSeen = time.Now().UTC()
	}
	return ok
}

func (b *memoryBackend) SessionSetFolder(id, folder string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	sess, ok := b.sessions[id]
	if ok {
		sess.Folder = folder
	}
	return ok
}

func (b *memoryBackend) SessionSetBackend(id, backend string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	sess, ok := b.sessions[id]
	if ok {
		sess.Backend = backend
	}
	return ok
}

func (b *memoryBackend) SessionList() []*SessionInfo {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*SessionInfo, 0, len(b.sessions))
	for _, sess := range b.sessions {
		clone := *sess
		out = append(out, &clone)
	}
	return out
}

func (b *memoryBackend) SessionLookupCount(user, service string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for _, sess := range b.sessions {
		if sess.User != user {
			continue
		}
		if service != "" && !strings.EqualFold(sess.Service, service) {
			continue
		}
		count++
	}
	return count
}

func (b *memoryBackend) SessionCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sessions)
}

// Maintain sweeps stale sessions (releasing their limiter slots) and penalties.
func (b *memoryBackend) Maintain(now time.Time) {
	cutoff := now.Add(-b.sessionTTL)
	type reap struct {
		user, ip string
		lim, all *connlimit.Limiter
	}
	var dropped []reap
	b.mu.Lock()
	for id, sess := range b.sessions {
		if sess.lastSeen.Before(cutoff) {
			dropped = append(dropped, reap{user: sess.User, ip: sess.IP, lim: b.limiter(sess.Service), all: b.userLimiter(sess.Service)})
			delete(b.sessions, id)
		}
	}
	sessions.Set(float64(len(b.sessions)))
	b.mu.Unlock()
	sessionsReaped.Add(float64(len(dropped)))
	for _, r := range dropped {
		r.lim.Release(r.user, r.ip)
		r.all.Release(r.user, "")
	}
	b.PenaltySweep(now)
}

func (b *memoryBackend) PenaltyLookup(ip string) (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.penalties[ip]
	if !ok {
		return 0, "miss"
	}
	if time.Since(e.lastUpdate) > b.decay {
		delete(b.penalties, ip) // lazy eviction on read
		return 0, "expired"
	}
	return e.count, "hit"
}

func (b *memoryBackend) PenaltyUpdate(ip string, count int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if count <= 0 {
		delete(b.penalties, ip)
		return
	}
	b.penalties[ip] = &penaltyEntry{count: count, lastUpdate: time.Now().UTC()}
}

func (b *memoryBackend) PenaltyClear(ip string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.penalties[ip]
	if !ok {
		return 0, nil
	}
	delete(b.penalties, ip)
	if time.Since(e.lastUpdate) > b.decay {
		return 0, nil
	}
	return e.count, nil
}

// ReconcileUser has nothing to take off: in memory a counter and its sessions
// move together under one lock (see Dump).
func (b *memoryBackend) ReconcileUser(string) (int, error) { return 0, nil }

func (b *memoryBackend) PenaltySweep(now time.Time) {
	cutoff := now.Add(-b.decay)
	b.mu.Lock()
	defer b.mu.Unlock()
	for ip, e := range b.penalties {
		if e.lastUpdate.Before(cutoff) {
			delete(b.penalties, ip)
		}
	}
}

// Emit fans out to every subscriber on channel. Non-blocking: a full outbox is
// dropped. Sends under subsMu so they cannot race the close in Subscribe.
func (b *memoryBackend) Emit(channel, payload string) error {
	b.subsMu.Lock()
	defer b.subsMu.Unlock()
	for _, box := range b.subs[channel] {
		select {
		case box <- payload:
		default:
		}
	}
	return nil
}

// Subscribe registers an outbox on channel; ctx cancellation removes and
// closes it.
func (b *memoryBackend) Subscribe(ctx context.Context, channel string) (<-chan string, error) {
	out := make(chan string, b.outbox)
	b.subsMu.Lock()
	b.subs[channel] = append(b.subs[channel], out)
	b.subsMu.Unlock()
	go func() {
		<-ctx.Done()
		b.subsMu.Lock()
		defer b.subsMu.Unlock()
		list := b.subs[channel]
		for i, ch := range list {
			if ch == out {
				b.subs[channel] = append(list[:i], list[i+1:]...)
				break
			}
		}
		close(out)
	}()
	return out, nil
}

func (b *memoryBackend) Dump() (*StateDump, error) {
	now := time.Now().UTC()
	b.mu.Lock()
	defer b.mu.Unlock()

	// In memory the counter and the session set move together, so drift is
	// structurally 0; the field exists for parity with the Redis dump.
	type uip struct{ service, user, ip string }
	live := map[uip]int{}
	for _, s := range b.sessions {
		live[uip{protocolKey(s.Service), s.User, s.IP}]++
	}
	counters := make([]CounterStat, 0, len(live))
	for k, n := range live {
		counters = append(counters, CounterStat{
			Service: k.service,
			UserIP:  k.user + "@" + k.ip,
			Counter: b.limiter(k.service).Count(k.user, k.ip),
			Live:    n,
		})
	}

	penalties := make([]PenaltyStat, 0, len(b.penalties))
	for ip, e := range b.penalties {
		ttl := int((b.decay - now.Sub(e.lastUpdate)).Seconds())
		if ttl < 0 {
			ttl = 0
		}
		penalties = append(penalties, PenaltyStat{IP: ip, Count: e.count, TTLSecs: ttl})
	}
	return &StateDump{Counters: counters, Penalties: penalties}, nil
}

func (b *memoryBackend) Close() error { return nil }

// unixToTime parses a stored unix-seconds string; zero on any parse error.
func unixToTime(s string) time.Time {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

// redisBackend is the Redis-backed StateBackend.
type redisBackend struct {
	rdb           redis.UniversalClient
	keyPrefix     string
	channelPrefix string
	penaltyTTL    time.Duration
	sessionTTL    time.Duration
	opTimeout     time.Duration // bounds every Redis call, a SCAN step included
	scanCount     int64
	outbox        int
	limits        ConnLimits
}

// NewRedisBackend wraps a client as a Redis StateBackend. keyPrefix namespaces
// every key and channelPrefix every Pub/Sub channel. The penalty decay and the
// session TTL are Redis key expiry (the TTL renewed by heartbeat); limits are
// the per-user@IP connection caps of each protocol.
func NewRedisBackend(rdb redis.UniversalClient, keyPrefix, channelPrefix string, t Tuning, limits ConnLimits) StateBackend {
	return &redisBackend{
		rdb: rdb, keyPrefix: keyPrefix, channelPrefix: channelPrefix,
		penaltyTTL: t.PenaltyDecay, sessionTTL: t.SessionTTL,
		opTimeout: t.RedisOpTimeout, scanCount: int64(t.ScanCount), outbox: t.SubscriberOutbox,
		limits: limits,
	}
}

// op is the context of one Redis call.
func (b *redisBackend) op() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), b.opTimeout)
}

// scan walks the keys matching match one SCAN step at a time, each step a
// call of its own, and stops at the first error fn returns.
func (b *redisBackend) scan(match string, fn func(key string) error) error {
	var cursor uint64
	for {
		ctx, cancel := b.op()
		keys, next, err := b.rdb.Scan(ctx, cursor, b.keyPrefix+match, b.scanCount).Result()
		cancel()
		if err != nil {
			return err
		}
		for _, key := range keys {
			if err := fn(key); err != nil {
				return err
			}
		}
		if next == 0 {
			return nil
		}
		cursor = next
	}
}

// call runs fn under the context of one Redis call.
func (b *redisBackend) call(fn func(ctx context.Context) error) error {
	ctx, cancel := b.op()
	defer cancel()
	return fn(ctx)
}

func (b *redisBackend) penaltyKey(ip string) string { return b.keyPrefix + "penalty:" + ip }

// cntKey counts one protocol's connections of user@ip. The pre-#2457 cnt:
// counters, one per user@ip for every protocol, are not read.
func (b *redisBackend) cntKey(service, user, ip string) string {
	return b.keyPrefix + cntPrefix + counterID(service, user+"@"+ip)
}

const cntPrefix = "ucnt:"

// userCntKey counts one protocol's connections of user from every address.
func (b *redisBackend) userCntKey(service, user string) string {
	return b.keyPrefix + userCntPrefix + protocolKey(service) + "/" + user
}

const userCntPrefix = "uacnt:"

// counterID names one counter: protocol, then user@ip; a protocol has no "/".
func counterID(service, userIP string) string { return protocolKey(service) + "/" + userIP }

// splitCounterID reverses counterID.
func splitCounterID(id string) (service, userIP string) {
	service, userIP, _ = strings.Cut(id, "/")
	return service, userIP
}
func (b *redisBackend) sessKey(id string) string      { return b.keyPrefix + "sess:" + id }
func (b *redisBackend) userKey(user string) string    { return b.keyPrefix + "usess:" + user }
func (b *redisBackend) chanKey(channel string) string { return b.channelPrefix + channel }

// connectScript makes CONNECT atomic: check the counter against the limit, and
// only on pass create the session hash (with TTL) and increment the counter,
// so concurrent CONNECTs cannot both slip past the limit.
var connectScript = redis.NewScript(`
-- KEYS[1]=cnt KEYS[2]=sess KEYS[3]=usess (service<TAB>id by expiry, #2149)
-- KEYS[4]=the user's counter from every address
-- ARGV: 1=limit 2=ttlMs 3=user 4=ip 5=service 6=connectedAt 7=id 8=user limit
local t = redis.call('TIME')
local expires = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000) + tonumber(ARGV[2])
local function index()
  redis.call('ZADD', KEYS[3], expires, string.lower(ARGV[5]) .. '\t' .. ARGV[7])
  if redis.call('PTTL', KEYS[3]) < tonumber(ARGV[2]) then redis.call('PEXPIRE', KEYS[3], ARGV[2]) end
end
-- Idempotent (#942 review): a retried CONNECT for an already-registered session
-- (a network retry after the command actually succeeded) must refresh it WITHOUT
-- a second INCR, or one session would be double-counted. Mirrors the idempotent
-- DISCONNECT (which DECRs only on DEL==1).
if redis.call('EXISTS', KEYS[2]) == 1 then
  local old = redis.call('HGET', KEYS[2], 'service')
  if old then redis.call('ZREM', KEYS[3], string.lower(old) .. '\t' .. ARGV[7]) end
  redis.call('HSET', KEYS[2], 'user', ARGV[3], 'ip', ARGV[4], 'service', ARGV[5], 'connected_at', ARGV[6])
  redis.call('PEXPIRE', KEYS[2], ARGV[2])
  index()
  return 1
end
local limit = tonumber(ARGV[1])
if limit > 0 and tonumber(redis.call('GET', KEYS[1]) or '0') >= limit then
  return 0
end
local ulimit = tonumber(ARGV[8])
if ulimit > 0 and tonumber(redis.call('GET', KEYS[4]) or '0') >= ulimit then
  return 0
end
redis.call('HSET', KEYS[2], 'user', ARGV[3], 'ip', ARGV[4], 'service', ARGV[5], 'connected_at', ARGV[6])
redis.call('PEXPIRE', KEYS[2], ARGV[2])
redis.call('INCR', KEYS[1])
redis.call('INCR', KEYS[4])
index()
return 1
`)

// disconnectScript: decrement the counter only if the session key still
// existed, so a duplicate DISCONNECT (or one for a TTL-expired session) cannot
// drive the counter negative. The counter is the session's own protocol's, read
// from the session hash. KEYS[1]=sess KEYS[2]=usess
var disconnectScript = redis.NewScript(`
-- ARGV: 1=id 2=counter key prefix (keyPrefix .. 'ucnt:') 3=the user's (.. 'uacnt:')
local f = redis.call('HMGET', KEYS[1], 'user', 'ip', 'service')
local service = f[3] or ''
if f[3] then redis.call('ZREM', KEYS[2], string.lower(service) .. '\t' .. ARGV[1]) end
if redis.call('DEL', KEYS[1]) == 1 and f[1] and f[2] then
  local cnt = ARGV[2] .. string.lower(service) .. '/' .. f[1] .. '@' .. f[2]
  if redis.call('DECR', cnt) <= 0 then redis.call('DEL', cnt) end
  local ucnt = ARGV[3] .. string.lower(service) .. '/' .. f[1]
  if redis.call('DECR', ucnt) <= 0 then redis.call('DEL', ucnt) end
end
return 1
`)

// touchScript renews a live session and its index entry; 0 when it is gone.
var touchScript = redis.NewScript(`
-- KEYS[1]=sess; ARGV: 1=ttlMs 2=id 3=keyPrefix
local f = redis.call('HMGET', KEYS[1], 'user', 'service')
if not f[1] then return 0 end
redis.call('PEXPIRE', KEYS[1], ARGV[1])
local t = redis.call('TIME')
local expires = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000) + tonumber(ARGV[1])
local key = ARGV[3] .. 'usess:' .. f[1]
redis.call('ZADD', key, 'XX', expires, string.lower(f[2] or '') .. '\t' .. ARGV[2])
if redis.call('PTTL', key) < tonumber(ARGV[1]) then redis.call('PEXPIRE', key, ARGV[1]) end
return 1
`)

// countScript drops the user's expired index entries and counts the rest for
// one service ("" counts all): one round trip, priced by this user's sessions.
var countScript = redis.NewScript(`
-- KEYS[1]=usess; ARGV[1]=service
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if ARGV[1] == '' then return redis.call('ZCARD', KEYS[1]) end
local prefix = ARGV[1] .. '\t'
local n = 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[1], 0, -1)) do
  if string.sub(m, 1, #prefix) == prefix then n = n + 1 end
end
return n
`)

// setFieldScript updates one session-hash field only if the session still
// exists, so a late SELECT/BACKEND cannot recreate a TTL-less hash.
// KEYS[1]=sess; ARGV: 1=field 2=value
var setFieldScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
  redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
  return 1
end
return 0
`)

// reconcileScript takes one counter down to its live sessions in one step, so
// no CONNECT or DISCONNECT can land between the count and the decrement
// (#2817). It counts what connectScript writes in one call: the user's index
// entry for the protocol, the session record it names and, for a per-address
// counter, the address in that record. Expired index entries go first, as in
// countScript. The session records are read by key outside KEYS, as
// disconnectScript reaches the counters; the store is one node, not a cluster.
// A counter with no live session left is deleted.
// KEYS[1]=counter KEYS[2]=usess
// ARGV: 1=protocol 2=address, empty for the user's counter 3=keyPrefix .. 'sess:'
// Returns the leak it took off, 0 when there was none.
var reconcileScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now)
local prefix = ARGV[1] .. '\t'
local live = 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[2], 0, -1)) do
  if string.sub(m, 1, #prefix) == prefix then
    local sess = ARGV[3] .. string.sub(m, #prefix + 1)
    if ARGV[2] == '' then
      if redis.call('EXISTS', sess) == 1 then live = live + 1 end
    elseif redis.call('HGET', sess, 'ip') == ARGV[2] then
      live = live + 1
    end
  end
end
local leak = tonumber(redis.call('GET', KEYS[1]) or '0') - live
if leak <= 0 then return 0 end
if live == 0 then redis.call('DEL', KEYS[1]) else redis.call('DECRBY', KEYS[1], leak) end
return leak
`)

func (b *redisBackend) PenaltyLookup(ip string) (int, string) {
	ctx, cancel := b.op()
	defer cancel()
	v, err := b.rdb.Get(ctx, b.penaltyKey(ip)).Int()
	switch {
	case err == nil:
		return v, "hit"
	case errors.Is(err, redis.Nil):
		return 0, "miss" // key absent or expired - a real "no penalty"
	default:
		// A bounded Redis error (down/blackholed). Fail open - a tarpit is an
		// availability control, and failing closed would tarpit everyone during a
		// Redis blip (self-DoS). The distinct "error" status keeps the outage
		// visible in the penaltyLookups metric rather than hiding it as a miss.
		redisErrors.WithLabelValues("penalty_lookup").Inc()
		return 0, "error"
	}
}

func (b *redisBackend) PenaltyUpdate(ip string, count int) {
	ctx, cancel := b.op()
	defer cancel()
	key := b.penaltyKey(ip)
	if count <= 0 {
		if err := b.rdb.Del(ctx, key).Err(); err != nil {
			redisErrors.WithLabelValues("penalty_update").Inc()
		}
		return
	}
	if err := b.rdb.Set(ctx, key, strconv.Itoa(count), b.penaltyTTL).Err(); err != nil {
		redisErrors.WithLabelValues("penalty_update").Inc()
	}
}

// PenaltySweep is a no-op: Redis key TTL evicts stale penalties.
func (b *redisBackend) PenaltySweep(time.Time) {}

func (b *redisBackend) PenaltyClear(ip string) (int, error) {
	ctx, cancel := b.op()
	defer cancel()
	v, err := b.rdb.GetDel(ctx, b.penaltyKey(ip)).Int()
	switch {
	case err == nil:
		return v, nil
	case errors.Is(err, redis.Nil):
		return 0, nil
	default:
		return 0, redisErr("penalty_clear", fmt.Errorf("warden/redis: clear penalty %s: %w", ip, err))
	}
}

func (b *redisBackend) ReconcileUser(user string) (int, error) {
	esc := globEscape(user)
	total := 0
	for _, sc := range []struct {
		prefix, match string
		perIP         bool
	}{
		{cntPrefix, "*/" + esc + "@*", true},
		{userCntPrefix, "*/" + esc, false},
	} {
		var keyErr error
		err := b.scan(sc.prefix+sc.match, func(key string) error {
			// The pattern's * can reach past the user's own "@", so the key is
			// parsed and its user compared before it is touched.
			leak, err := b.reconcileKey(key, sc.prefix, sc.perIP, user)
			total += leak
			keyErr = err
			return err
		})
		if keyErr != nil {
			return total, keyErr
		}
		if err != nil {
			return total, redisErr("reconcile", fmt.Errorf("warden/redis: scan counters of %s: %w", user, err))
		}
	}
	return total, nil
}

// globEscape quotes the characters SCAN MATCH reads as a pattern.
func globEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (b *redisBackend) SessionConnect(id, user, ip, service string) (bool, error) {
	return b.SessionConnectLimits(id, user, ip, service, UserLimits{})
}

func (b *redisBackend) SessionConnectLimits(id, user, ip, service string, l UserLimits) (bool, error) {
	ctx, cancel := b.op()
	defer cancel()
	res, err := connectScript.Run(ctx, b.rdb,
		[]string{b.cntKey(service, user, ip), b.sessKey(id), b.userKey(user), b.userCntKey(service, user)},
		l.userIP(b.limits.For(service)), b.sessionTTL.Milliseconds(), user, ip, service, strconv.FormatInt(time.Now().UTC().Unix(), 10), id,
		l.user(),
	).Int()
	if err != nil {
		return false, redisErr("connect", err) // bounded backend error → caller applies WardenFailOpen
	}
	return res == 1, nil
}

func (b *redisBackend) SessionDisconnect(id, user, ip string) {
	ctx, cancel := b.op()
	defer cancel()
	if err := disconnectScript.Run(ctx, b.rdb, []string{b.sessKey(id), b.userKey(user)}, id, b.keyPrefix+cntPrefix, b.keyPrefix+userCntPrefix).Err(); err != nil {
		redisErrors.WithLabelValues("disconnect").Inc()
	}
}

func (b *redisBackend) SessionTTL() time.Duration { return b.sessionTTL }

func (b *redisBackend) SessionTouch(id string) bool {
	ctx, cancel := b.op()
	defer cancel()
	res, err := touchScript.Run(ctx, b.rdb, []string{b.sessKey(id)}, b.sessionTTL.Milliseconds(), id, b.keyPrefix).Int()
	if err != nil {
		redisErrors.WithLabelValues("touch").Inc()
		return false
	}
	return res == 1
}

func (b *redisBackend) SessionSetFolder(id, folder string) bool {
	return b.setField(id, "folder", folder)
}
func (b *redisBackend) SessionSetBackend(id, backend string) bool {
	return b.setField(id, "backend", backend)
}

func (b *redisBackend) setField(id, field, value string) bool {
	ctx, cancel := b.op()
	defer cancel()
	res, err := setFieldScript.Run(ctx, b.rdb, []string{b.sessKey(id)}, field, value).Int()
	return err == nil && res == 1
}

func (b *redisBackend) SessionList() []*SessionInfo {
	out := []*SessionInfo{}
	_ = b.scan("sess:*", func(key string) error {
		var h map[string]string
		err := b.call(func(ctx context.Context) (err error) {
			h, err = b.rdb.HGetAll(ctx, key).Result()
			return err
		})
		if err != nil || len(h) == 0 {
			return nil // raced with an expiry/DEL
		}
		out = append(out, &SessionInfo{
			ID:          strings.TrimPrefix(key, b.keyPrefix+"sess:"),
			User:        h["user"],
			IP:          h["ip"],
			Service:     h["service"],
			Folder:      h["folder"],
			Backend:     h["backend"],
			ConnectedAt: unixToTime(h["connected_at"]),
		})
		return nil
	})
	return out
}

// SessionLookupCount reads the user's index, never the whole keyspace (#2149).
func (b *redisBackend) SessionLookupCount(user, service string) int {
	ctx, cancel := b.op()
	defer cancel()
	n, err := countScript.Run(ctx, b.rdb, []string{b.userKey(user)}, strings.ToLower(service)).Int()
	if err != nil {
		redisErrors.WithLabelValues("lookup").Inc()
		return 0
	}
	return n
}

func (b *redisBackend) SessionCount() int { return len(b.SessionList()) }

// Maintain reconciles leaked connection counters (#908): sessions of a crashed
// login pod expire by TTL but their INCR was never matched by a DECR, so a
// counter can drift high. Each counter is taken down to its live sessions by
// reconcileScript, which counts and decrements in one step (#2817). Penalties
// expire by TTL, so there is nothing to sweep for them.
func (b *redisBackend) Maintain(time.Time) {
	// The cnt: counters from before #2457 have no TTL and nothing reads them.
	_ = b.scan("cnt:*", func(key string) error {
		if err := b.call(func(ctx context.Context) error { return b.rdb.Del(ctx, key).Err() }); err != nil {
			redisErrors.WithLabelValues("reconcile").Inc()
		}
		return nil
	})

	b.reconcile(cntPrefix, true)
	b.reconcile(userCntPrefix, false)
}

// reconcile takes every counter under prefix down to its live sessions;
// perIP says the counter is one address's (protocol/user@ip), not the user's
// from every address (protocol/user).
func (b *redisBackend) reconcile(prefix string, perIP bool) {
	_ = b.scan(prefix+"*", func(key string) error {
		_, _ = b.reconcileKey(key, prefix, perIP, "")
		return nil
	})
}

// reconcileKey takes one counter key down to its live sessions. With only set,
// a key that is not that user's is left alone.
func (b *redisBackend) reconcileKey(key, prefix string, perIP bool, only string) (int, error) {
	id := strings.TrimPrefix(key, b.keyPrefix+prefix)
	service, user := splitCounterID(id)
	ip := ""
	if perIP {
		at := strings.LastIndexByte(user, '@')
		if at < 0 {
			return 0, nil
		}
		user, ip = user[:at], user[at+1:]
	}
	if only != "" && user != only {
		return 0, nil
	}
	var leak int
	err := b.call(func(ctx context.Context) (err error) {
		leak, err = reconcileScript.Run(ctx, b.rdb, []string{key, b.userKey(user)}, service, ip, b.keyPrefix+"sess:").Int()
		return err
	})
	if err != nil {
		return 0, redisErr("reconcile", fmt.Errorf("warden/redis: reconcile %s: %w", id, err))
	}
	if leak > 0 {
		reconcileAdjustments.Inc()
		slog.Info("warden: reconciled counter leak", "pod", podID, "key", id, "leak", leak)
	}
	return leak, nil
}

// Emit PUBLISHes payload on the prefixed channel. Bounded by redis_op_timeout so a
// down Redis fails fast rather than stalling the publisher.
func (b *redisBackend) Emit(channel, payload string) error {
	ctx, cancel := b.op()
	defer cancel()
	if err := b.rdb.Publish(ctx, b.chanKey(channel), payload).Err(); err != nil {
		return redisErr("publish", fmt.Errorf("warden/redis: publish %s: %w", channel, err))
	}
	return nil
}

// Subscribe relays go-redis PubSub.Channel for the prefixed channel. Channel()
// owns reconnection: on a dropped Redis connection it redials and re-subscribes
// transparently, so a Redis blip does not permanently deafen the subscriber
// (#908 PR3 requirement - the mirror of #946 on the subscribe side). The relay
// goroutine ends, closing out and the PubSub, only when ctx is cancelled.
func (b *redisBackend) Subscribe(ctx context.Context, channel string) (<-chan string, error) {
	ps := b.rdb.Subscribe(ctx, b.chanKey(channel))
	// Confirm the subscription is established so a dead Redis surfaces here
	// rather than as silent non-delivery later.
	rctx, cancel := context.WithTimeout(ctx, b.opTimeout)
	defer cancel()
	if _, err := ps.Receive(rctx); err != nil {
		_ = ps.Close()
		return nil, redisErr("subscribe", fmt.Errorf("warden/redis: subscribe %s: %w", channel, err))
	}
	out := make(chan string, b.outbox)
	go func() {
		defer close(out)
		defer func() { _ = ps.Close() }()
		rc := ps.Channel()
		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-rc:
				if !ok {
					return
				}
				select {
				case out <- msg.Payload:
				default:
					// Slow consumer - drop (best-effort, matches memory).
				}
			}
		}
	}()
	return out, nil
}

// liveTally returns the live session count per counter, protocol and user@IP,
// and per user of a protocol from every IP, scanned from the session hashes.
// Shared by Maintain (reconcile) and Dump so both see the same view.
func (b *redisBackend) liveTally() (perIP, perUser map[string]int) {
	live, users := map[string]int{}, map[string]int{}
	_ = b.scan("sess:*", func(key string) error {
		var h []any
		err := b.call(func(ctx context.Context) (err error) {
			h, err = b.rdb.HMGet(ctx, key, "user", "ip", "service").Result()
			return err
		})
		if err != nil || len(h) != 3 {
			return nil
		}
		u, ok0 := h[0].(string)
		ipv, ok1 := h[1].(string)
		if !ok0 || !ok1 {
			return nil // missing/expired field, or a non-string value
		}
		svc, _ := h[2].(string)
		live[counterID(svc, u+"@"+ipv)]++
		users[counterID(svc, u)]++
		return nil
	})
	return live, users
}

func (b *redisBackend) Dump() (*StateDump, error) {
	live, _ := b.liveTally()
	seen := map[string]bool{}
	counters := []CounterStat{}
	_ = b.scan(cntPrefix+"*", func(key string) error {
		id := strings.TrimPrefix(key, b.keyPrefix+cntPrefix)
		var cur int
		err := b.call(func(ctx context.Context) (err error) {
			cur, err = b.rdb.Get(ctx, key).Int()
			return err
		})
		if err != nil {
			return nil // raced with an expiry/DEL
		}
		seen[id] = true
		svc, userip := splitCounterID(id)
		counters = append(counters, CounterStat{Service: svc, UserIP: userip, Counter: cur, Live: live[id]})
		return nil
	})
	// A counter with live sessions but no counter (under-count) is also drift
	// worth showing.
	for id, n := range live {
		if !seen[id] {
			svc, userip := splitCounterID(id)
			counters = append(counters, CounterStat{Service: svc, UserIP: userip, Counter: 0, Live: n})
		}
	}

	penalties := []PenaltyStat{}
	_ = b.scan("penalty:*", func(key string) error {
		ip := strings.TrimPrefix(key, b.keyPrefix+"penalty:")
		var cnt int
		err := b.call(func(ctx context.Context) (err error) {
			cnt, err = b.rdb.Get(ctx, key).Int()
			return err
		})
		if err != nil {
			return nil
		}
		ttl := -1
		var d time.Duration
		if err := b.call(func(ctx context.Context) (err error) {
			d, err = b.rdb.PTTL(ctx, key).Result()
			return err
		}); err == nil && d > 0 {
			ttl = int(d.Seconds())
		}
		penalties = append(penalties, PenaltyStat{IP: ip, Count: cnt, TTLSecs: ttl})
		return nil
	})
	return &StateDump{Counters: counters, Penalties: penalties}, nil
}

func (b *redisBackend) Close() error { return b.rdb.Close() }

// WithStateBackend overrides the default in-memory state store (#908). Used to
// inject the Redis backend in k8s and a stub in tests.
func WithStateBackend(sb StateBackend) ServerOption {
	return func(s *Server) { s.state = sb }
}
