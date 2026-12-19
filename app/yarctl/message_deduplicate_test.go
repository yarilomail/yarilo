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

// deduplicate sends -m as by_message_id and the query as typed; a folder the
// walk stopped in prints what went and its error, and the exit says so.
func TestMessageDeduplicateCommand(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/deduplicate" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"mailbox":"INBOX","mailbox-guid":"aa","expunged":2,"failed":0}`+"\n"+
			`{"mailbox":"Archive","mailbox-guid":"bb","expunged":1,"failed":0,"error":"uid 7: read the header: injected"}`+"\n")
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL
	var out, errOut bytes.Buffer
	err := runMessageDeduplicate(&out, &errOut, "u@x", "personal", true, []string{"MAILBOX", "*", "ALL"})
	if err == nil || !strings.Contains(err.Error(), "1 folder(s) failed") {
		t.Errorf("exit %v, want one failed folder", err)
	}
	if got["by_message_id"] != true || got["query"] != "MAILBOX * ALL" || got["user"] != "u@x" {
		t.Errorf("sent %v", got)
	}
	if out.String() != "INBOX: 2 expunged\nArchive: 1 expunged\n" {
		t.Errorf("stdout %q", out.String())
	}
	if !strings.Contains(errOut.String(), "Archive: uid 7") {
		t.Errorf("stderr %q", errOut.String())
	}
	if err := messageDeduplicate([]string{"u@x"}); err == nil {
		t.Error("a call without a query passed")
	}
}
