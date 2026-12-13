package login

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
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

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

func writeFrame(t *testing.T, w io.Writer, typ byte, p []byte) {
	t.Helper()
	h := []byte{typ, 0, 0}
	binary.BigEndian.PutUint16(h[1:], uint16(len(p))) //nolint:gosec
	if _, err := w.Write(append(h, p...)); err != nil {
		t.Errorf("backend write: %v", err)
	}
}

// muxBackend is a backend that took the multiplexed stream: it greets in a
// data frame and answers each command line the script names.
type muxBackend struct {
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
	go s.handleConn(srv)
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
	return &Server{
		opts: testOpts(Options{
			Protocol:        ProtocolIMAP,
			AuthAddr:        startOKAuth(t),
			BackendAddr:     backend,
			CompressDeflate: true,
		}),
		sessions: make(map[string][]*liveSession),
		guard:    guard,
	}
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

func TestCompressDictionaryHeldOnlyWithinAReply(t *testing.T) {
	var frames bytes.Buffer
	body := fetchBody(10 << 10)
	m := &muxSession{s: &Server{opts: Options{Protocol: ProtocolIMAP}}, on: true}
	var out bytes.Buffer
	client, peer := net.Pipe()
	t.Cleanup(func() { client.Close(); peer.Close() }) //nolint:errcheck
	go io.Copy(&out, peer)                             //nolint:errcheck
	m.client = client

	// IDLE: a session waiting holds no dictionary.
	if m.dict != nil {
		t.Fatal("a session that has sent nothing holds a dictionary")
	}

	// Two frames arrive together: the first keeps the dictionary for the
	// second, which finds the stream quiet and drops it.
	writeFrame(t, &frames, loginproto.FrameData, body[:4096])
	writeFrame(t, &frames, loginproto.FrameData, body[4096:8192])
	m.demux = loginproto.NewDemux(bufio.NewReaderSize(&frames, 64<<10))
	step := func() {
		t.Helper()
		if _, _, _, err := m.demux.Next(); err != nil {
			t.Fatalf("next: %v", err)
		}
		bp := payloadPool.Get().(*[]byte)
		defer payloadPool.Put(bp)
		p, err := m.demux.Data(*bp)
		if err != nil {
			t.Fatalf("data: %v", err)
		}
		if err := m.deflate(p); err != nil {
			t.Fatalf("deflate: %v", err)
		}
	}
	step()
	if m.dict == nil || cap(m.dict) != compressDict {
		t.Fatalf("with more queued the dictionary is %d/%d bytes, want a %d-byte buffer", len(m.dict), cap(m.dict), compressDict)
	}
	step()
	if m.dict != nil {
		t.Fatal("the stream went quiet and the dictionary is still held")
	}

	// An untagged response in IDLE takes a buffer for itself and drops it.
	writeFrame(t, &frames, loginproto.FrameData, []byte("* 3 EXISTS\r\n"))
	step()
	if m.dict != nil {
		t.Fatal("an untagged response in IDLE left a dictionary held")
	}

	// The tagged-reply marker drops it too.
	m.dict = make([]byte, 0, compressDict)
	if err := m.control(loginproto.ControlTagged); err != nil {
		t.Fatal(err)
	}
	if m.dict != nil {
		t.Fatal("the tagged-reply marker left the dictionary held")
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
	if logs.count("multiplex frame over the bound") != 1 || logs.count("user=alice") == 0 {
		t.Errorf("no log line naming the user: %s", logs.b.String())
	}
}

// testGuard is a guard over a memory figure the test sets.
func testGuard(limit int64, held *atomic.Uint64) *memGuard {
	return &memGuard{limit: limit, held: held.Load}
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

func TestCompressGuardFromConfig(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	debug.SetMemoryLimit(math.MaxInt64)
	logs := captureLog(t)
	guardNoLimitOnce = sync.Once{}
	if g := newMemGuard(config.CompressMemoryGuardAuto); g != nil {
		t.Error("auto with no memory limit watches something")
	}
	if logs.count("watches nothing") != 1 {
		t.Errorf("no limit known and no Info line: %s", logs.b.String())
	}

	debug.SetMemoryLimit(512 << 20)
	if g := newMemGuard(config.CompressMemoryGuardAuto); g == nil || g.limit != 512<<20 {
		t.Errorf("auto under a 512 MiB limit: %+v", g)
	}
	if g := newMemGuard(config.CompressMemoryGuardDisabled); g != nil {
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
