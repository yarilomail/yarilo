package mailboxbase_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// journalHeld is the exclusive journal hold the index has recorded so far:
// its count and summed seconds.
func journalHeld(b *testing.B) (uint64, float64) {
	b.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		b.Fatal(err)
	}
	var n uint64
	var sum float64
	for _, mf := range mfs {
		if !strings.HasSuffix(mf.GetName(), "fileindex_lock_hold_seconds") {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "mode" && l.GetValue() == "exclusive" {
					n += m.GetHistogram().GetSampleCount()
					sum += m.GetHistogram().GetSampleSum()
				}
			}
		}
	}
	return n, sum
}

// The journal hold a flag write to storage costs for a STORE of 10 000
// maildir messages, after the flags are committed: hold-ms is the exclusive
// hold summed over the write, holds how many it took, write-ms the write's
// own time.
func BenchmarkFlagsWrittenJournalHold10000(b *testing.B) {
	const count = 10000
	box, f := openBox(b, "bench@example.com")
	writes := make([]mailbox.FlagWrite, 0, count)
	var metas []*mailbox.MessageMeta
	for i := 0; i < count; i++ {
		body := fmt.Sprintf("From: a@b\r\nSubject: m%d\r\n\r\nbody\r\n", i)
		uid, err := box.Index().AllocateUID(f.ID)
		if err != nil {
			b.Fatal(err)
		}
		saved, vsize, guid, err := box.Store().Save("INBOX", strings.NewReader(body), uid, int64(len(body)), nil, nil, [16]byte{})
		if err != nil {
			b.Fatal(err)
		}
		m := &mailbox.MessageMeta{UID: uid, Size: uint32(len(body)), VSize: vsize, GUID: guid}
		if err := box.RecordDelivered(f, "INBOX", saved, m); err != nil {
			b.Fatal(err)
		}
		metas = append(metas, m)
	}
	b.ResetTimer()
	for it := 0; it < b.N; it++ {
		b.StopTimer()
		flag := `\Seen`
		if it%2 == 1 {
			flag = `\Flagged`
		}
		tx, err := box.Index().Begin(f.ID)
		if err != nil {
			b.Fatal(err)
		}
		for _, m := range metas {
			tx.UpdateFlags(m.UID, mailbox.FlagsUpdate{Mode: mailbox.FlagsSet, Flags: []string{flag}})
		}
		if _, err := tx.Commit(); err != nil {
			b.Fatal(err)
		}
		writes = writes[:0]
		for _, m := range metas {
			name, err := box.MessagePath("INBOX", m)
			if err != nil {
				b.Fatal(err)
			}
			writes = append(writes, mailbox.FlagWrite{UID: m.UID, Filename: name, Flags: []string{flag}})
		}
		n0, s0 := journalHeld(b)
		b.StartTimer()
		start := time.Now()
		res := box.WriteFlags(f, "INBOX", writes)
		took := time.Since(start)
		b.StopTimer()
		n1, s1 := journalHeld(b)
		if len(res) != count {
			b.Fatalf("%d results", len(res))
		}
		b.ReportMetric((s1-s0)*1000, "hold-ms")
		b.ReportMetric(float64(n1-n0), "holds")
		b.ReportMetric(float64(took.Milliseconds()), "write-ms")
		b.StartTimer()
	}
}
