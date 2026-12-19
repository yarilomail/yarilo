package protocol

import (
	"errors"
	"fmt"
	"net"
)

// CacheStatus is the auth cache's counters and fill: positive entries are a
// login's or a user lookup's answer, negative ones a refusal or an unknown user.
type CacheStatus struct {
	Hits, Misses           uint64
	PosEntries, NegEntries int64
	PosSize, NegSize       int64
	UsedSize, MaxSize      int64
}

// errCacheStatusRedis is the answer of the redis driver: its entries live in
// redis, shared by every auth pod, and no pod keeps counters for them.
var errCacheStatusRedis = errors.New("the redis cache keeps no status; read yarilo_auth_cache_lookups_total")

// Status reads the counters and the fill; reset zeroes the hit and miss
// counters afterwards and leaves every entry where it is.
func (c *Cache) Status(reset bool) (CacheStatus, error) {
	if c == nil {
		return CacheStatus{}, errors.New("no cache configured")
	}
	if c.rds != nil {
		return CacheStatus{}, errCacheStatusRedis
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := CacheStatus{Hits: c.hits, Misses: c.misses, UsedSize: c.curSize, MaxSize: c.maxSize}
	for key, el := range c.entries {
		e := el.Value.(*CacheEntry) //nolint:errcheck // map+LRU only ever hold *CacheEntry
		n := estimateEntrySize(key, e)
		if e.positive() {
			st.PosEntries++
			st.PosSize += n
		} else {
			st.NegEntries++
			st.NegSize += n
		}
	}
	if reset {
		c.hits, c.misses = 0, 0
	}
	return st, nil
}

// positive is a login that succeeded or a user the userdb knows.
func (e *CacheEntry) positive() bool {
	if e.userdb {
		return e.ui != nil
	}
	return e.Result == ResultOK
}

// handleCacheStatus answers `CACHE-STATUS <id> [reset]` with
// `OK <id> hits=… misses=… pos_entries=… neg_entries=… pos_size=… neg_size=…
// used_size=… max_size=…`; reset zeroes the counters after reading them.
func (s *MasterServer) handleCacheStatus(conn net.Conn, fields []string) {
	id := parseID(fields)
	reset := len(fields) > 2 && fields[2] == "reset"
	st, err := s.cache.Status(reset)
	if err != nil {
		fmt.Fprintf(conn, "FAIL\t%s\treason=%s\n", id, escapeReason(err.Error()))
		return
	}
	fmt.Fprintf(conn, "OK\t%s\thits=%d\tmisses=%d\tpos_entries=%d\tneg_entries=%d\tpos_size=%d\tneg_size=%d\tused_size=%d\tmax_size=%d\n",
		id, st.Hits, st.Misses, st.PosEntries, st.NegEntries, st.PosSize, st.NegSize, st.UsedSize, st.MaxSize)
}
