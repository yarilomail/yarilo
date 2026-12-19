package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The row appends two messages, copies one and moves the other by folder and
// Message-ID, finds each where it belongs by IMAP, and deletes both folders
// whether it passes or not.
func TestCheckMessageCopyMove(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]map[string]any{}
	moved := "1"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verb, ok := strings.CutPrefix(r.URL.Path, "/api/backend/message/")
		if !ok || (verb != "copy" && verb != "move") {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		asked[verb] = body
		mu.Unlock()
		n, done := "1", "copied"
		if verb == "move" {
			n, done = moved, "moved"
		}
		_, _ = io.WriteString(w, `{"mailbox":"`+copySource+`","mailbox-guid":"aa","`+done+`":`+n+`,"failed":0}`+"\n")
	}))
	defer api.Close()
	oldAPI, oldDir := *flagBackendAPI, *flagDirectorAPI
	defer func() { *flagBackendAPI, *flagDirectorAPI = oldAPI, oldDir }()
	*flagBackendAPI, *flagDirectorAPI = api.URL, ""

	verbs := fakeSearchIMAP(t)
	if err := checkMessageCopyMove("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a server that answers it: %v", err)
	}
	for verb, id := range map[string]string{"copy": "<copied.", "move": "<moved."} {
		b := asked[verb]
		if q := fmt.Sprint(b["query"]); !strings.HasPrefix(q, "MAILBOX "+copySource+" HEADER Message-ID \""+id) || b["destination"] != copyDest {
			t.Errorf("the row's %s asked %v", verb, b)
		}
	}
	if got := strings.Join(*verbs, ","); got != "LOGIN,CREATE,CREATE,APPEND,APPEND,SELECT,UID SEARCH,UID SEARCH,SELECT,UID SEARCH,UID SEARCH,CLOSE,DELETE,DELETE" {
		t.Errorf("IMAP verbs %s", got)
	}

	moved = "0"
	*verbs = (*verbs)[:0]
	if err := checkMessageCopyMove("u@x", "p"); err == nil {
		t.Fatal("an answer with nothing moved passed")
	}
	if got := strings.Join(*verbs, ","); !strings.HasSuffix(got, "CLOSE,DELETE,DELETE") {
		t.Errorf("a failing row left its folders: %s", got)
	}
}

// An answer passes on one line for the source folder with one message copied
// or moved, and fails on anything else.
func TestCopyMoveAnswered(t *testing.T) {
	ok := `{"mailbox":"` + copySource + `","mailbox-guid":"aa","moved":1,"failed":0}` + "\n"
	if err := copyMoveAnswered("move", []byte(ok)); err != nil {
		t.Errorf("a good answer: %v", err)
	}
	for name, body := range map[string]string{
		"no line":      "",
		"two lines":    ok + ok,
		"an error":     `{"mailbox":"` + copySource + `","error":"open folder: x"}`,
		"none moved":   strings.Replace(ok, `"moved":1`, `"moved":0`, 1),
		"one failed":   strings.Replace(ok, `"failed":0`, `"failed":1`, 1),
		"other folder": strings.Replace(ok, copySource, "INBOX", 1),
	} {
		if err := copyMoveAnswered("move", []byte(body)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	if err := copyMoveAnswered("copy", []byte(ok)); err == nil {
		t.Error("a move's answer passed as a copy's")
	}
}
