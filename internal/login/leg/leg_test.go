package leg

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// farEnd writes what a backend writes on a multiplexed stream: the controls,
// then the greeting, and keeps what the login pod sent.
func farEnd(t *testing.T, controls []string, greeting string) (net.Conn, *bufio.Reader, chan string) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	sent := make(chan string, 1)
	go func() {
		pc := loginproto.NewMuxPreambleConn(b, "u", "/h", "s")
		rd := bufio.NewReader(b)
		if line, err := rd.ReadString('\n'); err == nil {
			sent <- line
		} else {
			sent <- ""
		}
		for _, c := range controls {
			if err := pc.Control(c); err != nil {
				return
			}
		}
		fmt.Fprint(pc, greeting)
	}()
	return a, bufio.NewReader(a), sent
}

var resumeOK = fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion)

func resumePreamble() loginproto.Preamble {
	return loginproto.Preamble{User: "u", SessionID: "s", Token: "t", Mux: true, Snap: true, Resume: []byte{1, 2, 3}}
}

// A resume is the session restored when the far end said RESUME-OK and greets
// with PREAUTH; BYE is a refusal with its text; no RESUME-OK, another
// snapshot version, or a plain stream is a far end that does not resume. The
// preamble sent carries the snapshot.
func TestResumeReadsTheFarEndsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		controls []string
		greeting string
		want     error
	}{
		{"restored", []string{resumeOK}, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n", nil},
		{"refused", []string{resumeOK}, "* BYE [UNAVAILABLE] Session could not be resumed\r\n", &ErrRefused{}},
		{"no RESUME-OK", nil, "* PREAUTH ready\r\n", ErrNotResumable},
		{"other version", []string{loginproto.ControlResumeOK + " 99"}, "* PREAUTH ready\r\n", ErrNotResumable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, rd, sent := farEnd(t, tc.controls, tc.greeting)
			st, err := Resume(conn, rd, resumePreamble(), 4096)
			if line := <-sent; !strings.Contains(line, "\tRESUME=") {
				t.Errorf("preamble sent %q, want RESUME", line)
			}
			var refused *ErrRefused
			switch {
			case tc.want == nil && (err != nil || !strings.HasPrefix(st.Greeting, "* PREAUTH")):
				t.Fatalf("got %+v, %v", st, err)
			case errors.As(tc.want, &refused) && !errors.As(err, &refused):
				t.Fatalf("got %v, want a refusal", err)
			case errors.Is(tc.want, ErrNotResumable) && !errors.Is(err, ErrNotResumable):
				t.Fatalf("got %v, want ErrNotResumable", err)
			}
		})
	}
	a, b := net.Pipe()
	defer a.Close()
	go func() { bufio.NewReader(b).ReadString('\n'); fmt.Fprint(b, "* PREAUTH plain\r\n"); b.Close() }() //nolint:errcheck
	if _, err := Resume(a, bufio.NewReader(a), resumePreamble(), 4096); !errors.Is(err, ErrNotResumable) {
		t.Errorf("plain stream: %v, want ErrNotResumable", err)
	}
}

// ReadStart takes RESUME-OK and NOSNAP before the greeting and refuses any
// other control there.
func TestReadStartTakesTheResumeControls(t *testing.T) {
	conn, rd, sent := farEnd(t, []string{resumeOK, loginproto.ControlNoSnap + " password"}, "* PREAUTH ready\r\n")
	go fmt.Fprint(conn, "YARILO\n") //nolint:errcheck
	<-sent
	st, err := ReadStart(rd, 4096)
	if err != nil || !st.CanResume || st.NoSnap != "password" || st.Greeting != "* PREAUTH ready\r\n" {
		t.Fatalf("got %+v, %v", st, err)
	}
	conn, rd, sent = farEnd(t, []string{"TAGGED a1"}, "* PREAUTH ready\r\n")
	go fmt.Fprint(conn, "YARILO\n") //nolint:errcheck
	<-sent
	if _, err := ReadStart(rd, 4096); err == nil {
		t.Fatal("a TAGGED before the greeting was taken")
	}
}

// frames writes what a ManageSieve backend writes on the multiplexed stream:
// each step a data frame, or a control frame when it starts with "!".
func frames(t *testing.T, steps ...string) *bufio.Reader {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	go func() {
		pc := loginproto.NewMuxPreambleConn(b, "u", "/h", "s")
		for _, s := range steps {
			var err error
			if c, ok := strings.CutPrefix(s, "!"); ok {
				err = pc.Control(c)
			} else {
				_, err = fmt.Fprint(pc, s)
			}
			if err != nil {
				return
			}
		}
	}()
	return bufio.NewReader(a)
}

// A ManageSieve greeting ends at DONE after RESUME-OK; from a far end that
// sends no RESUME-OK it ends at its OK line, which may span frames, and the
// leg does not resume; a greeting that does not end OK is a refusal; any
// other control frame there is an error (docs-internal#652 §3).
func TestReadReplyStartReadsTheGreetingToItsEnd(t *testing.T) {
	caps := "\"IMPLEMENTATION\" \"yarilo\"\r\n"
	for _, tc := range []struct {
		name       string
		steps      []string
		wantResume bool
		wantGreet  string
		wantErr    string
	}{
		{"resumable", []string{"!" + resumeOK, caps, "OK \"ready\"\r\n", "!DONE"}, true, caps + "OK \"ready\"\r\n", ""},
		{"no RESUME-OK, the OK line in two frames", []string{caps + "O", "K \"ready\"\r\n"}, false, caps + "OK \"ready\"\r\n", ""},
		{"no RESUME-OK, the OK in the first frame", []string{caps + "OK\r\n"}, false, caps + "OK\r\n", ""},
		{"refused", []string{"!" + resumeOK, "NO \"unavailable\"\r\n", "!DONE"}, false, "", "resume refused"},
		{"another control", []string{"!" + resumeOK, "!TAGGED a1"}, false, "", "control"},
		{"DONE without RESUME-OK", []string{caps, "!DONE"}, false, "", "control"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := ReadReplyStart(frames(t, tc.steps...), 4096)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want one naming %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || st.CanResume != tc.wantResume || st.Greeting != tc.wantGreet {
				t.Fatalf("got %+v, %v; want resume %v, greeting %q", st, err, tc.wantResume, tc.wantGreet)
			}
		})
	}
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	go fmt.Fprint(b, "OK plain\r\n") //nolint:errcheck
	if _, err := ReadReplyStart(bufio.NewReader(a), 4096); err == nil {
		t.Error("a plain stream was taken")
	}
}

// A POP3 start: RESUME-OK and the listing, possibly in parts, or NOSNAP, then
// the greeting to DONE. A far end with no RESUME-OK frames its greeting line
// alone. A -ERR greeting is returned for the caller to read; a frame inside
// the greeting, or an unknown one before it, is an error.
func TestReadPOP3StartTakesTheListing(t *testing.T) {
	listing := base64.StdEncoding.EncodeToString([]byte("listing bytes"))
	for _, tc := range []struct {
		name       string
		steps      []string
		wantResume bool
		wantSnap   string
		wantNoSnap string
		wantGreet  string
		wantErr    string
	}{
		{"listing", []string{"!" + resumeOK, "!SNAP " + listing, "+OK ready\r\n", "!DONE"}, true, "listing bytes", "", "+OK ready\r\n", ""},
		{"listing in parts", []string{"!" + resumeOK, "!SNAP+ " + listing[:4], "!SNAP " + listing[4:], "+OK ready\r\n", "!DONE"}, true, "listing bytes", "", "+OK ready\r\n", ""},
		{"too large", []string{"!" + resumeOK, "!NOSNAP too_large", "+OK ready\r\n", "!DONE"}, true, "", "too_large", "+OK ready\r\n", ""},
		{"no RESUME-OK", []string{"+OK re", "ady\r\n"}, false, "", "", "+OK ready\r\n", ""},
		{"refused", []string{"!" + resumeOK, "-ERR [IN-USE] busy\r\n", "!DONE"}, true, "", "", "-ERR [IN-USE] busy\r\n", ""},
		{"a frame in the greeting", []string{"!" + resumeOK, "+OK", "!MARK del 1"}, false, "", "", "", "control"},
		{"an unknown frame", []string{"!" + resumeOK, "!TAGGED a1"}, false, "", "", "", "control"},
		{"a listing that does not decode", []string{"!" + resumeOK, "!SNAP %%%"}, false, "", "", "", "decode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := ReadPOP3Start(frames(t, tc.steps...), 4096)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want one naming %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || st.CanResume != tc.wantResume || string(st.Snap) != tc.wantSnap || st.NoSnap != tc.wantNoSnap || st.Greeting != tc.wantGreet {
				t.Fatalf("got %+v, %v", st, err)
			}
		})
	}
}

// A POP3 start that is not a whole multiplexed start is an error: nothing
// at all, a plain stream, a stream that ends before its greeting or inside a
// frame, and a greeting over the line bound.
func TestReadPOP3StartRefusesWhatIsNotAStart(t *testing.T) {
	cut := func(raw []byte, steps ...string) *bufio.Reader {
		a, b := net.Pipe()
		t.Cleanup(func() { a.Close(); b.Close() })
		go func() {
			defer b.Close()
			pc := loginproto.NewMuxPreambleConn(b, "u", "/h", "s")
			for _, s := range steps {
				if c, ok := strings.CutPrefix(s, "!"); ok {
					pc.Control(c) //nolint:errcheck
				} else {
					fmt.Fprint(pc, s) //nolint:errcheck
				}
			}
			b.Write(raw) //nolint:errcheck
		}()
		return bufio.NewReader(a)
	}
	for _, tc := range []struct {
		name, wantErr string
		rd            *bufio.Reader
		maxLine       int
	}{
		{"nothing", "read start", cut(nil), 4096},
		{"a plain stream", "multiplexed", cut([]byte("+OK plain\r\n")), 4096},
		{"ends before the greeting", "read greeting", cut(nil, "!"+resumeOK), 4096},
		{"ends inside a data frame", "read greeting", cut([]byte{loginproto.FrameData, 0, 9, '+'}, "!"+resumeOK), 4096},
		{"a greeting over the bound", "over", cut(nil, "!"+resumeOK, "+OK "+strings.Repeat("x", 64)+"\r\n"), 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadPOP3Start(tc.rd, tc.maxLine); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err %v, want one naming %q", err, tc.wantErr)
			}
		})
	}
}
