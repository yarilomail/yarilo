package dboxv2

import (
	"os"
	"sync/atomic"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Two first Inits at once: the later writer does not replace the value the
// earlier one already wrote and handed out. Before, both renamed a temp file
// over the counter and the last rename won.
func TestTwoFirstInitsKeepOneUIDValidity(t *testing.T) {
	home := t.TempDir()
	open := func() *userMailbox {
		return New().OpenUser(&mailbox.UserInfo{Username: "u@example.com", Home: home}).(*userMailbox)
	}
	first, second := open(), open()

	paused, resume := make(chan struct{}), make(chan struct{})
	var taken atomic.Bool
	t.Cleanup(func() { uidValidityBeforeLink = func(string) {} })
	uidValidityBeforeLink = func(tmp string) {
		if !taken.CompareAndSwap(false, true) {
			return
		}
		// The first writer's value differs from any the clock gives the second
		// one in the same second.
		if err := os.WriteFile(tmp, []byte("deadbeef\n"), 0o600); err != nil {
			t.Error(err)
		}
		close(paused)
		<-resume
	}
	done := make(chan error, 1)
	go func() { done <- first.Init() }()
	<-paused

	if err := second.Init(); err != nil {
		t.Fatal(err)
	}
	handedOut, err := second.UIDValidity()
	if err != nil {
		t.Fatal(err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for name, box := range map[string]*userMailbox{"first": first, "second": second} {
		got, err := box.UIDValidity()
		if err != nil {
			t.Fatal(err)
		}
		if got != handedOut {
			t.Errorf("%s reads %08x after both Inits, want the %08x already handed out", name, got, handedOut)
		}
	}
	tmps, _ := os.ReadDir(first.controlPath())
	for _, e := range tmps {
		if e.Name() != uidvalidityFile {
			t.Errorf("left behind in control/: %s", e.Name())
		}
	}
}
