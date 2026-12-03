// Package folderstamp keeps an account's folder list while a stamp file, which
// every change to the list rewrites on the shared storage, is unchanged (#2773).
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

var metricLists = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "mailbox_folder_list_total",
	Help: "Folder lists asked for where they may be kept, by result: kept (answered from the kept list), walked (the stamp changed or the list was not kept), unstamped (the account has no stamp yet, walked and not kept).",
}, []string{"result"})

// Bump writes a new token into dir's stamp once a change to the list is done;
// written aside and renamed, a reader sees the old token or the new one.
func Bump(dir string) error {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+FileName+".*")
	if err != nil {
		return fmt.Errorf("folderstamp: %w", err)
	}
	if _, err := tmp.WriteString(hex.EncodeToString(b[:])); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("folderstamp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("folderstamp: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, FileName)); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("folderstamp: %w", err)
	}
	return nil
}

// read is the token on disk, "" without a stamp: opened, not stat-ed, as NFS
// revalidates an open but may answer a stat from its cache.
func read(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

// Keep bounds the kept lists by idle time and accounts; zero Users keeps none.
type Keep struct {
	Timeout time.Duration
	Users   int
}

type kept struct {
	dir     string
	token   string
	entries []mailbox.FolderEntry
	used    time.Time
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

// List answers the kept list while dir's stamp holds its token, else walks and
// keeps; without a stamp it walks and keeps nothing.
func List(dir string, walk func() ([]mailbox.FolderEntry, error)) ([]mailbox.FolderEntry, error) {
	mu.Lock()
	on := keep.Users > 0
	mu.Unlock()
	if !on {
		return walk()
	}
	token, err := read(dir)
	if err != nil || token == "" {
		metricLists.WithLabelValues("unstamped").Inc()
		return walk()
	}
	now := time.Now()
	mu.Lock()
	if k, ok := byDir[dir]; ok && k.token == token && now.Sub(k.used) < keep.Timeout {
		k.used = now
		lru.MoveToFront(k.elem)
		out := append([]mailbox.FolderEntry(nil), k.entries...)
		mu.Unlock()
		metricLists.WithLabelValues("kept").Inc()
		return out, nil
	}
	mu.Unlock()
	// Read before the walk: a change during it leaves a newer token behind.
	entries, err := walk()
	if err != nil {
		return nil, err
	}
	metricLists.WithLabelValues("walked").Inc()
	mu.Lock()
	if k, ok := byDir[dir]; ok {
		lru.Remove(k.elem)
	}
	k := &kept{dir: dir, token: token, entries: append([]mailbox.FolderEntry(nil), entries...), used: now}
	k.elem = lru.PushFront(k)
	byDir[dir] = k
	trimLocked(now)
	mu.Unlock()
	return entries, nil
}

func trimLocked(now time.Time) {
	for e := lru.Back(); e != nil; e = lru.Back() {
		k := e.Value.(*kept) //nolint:errcheck // the list holds only *kept
		if lru.Len() <= keep.Users && now.Sub(k.used) < keep.Timeout {
			return
		}
		lru.Remove(e)
		delete(byDir, k.dir)
	}
}
