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

// expunge sends the query as typed and -d as delete_empty_folder.
func TestMessageExpungeCommand(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/expunge" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"mailbox":"My Trash","mailbox-guid":"aa","expunged":4}`+"\n")
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL
	var out, errOut bytes.Buffer
	if err := runMessageExpunge(&out, &errOut, "u@x", "personal", true, []string{"MAILBOX", "My Trash", "SAVEDBEFORE", "30d"}); err != nil {
		t.Fatalf("expunge: %v (%s)", err, errOut.String())
	}
	if got["query"] != `MAILBOX "My Trash" SAVEDBEFORE 30d` || got["delete_empty_folder"] != true || got["user"] != "u@x" {
		t.Errorf("sent %v", got)
	}
	if out.String() != "My Trash: 4 expunged\n" {
		t.Errorf("stdout %q", out.String())
	}
	if err := messageExpunge([]string{"u@x"}); err == nil {
		t.Error("a call without a query passed")
	}
}

// Each folder prints as it comes; a folder that failed, whole or in part,
// goes to stderr, the rest still prints, and the exit is non-zero.
func TestPrintExpungeStream(t *testing.T) {
	in := `{"mailbox":"INBOX","mailbox-guid":"aa","expunged":2,"failed":0,"deleted":false}
{"mailbox":"Archive","error":"open folder: injected"}
{"mailbox":"Old","mailbox-guid":"bb","expunged":1,"failed":0,"deleted":true}
{"mailbox":"Spam","mailbox-guid":"cc","expunged":3,"failed":1,"deleted":false}
`
	var out, errOut bytes.Buffer
	err := printExpungeStream(&out, &errOut, strings.NewReader(in))
	if err == nil || !strings.Contains(err.Error(), "2 folder(s) failed") {
		t.Errorf("exit %v, want two failed folders", err)
	}
	if want := "INBOX: 2 expunged\nOld: 1 expunged, folder deleted\nSpam: 3 expunged\n"; out.String() != want {
		t.Errorf("stdout %q, want %q", out.String(), want)
	}
	for _, w := range []string{"Archive: open folder: injected", "Spam: 1 message(s) not expunged"} {
		if !strings.Contains(errOut.String(), w) {
			t.Errorf("stderr %q lacks %q", errOut.String(), w)
		}
	}
	out.Reset()
	if err := printExpungeStream(&out, &errOut, strings.NewReader(`{"mailbox":"INBOX","mailbox-guid":"aa","expunged":1}`+"\n")); err != nil {
		t.Errorf("a clean answer: %v", err)
	}
}
