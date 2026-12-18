package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The row appends two messages, expunges one by folder and Message-ID, finds
// only the other by IMAP, and deletes its folder whether it passes or not.
func TestCheckMessageExpunge(t *testing.T) {
	var asked map[string]any
	expunged := "1"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/expunge" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_, _ = io.WriteString(w, `{"mailbox":"`+expungeFolder+`","mailbox-guid":"aa","expunged":`+expunged+`,"failed":0}`+"\n")
	}))
	defer api.Close()
	oldAPI, oldDir := *flagBackendAPI, *flagDirectorAPI
	defer func() { *flagBackendAPI, *flagDirectorAPI = oldAPI, oldDir }()
	*flagBackendAPI, *flagDirectorAPI = api.URL, ""

	verbs := fakeSearchIMAP(t)
	if err := checkMessageExpunge("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a server that answers it: %v", err)
	}
	if q := fmt.Sprint(asked["query"]); !strings.HasPrefix(q, "MAILBOX "+expungeFolder+" HEADER Message-ID \"<expunge.") {
		t.Errorf("the row asked %v", asked)
	}
	if got := strings.Join(*verbs, ","); got != "LOGIN,CREATE,APPEND,APPEND,SELECT,UID SEARCH,UID SEARCH,CLOSE,DELETE" {
		t.Errorf("IMAP verbs %s", got)
	}

	expunged = "0"
	*verbs = (*verbs)[:0]
	if err := checkMessageExpunge("u@x", "p"); err == nil {
		t.Fatal("an answer with nothing expunged passed")
	}
	if got := strings.Join(*verbs, ","); !strings.HasSuffix(got, "CLOSE,DELETE") {
		t.Errorf("a failing row left its folder: %s", got)
	}
}

// The row passes on one line for its folder with one message expunged and
// fails on anything else.
func TestExpungeAnswered(t *testing.T) {
	ok := `{"mailbox":"` + expungeFolder + `","mailbox-guid":"aa","expunged":1,"failed":0,"deleted":false}` + "\n"
	if err := expungeAnswered([]byte(ok)); err != nil {
		t.Errorf("a good answer: %v", err)
	}
	for name, body := range map[string]string{
		"no line":       "",
		"two lines":     ok + ok,
		"an error":      `{"mailbox":"` + expungeFolder + `","error":"open folder: x"}`,
		"none expunged": strings.Replace(ok, `"expunged":1`, `"expunged":0`, 1),
		"one failed":    strings.Replace(ok, `"failed":0`, `"failed":1`, 1),
		"other folder":  strings.Replace(ok, expungeFolder, "INBOX", 1),
	} {
		if err := expungeAnswered([]byte(body)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
}
