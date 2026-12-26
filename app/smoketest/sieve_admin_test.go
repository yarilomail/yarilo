package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// sieveStand is a backend API and a ManageSieve server over one script table.
// mode "apart" gives ManageSieve a table of its own; "nocheck" stores a script
// that does not compile; "noactive" marks no script active over ManageSieve.
type sieveStand struct {
	mu      sync.Mutex
	scripts map[string]string
	active  string
	mode    string
}

func newSieveStand(t *testing.T, mode string) *sieveStand {
	t.Helper()
	s := &sieveStand{scripts: map[string]string{"old": "keep;\n"}, active: "old", mode: mode}
	api := httptest.NewServer(http.HandlerFunc(s.serveAPI))
	t.Cleanup(api.Close)
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serveSieve(c)
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	setFlag(t, flagBackendAPI, api.URL)
	setFlag(t, flagManageSieveHost, host)
	setFlag(t, flagManageSievePort, port)
	setFlag(t, flagManageSieveTLS, "none")
	setFlag(t, flagManageSieveUser, "u@x")
	return s
}

func (s *sieveStand) serveSieve(c net.Conn) {
	defer c.Close() //nolint:errcheck
	r := bufio.NewReader(c)
	fmt.Fprint(c, "\"IMPLEMENTATION\" \"fake\"\r\nOK\r\n") //nolint:errcheck
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(line, "LISTSCRIPTS"):
			s.mu.Lock()
			names := []string{}
			if s.mode != "apart" {
				for n := range s.scripts {
					names = append(names, n)
				}
			}
			sort.Strings(names)
			for _, n := range names {
				suffix := ""
				if n == s.active && s.mode != "noactive" {
					suffix = " ACTIVE"
				}
				fmt.Fprintf(c, "%q%s\r\n", n, suffix) //nolint:errcheck
			}
			s.mu.Unlock()
			fmt.Fprint(c, "OK\r\n") //nolint:errcheck
		default:
			fmt.Fprint(c, "OK\r\n") //nolint:errcheck
		}
	}
}

func (s *sieveStand) serveAPI(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name, Script string
		IgnoreActive bool `json:"ignore_active"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := func(code int, v map[string]any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch strings.TrimPrefix(r.URL.Path, "/api/backend/sieve/") {
	case "list":
		reply(200, map[string]any{"active": s.active})
	case "put":
		if req.Script == "keep" && s.mode != "nocheck" {
			reply(422, map[string]any{"step": "compile", "error": "expected semicolon"})
			return
		}
		s.scripts[req.Name] = req.Script
		reply(200, map[string]any{"name": req.Name})
	case "get":
		reply(200, map[string]any{"script": s.scripts[req.Name]})
	case "activate":
		s.active = req.Name
		reply(200, map[string]any{"active": req.Name})
	case "delete":
		if req.Name == s.active && !req.IgnoreActive {
			reply(409, map[string]any{"error": "active"})
			return
		}
		if req.Name == s.active {
			s.active = ""
		}
		delete(s.scripts, req.Name)
		reply(200, map[string]any{"deleted": true})
	}
}

// The row passes when both sides show one table, fails when they do not or
// when a refused script was stored, and puts the user's scripts back either
// way.
func TestCheckSieveAdmin(t *testing.T) {
	for mode, want := range map[string]string{
		"":         "",
		"apart":    "ManageSieve does not list",
		"nocheck":  "want 422 at the compile step",
		"noactive": "want it active",
	} {
		t.Run(mode, func(t *testing.T) {
			s := newSieveStand(t, mode)
			err := checkSieveAdmin("u@x")
			if want == "" && err != nil {
				t.Fatalf("the row failed against a stand that answers it: %v", err)
			}
			if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Fatalf("err %v, want it to say %q", err, want)
			}
			if _, left := s.scripts[sieveAdminScript]; left || s.active != "old" || len(s.scripts) != 1 {
				t.Errorf("after the row: scripts %v, active %q; want only old, active", s.scripts, s.active)
			}
		})
	}
}
