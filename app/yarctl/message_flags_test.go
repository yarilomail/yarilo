package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// flags sends the op, the flags split on spaces and the query as typed.
func TestMessageFlagsCommand(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/flags" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"mailbox":"INBOX","mailbox-guid":"aa","changed":5}`+"\n")
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL
	var out, errOut bytes.Buffer
	if err := runMessageFlags(&out, &errOut, "add", "u@x", "personal", `\Seen  $Label1`, []string{"MAILBOX", "INBOX", "ALL"}); err != nil {
		t.Fatalf("flags: %v (%s)", err, errOut.String())
	}
	if got["op"] != "add" || fmt.Sprint(got["flags"]) != `[\Seen $Label1]` || got["query"] != "MAILBOX INBOX ALL" || got["user"] != "u@x" {
		t.Errorf("sent %v", got)
	}
	if out.String() != "INBOX: 5 changed\n" {
		t.Errorf("stdout %q", out.String())
	}
	if err := runMessageFlags(&out, &errOut, "replace", "u@x", "personal", "", []string{"MAILBOX", "INBOX", "ALL"}); err != nil {
		t.Fatalf("replace with nothing: %v", err)
	}
	if fmt.Sprint(got["flags"]) != "[]" {
		t.Errorf("replace with nothing sent flags %v, want an empty list", got["flags"])
	}
	if err := messageFlags([]string{"add", "u@x", `\Seen`}); err == nil {
		t.Error("a call without a query passed")
	}
}

// Each folder prints as it comes; a folder that failed goes to stderr, the
// rest still prints, and the exit is non-zero.
func TestPrintFlagsStream(t *testing.T) {
	in := `{"mailbox":"INBOX","mailbox-guid":"aa","changed":2}
{"mailbox":"Archive","error":"open folder: injected"}
{"mailbox":"Old","mailbox-guid":"bb","changed":1}
`
	var out, errOut bytes.Buffer
	err := printFlagsStream(&out, &errOut, strings.NewReader(in))
	if err == nil || !strings.Contains(err.Error(), "1 folder(s) failed") {
		t.Errorf("exit %v, want one failed folder", err)
	}
	if want := "INBOX: 2 changed\nOld: 1 changed\n"; out.String() != want {
		t.Errorf("stdout %q, want %q", out.String(), want)
	}
	if !strings.Contains(errOut.String(), "Archive: open folder: injected") {
		t.Errorf("stderr %q", errOut.String())
	}
}
