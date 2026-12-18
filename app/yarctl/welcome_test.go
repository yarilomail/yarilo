package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The welcome commands post to their routes and print what came back; a
// refusal of the API is the command's error.
func TestWelcomeCommands(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		switch {
		case r.URL.Path == "/api/backend/user/welcome" && got["user"] == "done@x":
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"already welcomed"}`)
		case r.URL.Path == "/api/backend/user/welcome":
			_, _ = io.WriteString(w, `{"status":"welcomed","uid":1}`)
		case r.URL.Path == "/api/backend/welcome/template/list":
			_, _ = io.WriteString(w, `{"templates":["default","example.org"]}`)
		case r.URL.Path == "/api/backend/welcome/template/get" && got["name"] == "default":
			w.Header().Set("Content-Type", "message/rfc822")
			_, _ = io.WriteString(w, "Subject: Welcome\r\n\r\nHello %u.\r\n")
		case r.URL.Path == "/api/backend/welcome/template/get":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"none.test: no welcome text"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	oldRoute, oldBackend, oldFmt := routeByUser, backendAPIURL, outputFormat
	defer func() { routeByUser, backendAPIURL, outputFormat = oldRoute, oldBackend, oldFmt }()
	routeByUser, backendAPIURL, outputFormat = false, ts.URL, "human"

	if out, err := captureStd(t, func() error { return dispatchUser([]string{"welcome", "new@x"}) }); err != nil ||
		got["user"] != "new@x" || !strings.Contains(out, "welcomed new@x: UID 1 in INBOX") {
		t.Errorf("user welcome: %v, posted %v, printed %q", err, got, out)
	}
	if _, err := captureStd(t, func() error { return dispatchUser([]string{"welcome", "done@x"}) }); err == nil || !strings.Contains(err.Error(), "already welcomed") {
		t.Errorf("a second welcome: %v, want the refusal", err)
	}
	if err := dispatchUser([]string{"welcome"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("welcome without a user: %v", err)
	}
	if out, err := captureStd(t, func() error { return dispatchWelcome([]string{"template", "list"}) }); err != nil || out != "default\nexample.org\n" {
		t.Errorf("template list: %v, printed %q", err, out)
	}
	if out, err := captureStd(t, func() error { return dispatchWelcome([]string{"template", "get", "default"}) }); err != nil ||
		got["name"] != "default" || out != "Subject: Welcome\r\n\r\nHello %u.\r\n" {
		t.Errorf("template get: %v, posted %v, printed %q", err, got, out)
	}
	if _, err := captureStd(t, func() error { return dispatchWelcome([]string{"template", "get", "none.test"}) }); err == nil || !strings.Contains(err.Error(), "no welcome text") {
		t.Errorf("template get of a name without one: %v", err)
	}
	for _, args := range [][]string{{"template"}, {"other", "list"}, {"template", "get"}, {"template", "list", "x"}, {"template", "set", "x"}} {
		if _, err := captureStd(t, func() error { return dispatchWelcome(args) }); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if out, err := captureStd(t, func() error { return dispatchWelcome(nil) }); err != nil || !strings.Contains(out, "template <command>") {
		t.Errorf("no arguments: %v, %q; want the usage", err, out)
	}
}
