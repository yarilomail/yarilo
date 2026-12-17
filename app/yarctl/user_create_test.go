package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// user create posts the user to user/create and says what it made; a refusal
// of the API comes back as the command's error.
func TestUserCreateCommand(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/user/create" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		if got["user"] == "there@x" {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"the mailbox structure already exists"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","user":"new@x"}`)
	}))
	defer ts.Close()
	oldRoute, oldBackend, oldFmt := routeByUser, backendAPIURL, outputFormat
	defer func() { routeByUser, backendAPIURL, outputFormat = oldRoute, oldBackend, oldFmt }()
	routeByUser, backendAPIURL, outputFormat = false, ts.URL, "human"

	out, err := captureStd(t, func() error { return dispatchUser([]string{"create", "new@x"}) })
	if err != nil || got["user"] != "new@x" || !strings.Contains(out, "created the mailbox structure of new@x") {
		t.Errorf("create new@x: %v, posted %v, printed %q", err, got, out)
	}
	if _, err := captureStd(t, func() error { return dispatchUser([]string{"create", "there@x"}) }); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("create of an existing structure: %v, want the API's refusal", err)
	}
	if err := dispatchUser([]string{"create"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("create without a user: %v, want the usage", err)
	}
}
