package director

import (
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DomainEntry records which backend serves a domain, under the same total
// order user assignments use: higher seq wins, a tie goes to the lower id.
type DomainEntry struct {
	Domain    string
	Host      string // "ip:port"
	ExpiresAt time.Time
	AssignSeq uint64
	AssignBy  string
	// spreadAt is when the ring last heard this placement from anyone: set by
	// a local placement, a merge and a re-spread. A director re-spreads a
	// placement in use once it is half an expiry old, so every peer keeps it
	// while any director sees the domain used (#2822).
	spreadAt time.Time
}

func (e *DomainEntry) newer(o *DomainEntry) bool {
	if e.AssignSeq != o.AssignSeq {
		return e.AssignSeq > o.AssignSeq
	}
	return e.AssignBy < o.AssignBy
}

// DomainDir maps a domain to a backend (#1931, #1943); a placement credits its
// load at once, as the reference does, so a login burst does not pile on one.
type DomainDir struct {
	mu      sync.RWMutex
	byName  map[string]*DomainEntry
	pending map[string]int // backend ip -> placements not yet seen as sessions
	expire  time.Duration
	self    string
	clock   atomic.Uint64
}

// NewDomainDir creates the directory with the per-entry TTL and this
// director's id, stamped on local placements.
func NewDomainDir(expire time.Duration, self string) *DomainDir {
	return &DomainDir{
		byName:  make(map[string]*DomainEntry),
		pending: make(map[string]int),
		expire:  expire,
		self:    self,
	}
}

// DomainOf is the key: everything after the last "@", lowercased. A username
// with no domain answers "", which is never placed by domain.
func DomainOf(username string) string {
	at := strings.LastIndex(username, "@")
	if at < 0 || at == len(username)-1 {
		return ""
	}
	return strings.ToLower(username[at+1:])
}

func (d *DomainDir) tick() uint64 { return d.clock.Add(1) }

func (d *DomainDir) observe(seq uint64) {
	for {
		cur := d.clock.Load()
		if seq < cur || d.clock.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// Get returns the live entry for a domain, or nil when there is none or it has
// expired. An expired entry is dropped and its credit released.
func (d *DomainDir) Get(domain string) *DomainEntry {
	domain = strings.ToLower(domain)
	d.mu.Lock()
	defer d.mu.Unlock()
	e := d.byName[domain]
	if e == nil {
		return nil
	}
	if time.Now().After(e.ExpiresAt) {
		d.dropLocked(domain, e, "expired")
		return nil
	}
	return e
}

// Set records a local placement and credits its backend. Returns the stamp the
// caller propagates.
func (d *DomainDir) Set(domain, host string) (seq uint64, by string) {
	domain = strings.ToLower(domain)
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur := d.byName[domain]; cur != nil {
		d.releaseLocked(cur.Host)
	}
	now := time.Now()
	e := &DomainEntry{
		Domain:    domain,
		Host:      host,
		ExpiresAt: now.Add(d.expire),
		AssignSeq: d.tick(),
		AssignBy:  d.self,
		spreadAt:  now,
	}
	d.byName[domain] = e
	d.creditLocked(host)
	slog.Debug("director: domain placed", "domain", domain, "backend", host, "seq", e.AssignSeq)
	return e.AssignSeq, e.AssignBy
}

// Merge applies a placement that arrived from a peer, under the same order.
// Returns the previous host when the merge moved the domain, so the caller
// kicks the sessions it left behind.
//
// The same placement again (a re-spread) extends the entry's life. An expired
// entry is gone, so it neither blocks the placement that arrives nor moves it.
// from is the peer the line came from, for the log.
func (d *DomainDir) Merge(domain, host string, seq uint64, by, from string) (movedFrom string) {
	d.observe(seq)
	domain = strings.ToLower(domain)
	now := time.Now()
	incoming := &DomainEntry{
		Domain:    domain,
		Host:      host,
		ExpiresAt: now.Add(d.expire),
		AssignSeq: seq,
		AssignBy:  by,
		spreadAt:  now,
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	cur := d.byName[domain]
	if cur != nil && now.After(cur.ExpiresAt) {
		d.dropLocked(domain, cur, "expired")
		cur = nil
	}
	if cur != nil && cur.AssignSeq == seq && cur.AssignBy == by {
		cur.ExpiresAt, cur.spreadAt = incoming.ExpiresAt, now
		slog.Debug("director: domain placement renewed by a peer", "domain", domain, "backend", host, "peer", from)
		return ""
	}
	if cur != nil && !incoming.newer(cur) {
		slog.Debug("director: domain placement from a peer is older, kept ours", "domain", domain,
			"backend", host, "ours", cur.Host, "peer", from)
		return ""
	}
	slog.Debug("director: domain placement taken from a peer", "domain", domain, "backend", host, "seq", seq, "peer", from)
	old := ""
	if cur != nil {
		d.releaseLocked(cur.Host)
		if cur.Host != host {
			old = cur.Host
		}
	}
	d.byName[domain] = incoming
	d.creditLocked(host)
	return old
}

// MergeSnapshot applies a placement from a peer's snapshot, under the order of
// Merge, for what is left of its life there. The placement we hold already is
// not renewed: a seed poll brings it every few seconds, and a domain nobody
// uses must still be forgotten (#3138). It returns the host the domain left.
func (d *DomainDir) MergeSnapshot(domain, host string, seq uint64, by string, left time.Duration) (movedFrom string) {
	d.observe(seq)
	if left <= 0 {
		return ""
	}
	domain = strings.ToLower(domain)
	// No spreadAt: the first use here spreads it again, since the peers may have
	// heard it last almost one expiry ago.
	incoming := &DomainEntry{Domain: domain, Host: host, AssignSeq: seq, AssignBy: by,
		ExpiresAt: time.Now().Add(min(left, d.expire))}
	d.mu.Lock()
	defer d.mu.Unlock()
	cur := d.byName[domain]
	if cur != nil && time.Now().After(cur.ExpiresAt) {
		d.dropLocked(domain, cur, "expired")
		cur = nil
	}
	if cur != nil {
		if !incoming.newer(cur) {
			return ""
		}
		d.releaseLocked(cur.Host)
		if cur.Host != host {
			movedFrom = cur.Host
		}
	}
	d.byName[domain] = incoming
	d.creditLocked(host)
	slog.Debug("director: domain placement taken from a snapshot", "domain", domain, "backend", host, "seq", seq)
	return movedFrom
}

// Touch extends a domain's life without changing where it sits: a domain with
// traffic is not forgotten, so affinity outlives the gap between two logins.
func (d *DomainDir) Touch(domain string) bool {
	domain = strings.ToLower(domain)
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.byName[domain]
	if !ok {
		return false
	}
	e.ExpiresAt = time.Now().Add(d.expire)
	return true
}

// Claim is the outcome of DomainDir.Claim.
type Claim int

const (
	// ClaimKept: the domain was placed on host and is extended there.
	ClaimKept Claim = iota
	// ClaimPlaced: nobody held the domain, and it is now placed on host.
	ClaimPlaced
	// ClaimElsewhere: the domain is placed live on another host and stays.
	ClaimElsewhere
)

// Claim keeps the domain on host or places it there when nobody holds it, in
// one step under the directory's lock: a login can never put a domain back on
// a host it was moved off between the login's check and its write (#2822).
// A placement on another host is left alone. respread reports a kept
// placement the ring last heard half an expiry ago or more; seq and by stamp
// the placement to spread.
func (d *DomainDir) Claim(domain, host string) (c Claim, seq uint64, by string, respread bool) {
	domain = strings.ToLower(domain)
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	cur := d.byName[domain]
	if cur != nil && now.After(cur.ExpiresAt) {
		d.dropLocked(domain, cur, "expired")
		cur = nil
	}
	switch {
	case cur == nil:
		e := &DomainEntry{Domain: domain, Host: host, ExpiresAt: now.Add(d.expire),
			AssignSeq: d.tick(), AssignBy: d.self, spreadAt: now}
		d.byName[domain] = e
		d.creditLocked(host)
		slog.Debug("director: domain placed", "domain", domain, "backend", host, "seq", e.AssignSeq)
		return ClaimPlaced, e.AssignSeq, e.AssignBy, false
	case cur.Host != host:
		return ClaimElsewhere, 0, "", false
	}
	cur.ExpiresAt = now.Add(d.expire)
	if now.Sub(cur.spreadAt) >= d.expire/2 {
		cur.spreadAt = now
		respread = true
	}
	return ClaimKept, cur.AssignSeq, cur.AssignBy, respread
}

// List is every live placement, sorted by domain.
func (d *DomainDir) List() []DomainEntry {
	d.mu.RLock()
	defer d.mu.RUnlock()
	now := time.Now()
	out := make([]DomainEntry, 0, len(d.byName))
	for _, e := range d.byName {
		if now.Before(e.ExpiresAt) {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Domain < out[j].Domain })
	return out
}

// Delete forgets a domain and releases its credit.
func (d *DomainDir) Delete(domain string) {
	domain = strings.ToLower(domain)
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.byName[domain]; e != nil {
		d.dropLocked(domain, e, "its backend left")
	}
}

// DeleteByBackend forgets every domain placed on one backend IP, with the
// credit that backend held, and returns how many.
func (d *DomainDir) DeleteByBackend(ip string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for name, e := range d.byName {
		if hostIP(e.Host) == ip {
			d.dropLocked(name, e, "its backend was removed")
			n++
		}
	}
	delete(d.pending, ip)
	return n
}

// Seen releases the credit a placement took: the domain's traffic is now in
// the session counts, so counting it twice would send the next domain away
// from a backend that is not in fact busier.
func (d *DomainDir) Seen(domain string) {
	domain = strings.ToLower(domain)
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.byName[domain]; e != nil {
		d.releaseLocked(e.Host)
	}
}

// Pending is the load credited to a backend by placements whose sessions have
// not arrived yet, keyed by IP.
func (d *DomainDir) Pending(ip string) int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.pending[ip]
}

// Domains lists the live domains on one backend IP.
func (d *DomainDir) Domains(ip string) []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var out []string
	now := time.Now()
	for name, e := range d.byName {
		if now.After(e.ExpiresAt) {
			continue
		}
		if hostIP(e.Host) == ip {
			out = append(out, name)
		}
	}
	return out
}

func (d *DomainDir) creditLocked(host string) { d.pending[hostIP(host)]++ }

func (d *DomainDir) releaseLocked(host string) {
	ip := hostIP(host)
	if d.pending[ip] > 0 {
		d.pending[ip]--
	}
}

func (d *DomainDir) dropLocked(domain string, e *DomainEntry, why string) {
	d.releaseLocked(e.Host)
	delete(d.byName, domain)
	slog.Debug("director: domain placement dropped", "domain", domain, "backend", e.Host, "why", why)
}

// hostIP is the address half of "ip:port"; the session counts are keyed by it.
func hostIP(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}
