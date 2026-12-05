package jmaplogin

import (
	"context"
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

// masterAuth logs "master*u1" in as u1, as a master login resolves.
type masterAuth struct{}

func (masterAuth) Authenticate(username, password, _, _, _, _ string) (Login, error) {
	if username == "master*u1" && password == "master-pw" {
		return Login{User: "u1"}, nil
	}
	return Login{}, errUnauthorized
}

// The backend gets a Basic login's password under user_key: password only,
// and only the user's own: not in another mode, not for a master login, and a
// copy the client sent never survives (MAILCRYPT §14.4).
func TestThePasswordReachesTheJMAPBackendOnlyInPasswordMode(t *testing.T) {
	echo := "Echo-Extra-" + http.CanonicalHeaderKey(jmapcore.HdrPassword)
	for _, tc := range []struct {
		name       string
		opts       Options
		user, pass string
		forged     string
		want       string
	}{
		{"password mode", Options{PasswordToBackend: true}, "u1", "pw", "", "pw"},
		{"another mode", Options{}, "u1", "pw", "", ""},
		{"a forged header, another mode", Options{}, "u1", "pw", "Zm9yZ2Vk", ""},
		{"a forged header, password mode", Options{PasswordToBackend: true}, "u1", "pw", "Zm9yZ2Vk", "pw"},
		{"a master login", Options{PasswordToBackend: true, Auth: masterAuth{}}, "master*u1", "master-pw", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := startProxy(t, tc.opts)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/.well-known/jmap", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", basic(tc.user, tc.pass))
			if tc.forged != "" {
				req.Header.Set(jmapcore.HdrPassword, tc.forged)
			}
			resp, err := keepAliveClient().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close() //nolint:errcheck
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
			got := ""
			if v := resp.Header.Get(echo); v != "" {
				b, err := base64.StdEncoding.DecodeString(v)
				if err != nil {
					t.Fatal(err)
				}
				got = string(b)
			}
			if got != tc.want {
				t.Fatalf("the backend got password %q, want %q", got, tc.want)
			}
		})
	}
}
