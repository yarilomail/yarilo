//go:build flatcurve

package ftsservice

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
)

// lastStatus keeps the last STATUS the search read, for the failure line.
type lastStatus struct {
	ftsproto.Client
	mu    sync.Mutex
	st    fts.Status
	err   error
	polls int
}

func (c *lastStatus) Status(user string, m fts.MailboxRef) (fts.Status, error) {
	st, err := c.Client.Status(user, m)
	c.mu.Lock()
	c.st, c.err, c.polls = st, err, c.polls+1
	c.mu.Unlock()
	return st, err
}

func (c *lastStatus) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("last poll of %d: job %s, progress %d, checkpoint %d, err %v", c.polls, c.st.Job, c.st.Progress, c.st.LastUID, c.err)
}

// writeGaps keeps the longest pause between two message writes of the pass.
type writeGaps struct {
	mu       sync.Mutex
	prev     time.Time
	prevUID  uint32
	gap      time.Duration
	from, to uint32
}

func (g *writeGaps) wrote(uid uint32) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if !g.prev.IsZero() && now.Sub(g.prev) > g.gap {
		g.gap, g.from, g.to = now.Sub(g.prev), g.prevUID, uid
	}
	g.prev, g.prevUID = now, uid
}

func (g *writeGaps) String() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return fmt.Sprintf("longest pause between two writes %v (uid %d to %d), last write uid %d %v ago", g.gap, g.from, g.to, g.prevUID, time.Since(g.prev))
}

// gaveUpReasons reads search_fts_gave_up_total for one protocol label.
func gaveUpReasons(t *testing.T, protocol string) map[string]float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() != "search_fts_gave_up_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			var proto, reason string
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "protocol":
					proto = l.GetValue()
				case "reason":
					reason = l.GetValue()
				}
			}
			if proto == protocol {
				out[reason] = m.GetCounter().GetValue()
			}
		}
	}
	return out
}

// A pass of 150 messages under fts_commit_limit 500 writes its checkpoint once,
// at its end, and runs longer than the stall time: its progress keeps the
// search waiting, and the search answers with every hit (#3092).
func TestAPassBetweenCommitsDoesNotMakeASearchGiveUp(t *testing.T) {
	svc, box, uidx := newTestService(t)
	var slow atomic.Bool
	started := make(chan struct{})
	var once sync.Once
	var gaps writeGaps
	svc.opts.CommitLimit = 500
	svc.opts.beforeIndexWrite = func(uid uint32) {
		if slow.Load() {
			once.Do(func() { close(started) })
			gaps.wrote(uid)
			time.Sleep(5 * time.Millisecond)
		}
	}
	for uid := uint32(1); uid <= 10; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("warm%d", uid))
	}
	if err := svc.Index(testUser, testMbox, 10, 0); err != nil {
		t.Fatal(err)
	}
	waitIndexedIn(t, svc, testMbox, 10)
	slow.Store(true)
	for uid := uint32(11); uid <= 160; uid++ {
		saveMessage(t, box, uidx, uid, fmt.Sprintf("needle%d", uid))
	}

	set := language.DefaultSettings()
	chain, err := language.NewMultiChain([]string{set.Language}, set.Filters, nil, set.TokenMaxLen, set.AddressMaxLen, 0)
	if err != nil {
		t.Fatal(err)
	}
	client := &lastStatus{Client: ftsproto.Embedded{Service: svc}}
	o := search.Options{Client: client, Chain: chain, Enabled: true, AddMissing: "priority",
		Protocol: "progress-e2e", Timeout: 20 * time.Second, FirstIndexGrace: 20 * time.Second,
		PollInterval: 10 * time.Millisecond, StallTimeout: 100 * time.Millisecond}
	f, err := uidx.OpenFolder(testMbox.Name, testMbox.UIDValidity)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := uidx.GetMessages(f.ID, nil)
	if err != nil || len(msgs) != 160 {
		t.Fatalf("messages: %d, %v", len(msgs), err)
	}
	// The search starts once the pass writes: what a pass does before its
	// first message is not what this row measures.
	if err := svc.Index(testUser, testMbox, 160, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass did not start")
	}
	began := time.Now()
	p, err := o.Plan(testUser, testMbox, &imaplib.SearchCriteria{Text: []string{"needle150"}}, msgs)
	if err != nil || p == nil {
		took := time.Since(began)
		t.Fatalf("plan %v, %v after %v; want the index's answer\ngave up (reason: count): %v\n%s\n%s",
			p, err, took, gaveUpReasons(t, o.Protocol), client, &gaps)
	}
	if !p.Covered[150] {
		t.Errorf("covered %v, want uid 150", p.Covered)
	}
	if took := time.Since(began); took < 500*time.Millisecond {
		t.Errorf("the pass took %v, not longer than the stall time: the row proves nothing", took)
	}
	// With no pass running, the progress is the checkpoint, not zero.
	deadline := time.Now().Add(5 * time.Second)
	st, err := svc.Status(testUser, testMbox)
	for err == nil && st.Job != fts.JobIdle && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		st, err = svc.Status(testUser, testMbox)
	}
	if err != nil || st.Job != fts.JobIdle || st.Progress != 160 || st.LastUID != 160 {
		t.Errorf("idle status %+v, %v; want progress and last indexed uid 160", st, err)
	}
}
