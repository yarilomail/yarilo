//go:build flatcurve

package ftsbench

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/yarilomail/yarilo/v2/internal/fts/flatcurve"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/ftsservice"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const benchUser = "bench@example.com"

// The folder's own GUID, filled once it is opened: a hit resolves through the
// per-user GUID store, which records what the mail index stamped (#1986).
var benchMbox = fts.MailboxRef{Name: "INBOX", UIDValidity: 1}

// benchCopies is the second folder, used only when Config.CopyEvery is set.
var benchCopies = fts.MailboxRef{Name: "Copies", UIDValidity: 1}

// Config parameterises a run. Root is the mail root - point it at an NFS
// volume in the sandbox to measure real-storage behaviour.
type Config struct {
	Root       string
	Corpus     int
	HitEvery   int
	Iterations int // SEARCH repetitions for the latency percentiles
	// CopyEvery copies one message in N into a second folder, which is where
	// the two schemes differ: one document with its terms, or a second one.
	CopyEvery int
}

// Run generates the corpus under cfg.Root, indexes it, and measures the
// index-backed SEARCH against the brute-force scan. The returned Report holds
// the two acceptance axes (latency, index size) plus throughput.
func Run(cfg Config) (Report, error) {
	if cfg.Corpus <= 0 {
		cfg.Corpus = 2000
	}
	if cfg.Iterations <= 0 {
		cfg.Iterations = 50
	}
	corpus := Generate(cfg.Corpus, cfg.HitEvery)

	resolver := &mailbox.Resolver{Root: cfg.Root, HomeTemplate: "%d/%n"}
	info, err := resolver.UserInfo(benchUser, "")
	if err != nil {
		return Report{}, err
	}
	mb := maildir.New()
	// GUIDs are terms of every document: random ones size the index differently each run (#2279).
	folders := uint32(0)
	idx := file.New(file.WithGUIDSource(func() [16]byte { folders++; return benchGUID(0xf0000000 | folders) }))
	box := mb.OpenUser(info)
	if err := box.Init(); err != nil {
		return Report{}, fmt.Errorf("ftsbench: init mailbox: %w", err)
	}
	defer box.Close() //nolint:errcheck
	uidx := idx.OpenUser(info)
	defer uidx.Close() //nolint:errcheck
	mbox := mailboxbase.Open(box, uidx)

	folder, err := mbox.Folder(benchMbox.Name, benchMbox.UIDValidity)
	if err == nil {
		benchMbox.GUID = mailbox.FormatObjectID(folder.GUID)
	}
	if err != nil {
		return Report{}, fmt.Errorf("ftsbench: open folder: %w", err)
	}
	metas := make([]*mailbox.MessageMeta, 0, len(corpus.Messages))
	for _, m := range corpus.Messages {
		name, vsize, guid, err := box.Save(benchMbox.Name, bytes.NewReader(m.Raw), m.UID, int64(len(m.Raw)), nil, nil, benchGUID(m.UID))
		if err != nil {
			return Report{}, fmt.Errorf("ftsbench: save uid %d: %w", m.UID, err)
		}
		meta := &mailbox.MessageMeta{UID: m.UID, Size: uint32(len(m.Raw)), VSize: vsize, GUID: guid}
		if err := mbox.NameSaved(benchMbox.Name, name, meta); err != nil {
			return Report{}, fmt.Errorf("ftsbench: name uid %d: %w", m.UID, err)
		}
		tx, terr := uidx.Begin(folder.ID)
		if terr != nil {
			return Report{}, fmt.Errorf("ftsbench: begin uid %d: %w", m.UID, terr)
		}
		tx.Append(meta)
		if _, terr = tx.Commit(); terr != nil {
			return Report{}, fmt.Errorf("ftsbench: append uid %d: %w", m.UID, terr)
		}
		metas = append(metas, meta)
	}

	copies, err := makeCopies(cfg, box, mbox, uidx, metas)
	if err != nil {
		return Report{}, err
	}

	set := language.DefaultSettings()
	chain, err := language.NewMultiChain([]string{set.Language}, set.Filters, nil, set.TokenMaxLen, set.AddressMaxLen, 0)
	if err != nil {
		return Report{}, fmt.Errorf("ftsbench: language chain: %w", err)
	}
	svc, err := ftsservice.New(ftsservice.Options{
		Engine:      flatcurve.New(flatcurve.Options{CommitLimit: 500, MinTermSize: 2, RotateCount: 5000}),
		Mailbox:     mb,
		Index:       idx,
		ResolveUser: func(string) (*mailbox.UserInfo, error) { return info, nil },
		Chain:       chain,
		CommitLimit: 500,
		Workers:     1,
		// The defaults of fts_index_db_lock_attempts and _retry_delay_ms.
		DBLockAttempts:   config.Defaults().FTS.IndexDBLockAttempts,
		DBLockRetryDelay: time.Duration(config.Defaults().FTS.IndexDBLockRetryDelayMs) * time.Millisecond,
		// The default of fts_index_reconcile_after_ms.
		ReconcileAfter: time.Duration(config.Defaults().FTS.IndexReconcileAfterMs) * time.Millisecond,
		// The default of fts_handle_idle_timeout.
		HandleIdleTimeout: time.Duration(config.Defaults().FTS.HandleIdleTimeoutSecs) * time.Second,
		WriteIdle:         time.Duration(config.Defaults().FTS.IndexWriteIdleMs) * time.Millisecond,
	})
	if err != nil {
		return Report{}, fmt.Errorf("ftsbench: service: %w", err)
	}
	defer svc.Close() //nolint:errcheck

	maxUID := uint32(len(corpus.Messages))
	start := time.Now()
	if err := svc.Index(benchUser, benchMbox, maxUID, 0); err != nil {
		return Report{}, fmt.Errorf("ftsbench: index: %w", err)
	}
	if err := waitIndexed(svc, maxUID, 5*time.Minute); err != nil {
		return Report{}, err
	}
	if copies > 0 {
		if err := svc.Index(benchUser, benchCopies, uint32(copies), 0); err != nil {
			return Report{}, fmt.Errorf("ftsbench: index copies: %w", err)
		}
		if err := waitIndexedIn(svc, benchCopies, uint32(copies), 5*time.Minute); err != nil {
			return Report{}, err
		}
	}
	indexElapsed := time.Since(start)

	query := fts.Query{
		Terms:    []fts.Term{{Field: fts.FieldBody, Words: chain.ExpandSearch(Needle)}},
		AndTerms: true,
	}
	// Correctness gate first: the index must return exactly the injected hits.
	res, err := svc.Lookup(benchUser, benchMbox, query)
	if err != nil {
		return Report{}, fmt.Errorf("ftsbench: lookup: %w", err)
	}
	if err := checkHits(res.Definite, corpus.Hits); err != nil {
		return Report{}, err
	}

	indexedP95 := measure(cfg.Iterations, func() {
		_, _ = svc.Lookup(benchUser, benchMbox, query)
	})
	criteria := &imaplib.SearchCriteria{Body: []string{Needle}}
	scanP95 := measure(cfg.Iterations, func() {
		scanOnce(mbox, benchMbox.Name, metas, criteria)
	})

	indexBytes, err := dirSize(cfg.Root, flatcurve.Label)
	if err != nil {
		return Report{}, err
	}

	// What the second folder answers: with one document per message the copies
	// are found through their own folder's terms, not through a second document.
	var copyHits int
	if copies > 0 {
		if res, lerr := svc.Lookup(benchUser, benchCopies, query); lerr == nil {
			copyHits = len(res.Definite) + len(res.Maybe)
		}
	}

	rep := Report{
		Corpus:           len(corpus.Messages),
		Copies:           copies,
		CopyHits:         copyHits,
		Hits:             len(corpus.Hits),
		CorpusBytes:      corpus.TotalBytes,
		IndexBytes:       indexBytes,
		IndexRatio:       ratio(indexBytes, corpus.TotalBytes),
		IndexThroughput:  float64(int(maxUID)+copies) / indexElapsed.Seconds(),
		ScanP95Millis:    float64(scanP95.Microseconds()) / 1000,
		IndexedP95Millis: float64(indexedP95.Microseconds()) / 1000,
		Speedup:          ratioDur(scanP95, indexedP95),
	}
	return rep, nil
}

// scanOnce reproduces the brute-force SEARCH path: fetch every message and
// match it against the criteria.
func scanOnce(box mailbox.Box, folder string, metas []*mailbox.MessageMeta, criteria *imaplib.SearchCriteria) {
	for i, m := range metas {
		rc, err := box.OpenMessage(folder, m)
		if err != nil {
			continue
		}
		raw, _ := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		imapserver.MatchMessage(uint32(i+1), imaplib.UID(m.UID), time.Time{},
			int64(m.Size), nil, raw, criteria)
	}
}

func measure(iters int, fn func()) time.Duration {
	ds := make([]time.Duration, 0, iters)
	for i := 0; i < iters; i++ {
		t := time.Now()
		fn()
		ds = append(ds, time.Since(t))
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	idx := (len(ds) * 95) / 100
	if idx >= len(ds) {
		idx = len(ds) - 1
	}
	return ds[idx]
}

// makeCopies puts a copy of one message in CopyEvery into the second folder,
// under the message's own GUID: a copy is the same message elsewhere.
func makeCopies(cfg Config, box mailbox.UserMailbox, mbox mailbox.Box, uidx mailbox.UserIndex, metas []*mailbox.MessageMeta) (int, error) {
	if cfg.CopyEvery <= 0 {
		return 0, nil
	}
	if err := box.Create(benchCopies.Name); err != nil {
		return 0, fmt.Errorf("ftsbench: create %s: %w", benchCopies.Name, err)
	}
	folder, err := mbox.Folder(benchCopies.Name, benchCopies.UIDValidity)
	if err != nil {
		return 0, fmt.Errorf("ftsbench: open %s: %w", benchCopies.Name, err)
	}
	benchCopies.GUID = mailbox.FormatObjectID(folder.GUID)
	var made int
	for i, src := range metas {
		if i%cfg.CopyEvery != 0 {
			continue
		}
		rc, oerr := mbox.OpenMessage(benchMbox.Name, src)
		if oerr != nil {
			return 0, fmt.Errorf("ftsbench: read uid %d: %w", src.UID, oerr)
		}
		raw, rerr := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		if rerr != nil {
			return 0, rerr
		}
		made++
		uid := uint32(made)
		name, vsize, saved, serr := box.Save(benchCopies.Name, bytes.NewReader(raw), uid, int64(len(raw)), nil, nil, src.GUID)
		if serr != nil {
			return 0, fmt.Errorf("ftsbench: save copy %d: %w", uid, serr)
		}
		// The identity is what makes this a copy rather than a second message
		// (RFC 8474 §5.1); without it the arms measure different corpora.
		if saved != src.GUID {
			return 0, fmt.Errorf("ftsbench: the copy of uid %d was stored as %x, not the source's %x",
				src.UID, saved, src.GUID)
		}
		meta := &mailbox.MessageMeta{UID: uid, Size: uint32(len(raw)), VSize: vsize, GUID: src.GUID}
		if nerr := mbox.NameSaved(benchCopies.Name, name, meta); nerr != nil {
			return 0, fmt.Errorf("ftsbench: name copy %d: %w", uid, nerr)
		}
		tx, terr := uidx.Begin(folder.ID)
		if terr != nil {
			return 0, terr
		}
		tx.Append(meta)
		if _, terr = tx.Commit(); terr != nil {
			return 0, terr
		}
	}
	// The folder adopts the uidlist's uid space on first open, and a checkpoint
	// under another UIDVALIDITY reads as "not indexed" (ftsservice/service.go:540).
	if settled, ferr := mbox.Folder(benchCopies.Name, 0); ferr == nil {
		benchCopies.UIDValidity = settled.UIDValidity
	}
	return made, nil
}

func waitIndexed(svc *ftsservice.Service, target uint32, timeout time.Duration) error {
	return waitIndexedIn(svc, benchMbox, target, timeout)
}

func waitIndexedIn(svc *ftsservice.Service, mbox fts.MailboxRef, target uint32, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err := svc.Status(benchUser, mbox)
		if err == nil && st.LastUID >= target {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("ftsbench: indexing did not reach uid %d within %s", target, timeout)
}

func checkHits(got, want []uint32) error {
	if len(got) != len(want) {
		return fmt.Errorf("ftsbench: index returned %d hits, want %d", len(got), len(want))
	}
	g := append([]uint32(nil), got...)
	sort.Slice(g, func(i, j int) bool { return g[i] < g[j] })
	for i := range want {
		if g[i] != want[i] {
			return fmt.Errorf("ftsbench: hit set mismatch at %d: got %d want %d", i, g[i], want[i])
		}
	}
	return nil
}

// benchGUID is a fixed GUID for n: a message's uid, or a folder's number.
func benchGUID(n uint32) [16]byte {
	g := [16]byte{0: 0xbe, 1: 0x7c}
	binary.BigEndian.PutUint32(g[12:], n)
	return g
}

// dirSize sums the bytes of every file living under a directory named label
// anywhere in the tree (the per-mailbox fts-flatcurve shards).
func dirSize(root, label string) (int64, error) {
	var total int64
	err := filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		if strings.Contains(path, string(os.PathSeparator)+label+string(os.PathSeparator)) {
			total += fi.Size()
		}
		return nil
	})
	return total, err
}

func ratio(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func ratioDur(a, b time.Duration) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}
