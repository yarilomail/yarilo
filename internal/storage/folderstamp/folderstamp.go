// Package folderstamp keeps an account's folder list between deliveries
// (#2773). Every change to the list made through a storage driver writes a new
// token into a stamp file in the account's store; a kept list is answered
// while the token it was walked under is still the one on disk. The stamp lives
// on the shared storage, so a change made on any backend is seen by all.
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

// Bump writes a new token into dir's stamp, after a change to the folder list
// has completed: written aside and renamed, so a reader sees the old token or
// the new one, never a part. A failure is returned; the change itself stands.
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

// read is the token on disk, "" when there is no stamp. It opens and reads the
// file rather than stat it: on NFS an open revalidates against the server
// (close-to-open), an attribute may come from the client's cache.
func read(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

// Keep bounds the kept lists: how long one stays after its last use, and how
// many accounts at once, the oldest dropped first. Zero Users keeps nothing.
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

// SetKeep turns keeping on for this process, within k. A process that never
// calls it walks every time, as before.
func SetKeep(k Keep) {
	mu.Lock()
	defer mu.Unlock()
	keep = k
	trimLocked(time.Now())
}

// List answers dir's folder list: the kept one while dir's stamp holds the
// token it was walked under, otherwise walk's, kept under the token read
// before the walk. An account without a stamp is walked and not kept: only a
// change writes a stamp, so its absence says nothing about the list.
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
	// The token is read before the walk: a change landing during it leaves a
	// newer token on disk, and the next call walks again.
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
