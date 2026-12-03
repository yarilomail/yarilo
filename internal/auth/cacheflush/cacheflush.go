// Package cacheflush carries an auth cache flush to every yarilo-auth replica
// (#2789). The cached data stays in each process; only the invalidation is
// shared, through the Redis the token store already uses.
//
// A flush is an entry in a Redis stream, so a replica that was not connected
// when it was sent reads it on reconnect. A replica whose reader cannot read
// the stream does not answer from its cache: it is marked stale and every
// lookup goes to the databases until it has caught up. When what it missed has
// been trimmed from the stream, it clears its whole cache.
package cacheflush

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/redis/go-redis/v9"
)

// Cache is the part of protocol.Cache a flush acts on.
type Cache interface {
	Clear() uint32
	ClearByUserMask(masks []string) uint32
	SetStale(stale bool)
}

const (
	// streamLen caps the stream by count; entries older than the cache's
	// TTL are trimmed too, since they have nothing left to remove.
	streamLen = 1000
	// heartbeat refreshes a replica's presence; presenceTTL lets a gone one
	// drop out of the count.
	heartbeat   = 10 * time.Second
	presenceTTL = 30 * time.Second
	// ackTTL keeps a flush's acknowledgements long enough to be counted.
	ackTTL = time.Minute
	// readBlock bounds one blocking read, so a stopped reader is noticed.
	readBlock = 5 * time.Second
	// readCount is one read's batch; a full batch means more may follow.
	readCount = 100
	// retryAfter spaces the reader's attempts while Redis does not answer.
	retryAfter = time.Second
)

var (
	metricApplied = promauto.NewCounter(prometheus.CounterOpts{
		Name: "yarilo_auth_cache_flush_applied_total",
		Help: "Cache flushes this replica applied, its own and those read from other replicas.",
	})
	metricStale = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "yarilo_auth_cache_flush_reader_total",
		Help: "The flush reader's state changes: stale when it lost the stream, caught_up when it read what it missed, cleared when what it missed was trimmed.",
	}, []string{"event"})
)

// Channel is one replica's end of the shared flush stream.
type Channel struct {
	rdb    redis.UniversalClient
	stream string
	prefix string
	pod    string
	cache  Cache
	ttl    time.Duration
	// wait bounds how long a flush waits for the other replicas.
	wait time.Duration
	// block bounds one blocking read of the stream.
	block time.Duration
	// last is the id of the last flush this replica applied; empty before
	// its first read. Kept across a restarted reader so it resumes.
	lastMu sync.Mutex
	last   string
}

func (c *Channel) position() string {
	c.lastMu.Lock()
	defer c.lastMu.Unlock()
	return c.last
}

func (c *Channel) setPosition(id string) {
	c.lastMu.Lock()
	c.last = id
	c.lastMu.Unlock()
}

// New returns the channel of replica pod on rdb, under prefix (the token
// store's key prefix, so installations sharing a Redis stay apart). ttl is the
// cache's longest lifetime.
func New(rdb redis.UniversalClient, prefix, pod string, cache Cache, ttl time.Duration) *Channel {
	return &Channel{
		rdb: rdb, prefix: prefix, pod: pod, cache: cache, ttl: ttl,
		stream: prefix + "cache-flush",
		wait:   2 * time.Second,
		block:  readBlock,
	}
}

// replicasKey is one sorted set of the replicas, scored by their last
// heartbeat: counting them reads one key, never a scan of a Redis that holds
// a token per login and per recipient.
func (c *Channel) replicasKey() string     { return c.prefix + "auth-replicas" }
func (c *Channel) ackKey(id string) string { return c.prefix + "cache-flush-ack:" + id }

// Broadcast sends a flush of masks (none: everything) that this replica has
// already applied, removing removed entries, and waits for the others. It
// returns how many replicas applied it, this one included, and how many are
// known.
func (c *Channel) Broadcast(ctx context.Context, masks []string, removed uint32) (applied, known int, err error) {
	known, err = c.known(ctx)
	if err != nil {
		return 1, 0, err
	}
	args := &redis.XAddArgs{
		Stream: c.stream,
		MaxLen: streamLen,
		Approx: true,
		Values: map[string]any{"origin": c.pod, "masks": strings.Join(masks, "\t")},
	}
	id, err := c.rdb.XAdd(ctx, args).Result()
	if err != nil {
		return 1, known, fmt.Errorf("cacheflush: send: %w", err)
	}
	if c.ttl > 0 {
		minID := fmt.Sprintf("%d-0", time.Now().Add(-c.ttl).UnixMilli())
		c.rdb.XTrimMinIDApprox(ctx, c.stream, minID, 0)
	}
	if err := c.ack(ctx, id, removed); err != nil {
		return 1, known, err
	}
	deadline := time.Now().Add(c.wait)
	for {
		n, err := c.rdb.HLen(ctx, c.ackKey(id)).Result()
		if err != nil {
			return 1, known, fmt.Errorf("cacheflush: count: %w", err)
		}
		if int(n) >= known || time.Now().After(deadline) {
			return int(n), known, nil
		}
		select {
		case <-ctx.Done():
			return int(n), known, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (c *Channel) ack(ctx context.Context, id string, removed uint32) error {
	key := c.ackKey(id)
	_, err := c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HSet(ctx, key, c.pod, removed)
		p.Expire(ctx, key, ackTTL)
		return nil
	})
	if err != nil {
		return fmt.Errorf("cacheflush: acknowledge: %w", err)
	}
	return nil
}

// known counts the replicas whose last heartbeat is within presenceTTL.
func (c *Channel) known(ctx context.Context) (int, error) {
	since := time.Now().Add(-presenceTTL).Unix()
	n, err := c.rdb.ZCount(ctx, c.replicasKey(), strconv.FormatInt(since, 10), "+inf").Result()
	if err != nil {
		return 0, fmt.Errorf("cacheflush: count replicas: %w", err)
	}
	return max(int(n), 1), nil
}

// Run keeps this replica's presence and reads the stream until ctx ends.
func (c *Channel) Run(ctx context.Context) {
	go c.beat(ctx)
	c.read(ctx)
}

func (c *Channel) beat(ctx context.Context) {
	t := time.NewTicker(heartbeat)
	defer t.Stop()
	for {
		now := time.Now().Unix()
		c.rdb.ZAdd(ctx, c.replicasKey(), redis.Z{Score: float64(now), Member: c.pod})
		// Replicas gone without saying so drop out of the set.
		c.rdb.ZRemRangeByScore(ctx, c.replicasKey(), "-inf", strconv.FormatInt(now-int64(presenceTTL/time.Second), 10))
		select {
		case <-ctx.Done():
			c.rdb.ZRem(context.Background(), c.replicasKey(), c.pod)
			return
		case <-t.C:
		}
	}
}

// read applies every flush in the stream after the last one applied. It
// starts at the stream's end: a fresh cache has nothing a past flush removes.
func (c *Channel) read(ctx context.Context) {
	stale := false
	setStale := func(s bool, event string) {
		if s == stale {
			return
		}
		stale = s
		c.cache.SetStale(s)
		metricStale.WithLabelValues(event).Inc()
		slog.Debug("auth: cache flush reader", "event", event, "pod", c.pod)
	}
	if c.position() != "" {
		// A restarted reader may have missed flushes: answer nothing from
		// the cache until it has read them.
		setStale(true, "stale")
	}
	for ctx.Err() == nil {
		if c.position() == "" {
			id, err := c.tail(ctx)
			if err != nil {
				setStale(true, "stale")
				c.pause(ctx)
				continue
			}
			c.setPosition(id)
		}
		if stale {
			trimmed, err := c.trimmedPast(ctx, c.position())
			if err != nil {
				c.pause(ctx)
				continue
			}
			if trimmed {
				c.cache.Clear()
				metricStale.WithLabelValues("cleared").Inc()
				slog.Debug("auth: cache flush reader missed trimmed flushes; cache cleared", "pod", c.pod)
				id, err := c.tail(ctx)
				if err != nil {
					c.pause(ctx)
					continue
				}
				c.setPosition(id)
			}
		}
		// While stale, read what is there without waiting, so the mark lifts
		// as soon as it has caught up.
		block := c.block
		if stale {
			block = -1
		}
		res, err := c.rdb.XRead(ctx, &redis.XReadArgs{Streams: []string{c.stream, c.position()}, Block: block, Count: readCount}).Result()
		if errors.Is(err, redis.Nil) {
			setStale(false, "caught_up")
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			setStale(true, "stale")
			c.pause(ctx)
			continue
		}
		read := 0
		for _, s := range res {
			for _, m := range s.Messages {
				c.apply(ctx, m)
				c.setPosition(m.ID)
				read++
			}
		}
		if read < readCount {
			setStale(false, "caught_up")
		}
	}
}

// tail is the id of the stream's last entry. An empty stream gets a marker
// that flushes nothing, so a position is always an entry and a trim past it
// can be seen.
func (c *Channel) tail(ctx context.Context) (string, error) {
	msgs, err := c.rdb.XRevRangeN(ctx, c.stream, "+", "-", 1).Result()
	if err != nil {
		return "", err
	}
	if len(msgs) > 0 {
		return msgs[0].ID, nil
	}
	return c.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: c.stream, MaxLen: streamLen, Approx: true,
		Values: map[string]any{"origin": c.pod, "marker": "1"},
	}).Result()
}

// trimmedPast reports whether entries after last may have been trimmed: the
// stream's first entry is newer than last, and last is not the empty start.
func (c *Channel) trimmedPast(ctx context.Context, last string) (bool, error) {
	msgs, err := c.rdb.XRangeN(ctx, c.stream, "-", "+", 1).Result()
	if err != nil {
		return false, err
	}
	if len(msgs) == 0 {
		return false, nil
	}
	return idLess(last, msgs[0].ID) && !idNext(last, msgs[0].ID), nil
}

func (c *Channel) apply(ctx context.Context, m redis.XMessage) {
	if origin, _ := m.Values["origin"].(string); origin == c.pod {
		return // applied and acknowledged when it was sent
	}
	if _, marker := m.Values["marker"]; marker {
		return
	}
	var masks []string
	if s, _ := m.Values["masks"].(string); s != "" {
		masks = strings.Split(s, "\t")
	}
	var n uint32
	if len(masks) == 0 {
		n = c.cache.Clear()
	} else {
		n = c.cache.ClearByUserMask(masks)
	}
	metricApplied.Inc()
	if err := c.ack(ctx, m.ID, n); err != nil {
		slog.Debug("auth: cache flush not acknowledged", "pod", c.pod, "err", err)
	}
}

func (c *Channel) pause(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(retryAfter):
	}
}

// idLess compares two stream ids, ms-seq.
func idLess(a, b string) bool {
	am, as := splitID(a)
	bm, bs := splitID(b)
	return am < bm || am == bm && as < bs
}

// idNext reports whether b may directly follow a: no entry can lie between
// them, so nothing was trimmed. Only the same millisecond with the next
// sequence number is certain.
func idNext(a, b string) bool {
	am, as := splitID(a)
	bm, bs := splitID(b)
	return am == bm && bs == as+1
}

func splitID(id string) (ms, seq uint64) {
	m, s, _ := strings.Cut(id, "-")
	fmt.Sscan(m, &ms)  //nolint:errcheck // a malformed id compares as zero
	fmt.Sscan(s, &seq) //nolint:errcheck
	return ms, seq
}
