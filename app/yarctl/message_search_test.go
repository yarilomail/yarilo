package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// search and fetch send the query as typed and print each line of the
// answer; an error line goes to stderr, the others still print, and the
// command exits non-zero.
func TestMessageSearchAndFetchCommands(t *testing.T) {
	var got []map[string]any
	answer := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/search" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, answer)
	}))
	defer ts.Close()
	oldRoute, oldBackend, oldFmt := routeByUser, backendAPIURL, outputFormat
	defer func() { routeByUser, backendAPIURL, outputFormat = oldRoute, oldBackend, oldFmt }()
	routeByUser, backendAPIURL, outputFormat = false, ts.URL, "human"

	answer = `{"mailbox-guid":"aa","uid":1}` + "\n" + `{"error":"read: gone","mailbox":"INBOX","uid":2}` + "\n" + `{"mailbox-guid":"bb","uid":3}` + "\n"
	var stdout, stderr bytes.Buffer
	err := runMessageSearch(&stdout, &stderr, "u@x", "personal", nil, []string{"MAILBOX", "My Folder", "SINCE", "30d"})
	if err == nil {
		t.Fatal("an answer with an error line exited zero")
	}
	if stdout.String() != "aa 1\nbb 3\n" {
		t.Errorf("stdout %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "INBOX uid 2: read: gone") {
		t.Errorf("stderr %q", stderr.String())
	}
	if q := got[0]["query"]; q != `MAILBOX "My Folder" SINCE 30d` {
		t.Errorf("the query sent is %q", q)
	}
	if _, ok := got[0]["fields"]; ok {
		t.Errorf("a search sent fields: %v", got[0])
	}

	answer = `{"uid":1,"hdr":"U3ViamVjdDogeA0KDQo=","flags":"\\Seen"}` + "\n" + `{"uid":2,"hdr":"","flags":""}` + "\n"
	stdout.Reset()
	stderr.Reset()
	if err := runMessageSearch(&stdout, &stderr, "u@x", "personal", []string{"uid", "flags", "hdr"}, []string{"ALL"}); err != nil {
		t.Fatalf("fetch: %v (stderr %q)", err, stderr.String())
	}
	want := "uid: 1\nflags: \\Seen\nhdr:\nSubject: x\r\n\r\n\f\nuid: 2\nflags: \nhdr: \n"
	if stdout.String() != want {
		t.Errorf("fetch printed %q, want %q", stdout.String(), want)
	}
	if f := got[1]["fields"]; len(f.([]any)) != 3 {
		t.Errorf("fetch sent fields %v", f)
	}

	// Through the dispatcher: the fields are one argument.
	answer = ""
	if _, err := captureStd(t, func() error {
		return dispatchMailbox([]string{"message", "fetch", "u@x", "uid guid", "SEEN"})
	}); err != nil {
		t.Fatal(err)
	}
	if f := got[2]["fields"].([]any); len(f) != 2 || f[1] != "guid" || got[2]["query"] != "SEEN" {
		t.Errorf("dispatched fetch sent %v", got[2])
	}
	if err := dispatchMailbox([]string{"message", "search", "u@x"}); err == nil {
		t.Error("search without a query ran")
	}
}
