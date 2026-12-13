package login

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/flate"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// COMPRESS=DEFLATE (RFC 4978) on IMAP. The backend parses the command and
// hands it over the multiplexed stream's side channel; this pod answers the
// tag, compresses what it sends the client and decompresses what it reads.
//
// Each block is deflated statelessly with the previous data of the same reply
// as its dictionary: a fixed buffer taken at a reply's first block and
// dropped at the tagged reply or when the stream goes quiet, so a session in
// IDLE holds nothing. What has arrived is compressed at once, never held back
// for more.

const (
	// compressDict is the dictionary buffer: the most StatelessDeflate reads.
	compressDict = 8 << 10
	// compressMemoryShare is the share of the memory limit above which the
	// guard refuses COMPRESS.
	compressMemoryShare = 0.8
	// guardRefresh is how often the guard reads the runtime's memory.
	guardRefresh = time.Second
)

var (
	compressSessions = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "compress_sessions",
		Help:      "Proxied sessions with COMPRESS=DEFLATE active.",
	}, []string{"protocol"})
	compressRefused = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "compress_refused_total",
		Help:      "COMPRESS commands this pod refused, by reason (memory: the memory guard; active: compression already on).",
	}, []string{"protocol", "reason"})
	compressBytes = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "yarilo",
		Subsystem: "login",
		Name:      "compress_bytes_total",
		Help:      "Bytes into the compressor (in) and out of it to clients (out).",
	}, []string{"protocol", "direction"})
)

// compressOffered: this pod offers the multiplexed stream, the only way the
// backend can hand it a COMPRESS.
func (s *Server) compressOffered() bool {
	return s.opts.CompressDeflate && (s.opts.Protocol == ProtocolIMAP || s.opts.Protocol == ProtocolIMAPS)
}

// memGuard refuses COMPRESS while the memory the Go runtime holds is above
// compressMemoryShare of the memory limit. Nil watches nothing.
type memGuard struct {
	limit int64
	held  func() uint64

	mu      sync.Mutex
	checked time.Time
	over    bool
}

var guardNoLimitOnce sync.Once

// newMemGuard is the guard compress_memory_guard asks for: nil when disabled,
// and when no memory limit is known, which is said once.
func newMemGuard(mode string) *memGuard {
	if mode == config.CompressMemoryGuardDisabled {
		return nil
	}
	limit := debug.SetMemoryLimit(-1)
	if limit <= 0 || limit == math.MaxInt64 {
		guardNoLimitOnce.Do(func() {
			slog.Info("login: compress memory guard watches nothing: no memory limit is set")
		})
		return nil
	}
	return &memGuard{limit: limit, held: runtimeHeld}
}

// runtimeHeld is the memory the Go runtime holds from the OS, what its
// memory limit counts.
func runtimeHeld() uint64 {
	s := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(s)
	return s[0].Value.Uint64() - s[1].Value.Uint64()
}

func (g *memGuard) refuse() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if now := time.Now(); now.Sub(g.checked) >= guardRefresh {
		g.checked = now
		g.over = float64(g.held()) > compressMemoryShare*float64(g.limit)
	}
	return g.over
}

var (
	payloadPool = sync.Pool{New: func() any {
		b := make([]byte, loginproto.MaxFramePayload)
		return &b
	}}
	deflatedPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}
)

// errUnknownControl is a side-channel message this pod does not know.
var errUnknownControl = errors.New("unknown multiplex control message")

// muxSession is one proxied session on a multiplexed backend stream.
type muxSession struct {
	s      *Server
	user   string
	client io.Writer
	demux  *loginproto.Demux
	// backend bounds the wait that tells a quiet stream from a reply still
	// arriving.
	backend interface{ SetReadDeadline(time.Time) error }

	// inflating: the client compresses from the next byte it sends; set
	// before the tagged OK goes out, so no compressed byte is read as plain.
	inflating atomic.Bool

	on   bool   // compressing to the client (backend-to-client goroutine only)
	dict []byte // nil between replies

	// bytesIn and bytesOut are the session's byte counters, looked up once
	// when compression starts and added to at every block.
	bytesIn, bytesOut prometheus.Counter
}

// compressQuiet is how long the backend may send nothing before its stream
// counts as quiet and the dictionary is dropped: a reply's frames follow one
// another far closer than this.
const compressQuiet = 20 * time.Millisecond

// proxyMux proxies a session whose backend took the multiplexed stream.
func (s *Server) proxyMux(clientRd *bufio.Reader, client net.Conn, bs *backendSession, user string) {
	m := &muxSession{s: s, user: user, client: client, demux: bs.demux, backend: bs.conn}
	in := &inboundReader{rd: clientRd, inflating: &m.inflating}
	defer in.close()
	biProxyWith(func() {
		m.end(m.pump())
		halfClose(client)
	}, in, bs.conn, func() { bs.conn.Close() })
}

// end logs how the stream ended and takes the session off the gauge. A
// warning is for what this pod refused; a stream that just ended is not one.
func (m *muxSession) end(err error) {
	proto := string(m.s.opts.Protocol)
	switch {
	case errors.Is(err, loginproto.ErrFrameTooLong), errors.Is(err, loginproto.ErrBadFrame),
		errors.Is(err, errUnknownControl):
		slog.Warn("login: multiplexed stream refused, closing the session", "user", m.user, "err", err)
	default:
		slog.Debug("login: multiplexed session ended", "user", m.user, "err", err)
	}
	if m.on {
		compressSessions.WithLabelValues(proto).Dec()
	}
}

// pump carries the backend's frames to the client until the stream ends.
func (m *muxSession) pump() error {
	for {
		if err := m.awaitQuiet(); err != nil {
			return err
		}
		typ, _, msg, err := m.demux.Next()
		if err != nil {
			return err
		}
		if typ == loginproto.FrameControl {
			if err := m.control(msg); err != nil {
				return err
			}
			continue
		}
		bp, _ := payloadPool.Get().(*[]byte)
		p, err := m.demux.Data(*bp)
		if err == nil {
			if m.on {
				err = m.deflate(p)
			} else {
				_, err = m.client.Write(p)
			}
		}
		payloadPool.Put(bp)
		if err != nil {
			return err
		}
	}
}

// awaitQuiet drops the dictionary once the backend has sent nothing for
// compressQuiet. Only while one is held: otherwise the read just blocks.
func (m *muxSession) awaitQuiet() error {
	if m.dict == nil || m.demux.Buffered() {
		return nil
	}
	if err := m.backend.SetReadDeadline(time.Now().Add(compressQuiet)); err != nil {
		return err
	}
	err := m.demux.Wait()
	if rerr := m.backend.SetReadDeadline(time.Time{}); rerr != nil {
		return rerr
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		m.dict = nil
		return nil
	}
	return err
}

func (m *muxSession) control(msg string) error {
	switch {
	case msg == loginproto.ControlTagged:
		m.dict = nil
		return nil
	case strings.HasPrefix(msg, loginproto.ControlCompress+" "):
		return m.compress(strings.TrimPrefix(msg, loginproto.ControlCompress+" "))
	}
	return fmt.Errorf("%w %q", errUnknownControl, msg)
}

// compress answers a COMPRESS DEFLATE the backend handed over.
func (m *muxSession) compress(tag string) error {
	proto := string(m.s.opts.Protocol)
	if m.on {
		compressRefused.WithLabelValues(proto, "active").Inc()
		err := m.deflate([]byte(tag + " NO [COMPRESSIONACTIVE] DEFLATE active via COMPRESS\r\n"))
		m.dict = nil // the backend marks no tagged reply for COMPRESS
		return err
	}
	if m.s.guard.refuse() {
		compressRefused.WithLabelValues(proto, "memory").Inc()
		slog.Info("login: COMPRESS refused by the memory guard", "user", m.user)
		_, err := io.WriteString(m.client, tag+" NO [LIMIT] Server is short of memory, going on uncompressed\r\n")
		return err
	}
	m.inflating.Store(true)
	if _, err := io.WriteString(m.client, tag+" OK DEFLATE active\r\n"); err != nil {
		return err
	}
	m.on = true
	m.bytesIn = compressBytes.WithLabelValues(proto, "in")
	m.bytesOut = compressBytes.WithLabelValues(proto, "out")
	compressSessions.WithLabelValues(proto).Inc()
	return nil
}

// deflate compresses p for the client with the reply's previous data as the
// dictionary, and keeps p in it for the reply's next block.
func (m *muxSession) deflate(p []byte) error {
	if m.dict == nil {
		m.dict = make([]byte, 0, compressDict)
	}
	out, _ := deflatedPool.Get().(*bytes.Buffer)
	defer deflatedPool.Put(out)
	out.Reset()
	if err := flate.StatelessDeflate(out, p, false, m.dict); err != nil {
		return err
	}
	m.bytesIn.Add(float64(len(p)))
	m.bytesOut.Add(float64(out.Len()))
	if _, err := m.client.Write(out.Bytes()); err != nil {
		return err
	}
	m.keep(p)
	return nil
}

// keep appends p to the dictionary within its fixed size.
func (m *muxSession) keep(p []byte) {
	if len(p) >= compressDict {
		m.dict = m.dict[:compressDict]
		copy(m.dict, p[len(p)-compressDict:])
		return
	}
	if over := len(m.dict) + len(p) - compressDict; over > 0 {
		copy(m.dict, m.dict[over:])
		m.dict = m.dict[:len(m.dict)-over]
	}
	m.dict = append(m.dict, p...)
}

// inboundReader reads what the client sends: plain until COMPRESS is
// answered, inflated from then on. A read that was waiting when the tagged OK
// went out returns bytes the client sent after it, so they are inflated too.
type inboundReader struct {
	rd        io.Reader
	inflating *atomic.Bool
	fr        io.ReadCloser
}

func (r *inboundReader) Read(p []byte) (int, error) {
	if r.fr != nil {
		return r.fr.Read(p)
	}
	if r.inflating.Load() {
		r.fr = flate.NewReader(r.rd)
		return r.fr.Read(p)
	}
	n, err := r.rd.Read(p)
	if n > 0 && r.inflating.Load() {
		r.fr = flate.NewReader(io.MultiReader(bytes.NewReader(bytes.Clone(p[:n])), r.rd))
		return r.fr.Read(p)
	}
	return n, err
}

func (r *inboundReader) close() {
	if r.fr != nil {
		r.fr.Close() //nolint:errcheck
	}
}
