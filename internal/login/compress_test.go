package login

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	yauth "github.com/yarilomail/yarilo/v2/internal/auth/client"

	kflate "github.com/klauspost/compress/flate"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

func writeFrame(t *testing.T, w io.Writer, typ byte, p []byte) {
	t.Helper()
	h := []byte{typ, 0, 0}
	binary.BigEndian.PutUint16(h[1:], uint16(len(p))) //nolint:gosec
	if _, err := w.Write(append(h, p...)); err != nil && !errors.Is(err, net.ErrClosed) {
		// net.ErrClosed is the test's end closing the backend.
		t.Errorf("backend write: %v", err)
	}
}

// muxBackend is a backend that took the multiplexed stream: it greets in a
// data frame and answers each command line the script names.
type muxBackend struct {
	// tls serves the backend over TLS, as the login pod reaches it.
	tls      *tls.Config
	preamble chan string
	// reply answers one command line; nil ignores it.
	reply func(t *testing.T, c net.Conn, line string)
}

func startMuxBackend(t *testing.T, b *muxBackend, plain bool) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close() //nolint:errcheck
				if b.tls != nil {
					c = tls.Server(c, b.tls)
				}
				rd := bufio.NewReader(c)
				pre, err := rd.ReadString('\n')
				if err != nil {
					return
				}
				if b.preamble != nil {
					b.preamble <- pre
				}
				greeting := "* PREAUTH [CAPABILITY IMAP4rev1 COMPRESS=DEFLATE] ready\r\n"
				if plain {
					io.WriteString(c, greeting) //nolint:errcheck
				} else {
					writeFrame(t, c, loginproto.FrameData, []byte(greeting))
				}
				for {
					line, err := rd.ReadString('\n')
					if err != nil {
						return
					}
					if b.reply != nil {
						b.reply(t, c, strings.TrimRight(line, "\r\n"))
					}
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// replyFrames is the reply to tag: untagged lines in frames of at most size
// bytes, the tagged OK, and the tagged-reply marker.
func replyFrames(t *testing.T, c net.Conn, tag string, body []byte, size int) {
	t.Helper()
	for len(body) > 0 {
		n := min(size, len(body))
		writeFrame(t, c, loginproto.FrameData, body[:n])
		body = body[n:]
	}
	writeFrame(t, c, loginproto.FrameData, []byte(tag+" OK done\r\n"))
	writeFrame(t, c, loginproto.FrameControl, []byte(loginproto.ControlTagged))
}

// fetchBody is what a FETCH answers in the tests: text that compresses.
func fetchBody(n int) []byte {
	var b bytes.Buffer
	for i := 1; b.Len() < n; i++ {
		fmt.Fprintf(&b, "* %d FETCH (FLAGS (\\Seen) UID %d RFC822.SIZE 4321 ENVELOPE (\"Mon, 7 Dec 2026\" \"status report\"))\r\n", i, 1000+i)
	}
	return b.Bytes()
}

// standardReply answers COMPRESS by handing it over, and Fn by sending a
// reply of n KiB of FETCH lines in 4 KiB frames.
func standardReply(t *testing.T, c net.Conn, line string) {
	tag, rest, _ := strings.Cut(line, " ")
	switch {
	case strings.EqualFold(rest, "COMPRESS DEFLATE"):
		writeFrame(t, c, loginproto.FrameControl, []byte(loginproto.ControlCompress+" "+tag))
	case strings.HasPrefix(rest, "FETCH "):
		var kib int
		fmt.Sscanf(rest, "FETCH %d", &kib) //nolint:errcheck
		replyFrames(t, c, tag, fetchBody(kib<<10), 4<<10)
	default:
		writeFrame(t, c, loginproto.FrameData, []byte(tag+" OK "+rest+"\r\n"))
		writeFrame(t, c, loginproto.FrameControl, []byte(loginproto.ControlTagged))
	}
}

// compressClient is a client that turns COMPRESS on: one decompressor for
// everything after the tagged OK, one compressor for everything it sends.
type compressClient struct {
	t    *testing.T
	conn net.Conn
	rd   *bufio.Reader
	zr   *bufio.Reader
	zw   *flate.Writer
	// wire counts the compressed bytes read.
	wire *countingReader
}

type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func loginSession(t *testing.T, s *Server) *compressClient {
	t.Helper()
	srv, cli := pipePair(t)
	startSession(t, s, srv)
	cli.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	rd := bufio.NewReader(cli)
	rd.ReadString('\n')                              //nolint:errcheck // greeting
	io.WriteString(cli, "a1 LOGIN alice secret\r\n") //nolint:errcheck
	line, err := rd.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "a1 OK") {
		t.Fatalf("login: %q %v", line, err)
	}
	return &compressClient{t: t, conn: cli, rd: rd}
}

func (c *compressClient) send(line string) {
	c.t.Helper()
	if c.zw == nil {
		io.WriteString(c.conn, line+"\r\n") //nolint:errcheck
		return
	}
	io.WriteString(c.zw, line+"\r\n") //nolint:errcheck
	if err := c.zw.Flush(); err != nil {
		c.t.Fatalf("client flush: %v", err)
	}
}

func (c *compressClient) readLine() string {
	c.t.Helper()
	r := c.rd
	if c.zr != nil {
		r = c.zr
	}
	line, err := r.ReadString('\n')
	if err != nil {
		c.t.Fatalf("client read: %v (got %q)", err, line)
	}
	return line
}

// readReply reads up to and including the line tagged tag.
func (c *compressClient) readReply(tag string) string {
	c.t.Helper()
	var b strings.Builder
	for {
		line := c.readLine()
		b.WriteString(line)
		if strings.HasPrefix(line, tag+" ") {
			return b.String()
		}
	}
}

func (c *compressClient) compress(tag string) string {
	c.t.Helper()
	c.send(tag + " COMPRESS DEFLATE")
	line := c.readLine()
	if strings.HasPrefix(line, tag+" OK") {
		c.wire = &countingReader{r: c.rd}
		c.zr = bufio.NewReader(flate.NewReader(c.wire))
		zw, _ := flate.NewWriter(c.conn, flate.BestSpeed)
		c.zw = zw
	}
	return line
}

func compressServer(t *testing.T, backend string, guard *memGuard) *Server {
	t.Helper()
	srv := &Server{
		opts: testOpts(Options{
			Protocol:        ProtocolIMAP,
			AuthAddr:        startOKAuth(t),
			AuthClient:      yauth.OptionsFrom(config.Defaults().AuthClient),
			BackendAddr:     backend,
			CompressDeflate: true,
		}),
		sessions: make(map[string][]*liveSession),
		guard:    guard,
	}
	shutdownAtEnd(t, srv)
	return srv
}

// One decompressor, started at the tagged OK, reads every reply after it:
// the dictionary reset at each tagged reply and at each quiet stream leaves
// the stream one valid deflate stream.
func TestCompressOneDecompressorReadsEveryReply(t *testing.T) {
	s := compressServer(t, startMuxBackend(t, &muxBackend{reply: standardReply}, false), nil)
	c := loginSession(t, s)
	if got := c.compress("c1"); !strings.HasPrefix(got, "c1 OK") {
		t.Fatalf("COMPRESS answered %q", got)
	}
	var want, got strings.Builder
	for i, kib := range []int{1, 40, 3, 64, 0} {
		tag := fmt.Sprintf("f%d", i)
		c.send(fmt.Sprintf("%s FETCH %d", tag, kib))
		want.Write(fetchBody(kib << 10))
		want.WriteString(tag + " OK done\r\n")
		got.WriteString(c.readReply(tag))
	}
	if got.String() != want.String() {
		t.Fatalf("decompressed replies differ from what the backend sent (%d bytes, want %d)", got.Len(), want.Len())
	}
	if wire := c.wire.n.Load(); wire*3 > int64(want.Len()) {
		t.Errorf("%d bytes on the wire for %d of replies: not compressed", wire, want.Len())
	}
}

// The byte counters move with every block, while the session is still open:
// one counted only at its end stands still for hours and then jumps.
func TestCompressBytesCountedAsTheyGo(t *testing.T) {
	in := compressBytes.WithLabelValues(string(ProtocolIMAP), "in")
	out := compressBytes.WithLabelValues(string(ProtocolIMAP), "out")
	s := compressServer(t, startMuxBackend(t, &muxBackend{reply: standardReply}, false), nil)
	c := loginSession(t, s)
	c.compress("c1")
	inBefore, outBefore := testutil.ToFloat64(in), testutil.ToFloat64(out)
	before := c.wire.n.Load()
	c.send("f1 FETCH 8")
	c.readReply("f1")
	if got, want := testutil.ToFloat64(in)-inBefore, float64(len(fetchBody(8<<10))+len("f1 OK done\r\n")); got != want {
		t.Errorf("in grew by %v during the open session, want %v", got, want)
	}
	if got, want := testutil.ToFloat64(out)-outBefore, float64(c.wire.n.Load()-before); got != want {
		t.Errorf("out grew by %v during the open session, want the %v bytes on the wire", got, want)
	}
}

// frameRef is what the login pod should write for frames of one reply:
// each deflated with the reply's previous data as dictionary, or without.
func frameRef(t *testing.T, frames [][]byte, dict bool) int {
	t.Helper()
	m := &muxSession{}
	n := 0
	for _, f := range frames {
		var out bytes.Buffer
		var d []byte
		if dict {
			if m.dict == nil {
				m.dict = make([]byte, 0, compressDict)
			}
			d = m.dict
		}
		if err := kflate.StatelessDeflate(&out, f, false, d); err != nil {
			t.Fatal(err)
		}
		if dict {
			m.keep(f)
		}
		n += out.Len()
	}
	return n
}

func splitFrames(b []byte, size int) [][]byte {
	var fs [][]byte
	for len(b) > 0 {
		n := min(size, len(b))
		fs = append(fs, b[:n])
		b = b[n:]
	}
	return fs
}

// tlsCompressSession is a compressed session whose login pod reaches the
// backend over TLS, as in a deployment: each backend write arrives on its
// own there, so nothing of the next frame is buffered when one is done.
func tlsCompressSession(t *testing.T, reply func(t *testing.T, c net.Conn, line string)) *compressClient {
	t.Helper()
	srvTLS, cliTLS := cleartextTLS(t)
	s := compressServer(t, startMuxBackend(t, &muxBackend{tls: srvTLS, reply: reply}, false), nil)
	s.opts.BackendTLS = cliTLS
	c := loginSession(t, s)
	if got := c.compress("c1"); !strings.HasPrefix(got, "c1 OK") {
		t.Fatalf("COMPRESS answered %q", got)
	}
	return c
}

// A reply in many frames is compressed with its own earlier frames as the
// dictionary, to the byte: the dictionary must not be dropped between two
// frames of one reply because the second is still in flight.
func TestCompressDictionaryLastsTheReplyOverTLS(t *testing.T) {
	body := fetchBody(80 << 10)
	frames := append(splitFrames(body, 4<<10), []byte("f1 OK done\r\n"))
	c := tlsCompressSession(t, standardReply)
	before := c.wire.n.Load()
	c.send("f1 FETCH 80")
	if got := c.readReply("f1"); got != string(body)+"f1 OK done\r\n" {
		t.Fatalf("reply differs (%d bytes)", len(got))
	}
	got := int(c.wire.n.Load() - before)
	with, without := frameRef(t, frames, true), frameRef(t, frames, false)
	if got != with {
		t.Fatalf("%d bytes on the wire for the reply; with the dictionary %d, without %d", got, with, without)
	}
}

// In IDLE the dictionary goes once the backend has gone quiet: an untagged
// response after a pause is compressed on its own, holding nothing from
// what came before.
func TestCompressQuietStreamDropsTheDictionaryOverTLS(t *testing.T) {
	burst := fetchBody(8 << 10)
	late := []byte("* 7 FETCH (FLAGS (\\Seen) UID 1007 RFC822.SIZE 4321 ENVELOPE (\"Mon, 7 Dec 2026\" \"status report\"))\r\n")
	if !bytes.Contains(burst, late) {
		t.Fatal("the late line must repeat one of the burst, so a held dictionary would show")
	}
	c := tlsCompressSession(t, func(t *testing.T, c net.Conn, line string) {
		if !strings.HasSuffix(line, " IDLE") {
			standardReply(t, c, line)
			return
		}
		writeFrame(t, c, loginproto.FrameData, []byte("+ idling\r\n"))
		for _, f := range splitFrames(burst, 4<<10) {
			writeFrame(t, c, loginproto.FrameData, f)
		}
		time.Sleep(10 * time.Duration(config.Defaults().Login.CompressQuietMs) * time.Millisecond)
		writeFrame(t, c, loginproto.FrameData, late)
	})
	c.send("i1 IDLE")
	c.readLine() // + idling
	for range bytes.Count(burst, []byte("\n")) {
		c.readLine()
	}
	before := c.wire.n.Load()
	if got := c.readLine(); got != string(late) {
		t.Fatalf("late line %q", got)
	}
	got := int(c.wire.n.Load() - before)
	if alone := frameRef(t, [][]byte{late}, true); got != alone {
		t.Fatalf("the line after the pause took %d bytes, alone it takes %d: the dictionary outlived the quiet stream", got, alone)
	}
}

func TestCompressDictionaryDroppedAtTheTaggedReply(t *testing.T) {
	m := &muxSession{dict: make([]byte, 0, compressDict)}
	if err := m.control(loginproto.ControlTagged); err != nil {
		t.Fatal(err)
	}
	if m.dict != nil {
		t.Fatal("the tagged-reply marker left the dictionary held")
	}
}

// An uncompressed session, which is every IMAP session that does not ask
// for COMPRESS, copies frames without allocating.
func TestMuxCopyAllocatesNothingPerFrame(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector empties sync.Pool at random")
	}
	const frames = 1000
	var stream bytes.Buffer
	chunk := fetchBody(4 << 10)[:4<<10]
	for range frames {
		writeFrame(t, &stream, loginproto.FrameData, chunk)
	}
	raw := stream.Bytes()
	m := &muxSession{s: &Server{opts: Options{Protocol: ProtocolIMAP}}, client: io.Discard}
	rd := bufio.NewReaderSize(bytes.NewReader(nil), 4096)
	allocs := testing.AllocsPerRun(5, func() {
		rd.Reset(bytes.NewReader(raw))
		m.demux = loginproto.NewDemux(rd)
		if err := m.pump(); err != io.EOF {
			t.Fatalf("pump: %v", err)
		}
	})
	if allocs > 2 {
		t.Fatalf("%v allocations for %d frames", allocs, frames)
	}
}

func TestCompressSecondCommandRefusedByTheLoginPod(t *testing.T) {
	s := compressServer(t, startMuxBackend(t, &muxBackend{reply: standardReply}, false), nil)
	c := loginSession(t, s)
	c.compress("c1")
	c.send("c2 COMPRESS DEFLATE")
	if got := c.readLine(); !strings.HasPrefix(got, "c2 NO [COMPRESSIONACTIVE]") {
		t.Fatalf("second COMPRESS answered %q", got)
	}
	c.send("f1 FETCH 2")
	if got := c.readReply("f1"); !strings.HasSuffix(got, "f1 OK done\r\n") {
		t.Fatalf("session after the refusal: %q", got)
	}
}

// A backend that does not know the multiplexed stream answers plain: the
// session is proxied as before.
func TestCompressOldBackendStaysPlain(t *testing.T) {
	pre := make(chan string, 1)
	b := &muxBackend{preamble: pre, reply: func(t *testing.T, c net.Conn, line string) {
		tag, _, _ := strings.Cut(line, " ")
		io.WriteString(c, "* 1 EXISTS\r\n"+tag+" OK plain\r\n") //nolint:errcheck
	}}
	s := compressServer(t, startMuxBackend(t, b, true), nil)
	c := loginSession(t, s)
	if p := <-pre; !strings.Contains(p, "\tMUX=1") {
		t.Errorf("the multiplexed stream was not offered: %q", p)
	}
	c.send("n1 NOOP")
	if got := c.readReply("n1"); got != "* 1 EXISTS\r\nn1 OK plain\r\n" {
		t.Fatalf("plain session got %q", got)
	}
}

func TestCompressNotOfferedWhenOff(t *testing.T) {
	pre := make(chan string, 1)
	s := compressServer(t, startMuxBackend(t, &muxBackend{preamble: pre}, true), nil)
	s.opts.CompressDeflate = false
	loginSession(t, s)
	if p := <-pre; strings.Contains(p, "MUX") {
		t.Errorf("compress_deflate off and the stream was still offered: %q", p)
	}
}

func TestCompressFrameOverTheBoundClosesTheSession(t *testing.T) {
	logs := captureLog(t)
	b := &muxBackend{reply: func(t *testing.T, c net.Conn, _ string) {
		h := []byte{loginproto.FrameData, 0, 0}
		binary.BigEndian.PutUint16(h[1:], loginproto.MaxFramePayload+1)
		c.Write(h) //nolint:errcheck
	}}
	s := compressServer(t, startMuxBackend(t, b, false), nil)
	c := loginSession(t, s)
	c.send("x1 NOOP")
	if line, err := c.rd.ReadString('\n'); err == nil {
		t.Fatalf("session went on after an oversized frame: %q", line)
	}
	if logs.count("level=WARN") != 1 || logs.count("multiplex frame over the bound") != 1 || logs.count("user=alice") == 0 {
		t.Errorf("no log line naming the user: %s", logs.b.String())
	}
}

// testGuard is a guard over a memory figure the test sets.
func testGuard(limit int64, held *atomic.Uint64) *memGuard {
	return &memGuard{limit: limit, held: held.Load, refresh: time.Second, share: config.Defaults().Login.CompressMemoryShare}
}

func (g *memGuard) recheck() { g.mu.Lock(); g.checked = time.Time{}; g.mu.Unlock() }

func TestCompressGuard(t *testing.T) {
	var held atomic.Uint64
	g := testGuard(1000, &held)
	for _, tc := range []struct {
		held uint64
		want bool
	}{{799, false}, {800, false}, {801, true}, {200, false}} {
		held.Store(tc.held)
		g.recheck()
		if got := g.refuse(); got != tc.want {
			t.Errorf("held %d of 1000: refuse %v, want %v", tc.held, got, tc.want)
		}
	}
	// Read at most once a second: a figure that changes in between is seen
	// at the next refresh, not at every command.
	held.Store(900)
	if g.refuse() {
		t.Error("the guard read memory again within a second")
	}
	var none *memGuard
	if none.refuse() {
		t.Error("a nil guard refused")
	}
}

// The share comes from compress_memory_share: at 0.5 a figure the default
// 0.8 lets through is refused.
func TestCompressGuardTakesTheConfiguredShare(t *testing.T) {
	var held atomic.Uint64
	g := testGuard(1000, &held)
	g.share = 0.5
	for _, tc := range []struct {
		held uint64
		want bool
	}{{500, false}, {501, true}, {700, true}} {
		held.Store(tc.held)
		g.recheck()
		if got := g.refuse(); got != tc.want {
			t.Errorf("held %d of 1000 at share 0.5: refuse %v, want %v", tc.held, got, tc.want)
		}
	}
}

func TestCompressGuardFromConfig(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	debug.SetMemoryLimit(math.MaxInt64)
	logs := captureLog(t)
	guardNoLimitOnce = sync.Once{}
	if g := newMemGuard(config.CompressMemoryGuardAuto, time.Second, 0.8); g != nil {
		t.Error("auto with no memory limit watches something")
	}
	if logs.count("watches nothing") != 1 {
		t.Errorf("no limit known and no Info line: %s", logs.b.String())
	}

	debug.SetMemoryLimit(512 << 20)
	if g := newMemGuard(config.CompressMemoryGuardAuto, time.Second, 0.8); g == nil || g.limit != 512<<20 {
		t.Errorf("auto under a 512 MiB limit: %+v", g)
	}
	if g := newMemGuard(config.CompressMemoryGuardDisabled, time.Second, 0.8); g != nil {
		t.Error("disabled still made a guard")
	}
}

// Refused by the guard, the session goes on uncompressed and may ask again
// once memory is back; a session already compressed is not touched.
func TestCompressGuardRefusesThenAcceptsAndSparesCompressedSessions(t *testing.T) {
	var held atomic.Uint64
	g := testGuard(1000, &held)
	s := compressServer(t, startMuxBackend(t, &muxBackend{reply: standardReply}, false), g)

	early := loginSession(t, s)
	if got := early.compress("c1"); !strings.HasPrefix(got, "c1 OK") {
		t.Fatalf("COMPRESS below the share answered %q", got)
	}

	held.Store(900)
	g.recheck()
	late := loginSession(t, s)
	if got := late.compress("c1"); !strings.HasPrefix(got, "c1 NO [LIMIT]") {
		t.Fatalf("COMPRESS above the share answered %q", got)
	}
	late.send("f1 FETCH 1")
	if got := late.readReply("f1"); !strings.HasSuffix(got, "f1 OK done\r\n") {
		t.Fatalf("refused session did not go on plain: %q", got)
	}

	early.send("f2 FETCH 8")
	if got := early.readReply("f2"); !strings.HasSuffix(got, "f2 OK done\r\n") {
		t.Fatalf("compressed session after the guard fired: %q", got)
	}

	held.Store(100)
	g.recheck()
	if got := late.compress("c2"); !strings.HasPrefix(got, "c2 OK") {
		t.Fatalf("COMPRESS after memory came back answered %q", got)
	}
	late.send("f3 FETCH 4")
	if got := late.readReply("f3"); !strings.HasSuffix(got, "f3 OK done\r\n") {
		t.Fatalf("session compressed on the second try: %q", got)
	}
}
