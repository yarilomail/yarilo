package imap_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// preambleListener hands every connection over as a login pod would, on the
// multiplexed stream or the plain one.
type preambleListener struct {
	net.Listener
	home string
	mux  bool
}

func (l preambleListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.mux {
		return loginproto.NewMuxPreambleConn(c, "user@test.com", l.home, "sid1"), nil
	}
	return loginproto.NewPreambleConn(c, "user@test.com", l.home, "sid1"), nil
}

// loginPodView is the login pod's end of a proxied session: it reads frames
// (or plain lines) and writes command lines.
type loginPodView struct {
	t    *testing.T
	conn net.Conn
	rd   *bufio.Reader
	mux  bool
	// data is what data frames carried that no line has taken yet.
	data []byte
}

func startProxiedSession(t *testing.T, mux, compress bool) *loginPodView {
	t.Helper()
	dir := t.TempDir()
	srv := imapserver.New(imapserver.Options{
		Mailbox:         maildir.New(),
		Index:           file.New(),
		Resolver:        &mailbox.Resolver{Root: dir, HomeTemplate: "%d/%n"},
		CompressDeflate: compress,
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })                                                                     //nolint:errcheck
	go srv.Serve(preambleListener{Listener: ln, home: filepath.Join(dir, "test.com", "user"), mux: mux}) //nolint:errcheck

	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })                 //nolint:errcheck
	conn.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	return &loginPodView{t: t, conn: conn, rd: bufio.NewReader(conn), mux: mux}
}

// next is the next thing the backend sent: a line of data, or a control
// message prefixed with "CONTROL ".
func (v *loginPodView) next() string {
	v.t.Helper()
	if !v.mux {
		line, err := v.rd.ReadString('\n')
		if err != nil {
			v.t.Fatalf("read: %v", err)
		}
		return line
	}
	for {
		if i := bytes.IndexByte(v.data, '\n'); i >= 0 {
			line := string(v.data[:i+1])
			v.data = v.data[i+1:]
			return line
		}
		var h [3]byte
		if _, err := io.ReadFull(v.rd, h[:]); err != nil {
			v.t.Fatalf("read: %v", err)
		}
		p := make([]byte, binary.BigEndian.Uint16(h[1:]))
		if _, err := io.ReadFull(v.rd, p); err != nil {
			v.t.Fatalf("read: %v", err)
		}
		switch h[0] {
		case loginproto.FrameControl:
			if len(v.data) > 0 {
				v.t.Fatalf("control %q in the middle of a line %q", p, v.data)
			}
			return "CONTROL " + string(p)
		case loginproto.FrameData:
			v.data = append(v.data, p...)
		default:
			v.t.Fatalf("frame type %#x", h[0])
		}
	}
}

func (v *loginPodView) send(s string) {
	v.t.Helper()
	if _, err := v.conn.Write([]byte(s)); err != nil {
		v.t.Fatalf("write: %v", err)
	}
}

// through reads up to and including the line tagged tag, and what follows it
// up to the next command: the marker, if any.
func (v *loginPodView) through(tag string) []string {
	v.t.Helper()
	var got []string
	for {
		line := v.next()
		got = append(got, line)
		if strings.HasPrefix(line, tag+" ") {
			return got
		}
	}
}

func TestCompressOfferedOnTheMultiplexedStreamOnly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mux, compress bool
		want          bool
	}{
		{"multiplexed, on", true, true, true},
		{"multiplexed, compress_deflate off", true, false, false},
		{"plain stream", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := startProxiedSession(t, tc.mux, tc.compress)
			greeting := v.next()
			if got := strings.Contains(greeting, "COMPRESS=DEFLATE"); got != tc.want {
				t.Errorf("greeting %q: COMPRESS=DEFLATE offered %v, want %v", greeting, got, tc.want)
			}
			if !tc.want {
				v.send("c1 COMPRESS DEFLATE\r\n")
				if got := v.through("c1"); !strings.HasPrefix(got[len(got)-1], "c1 BAD") {
					t.Errorf("COMPRESS where it is not offered answered %q", got)
				}
			}
		})
	}
}

func TestCompressHandedToTheLoginPod(t *testing.T) {
	v := startProxiedSession(t, true, true)
	v.next() // greeting

	// Before any COMPRESS, a tagged reply carries no marker.
	v.send("n1 NOOP\r\n")
	v.through("n1")

	v.send("c1 COMPRESS DEFLATE\r\n")
	if got := v.next(); got != "CONTROL COMPRESS c1" {
		t.Fatalf("COMPRESS sent %q to the login pod, want the hand-over", got)
	}
	// The login pod answers the tag; the backend writes nothing for it, and
	// the next command's reply is the next thing on the stream.
	v.send("n2 NOOP\r\n")
	got := v.through("n2")
	if strings.HasPrefix(got[0], "c1 ") || strings.HasPrefix(got[0], "CONTROL") {
		t.Fatalf("after the hand-over the backend sent %q", got)
	}
	if m := v.next(); m != "CONTROL TAGGED" {
		t.Fatalf("after the tagged reply %q, want the marker", m)
	}

	// The backend keeps no state: a second COMPRESS is handed over too.
	v.send("c2 COMPRESS DEFLATE\r\n")
	if got := v.next(); got != "CONTROL COMPRESS c2" {
		t.Fatalf("second COMPRESS sent %q, want the hand-over", got)
	}

	// A reply the handler writes itself is marked as well.
	v.send("s1 SELECT INBOX\r\n")
	v.through("s1")
	if m := v.next(); m != "CONTROL TAGGED" {
		t.Fatalf("after SELECT %q, want the marker", m)
	}
}

func TestCompressRefusedByTheBackend(t *testing.T) {
	for _, tc := range []struct {
		name, send, tag, want string
	}{
		{"another mechanism", "z1 COMPRESS ZSTD\r\n", "z1", "z1 NO"},
		{"data pipelined after the command", "p1 COMPRESS DEFLATE\r\np2 NOOP\r\n", "p1", "p1 BAD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := startProxiedSession(t, true, true)
			v.next()
			v.send(tc.send)
			got := v.through(tc.tag)
			if !strings.HasPrefix(got[len(got)-1], tc.want) {
				t.Fatalf("answered %q, want %s", got, tc.want)
			}
		})
	}
}
