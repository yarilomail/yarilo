package mailcrypt

import (
	"bytes"
	"crypto/ecdh"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refimport"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

// The reference's own vectors (MAILCRYPT §14.12, the session report in
// docs-internal), made on the stand by the
// reference with keys and passwords made for them: per curve a user whose
// key is under NONE and one under PASSWORD, folder keys wrapped to it in
// INBOX and Work (two in Work, one no longer active), one message each, and
// a Shared folder with a reader's copy and anyone's. The reference could not
// make a user key under KEY (it crashes generating one); those are absent.
const vectorDir = "refimport/testdata/reference-keys"

// sdboxBodies are the message bodies of a reference sdbox file.
func sdboxBodies(t *testing.T, path string) [][]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for {
		i := bytes.Index(b, []byte("\x01\x02N"))
		if i < 0 {
			return out
		}
		b = b[i+3:]
		nl := bytes.IndexByte(b, '\n')
		n, err := strconv.ParseUint(strings.TrimSpace(string(b[:nl])), 16, 64)
		if err != nil {
			t.Fatalf("%s: message size %q", path, b[:nl])
		}
		b = b[nl+1:]
		out = append(out, b[:n])
		b = b[n:]
	}
}

func vectorPasswords(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(vectorDir, "passwords"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(l)
		out[strings.ToLower(f[0])] = f[1]
	}
	return out
}

// copyTree copies the vectors aside: the import writes key files beside the
// mail.
func copyTree(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if fi.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

// Every user of the vectors served in place: the import finds each folder by
// the GUID the reference's index log names, and the owner's session reads
// every message as the reference saved it. X448 users are refused by name.
func TestTheReferencesVectorsReadInPlace(t *testing.T) {
	pws := vectorPasswords(t)
	homes, _ := filepath.Glob(filepath.Join(vectorDir, "home", "u-*"))
	if len(homes) != 10 {
		t.Fatalf("%d vector users, want 10", len(homes))
	}
	read := 0
	for _, src := range homes {
		user := filepath.Base(src)
		t.Run(user, func(t *testing.T) {
			parts := strings.Split(user, "-") // u, curve, protection
			curve, protection := parts[1], parts[2]
			home := copyTree(t, src)
			dict, err := refimport.ReadFileDict(filepath.Join(home, "dovecot-attributes"))
			if err != nil {
				t.Fatal(err)
			}
			attrs := refimport.Collect(dict)
			if curve == "x448" {
				for _, v := range attrs.UserKeys {
					if _, err := refstream.ParseKeyAttr(v); !errors.Is(err, refstream.ErrUnsupported) || !strings.Contains(err.Error(), "X448") {
						t.Fatalf("an X448 user key: %v", err)
					}
				}
				return
			}
			var folders []ReferenceFolder
			dirs := map[string]string{}
			for _, name := range []string{"INBOX", "Work", "Shared"} {
				dir := filepath.Join(home, "mail", "mailboxes", name, "dbox-Mails")
				if _, err := os.Stat(dir); err != nil {
					continue
				}
				guid, ok, err := refimport.DboxGUID(dir, refimport.SdboxHeader)
				if err != nil || !ok {
					t.Fatalf("%s: no GUID: %v", name, err)
				}
				fa := attrs.Folders[guid]
				if fa == nil || len(fa.Keys) == 0 {
					t.Fatalf("%s: the dict holds no key under its GUID %s", name, guid)
				}
				dirs[name] = dir
				folders = append(folders, ReferenceFolder{Dir: dir, Keys: fa.Keys, Publics: fa.Publics})
			}
			if len(dirs["Work"]) == 0 || len(attrs.Folders) < 2 {
				t.Fatalf("folders %v", dirs)
			}

			mode := "server"
			server, _ := age.GenerateX25519Identity()
			ro := RingOptions{KeyType: keyfile.X25519, UserKey: mode, ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}
			if protection == "password" {
				mode = "password"
				ro = RingOptions{KeyType: keyfile.X25519, UserKey: mode}
			}
			ring := NewRing(ro)
			l := New(Options{Ring: ring})
			root := home
			rep, err := ring.ImportReference(FolderRef{User: user, Root: root}, attrs.UserKeys, folders)
			if err != nil || len(rep.Refused) != 0 || rep.UserKeys != 1 {
				t.Fatalf("import %+v: %v", rep, err)
			}
			session := func(dir string) FolderRef { return FolderRef{User: user, Root: root, Dir: dir} }
			var key age.Identity
			var fk *FileKeys
			if mode == "password" {
				pw := []byte(pws[curve])
				if key, err = l.UnlockUser(session(dirs["INBOX"]), pw, true); err != nil {
					t.Fatal(err)
				}
				fk = l.SessionFileKeys(session(dirs["INBOX"]), pw)
			}
			for name, dir := range dirs {
				ref := session(dir)
				ref.Key, ref.FileKeys = key, fk
				v, err := l.For(ref)
				if err != nil {
					t.Fatal(err)
				}
				files, _ := filepath.Glob(filepath.Join(dir, "u.*"))
				for _, f := range files {
					for _, body := range sdboxBodies(t, f) {
						o, err := v.Open(bytes.NewReader(body), nil)
						if err != nil {
							t.Fatalf("%s %s: %v", name, filepath.Base(f), err)
						}
						got, _ := io.ReadAll(o)
						o.Close()
						// The message as it was saved: msg/<user>-<folder>-<n>,
						// n the sdbox file's uid. The reference keeps it with LF
						// line ends on disk, so CRLF is compared as LF.
						n := strings.TrimPrefix(filepath.Base(f), "u.")
						want, err := os.ReadFile(filepath.Join(vectorDir, "msg", user+"-"+name+"-"+n))
						if err != nil {
							t.Fatal(err)
						}
						want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
						if !bytes.Equal(got, want) {
							t.Fatalf("%s %s reads %q, saved %q", name, filepath.Base(f), got, want)
						}
						read++
					}
				}
			}
		})
	}
	// Four curves, two users each with three messages, and four Shared ones.
	if read != 4*2*3+4 {
		t.Fatalf("%d messages read, want %d", read, 4*2*3+4)
	}
}

// The Shared folder's two copies: the reader's, wrapped to the reader's user
// key, and anyone's, kept unwrapped; each opens the folder key, and it opens
// the message.
func TestTheReferencesSharedCopiesOpen(t *testing.T) {
	for _, curve := range []string{"prime256v1", "secp384r1", "secp521r1", "x25519"} {
		t.Run(curve, func(t *testing.T) {
			owner := filepath.Join(vectorDir, "home", "u-"+curve+"-none")
			reader := filepath.Join(vectorDir, "home", "r-"+curve)
			od, _ := refimport.ReadFileDict(filepath.Join(owner, "dovecot-attributes"))
			rd, _ := refimport.ReadFileDict(filepath.Join(reader, "dovecot-attributes"))
			oa, ra := refimport.Collect(od), refimport.Collect(rd)
			var readerKey *ecdh.PrivateKey
			for _, v := range ra.UserKeys {
				a, err := refstream.ParseKeyAttr(v)
				if err != nil {
					t.Fatal(err)
				}
				if readerKey, err = a.Open(nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(owner, "mail", "mailboxes", "Shared", "dbox-Mails")
			guid, _, _ := refimport.DboxGUID(dir, refimport.SdboxHeader)
			fa := oa.Folders[guid]
			if fa == nil || len(fa.Copies) != 2 {
				t.Fatalf("Shared: %+v", fa)
			}
			body := sdboxBodies(t, filepath.Join(dir, "u.1"))[0]
			for _, c := range fa.Copies {
				a, err := refstream.ParseKeyAttr(c.Value)
				if err != nil {
					t.Fatal(err)
				}
				var wrap *ecdh.PrivateKey
				if c.Grantee != "" {
					if c.Grantee != "r-"+curve {
						t.Fatalf("a copy for %q", c.Grantee)
					}
					wrap = readerKey
				} else if a.Protection != refstream.ProtectNone {
					t.Fatal("anyone's copy is wrapped")
				}
				k, err := a.Open(nil, wrap)
				if err != nil {
					t.Fatalf("%q's copy: %v", c.Grantee, err)
				}
				r, err := refstream.NewReader(bytes.NewReader(body), k)
				if err != nil {
					t.Fatalf("%q's copy opens no message: %v", c.Grantee, err)
				}
				got, _ := io.ReadAll(r)
				if !bytes.Contains(got, []byte("vector body u-"+curve+"-none Shared 1")) {
					t.Fatalf("%q's copy reads %q", c.Grantee, got)
				}
			}
		})
	}
}
