package mailboxbase

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The places that meet a folder deleted while they worked on it.
const (
	FolderGoneAlignUIDSpace    = "align-uid-space"
	FolderGoneReconcile        = "reconcile"
	FolderGoneAutoexpunge      = "autoexpunge"
	FolderGoneAutoexpungeCheck = "autoexpunge-check"
	FolderGoneExpungeHold      = "expunge-hold"
	FolderGoneExpungeRead      = "expunge-read"
)

var metricFolderGone = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "yarilo_mailbox_folder_gone_total",
	Help: "Work on a folder that stopped because the folder was deleted meanwhile, by where: align-uid-space and reconcile at an open, expunge-hold and expunge-read for an expunge, autoexpunge and autoexpunge-check in a folder expunge rule. Nothing is left to do in a folder that is gone.",
}, []string{"site"})

// FolderGone reports whether err is the folder having been deleted under the
// caller. When it is, the case is logged at Debug and counted for site: the
// server lives through it by itself, so it is not a warning.
func FolderGone(site, user, folder string, err error) bool {
	if !errors.Is(err, mailbox.ErrFolderGone) {
		return false
	}
	metricFolderGone.WithLabelValues(site).Inc()
	slog.Debug("mailbox: the folder was deleted while it was worked on", "site", site, "user", user, "folder", folder, "err", err)
	return true
}

// GoneIfDeleted names err ErrFolderGone when folder no longer exists: a lock
// or list file that went with the folder fails a step as a missing file, not
// as the deletion it is (#2838, #2965). It asks the store, not the box: a box
// that makes configured folders would make the deleted one again.
func GoneIfDeleted(box mailbox.Box, folder string, err error) error {
	if err == nil || errors.Is(err, mailbox.ErrFolderGone) {
		return err
	}
	var store interface{ FolderExists(string) (bool, error) } = box
	if s, ok := box.(interface{ Store() mailbox.UserMailbox }); ok {
		store = s.Store()
	}
	if ok, ferr := store.FolderExists(folder); ferr != nil || ok {
		return err
	}
	return fmt.Errorf("%w: %w", &mailbox.FolderGoneError{Folder: folder}, err)
}
