package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// unblockStand is an IMAP server and a backend API sharing one penalty table:
// a wrong password raises the penalty of the client's address, the right one
// clears it, and the unblock route clears it as the mode says.
type unblockStand struct {
	mu        sync.Mutex
	penalties map[string]int
	logins    []string
	// mode: "ok", "fail" (502), "keep" (answers but clears nothing),
	// "wrong" (answers another count), "off" (no penalty is ever raised).
	mode string
}

const standAddr = "198.51.100.4"

func newUnblockStand(t *testing.T, mode string) *unblockStand {
	t.Helper()
	s := &unblockStand{penalties: map[string]int{"203.0.113.1": 1}, mode: mode}
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serveIMAP(conn)
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	api := httptest.NewServer(http.HandlerFunc(s.serveAPI))
	t.Cleanup(api.Close)
	for _, f := range []struct {
		p *string
		v string
	}{{flagHost, host}, {flagIMAPHost, ""}, {flagIMAPSPort, port}, {flagIMAPTLS, "none"}, {flagBackendAPI, api.URL}} {
		old := *f.p
		*f.p = f.v
		t.Cleanup(func() { *f.p = old })
	}
	return s
}

func (s *unblockStand) serveIMAP(conn net.Conn) {
	defer conn.Close() //nolint:errcheck
	r := bufio.NewReader(conn)
	fmt.Fprintf(conn, "* OK fake\r\n") //nolint:errcheck
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			return
		}
		tag, verb := f[0], strings.ToUpper(f[1])
		switch {
		case verb == "LOGIN" && len(f) == 4:
			pass := strings.Trim(f[3], `"`)
			s.mu.Lock()
			s.logins = append(s.logins, pass)
			if pass == "p" {
				delete(s.penalties, standAddr)
				s.mu.Unlock()
				fmt.Fprintf(conn, "%s OK in\r\n", tag) //nolint:errcheck
				continue
			}
			if s.mode != "off" {
				s.penalties[standAddr]++
			}
			s.mu.Unlock()
			fmt.Fprintf(conn, "%s NO [AUTHENTICATIONFAILED] no\r\n", tag) //nolint:errcheck
		case verb == "SELECT":
			fmt.Fprintf(conn, "* 0 EXISTS\r\n%s OK done\r\n", tag) //nolint:errcheck
		case verb == "LOGOUT":
			fmt.Fprintf(conn, "* BYE\r\n%s OK bye\r\n", tag) //nolint:errcheck
			return
		default:
			fmt.Fprintf(conn, "%s OK done\r\n", tag) //nolint:errcheck
		}
	}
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
