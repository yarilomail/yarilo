package mailboxmetrics

import (
	"io"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	dto "github.com/prometheus/client_model/go"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The storage operations whose disk cost is measured (#3038). The label set
// is the driver and the operation only: no user, no folder.
const (
	OpBodyRead     = "body_read"           // a message body read for a client
	OpMessageWrite = "message_write"       // a new message written to its file
	OpFsync        = "fsync"               // a file or directory synced to the volume
	OpIndexJournal = "index_journal_write" // a write to a folder's index journal
)

var (
	ioSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mailbox_io_seconds",
		Help:    "Time in one storage operation, by driver and operation: body_read (the open and the time inside the reads of one message body, not the time the reader waited for its caller), message_write, fsync (file or directory) and index_journal_write.",
		Buckets: prometheus.ExponentialBuckets(0.00001, 4, 11), // 10us .. ~10s
	}, []string{"driver", "op"})

	ioBytes = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_io_bytes_total",
		Help: "Bytes one storage operation read or wrote, by driver and operation: body_read, message_write and index_journal_write. An fsync moves no bytes of its own and has no series here.",
	}, []string{"driver", "op"})
)

// ObserveIO records one operation that took d and moved n bytes; n < 0 says
// the operation moves no bytes of its own.
func ObserveIO(driver, op string, d time.Duration, n int64) {
	ioSeconds.WithLabelValues(driver, op).Observe(d.Seconds())
	if n >= 0 {
		ioBytes.WithLabelValues(driver, op).Add(float64(n))
	}
}

// TimeFsync runs sync, one fsync of a file or a directory, and records it.
func TimeFsync(driver string, sync func() error) error {
	start := time.Now()
	err := sync()
	ObserveIO(driver, OpFsync, time.Since(start), -1)
	return err
}

// CountedBody counts the bytes of a message body read for a client and the
// time inside its reads, Read and ReadAt alike, and records them as one
// body_read when it is closed. The time the caller takes between two reads
// is not in it. The body keeps what rc offers beyond a stream: random access
// with its size (mailbox.RangeReader) and a size that can fail
// (mailbox.SizeReader), and offers neither when rc does not (#3038).
func CountedBody(driver string, opened time.Duration, rc io.ReadCloser) io.ReadCloser {
	b := &countedBody{rc: rc, driver: driver, took: opened}
	rr, ranged := rc.(mailbox.RangeReader)
	sr, sized := rc.(mailbox.SizeReader)
	switch {
	case ranged && sized:
		return &rangedSizedBody{rangedBody{b, rr}, sr}
	case ranged:
		return &rangedBody{b, rr}
	case sized:
		return &sizedBody{b, sr}
	}
	return b
}

type countedBody struct {
	rc     io.ReadCloser
	driver string
	once   sync.Once
	mu     sync.Mutex
	took   time.Duration
	n      int64
}

func (b *countedBody) count(start time.Time, n int) {
	b.mu.Lock()
	b.took += time.Since(start)
	b.n += int64(n)
	b.mu.Unlock()
}

func (b *countedBody) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := b.rc.Read(p)
	b.count(start, n)
	return n, err
}

func (b *countedBody) Close() error {
	err := b.rc.Close()
	b.once.Do(func() {
		b.mu.Lock()
		took, n := b.took, b.n
		b.mu.Unlock()
		ObserveIO(b.driver, OpBodyRead, took, n)
	})
	return err
}

// rangedBody is a counted body with random access.
type rangedBody struct {
	*countedBody
	rr mailbox.RangeReader
}

func (b *rangedBody) ReadAt(p []byte, off int64) (int, error) {
	start := time.Now()
	n, err := b.rr.ReadAt(p, off)
	b.count(start, n)
	return n, err
}

func (b *rangedBody) Size() int64 { return b.rr.Size() }

// sizedBody is a counted body whose size can fail to be known.
type sizedBody struct {
	*countedBody
	sr mailbox.SizeReader
}

func (b *sizedBody) SizeErr() (int64, error) { return b.sr.SizeErr() }

type rangedSizedBody struct {
	rangedBody
	sr mailbox.SizeReader
}

func (b *rangedSizedBody) SizeErr() (int64, error) { return b.sr.SizeErr() }

// IOCount is what the counters hold for a driver and an operation: the bytes
// and the number of observations of its histogram. For the tests that assert
// an operation was measured.
func IOCount(driver, op string) (bytes float64, observations uint64) {
	m := &dto.Metric{}
	if err := ioBytes.WithLabelValues(driver, op).Write(m); err == nil {
		bytes = m.GetCounter().GetValue()
	}
	h := &dto.Metric{}
	if obs, ok := ioSeconds.WithLabelValues(driver, op).(prometheus.Metric); ok && obs.Write(h) == nil {
		observations = h.GetHistogram().GetSampleCount()
	}
	return bytes, observations
}

// TimedWriter counts the bytes written to w and the time inside the writes,
// for a write fed from a stream: the time spent reading the stream is not in
// it.
type TimedWriter struct {
	W    io.Writer
	N    int64
	Took time.Duration
}

func (t *TimedWriter) Write(p []byte) (int, error) {
	start := time.Now()
	n, err := t.W.Write(p)
	t.Took += time.Since(start)
	t.N += int64(n)
	return n, err
}

// Observe records the writes as one operation of driver.
func (t *TimedWriter) Observe(driver, op string) { ObserveIO(driver, op, t.Took, t.N) }
