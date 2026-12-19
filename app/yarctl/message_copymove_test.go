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

// copy and move send the destination, the source user and the query as typed
// to their own route.
func TestMessageCopyMoveCommand(t *testing.T) {
	var path string
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"mailbox":"INBOX","mailbox-guid":"aa","copied":2,"moved":2,"failed":0}`+"\n")
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL
	for _, verb := range []string{"copy", "move"} {
		var out, errOut bytes.Buffer
		if err := runMessageCopyMove(&out, &errOut, verb, "u@x", "personal", "My Archive", "o@x", []string{"MAILBOX", "INBOX", "SINCE", "30d"}); err != nil {
			t.Fatalf("%s: %v (%s)", verb, err, errOut.String())
		}
		if path != "/api/backend/message/"+verb || got["destination"] != "My Archive" || got["source_user"] != "o@x" ||
			got["query"] != "MAILBOX INBOX SINCE 30d" || got["user"] != "u@x" {
			t.Errorf("%s sent %v to %s", verb, got, path)
		}
		if want := map[string]string{"copy": "INBOX: 2 copied\n", "move": "INBOX: 2 moved\n"}[verb]; out.String() != want {
			t.Errorf("%s stdout %q, want %q", verb, out.String(), want)
		}
	}
	if err := messageCopy([]string{"u@x", "Dest"}); err == nil {
		t.Error("a copy without a query passed")
	}
	if err := messageMove([]string{"u@x"}); err == nil {
		t.Error("a move without a destination passed")
	}
}

// Each source folder prints as it comes; a folder that failed, whole or in
// part, goes to stderr, the rest still prints, and the exit is non-zero.
func TestPrintCopyMoveStream(t *testing.T) {
	in := `{"mailbox":"INBOX","mailbox-guid":"aa","moved":2,"failed":0}
{"mailbox":"Archive","error":"open folder: injected"}
{"mailbox":"Spam","mailbox-guid":"cc","moved":0,"failed":3,"error":"Quota exceeded"}
{"mailbox":"Old","mailbox-guid":"bb","moved":1,"failed":1}
`
	var out, errOut bytes.Buffer
	err := printCopyMoveStream(&out, &errOut, "move", strings.NewReader(in))
	if err == nil || !strings.Contains(err.Error(), "3 folder(s) failed") {
		t.Errorf("exit %v, want three failed folders", err)
	}
	if want := "INBOX: 2 moved\nSpam: 0 moved\nOld: 1 moved\n"; out.String() != want {
		t.Errorf("stdout %q, want %q", out.String(), want)
	}
	for _, w := range []string{"Archive: open folder: injected", "Spam: Quota exceeded", "Old: 1 message(s) not moved"} {
		if !strings.Contains(errOut.String(), w) {
			t.Errorf("stderr %q lacks %q", errOut.String(), w)
		}
	}
}
