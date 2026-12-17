package mailboxbuild

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

var (
	cryptMu     sync.Mutex
	cryptLayers = map[string]*mailcrypt.Layer{}
	// exitProcess stops a process whose keys cannot be read; tests replace it.
	exitProcess = func(err error) {
		slog.Error("storage.mail_crypt: keys unreadable, refusing to start", "err", err)
		os.Exit(1)
	}
)

// CryptLayer is the process's layer for sc, built once, where the store is
// built: the reference cache sweeps its directory when made, so a second one
// would delete the first one's files. Keys that cannot be read stop the
// process at this first call, at start, rather than write plaintext.
func CryptLayer(sc config.StorageConfig) *mailcrypt.Layer {
	key := fmt.Sprintf("%#v|%s", sc.MailCrypt, sc.MailTempDir)
	cryptMu.Lock()
	defer cryptMu.Unlock()
	if l, ok := cryptLayers[key]; ok {
		return l
	}
	l, err := buildCryptLayer(sc)
	if err != nil {
		exitProcess(err)
		return nil
	}
	cryptLayers[key] = l
	return l
}
func buildCryptLayer(sc config.StorageConfig) (*mailcrypt.Layer, error) {
	k := sc.MailCryptKeys()
	k.UserKeyStore = metadataUserKeys{}
	k.Readers = shareReaders
	k.KeyLock = keyLock
	o, err := mailcrypt.LoadKeys(k)
	if err != nil {
		return nil, fmt.Errorf("storage.mail_crypt.%w", err)
	}
	if size := quota.ParseSize(sc.MailCrypt.ReferenceCacheSize); size > 0 && len(o.ReferenceKeys) > 0 {
		c, err := mailcrypt.NewCache(sc.MailTempDir, size)
		if err != nil {
			return nil, err
		}
		o.Cache = c
	}
	return mailcrypt.New(o), nil
}

// metadataDict is the process's METADATA dict, for user keys; set by the
// process once it has opened its dicts, after the store is built.
// metadataUnfit is why it cannot keep a user key (config.UserKeyDictUnfit),
// nil when it can: an unfit dict holds no key, under any user_key.
var (
	metadataMu    sync.RWMutex
	metadataDict  dict.Dict
	metadataUnfit error
)

// keyLocker is the process's lock service, for a key file rewritten where
// its public half is found not to match its private half; set by the
// process once it has one.
var (
	keyLockerMu sync.RWMutex
	keyLocker   locks.Locker
)

// SetKeyLocker gives the crypt layer the process's lock service.
func SetKeyLocker(l locks.Locker) {
	keyLockerMu.Lock()
	keyLocker = l
	keyLockerMu.Unlock()
}

var errNoKeyLocker = errors.New("storage.mail_crypt: this process holds no lock service")

// keyLock runs fn under the owner's thread lock, the one lock of every key
// file rewrite (MAILCRYPT §14.3), as mailops takes it.
func keyLock(owner string, fn func() error) error {
	keyLockerMu.RLock()
	l := keyLocker
	keyLockerMu.RUnlock()
	if l == nil {
		return errNoKeyLocker
	}
	lt := locktimes.Get()
	ctx, cancel := context.WithTimeout(locks.WithSite(context.Background(), "crypt-key-repair"), lt.ThreadTimeout)
	defer cancel()
	var ferr error
	run := func(context.Context) error { ferr = fn(); return nil }
	key, who := locks.ThreadsKey(owner), locks.Owner(owner, "crypt-key-repair")
	err := locks.WithLock(ctx, l, key, who, lt.ThreadTTL, locktimes.Renew(lt.ThreadTTL), run)
	if errors.Is(err, locks.ErrBusy) {
		err = locks.WithLockWaiting(ctx, l, key, who, lt.ThreadTTL, locktimes.Renew(lt.ThreadTTL), lt.ThreadWait, run)
	}
	if err != nil {
		return fmt.Errorf("storage.mail_crypt: key lock: %w", err)
	}
	return ferr
}

// SetMetadataDict gives the crypt layer the process's METADATA dict, and
// whether cfg lets it keep user keys (MAILCRYPT §14.4).
func SetMetadataDict(cfg *config.Config, d dict.Dict) {
	metadataMu.Lock()
	metadataDict, metadataUnfit = d, cfg.UserKeyDictUnfit()
	metadataMu.Unlock()
}

// userKeyEntry is where a user's key lives in the METADATA dict under
// user_key: none: keyed by username, not by a folder GUID, which a lost index
// would change (§14.2).
const userKeyEntry = "priv/vendor/yarilo/pvt/crypt/user-key"

type metadataUserKeys struct{}

// dict is the process's METADATA dict; unfit is why it holds no user key.
func (metadataUserKeys) dict() (d dict.Dict, unfit, err error) {
	metadataMu.RLock()
	defer metadataMu.RUnlock()
	if metadataUnfit != nil {
		return nil, metadataUnfit, nil
	}
	if metadataDict == nil {
		return nil, nil, errors.New("storage.mail_crypt.user_key: none needs the metadata dict, and this process has none")
	}
	return metadataDict, nil, nil
}

// Get answers no key from an unfit dict: none is kept there, and asking it
// would need a home a delivery or a job does not carry (MAILCRYPT §14.4).
func (m metadataUserKeys) Get(user string) (string, bool, error) {
	d, unfit, err := m.dict()
	if err != nil || unfit != nil {
		return "", false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	vals, found, err := d.Lookup(ctx, &dict.OpSettings{Username: user, HideLogValues: true}, userKeyEntry)
	if err != nil || !found || len(vals) == 0 {
		return "", false, err
	}
	return string(vals[0]), true, nil
}

// Set commits before it returns: a folder key wrapped to this user key is
// written only after it (§14.3).
func (m metadataUserKeys) Set(user, identity string) error {
	d, unfit, err := m.dict()
	if err != nil {
		return err
	}
	if unfit != nil {
		return fmt.Errorf("storage.mail_crypt: a user key goes to dicts.metadata only where none could: %w", unfit)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := d.Begin(ctx, &dict.OpSettings{Username: user, HideLogValues: true})
	if err != nil {
		return err
	}
	if err := tx.Set(userKeyEntry, []byte(identity)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if res, err := tx.Commit(); err != nil || res != dict.CommitOK {
		return fmt.Errorf("storage.mail_crypt: user key commit: %v %v", res, err)
	}
	return d.Wait(ctx)
}

// Delete removes the user's entry once a protect has moved the key to the
// user key file; it commits before it returns.
func (m metadataUserKeys) Delete(user string) error {
	d, unfit, err := m.dict()
	if err != nil || unfit != nil {
		return err // an unfit dict holds no key to delete
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := d.Begin(ctx, &dict.OpSettings{Username: user, HideLogValues: true})
	if err != nil {
		return err
	}
	if err := tx.Unset(userKeyEntry); err != nil {
		_ = tx.Rollback()
		return err
	}
	if res, err := tx.Commit(); err != nil || res != dict.CommitOK {
		return fmt.Errorf("storage.mail_crypt: user key delete: %v %v", res, err)
	}
	return d.Wait(ctx)
}

// UnderKeyLock runs fn under owner's thread lock, the lock of every key file
// rewrite (MAILCRYPT §14.3), for a tool that writes key files.
func UnderKeyLock(owner string, fn func() error) error { return keyLock(owner, fn) }
