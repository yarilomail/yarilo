package mailboxbuild

import (
	"context"
	"errors"
	"time"

	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/yarilomail/yarilo/v2/pkg/dict"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/config"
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

// metadataDict is the process's METADATA dict, for user keys under
// user_key: none; set by the process once it has opened its dicts, after the
// store is built.
var (
	metadataMu   sync.RWMutex
	metadataDict dict.Dict
)

// SetMetadataDict gives the crypt layer the process's METADATA dict.
func SetMetadataDict(d dict.Dict) {
	metadataMu.Lock()
	metadataDict = d
	metadataMu.Unlock()
}

// userKeyEntry is where a user's key lives in the METADATA dict under
// user_key: none: keyed by username, not by a folder GUID, which a lost index
// would change (§14.2).
const userKeyEntry = "priv/vendor/yarilo/pvt/crypt/user-key"

type metadataUserKeys struct{}

func (metadataUserKeys) dict() (dict.Dict, error) {
	metadataMu.RLock()
	defer metadataMu.RUnlock()
	if metadataDict == nil {
		return nil, errors.New("storage.mail_crypt.user_key: none needs the metadata dict, and this process has none")
	}
	return metadataDict, nil
}

func (m metadataUserKeys) Get(user string) (string, bool, error) {
	d, err := m.dict()
	if err != nil {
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
	d, err := m.dict()
	if err != nil {
		return err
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
	d, err := m.dict()
	if err != nil {
		return err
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
