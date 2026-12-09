// Package refimport reads the keys of a store the reference server wrote
// with folder keys (MAILCRYPT §14.13): its attribute dict, in the file
// driver's format, and the folder GUIDs its index and uidlist files name.
// It only reads; the ring writes what it finds into our key files.
package refimport

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxindex"
)

// ErrDictDriver is an attribute dict of a driver this reader does not read.
var ErrDictDriver = errors.New("refimport: attribute dict driver not read")

// DictPath reads a dict spec, "file:<path>", and expands %h and %{home} in
// the path to home. Any other driver is refused by name.
func DictPath(spec, home string) (string, error) {
	driver, path, ok := strings.Cut(spec, ":")
	if !ok || path == "" {
		return "", fmt.Errorf("refimport: attribute dict %q: want file:<path>", spec)
	}
	if driver != "file" {
		return "", fmt.Errorf("refimport: attribute dict driver %q: %w; only file is read", driver, ErrDictDriver)
	}
	path = strings.ReplaceAll(path, "%{home}", home)
	path = strings.ReplaceAll(path, "%h", home)
	return path, nil
}

// ReadFileDict reads the file driver's dict: a key line and a value line in
// turn, each tab-escaped. A missing file is an empty dict.
func ReadFileDict(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		key := tabUnescape(sc.Text())
		if !sc.Scan() {
			break
		}
		out[key] = tabUnescape(sc.Text())
	}
	return out, sc.Err()
}

// tabUnescape undoes the reference's tab escaping: \001 followed by 0, 1, t,
// r or n.
func tabUnescape(s string) string {
	if !strings.ContainsRune(s, '\001') {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\001' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case '0':
			b.WriteByte(0)
		case '1':
			b.WriteByte('\001')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'n':
			b.WriteByte('\n')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

const (
	boxCrypt  = "vendor/vendor.dovecot/pvt/crypt/"
	userCrypt = "vendor/vendor.dovecot/pvt/server/vendor/vendor.dovecot/pvt/crypt/"
)

// Copy is a folder key's copy for a reader: Grantee is the user's name, or
// "" for the copy kept unwrapped for anyone.
type Copy struct {
	Grantee string
	KeyID   string
	Value   string
}

// Folder is what the dict holds for one folder GUID.
type Folder struct {
	// Keys are the private key attributes by key id.
	Keys map[string]string
	// Publics are the public key attributes by key id.
	Publics map[string]string
	Active  string
	Copies  []Copy
}

// Attrs are the crypt attributes of one user's dict.
type Attrs struct {
	// UserKeys are the user's private key attributes by key id; UserPublics
	// their public ones; UserActive the active id.
	UserKeys    map[string]string
	UserPublics map[string]string
	UserActive  string
	// Folders by GUID, hex.
	Folders map[string]*Folder
}

// Collect takes the crypt attributes out of a user's dict.
func Collect(dict map[string]string) *Attrs {
	a := &Attrs{UserKeys: map[string]string{}, UserPublics: map[string]string{}, Folders: map[string]*Folder{}}
	for key, value := range dict {
		scope, rest, ok := strings.Cut(key, "/")
		if !ok || (scope != "priv" && scope != "shared") {
			continue
		}
		guid, attr, ok := strings.Cut(rest, "/")
		if !ok {
			continue
		}
		guid = strings.ToLower(guid)
		if tail, ok := strings.CutPrefix(attr, userCrypt); ok {
			switch {
			case tail == "active":
				a.UserActive = value
			case strings.HasPrefix(tail, "privkeys/"):
				a.UserKeys[strings.TrimPrefix(tail, "privkeys/")] = value
			case strings.HasPrefix(tail, "pubkeys/"):
				a.UserPublics[strings.TrimPrefix(tail, "pubkeys/")] = value
			}
			continue
		}
		tail, ok := strings.CutPrefix(attr, boxCrypt)
		if !ok {
			continue
		}
		f := a.Folders[guid]
		if f == nil {
			f = &Folder{Keys: map[string]string{}, Publics: map[string]string{}}
			a.Folders[guid] = f
		}
		switch {
		case tail == "active":
			f.Active = value
		case strings.HasPrefix(tail, "pubkeys/"):
			f.Publics[strings.TrimPrefix(tail, "pubkeys/")] = value
		case strings.HasPrefix(tail, "privkeys/"):
			id := strings.TrimPrefix(tail, "privkeys/")
			hexUser, keyID, shared := strings.Cut(id, "/")
			switch {
			case shared:
				name, err := hex.DecodeString(hexUser)
				if err != nil {
					continue
				}
				f.Copies = append(f.Copies, Copy{Grantee: string(name), KeyID: keyID, Value: value})
			case scope == "shared":
				f.Copies = append(f.Copies, Copy{KeyID: id, Value: value})
			default:
				f.Keys[id] = value
			}
		}
	}
	return a
}

// MaildirGUID is the folder GUID the reference's uidlist header names, the
// "G" field of its first line; false without one.
func MaildirGUID(dir string) (string, bool, error) {
	return UIDListGUID(filepath.Join(dir, "dovecot-uidlist"))
}

// UIDListGUID is the folder GUID a uidlist file's header names, the "G"
// field of its first line; false without one or without the file.
func UIDListGUID(path string) (string, bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer f.Close() //nolint:errcheck
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return "", false, sc.Err()
	}
	for _, fld := range strings.Fields(sc.Text())[1:] {
		if len(fld) == 33 && fld[0] == 'G' {
			if _, err := hex.DecodeString(fld[1:]); err == nil {
				return strings.ToLower(fld[1:]), true, nil
			}
		}
	}
	return "", false, nil
}

// Header extensions of the reference's dbox drivers, which carry the folder
// GUID.
const (
	SdboxHeader = "dbox-hdr"
	MdboxHeader = "mdbox-hdr"
)

// DboxGUID is the folder GUID the reference's index names in its header
// extension ext (SdboxHeader or MdboxHeader): after a 32-bit field (sdbox: rebuild count, mdbox: map
// uid validity) come the 16 bytes of the GUID. The header is the base
// index's with the log's updates on it: a folder with no base index yet
// keeps it only in its log. false without one.
func DboxGUID(indexDir, ext string) (string, bool, error) {
	var exts []dboxindex.Extension
	var hdr []byte
	b, err := os.ReadFile(filepath.Join(indexDir, "dovecot.index"))
	switch {
	case err == nil:
		h, err := dboxindex.ParseHeader(b)
		if err != nil {
			return "", false, err
		}
		if exts, err = dboxindex.ParseExtensions(b, h); err != nil {
			return "", false, err
		}
		if e, ok := dboxindex.Find(exts, ext); ok {
			hdr = e.HeaderData
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", false, err
	}
	logb, err := os.ReadFile(filepath.Join(indexDir, "dovecot.index.log"))
	switch {
	case err == nil:
		lh, err := dboxindex.ParseLogHeader(logb)
		if err != nil {
			return "", false, err
		}
		if hdr, _, err = dboxindex.ExtHeaderFromLog(logb, int(lh.HeaderSize), exts, ext, hdr); err != nil {
			return "", false, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return "", false, err
	}
	if len(hdr) < 20 {
		return "", false, nil
	}
	g := hdr[4:20]
	if binary.BigEndian.Uint64(g[:8]) == 0 && binary.BigEndian.Uint64(g[8:]) == 0 {
		return "", false, nil
	}
	return hex.EncodeToString(g), true, nil
}
