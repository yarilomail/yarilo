package login

import (
	"bytes"
	"runtime"
	"strings"
	"testing"
	"time"
)

// heldLeg is a resumable in the middle of a resume: the new leg records what
// it gets, the client what the pod tells it.
func heldLeg() (*resumable, *answerFirst, *syncBuffer) {
	client := &syncBuffer{}
	r := &resumable{s: &Server{opts: Options{ResumeHeldCommands: 4}}, m: &muxSession{client: client}, lex: newReplyLexer()}
	leg := &answerFirst{r: r, answer: func(string) string { return "" }, seen: make(chan struct{}, 1)}
	r.conn = leg
	return r, leg, client
}

// replayAt runs replay and returns once it has returned or waits in it, so the
// test takes its next step at that point and not before.
func replayAt(t *testing.T, r *resumable) chan string {
	t.Helper()
	done := make(chan string, 1)
	go func() {
		reason, _ := r.replay(nil)
		done <- reason
	}()
	buf := make([]byte, 1<<20)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case reason := <-done:
			done <- reason
			return done
		default:
		}
		for _, g := range bytes.Split(buf[:runtime.Stack(buf, true)], []byte("\n\n")) {
			if bytes.Contains(g, []byte("(*resumable).replay")) && bytes.Contains(g, []byte("sync.(*Cond).Wait")) {
				return done
			}
		}
		runtime.Gosched()
	}
	t.Fatal("replay neither returned nor waits")
	return nil
}

func await(t *testing.T, done chan string, what string) string {
	t.Helper()
	select {
	case reason := <-done:
		return reason
	case <-time.After(5 * time.Second):
		t.Fatalf("replay did not return %s", what)
		return ""
	}
}

// A command sent whole to the old leg, not yet marked read whole when the leg
// broke, is refused once it is: replay does not end the resume before.
func TestACommandReadAfterTheBreakIsRefused(t *testing.T) {
	r, _, client := heldLeg()
	c := &resumeCmd{tag: "w1", name: "STORE"}
	r.send(c, []byte("w1 STORE 1 +FLAGS (\\Seen)\r\n"), 1<<10)
	r.resuming = true
	done := replayAt(t, r)
	r.completed(c)
	if reason := await(t, done, "after the command was read"); reason != "" {
		t.Fatalf("replay ended with %q", reason)
	}
	if got := client.String(); !strings.HasPrefix(got, "w1 NO [UNAVAILABLE]") {
		t.Fatalf("the client got %q, want w1 NO [UNAVAILABLE]", got)
	}
}

// A command that came in while the resume ran, read whole only after replay
// settled the held ones, goes to the new leg.
func TestACommandHeldDuringTheResumeGoesOn(t *testing.T) {
	r, leg, client := heldLeg()
	r.resuming = true
	c := &resumeCmd{tag: "n2", name: "NOOP"}
	r.send(c, []byte("n2 NOOP\r\n"), 1<<10)
	done := replayAt(t, r)
	r.completed(c)
	if reason := await(t, done, "after the command was read"); reason != "" {
		t.Fatalf("replay ended with %q", reason)
	}
	leg.mu.Lock()
	got := leg.got.String()
	leg.mu.Unlock()
	if got != "n2 NOOP\r\n" {
		t.Fatalf("the new leg got %q (client %q), want the held NOOP", got, client.String())
	}
}

// The wait for a held command ends with the session.
func TestTheWaitForAHeldCommandEndsWithTheSession(t *testing.T) {
	r, _, _ := heldLeg()
	r.resuming = true
	r.send(&resumeCmd{tag: "a1", name: "APPEND"}, []byte("a1 APPEND box {5+}\r\n"), 1<<10)
	done := replayAt(t, r)
	r.end()
	if reason := await(t, done, "when the session ended"); reason != clientEnded {
		t.Fatalf("replay ended with %q, want %q", reason, clientEnded)
	}
}

// A command that completed() took before replay reached it goes the way of
// the complete ones: it is refused or sent again, and it is not held.
func TestACommandCompletedBeforeReplayIsNotHeld(t *testing.T) {
	for _, tc := range []struct {
		name, line, client, leg string
	}{
		{"STORE", "w1 STORE 1 +FLAGS (\\Seen)\r\n", "w1 NO [UNAVAILABLE]", ""},
		{"NOOP", "n1 NOOP\r\n", "", "n1 NOOP\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, leg, client := heldLeg()
			r.conn = &answerFirst{r: r, answer: func(string) string { return "" }, seen: make(chan struct{}, 1)}
			tag, _, _ := strings.Cut(tc.line, " ")
			c := &resumeCmd{tag: tag, name: tc.name}
			r.send(c, []byte(tc.line), 1<<10)
			r.completed(c)
			r.mu.Lock()
			r.conn, r.resuming = leg, true
			r.mu.Unlock()
			if reason, _ := r.replay(nil); reason != "" {
				t.Fatalf("replay ended with %q", reason)
			}
			if c.held {
				t.Error("the command is held")
			}
			leg.mu.Lock()
			got := leg.got.String()
			leg.mu.Unlock()
			if !strings.HasPrefix(client.String(), tc.client) || (tc.client == "" && client.String() != "") || got != tc.leg {
				t.Fatalf("client %q, new leg %q; want client %q, new leg %q", client.String(), got, tc.client, tc.leg)
			}
		})
	}
}
