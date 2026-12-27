package login

import (
	"bufio"
	"bytes"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// answerFirst is a backend leg that answers a line in its Write, before the
// send returns: the backend's reply comes before the pod starts to wait.
type answerFirst struct {
	net.Conn
	r      *resumable
	answer func(line string) string
	mu     sync.Mutex
	got    bytes.Buffer
	seen   chan struct{}
	want   string
}

func (b *answerFirst) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.got.Write(p)
	done := b.want != "" && strings.Contains(b.got.String(), b.want)
	b.mu.Unlock()
	if done {
		select {
		case b.seen <- struct{}{}:
		default:
		}
	}
	if a := b.answer(string(p)); a != "" {
		if err := b.r.forward([]byte(a)); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (b *answerFirst) Close() error { return nil }

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// syncLeg runs up() on the client input in, with a backend leg that answers
// each line by answer, and waits until the leg got want.
func syncLeg(t *testing.T, in, want string, answer func(line string) string) {
	t.Helper()
	r := &resumable{s: &Server{}, m: &muxSession{client: discard{}}, lex: newReplyLexer()}
	leg := &answerFirst{r: r, answer: answer, seen: make(chan struct{}, 1), want: want}
	r.conn = leg
	go r.up(bufio.NewReader(strings.NewReader(in))) //nolint:errcheck
	defer r.end()
	select {
	case <-leg.seen:
	case <-time.After(5 * time.Second):
		leg.mu.Lock()
		defer leg.mu.Unlock()
		t.Fatalf("the backend got %q, want it to get %q", leg.got.String(), want)
	}
}

func plusOnSyncLiteral(line string) string {
	if n, ok := literalAtEnd([]byte(line)); ok && n > 0 && !strings.HasSuffix(strings.TrimRight(line, "\r\n"), "+}") {
		return "+ go\r\n"
	}
	return ""
}

func TestAContinuationBeforeTheWaitSendsTheLiteral(t *testing.T) {
	syncLeg(t, "a1 APPEND box {5}\r\nhello\r\na2 NOOP\r\n", "hello\r\na2 NOOP\r\n", plusOnSyncLiteral)
}

func TestATaggedRefusalBeforeTheWaitLetsTheNextCommandGo(t *testing.T) {
	// After NO the client sends no literal, but its next command.
	syncLeg(t, "a1 APPEND box {5}\r\na2 NOOP\r\n", "a2 NOOP\r\n", func(line string) string {
		if strings.HasPrefix(line, "a1 ") {
			return "a1 NO [TOOBIG] too big\r\n"
		}
		return ""
	})
}

func TestTwoSynchronizingLiteralsInOneCommandGoOn(t *testing.T) {
	syncLeg(t, "a1 APPEND box {5}\r\nhello {3}\r\nabc\r\na2 NOOP\r\n", "abc\r\na2 NOOP\r\n", plusOnSyncLiteral)
}
