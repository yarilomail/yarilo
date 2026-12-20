package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// run expands a mask over the users the userdb lists, sends one request a
// user, prints one line each, and fails when a user did.
func TestAutoexpungeRunCommand(t *testing.T) {
	var asked []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/backend/user/iterate":
			_, _ = io.WriteString(w, `{"users":["a@x","b@x","c@y","d@x","e@x","f@x"]}`)
		case "/api/backend/autoexpunge/run":
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			asked = append(asked, req["user"])
			switch req["user"] {
			case "a@x":
				_, _ = io.WriteString(w, `{"user":"a@x","rules":2,"expunged":3,"folders":[{"namespace":"personal","folder":"Trash","expunged":2,"by_count":0,"by_age":2},{"namespace":"public","folder":"Junk","expunged":1,"by_count":1,"by_age":0}]}`)
			case "b@x":
				_, _ = io.WriteString(w, `{"user":"b@x","rules":2,"busy":true,"folders":[]}`)
			case "d@x":
				_, _ = io.WriteString(w, `{"user":"d@x","rules":0,"folders":[]}`)
			case "e@x":
				_, _ = io.WriteString(w, `{"user":"e@x","no_home":true,"folders":[]}`)
			case "f@x":
				_, _ = io.WriteString(w, `{"user":"f@x","rules":1,"folders":[{"namespace":"personal","folder":"Trash","error":"open folder: injected"}]}`)
			default:
				_, _ = io.WriteString(w, `{"user":"`+req["user"]+`","rules":1,"folders":[]}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	oldRoute, oldBackend, oldFormat := routeByUser, backendAPIURL, outputFormat
	defer func() { routeByUser, backendAPIURL, outputFormat = oldRoute, oldBackend, oldFormat }()
	routeByUser, backendAPIURL, outputFormat = false, ts.URL, "human"

	out, err := captureStd(t, func() error { return autoexpungeRun([]string{"*@x"}) })
	if err == nil || !strings.Contains(err.Error(), "1 of 5 users failed") {
		t.Errorf("exit %v, want one failed user of five", err)
	}
	if strings.Join(asked, ",") != "a@x,b@x,d@x,e@x,f@x" {
		t.Errorf("asked %v", asked)
	}
	for _, want := range []string{
		"a@x: 3 expunged: Trash 2 (count 0, age 2), public:Junk 1 (count 1, age 0)\n",
		"b@x: another process is running the rules for this user\n",
		"d@x: no folder has an expunge rule\n",
		"e@x: no mail home yet, nothing to expunge\n",
		"f@x: error: Trash: open folder: injected\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	asked = nil
	out, err = captureStd(t, func() error { return autoexpungeRun([]string{"--all"}) })
	if err == nil || len(asked) != 6 || !strings.Contains(out, "c@y: nothing to expunge\n") {
		t.Errorf("--all asked %v, exit %v:\n%s", asked, err, out)
	}
	outputFormat = "json"
	if out, err := captureStd(t, func() error { return autoexpungeRun([]string{"a@x"}) }); err != nil || !strings.Contains(out, `"expunged": 3`) {
		t.Errorf("-O json printed %q (%v)", out, err)
	}
	outputFormat = "human"
	for _, bad := range [][]string{nil, {"--all", "a@x"}} {
		if err := autoexpungeRun(bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	if err := dispatchAutoexpunge([]string{"stop"}); err == nil {
		t.Error("an unknown command was accepted")
	}
}
