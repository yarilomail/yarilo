package jmap

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
)

const echoBatch = `{"using":["urn:ietf:params:jmap:core"],"methodCalls":[["Core/echo",{"x":1},"c0"]]}`

var uploadPath = jmapcore.UploadPath + testAccount + "/"

func TestInflightCountsPerUser(t *testing.T) {
	for _, tc := range []struct {
		name          string
		limit         int
		held          []string
		leave         []int
		user          string
		wantAdmission bool
	}{
		{"under the limit", 2, []string{"a"}, nil, "a", true},
		{"at the limit", 2, []string{"a", "a"}, nil, "a", false},
		{"another user's requests", 2, []string{"b", "b"}, nil, "a", true},
		{"a slot given back", 2, []string{"a", "a"}, []int{0}, "a", true},
		{"no limit", 0, []string{"a", "a", "a"}, nil, "a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f inflight
			var leaves []func()
			for _, u := range tc.held {
				leave, ok := f.enter(u, tc.limit)
				if !ok {
					t.Fatalf("held request of %s refused", u)
				}
				leaves = append(leaves, leave)
			}
			for _, i := range tc.leave {
				leaves[i]()
			}
			if _, ok := f.enter(tc.user, tc.limit); ok != tc.wantAdmission {
				t.Errorf("admitted = %v, want %v", ok, tc.wantAdmission)
			}
		})
	}
}

// hold starts a request whose body is still arriving and returns once the
// handler reads it; the returned func ends the body and gives the status.
func hold(t *testing.T, s *Server, user, path, body string) func() int {
	t.Helper()
	pr, pw := io.Pipe()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, pr)
	r.RemoteAddr = trustedPeer
	r.Header.Set(hdrUser, user)
	r.Header.Set(hdrSessionID, "deadbeefdeadbeef")
	r.Header.Set(hdrProxyTTL, "4")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Handler().ServeHTTP(w, r)
		_ = pr.Close()
	}()
	if _, err := pw.Write([]byte(body[:1])); err != nil {
		t.Fatalf("the request was answered %d before its body was read: %s", w.Code, w.Body)
	}
	return func() int {
		_, _ = pw.Write([]byte(body[1:]))
		_ = pw.Close()
		<-done
		return w.Code
	}
}

func wantLimit(t *testing.T, w *httptest.ResponseRecorder, limit string) {
	t.Helper()
	var p struct {
		Type, Limit string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("problem %q: %v", w.Body, err)
	}
	if w.Code != http.StatusTooManyRequests || p.Type != jmapcore.ProblemLimit || p.Limit != limit {
		t.Errorf("status %d, problem %s; want 429, type %s, limit %s", w.Code, w.Body, jmapcore.ProblemLimit, limit)
	}
}

func TestARequestOverTheConcurrencyLimitIsRefused(t *testing.T) {
	api := func(t *testing.T, s *Server) *httptest.ResponseRecorder { return postAPIRaw(t, s, echoBatch) }
	up := func(t *testing.T, s *Server) *httptest.ResponseRecorder {
		return upload(t, s, testAccount, strings.NewReader(importable))
	}
	for _, tc := range []struct {
		name, path, body, limit string
		same, other             func(*testing.T, *Server) *httptest.ResponseRecorder
		done, otherDone         int
	}{
		{"API requests", apiPath, echoBatch, "maxConcurrentRequests", api, up, http.StatusOK, http.StatusCreated},
		{"uploads", uploadPath, importable, "maxConcurrentUpload", up, api, http.StatusCreated, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := uploadServer(t)
			s.opts.Limits.MaxConcurrentRequests = 2
			first := hold(t, s, testUser, tc.path, tc.body)
			second := hold(t, s, testUser, tc.path, tc.body)

			wantLimit(t, tc.same(t, s), tc.limit)
			// The two limits count apart.
			if w := tc.other(t, s); w.Code != tc.otherDone {
				t.Errorf("the other endpoint answered %d, want %d: %s", w.Code, tc.otherDone, w.Body)
			}
			for _, release := range []func() int{first, second} {
				if code := release(); code != tc.done {
					t.Errorf("a held request ended %d, want %d", code, tc.done)
				}
			}
			if w := tc.same(t, s); w.Code != tc.done {
				t.Errorf("after the held requests ended: %d, want %d: %s", w.Code, tc.done, w.Body)
			}
		})
	}
}

func TestAnotherUsersRequestsTakeNoSlot(t *testing.T) {
	s := trustedServer(t)
	s.opts.Limits.MaxConcurrentRequests = 1
	release := hold(t, s, "u2@example.com", apiPath, echoBatch)
	if w := postAPIRaw(t, s, echoBatch); w.Code != http.StatusOK {
		t.Errorf("status %d with another user's request in progress: %s", w.Code, w.Body)
	}
	if code := release(); code != http.StatusOK {
		t.Errorf("the held request ended %d", code)
	}
}

// RFC 8887 §4.3.2: the limit is on the sum of both transports.
func TestAWebSocketRequestCountsWithTheAPIOnes(t *testing.T) {
	f := pushServer(t, hour, 0, func(o *Options) { o.Limits.MaxConcurrentRequests = 1 })
	release := hold(t, f.s, testUser, apiPath, echoBatch)
	c := f.mustWS(t)
	wsSend(t, c, echoRequest)
	m, ok := wsNext(t, c, "RequestError", time.Second)
	if !ok {
		t.Fatal("no RequestError")
	}
	if m["type"] != jmapcore.ProblemLimit || m["limit"] != "maxConcurrentRequests" || m["requestId"] != "r1" {
		t.Errorf("RequestError %v, want the limit maxConcurrentRequests for r1", m)
	}
	if code := release(); code != http.StatusOK {
		t.Errorf("the held request ended %d", code)
	}
	wsSend(t, c, echoRequest)
	if _, ok := wsNext(t, c, "Response", time.Second); !ok {
		t.Error("no Response once the slot was free")
	}
}
