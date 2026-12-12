// Package foldercounts keeps an account's per-folder count summary, so the
// delivery's quota check reads one file instead of every folder's index
// (#2812). A row is a folder's whole state after its last write, never a delta;
// every change to the file is made under the account's thread lock.
package foldercounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// FileName is the summary's name in the account's store root.
const FileName = "yarilo-folder-counts"

// Row is one folder's count after its last write.
type Row struct {
	VSize    uint64 `json:"v"`
	Messages uint32 `json:"m"`
}

var metricRows = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "mailbox_folder_count_rows_total",
	Help: "Folders a quota count took, by source: summary (its row) or counted (its index, no row). Every reader of the quota counts through it.",
}, []string{"source"})

// Counted records how a count took its folders.
func Counted(fromSummary, fromIndex int) {
	metricRows.WithLabelValues("summary").Add(float64(fromSummary))
	metricRows.WithLabelValues("counted").Add(float64(fromIndex))
}

// seam, when set by a test, runs between an update's read and its write.
var seam func()

// SetSeam is for tests that need two updates to overlap.
func SetSeam(f func()) { seam = f }

// Read is dir's summary; an absent or unreadable one is empty, and the count
// then reads every folder as before.
func Read(dir string) map[string]Row {
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		return nil
	}
	var rows map[string]Row
	if json.Unmarshal(b, &rows) != nil {
		return nil
	}
	return rows
}

// Update sets the given rows, a nil row removing its folder, and writes the
// file whole, aside and renamed. The caller holds the account's thread lock.
func Update(dir string, set map[string]*Row) error {
	rows := Read(dir)
	if seam != nil {
		seam()
	}
	if rows == nil {
		rows = map[string]Row{}
	}
	for name, r := range set {
		if r == nil {
			delete(rows, name)
		} else {
			rows[name] = *r
		}
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+FileName+".*")
	if err != nil {
		return fmt.Errorf("foldercounts: %w", err)
	}
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err == nil {
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			_ = os.Remove(tmp.Name())
			return err
		}
		err = os.Rename(tmp.Name(), filepath.Join(dir, FileName))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("foldercounts: %w", err)
	}
	return nil
}

// Drop removes dir's summary: a writer outside mailops changed counts it cannot
// name, so every folder is counted from its index until written again.
func Drop(dir string) error {
	// The lock must still be ours before the write shows (#2835).
	if err := locks.Check(); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(dir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
