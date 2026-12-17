// yarilo-migrate converts a per-user mailbox tree from one
// storage shape to another. Supported source shapes:
//
//	maildir   - Maildir++ with cur/, yarilo-uidlist, etc.
//	dbox-v1   - pre-Phase-5 yarilo single-message dbox
//	mdbox-v1  - pre-Phase-5 yarilo multi-message dbox (TSV dbox.map)
//
// Supported destination shapes (Phase 6+):
//
//	sdbox     - single-message dbox driver
//	mdbox     - multi-message dbox driver
//
// It also pre-stamps per-message GUIDs (RFC 8474 EMAILID) on an existing store,
// so a folder does not pay that one-off pass on a user's first SELECT.
//
// Usage:
//
//	yarilo-migrate --src dbox-v1 --dst sdbox --from /var/legacy --to /var/yarilo
//	yarilo-migrate --src maildir --dst mdbox --from /var/maildir --to /var/yarilo
//	yarilo-migrate --guid-backfill --config /etc/yarilo/yarilo.yaml
package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/dict"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refimport"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	indexfile "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/userdbinfo"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

var (
	flagSrc    = flag.String("src", "", "source format: maildir | dbox-v1 | mdbox-v1 | dbox-ref (required)")
	flagDst    = flag.String("dst", "", "destination format: sdbox | mdbox (required)")
	flagFrom   = flag.String("from", "", "source root (required)")
	flagTo     = flag.String("to", "", "destination root (required)")
	flagDry    = flag.Bool("dry-run", false, "print actions without writing")
	flagFormat = flag.String("format", "", "[deprecated] alias for --dst")

	flagGUID      = flag.Bool("guid-backfill", false, "stamp per-message GUIDs across an existing store instead of converting")
	flagLocksConf = flag.String("config", "", "yarilo.yaml supplying the storage layout, driver and the yarilo-locks client")
	flagDriver    = flag.String("driver", "", "override storage.mail_driver: maildir | sdbox | mdbox (--guid-backfill)")
	flagRoot      = flag.String("root", "", "override storage.maildir_root (--guid-backfill)")
	flagHomeTmpl  = flag.String("home-template", "", "override storage.mail_home, e.g. %d/%u")
	flagUser      = flag.String("user", "", "restrict to one user@domain (--guid-backfill); default is every user under the root")
	flagThreads   = flag.Bool("thread-backfill", false, "build the threading sidecar for existing accounts instead of converting")
	flagForce     = flag.Bool("force", false, "rebuild a sidecar that already exists (--thread-backfill)")
	flagOffline   = flag.Bool("offline", false, "resolve per-user paths from flags instead of userdb (--guid-backfill); for a stopped store")
	flagIndexTmpl = flag.String("index-template", "", "offline stand-in for the userdb INDEX= override, e.g. %h/index (--offline)")
	flagMailTmpl  = flag.String("mail-template", "", "offline stand-in for the userdb mail_path override, e.g. %h/maildir (--offline)")

	flagRefKeys = flag.Bool("reference-keys", false, "take the reference's folder and user keys into the key files of a store served in place, instead of converting")
	flagRefDict = flag.String("reference-attribute-dict", defaultAttributeDict, "the reference's attribute dict, file:<path> with %h for the user's home; another driver is refused")
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "migrate"))
	flag.Parse()

	if *flagGUID {
		if *flagLocksConf == "" && (*flagDriver == "" || *flagRoot == "") {
			fmt.Fprintln(os.Stderr,
				"usage: yarilo-migrate --guid-backfill --config <yarilo.yaml> [--driver d] [--root path] [--home-template t] [--user u@d] [--dry-run]\n"+
					"       without --config both --driver and --root are required")
			os.Exit(1)
		}
		if err := runGUIDBackfill(guidOpts{
			ConfigPath: *flagLocksConf,
			Driver:     *flagDriver,
			Root:       *flagRoot,
			Template:   *flagHomeTmpl,
			User:       *flagUser,
			Offline:    *flagOffline,
			IndexTmpl:  *flagIndexTmpl,
			MailTmpl:   *flagMailTmpl,
			DryRun:     *flagDry,
		}); err != nil {
			slog.Error("guid backfill failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *flagRefKeys {
		if *flagLocksConf == "" {
			fmt.Fprintln(os.Stderr,
				"usage: yarilo-migrate --reference-keys --config <yarilo.yaml> [--reference-attribute-dict file:%h/dovecot-attributes] [--driver d] [--root path] [--home-template t] [--user u@d] [--dry-run]")
			os.Exit(1)
		}
		if err := runReferenceKeys(refKeysOpts{
			guidOpts: guidOpts{
				ConfigPath: *flagLocksConf,
				Driver:     *flagDriver,
				Root:       *flagRoot,
				Template:   *flagHomeTmpl,
				User:       *flagUser,
				Offline:    *flagOffline,
				IndexTmpl:  *flagIndexTmpl,
				MailTmpl:   *flagMailTmpl,
				DryRun:     *flagDry,
			},
			AttributeDict: *flagRefDict,
		}); err != nil {
			slog.Error("reference keys failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *flagThreads {
		if *flagLocksConf == "" && (*flagDriver == "" || *flagRoot == "") {
			fmt.Fprintln(os.Stderr,
				"usage: yarilo-migrate --thread-backfill --config <yarilo.yaml> [--driver d] [--root path] [--home-template t] [--user u@d] [--force] [--dry-run]\n"+
					"       without --config both --driver and --root are required")
			os.Exit(1)
		}
		if err := runThreadBackfill(threadOpts{
			ConfigPath: *flagLocksConf,
			Driver:     *flagDriver,
			Root:       *flagRoot,
			Template:   *flagHomeTmpl,
			User:       *flagUser,
			Offline:    *flagOffline,
			IndexTmpl:  *flagIndexTmpl,
			MailTmpl:   *flagMailTmpl,
			DryRun:     *flagDry,
			Force:      *flagForce,
		}); err != nil {
			slog.Error("thread backfill failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *flagSrc == "" {
		// Legacy `--format <dst>` invocation implied a Maildir source.
		*flagSrc = "maildir"
	}
	if *flagDst == "" && *flagFormat != "" {
		*flagDst = *flagFormat
	}
	if *flagFrom == "" || *flagTo == "" || *flagDst == "" {
		fmt.Fprintln(os.Stderr,
			"usage: yarilo-migrate --src <maildir|dbox-v1|mdbox-v1|dbox-ref> --dst <sdbox|mdbox> --from <src> --to <dst>")
		os.Exit(1)
	}

	walker, err := pickWalker(*flagSrc)
	if err != nil {
		slog.Error("source format", "err", err)
		os.Exit(1)
	}
	// The dbox-ref importer has two branches and they do not carry the same
	// thing, so the run has to say how much came from each. A count of
	// "migrated" alone would look identical whether every flag in the account
	// survived or none did.
	var refStats *ImportStats
	if w, ok := walker.(dboxRefWalker); ok {
		refStats = &ImportStats{}
		w.Stats = refStats
		walker = w
	}
	// The destination is sealed and a reference-encrypted source opened with
	// the keys of the same storage.mail_crypt the services run with.
	cryptCfg, err := guidConfig(*flagLocksConf)
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	if _, err := refimport.DictPath(*flagRefDict, "/"); err != nil {
		slog.Error("reference attribute dict", "err", err)
		os.Exit(1)
	}
	copyLocker, err := guidLocker(cryptCfg)
	if err != nil {
		slog.Error("locks client", "err", err)
		os.Exit(1)
	}
	// The METADATA dict and the lock service, as the backend has them: under
	// keys: folder a folder's key is made before its first save (§14.13).
	metadataDict, closeDict, err := setupCrypt(cryptCfg, copyLocker)
	if err != nil {
		slog.Error("crypt", "err", err)
		os.Exit(1)
	}
	defer closeDict()
	crypt := mailboxbuild.CryptLayer(cryptCfg.Storage)
	box, err := pickBackend(*flagDst, crypt)
	if err != nil {
		slog.Error("destination format", "err", err)
		os.Exit(1)
	}
	idx := indexfile.New()
	resolver, err := importResolver(*flagLocksConf, *flagTo, *flagHomeTmpl)
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	// The readers of a folder's first key under user_key: password
	// (MAILCRYPT §14.7): the imported store's own ACL files decide them.
	if err := mailboxbuild.SetShareReaders(cryptCfg.ACL, mailboxbuild.RootsVia(func(_ context.Context, u string) (*mailbox.UserInfo, error) {
		return resolver.UserInfo(u, "")
	}, box)); err != nil {
		slog.Error("acl.global", "err", err)
		os.Exit(1)
	}
	opts := importOpts{
		Driver:    destinationDriver(*flagDst),
		IndexTmpl: *flagIndexTmpl,
		MailTmpl:  *flagMailTmpl,
		Crypt:     crypt,
		RefDict:   *flagRefDict,
		Skipped:   &skippedUsers{},
	}
	opts.Locker = copyLocker
	opts.Metadata = metadataDict
	// With a userdb in the config each account is written with the driver it
	// names; the copy keeps its own root (--to), so only the driver is taken.
	closeUserdb, err := userDrivers(cryptCfg, crypt, box, &opts)
	if err != nil {
		slog.Error("userdb", "err", err)
		os.Exit(1)
	}
	defer closeUserdb()
	slog.Info("destination layout", "driver", opts.Driver, "root", resolver.Root,
		"home_template", resolver.HomeTemplate, "index_path", resolver.DefaultIndexDir,
		"mail_path", resolver.DefaultMailPath)

	var migrated, skipped int
	err = filepath.WalkDir(*flagFrom, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(*flagFrom, path)
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 2 || !d.IsDir() {
			return nil
		}
		user := parts[1] + "@" + parts[0]
		m, s, err := migrateUser(walker, *flagFrom, box, idx, resolver, opts, user)
		migrated += m
		skipped += s
		return err
	})
	if err != nil {
		slog.Error("migration failed", "err", err)
		os.Exit(1)
	}
	if refStats != nil {
		slog.Info("migration complete", "migrated", migrated, "skipped", skipped,
			"src", *flagSrc, "dst", *flagDst,
			"from_index", refStats.FromIndex, "from_store_scan", refStats.FromRecords,
			"folders_with_index", refStats.FoldersIndexed, "folders_scanned", refStats.FoldersScanned)
		if refStats.FromRecords > 0 {
			slog.Warn("some mail was recovered from the store rather than read through a folder index; "+
				"those messages arrive with no flags and no keywords, and in the folder each was first saved to",
				"messages", refStats.FromRecords, "folders", refStats.FoldersScanned)
		}
		return
	}
	slog.Info("migration complete", "migrated", migrated, "skipped", skipped, "src", *flagSrc, "dst", *flagDst,
		"users_skipped_password_key", opts.Skipped.Password)
}

// skippedUsers counts the users a copy left where they are.
type skippedUsers struct {
	// Password are users whose reference key a password protects: a copy
	// has no login to open it (§14.13).
	Password int
}

// importResolver builds the destination layout from the same config the
// services read. --to names the root and overrides the config's, because an
// import writing somewhere else is the point of it.
//
// This used to be a hard-coded root and home template, and nothing else: the
// import wrote its indexes into the default layout while the server read the
// configured one, and every folder came up empty (#1562).
func importResolver(configPath, to, homeTmpl string) (*mailbox.Resolver, error) {
	cfg, err := guidConfig(configPath)
	if err != nil {
		return nil, err
	}
	return layoutResolver(cfg, to, homeTmpl), nil
}

// destinationDriver is the name the layout is keyed by, which is not always the
// name on the command line: --dst dbox is sdbox's alias.
func destinationDriver(dst string) string {
	switch strings.ToLower(dst) {
	case "sdbox", "dbox":
		return "sdbox"
	default:
		return strings.ToLower(dst)
	}
}

func pickBackend(dst string, crypt *mailcrypt.Layer) (mailbox.MailboxBackend, error) {
	switch strings.ToLower(dst) {
	case "sdbox", "dbox":
		return dboxv2.New(dboxv2.WithCrypt(crypt)), nil
	case "mdbox":
		return mdbox.New(mdbox.WithCrypt(crypt)), nil
	default:
		return nil, fmt.Errorf("unknown --dst %q (want sdbox|mdbox)", dst)
	}
}

// importOpts is what the resolver alone cannot say: which driver's layout the
// destination is written in, and any per-user location the operator supplies
// offline instead of through a userdb.
type importOpts struct {
	Driver    string
	IndexTmpl string
	MailTmpl  string
	// Crypt opens a source body the reference encrypted, before the save
	// would refuse it as planted, and seals the destination.
	Crypt *mailcrypt.Layer
	// Metadata is the METADATA dict; each user brought in is marked skipped
	// there, so a mailbox from elsewhere gets no welcome. Nil when none.
	Metadata dict.Dict
	// Locker serializes the drop of a user's count summary with the
	// services' writers; nil without a locks_client config.
	Locker locks.Locker
	// RefDict is the reference's attribute dict; Skipped counts the users
	// the copy leaves where they are.
	RefDict string
	Skipped *skippedUsers
	// UserDriver is the driver an account's userdb names, "" when it names
	// none; nil without a userdb. Backend builds the destination for it.
	UserDriver func(user string) (string, error)
	Backend    func(driver string) (mailbox.MailboxBackend, error)
}

// userInfoFor builds the destination account exactly as a session would see it.
//
// Driver is not decoration: the per-folder index directory is the index root
// joined with the *driver's* sub-layout, so an empty driver writes a dbox store's
// index into the maildir layout -- dotted folders at the home root, where no
// server looks (#1562).
func userInfoFor(resolver *mailbox.Resolver, o importOpts, user string) (*mailbox.UserInfo, error) {
	info, err := resolver.UserInfo(user, "")
	if err != nil {
		return nil, err
	}
	info.Driver = o.Driver
	// Same helper the resolver and the userdb overlay use, so "%h/index" here
	// means what it means everywhere else.
	if o.IndexTmpl != "" {
		info.IndexDir = mailbox.ExpandLocation(o.IndexTmpl, info.Home, user)
	}
	if o.MailTmpl != "" {
		info.MailPath = mailbox.ExpandLocation(o.MailTmpl, info.Home, user)
	}
	return info, nil
}

func migrateUser(walker sourceWalker, srcRoot string, boxBE mailbox.MailboxBackend, idxBE mailbox.IndexBackend, resolver *mailbox.Resolver, o importOpts, user string) (migrated, skipped int, _ error) {
	srcHome := userDir(srcRoot, user)
	// The account is written with the driver its userdb names, which the
	// server will read it with; --dst serves one whose userdb names none
	// (docs-internal#403).
	if o.UserDriver != nil {
		d, err := o.UserDriver(user)
		if err != nil {
			return 0, 0, fmt.Errorf("migrate: userdb %s: %w", user, err)
		}
		if d = strings.ToLower(d); d == "dbox" {
			d = "sdbox"
		}
		if d != "" && d != o.Driver {
			if d != "sdbox" && d != "mdbox" {
				return 0, 0, fmt.Errorf("migrate: %s: the userdb names %s, and the copy writes sdbox or mdbox", user, d)
			}
			be, err := o.Backend(d)
			if err != nil {
				return 0, 0, err
			}
			boxBE, o.Driver = be, d
		}
	}
	ck, err := sourceKeys(o.RefDict, srcHome, o.Crypt)
	if err != nil {
		return 0, 0, fmt.Errorf("migrate: reference keys of %s: %w", user, err)
	}
	if ck.skip {
		// The reference protects this user's key with a password; a copy
		// has no login. The mail stays where it is, and the run counts it.
		slog.Warn("migrate: user skipped, the reference's key is protected by a password", "user", user)
		if o.Skipped != nil {
			o.Skipped.Password++
		}
		return 0, 0, nil
	}
	info, err := userInfoFor(resolver, o, user)
	if err != nil {
		return 0, 0, err
	}
	box := boxBE.OpenUser(info)
	defer box.Close() //nolint:errcheck
	idx := idxBE.OpenUser(info)
	defer idx.Close() //nolint:errcheck
	mbox := mailboxbase.Open(box, idx)

	if err := box.Init(); err != nil {
		return 0, 0, fmt.Errorf("migrate: init %s: %w", user, err)
	}
	if o.Metadata != nil && !*flagDry {
		if err := welcome.MarkSkipped(context.Background(), o.Metadata, user, info.Home); err != nil {
			return 0, 0, fmt.Errorf("migrate: welcome entry %s: %w", user, err)
		}
	}
	// The import writes the index directly, past the count summary's writers:
	// the summary goes, and deliveries count from the index until rows return.
	defer func() {
		if r := mbox.StoreRoot(); r != "" {
			if err := mailops.DropSummary(o.Locker, user, r); err != nil {
				slog.Warn("migrate: folder count summary not dropped", "user", user, "err", err)
			}
		}
	}()

	createdFolders := map[string]bool{"INBOX": true}
	folders := map[string]*mailbox.Folder{}
	if !*flagDry {
		if err := ensureFolderKey(o.Crypt, box, user, "INBOX"); err != nil {
			return 0, 0, fmt.Errorf("folder key %s/INBOX: %w", user, err)
		}
	}

	// Folders first, messages after. A folder holding no mail is still the
	// user's, and creating destination folders lazily under the first message
	// dropped every empty one on the floor (#1563).
	if lister, ok := walker.(folderLister); ok && !*flagDry {
		names, err := lister.Folders(srcHome)
		if err != nil {
			return 0, 0, fmt.Errorf("migrate: list folders %s: %w", user, err)
		}
		for _, name := range names {
			name = mailbox.NormalizeName(name, info.SkipNFCNormalize)
			if createdFolders[name] {
				continue
			}
			if err := box.Create(name); err != nil {
				return 0, 0, fmt.Errorf("create %s/%s: %w", user, name, err)
			}
			if err := ensureFolderKey(o.Crypt, box, user, name); err != nil {
				return 0, 0, fmt.Errorf("folder key %s/%s: %w", user, name, err)
			}
			if _, err := mbox.Folder(name, uint32(os.Getpid())); err != nil {
				return 0, 0, fmt.Errorf("openfolder %s/%s: %w", user, name, err)
			}
			createdFolders[name] = true
		}
	}

	err = walker.Walk(srcHome, func(msg sourceMessage) error {
		// The migrator is an entry boundary like a protocol: a source folder
		// name in a decomposed form must land on disk in the same NFC form a
		// live session would create, since the drivers no longer normalise on
		// their own (#1113).
		msg.Folder = mailbox.NormalizeName(msg.Folder, info.SkipNFCNormalize)
		body, err := plainSource(o.Crypt, msg.Body, ck.keys)
		if err != nil {
			return fmt.Errorf("open %s/%s: %w", user, msg.Folder, err)
		}
		msg.Body = body
		// Lazy folder create + index OpenFolder.
		if !createdFolders[msg.Folder] {
			if err := box.Create(msg.Folder); err != nil {
				return fmt.Errorf("create %s/%s: %w", user, msg.Folder, err)
			}
			if !*flagDry {
				if err := ensureFolderKey(o.Crypt, box, user, msg.Folder); err != nil {
					return fmt.Errorf("folder key %s/%s: %w", user, msg.Folder, err)
				}
			}
			createdFolders[msg.Folder] = true
		}
		f, ok := folders[msg.Folder]
		if !ok {
			ff, err := mbox.Folder(msg.Folder, uint32(os.Getpid()))
			if err != nil {
				return fmt.Errorf("openfolder %s/%s: %w", user, msg.Folder, err)
			}
			folders[msg.Folder] = ff
			f = ff
		}

		if *flagDry {
			slog.Info("would migrate", "user", user, "folder", msg.Folder, "size", len(msg.Body))
			skipped++
			return nil
		}

		uid, err := idx.AllocateUID(f.ID)
		if err != nil {
			return fmt.Errorf("allocate %s/%s: %w", user, msg.Folder, err)
		}
		// Source GUID is preserved so EMAILID survives migration; zero means the
		// source had none and the driver mints one.
		flags, keywords := mailbox.SplitStoredFlags(msg.Flags)
		filename, vsize, guid, err := box.SaveReceived(msg.Folder, msg.bodyReader(), 0, int64(len(msg.Body)), flags, keywords, msg.GUID, msg.InternalDate)
		if err != nil {
			mailbox.ReleaseUID(idx, f.ID, uid)
			return fmt.Errorf("save %s/%s: %w", user, msg.Folder, err)
		}
		meta := &mailbox.MessageMeta{
			UID:          uid,
			Flags:        flags,
			Keywords:     keywords,
			Size:         uint32(len(msg.Body)),
			VSize:        vsize,
			InternalDate: msg.InternalDate,
			GUID:         guid,
		}
		// The uid is already ours, so the name is settled here rather than in an
		// allocating cycle (#1704, #1700).
		if err := mailboxbase.NameAndAppend(idx, box, f.ID, msg.Folder, filename, meta); err != nil {
			mailbox.ReleaseUID(idx, f.ID, uid)
			return fmt.Errorf("name and append %s/%s: %w", user, msg.Folder, err)
		}
		migrated++
		return nil
	})
	if err != nil {
		return migrated, skipped, err
	}
	return migrated, skipped, nil
}

// userDir maps user@domain → <root>/<domain>/<localpart>. Used
// when iterating the source tree to find per-user homes.
func userDir(root, user string) string {
	if at := strings.LastIndex(user, "@"); at >= 0 {
		return filepath.Join(root, user[at+1:], user[:at])
	}
	return filepath.Join(root, user)
}

// maildirFlags parses Maildir flag chars from a filename's ":2,<flags>" suffix.
func maildirFlags(filename string) []string {
	idx := strings.Index(filename, ":2,")
	if idx < 0 {
		return nil
	}
	var flags []string
	for _, c := range filename[idx+3:] {
		switch c {
		case 'D':
			flags = append(flags, `\Draft`)
		case 'F':
			flags = append(flags, `\Flagged`)
		case 'R':
			flags = append(flags, `\Answered`)
		case 'S':
			flags = append(flags, `\Seen`)
		case 'T':
			flags = append(flags, `\Deleted`)
		}
	}
	return flags
}

// plainSource is a source body as plaintext: an encrypted one decrypted with
// the configured keys, and a reference-format one also with the user's
// reference keys opened for the copy; a plaintext one as it is.
func plainSource(crypt *mailcrypt.Layer, body []byte, refKeys []*ecdh.PrivateKey) ([]byte, error) {
	switch mailcrypt.Classify(body) {
	case mailcrypt.Plain:
		return body, nil
	case mailcrypt.Reference:
		if len(refKeys) > 0 {
			r, err := refstream.NewReader(bytes.NewReader(body), append(append([]*ecdh.PrivateKey(nil), refKeys...), crypt.GlobalReferenceKeys()...)...)
			if err != nil {
				return nil, err
			}
			return io.ReadAll(r)
		}
	}
	o, err := crypt.Open(bytes.NewReader(body), nil)
	if err != nil {
		return nil, err
	}
	defer o.Close() //nolint:errcheck
	return io.ReadAll(o)
}

// userDrivers gives a copy the userdb of the config, when it names one: each
// account is written with the driver its userdb names, the destination of
// --dst (box) serving an account whose userdb names none (docs-internal#403).
// The returned func closes the userdb client.
func userDrivers(cfg *config.Config, crypt *mailcrypt.Layer, box mailbox.MailboxBackend, opts *importOpts) (func(), error) {
	if cfg.BackendAPI.AuthMasterAddr == "" {
		return func() {}, nil
	}
	authcl, err := guidAuthClient(cfg, guidOpts{})
	if err != nil {
		return nil, err
	}
	backends := map[string]mailbox.MailboxBackend{opts.Driver: box}
	opts.UserDriver = func(user string) (string, error) {
		pui, err := authcl.Userdb(context.Background(), user)
		if err != nil || pui == nil {
			return "", err
		}
		ui := &mailbox.UserInfo{}
		userdbinfo.Apply(ui, pui, user)
		return ui.Driver, nil
	}
	opts.Backend = func(driver string) (mailbox.MailboxBackend, error) {
		if be := backends[driver]; be != nil {
			return be, nil
		}
		be, err := pickBackend(driver, crypt)
		if err != nil {
			return nil, err
		}
		backends[driver] = be
		return be, nil
	}
	return func() { _ = authcl.Close() }, nil
}
