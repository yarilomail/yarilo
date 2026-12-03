// Package folderstamp keeps an account's folder list for the delivery's quota
// check while a stamp file, rewritten by every change to the list, holds (#2773).
package folderstamp

import (
	"container/list"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// FileName is the stamp's name in the directory a driver names.
const FileName = "yarilo-folders-stamp"

var (
	metricLists = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_folder_list_kept_total",
		Help: "Folder lists the delivery's quota check asked for, by result: kept (from the kept list), walked (stamp changed, age passed, or not kept yet).",
	}, []string{"result"})
	metricStamps = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_folder_stamp_writes_total",
		Help: "Folder list stamps written, by who and result: change (a list change) or reader (a missing stamp created), ok or failed.",
	}, []string{"by", "result"})
)

// MetricKept is the count of lists answered from the kept list.
func MetricKept() prometheus.Counter { return metricLists.WithLabelValues("kept") }

func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Bump writes a new token once a change to the list is done; written aside and
// renamed, a reader sees the old token or the new one.
func Bump(dir string) (err error) {
	defer func() { countStamp("change", err) }()
	token, err := newToken()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+FileName+".*")
	if err != nil {
		return fmt.Errorf("folderstamp: %w", err)
	}
	if _, err = tmp.WriteString(token); err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, FileName))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("folderstamp: %w", err)
	}
	return nil
}

func countStamp(by string, err error) {
	result := "ok"
	if err != nil {
		result = "failed"
	}
	metricStamps.WithLabelValues(by, result).Inc()
}

// token reads dir's stamp, creating it when missing. The new token is written
// aside and linked into place, which fails when the stamp exists: of two
// readers one wins, the other reads the winner's whole token. Opened, not
// stat-ed, as NFS revalidates an open but may answer a stat from its cache.
func token(dir string) (string, error) {
	path := filepath.Join(dir, FileName)
	b, err := os.ReadFile(path)
	if err == nil {
		return string(b), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	t, err := newToken()
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "."+FileName+".*")
	if err != nil {
		countStamp("reader", err)
		return "", err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // the link holds the content
	_, err = tmp.WriteString(t)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Link(tmp.Name(), path)
	}
	if errors.Is(err, fs.ErrExist) {
		b, err = os.ReadFile(path)
		return string(b), err
	}
	countStamp("reader", err)
	if err != nil {
		return "", err
	}
	return t, nil
}

// Keep sets how long a kept list stays from its walk, however busy the
// account, and how many accounts are kept; zero keeps none.
type Keep struct {
	Age   time.Duration
	Users int
}

type kept struct {
	dir     string
	token   string
	entries []mailbox.FolderEntry
	walked  time.Time
	elem    *list.Element
}

var (
	mu    sync.Mutex
	keep  Keep
	byDir = map[string]*kept{}
	lru   = list.New()
)

// SetKeep turns keeping on for this process; without it every call walks.
func SetKeep(k Keep) {
	mu.Lock()
	defer mu.Unlock()
	keep = k
	trimLocked(time.Now())
}

// List answers the kept list while dir's stamp holds its token and the list is
// younger than the age, else walks and keeps.
//
// The token is read before the walk and a writer stamps after its change, so a
// walk that overlaps a change is thrown away by the next read. A writer that
// dies between its change and its stamp is bounded by the age.
func List(dir string, walk func() ([]mailbox.FolderEntry, error)) ([]mailbox.FolderEntry, error) {
	mu.Lock()
	on := keep.Users > 0 && keep.Age > 0
	mu.Unlock()
	if !on {
		return walk()
	}
	tok, err := token(dir)
	if err != nil {
		return walk()
	}
	now := time.Now()
	mu.Lock()
	if k, ok := byDir[dir]; ok && k.token == tok && now.Sub(k.walked) < keep.Age {
		lru.MoveToFront(k.elem)
		out := append([]mailbox.FolderEntry(nil), k.entries...)
		mu.Unlock()
		metricLists.WithLabelValues("kept").Inc()
		return out, nil
	}
	mu.Unlock()
	entries, err := walk()
	if err != nil {
		return nil, err
	}
	metricLists.WithLabelValues("walked").Inc()
	mu.Lock()
	if k, ok := byDir[dir]; ok {
		lru.Remove(k.elem)
	}
	k := &kept{dir: dir, token: tok, entries: append([]mailbox.FolderEntry(nil), entries...), walked: now}
	k.elem = lru.PushFront(k)
	byDir[dir] = k
	trimLocked(now)
	mu.Unlock()
	return entries, nil
}

func trimLocked(now time.Time) {
	for e := lru.Back(); e != nil; e = lru.Back() {
		k := e.Value.(*kept) //nolint:errcheck // the list holds only *kept
		if lru.Len() <= keep.Users && now.Sub(k.walked) < keep.Age {
			return
		}
		lru.Remove(e)
		delete(byDir, k.dir)
	}
}
