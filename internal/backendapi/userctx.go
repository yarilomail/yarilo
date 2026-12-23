package backendapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/nsopen"
	"github.com/yarilomail/yarilo/v2/internal/userdbinfo"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// userContext is the per-request storage state for a single user.
// Each request opens fresh namespace handles and Closes them; there is no
// cross-request state, so two admins acting on the same user never share
// half-resolved state.
type userContext struct {
	username string
	info     *mailbox.UserInfo
	owner    string
	// requestID identifies this admin request in held_by. An admin holder with
	// no id is as unattributable as a session with none (#1670).
	requestID string

	// handles maps namespace slug ("personal", "shared", "public") to its
	// opened handle. Personal is always present after open(); shared/public
	// only when configured.
	handles map[string]*nsBundle

	// mode is how this context opens: a namespace reached later opens the same
	// way the account did, or a read would create through the second one.
	mode openMode
}

// nsBundle is one namespace's storage state, backed by the same per-user
// MailboxBackend/IndexBackend as a real session.
type nsBundle struct {
	spec     config.NamespaceConfig
	info     *mailbox.UserInfo
	box      mailbox.UserMailbox
	idx      mailbox.UserIndex
	mbox     mailbox.Box
	location string
}

// accountNameOK refuses a name the layout cannot place: with %d in the home
// template a nameless domain resolves above every account (#1774).
func accountNameOK(r *mailbox.Resolver, username string) error {
	tmpl := r.HomeTemplate
	if tmpl == "" {
		tmpl = "%d/%u"
	}
	if !strings.Contains(tmpl, "%d") || strings.Contains(username, "@") {
		return nil
	}
	// Names what was checked: the userdb was not asked, and an operator sent
	// looking for a missing account would be looking in the wrong place.
	return fmt.Errorf("backendapi/userctx: %q carries no domain, and mail_home %q cannot place it",
		username, tmpl)
}

// errUserNotFound is an account the userdb does not know.
var errUserNotFound = errors.New("user not found")

// errUserdbUnavailable is a userdb that did not answer.
var errUserdbUnavailable = errors.New("the userdb did not answer")

// errNoMailHome is the answer a read gives for an account whose home is not on
// disk. A read never makes one (#1774).
var errNoMailHome = errors.New("no mail home for this user")

// readBundle answers a namespace for an operation that reads. A missing home is
// an answer, not a directory to create.
func readBundle(w http.ResponseWriter, s *Server, uc *userContext, namespace string) (*nsBundle, bool) {
	bundle, err := uc.ns(s, namespace)
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return nil, false
	}
	if bundle == nil {
		apiError(w, errNoMailHome.Error(), http.StatusNotFound)
		return nil, false
	}
	return bundle, true
}

// openUserContext builds a context for username. The personal handle is
// opened eagerly; shared/public are opened lazily by ns(). Returns an error
// if the personal handle fails to open (typically a missing/unreadable home
// dir); shared/public failures are reported per-call via ns().
func (s *Server) openUserContext(username string) (*userContext, error) {
	return s.openUserContextInner(username, openEager)
}

// openUserContextFor picks the opener by what the caller is about to do, for the
// entry points one function serves for both a read verb and a write one.
func (s *Server) openUserContextFor(username string, readOnly bool) (*userContext, error) {
	if readOnly {
		return s.openUserContextInner(username, openRead)
	}
	return s.openUserContextInner(username, openDeferred)
}

// openUserContextDeferred opens without Init, for a write entry point that
// checks what it was given before it makes anything.
func (s *Server) openUserContextDeferred(username string) (*userContext, error) {
	return s.openUserContextInner(username, openDeferred)
}

// openUserContextSettled is for a verb that reports what a folder holds: its
// Folder settles the folder as a SELECT does, and nothing is made by Init (#2391).
func (s *Server) openUserContextSettled(username string) (*userContext, error) {
	return s.openUserContextInner(username, openSettled)
}

// checkedMaterialise checks the names on a bundle that has touched no disk, and
// only then brings the account into being (#1774).
func checkedMaterialise(w http.ResponseWriter, b *nsBundle, readOnly bool, names ...string) bool {
	for _, name := range names {
		if name == "" {
			continue
		}
		if err := mailbox.CheckName(b.box, name); err != nil {
			apiError(w, err.Error(), http.StatusBadRequest)
			return false
		}
	}
	if readOnly {
		return true
	}
	if err := b.materialise(); err != nil {
		apiError(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	return true
}

// materialise brings the namespace into being, for a write entry point that has
// finished checking what it was given. Nothing before this call touches disk.
func (b *nsBundle) materialise() error {
	if b == nil {
		return errNoMailHome
	}
	if err := b.box.Init(); err != nil {
		return fmt.Errorf("mailbox init: %w", err)
	}
	return nil
}

// openUserContextReadOnly is like openUserContext but skips Init so no
// directories are created. When the user's home directory does not exist
// the personal namespace bundle is nil - callers must handle that case.
func (s *Server) openUserContextReadOnly(username string) (*userContext, error) {
	return s.openUserContextInner(username, openRead)
}

// openMode says what the caller will do with the account: make it, read it, or
// check its arguments first and make it after.
type openMode int

const (
	openEager openMode = iota
	openRead
	openDeferred
	// openSettled is openRead's refusal of a missing home with a box that
	// settles: a verb reporting what a folder holds (#2391).
	openSettled
)

func (s *Server) openUserContextInner(username string, mode openMode) (*userContext, error) {
	if username == "" {
		return nil, fmt.Errorf("backendapi/userctx: user required")
	}
	ui, pui, err := s.userInfo(username)
	if err != nil {
		return nil, err
	}
	reqID := locks.NewID()
	ui.SessionID = reqID
	uc := &userContext{
		username:  username,
		info:      ui,
		owner:     locks.Owner(username, reqID),
		requestID: reqID,
		handles:   make(map[string]*nsBundle),
		mode:      mode,
	}

	personalSpec, ok := s.personalSpec()
	if !ok {
		personalSpec = config.NamespaceConfig{Type: "personal", Prefix: "", Separator: "/", List: "yes"}
	}
	personalMB := s.mailboxForUser(pui)
	var bundle *nsBundle
	switch mode {
	case openRead:
		bundle, err = s.openNSReadOnly(personalSpec, ui, personalMB)
	case openDeferred:
		bundle, err = s.openNSDeferred(personalSpec, ui, personalMB)
	case openSettled:
		bundle, err = s.openNSSettled(personalSpec, ui, personalMB)
	default:
		bundle, err = s.openNS(personalSpec, ui, personalMB)
	}
	if err != nil {
		return nil, fmt.Errorf("backendapi/userctx: open personal: %w", err)
	}
	uc.handles["personal"] = bundle
	return uc, nil
}

// userInfo is the account a session opens: the userdb's home through the
// resolver. pui is nil without an auth client.
func (s *Server) userInfo(username string) (*mailbox.UserInfo, *protocol.UserInfo, error) {
	resolver := s.opts.Resolver
	if resolver == nil {
		resolver = &mailbox.Resolver{}
	}
	if err := accountNameOK(resolver, username); err != nil {
		return nil, nil, err
	}
	// The userdb first: its home is what a session opens, and an operator
	// command must not open another mailbox under the same name (#2024).
	var pui *protocol.UserInfo
	if s.opts.AuthClient != nil {
		var err error
		pui, err = s.opts.AuthClient.Userdb(context.Background(), username)
		if err != nil {
			return nil, nil, fmt.Errorf("backendapi/userctx: userdb lookup: %w: %w", errUserdbUnavailable, err)
		}
		if pui == nil {
			return nil, nil, fmt.Errorf("backendapi/userctx: %w: %s", errUserNotFound, username)
		}
	}
	home := ""
	if pui != nil {
		home = pui.Home
	}
	ui, err := resolver.UserInfo(username, home)
	if err != nil {
		return nil, nil, err
	}
	if pui != nil {
		userdbinfo.Apply(ui, pui, username)
	}
	return ui, pui, nil
}

// Close releases every opened namespace handle. Always safe to call.
func (uc *userContext) Close() {
	for _, h := range uc.handles {
		if h == nil {
			continue
		}
		if h.box != nil {
			_ = h.box.Close()
		}
		if h.idx != nil {
			_ = h.idx.Close()
		}
	}
	uc.handles = nil
}

// ns returns the bundle for the named namespace, lazily opening shared/public
// on first use. Returns an error when the namespace is unknown or has no
// location.
func (uc *userContext) ns(s *Server, name string) (*nsBundle, error) {
	if name == "" {
		name = "personal"
	}
	if b, ok := uc.handles[name]; ok {
		return b, nil
	}
	spec, ok := s.namespaceByName(name)
	if !ok {
		return nil, fmt.Errorf("backendapi/userctx: namespace %q not configured", name)
	}
	if spec.Type == "personal" && !s.ownsStore(spec) {
		// already opened in openUserContext
		return nil, fmt.Errorf("backendapi/userctx: personal namespace must be opened at construction")
	}
	if spec.Location == "" {
		return nil, fmt.Errorf("backendapi/userctx: namespace %q has no location", name)
	}
	var nsInfo *mailbox.UserInfo
	var err error
	if mailbox.PrefixIsOwnerTemplated(spec.Prefix) {
		// uc.info is the owner's resolved userdb identity (the caller opened the
		// context for the extracted owner), so the root and driver come from the
		// owner's mail_location; the template fills only the gaps -- the same
		// producer the IMAP path uses (#1142). base carries the deployment-wide
		// storage-name form (#1078, #1092), not the owner: it must not vary per
		// user the day the userdb starts answering those fields, so it comes from
		// the resolver's deployment defaults, not from uc.info.
		nsInfo, err = nsopen.Owner(ownerNamespace(spec), uc.info, s.deploymentBase())
		if err != nil {
			return nil, fmt.Errorf("backendapi/userctx: namespace %q: %w", name, err)
		}
	} else {
		// Against the user's own identity, as the session servers parse it: "%h"
		// is otherwise left unexpanded, and a per-user location is not found.
		var valid bool
		nsInfo, valid, err = nsopen.Fixed(fixedNamespace(spec), uc.info, uc.info, nsopen.Kind(fixedNamespace(spec)))
		if err != nil {
			return nil, fmt.Errorf("backendapi/userctx: namespace %q: %w", name, err)
		}
		if !valid {
			return nil, fmt.Errorf("backendapi/userctx: namespace %q location empty", name)
		}
	}
	// No Init unless the caller opened eagerly; no refusal either, since outside
	// the personal namespace the home is the owner's and gates nothing here.
	var b *nsBundle
	if uc.mode == openEager {
		b, err = s.openNS(spec, nsInfo, nil)
	} else {
		b, err = s.openNSDeferred(spec, nsInfo, nil)
	}
	if err != nil {
		return nil, fmt.Errorf("backendapi/userctx: open %q: %w", name, err)
	}
	uc.handles[name] = b
	return b, nil
}

// subsFileFor returns the subscription filename for a namespace bundle.
// Personal keeps the bare "subscriptions" filename so an upgrade does not
// orphan existing state; non-personal namespaces use "subscriptions-<slug>"
// siblings in their own home.
func subsFileFor(spec config.NamespaceConfig) string {
	return mailbox.NamespaceSubsFile(spec.Prefix, spec.Separator, spec.Type)
}

// mailboxForUser returns the MailboxBackend that matches the driver in
// pui.MailLocation. Falls back to opts.Mailbox when pui is nil, has no
// MailLocation, or the factory is not configured.
func (s *Server) mailboxForUser(pui *protocol.UserInfo) mailbox.MailboxBackend {
	if pui == nil || pui.MailLocation == "" {
		return s.opts.Mailbox
	}
	colon := strings.IndexByte(pui.MailLocation, ':')
	if colon < 0 {
		return s.opts.Mailbox
	}
	return s.mailboxForDriver(strings.ToLower(pui.MailLocation[:colon]))
}

// openNS instantiates one namespace's box+idx. mb overrides the backend when
// non-nil (per-user driver selection); nil falls back to the per-namespace or
// global default. Init runs to materialise the on-disk root.
func (s *Server) openNS(spec config.NamespaceConfig, ui *mailbox.UserInfo, mb mailbox.MailboxBackend) (*nsBundle, error) {
	return s.openNSInner(spec, ui, mb, openEager)
}

// openNSReadOnly is like openNS but skips Init so no directories are created.
// Returns (nil, nil) when the home directory does not exist; callers treat
// that as an empty namespace rather than an error.
func (s *Server) openNSReadOnly(spec config.NamespaceConfig, ui *mailbox.UserInfo, mb mailbox.MailboxBackend) (*nsBundle, error) {
	if ui.Home != "" {
		if _, err := os.Stat(ui.Home); os.IsNotExist(err) {
			return nil, nil
		}
	}
	return s.openNSInner(spec, ui, mb, openRead)
}

// openNSSettled is openNSReadOnly's (nil, nil) for a missing home, and otherwise
// a bundle whose Folder settles.
func (s *Server) openNSSettled(spec config.NamespaceConfig, ui *mailbox.UserInfo, mb mailbox.MailboxBackend) (*nsBundle, error) {
	if ui.Home != "" {
		if _, err := os.Stat(ui.Home); os.IsNotExist(err) {
			return nil, nil
		}
	}
	return s.openNSInner(spec, ui, mb, openDeferred)
}

// openNSDeferred opens a namespace without Init: the bundle a write validates on
// before it materialises anything, since the name rules need no disk.
func (s *Server) openNSDeferred(spec config.NamespaceConfig, ui *mailbox.UserInfo, mb mailbox.MailboxBackend) (*nsBundle, error) {
	return s.openNSInner(spec, ui, mb, openDeferred)
}

func (s *Server) openNSInner(spec config.NamespaceConfig, ui *mailbox.UserInfo, mb mailbox.MailboxBackend, mode openMode) (*nsBundle, error) {
	if mb == nil {
		mb = s.mailboxBackendFor(spec, ui)
	}
	if mb == nil {
		return nil, fmt.Errorf("backendapi: no mailbox backend wired")
	}
	if s.opts.Index == nil {
		return nil, fmt.Errorf("backendapi: no index backend wired")
	}
	settle := nsopen.Deferred
	if mode == openEager {
		settle = nsopen.Init
	}
	// A read settles nothing: the adoption and the reconcile belong to a
	// session that owns the mailbox, not to a diagnostic reading it (#1774).
	var boxOpts []mailboxbase.BoxOption
	if mode == openRead {
		boxOpts = append(boxOpts, mailboxbase.ReadOnly())
	}
	o, err := nsopen.Open(mb, s.opts.Index, ui, settle, false, boxOpts...)
	if err != nil {
		return nil, err
	}
	bundle := &nsBundle{
		spec:     spec,
		info:     ui,
		box:      o.Store,
		idx:      o.Index,
		mbox:     o.Box,
		location: ui.Home,
	}
	return bundle, nil
}

// mailboxBackendFor returns the backend for a namespace: the per-namespace
// override wins, otherwise the global default.
func (s *Server) mailboxBackendFor(spec config.NamespaceConfig, ui *mailbox.UserInfo) mailbox.MailboxBackend {
	return nsopen.Backends{
		Mailbox: s.opts.Mailbox, ByDriver: s.opts.MailboxByDriver, Overrides: s.opts.NamespaceMailboxes,
	}.For(spec.Prefix, ui)
}

// personalSpec returns the first declared personal namespace.
func (s *Server) personalSpec() (config.NamespaceConfig, bool) {
	for _, spec := range s.opts.Namespaces {
		if spec.Type == "personal" {
			return spec, true
		}
	}
	return config.NamespaceConfig{}, false
}

// namespaceByName looks up a namespace by its slug. Returns false when no
// match.
func (s *Server) namespaceByName(name string) (config.NamespaceConfig, bool) {
	for _, spec := range s.opts.Namespaces {
		if slugFor(spec) == name {
			return spec, true
		}
	}
	if name == "personal" {
		return config.NamespaceConfig{Type: "personal", Prefix: "", Separator: "/", List: "yes"}, true
	}
	return config.NamespaceConfig{}, false
}

// ownsStore reports a personal namespace with storage of its own, a virtual
// one: opened like any other, by the rule the session servers use.
func (s *Server) ownsStore(spec config.NamespaceConfig) bool {
	shapes := make([]mailbox.NamespaceShape, len(s.opts.Namespaces))
	at := -1
	for i, ns := range s.opts.Namespaces {
		shapes[i] = mailbox.NamespaceShape{Type: ns.Type, Location: ns.Location, Inbox: ns.Inbox}
		if ns.Prefix == spec.Prefix {
			at = i
		}
	}
	return mailbox.OwnsStore(shapes, at)
}

// deploymentBase is a user-less identity carrying only the deployment-wide
// storage-name form (StorageEscapeChar, SkipNFCNormalize). It is the base a
// namespace producer stamps so the same mailbox is spelled the same on disk for
// every user (#1078, #1092), independent of any one owner's userdb.
func (s *Server) deploymentBase() *mailbox.UserInfo {
	if s.opts.Resolver == nil {
		return nil
	}
	ui, err := s.opts.Resolver.UserInfo("", "")
	if err != nil {
		return nil
	}
	return ui
}

// sepByte returns the namespace separator as a byte, defaulting to '/'.
func sepByte(sep string) byte {
	if sep == "" {
		return '/'
	}
	return sep[0]
}

// slugFor returns the canonical slug for a namespace spec, so the wire
// identifier used by admin requests matches the on-disk per-namespace
// filenames.
func slugFor(spec config.NamespaceConfig) string {
	if name := strings.ToLower(strings.TrimSuffix(spec.Prefix, "/")); name != "" {
		return name
	}
	return strings.ToLower(spec.Type)
}

// folderHome returns the per-namespace home directory used to root
// user-state files (subscriptions, special_use).
func (b *nsBundle) folderHome() string { return b.info.Home }

// folderControlRoot returns the root for per-folder control files
// (yarilo-uidlist, subscriptions). When CONTROL= is configured this
// differs from folderHome.
func (b *nsBundle) folderControlRoot() string {
	return mailbox.ControlRoot(b.info)
}

// lockOwner is the identifier shown in yarilo-locks BUSY reports for any lock
// this admin request acquires. Format mirrors the session owner so operators
// can correlate.
func (uc *userContext) lockOwner() string { return uc.owner }

// setActor records the acting identity for lock ownership, so an operator
// editing another account's namespace holds the lock under their own name, not
// the store owner's. No-op when actor is empty.
func (uc *userContext) setActor(actor string) {
	if actor == "" {
		return
	}
	if uc.requestID == "" {
		uc.requestID = locks.NewID()
	}
	uc.owner = locks.Owner(actor, uc.requestID)
}

// dirExists reports whether path is an existing directory.
func dirExists(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// fixedNamespace is spec as the opener reads it, the separator as written.
func fixedNamespace(spec config.NamespaceConfig) nsopen.Namespace {
	return nsopen.Namespace{Type: spec.Type, Prefix: spec.Prefix, Separator: spec.Separator, Location: spec.Location}
}

// ownerNamespace is fixedNamespace with an unset separator read as "/".
func ownerNamespace(spec config.NamespaceConfig) nsopen.Namespace {
	ns := fixedNamespace(spec)
	ns.Separator = string(sepByte(spec.Separator))
	return ns
}

// adminACLPolicy is the admin API's: it edits the files themselves, so no
// global rule or INBOX default stands in for what a file says.
var adminACLPolicy = acl.Policy{}
