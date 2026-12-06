package imap_test

import (
	"errors"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
)

// imapCode is the tagged NO's code, failing the test on anything else.
func imapCode(t *testing.T, err error, cmd string) imap.ResponseCode {
	t.Helper()
	var imapErr *imap.Error
	if !errors.As(err, &imapErr) || imapErr.Type != imap.StatusResponseTypeNo {
		t.Fatalf("%s answered %v, want a tagged NO", cmd, err)
	}
	return imapErr.Code
}

// A mailbox that mail keeps reaching while it is being deleted is refused
// with INUSE, and stays (#2838).
func TestDeleteOfAMailboxMailKeepsReachingIsInUse(t *testing.T) {
	_, dial := enforceServerWithShared(t)
	c, c2 := dial("alice"), dial("alice")
	if err := c.Create("Busy", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	mailops.PauseDeleteForTest(func(string) {
		if err := appendErr(c2, "Busy"); err != nil {
			t.Errorf("APPEND during the delete: %v", err)
		}
	})
	t.Cleanup(func() { mailops.PauseDeleteForTest(nil) })
	err := c.Delete("Busy").Wait()
	if code := imapCode(t, err, "DELETE"); code != imap.ResponseCodeInUse {
		t.Fatalf("DELETE answered code %q, want INUSE", code)
	}
	mailops.PauseDeleteForTest(nil)
	if _, err := c.Select("Busy", nil).Wait(); err != nil {
		t.Fatalf("the mailbox is gone after a refused DELETE: %v", err)
	}
}

// An APPEND that reaches a mailbox while its DELETE holds it is answered
// TRYCREATE, as for a mailbox that is not there: never OK (#2838).
func TestAppendDuringTheDeleteIsTryCreate(t *testing.T) {
	_, dial := enforceServerWithShared(t)
	c, c2 := dial("alice"), dial("alice")
	if err := c.Create("Gone", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Select("Gone", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	started := false
	file.PauseDeleteHeldForTest(func(string) {
		if started {
			return
		}
		started = true
		go func() { done <- appendErr(c2, "Gone") }()
		time.Sleep(300 * time.Millisecond)
	})
	t.Cleanup(func() { file.PauseDeleteHeldForTest(nil) })
	if err := c.Delete("Gone").Wait(); err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	if !started {
		t.Fatal("the seam did not run")
	}
	select {
	case err := <-done:
		if code := imapCode(t, err, "APPEND"); code != imap.ResponseCodeTryCreate {
			t.Fatalf("APPEND answered code %q, want TRYCREATE", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the APPEND never answered")
	}
}
