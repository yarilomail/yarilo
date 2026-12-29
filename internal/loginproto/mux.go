package loginproto

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// The multiplexed backend stream: what an IMAP backend writes to a login pod
// that offered MUX in the preamble, so the login pod can compress for the
// client (COMPRESS=DEFLATE, RFC 4978) while the backend parses the command.
// Every write of the session is a data frame; the side channel carries what
// the login pod needs and cannot see in the data: a COMPRESS to answer, and
// where a tagged reply ends.
//
// Frame: one type byte, the payload length as two bytes big-endian, the
// payload. A plain stream starts with '*', so the first byte also tells the
// login pod whether the backend took the offer.
const (
	FrameData    byte = 0x00
	FrameControl byte = 0x01

	frameHeader = 3

	// MaxFramePayload bounds one frame's payload: a longer one closes the
	// session.
	MaxFramePayload = 16 << 10
)

// Side-channel messages.
const (
	// ControlCompress, followed by a space and the command's tag, hands a
	// COMPRESS DEFLATE the backend has checked to the login pod, which answers
	// the tag.
	ControlCompress = "COMPRESS"
	// ControlTagged, followed by a space and the tag, says a tagged reply has
	// been written: the login pod resets the compression dictionary there and
	// takes the command off its list of commands in flight.
	ControlTagged = "TAGGED"
	// ControlResumeOK, followed by a space and the snapshot version, is the
	// first frame of a stream whose backend can resume a session from a
	// snapshot; after a resume it says the session is restored.
	ControlResumeOK = "RESUME-OK"
	// ControlView comes before untagged data that changes the client's view;
	// the view stays open until the next ControlSnap.
	ControlView = "VIEW"
	// ControlSnapPart, followed by a space and base64, is a part of a snapshot
	// that goes on in the next frame.
	ControlSnapPart = "SNAP+"
	// ControlSnap, followed by a space and base64, is the last (or only) part
	// of a snapshot; it closes an open view.
	ControlSnap = "SNAP"
	// ControlNoSnap, followed by a space and a reason, says the session can
	// not be resumed from here on, until the next snapshot.
	ControlNoSnap = "NOSNAP"
	// ControlFetchMsg, followed by a space and a UID, comes before the
	// FETCH reply of that message when the command fetches sections (which
	// go out as literals), so a break in that reply can be continued.
	ControlFetchMsg = "LIT"
	// ControlDone follows the last line of each reply of a POP3 or ManageSieve
	// backend, its greeting included: there the session can leave the
	// backend, and the command it answered is done (docs-internal#652 §3).
	ControlDone = "DONE"
)

// SnapshotVersion is the snapshot format this build writes and reads.
const SnapshotVersion = 1

// Reasons in a ControlNoSnap frame.
const (
	NoSnapTooLarge = "too_large"
	NoSnapNoModSeq = "no_modseq"
	NoSnapPassword = "password"
)

// ErrFrameTooLong is a frame whose payload is over MaxFramePayload.
var ErrFrameTooLong = errors.New("loginproto: multiplex frame over the bound")

// ErrBadFrame is a frame of no known type.
var ErrBadFrame = errors.New("loginproto: unknown multiplex frame type")

// framePool holds the buffers a frame is assembled in, so it goes out in one
// write and a quiet session holds none.
var framePool = sync.Pool{New: func() any {
	b := make([]byte, 0, frameHeader+MaxFramePayload)
	return &b
}}

// muxWriter writes frames to w; one frame is written whole, under mu, since
// IDLE updates and the command loop write from different goroutines.
type muxWriter struct {
	mu sync.Mutex
	w  io.Writer
	// skipping is how many more data bytes are dropped (SkipData), and
	// discarding drops every data byte until it is turned off (DiscardData).
	skipping   int64
	discarding bool
}

func (m *muxWriter) skip(n int64) {
	m.mu.Lock()
	m.skipping, m.discarding = n, false
	m.mu.Unlock()
}

func (m *muxWriter) discard(on bool) {
	m.mu.Lock()
	m.discarding = on
	m.mu.Unlock()
}

func (m *muxWriter) writeFrame(typ byte, p []byte) error {
	bp, _ := framePool.Get().(*[]byte)
	defer framePool.Put(bp)
	b := appendFrame((*bp)[:0], typ, p)
	_, err := m.w.Write(b)
	*bp = b[:0]
	return err
}

func appendFrame(b []byte, typ byte, p []byte) []byte {
	n := len(b)
	b = append(b, typ, 0, 0)
	binary.BigEndian.PutUint16(b[n+1:], uint16(len(p))) //nolint:gosec // bounded by MaxFramePayload
	return append(b, p...)
}

// data writes p as data frames of at most MaxFramePayload each.
func (m *muxWriter) data(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	if m.discarding {
		return len(p), nil
	}
	if m.skipping > 0 {
		d := int(min(int64(len(p)), m.skipping))
		m.skipping -= int64(d)
		n, p = d, p[d:]
	}
	for len(p) > 0 {
		chunk := p[:min(len(p), MaxFramePayload)]
		if err := m.writeFrame(FrameData, chunk); err != nil {
			return n, err
		}
		n += len(chunk)
		p = p[len(chunk):]
	}
	return n, nil
}

// dataControl writes p as data frames, then the control frames msgs. The last
// data frame and msgs go in one write: no break falls between them (#3078).
func (m *muxWriter) dataControl(p []byte, msgs ...string) error {
	size := 0
	for _, msg := range msgs {
		if len(msg) > MaxFramePayload {
			return ErrFrameTooLong
		}
		size += frameHeader + len(msg)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.discarding:
		p = nil
	case m.skipping > 0:
		d := int(min(int64(len(p)), m.skipping))
		m.skipping -= int64(d)
		p = p[d:]
	}
	for len(p) > MaxFramePayload {
		if err := m.writeFrame(FrameData, p[:MaxFramePayload]); err != nil {
			return err
		}
		p = p[MaxFramePayload:]
	}
	b := make([]byte, 0, frameHeader+len(p)+size)
	if len(p) > 0 {
		b = appendFrame(b, FrameData, p)
	}
	for _, msg := range msgs {
		b = appendFrame(b, FrameControl, []byte(msg))
	}
	if len(b) == 0 {
		return nil
	}
	_, err := m.w.Write(b)
	return err
}

func (m *muxWriter) control(msg string) error {
	if len(msg) > MaxFramePayload {
		return ErrFrameTooLong
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writeFrame(FrameControl, []byte(msg))
}

// Demux reads a multiplexed backend stream on the login pod's side.
type Demux struct {
	rd *bufio.Reader
	// left is the rest of a data frame the caller has not taken yet.
	left int
	h    [frameHeader]byte
}

// NewDemux reads frames from rd.
func NewDemux(rd *bufio.Reader) *Demux { return &Demux{rd: rd} }

// IsMuxed reports whether a backend stream whose first byte is b is
// multiplexed: a plain IMAP stream starts with an untagged response.
func IsMuxed(b byte) bool { return b == FrameData || b == FrameControl }

// Next reads the next frame header and says what it is. For a data frame the
// payload is read with Data or Skip; for a control frame Next returns the
// message.
func (d *Demux) Next() (typ byte, n int, control string, err error) {
	if d.left > 0 {
		if _, err := d.rd.Discard(d.left); err != nil {
			return 0, 0, "", err
		}
		d.left = 0
	}
	h := d.h[:]
	if _, err := io.ReadFull(d.rd, h); err != nil {
		return 0, 0, "", err
	}
	n = int(binary.BigEndian.Uint16(h[1:]))
	if n > MaxFramePayload {
		return 0, 0, "", fmt.Errorf("%w: %d bytes", ErrFrameTooLong, n)
	}
	switch h[0] {
	case FrameData:
		d.left = n
		return FrameData, n, "", nil
	case FrameControl:
		b := make([]byte, n)
		if _, err := io.ReadFull(d.rd, b); err != nil {
			return 0, 0, "", err
		}
		return FrameControl, n, string(b), nil
	}
	return 0, 0, "", fmt.Errorf("%w %#x", ErrBadFrame, h[0])
}

// Data reads the current data frame's payload into p, which must hold it.
func (d *Demux) Data(p []byte) ([]byte, error) {
	if len(p) < d.left {
		return nil, io.ErrShortBuffer
	}
	p = p[:d.left]
	_, err := io.ReadFull(d.rd, p)
	d.left = 0
	return p, err
}

// Buffered reports whether more of the stream has already arrived.
func (d *Demux) Buffered() bool { return d.left > 0 || d.rd.Buffered() > 0 }

// Wait waits for the next byte of the stream without taking it: under a read
// deadline, a timeout takes nothing and the stream can be read on after it.
func (d *Demux) Wait() error {
	_, err := d.rd.Peek(1)
	return err
}

// ReadLine reads data frames up to and including a LF, for the greeting the
// login pod reads before it proxies. A control frame there is an error.
func (d *Demux) ReadLine(maxLen int) (string, error) {
	return d.ReadLineWith(maxLen, nil)
}

// ReadLineWith is ReadLine that hands control frames before the line to
// onControl, which may refuse them; nil refuses every one.
func (d *Demux) ReadLineWith(maxLen int, onControl func(msg string) error) (string, error) {
	var line []byte
	for {
		if d.left == 0 {
			typ, _, msg, err := d.Next()
			if err != nil {
				return "", err
			}
			if typ != FrameData {
				if onControl == nil || len(line) > 0 {
					return "", fmt.Errorf("loginproto: control %q before the greeting", msg)
				}
				if err := onControl(msg); err != nil {
					return "", err
				}
			}
			continue
		}
		b, err := d.rd.ReadByte()
		if err != nil {
			return "", err
		}
		d.left--
		line = append(line, b)
		if b == '\n' {
			return string(line), nil
		}
		if len(line) >= maxLen {
			return "", fmt.Errorf("loginproto: greeting over %d bytes", maxLen)
		}
	}
}
