package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The row passes when the right password is accepted and the wrong one
// refused, and fails on either answer turned round.
func TestCheckAuthTest(t *testing.T) {
	right, wrong := `{"result":"ok","user":"u@x"}`, `{"result":"failed"}`
	var seen []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/auth/test" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Login    string            `json:"login"`
			Password string            `json:"password"`
			Info     map[string]string `json:"info"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen = append(seen, req.Login+"/"+req.Info["service"])
		if req.Password == "p" {
			_, _ = io.WriteString(w, right)
		} else {
			_, _ = io.WriteString(w, wrong)
		}
	}))
	defer api.Close()
	old := *flagBackendAPI
	defer func() { *flagBackendAPI = old }()
	*flagBackendAPI = api.URL

	if err := checkAuthTest("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a service that answers it: %v", err)
	}
	if len(seen) != 2 || seen[0] != "u@x/imap" {
		t.Errorf("the row asked %v", seen)
	}
	wrong = `{"result":"ok","user":"u@x"}`
	if err := checkAuthTest("u@x", "p"); err == nil {
		t.Error("a wrong password accepted passed the row")
	}
	right, wrong = `{"result":"failed"}`, `{"result":"failed"}`
	if err := checkAuthTest("u@x", "p"); err == nil {
		t.Error("the right password refused passed the row")
	}
	right = `{"result":"ok","user":"other@x"}`
	if err := checkAuthTest("u@x", "p"); err == nil {
		t.Error("an answer for another user passed the row")
	}
}
