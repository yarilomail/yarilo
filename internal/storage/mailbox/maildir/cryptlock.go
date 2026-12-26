package maildir

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/pkg/filelock"
)

// cryptLockName is the folder's re-encryption lock, beside its uid list
// (MAILCRYPT section 13.5).
const cryptLockName = "yarilo-crypt.lock"

// The swap's wait is storage.maildir_crypt_swap_lock_wait: flock queues nobody,
// so under a stream of shared holds the swap gives way, and the message is left
// for a rerun.

func (u *userMailbox) cryptLockPath(folder string) string {
	return filepath.Join(filepath.Dir(u.uidListPath(folder)), cryptLockName)
}

// sharedCrypt holds the folder's crypt lock shared for a rename or an unlink
// of a message file. A volume without flock holds nothing: no swap runs
// there. Nor does a full volume where the lock file was never made: an
// unlink must still go, and a swap needs the same room for its temp.
func (u *userMailbox) sharedCrypt(folder, site string) (func(), error) {
	forget := u.noteHold("crypt:"+folder, site)
	h, err := filelock.TakeMode(u.cryptLockPath(folder), u.b.lockMethod, filelock.Shared, locktimes.Get().MaildirUIDListWait)
	switch {
	case errors.Is(err, filelock.ErrNoSharedLock):
		forget()
		return func() {}, nil
	case errors.Is(err, filelock.ErrNoSpaceForLock):
		forget()
		metricCryptLock.WithLabelValues("shared", "no-room").Inc()
		return func() {}, nil
	case err != nil:
		forget()
		return nil, fmt.Errorf("maildir: %s: crypt lock: %w", site, err)
	}
	metricCryptLock.WithLabelValues("shared", strconv.FormatBool(h.Waited)).Inc()
	return func() { _ = h.Release(); forget() }, nil
}

// exclusiveCrypt holds it exclusive for a swap; a volume without flock is an
// error, since the sessions' renames would not be kept out.
func (u *userMailbox) exclusiveCrypt(folder string) (func(), error) {
	forget := u.noteHold("crypt:"+folder, lockSiteRewrite)
	h, err := filelock.TakeMode(u.cryptLockPath(folder), u.b.lockMethod, filelock.Exclusive, locktimes.Get().MaildirCryptSwapWait)
	if err != nil {
		forget()
		return nil, err
	}
	metricCryptLock.WithLabelValues("exclusive", strconv.FormatBool(h.Waited)).Inc()
	return func() { _ = h.Release(); forget() }, nil
}
