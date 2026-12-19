package protocol

import (
	"errors"
	"fmt"
	"net"
	"os"
)

// CacheStatus is the auth cache's counters and fill: positive entries are a
// login's or a user lookup's answer, negative ones a refusal or an unknown user.
type CacheStatus struct {
	// EntriesShared is a cache whose entries live in redis, shared by every
	// auth pod: no pod counts them, so the entry and size fields are empty.
	EntriesShared bool

	Hits, Misses           uint64
	PosEntries, NegEntries int64
	PosSize, NegSize       int64
	UsedSize, MaxSize      int64
}

// Status reads the counters and the fill; reset zeroes the hit and miss
// counters afterwards and leaves every entry where it is.
func (c *Cache) Status(reset bool) (CacheStatus, error) {
	if c == nil {
		return CacheStatus{}, errors.New("no cache configured")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := CacheStatus{Hits: c.hits, Misses: c.misses}
	if reset {
		defer func() { c.hits, c.misses = 0, 0 }()
	}
	if c.rds != nil {
		st.EntriesShared = true
		return st, nil
	}
	st.UsedSize, st.MaxSize = c.curSize, c.maxSize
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
// `OK <id> pod=… hits=… misses=… pos_entries=… neg_entries=… pos_size=…
// neg_size=… used_size=… max_size=…`, or for a shared redis cache
// `OK <id> pod=… hits=… misses=… entries_shared=y`; reset zeroes the counters
// after reading them.
func (s *MasterServer) handleCacheStatus(conn net.Conn, fields []string) {
	id := parseID(fields)
	reset := len(fields) > 2 && fields[2] == "reset"
	st, err := s.cache.Status(reset)
	if err != nil {
		fmt.Fprintf(conn, "FAIL\t%s\treason=%s\n", id, escapeReason(err.Error()))
		return
	}
	pod, _ := os.Hostname()
	if st.EntriesShared {
		fmt.Fprintf(conn, "OK\t%s\tpod=%s\thits=%d\tmisses=%d\tentries_shared=y\n", id, escapeValue(pod), st.Hits, st.Misses)
		return
	}
	fmt.Fprintf(conn, "OK\t%s\tpod=%s\thits=%d\tmisses=%d\tpos_entries=%d\tneg_entries=%d\tpos_size=%d\tneg_size=%d\tused_size=%d\tmax_size=%d\n",
		id, escapeValue(pod), st.Hits, st.Misses, st.PosEntries, st.NegEntries, st.PosSize, st.NegSize, st.UsedSize, st.MaxSize)
}
