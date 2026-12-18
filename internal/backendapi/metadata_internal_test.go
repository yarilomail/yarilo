package backendapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/dict"
)

// No metadata route lists, reads, changes or removes an entry yarilo keeps
// for itself: the crypt user key and any other entry under vendor/yarilo/pvt.
func TestInternalEntriesAreClosedToTheAPI(t *testing.T) {
	var d dict.Dict
	ts, _ := storageTestServer(t, func(o *Options) { d = o.MetadataDict })
	const user = "alice@example.com"
	internal := []string{"priv/vendor/yarilo/pvt/internal", "priv/vendor/yarilo/pvt/welcome", "priv/vendor/yarilo/pvt/crypt/user-key"}
	op := &dict.OpSettings{Username: user}
	tx, err := d.Begin(context.Background(), op)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range internal {
		if err := tx.Set(k, []byte("kept")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	const keptB64 = "a2VwdA==" // base64("kept")

	names := []string{"/private/vendor/yarilo/pvt/internal", "/private/vendor/yarilo/pvt/welcome", "/private/vendor/yarilo/pvt/crypt/user-key",
		"/private/../../vendor/yarilo/pvt/internal", "vendor/yarilo/pvt/internal"}
	for _, folder := range []string{"", "INBOX"} {
		for _, scope := range []string{"private", "shared"} {
			_, body := doJSON(t, ts, http.MethodPost, "/api/backend/metadata/list", "", map[string]any{"user": user, "folder": folder, "scope": scope})
			if strings.Contains(string(body), keptB64) {
				t.Errorf("list folder=%q scope=%s shows an internal entry: %s", folder, scope, body)
			}
		}
		for _, name := range names {
			_, body := doJSON(t, ts, http.MethodPost, "/api/backend/metadata/get", "", map[string]any{"user": user, "folder": folder, "entry": name})
			if strings.Contains(string(body), keptB64) {
				t.Errorf("get folder=%q %s reads an internal entry: %s", folder, name, body)
			}
			doJSON(t, ts, http.MethodPost, "/api/backend/metadata/set", "", map[string]any{"user": user, "folder": folder, "entry": name, "value": "Zm9yZ2Vk"})
			doJSON(t, ts, http.MethodPost, "/api/backend/metadata/delete", "", map[string]any{"user": user, "folder": folder, "entry": name})
		}
	}
	for _, k := range internal {
		v, found, err := d.Lookup(context.Background(), op, k)
		if err != nil || !found || string(v[0]) != "kept" {
			t.Errorf("%s after the API calls: %q, %v, %v; want it kept", k, v, found, err)
		}
	}
}
