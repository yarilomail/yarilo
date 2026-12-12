package refimport

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxref"
)

// Only the file driver is read; another is refused by its name (§14.12).
func TestAnAttributeDictOfAnotherDriverFailsWithItsName(t *testing.T) {
	p, err := DictPath("file:%h/dovecot-attributes", "/home/u")
	if err != nil || p != "/home/u/dovecot-attributes" {
		t.Fatalf("file: %q %v", p, err)
	}
	if p, _ := DictPath("file:%{home}/a", "/h"); p != "/h/a" {
		t.Fatalf("%%{home}: %q", p)
	}
	for _, driver := range []string{"redis", "sql", "proxy", "fs"} {
		_, err := DictPath(driver+":whatever", "/h")
		if !errors.Is(err, ErrDictDriver) || !strings.Contains(err.Error(), `"`+driver+`"`) {
			t.Fatalf("%s: %v", driver, err)
		}
	}
}

// The file dict: key and value lines in turn, tab-escaped.
func TestReadFileDict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dovecot-attributes")
	os.WriteFile(path, []byte("k1\nv1\nk\x01t2\na\x01nb\x011\x010\n"), 0o600) //nolint:errcheck
	d, err := ReadFileDict(path)
	if err != nil {
		t.Fatal(err)
	}
	if d["k1"] != "v1" || d["k\t2"] != "a\nb\x01\x00" || len(d) != 2 {
		t.Fatalf("%q", d)
	}
	if d, err := ReadFileDict(filepath.Join(t.TempDir(), "none")); err != nil || len(d) != 0 {
		t.Fatalf("a missing dict: %v %v", d, err)
	}
}

// Every attribute lands where the reference keeps it: user keys under the
// server prefix of INBOX, folder keys private to the folder, a reader's
// copy shared under the reader's hex name, anyone's under the key id alone.
func TestCollect(t *testing.T) {
	inbox, work := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	hexName := hex.EncodeToString([]byte("r@x"))
	a := Collect(map[string]string{
		"priv/" + inbox + "/" + userCrypt + "privkeys/u1":                 "UK",
		"priv/" + inbox + "/" + userCrypt + "pubkeys/u1":                  "UP",
		"shared/" + inbox + "/" + userCrypt + "active":                    "u1",
		"priv/" + work + "/" + boxCrypt + "privkeys/f1":                   "FK",
		"shared/" + work + "/" + boxCrypt + "pubkeys/f1":                  "FP",
		"shared/" + work + "/" + boxCrypt + "active":                      "f1",
		"shared/" + work + "/" + boxCrypt + "privkeys/" + hexName + "/f1": "RC",
		"shared/" + work + "/" + boxCrypt + "privkeys/f1":                 "AC",
		"priv/" + work + "/vendor/vendor.dovecot/pvt/other":               "x",
	})
	if a.UserKeys["u1"] != "UK" || a.UserPublics["u1"] != "UP" || a.UserActive != "u1" {
		t.Fatalf("user: %+v", a)
	}
	f := a.Folders[work]
	if f == nil || f.Keys["f1"] != "FK" || f.Publics["f1"] != "FP" || f.Active != "f1" || len(f.Keys) != 1 {
		t.Fatalf("folder: %+v", f)
	}
	got := map[string]string{}
	for _, c := range f.Copies {
		got[c.Grantee+"/"+c.KeyID] = c.Value
	}
	if got["r@x/f1"] != "RC" || got["/f1"] != "AC" || len(got) != 2 {
		t.Fatalf("copies: %v", got)
	}
}

func TestMaildirGUID(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "dovecot-uidlist"), []byte("3 V1700000000 N5 G8F2A5B1C3D4E5F60718293A4B5C6D7E8\n1 :a\n"), 0o600) //nolint:errcheck
	g, ok, err := MaildirGUID(dir)
	if err != nil || !ok || g != "8f2a5b1c3d4e5f60718293a4b5c6d7e8" {
		t.Fatalf("%q %v %v", g, ok, err)
	}
	if _, ok, err := MaildirGUID(t.TempDir()); ok || err != nil {
		t.Fatalf("no uidlist: %v %v", ok, err)
	}
}

// The reference's own index files: the GUID from the base index's header
// extension, from the log alone for a folder with no base yet, and from an
// sdbox log, each under its own driver's extension name.
func TestDboxGUID(t *testing.T) {
	for _, c := range []struct {
		name, file, ext string
		data            []byte
	}{
		{"mdbox base", "dovecot.index", MdboxHeader, dboxref.IndexBase(t)},
		{"mdbox log only", "dovecot.index.log", MdboxHeader, dboxref.IndexFreshLog(t)},
		{"sdbox log only", "dovecot.index.log", SdboxHeader, dboxref.SdboxInboxLog(t)},
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, c.file), c.data, 0o600) //nolint:errcheck
		g, ok, err := DboxGUID(dir, c.ext)
		if err != nil || !ok || len(g) != 32 || g == strings.Repeat("0", 32) {
			t.Fatalf("%s: %q %v %v", c.name, g, ok, err)
		}
		other := SdboxHeader
		if c.ext == SdboxHeader {
			other = MdboxHeader
		}
		if g2, ok, _ := DboxGUID(dir, other); ok {
			t.Fatalf("%s: another driver's extension gave %s", c.name, g2)
		}
	}
}
