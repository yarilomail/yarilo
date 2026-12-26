package jmap

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The upload store's lock takes protocol.jmap.jmap_lock_ttl and _wait: a
// request waits for a live holder, and a lock nobody releases must not hold an
// account, so a request does not wait out a dead holder's lease either.

var errNoBlob = errors.New("jmap: no such blob")

// uploadID names an uploaded blob by content (INTERNALS §39).
type uploadID struct {
	sum  [sha256.Size]byte
	size int64
}

func (u uploadID) String() string {
	return "U" + hex.EncodeToString(u.sum[:]) + "-" + strconv.FormatInt(u.size, 10)
}

// parseUploadID accepts only the form String makes, with a size up to max;
// nothing else ever reaches a path.
func parseUploadID(s string, max int64) (uploadID, bool) {
	rest, ok := strings.CutPrefix(s, "U")
	if !ok {
		return uploadID{}, false
	}
	sum, size, ok := strings.Cut(rest, "-")
	if !ok || len(sum) != 2*sha256.Size || strings.ToLower(sum) != sum || size == "" || (len(size) > 1 && size[0] == '0') {
		return uploadID{}, false
	}
	var id uploadID
	if _, err := hex.Decode(id.sum[:], []byte(sum)); err != nil {
		return uploadID{}, false
	}
	n, err := strconv.ParseInt(size, 10, 64)
	if err != nil || n < 0 || n > max {
		return uploadID{}, false
	}
	id.size = n
	return id, true
}

// uploadStore is one account's uploaded blobs.
type uploadStore struct {
	dir, user, owner string
	locker           locks.Locker
	ttl              time.Duration
	// crypt seals blobs that land on the mail volume. A sealed blob is named
	// <id>.age: a blob is any bytes, an age file among them, so its first
	// bytes cannot tell the two apart. Under folder keys it is the user's
	// view: a blob belongs to no folder yet (MAILCRYPT §14.5).
	crypt *mailcrypt.Layer
	// ensureKey makes the user's key under the owner's lock, for the first
	// upload of a user who has none; nil outside folder keys.
	ensureKey func() error
	base      *mailcrypt.Layer
	ref       mailcrypt.FolderRef
}

const sealedSuffix = ".age"

func (h *userHandle) uploads(locker locks.Locker, ttl time.Duration, crypt *mailcrypt.Layer) (*uploadStore, error) {
	root := mailbox.ControlRoot(h.info)
	if root == "" {
		return nil, fmt.Errorf("jmap: no control root for %s", h.info.Username)
	}
	st := &uploadStore{
		dir:    filepath.Join(root, "jmap-blobs", "tmp"),
		user:   h.info.Username,
		owner:  locks.Owner(h.info.Username, h.info.LockID()),
		locker: locker,
		ttl:    ttl,
		crypt:  crypt,
		base:   crypt,
	}
	if crypt.FolderKeys() {
		st.ref = mailcrypt.FolderRef{User: h.info.Username, Root: storeRootOf(h.mbox)}
		if h.ops != nil {
			st.ensureKey = func() error { return h.ops.EnsureUserKey(h.mbox) }
		}
		v, err := crypt.ForUser(st.ref)
		if err != nil {
			return nil, err
		}
		st.crypt = v
	}
	return st, nil
}

func storeRootOf(b mailbox.Box) string {
	if r, ok := b.(interface{ StoreRoot() string }); ok {
		return r.StoreRoot()
	}
	return ""
}

// sealer is the view new blobs are sealed with: under folder keys the user's,
// made first under the owner's lock when the user has none, and two first
// uploads at once make one key (§14.3).
func (st *uploadStore) sealer() (*mailcrypt.Layer, error) {
	if st.crypt.HasKey() || st.ensureKey == nil {
		return st.crypt, nil
	}
	if err := st.ensureKey(); err != nil {
		return nil, err
	}
	v, err := st.base.ForUser(st.ref)
	if err != nil {
		return nil, err
	}
	st.crypt = v
	return v, nil
}

// sealed is a blob's stored bytes as they are, for a re-wrap into a folder;
// nil when the blob was not sealed.
func (st *uploadStore) sealed(ctx context.Context, id uploadID) ([]byte, error) {
	var out []byte
	err := st.locked(ctx, func() error {
		b, err := os.ReadFile(filepath.Join(st.dir, id.String()) + sealedSuffix)
		if err == nil {
			out = b
		}
		return nil
	})
	return out, err
}

func (st *uploadStore) locked(ctx context.Context, fn func() error) error {
	if st.locker == nil {
		return fn()
	}
	return locks.WithLockWaiting(locks.WithSite(ctx, "jmap-upload"), st.locker, "jmapblobs:"+st.user, st.owner,
		locktimes.Get().JMAPTTL, locktimes.Renew(locktimes.Get().JMAPTTL), locktimes.Get().JMAPWait, func(context.Context) error { return fn() })
}

// put stores r, at most max bytes; errTooLarge past it.
func (st *uploadStore) put(ctx context.Context, r io.Reader, max int64) (uploadID, error) {
	if err := os.MkdirAll(st.dir, 0o700); err != nil {
		return uploadID{}, fmt.Errorf("jmap/upload mkdir: %w", err)
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	part := filepath.Join(st.dir, "."+hex.EncodeToString(rnd[:])+".part")
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return uploadID{}, fmt.Errorf("jmap/upload create: %w", err)
	}
	defer os.Remove(part) //nolint:errcheck // gone after the rename
	// The id is the plaintext's: its digest and its size, which the client
	// is told and the sweep and the quota count by.
	hash := sha256.New()
	counted := &countWriter{w: hash}
	sealer, err := st.sealer()
	if err == nil {
		err = sealer.Encrypt(f, io.TeeReader(io.LimitReader(r, max+1), counted))
	}
	n := counted.n
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return uploadID{}, fmt.Errorf("jmap/upload write: %w", err)
	}
	if n > max {
		return uploadID{}, errTooLarge
	}
	id := uploadID{size: n}
	copy(id.sum[:], hash.Sum(nil))
	err = st.locked(ctx, func() error {
		final := filepath.Join(st.dir, id.String())
		if st.crypt.Writes() {
			final += sealedSuffix
		}
		if _, serr := os.Stat(final); serr == nil {
			now := time.Now()
			return os.Chtimes(final, now, now)
		}
		// The lock must still be ours before the write shows (#2835).
		if err := locks.Check(); err != nil {
			os.Remove(part) //nolint:errcheck
			return err
		}
		if rerr := os.Rename(part, final); rerr != nil {
			return rerr
		}
		st.sweepLocked()
		return nil
	})
	if err != nil {
		return uploadID{}, fmt.Errorf("jmap/upload store: %w", err)
	}
	return id, nil
}

// open hands back an open blob; a missing, expired or mis-sized one is
// errNoBlob. A sealed blob comes back decrypted.
func (st *uploadStore) open(ctx context.Context, id uploadID) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := st.locked(ctx, func() error {
		st.sweepLocked()
		base := filepath.Join(st.dir, id.String())
		if o, oerr := st.crypt.OpenFile(base + sealedSuffix); oerr == nil {
			if o.Size() != id.size {
				o.Close() //nolint:errcheck
				return errNoBlob
			}
			rc = o
			return nil
		}
		f, oerr := os.Open(base)
		if oerr != nil {
			return errNoBlob
		}
		if fi, serr := f.Stat(); serr != nil || fi.Size() != id.size {
			f.Close() //nolint:errcheck
			return errNoBlob
		}
		rc = f
		return nil
	})
	return rc, err
}

// pending is the size of the account's live blobs.
func (st *uploadStore) pending() int64 {
	entries, _ := os.ReadDir(st.dir)
	var total int64
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || strings.HasPrefix(e.Name(), ".") || time.Since(fi.ModTime()) > st.ttl {
			continue
		}
		// The plaintext's size, from the name: a sealed file is larger.
		if id, ok := parseUploadID(strings.TrimSuffix(e.Name(), sealedSuffix), 1<<62); ok {
			total += id.size
			continue
		}
		total += fi.Size()
	}
	return total
}

// sweepLocked removes blobs and part files older than the TTL.
func (st *uploadStore) sweepLocked() {
	entries, _ := os.ReadDir(st.dir)
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) <= st.ttl {
			continue
		}
		if rerr := os.Remove(filepath.Join(st.dir, e.Name())); rerr != nil && !os.IsNotExist(rerr) {
			slog.Warn("jmap: upload sweep", "user", st.user, "file", e.Name(), "err", rerr)
		}
	}
}

var errTooLarge = errors.New("jmap: upload over maxSizeUpload")

// handleUpload stores one blob for the caller (RFC 8620 §6.1).
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, id identity) {
	accountID := strings.Trim(strings.TrimPrefix(r.URL.Path, jmapcore.UploadPath), "/")
	if accountID != jmapcore.AccountID(id.user) {
		jmapcore.WriteProblem(w, http.StatusNotFound, "No such account")
		return
	}
	if s.opts.Storage == nil {
		jmapcore.WriteProblem(w, http.StatusServiceUnavailable, "Mail store unavailable")
		return
	}
	// maxConcurrentUpload is advertised with the value of maxConcurrentRequests.
	leave, ok := s.uploads.enter(id.user, s.opts.Limits.MaxConcurrentRequests)
	if !ok {
		overConcurrency(id, "maxConcurrentUpload").Write(w)
		return
	}
	defer leave()
	max := s.uploadMax()
	if r.ContentLength > max {
		writeLimit(w, "maxSizeUpload")
		return
	}
	h, err := s.opts.Storage.open(id.user, id.sessionID, id.password)
	if err != nil {
		slog.Warn("jmap: upload store open failed", "user", id.user, "err", err)
		jmapcore.WriteProblem(w, http.StatusServiceUnavailable, "Mail store unavailable")
		return
	}
	defer h.close()
	st, err := h.uploads(s.opts.Storage.Locker, s.opts.UploadTTL, s.opts.Storage.Crypt)
	if err != nil {
		jmapcore.WriteProblem(w, http.StatusServiceUnavailable, "Mail store unavailable")
		return
	}
	// Without a length the body is counted at the most it can be (§39); with
	// no cap there is no such number.
	size := r.ContentLength
	if size < 0 {
		size = 0
		if s.opts.Limits.MaxSizeUpload > 0 {
			size = max
		}
	}
	var refused *mailops.RefusedError
	if errors.As(h.ops.Quota.CheckUpload(st.pending()+size), &refused) {
		jmapcore.WriteProblem(w, http.StatusInsufficientStorage, "Account is over quota")
		return
	}
	blob, err := st.put(r.Context(), r.Body, max)
	switch {
	case errors.Is(err, errTooLarge):
		writeLimit(w, "maxSizeUpload")
		return
	case err != nil:
		slog.Warn("jmap: upload failed", "user", id.user, "err", err)
		jmapcore.WriteProblem(w, http.StatusServiceUnavailable, "Upload not stored")
		return
	}
	ctype := r.Header.Get("Content-Type")
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"accountId": jmapcore.AccountID(id.user), "blobId": blob.String(), "type": ctype, "size": blob.size,
	})
}

// uploadMax is jmap_max_size_upload; 0 is no cap, as at the login edge.
func (s *Server) uploadMax() int64 {
	if m := s.opts.Limits.MaxSizeUpload; m > 0 {
		return m
	}
	return math.MaxInt64 - 1
}

func writeLimit(w http.ResponseWriter, limit string) {
	(&jmapcore.RequestError{
		Type: jmapcore.ProblemLimit, Status: http.StatusRequestEntityTooLarge,
		Limit: limit, Detail: "The upload exceeds " + limit + ".",
	}).Write(w)
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return c.w.Write(p)
}
