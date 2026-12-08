package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"filippo.io/age"
)

// captureStd returns what fn wrote to stdout and stderr.
func captureStd(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	runErr := fn()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = w.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String(), runErr
}

func TestKeygenKeepsThePrivateKeyInTheFile(t *testing.T) {
	for _, typ := range []string{"x25519", "hybrid"} {
		t.Run(typ, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "key")
			out, err := captureStd(t, func() error { return cryptKeygen([]string{"--type", typ, "--out", path}) })
			if err != nil {
				t.Fatal(err)
			}
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("mode %o", st.Mode().Perm())
			}
			data, _ := os.ReadFile(path)
			ids, err := age.ParseIdentities(bytes.NewReader(data))
			if err != nil || len(ids) != 1 {
				t.Fatalf("the file holds no identity: %v", err)
			}
			if strings.Contains(out, "AGE-SECRET-KEY") {
				t.Fatal("the private key reached the output")
			}
			if !strings.HasPrefix(strings.TrimSpace(out), "age1") || strings.Count(strings.TrimSpace(out), "\n") != 0 {
				t.Fatalf("output %q, want the public key alone", out)
			}

			before, _ := os.ReadFile(path)
			if _, err := captureStd(t, func() error { return cryptKeygen([]string{"--type", typ, "--out", path}) }); err == nil {
				t.Fatal("an existing key file was not refused")
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("the existing key file was changed")
			}
		})
	}
}

func TestKeygenRefusesAnUnknownType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	if _, err := captureStd(t, func() error { return cryptKeygen([]string{"--type", "rsa", "--out", path}) }); err == nil {
		t.Fatal("rsa accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("a file was written for a refused type")
	}
}

// --all runs every user, each job to its end, sums the states, names a user
// whose job failed, runs the public namespace once, and exits non-zero.
func TestCryptAllSumsEveryUser(t *testing.T) {
	var mu sync.Mutex
	started := map[string]map[string]any{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/backend/user/iterate":
			_, _ = io.WriteString(w, `{"users":["a@x","b@x","c@x"]}`)
		case r.URL.Path == "/api/backend/crypt/status":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			key := req["user"].(string)
			if ns, _ := req["namespace"].(string); ns != "" {
				key = "ns:" + ns
			}
			mu.Lock()
			started[key] = req
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{}`)
		case r.URL.Path == "/api/backend/crypt/job":
			u := r.URL.Query().Get("user")
			mu.Lock()
			ns, _ := started["ns:public"]["user"].(string)
			public := ns == u && len(started) == 4
			mu.Unlock()
			switch {
			case public:
				_, _ = io.WriteString(w, `{"kind":"status","user":"`+u+`","state":"done","totals":{"plain":5}}`)
			case u == "b@x":
				_, _ = io.WriteString(w, `{"kind":"status","user":"b@x","state":"done","totals":{"current":1},"folders_failed":1}`)
			default:
				_, _ = io.WriteString(w, `{"kind":"status","user":"`+u+`","state":"done","totals":{"current":2,"other_key":1}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL
	oldFmt := outputFormat
	outputFormat = "json"
	defer func() { outputFormat = oldFmt }()

	out, err := captureStd(t, func() error { return cryptAll("status", map[string]any{}, 2, 0, "public") })
	if err == nil || !strings.Contains(err.Error(), "b@x") {
		t.Fatalf("err %v, want the failed user named", err)
	}
	if len(started) != 4 || started["ns:public"] == nil {
		t.Fatalf("started %v, want three users and the public namespace", started)
	}
	i := strings.Index(out, "{\n")
	if i < 0 {
		t.Fatalf("no summary in %q", out)
	}
	var sum allSummary
	if err := json.Unmarshal([]byte(out[i:strings.LastIndex(out, "}")+1]), &sum); err != nil {
		t.Fatalf("summary %q: %v", out[i:], err)
	}
	if sum.Users != 3 || sum.Totals["current"] != 5 || sum.Totals["other_key"] != 2 || sum.Totals["plain"] != 5 || sum.FoldersFailed != 1 {
		t.Fatalf("summary %+v", sum)
	}
}

// The rate is shared between the jobs running at once.
func TestCryptAllSharesTheRate(t *testing.T) {
	var mu sync.Mutex
	rates := []float64{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/backend/user/iterate":
			_, _ = io.WriteString(w, `{"users":["a@x","b@x"]}`)
		case "/api/backend/crypt/reencrypt":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			rates = append(rates, req["rate"].(float64))
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{}`)
		case "/api/backend/crypt/job":
			_, _ = io.WriteString(w, `{"kind":"reencrypt","state":"done","totals":{}}`)
		}
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL
	if _, err := captureStd(t, func() error { return cryptAll("reencrypt", map[string]any{}, 2, 100, "") }); err != nil {
		t.Fatal(err)
	}
	if len(rates) != 2 || rates[0] != 50 || rates[1] != 50 {
		t.Fatalf("rates %v, want 50 each", rates)
	}
}

// fakeCryptAPI answers user/iterate with one user and calls onStart before it
// answers a job's start; deletes counts the cancels, and the job never ends
// until one came after the start.
func fakeCryptAPI(t *testing.T, onStart func()) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var deletes, afterStart atomic.Int32
	var startedJob atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/backend/user/iterate":
			_, _ = io.WriteString(w, `{"users":["a@x"]}`)
		case r.URL.Path == "/api/backend/crypt/reencrypt":
			onStart()
			startedJob.Store(true)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{}`)
		case r.URL.Path == "/api/backend/crypt/job" && r.Method == http.MethodDelete:
			deletes.Add(1)
			if !startedJob.Load() {
				http.NotFound(w, r)
				return
			}
			afterStart.Add(1)
			_, _ = io.WriteString(w, `{}`)
		case r.URL.Path == "/api/backend/crypt/job":
			if afterStart.Load() > 0 {
				_, _ = io.WriteString(w, `{"kind":"reencrypt","state":"cancelled","totals":{}}`)
				return
			}
			_, _ = io.WriteString(w, `{"kind":"reencrypt","state":"running","totals":{}}`)
		}
	}))
	t.Cleanup(ts.Close)
	oldRoute, oldBackend := routeByUser, backendAPIURL
	t.Cleanup(func() { routeByUser, backendAPIURL = oldRoute, oldBackend })
	routeByUser, backendAPIURL = false, ts.URL
	return ts, &deletes, &afterStart
}

// An interrupt while a job's start is in flight met no job; it is sent again
// once the start has answered, and the job is cancelled rather than left.
func TestCryptAllCancelsAJobStartedAfterTheInterrupt(t *testing.T) {
	var deletes *atomic.Int32
	_, d, after := fakeCryptAPI(t, func() {
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		for deletes == nil || deletes.Load() == 0 {
			runtime.Gosched()
		}
	})
	deletes = d
	_, err := captureStd(t, func() error { return cryptAll("reencrypt", map[string]any{}, 1, 0, "") })
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err %v", err)
	}
	if after.Load() == 0 {
		t.Fatal("the job that started after the interrupt was not cancelled")
	}
}

// A second interrupt leaves at once, naming the jobs that may still run.
func TestCryptAllLeavesOnASecondInterrupt(t *testing.T) {
	codes := make(chan int, 1)
	oldExit := exitAll
	exitAll = func(code int) { codes <- code }
	t.Cleanup(func() { exitAll = oldExit })
	var deletes *atomic.Int32
	_, d, _ := fakeCryptAPI(t, func() {
		// Signals of one kind do not queue: the second goes once the first
		// was handled, which its cancel shows.
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		for deletes == nil || deletes.Load() == 0 {
			runtime.Gosched()
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		codes <- <-codes
	})
	deletes = d
	out, _ := captureStd(t, func() error { return cryptAll("reencrypt", map[string]any{}, 1, 0, "") })
	if code := <-codes; code != 130 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "interrupted twice") || !strings.Contains(out, "a@x") {
		t.Fatalf("output %q", out)
	}
}

// --all asks the backend to skip an account without a mail home and counts it
// apart: the run ends 0 and names no failure (#2675).
func TestCryptAllCountsAnAccountWithoutAHomeApart(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/backend/user/iterate":
			_, _ = io.WriteString(w, `{"users":["a@x","new@x"]}`)
		case "/api/backend/crypt/reencrypt":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["skip_no_home"] != true {
				t.Errorf("job for %v without skip_no_home", req["user"])
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{}`)
		case "/api/backend/crypt/job":
			if k := r.URL.Query().Get("kind"); k != "reencrypt" {
				t.Errorf("job polled with kind %q, want reencrypt: a status beside it would answer instead", k)
			}
			if r.URL.Query().Get("user") == "new@x" {
				_, _ = io.WriteString(w, `{"kind":"reencrypt","user":"new@x","state":"skipped","error":"no mail home for this user","totals":{}}`)
				return
			}
			_, _ = io.WriteString(w, `{"kind":"reencrypt","user":"a@x","state":"done","totals":{"current":3}}`)
		}
	}))
	defer ts.Close()
	oldRoute, oldBackend, oldFmt := routeByUser, backendAPIURL, outputFormat
	defer func() { routeByUser, backendAPIURL, outputFormat = oldRoute, oldBackend, oldFmt }()
	routeByUser, backendAPIURL, outputFormat = false, ts.URL, "json"
	out, err := captureStd(t, func() error { return cryptAll("reencrypt", map[string]any{}, 1, 0, "") })
	if err != nil {
		t.Fatalf("err %v, want exit 0", err)
	}
	i := strings.Index(out, "{\n")
	var sum allSummary
	if i < 0 || json.Unmarshal([]byte(out[i:strings.LastIndex(out, "}")+1]), &sum) != nil {
		t.Fatalf("no summary in %q", out)
	}
	if len(sum.FailedUsers) != 0 || strings.Join(sum.NoHomeUsers, ",") != "new@x" || sum.Totals["current"] != 3 {
		t.Fatalf("summary %+v", sum)
	}
}

// The passwords come from stdin, a line each, and go in the request body:
// never an argument, and a missing line is refused before anything is sent
// (MAILCRYPT §14.8).
func TestUserKeyPasswordReadsStdin(t *testing.T) {
	var got map[string]any
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/backend/crypt/user-key/password" || r.URL.RawQuery != "" {
			t.Errorf("request to %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"status":"ok"}`)) //nolint:errcheck
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL

	if err := cryptUserKeyPassword([]string{"u@x"}, strings.NewReader("old pw\nnew pw\n")); err != nil {
		t.Fatal(err)
	}
	if got["user"] != "u@x" || got["old"] != "old pw" || got["new"] != "new pw" {
		t.Fatalf("the request carried %v", got)
	}
	if err := cryptUserKeyPassword([]string{"u@x"}, strings.NewReader("only the old one\n")); err == nil {
		t.Fatal("a missing new password was sent")
	}
	if err := cryptUserKeyPassword([]string{"u@x", "secret"}, strings.NewReader("")); err == nil {
		t.Fatal("a password as an argument was accepted")
	}
	if calls != 1 {
		t.Fatalf("%d requests, want the one with both passwords", calls)
	}

	// --clear sends the old password alone, --protect the new one alone.
	got = nil
	if err := cryptUserKeyPassword([]string{"u@x", "--clear"}, strings.NewReader("old pw\nnot read\n")); err != nil {
		t.Fatal(err)
	}
	if got["old"] != "old pw" || got["clear"] != true || got["new"] != nil {
		t.Fatalf("--clear carried %v", got)
	}
	got = nil
	if err := cryptUserKeyPassword([]string{"--protect", "u@x"}, strings.NewReader("new pw\n")); err != nil {
		t.Fatal(err)
	}
	if got["new"] != "new pw" || got["old"] != nil || got["clear"] != nil {
		t.Fatalf("--protect carried %v", got)
	}
	if err := cryptUserKeyPassword([]string{"u@x", "--clear", "--protect"}, strings.NewReader("a\nb\n")); err == nil {
		t.Fatal("both forms at once were accepted")
	}
	if calls != 3 {
		t.Fatalf("%d requests, want three", calls)
	}
}

// --from plain reaches the job's request, for one user and for --all.
func TestCryptReencryptSendsFrom(t *testing.T) {
	var mu sync.Mutex
	var froms []any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/backend/user/iterate":
			_, _ = io.WriteString(w, `{"users":["a@x"]}`)
		case "/api/backend/crypt/reencrypt":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			froms = append(froms, req["from"])
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{}`)
		case "/api/backend/crypt/job":
			_, _ = io.WriteString(w, `{"kind":"reencrypt","user":"a@x","state":"done"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	oldRoute, oldBackend := routeByUser, backendAPIURL
	defer func() { routeByUser, backendAPIURL = oldRoute, oldBackend }()
	routeByUser, backendAPIURL = false, ts.URL
	for _, args := range [][]string{{"--from", "plain", "a@x"}, {"--from", "plain", "--all", "--public", ""}} {
		if _, err := captureStd(t, func() error { return cryptStart("reencrypt", args) }); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(froms) != 2 || froms[0] != "plain" || froms[1] != "plain" {
		t.Fatalf("from in the requests: %v", froms)
	}
}
