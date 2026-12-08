package backendapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The key commands of MAILCRYPT §14.8. yarctl only sends these requests. A
// password travels in the request body and nowhere else: not in the URL, a
// header, a log line, an error text or a metric label.
func (s *Server) registerCryptKeyRoutes() {
	s.mux.Handle("POST /api/backend/crypt/user-key/generate", s.middleware(s.handleUserKeyGenerate))
	s.mux.Handle("GET /api/backend/crypt/user-key", s.middleware(s.handleUserKeyList))
	s.mux.Handle("POST /api/backend/crypt/user-key/export", s.middleware(s.handleUserKeyExport))
	s.mux.Handle("POST /api/backend/crypt/user-key/rewrap", s.middleware(s.handleUserKeyRewrap))
	s.mux.Handle("POST /api/backend/crypt/user-key/rewrap-folders", s.middleware(s.handleUserKeyRewrapFolders))
	s.mux.Handle("POST /api/backend/crypt/folder-key/generate", s.middleware(s.handleFolderKeyGenerate))
	s.mux.Handle("GET /api/backend/crypt/folder-key", s.middleware(s.handleFolderKeyList))
	s.mux.Handle("POST /api/backend/crypt/folder-key/export", s.middleware(s.handleFolderKeyExport))
	s.mux.Handle("POST /api/backend/crypt/folder-key/drop", s.middleware(s.handleFolderKeyDrop))
}

// cryptKeyRequest is the body of every key command.
type cryptKeyRequest struct {
	User      string   `json:"user"`
	Namespace string   `json:"namespace"`
	Folders   []string `json:"folders"`
	Password  string   `json:"password"`
	// RewrapFolders is user-key generate --rewrap-folders.
	RewrapFolders bool `json:"rewrap_folders"`
	// Confirm is export --confirm and drop --confirm.
	Confirm bool `json:"confirm"`
	// Key is the folder key id folder-key drop removes.
	Key string `json:"key"`
}

// decodeKeyRequest reads the body by hand, with an error text of its own: the
// decoder's names the character it stopped at, which may be a password's.
func decodeKeyRequest(w http.ResponseWriter, r *http.Request) (cryptKeyRequest, bool) {
	var req cryptKeyRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPasswordBody+1))
	if err != nil || len(body) > maxPasswordBody || json.Unmarshal(body, &req) != nil {
		apiError(w, "the body is not a JSON object of the key command", http.StatusBadRequest)
		return req, false
	}
	clear(body)
	if req.User == "" {
		apiError(w, errUserRequired.Error(), http.StatusBadRequest)
		return req, false
	}
	return req, true
}

// keyRing is the folder keys' ring, or a 409 under global keys.
func (s *Server) keyRing(w http.ResponseWriter) *mailcrypt.Ring {
	ring := s.opts.Crypt.KeyRing()
	if ring == nil {
		apiError(w, "the key commands need storage.mail_crypt keys: folder", http.StatusConflict)
	}
	return ring
}

// cryptRefOf is where box's folder keeps its keys.
func cryptRefOf(b *nsBundle, folder string) (mailcrypt.FolderRef, bool) {
	d, ok := mailbox.Driver(b.box).(interface {
		CryptRef(string) mailcrypt.FolderRef
	})
	if !ok {
		return mailcrypt.FolderRef{}, false
	}
	return d.CryptRef(folder), true
}

// keyError answers a key command's error by the table of §14.8; user is named
// in every refusal.
func keyError(w http.ResponseWriter, user, what string, err error) {
	switch {
	case errors.Is(err, keyfile.ErrWrongPassword):
		apiError(w, user+": the password does not open the user's key", http.StatusForbidden)
	case errors.Is(err, mailcrypt.ErrUserKeyLocked):
		apiError(w, user+": password mode: the user's key is locked; send the owner's password", http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrPasswordRequired):
		apiError(w, user+": password mode: send the password that will protect the key", http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrServerKeyMissing):
		apiError(w, user+": the user's key is protected by the server key, which is not mounted", http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrNoUserKey):
		apiError(w, user+": the user has no mail key yet", http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrNoFolderKeyFile):
		apiError(w, user+": the folder has no key yet", http.StatusNotFound)
	case errors.Is(err, mailbox.ErrNoKeyStore):
		apiError(w, "the key commands need storage.mail_crypt keys: folder", http.StatusConflict)
	case errors.Is(err, errNoMailHome):
		apiError(w, user+": "+errNoMailHome.Error(), http.StatusNotFound)
	default:
		slog.Warn("backendapi: crypt key command failed", "what", what, "user", user, "err", err)
		apiError(w, user+": "+what+" failed", http.StatusInternalServerError)
	}
}

// keyBundle opens req's namespace for a key command; write makes the
// account's home when it has none.
func (s *Server) keyBundle(w http.ResponseWriter, req cryptKeyRequest, write bool) (*userContext, *nsBundle, bool) {
	var uc *userContext
	var err error
	if write {
		uc, err = s.openUserContextDeferred(req.User)
	} else {
		uc, err = s.openUserContextReadOnly(req.User)
	}
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return nil, nil, false
	}
	b, err := uc.ns(s, req.Namespace)
	if err != nil {
		uc.Close()
		apiError(w, err.Error(), http.StatusBadRequest)
		return nil, nil, false
	}
	if write {
		if err := b.materialise(); err != nil {
			uc.Close()
			keyError(w, req.User, "open the account", err)
			return nil, nil, false
		}
	}
	return uc, b, true
}

func (s *Server) handleUserKeyGenerate(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeKeyRequest(w, r)
	if !ok || s.keyRing(w) == nil {
		return
	}
	if s.cryptJobRunning(req.User) {
		apiError(w, req.User+": the user's key is busy with a crypt job; try again when it ends", http.StatusConflict)
		return
	}
	uc, b, ok := s.keyBundle(w, req, true)
	if !ok {
		return
	}
	defer uc.Close()
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, b.mbox, b.info)
	var closeShared func()
	defer func() {
		if closeShared != nil {
			closeShared()
		}
	}()
	shared := func() ([]mailbox.KeyDir, error) {
		dirs, closeAll, err := s.sharedKeyDirs(r, req.User)
		closeShared = closeAll
		return dirs, err
	}
	folders, copies, err := ops.GenerateUserKey(b.mbox, []byte(req.Password), req.RewrapFolders, shared)
	if err != nil {
		keyError(w, req.User, "user-key generate", err)
		return
	}
	info, _ := s.opts.Crypt.KeyRing().UserKey(mustRef(b))
	slog.Info("backendapi: user key generated", "user", req.User, "protection", info.Protection,
		"rewrap_folders", req.RewrapFolders, "folders", folders, "copies", copies, "request_id", uc.requestID)
	apiJSON(w, map[string]any{"user": req.User, "protection": info.Protection, "active": info.Active,
		"folders_rewrapped": folders, "copies_rewrapped": copies})
}

// handleUserKeyRewrapFolders re-wraps every folder key and copy of the user to
// the active user key, adding none: a stopped generate --rewrap-folders run
// again. Under password the password opens the old keys; a key it does not
// open is left and counted.
func (s *Server) handleUserKeyRewrapFolders(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeKeyRequest(w, r)
	if !ok || s.keyRing(w) == nil {
		return
	}
	if s.cryptJobRunning(req.User) {
		apiError(w, req.User+": the user's key is busy with a crypt job; try again when it ends", http.StatusConflict)
		return
	}
	uc, b, ok := s.keyBundle(w, req, false)
	if !ok {
		return
	}
	defer uc.Close()
	if b == nil {
		apiJSON(w, map[string]any{"user": req.User, "skipped": errNoMailHome.Error(), "nothing_to_do": true})
		return
	}
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, b.mbox, b.info)
	var closeShared func()
	defer func() {
		if closeShared != nil {
			closeShared()
		}
	}()
	folders, copies, err := ops.RewrapFolders(b.mbox, []byte(req.Password), func() ([]mailbox.KeyDir, error) {
		dirs, closeAll, err := s.sharedKeyDirs(r, req.User)
		closeShared = closeAll
		return dirs, err
	})
	if err != nil {
		keyError(w, req.User, "user-key rewrap-folders", err)
		return
	}
	slog.Info("backendapi: user's folder keys re-wrapped", "user", req.User, "folders", folders, "copies", copies, "request_id", uc.requestID)
	apiJSON(w, map[string]any{"user": req.User, "folders_rewrapped": folders, "copies_rewrapped": copies})
}

// mustRef is the account's own key place (its INBOX's ref carries the root).
func mustRef(b *nsBundle) mailcrypt.FolderRef {
	ref, _ := cryptRefOf(b, "INBOX")
	return ref
}

// sharedKeyDirs are the key directories of other owners' folders where user
// holds copies, each with its owner's lock, found through the ACL registry.
func (s *Server) sharedKeyDirs(r *http.Request, user string) ([]mailbox.KeyDir, func(), error) {
	var ucs []*userContext
	closeAll := func() {
		for _, uc := range ucs {
			uc.Close()
		}
	}
	if s.opts.SharedDict == nil {
		return nil, closeAll, nil
	}
	owners, err := acl.OwnersForNow(r.Context(), s.opts.SharedDict, user, nil)
	if err != nil {
		return nil, closeAll, err
	}
	var out []mailbox.KeyDir
	for _, owner := range owners {
		if owner == user {
			continue
		}
		uc, err := s.openUserContextReadOnly(owner)
		if err != nil {
			return nil, closeAll, err
		}
		ucs = append(ucs, uc)
		b, err := uc.ns(s, "")
		if err != nil || b == nil {
			continue
		}
		entries, err := b.box.ListFolders()
		if err != nil {
			return nil, closeAll, err
		}
		ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, b.mbox, b.info)
		for _, e := range entries {
			ref, ok := cryptRefOf(b, e.Name)
			if !ok {
				break
			}
			f, err := keyfile.ReadFolder(ref.Dir)
			if err != nil {
				return nil, closeAll, err
			}
			if len(f.SharesOf(user)) == 0 {
				continue
			}
			out = append(out, mailbox.KeyDir{Dir: ref.Dir, Hold: ops.HoldKeys(b.mbox)})
		}
	}
	return out, closeAll, nil
}

func (s *Server) handleUserKeyList(w http.ResponseWriter, r *http.Request) {
	ring := s.keyRing(w)
	if ring == nil {
		return
	}
	req := cryptKeyRequest{User: r.URL.Query().Get("user"), Namespace: r.URL.Query().Get("namespace")}
	if req.User == "" {
		apiError(w, errUserRequired.Error(), http.StatusBadRequest)
		return
	}
	uc, b, ok := s.keyBundle(w, req, false)
	if !ok {
		return
	}
	defer uc.Close()
	if b == nil {
		apiJSON(w, mailcrypt.UserKeyInfo{User: req.User})
		return
	}
	info, err := ring.UserKey(mustRef(b))
	if err != nil {
		keyError(w, req.User, "user-key list", err)
		return
	}
	apiJSON(w, info)
}

func (s *Server) handleUserKeyExport(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeKeyRequest(w, r)
	if !ok {
		return
	}
	ring := s.keyRing(w)
	if ring == nil {
		return
	}
	if !req.Confirm {
		apiError(w, "export hands out a private key: send confirm", http.StatusBadRequest)
		return
	}
	uc, b, ok := s.keyBundle(w, req, false)
	if !ok {
		return
	}
	defer uc.Close()
	if b == nil {
		keyError(w, req.User, "user-key export", errNoMailHome)
		return
	}
	k, err := ring.ExportUserKey(mustRef(b), []byte(req.Password))
	if err != nil {
		keyError(w, req.User, "user-key export", err)
		return
	}
	slog.Info("backendapi: user key exported", "user", req.User, "key", k.ID, "request_id", uc.requestID)
	apiJSON(w, map[string]any{"user": req.User, "request_id": uc.requestID, "keys": []mailcrypt.ExportedKey{k}})
}

func (s *Server) handleUserKeyRewrap(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeKeyRequest(w, r)
	if !ok {
		return
	}
	ring := s.keyRing(w)
	if ring == nil {
		return
	}
	uc, b, ok := s.keyBundle(w, req, false)
	if !ok {
		return
	}
	defer uc.Close()
	if b == nil {
		apiJSON(w, map[string]any{"user": req.User, "rewrapped": false, "skipped": errNoMailHome.Error()})
		return
	}
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, b.mbox, b.info)
	var done bool
	err := ops.HoldKeys(b.mbox)(func() error {
		var err error
		done, err = ring.RewrapUserKey(mustRef(b))
		return err
	})
	if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
		apiError(w, req.User+": password mode: the user's key opens only with the password", http.StatusConflict)
		return
	}
	if err != nil {
		keyError(w, req.User, "user-key rewrap", err)
		return
	}
	apiJSON(w, map[string]any{"user": req.User, "rewrapped": done})
}

func (s *Server) handleFolderKeyGenerate(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeKeyRequest(w, r)
	if !ok {
		return
	}
	ring := s.keyRing(w)
	if ring == nil {
		return
	}
	if len(req.Folders) == 0 {
		apiError(w, errFolderRequired.Error(), http.StatusBadRequest)
		return
	}
	uc, b, ok := s.keyBundle(w, req, true)
	if !ok {
		return
	}
	defer uc.Close()
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, b.mbox, b.info)
	out := map[string]string{}
	for _, folder := range req.Folders {
		folder = mailbox.NormalizeName(folder, s.skipNFC())
		exists, err := b.box.FolderExists(folder)
		if err != nil {
			keyError(w, req.User, "folder-key generate", err)
			return
		}
		if !exists {
			apiError(w, req.User+": "+errFolderNotFound.Error()+": "+folder, http.StatusNotFound)
			return
		}
		ref, _ := cryptRefOf(b, folder)
		var id string
		err = ops.HoldKeys(b.mbox)(func() error {
			var err error
			id, err = ring.GenerateFolderKey(ref)
			return err
		})
		if err != nil {
			keyError(w, req.User, "folder-key generate", err)
			return
		}
		out[folder] = id
	}
	apiJSON(w, map[string]any{"user": req.User, "active": out})
}

func (s *Server) handleFolderKeyList(w http.ResponseWriter, r *http.Request) {
	ring := s.keyRing(w)
	if ring == nil {
		return
	}
	q := r.URL.Query()
	req := cryptKeyRequest{User: q.Get("user"), Namespace: q.Get("namespace"), Folders: q["folder"]}
	if req.User == "" {
		apiError(w, errUserRequired.Error(), http.StatusBadRequest)
		return
	}
	uc, b, ok := s.keyBundle(w, req, false)
	if !ok {
		return
	}
	defer uc.Close()
	out := map[string]*mailcrypt.FolderKeyInfo{}
	if b != nil {
		folders := req.Folders
		if len(folders) == 0 {
			entries, err := b.box.ListFolders()
			if err != nil {
				keyError(w, req.User, "folder-key list", err)
				return
			}
			for _, e := range entries {
				folders = append(folders, e.Name)
			}
		}
		for _, folder := range folders {
			ref, ok := cryptRefOf(b, mailbox.NormalizeName(folder, s.skipNFC()))
			if !ok {
				break
			}
			info, err := ring.FolderKeys(ref.Dir)
			if err != nil {
				keyError(w, req.User, "folder-key list", err)
				return
			}
			out[folder] = info
		}
	}
	apiJSON(w, map[string]any{"user": req.User, "folders": out})
}

func (s *Server) handleFolderKeyExport(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeKeyRequest(w, r)
	if !ok {
		return
	}
	ring := s.keyRing(w)
	if ring == nil {
		return
	}
	if !req.Confirm {
		apiError(w, "export hands out private keys: send confirm", http.StatusBadRequest)
		return
	}
	if len(req.Folders) != 1 {
		apiError(w, "folder-key export takes one folder", http.StatusBadRequest)
		return
	}
	uc, b, ok := s.keyBundle(w, req, false)
	if !ok {
		return
	}
	defer uc.Close()
	if b == nil {
		keyError(w, req.User, "folder-key export", errNoMailHome)
		return
	}
	folder := mailbox.NormalizeName(req.Folders[0], s.skipNFC())
	ref, _ := cryptRefOf(b, folder)
	keys, err := ring.ExportFolderKeys(ref, []byte(req.Password))
	if err != nil {
		keyError(w, req.User, "folder-key export", err)
		return
	}
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.ID
	}
	slog.Info("backendapi: folder keys exported", "user", req.User, "folder", folder, "keys", ids, "request_id", uc.requestID)
	apiJSON(w, map[string]any{"user": req.User, "folder": folder, "request_id": uc.requestID, "keys": keys})
}

// handleFolderKeyDrop removes an old folder key and every sharee's copy
// (MAILCRYPT §14.9), after counting, under the owner's thread lock, the
// messages sealed to it: the folder's, and on mdbox the records expunged but
// not yet purged. 200 dropped; 409 messages are sealed to it, it is the active
// key, or the user key that opens it is locked; 404 no such key.
func (s *Server) handleFolderKeyDrop(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeKeyRequest(w, r)
	if !ok {
		return
	}
	ring := s.keyRing(w)
	if ring == nil {
		return
	}
	switch {
	case len(req.Folders) != 1:
		apiError(w, "folder-key drop takes one folder", http.StatusBadRequest)
		return
	case req.Key == "":
		apiError(w, "folder-key drop needs the key id (crypt folder-key list)", http.StatusBadRequest)
		return
	case !req.Confirm:
		apiError(w, "folder-key drop removes a key for good: send confirm", http.StatusBadRequest)
		return
	}
	uc, b, ok := s.keyBundle(w, req, true)
	if !ok {
		return
	}
	defer uc.Close()
	folder := mailbox.NormalizeName(req.Folders[0], s.skipNFC())
	exists, err := b.box.FolderExists(folder)
	if err != nil {
		keyError(w, req.User, "folder-key drop", err)
		return
	}
	if !exists {
		apiError(w, req.User+": "+errFolderNotFound.Error()+": "+folder, http.StatusNotFound)
		return
	}
	ref, _ := cryptRefOf(b, folder)
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, b.mbox, b.info)
	err = ops.HoldKeys(b.mbox)(func() error {
		return ring.DropFolderKey(ref, req.Key, []byte(req.Password), func(id age.Identity) (int, error) {
			return sealedToKey(b, folder, id)
		})
	})
	var sealed *mailcrypt.SealedToKeyError
	switch {
	case err == nil:
		slog.Info("backendapi: folder key dropped", "user", req.User, "folder", folder, "key", req.Key)
		apiJSON(w, map[string]any{"user": req.User, "folder": folder, "dropped": req.Key})
	case errors.As(err, &sealed):
		apiError(w, fmt.Sprintf("%s: messages are sealed to this key: %d", req.User, sealed.N), http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrActiveFolderKey):
		apiError(w, req.User+": the folder's active key is not dropped; generate a new one first", http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrNoSuchFolderKey):
		apiError(w, req.User+": the folder has no key "+req.Key, http.StatusNotFound)
	default:
		keyError(w, req.User, "folder-key drop", err)
	}
}

// sealedToKey counts folder's messages one of whose stanzas id opens, and on
// a store with records no folder references (mdbox: expunged, not yet
// purged) those records too: a body there can still come back.
func sealedToKey(b *nsBundle, folder string, id age.Identity) (int, error) {
	f, err := b.mbox.Folder(folder, 0)
	if err != nil {
		return 0, err
	}
	msgs, err := b.mbox.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range msgs {
		body, err := b.mbox.RawMessage(folder, m)
		if errors.Is(err, mailbox.ErrExpunged) {
			continue
		}
		if err != nil {
			return 0, err
		}
		yes, err := mailcrypt.SealedTo(body, id)
		_ = body.Close()
		if err != nil {
			return 0, err
		}
		if yes {
			n++
		}
	}
	if ur, ok := mailbox.Driver(b.box).(mailbox.UnreferencedRawReader); ok {
		err := ur.RawUnreferenced(func(_ uint32, body mailbox.RawBody) error {
			yes, err := mailcrypt.SealedTo(body, id)
			if yes {
				n++
			}
			return err
		})
		if err != nil {
			return 0, err
		}
	}
	return n, nil
}
