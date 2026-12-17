package main

import (
	"crypto/ecdh"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refimport"
	indexfile "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	filedict "github.com/yarilomail/yarilo/v2/pkg/dict/file"
	"github.com/yarilomail/yarilo/v2/pkg/dict/proxy"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
)

// defaultAttributeDict is where the reference keeps a user's attributes when
// its config names the file driver in the user's home.
const defaultAttributeDict = "file:%h/dovecot-attributes"

// setupCrypt gives the crypt layer what the backend gives it: the METADATA
// dict, where user_key: none keeps user keys, judged by the same
// Config.UserKeyDictUnfit, and the lock service key files are rewritten
// under (MAILCRYPT §14.13, reviewer 2026-12-09). It returns the dict, nil
// when none is configured, and a func that closes it.
func setupCrypt(cfg *config.Config, locker locks.Locker) (dict.Dict, func(), error) {
	mailboxbuild.SetKeyLocker(locker)
	dc, ok := cfg.Dicts["metadata"]
	if !ok || dc.Driver == "" {
		mailboxbuild.SetMetadataDict(cfg, nil)
		return nil, func() {}, nil
	}
	d, err := openMetadataDict(cfg, dc)
	if err != nil {
		return nil, nil, fmt.Errorf("dicts.metadata: %w", err)
	}
	mailboxbuild.SetMetadataDict(cfg, d)
	return d, func() { _ = d.Close() }, nil
}

// openMetadataDict opens the dict as a session process does: the file driver
// here, any other through yarilo-dict, since this tool links no engine.
func openMetadataDict(cfg *config.Config, dc config.DictConfig) (dict.Dict, error) {
	if dc.Driver == filedict.DriverName {
		return dict.Open(dict.Config{Driver: dc.Driver, Settings: dc.Settings})
	}
	if cfg.DictService.DictAddr == "" {
		return nil, fmt.Errorf("driver %s: dict_service.dict_addr is required, the tool reaches it through yarilo-dict", dc.Driver)
	}
	var tlsCfg *tls.Config
	if cfg.InternalTLS.Enabled {
		t, err := mtls.ClientConfig(cfg.InternalTLS.Cert, cfg.InternalTLS.Key, cfg.InternalTLS.CA,
			cfg.InternalTLS.ServerName, cfg.InternalTLS.SessionCacheSize, cfg.InternalTLS.SessionCacheTTL)
		if err != nil {
			return nil, err
		}
		tlsCfg = t
	}
	return proxy.NewWithLimit(cfg.DictService.DictAddr, "metadata", tlsCfg, cfg.DictService.DictMaxConns), nil
}

// refKeysOpts is one --reference-keys run.
type refKeysOpts struct {
	guidOpts
	// AttributeDict is the reference's attribute dict, "file:<path>" with %h
	// for the user's home.
	AttributeDict string
}

// refKeysStats counts a --reference-keys run.
type refKeysStats struct {
	Users        int
	FolderKeys   int
	Copies       int
	UserKeys     int
	PasswordKeys int
	SkippedNone  int
	// Mapped are folder GUIDs of the dict a folder of the store names;
	// Unmapped those none names, whose keys are not taken: any fails the run.
	Mapped   int
	Unmapped int
	Refused  int
}

// runReferenceKeys takes the reference's folder and user keys of every user
// into our key files, for a store yarilo serves in place (§14.13).
func runReferenceKeys(o refKeysOpts) error {
	if _, err := refimport.DictPath(o.AttributeDict, "/"); err != nil {
		return err
	}
	cfg, err := guidConfig(o.ConfigPath)
	if err != nil {
		return err
	}
	locker, err := guidLocker(cfg)
	if err != nil {
		return err
	}
	if locker == nil {
		return fmt.Errorf("--reference-keys writes key files under the owner's lock: --config must name a yarilo-locks client")
	}
	_, closeDict, err := setupCrypt(cfg, locker)
	if err != nil {
		return err
	}
	defer closeDict()
	ring := mailboxbuild.CryptLayer(cfg.Storage).KeyRing()
	if ring == nil {
		return fmt.Errorf("--reference-keys needs storage.mail_crypt.keys: folder")
	}
	authcl, err := guidAuthClient(cfg, o.guidOpts)
	if err != nil {
		return err
	}
	if authcl != nil {
		defer authcl.Close() //nolint:errcheck
	}
	resolver := layoutResolver(cfg, o.Root, o.Template)
	// The run's driver serves only an account whose userdb names none: each
	// account is opened with the driver its own userdb names, as the server
	// opens it (docs-internal#403).
	fallback := strings.ToLower(o.Driver)
	if fallback == "" {
		fallback = strings.ToLower(cfg.Storage.MailDriver)
	}
	backends := map[string]mailbox.MailboxBackend{}
	users, err := guidUsers(resolver.Root, resolver.HomeTemplate, o.User)
	if err != nil {
		return err
	}
	var st refKeysStats
	var failed []string
	for _, user := range users {
		info, err := guidUserInfo(resolver, authcl, o.guidOpts, user)
		if err != nil {
			return fmt.Errorf("reference keys %s: %w", user, err)
		}
		driver, err := accountDriver(info, authcl != nil, fallback)
		if err != nil {
			return fmt.Errorf("reference keys %s: %w", user, err)
		}
		be := backends[driver]
		if be == nil {
			be = mailboxbuild.ByDriver(driver, cfg.Storage, locker)
			backends[driver] = be
		}
		idx := indexfile.New(indexfile.WithLocker(locker), indexfile.WithNoCreate()).OpenUser(info)
		err = importUserKeys(ring, be.OpenUser(info), idx, info, driver, o, &st)
		_ = idx.Close()
		if err != nil {
			// The other accounts go on; the run fails at the end, naming each.
			slog.Error("reference keys: an account not taken", "user", user, "driver", driver, "err", err)
			failed = append(failed, user+": "+err.Error())
			continue
		}
		st.Users++
	}
	slog.Info("reference keys imported", "users", st.Users, "user_keys", st.UserKeys,
		"password_keys", st.PasswordKeys, "skipped_none", st.SkippedNone,
		"folder_keys", st.FolderKeys, "copies", st.Copies,
		"mapped_folders", st.Mapped, "unmapped_folders", st.Unmapped,
		"refused", st.Refused, "failed_users", len(failed), "dry_run", o.DryRun)
	switch {
	case len(failed) > 0:
		return fmt.Errorf("reference keys: %d accounts not taken: %s", len(failed), strings.Join(failed, "; "))
	case st.Unmapped > 0:
		return fmt.Errorf("reference keys: %d folder GUIDs of the dicts name no folder of the store; their keys are not taken", st.Unmapped)
	}
	return nil
}

// accountDriver is the driver an account is opened with: the one its userdb
// names, else the run's (--driver, storage.mail_driver).
func accountDriver(info *mailbox.UserInfo, fromUserdb bool, fallback string) (string, error) {
	driver := fallback
	if fromUserdb && info.Driver != "" {
		driver = strings.ToLower(info.Driver)
	}
	switch driver {
	case "maildir", "sdbox", "dbox", "mdbox":
	default:
		return "", fmt.Errorf("unknown storage driver %q (want maildir|sdbox|mdbox)", driver)
	}
	info.Driver = driver
	return driver, nil
}

// cryptRefs is what a driver's store handle answers about a folder's keys.
type cryptRefs interface {
	CryptRef(folder string) mailcrypt.FolderRef
}

func importUserKeys(ring *mailcrypt.Ring, box mailbox.UserMailbox, idx mailbox.UserIndex, info *mailbox.UserInfo, driver string, o refKeysOpts, st *refKeysStats) error {
	defer box.Close() //nolint:errcheck
	path, err := refimport.DictPath(o.AttributeDict, info.Home)
	if err != nil {
		return err
	}
	d, err := refimport.ReadFileDict(path)
	if err != nil {
		return err
	}
	attrs := refimport.Collect(d)
	if len(attrs.UserKeys) == 0 && len(attrs.Folders) == 0 {
		return nil
	}
	refs, ok := mailbox.Driver(box).(cryptRefs)
	if !ok {
		return fmt.Errorf("driver %s keeps no key files", driver)
	}
	entries, err := box.ListFolders()
	if err != nil {
		return fmt.Errorf("list folders: %w", err)
	}
	var folders []mailcrypt.ReferenceFolder
	mapped := map[string]bool{}
	for _, e := range entries {
		ref := refs.CryptRef(e.Name)
		guid, ok, err := folderGUID(driver, box, idx, e.Name)
		if err != nil {
			return fmt.Errorf("folder %q: %w", e.Name, err)
		}
		if !ok {
			continue
		}
		fa := attrs.Folders[guid]
		if fa == nil {
			continue
		}
		mapped[guid] = true
		rf := mailcrypt.ReferenceFolder{Dir: ref.Dir, Keys: fa.Keys, Publics: fa.Publics}
		for _, c := range fa.Copies {
			rf.Copies = append(rf.Copies, mailcrypt.ReferenceCopy{Grantee: c.Grantee, KeyID: c.KeyID, Value: c.Value})
		}
		folders = append(folders, rf)
	}
	withKeys, unmapped := 0, 0
	for guid, fa := range attrs.Folders {
		if len(fa.Keys) == 0 && len(fa.Copies) == 0 {
			continue
		}
		withKeys++
		if !mapped[guid] {
			unmapped++
			slog.Error("reference keys: no folder of the store names this GUID; its keys are not taken",
				"user", info.Username, "driver", driver, "guid", guid, "keys", len(fa.Keys))
		}
	}
	st.Mapped += withKeys - unmapped
	st.Unmapped += unmapped
	if withKeys > 0 && unmapped == withKeys {
		return fmt.Errorf("none of the %d folder GUIDs the reference's keys are under names a folder of the store (driver %s)", withKeys, driver)
	}
	if o.DryRun {
		slog.Info("would import reference keys", "user", info.Username, "user_keys", len(attrs.UserKeys), "folders", len(folders))
		return nil
	}
	root := refs.CryptRef("INBOX")
	root.Dir = ""
	var rep mailcrypt.ImportReport
	err = mailboxbuild.UnderKeyLock(info.Username, func() error {
		var ierr error
		rep, ierr = ring.ImportReference(root, attrs.UserKeys, folders)
		return ierr
	})
	st.UserKeys += rep.UserKeys
	st.PasswordKeys += rep.PasswordKeys
	st.SkippedNone += rep.SkippedNone
	st.FolderKeys += rep.FolderKeys
	st.Copies += rep.Copies
	st.Refused += len(rep.Refused)
	for _, r := range rep.Refused {
		slog.Warn("reference keys: a value not taken", "user", info.Username, "reason", r)
	}
	return err
}

// folderGUID is the folder GUID the reference wrote for folder, found where
// the server itself finds that folder's foreign files: the maildir driver's
// uidlist paths (before and after it takes the list up), the index's foreign
// folder directory for sdbox and mdbox (under the index root or the mail
// root, in the leaf or flat).
func folderGUID(driver string, box mailbox.UserMailbox, idx mailbox.UserIndex, folder string) (string, bool, error) {
	if driver == "maildir" {
		d, ok := mailbox.Driver(box).(interface{ UIDListPaths(string) []string })
		if !ok {
			return "", false, fmt.Errorf("the maildir driver names no uidlist path")
		}
		for _, p := range d.UIDListPaths(folder) {
			if guid, ok, err := refimport.UIDListGUID(p); err != nil || ok {
				return guid, ok, err
			}
		}
		return "", false, nil
	}
	f, ok := idx.(interface {
		ForeignFolderDir(string) (string, bool)
	})
	if !ok {
		return "", false, fmt.Errorf("the index names no foreign folder directory")
	}
	dir, found := f.ForeignFolderDir(folder)
	if !found {
		return "", false, nil
	}
	ext := refimport.SdboxHeader
	if driver == "mdbox" {
		ext = refimport.MdboxHeader
	}
	return refimport.DboxGUID(dir, ext)
}

// copyKeys are the reference keys of one source user, opened in memory for
// a copy; skip is a user whose key a password protects.
type copyKeys struct {
	keys []*ecdh.PrivateKey
	skip bool
}

// sourceKeys opens the reference keys of the user whose source home is
// srcHome, from its attribute dict.
func sourceKeys(spec, srcHome string, crypt *mailcrypt.Layer) (copyKeys, error) {
	if spec == "" {
		return copyKeys{}, nil
	}
	path, err := refimport.DictPath(spec, srcHome)
	if err != nil {
		return copyKeys{}, err
	}
	d, err := refimport.ReadFileDict(path)
	if err != nil {
		return copyKeys{}, err
	}
	a := refimport.Collect(d)
	var folderKeys []string
	for _, f := range a.Folders {
		for _, v := range f.Keys {
			folderKeys = append(folderKeys, v)
		}
		for _, c := range f.Copies {
			folderKeys = append(folderKeys, c.Value)
		}
	}
	keys, err := mailcrypt.OpenReferenceUserKeys(a.UserKeys, folderKeys, crypt.GlobalReferenceKeys())
	if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
		return copyKeys{skip: true}, nil
	}
	return copyKeys{keys: keys}, err
}

// ensureFolderKey makes folder's key before its first save under keys:
// folder, under the owner's thread lock, as mailops does (§14.13).
func ensureFolderKey(crypt *mailcrypt.Layer, box mailbox.UserMailbox, user, folder string) error {
	if !crypt.FolderKeys() {
		return nil
	}
	refs, ok := mailbox.Driver(box).(cryptRefs)
	if !ok {
		return fmt.Errorf("the destination driver keeps no key files")
	}
	ref := refs.CryptRef(folder)
	return mailboxbuild.UnderKeyLock(user, func() error { return crypt.EnsureFolderKey(ref) })
}
