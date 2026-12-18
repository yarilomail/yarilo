package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// message save sends the file as it is, with its size and the query the
// flags make, and standard input the same way.
func TestMessageSaveCommand(t *testing.T) {
	const msg = "Subject: x\r\n\r\nbody\r\n"
	type seen struct {
		query, body, ctype string
		length             int64
	}
	var got []seen
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/save" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		got = append(got, seen{r.URL.RawQuery, string(b), r.Header.Get("Content-Type"), r.ContentLength})
		_, _ = io.WriteString(w, `{"status":"ok","uid":7,"guid":"00"}`)
	}))
	defer ts.Close()
	oldRoute, oldBackend, oldFmt := routeByUser, backendAPIURL, outputFormat
	defer func() { routeByUser, backendAPIURL, outputFormat = oldRoute, oldBackend, oldFmt }()
	routeByUser, backendAPIURL, outputFormat = false, ts.URL, "human"

	file := filepath.Join(t.TempDir(), "m.eml")
	if err := os.WriteFile(file, []byte(msg), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := captureStd(t, func() error {
		return dispatchMailbox([]string{"message", "save", "--folder", "Archive", "--uid", "9", "u@x", file})
	})
	if err != nil || !strings.Contains(out, "saved uid 7") {
		t.Fatalf("save from a file: %v, printed %q", err, out)
	}

	stdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	defer func() { os.Stdin = stdin }()
	go func() { _, _ = io.WriteString(w, msg); w.Close() }() //nolint:errcheck
	if _, err := captureStd(t, func() error { return dispatchMailbox([]string{"message", "save", "u@x", "-"}) }); err != nil {
		t.Fatalf("save from standard input: %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("the server saw %d requests, want 2", len(got))
	}
	for i, g := range got {
		if g.body != msg || g.length != int64(len(msg)) || g.ctype != "message/rfc822" {
			t.Errorf("request %d: body %q length %d type %q, want the message as it is", i, g.body, g.length, g.ctype)
		}
	}
	if q := got[0].query; !strings.Contains(q, "folder=Archive") || !strings.Contains(q, "uid=9") || !strings.Contains(q, "user=u%40x") {
		t.Errorf("query %q, want the folder, the uid and the user", q)
	}
	if err := dispatchMailbox([]string{"message", "save", "u@x"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("save without a file: %v, want the usage", err)
	}
}
