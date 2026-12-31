//go:build flatcurve

package ftsservice

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	imaplib "github.com/emersion/go-imap/v2"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
)

// A commit longer than the stall time, inside a pass or at its end, is not a
// stall; a pass that stands still while running is (#3111).
func TestACommitLongerThanTheStallTimeDoesNotMakeASearchGiveUp(t *testing.T) {
	const stall = 100 * time.Millisecond
	for _, tc := range []struct {
		name        string
		commitLimit int
		commitPause time.Duration
		stillAt     uint32
		wantAnswer  bool
	}{
		{name: "commit inside the pass", commitLimit: 50, commitPause: 4 * stall, wantAnswer: true},
		{name: "commit at the end of the pass", commitLimit: 500, commitPause: 4 * stall, wantAnswer: true},
		{name: "running pass stands still", commitLimit: 500, stillAt: 100, wantAnswer: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, box, uidx := newTestService(t)
			var slow atomic.Bool
			var commits atomic.Int32
			started := make(chan struct{})
			var once sync.Once
			svc.opts.CommitLimit = tc.commitLimit
			svc.opts.beforeIndexWrite = func(uid uint32) {
				if !slow.Load() {
					return
				}
				once.Do(func() { close(started) })
				if uid == tc.stillAt {
					time.Sleep(4 * stall)
				}
			}
			// Only the pass's first commit pauses: inside the pass for limit 50,
			// the final one for limit 500.
			svc.opts.beforeCommit = func() {
				if slow.Load() && commits.Add(1) == 1 {
					time.Sleep(tc.commitPause)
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
			o := search.Options{Client: ftsproto.Embedded{Service: svc}, Chain: chain, Enabled: true, AddMissing: "priority",
				Protocol: "commit-e2e", Timeout: 20 * time.Second, FirstIndexGrace: 20 * time.Second,
				PollInterval: 10 * time.Millisecond, StallTimeout: stall}
			f, err := uidx.OpenFolder(testMbox.Name, testMbox.UIDValidity)
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := uidx.GetMessages(f.ID, nil)
			if err != nil || len(msgs) != 160 {
				t.Fatalf("messages: %d, %v", len(msgs), err)
			}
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
			took := time.Since(began)
			if !tc.wantAnswer {
				if err == nil {
					t.Fatalf("plan %v after %v; want the search to give up on the still pass", p, took)
				}
				if took >= 4*stall {
					t.Errorf("gave up after %v, not within the stall: %v", took, err)
				}
				return
			}
			if err != nil || p == nil || !p.Covered[150] {
				t.Fatalf("plan %v, %v after %v; want the index's answer with uid 150", p, err, took)
			}
			if n := commits.Load(); n == 0 {
				t.Fatal("no commit ran: the row proves nothing")
			}
		})
	}
}
