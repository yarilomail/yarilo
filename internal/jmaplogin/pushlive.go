package jmaplogin

import (
	"io"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// pings decides which of the backend's EventSource pings reach the client.
// The proxy asks the backend for a ping at push_backend_ping, or at the
// client's own when that is shorter, so a silent backend leg shows; the client
// gets pings only as it asked for them (RFC 8620 §7.3).
type pings struct {
	client time.Duration // the client's ping; 0 asked for none
	ask    time.Duration // what the backend is asked for
	last   time.Time     // the last event written to the client
}

func newPings(r *url.URL, backendPing time.Duration) *pings {
	n, _ := strconv.Atoi(r.Query().Get("ping"))
	p := &pings{ask: backendPing, last: time.Now()}
	if n > 0 {
		p.client = time.Duration(n) * time.Second
		p.ask = min(p.client, backendPing)
	}
	return p
}

// query is the client's query with the ping the backend is asked for.
func (p *pings) query(u *url.URL) string {
	q := u.Query()
	q.Set("ping", strconv.Itoa(int(p.ask/time.Second)))
	return u.EscapedPath() + "?" + q.Encode()
}

// pass says whether a backend ping goes to the client: the one closest to the
// client's interval since its last event. Half a tick of slack keeps a tick
// that lands a little late on a multiple from passing a tick early.
func (p *pings) pass(now time.Time) bool {
	switch {
	case p.client == 0:
		return false
	case p.client == p.ask:
		return true
	}
	return now.Sub(p.last) >= p.client-p.ask/2
}

// pingEvent is a ping as the client asked for it.
func (p *pings) pingEvent() string {
	return "event: ping\ndata: {\"interval\":" + strconv.Itoa(int(p.client/time.Second)) + "}\n\n"
}

// silentBody closes the backend's body when nothing arrives on it for silence,
// so a leg whose pod vanished without a close ends and is reopened.
type silentBody struct {
	rc      io.ReadCloser
	silence time.Duration
	timer   *time.Timer
	once    sync.Once
	silent  atomic.Bool
}

func newSilentBody(rc io.ReadCloser, silence time.Duration) *silentBody {
	b := &silentBody{rc: rc, silence: silence}
	b.timer = time.AfterFunc(silence, func() {
		b.silent.Store(true)
		_ = b.rc.Close()
	})
	return b
}

func (b *silentBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.timer.Reset(b.silence)
	}
	return n, err
}

func (b *silentBody) Close() error {
	b.timer.Stop()
	var err error
	b.once.Do(func() { err = b.rc.Close() })
	return err
}
