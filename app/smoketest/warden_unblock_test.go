package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// unblockStand is a JMAP server and a backend API sharing one penalty table:
// a wrong password raises the penalty of the client's address, the right one
// clears it, and the unblock route clears it as the mode says.
type unblockStand struct {
	mu        sync.Mutex
	penalties map[string]int
	logins    []string
	// mode: "ok", "fail" (502), "keep" (answers but clears nothing),
	// "wrong" (answers another count), "off" (no penalty is ever raised),
	// "down" (JMAP answers 503).
	mode string
}

const standAddr = "198.51.100.4"

func newUnblockStand(t *testing.T, mode string) *unblockStand {
	t.Helper()
	s := &unblockStand{penalties: map[string]int{"203.0.113.1": 1}, mode: mode}
	jmap := httptest.NewTLSServer(http.HandlerFunc(s.serveJMAP))
	t.Cleanup(jmap.Close)
	api := httptest.NewServer(http.HandlerFunc(s.serveAPI))
	t.Cleanup(api.Close)
	u, err := url.Parse(jmap.URL)
	if err != nil {
		t.Fatal(err)
	}
	setFlag(t, flagJMAPHost, u.Hostname())
	setFlag(t, flagJMAPPort, u.Port())
	setFlag(t, flagInsecure, true)
	setFlag(t, flagBackendAPI, api.URL)
	return s
}

// serveJMAP answers the session resource: the right password clears the
// address's penalty, a wrong one raises it.
func (s *unblockStand) serveJMAP(w http.ResponseWriter, r *http.Request) {
	_, pass, ok := r.BasicAuth()
	if r.URL.Path != "/.well-known/jmap" || !ok {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logins = append(s.logins, pass)
	if pass == "p" {
		delete(s.penalties, standAddr)
		fmt.Fprint(w, `{"capabilities":{}}`) //nolint:errcheck
		return
	}
	if s.mode == "down" {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	if s.mode != "off" {
		s.penalties[standAddr]++
	}
	http.Error(w, "no", http.StatusUnauthorized)
}

func (s *unblockStand) serveAPI(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case "/api/backend/warden/dump":
		var d struct {
			Penalties []map[string]any `json:"penalties"`
		}
		for ip, n := range s.penalties {
			d.Penalties = append(d.Penalties, map[string]any{"ip": ip, "count": n, "ttl_secs": 20})
		}
		_ = json.NewEncoder(w).Encode(d)
	case "/api/backend/warden/unblock":
		var req struct {
			IP string `json:"ip"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		held := s.penalties[req.IP]
		switch s.mode {
		case "fail":
			http.Error(w, `{"error":"warden dial"}`, http.StatusBadGateway)
			return
		case "wrong":
			held++
		case "ok":
			delete(s.penalties, req.IP)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ip": req.IP, "penalty": held, "counters": 0})
	default:
		http.NotFound(w, r)
	}
}

// The row passes when the failed login's penalty is found and the unblock
// clears it, and touches no other address; every way it fails ends with the
// good login that clears the penalty.
func TestCheckWardenUnblock(t *testing.T) {
	s := newUnblockStand(t, "ok")
	if err := checkWardenUnblock("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a stand that answers it: %v", err)
	}
	if strings.Join(s.logins, ",") != "p-not" {
		t.Errorf("logins %v, want only the failed one", s.logins)
	}
	if s.penalties["203.0.113.1"] != 1 {
		t.Errorf("another address's penalty changed: %v", s.penalties)
	}

	for mode, want := range map[string]string{
		"fail":  "HTTP 502",
		"keep":  "still 1 after the unblock",
		"wrong": "want ip " + standAddr,
		"off":   "no penalty rose",
	} {
		t.Run(mode, func(t *testing.T) {
			s := newUnblockStand(t, mode)
			err := checkWardenUnblock("u@x", "p")
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want it to say %q", err, want)
			}
			if !strings.Contains(err.Error(), "cleared by a good login") {
				t.Errorf("err = %v, want the good login reported", err)
			}
			if got := strings.Join(s.logins, ","); got != "p-not,p" {
				t.Errorf("logins %v, want the failed one then the clearing one", s.logins)
			}
			if _, left := s.penalties[standAddr]; left {
				t.Errorf("the row left a penalty behind: %v", s.penalties)
			}
		})
	}
}

// A JMAP answer that is neither a session nor a refusal is the row's failure,
// not a penalty to look for; no penalty rose, so no clearing login follows.
func TestCheckWardenUnblockJMAPDown(t *testing.T) {
	s := newUnblockStand(t, "down")
	err := checkWardenUnblock("u@x", "p")
	if err == nil || !strings.Contains(err.Error(), "the failed JMAP login") || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("err = %v, want the failed JMAP login's HTTP 503", err)
	}
	if got := strings.Join(s.logins, ","); got != "p-not" {
		t.Errorf("logins %v, want only the failed one", s.logins)
	}
}
