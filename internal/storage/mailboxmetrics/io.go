package mailboxmetrics

import (
	"io"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	dto "github.com/prometheus/client_model/go"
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
// time inside its reads, and records them as one body_read when it is closed.
// The time the caller takes between two reads is not in it.
func CountedBody(driver string, opened time.Duration, rc io.ReadCloser) io.ReadCloser {
	return &countedBody{rc: rc, driver: driver, took: opened}
}

type countedBody struct {
	rc     io.ReadCloser
	driver string
	once   sync.Once
	took   time.Duration
	n      int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := b.rc.Read(p)
	b.took += time.Since(start)
	b.n += int64(n)
	return n, err
}

func (b *countedBody) Close() error {
	err := b.rc.Close()
	b.once.Do(func() { ObserveIO(b.driver, OpBodyRead, b.took, b.n) })
	return err
}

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
