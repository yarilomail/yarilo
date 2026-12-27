package telemetry

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// What the kernel counts for this process's reads and writes (#3038). It
// is read at scrape time, so it needs no change in the code that reads and
// writes. Where the kernel gives no such figure, the metric is not there.
var (
	processReadBytesDesc = prometheus.NewDesc("yarilo_process_disk_read_bytes_total",
		"Bytes this process caused to be read from storage, from the kernel's accounting (Linux read_bytes in /proc/self/io; page cache hits are not in it). Not exported where the kernel counts blocks and no bytes (FreeBSD).",
		nil, nil)
	processWriteBytesDesc = prometheus.NewDesc("yarilo_process_disk_write_bytes_total",
		"Bytes this process caused to be written to storage, from the kernel's accounting (Linux write_bytes in /proc/self/io). Not exported where the kernel counts blocks and no bytes (FreeBSD).",
		nil, nil)
	processReadOpsDesc = prometheus.NewDesc("yarilo_process_read_ops_total",
		"Read operations of this process from the kernel's accounting. Linux: read system calls on every file and socket (syscr in /proc/self/io). FreeBSD: block reads from the file system (ru_inblock), the only figure its kernel gives.",
		nil, nil)
	processWriteOpsDesc = prometheus.NewDesc("yarilo_process_write_ops_total",
		"Write operations of this process from the kernel's accounting. Linux: write system calls on every file and socket (syscw in /proc/self/io). FreeBSD: block writes to the file system (ru_oublock), the only figure its kernel gives.",
		nil, nil)
)

// processIO is what readProcessIO found; a bytes field is negative when the
// kernel does not give it.
type processIO struct {
	readBytes, writeBytes int64
	readOps, writeOps     int64
}

// processIOCollector exports the kernel's accounting of this process.
type processIOCollector struct {
	read func() (processIO, error)
}

func (processIOCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- processReadBytesDesc
	ch <- processWriteBytesDesc
	ch <- processReadOpsDesc
	ch <- processWriteOpsDesc
}

func (c processIOCollector) Collect(ch chan<- prometheus.Metric) {
	io, err := c.read()
	if err != nil {
		return
	}
	if io.readBytes >= 0 {
		ch <- prometheus.MustNewConstMetric(processReadBytesDesc, prometheus.CounterValue, float64(io.readBytes))
	}
	if io.writeBytes >= 0 {
		ch <- prometheus.MustNewConstMetric(processWriteBytesDesc, prometheus.CounterValue, float64(io.writeBytes))
	}
	ch <- prometheus.MustNewConstMetric(processReadOpsDesc, prometheus.CounterValue, float64(io.readOps))
	ch <- prometheus.MustNewConstMetric(processWriteOpsDesc, prometheus.CounterValue, float64(io.writeOps))
}

// registerProcessIO puts the collector on reg once; a second register of the
// same registry is not an error.
func registerProcessIO(reg prometheus.Registerer) {
	if !processIOSupported {
		return
	}
	err := reg.Register(processIOCollector{read: readProcessIO})
	var dup prometheus.AlreadyRegisteredError
	if err != nil && !errors.As(err, &dup) {
		panic(err)
	}
}
