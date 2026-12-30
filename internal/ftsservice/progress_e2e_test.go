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
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
)

// A pass of 150 messages under fts_commit_limit 500 writes its checkpoint once,
// at its end, and runs longer than the stall time: its progress keeps the
// search waiting, and the search answers with every hit (#3092).
func TestAPassBetweenCommitsDoesNotMakeASearchGiveUp(t *testing.T) {
	svc, box, uidx := newTestService(t)
	var slow atomic.Bool
	started := make(chan struct{})
	var once sync.Once
	svc.opts.CommitLimit = 500
	svc.opts.beforeIndexWrite = func(uint32) {
		if slow.Load() {
			once.Do(func() { close(started) })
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
	o := search.Options{Client: ftsproto.Embedded{Service: svc}, Chain: chain, Enabled: true, AddMissing: "priority",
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
		t.Fatalf("plan %v, %v after %v; want the index's answer", p, err, time.Since(began))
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
