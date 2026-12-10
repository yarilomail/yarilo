package sieve

import (
	"bytes"
	"context"
	"testing"

	"github.com/foxcpp/go-sieve/interp"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// vacationEngine runs scripts from a file store, the marks on disk, and counts
// the replies it is handed.
func vacationEngine(t *testing.T) (*Engine, *int) {
	t.Helper()
	cfg := config.Defaults().Sieve
	cfg.Enabled = true
	cfg.SubmissionHost = "submit.invalid:587"
	e := New(cfg, nil, nil, nil)
	sent := 0
	e.sender.send = func(context.Context, string, []string, *bytes.Reader) error {
		sent++
		return nil
	}
	return e, &sent
}

// deliverTo runs the active script over one message from bob to u1.
func deliverTo(t *testing.T, e *Engine, home, subject string) {
	t.Helper()
	opts := baseOpts("u1", home)
	opts.EnvFrom = "bob@ext.test"
	opts.MsgRaw = []byte("From: bob@ext.test\r\nTo: u1@example.com\r\nSubject: " + subject + "\r\n\r\nHello.\r\n")
	if _, err := e.filterSend(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
}

func setScript(t *testing.T, home, src string) {
	t.Helper()
	store, ctx := newTestStore(), context.Background()
	if err := store.SaveScript(ctx, "u1", home, "main", []byte(src)); err != nil {
		t.Fatal(err)
	}
	if err := store.SetActive(ctx, "u1", home, "main"); err != nil {
		t.Fatal(err)
	}
}

// Without :handle a vacation is its arguments as written (RFC 5230 4.7): a
// script with another :subject answers the same sender again within :days,
// the same script does not, and a :subject holding a variable stays one
// vacation whatever the incoming subject is.
func TestAChangedVacationAnswersTheSameSenderAgain(t *testing.T) {
	t.Run("another subject", func(t *testing.T) {
		e, sent := vacationEngine(t)
		home := t.TempDir()
		setScript(t, home, `require "vacation"; vacation :days 1 :subject "Away" "Back Monday.";`)
		deliverTo(t, e, home, "one")
		deliverTo(t, e, home, "two")
		if *sent != 1 {
			t.Fatalf("one script, one sender: %d replies, want 1", *sent)
		}
		setScript(t, home, `require "vacation"; vacation :days 1 :subject "Out of office" "Back Monday.";`)
		deliverTo(t, e, home, "three")
		if *sent != 2 {
			t.Fatalf("after the subject changed: %d replies, want 2", *sent)
		}
	})
	t.Run("a variable subject", func(t *testing.T) {
		e, sent := vacationEngine(t)
		home := t.TempDir()
		setScript(t, home, `require ["vacation", "variables"];
			if header :matches "Subject" "*" { set "s" "${1}"; }
			vacation :days 1 :subject "Re: ${s}" "Away.";`)
		deliverTo(t, e, home, "first")
		deliverTo(t, e, home, "second")
		if *sent != 1 {
			t.Fatalf("two incoming subjects: %d replies, want 1", *sent)
		}
	})
}

// The key is short whatever the reason's length: the stores key on it.
func TestTheVacationKeyIsBounded(t *testing.T) {
	long := bytes.Repeat([]byte("x"), 1<<16)
	if h := vacationHandle(vacationResp(string(long))); len(h) > 64 {
		t.Errorf("key is %d bytes", len(h))
	}
}

func vacationResp(handle string) interp.VacationResponse {
	return interp.VacationResponse{Handle: handle}
}
