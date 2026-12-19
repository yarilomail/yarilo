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

// The row appends a message, adds the keyword by folder and Message-ID,
// reads the flags back by IMAP, and deletes its folder whether it passes or
// not.
func TestCheckMessageFlags(t *testing.T) {
	var asked map[string]any
	changed := "1"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/flags" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_, _ = io.WriteString(w, `{"mailbox":"`+flagsFolder+`","mailbox-guid":"aa","changed":`+changed+`}`+"\n")
	}))
	defer api.Close()
	oldAPI, oldDir := *flagBackendAPI, *flagDirectorAPI
	defer func() { *flagBackendAPI, *flagDirectorAPI = oldAPI, oldDir }()
	*flagBackendAPI, *flagDirectorAPI = api.URL, ""

	verbs := fakeSearchIMAP(t)
	if err := checkMessageFlags("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a server that answers it: %v", err)
	}
	if q := fmt.Sprint(asked["query"]); !strings.HasPrefix(q, "MAILBOX "+flagsFolder+" HEADER Message-ID \"<flags.") ||
		asked["op"] != "add" || fmt.Sprint(asked["flags"]) != "["+flagsKeyword+"]" {
		t.Errorf("the row asked %v", asked)
	}
	if got := strings.Join(*verbs, ","); got != "LOGIN,CREATE,APPEND,SELECT,UID SEARCH,UID FETCH,CLOSE,DELETE" {
		t.Errorf("IMAP verbs %s", got)
	}

	changed = "0"
	*verbs = (*verbs)[:0]
	if err := checkMessageFlags("u@x", "p"); err == nil {
		t.Fatal("an answer with nothing changed passed")
	}
	if got := strings.Join(*verbs, ","); !strings.HasSuffix(got, "CLOSE,DELETE") {
		t.Errorf("a failing row left its folder: %s", got)
	}
}

// The row passes on one line for its folder with one message changed and
// fails on anything else.
func TestFlagsAnswered(t *testing.T) {
	ok := `{"mailbox":"` + flagsFolder + `","mailbox-guid":"aa","changed":1}` + "\n"
	if err := flagsAnswered([]byte(ok)); err != nil {
		t.Errorf("a good answer: %v", err)
	}
	for name, body := range map[string]string{
		"no line":      "",
		"two lines":    ok + ok,
		"an error":     `{"mailbox":"` + flagsFolder + `","error":"open folder: x"}`,
		"none changed": strings.Replace(ok, `"changed":1`, `"changed":0`, 1),
		"other folder": strings.Replace(ok, flagsFolder, "INBOX", 1),
	} {
		if err := flagsAnswered([]byte(body)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
}
