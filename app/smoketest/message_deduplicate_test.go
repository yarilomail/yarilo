package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The row appends twice, deduplicates its folder by Message-ID, finds one
// copy by IMAP, and deletes its folder whether it passes or not.
func TestCheckMessageDeduplicate(t *testing.T) {
	var asked map[string]any
	expunged := "1"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/deduplicate" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_, _ = io.WriteString(w, `{"mailbox":"`+dedupFolder+`","mailbox-guid":"aa","expunged":`+expunged+`,"failed":0}`+"\n")
	}))
	defer api.Close()
	oldAPI, oldDir := *flagBackendAPI, *flagDirectorAPI
	defer func() { *flagBackendAPI, *flagDirectorAPI = oldAPI, oldDir }()
	*flagBackendAPI, *flagDirectorAPI = api.URL, ""

	verbs := fakeSearchIMAP(t)
	if err := checkMessageDeduplicate("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a server that answers it: %v", err)
	}
	if asked["query"] != "MAILBOX "+dedupFolder+" ALL" || asked["by_message_id"] != true {
		t.Errorf("the row asked %v", asked)
	}
	if got := strings.Join(*verbs, ","); got != "LOGIN,CREATE,APPEND,APPEND,SELECT,UID SEARCH,CLOSE,DELETE" {
		t.Errorf("IMAP verbs %s", got)
	}

	expunged = "0"
	*verbs = (*verbs)[:0]
	if err := checkMessageDeduplicate("u@x", "p"); err == nil {
		t.Fatal("an answer with nothing expunged passed")
	}
	if got := strings.Join(*verbs, ","); !strings.HasSuffix(got, "CLOSE,DELETE") {
		t.Errorf("a failing row left its folder: %s", got)
	}
}

func TestDedupAnswered(t *testing.T) {
	ok := `{"mailbox":"` + dedupFolder + `","mailbox-guid":"aa","expunged":1,"failed":0}` + "\n"
	if err := dedupAnswered([]byte(ok)); err != nil {
		t.Errorf("a good answer: %v", err)
	}
	for name, body := range map[string]string{
		"no line":      "",
		"two lines":    ok + ok,
		"an error":     `{"mailbox":"` + dedupFolder + `","error":"open folder: x"}`,
		"none gone":    strings.Replace(ok, `"expunged":1`, `"expunged":0`, 1),
		"one failed":   strings.Replace(ok, `"failed":0`, `"failed":1`, 1),
		"other folder": strings.Replace(ok, dedupFolder, "INBOX", 1),
	} {
		if err := dedupAnswered([]byte(body)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
}
