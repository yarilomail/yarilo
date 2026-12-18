package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWelcomeSeen(t *testing.T) {
	sel := func(n string) []string {
		return []string{"* FLAGS (\\Seen)", "* " + n + " EXISTS", "* OK [UIDVALIDITY 7] ok"}
	}
	fetch := func(uid, id string) []string {
		return []string{"* 1 FETCH (UID " + uid + " BODY[HEADER.FIELDS (MESSAGE-ID)] {40}Message-ID: " + id + "\r\n\r\n)"}
	}
	for _, tc := range []struct {
		name       string
		sel, fetch []string
		want       string
	}{
		{"the welcome", sel("1"), fetch("3", "<welcome.0a1b@d00001.test>"), ""},
		{"no message", sel("0"), nil, `"0" messages`},
		{"a second one", sel("2"), fetch("3", "<welcome.0a1b@d00001.test>"), `"2" messages`},
		{"another message", sel("1"), fetch("3", "<abc@x>"), "<abc@x>"},
		{"not the answered UID", sel("1"), fetch("2", "<welcome.0a1b@d00001.test>"), `UID "2"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := welcomeSeen(tc.sel, tc.fetch, "3")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
}

// With a director the writes go to the user's backend as it maps the user, on
// the backend API's scheme and port; without one, to -backend-api.
func TestWelcomeBackendFollowsTheDirector(t *testing.T) {
	dir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/director/map" || r.URL.Query().Get("user") != "new@d.test" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"backend":"10.1.2.3"}`)
	}))
	defer dir.Close()
	oldDir, oldAPI := *flagDirectorAPI, *flagBackendAPI
	defer func() { *flagDirectorAPI, *flagBackendAPI = oldDir, oldAPI }()
	*flagBackendAPI = "https://yarilo-backend:9105/"
	*flagDirectorAPI = ""
	if got, err := welcomeBackend("new@d.test"); err != nil || got != "https://yarilo-backend:9105" {
		t.Errorf("no director: %q %v", got, err)
	}
	*flagDirectorAPI = dir.URL
	if got, err := welcomeBackend("new@d.test"); err != nil || got != "https://10.1.2.3:9105" {
		t.Errorf("with the director: %q %v", got, err)
	}
	if _, err := welcomeBackend("other@d.test"); err == nil {
		t.Error("a user the director does not map: no error")
	}
}

// The row fails on each step that answers otherwise than the plan says.
func TestWelcomeRowNamesTheStepThatFailed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		create, first int
		firstBody     string
		want          string
	}{
		{"create refused", http.StatusConflict, http.StatusOK, `{"uid":1}`, "user/create"},
		{"welcome refused", http.StatusOK, http.StatusPreconditionFailed, `{"error":"welcome is not configured"}`, "user/welcome"},
		{"no UID", http.StatusOK, http.StatusOK, `{"status":"welcomed"}`, "no UID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/backend/user/create":
					w.WriteHeader(tc.create)
				case "/api/backend/user/welcome":
					w.WriteHeader(tc.first)
					_, _ = io.WriteString(w, tc.firstBody)
				}
			}))
			defer api.Close()
			oldDir, oldAPI := *flagDirectorAPI, *flagBackendAPI
			defer func() { *flagDirectorAPI, *flagBackendAPI = oldDir, oldAPI }()
			*flagDirectorAPI, *flagBackendAPI = "", api.URL
			if err := checkWelcome("new@d.test", "x"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
}
