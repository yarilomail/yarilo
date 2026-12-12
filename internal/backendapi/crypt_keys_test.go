package backendapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type memKeyStore struct {
	mu sync.Mutex
	m  map[string]string
}

func (k *memKeyStore) Get(user string) (string, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[user]
	return v, ok, nil
}

func (k *memKeyStore) Set(user, id string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[user] = id
	return nil
}

func (k *memKeyStore) Delete(user string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, user)
	return nil
}

// keyRig is a backend API under keys: folder with one user_key setting, over
// a mail root its users' keys were made in under keyMode (the same, or
// another for a key made before a mode change).
type keyRig struct {
	t      *testing.T
	ts     *httptest.Server
	server *age.X25519Identity
}

func newKeyRig(t *testing.T, setting, keyMode string) *keyRig {
	t.Helper()
	root := t.TempDir()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	server, _ := age.GenerateX25519Identity()
	store := &memKeyStore{m: map[string]string{}}
	layer := func(mode string) *mailcrypt.Layer {
		o := mailcrypt.RingOptions{KeyType: keyfile.X25519, UserKey: mode, PasswordDerivations: 1,
			ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}}
		if mode == "none" {
			o.Store = store
		}
		return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(o)})
	}
	info, _ := resolver.UserInfo("alice@example.com", "")
	box := maildir.New(maildir.WithCrypt(layer(keyMode))).OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	if keyMode == "password" {
		release, err := box.(interface {
			UnlockUser([]byte, bool) (func(), error)
		}).UnlockUser([]byte("pw"), true)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	l := layer(setting)
	s := New(Options{
		Mailbox: maildir.New(maildir.WithCrypt(l)), Index: file.New(), Resolver: resolver, Crypt: l,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &keyRig{t: t, ts: ts, server: server}
}

func (k *keyRig) post(path string, body map[string]any) (int, string) {
	k.t.Helper()
	body["user"] = "alice@example.com"
	code, b := doJSON(k.t, k.ts, http.MethodPost, path, "", body)
	return code, string(b)
}

func (k *keyRig) get(path string) (int, string) {
	k.t.Helper()
	code, b := doJSON(k.t, k.ts, http.MethodGet, path, "", nil)
	return code, string(b)
}

// The mode table of MAILCRYPT §14.8, each command in each mode: what runs,
// the code and the refusal's text.
func TestTheKeyCommandsFollowTheModeTable(t *testing.T) {
	for _, mode := range []string{"server", "none", "password"} {
		t.Run(mode, func(t *testing.T) {
			k := newKeyRig(t, mode, mode)
			check := func(what string, code int, body string, want int, text string) {
				t.Helper()
				if code != want || !strings.Contains(body, text) {
					t.Fatalf("%s: %d %s, want %d with %q", what, code, body, want, text)
				}
			}

			code, body := k.get("/api/backend/crypt/user-key?user=alice@example.com")
			check("user-key list", code, body, 200, `"protection":"`+mode+`"`)

			code, body = k.get("/api/backend/crypt/folder-key?user=alice@example.com&folder=INBOX")
			check("folder-key list", code, body, 200, `"active"`)
			if strings.Contains(body, "AGE-SECRET-KEY") {
				t.Fatalf("folder-key list hands out key material: %s", body)
			}

			code, body = k.post("/api/backend/crypt/folder-key/generate", map[string]any{"folders": []string{"INBOX"}})
			check("folder-key generate", code, body, 200, `"INBOX"`)

			code, body = k.post("/api/backend/crypt/user-key/export", map[string]any{})
			check("export without confirm", code, body, 400, "confirm")

			code, body = k.post("/api/backend/crypt/user-key/export", map[string]any{"confirm": true})
			code2, body2 := k.post("/api/backend/crypt/folder-key/export", map[string]any{"confirm": true, "folders": []string{"INBOX"}})
			code3, body3 := k.post("/api/backend/crypt/user-key/rewrap", map[string]any{})
			code4, body4 := k.post("/api/backend/crypt/user-key/generate", map[string]any{})
			switch mode {
			case "password":
				check("user-key export without the password", code, body, 409, "send the owner's password")
				check("folder-key export without the password", code2, body2, 409, "send the owner's password")
				check("user-key rewrap", code3, body3, 409, "opens only with the password")
				check("user-key generate without the password", code4, body4, 409, "send the password that will protect the key")

				code, body = k.post("/api/backend/crypt/user-key/export", map[string]any{"confirm": true, "password": "wrong"})
				check("user-key export, a wrong password", code, body, 403, "does not open")
				code, body = k.post("/api/backend/crypt/folder-key/export", map[string]any{"confirm": true, "folders": []string{"INBOX"}, "password": "pw"})
				check("folder-key export with the password", code, body, 200, "AGE-SECRET-KEY")
				code, body = k.post("/api/backend/crypt/user-key/generate", map[string]any{"password": "new"})
				check("user-key generate with a password", code, body, 200, `"protection":"password"`)
			default:
				check("user-key export", code, body, 200, "AGE-SECRET-KEY")
				check("folder-key export", code2, body2, 200, "AGE-SECRET-KEY")
				check("user-key rewrap", code3, body3, 200, `"rewrapped":`+map[string]string{"server": "true", "none": "false"}[mode])
				check("user-key generate", code4, body4, 200, `"protection":"`+mode+`"`)
				code, body = k.get("/api/backend/crypt/user-key?user=alice@example.com")
				if code != 200 || strings.Count(body, `"public"`) != 2 || !strings.Contains(body, `"active"`) {
					t.Fatalf("user-key list after generate: %d %s, want both keys and the active one", code, body)
				}
			}
		})
	}
}

// The column follows the user's key, not the setting (MAILCRYPT §14.8): a
// server key under user_key: password exports without a password, and a
// password key under server refuses without one.
func TestTheModeColumnFollowsTheKey(t *testing.T) {
	k := newKeyRig(t, "password", "server")
	code, body := k.post("/api/backend/crypt/user-key/export", map[string]any{"confirm": true})
	if code != 200 || !strings.Contains(body, "AGE-SECRET-KEY") {
		t.Fatalf("a server key under password: %d %s", code, body)
	}
	k = newKeyRig(t, "server", "password")
	code, body = k.post("/api/backend/crypt/user-key/export", map[string]any{"confirm": true})
	if code != 409 || !strings.Contains(body, "send the owner's password") {
		t.Fatalf("a password key under server: %d %s", code, body)
	}
}

// An export is logged at INFO with its request id and the key ids, never with
// key material or the password; a refusal's text carries no password either.
func TestAnExportIsLoggedWithoutTheKey(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	k := newKeyRig(t, "password", "password")
	code, body := k.post("/api/backend/crypt/folder-key/export", map[string]any{"confirm": true, "folders": []string{"INBOX"}, "password": "pw"})
	if code != 200 {
		t.Fatalf("export: %d %s", code, body)
	}
	var out struct {
		RequestID string `json:"request_id"`
		Keys      []struct {
			ID     string `json:"id"`
			Secret string `json:"secret"`
		} `json:"keys"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || len(out.Keys) != 1 || out.RequestID == "" {
		t.Fatalf("export answer %s (%v)", body, err)
	}
	code, body = k.post("/api/backend/crypt/user-key/export", map[string]any{"confirm": true, "password": "a-wrong-password"})
	if code != 403 || strings.Contains(body, "a-wrong-password") {
		t.Fatalf("a wrong password: %d %s", code, body)
	}
	text := logs.String()
	if !strings.Contains(text, "folder keys exported") || !strings.Contains(text, out.RequestID) || !strings.Contains(text, out.Keys[0].ID) {
		t.Fatalf("the export's INFO line is missing its request id or key id:\n%s", text)
	}
	for _, secret := range []string{out.Keys[0].Secret, "AGE-SECRET-KEY", "a-wrong-password", "pw\""} {
		if strings.Contains(text, secret) {
			t.Fatalf("the log carries %q:\n%s", secret, text)
		}
	}
}

// Under global keys every key command answers 409 naming the setting.
func TestTheKeyCommandsNeedFolderKeys(t *testing.T) {
	s := New(Options{Mailbox: maildir.New(), Index: file.New(), Resolver: &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"}})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	code, b := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/user-key/generate", "", map[string]any{"user": "a@example.com"})
	if code != 409 || !strings.Contains(string(b), "keys: folder") {
		t.Fatalf("generate under global keys: %d %s", code, b)
	}
}
