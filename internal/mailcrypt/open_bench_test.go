package mailcrypt

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// benchBodies are the bodies a bench opens, round robin: a session opens
// many, each more than once.
const benchBodies = 256

type benchBody struct{ *bytes.Reader }

func (b benchBody) Size() int64 { return int64(b.Len()) }

// openBench seals benchBodies bodies through view and opens them, round
// robin, through the same view: the cost of FETCH BODY[] on a small message
// (docs-internal#398).
func openBench(b *testing.B, view *Layer) {
	b.Helper()
	plain := "Subject: s\r\n\r\n" + strings.Repeat("body text ", 200) + "\r\n"
	sealed := make([][]byte, benchBodies)
	for i := range sealed {
		var out bytes.Buffer
		if err := view.Seal(&out, strings.NewReader(plain)); err != nil {
			b.Fatal(err)
		}
		sealed[i] = out.Bytes()
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		o, err := view.Open(benchBody{bytes.NewReader(sealed[i%benchBodies])}, nil)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, o); err != nil {
			b.Fatal(err)
		}
		_ = o.Close()
	}
}

func benchIdentity(b *testing.B, keyType string) (age.Identity, age.Recipient) {
	b.Helper()
	id, pub, err := keyfile.NewIdentity(keyType)
	if err != nil {
		b.Fatal(err)
	}
	r, err := keyfile.ParseRecipient(pub)
	if err != nil {
		b.Fatal(err)
	}
	return id, r
}

// The same small bodies opened through the global key's layer and through a
// folder's view (keys: folder, user_key: server), both key types.
func BenchmarkOpen(b *testing.B) {
	for _, kt := range []string{keyfile.X25519, keyfile.Hybrid} {
		b.Run("global/"+kt, func(b *testing.B) {
			id, r := benchIdentity(b, kt)
			openBench(b, New(Options{Recipients: []age.Recipient{r}, Identities: []age.Identity{id}}))
		})
		b.Run("folder/"+kt, func(b *testing.B) {
			server, sr := benchIdentity(b, kt)
			ring := newRingWith(RingOptions{KeyType: kt, UserKey: "server",
				ServerRecipient: sr, ServerIdentities: []age.Identity{server}}, 16, time.Now)
			root := b.TempDir()
			ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
			if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
				b.Fatal(err)
			}
			l := New(Options{Ring: ring})
			if err := l.EnsureFolderKey(ref); err != nil {
				b.Fatal(err)
			}
			view, err := l.For(ref)
			if err != nil {
				b.Fatal(err)
			}
			openBench(b, view)
		})
		b.Run("folder-password/"+kt, func(b *testing.B) {
			l := New(Options{Ring: newRingWith(RingOptions{KeyType: kt, UserKey: "password", PasswordDerivations: 1}, 16, time.Now)})
			root := b.TempDir()
			ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
			if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
				b.Fatal(err)
			}
			key, err := l.UnlockUser(ref, []byte("pw"), true)
			if err != nil {
				b.Fatal(err)
			}
			if err := l.EnsureFolderKey(ref); err != nil {
				b.Fatal(err)
			}
			ref.Key, ref.FileKeys = key, NewFileKeys()
			view, err := l.For(ref)
			if err != nil {
				b.Fatal(err)
			}
			openBench(b, view)
		})
		b.Run("public-password/"+kt, func(b *testing.B) {
			server, sr := benchIdentity(b, kt)
			l := New(Options{Ring: newRingWith(RingOptions{KeyType: kt, UserKey: "password", PasswordDerivations: 1,
				ServerRecipient: sr, ServerIdentities: []age.Identity{server}}, 16, time.Now)})
			root := b.TempDir()
			ref := FolderRef{User: "public", Root: root, Dir: filepath.Join(root, "Shared"), Folder: "Shared", Public: true}
			if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
				b.Fatal(err)
			}
			if err := l.EnsureFolderKey(ref); err != nil {
				b.Fatal(err)
			}
			view, err := l.For(ref)
			if err != nil {
				b.Fatal(err)
			}
			openBench(b, view)
		})
	}
}

// openPerView opens the bodies sealed through view, building the view anew
// for each open, as the drivers do: one For per FETCH of a body.
func openPerView(b *testing.B, view func() *Layer) {
	b.Helper()
	plain := "Subject: s\r\n\r\n" + strings.Repeat("body text ", 200) + "\r\n"
	v0 := view()
	sealed := make([][]byte, benchBodies)
	for i := range sealed {
		var out bytes.Buffer
		if err := v0.Seal(&out, strings.NewReader(plain)); err != nil {
			b.Fatal(err)
		}
		sealed[i] = out.Bytes()
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		o, err := view().Open(benchBody{bytes.NewReader(sealed[i%benchBodies])}, nil)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, o); err != nil {
			b.Fatal(err)
		}
		_ = o.Close()
	}
}

// The same bodies with the view built for each open (docs-internal#399).
func BenchmarkOpenNewView(b *testing.B) {
	for _, kt := range []string{keyfile.X25519, keyfile.Hybrid} {
		b.Run("global/"+kt, func(b *testing.B) {
			id, r := benchIdentity(b, kt)
			l := New(Options{Recipients: []age.Recipient{r}, Identities: []age.Identity{id}})
			ref := FolderRef{User: "u@x", Root: b.TempDir(), Folder: "INBOX"}
			openPerView(b, func() *Layer {
				v, err := l.For(ref)
				if err != nil {
					b.Fatal(err)
				}
				return v
			})
		})
		for _, mode := range []string{"folder-server", "folder-password", "public-password"} {
			b.Run(mode+"/"+kt, func(b *testing.B) {
				server, sr := benchIdentity(b, kt)
				o := RingOptions{KeyType: kt, UserKey: "server", PasswordDerivations: 1,
					ServerRecipient: sr, ServerIdentities: []age.Identity{server}}
				if mode != "folder-server" {
					o.UserKey = "password"
				}
				l := New(Options{Ring: newRingWith(o, 16, time.Now)})
				root := b.TempDir()
				ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
				if mode == "public-password" {
					ref.User, ref.Public = "public", true
				}
				if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
					b.Fatal(err)
				}
				if mode == "folder-password" {
					key, err := l.UnlockUser(ref, []byte("pw"), true)
					if err != nil {
						b.Fatal(err)
					}
					ref.Key, ref.FileKeys = key, NewFileKeys()
				}
				if err := l.EnsureFolderKey(ref); err != nil {
					b.Fatal(err)
				}
				openPerView(b, func() *Layer {
					v, err := l.For(ref)
					if err != nil {
						b.Fatal(err)
					}
					return v
				})
			})
		}
	}
}

// The parts of For, each alone, for a hybrid folder under user_key: server:
// what a view built for each open pays besides the open (docs-internal#399).
func BenchmarkForParts(b *testing.B) {
	kt := keyfile.Hybrid
	server, sr := benchIdentity(b, kt)
	ring := newRingWith(RingOptions{KeyType: kt, UserKey: "server",
		ServerRecipient: sr, ServerIdentities: []age.Identity{server}}, 16, time.Now)
	l := New(Options{Ring: ring})
	root := b.TempDir()
	ref := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX"), Folder: "INBOX"}
	if err := os.MkdirAll(ref.Dir, 0o700); err != nil {
		b.Fatal(err)
	}
	if err := l.EnsureFolderKey(ref); err != nil {
		b.Fatal(err)
	}
	f, err := ring.folder(ref.Dir)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("For", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := l.For(ref); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("folder-file", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := ring.folder(ref.Dir); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("recipient-parse", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := f.ActiveKey().Recipient(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("folder-identities", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, _, err := ring.folderIdentities(ref, f); err != nil {
				b.Fatal(err)
			}
		}
	})
}
