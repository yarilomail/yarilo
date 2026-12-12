package keyfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

// A folder key and a user key written to disk read back, and their private
// halves open only through the key that wraps them: the folder key through the
// user key, the user key through the server key. No private key in either file
// opens without one (§14.7's rule for the files themselves).
func TestKeyFilesRoundTripWrapped(t *testing.T) {
	for _, kt := range []string{X25519, Hybrid} {
		t.Run(kt, func(t *testing.T) {
			server, _ := age.GenerateX25519Identity()
			root, folderDir := t.TempDir(), t.TempDir()

			userID, userPub, err := NewIdentity(kt)
			if err != nil {
				t.Fatal(err)
			}
			wrapped, err := WrapIdentity(userID, server.Recipient())
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteUser(root, &User{Active: userPub, Keys: []UserKey{{Protection: "server", Public: userPub, Private: wrapped}}}); err != nil {
				t.Fatal(err)
			}
			userRcpt, _ := (&UserKey{Public: userPub}).Recipient()
			fk, folderID, err := NewFolderKey(kt, userRcpt)
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteFolder(folderDir, &Folder{Active: fk.ID, Keys: []FolderKey{fk}}); err != nil {
				t.Fatal(err)
			}

			u, err := ReadUser(root)
			if err != nil || u == nil {
				t.Fatalf("user key: %v %v", u, err)
			}
			gotUser, err := u.ActiveKey().Identity([]age.Identity{server})
			if err != nil {
				t.Fatalf("the server key does not open the user key: %v", err)
			}
			f, err := ReadFolder(folderDir)
			if err != nil || f.ActiveKey() == nil {
				t.Fatalf("folder keys: %+v %v", f, err)
			}
			gotFolder, err := f.ActiveKey().Identity(gotUser)
			if err != nil {
				t.Fatalf("the user key does not open the folder key: %v", err)
			}
			if gotFolder.(interface{ String() string }).String() != folderID.(interface{ String() string }).String() {
				t.Fatal("the folder key read back differs")
			}

			stranger, _ := age.GenerateX25519Identity()
			if _, err := u.ActiveKey().Identity([]age.Identity{stranger}); err == nil {
				t.Fatal("the user key opened without the server key")
			}
			if _, err := f.ActiveKey().Identity(stranger); err == nil {
				t.Fatal("the folder key opened without the user key")
			}
			for _, p := range []string{filepath.Join(root, UserFile), filepath.Join(folderDir, FolderFile)} {
				raw, _ := os.ReadFile(p)
				if strings.Contains(string(raw), "AGE-SECRET-KEY") {
					t.Fatalf("%s holds a private key in clear", p)
				}
			}
		})
	}
}

// A missing file reads as nothing, and a rewrite leaves no temporary file.
func TestKeyFilesMissingAndNoLeftovers(t *testing.T) {
	dir := t.TempDir()
	if f, err := ReadFolder(dir); f != nil || err != nil {
		t.Fatalf("a folder without keys read as %v, %v", f, err)
	}
	for i := 0; i < 3; i++ {
		if err := WriteFolder(dir, &Folder{Active: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != FolderFile {
		t.Fatalf("directory holds %v, want only %s", ents, FolderFile)
	}
}

// A file left aside by a crash between the write and the rename goes at the
// next rewrite; its name has no leading dot, which maildir would take for a
// subfolder, and IsKeyFile knows it.
func TestALeftoverTempFileGoesAtTheNextRewrite(t *testing.T) {
	// A folder name a glob would read as a pattern.
	dir := filepath.Join(t.TempDir(), "[Gmail]*?")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(dir, FolderFile+TempPrefix+"123")
	if err := os.WriteFile(left, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !IsKeyFile(filepath.Base(left)) || !IsKeyFile(FolderFile) || !IsKeyFile(UserFile) || IsKeyFile("cur") {
		t.Fatal("IsKeyFile does not tell the key files")
	}
	if err := WriteFolder(dir, &Folder{Active: "a"}); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != FolderFile {
		t.Fatalf("directory holds %v after the rewrite, want only %s", ents, FolderFile)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("%s starts with a dot", e.Name())
		}
	}
}

// The default key type is hybrid (owner, 2026-12-07): an unset key_type
// makes a post-quantum key; x25519 is made only when named.
func TestTheDefaultKeyTypeIsHybrid(t *testing.T) {
	for kt, want := range map[string]string{"": "age1pq1", Hybrid: "age1pq1", X25519: "age1"} {
		_, pub, err := NewIdentity(kt)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(pub, want) || (want == "age1" && strings.HasPrefix(pub, "age1pq1")) {
			t.Fatalf("key type %q made %s, want a %s key", kt, pub, want)
		}
	}
}
