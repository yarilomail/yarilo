package main

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/auth/scheme"
	"github.com/yarilomail/yarilo/v2/internal/backendapi"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
)

// A verifier the CLI prints is one the auth layer accepts for that password
// and only that one, in the family and with the iterations asked for.
func TestSCRAMVerifierIsAcceptedForItsPasswordOnly(t *testing.T) {
	tests := []struct {
		mech, scheme string
		parse        func(string) bool
	}{
		{"sha256", "SCRAM-SHA-256", func(s string) bool { c, ok := scheme.ParseSCRAMSha256Credentials(s); return ok && c.Iterations == 4096 }},
		{"sha1", "SCRAM-SHA-1", func(s string) bool { c, ok := scheme.ParseSCRAMSha1Credentials(s); return ok && c.Iterations == 4096 }},
	}
	for _, tc := range tests {
		t.Run(tc.mech, func(t *testing.T) {
			out := mustYarctl(t, "auth", "scram-verifier", "--mech", tc.mech, "--iterations", "4096", "--password", "s3cret")
			if !strings.HasPrefix(out, "{"+tc.scheme+"}") || !tc.parse(out) {
				t.Fatalf("verifier %q is not a %s blob of 4096 iterations", out, tc.scheme)
			}
			if !scheme.Verify(out, "s3cret") {
				t.Error("the verifier refuses its own password")
			}
			if scheme.Verify(out, "s3cret ") {
				t.Error("the verifier accepts another password")
			}
		})
	}
	if _, err := yarctl(t, "auth", "scram-verifier", "--mech", "md5", "--password", "x"); err == nil {
		t.Error("an unknown digest family was accepted")
	}
}

// Without --password the verifier reads one line from stdin; an empty line
// is refused rather than turned into a verifier of the empty string.
func TestSCRAMVerifierReadsStdin(t *testing.T) {
	for _, tc := range []struct {
		in      string
		wantErr bool
	}{{"from-stdin\n", false}, {"\n", true}} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.WriteString(tc.in)
		_ = w.Close()
		old := os.Stdin
		os.Stdin = r
		out, err := yarctl(t, "auth", "scram-verifier", "--iterations", "4096")
		os.Stdin = old
		_ = r.Close()
		if tc.wantErr {
			if err == nil {
				t.Errorf("stdin %q: no error", tc.in)
			}
			continue
		}
		if err != nil || !scheme.Verify(out, "from-stdin") {
			t.Errorf("stdin %q: %q, %v; want a verifier of the line read", tc.in, out, err)
		}
	}
}

// cache flush goes through backend-api to the auth master and reports what it
// evicted: only the matching users with a mask, all of it without one. A
// backend container (YARILO_ADMIN_TYPE=backend) runs it as it stands.
func TestAuthCacheFlushThroughTheAPI(t *testing.T) {
	cache := protocol.NewCache(1<<20, time.Minute, time.Minute)
	for _, u := range []string{"alice@a.test", "alice@b.test", "bob@a.test"} {
		cache.Insert(protocol.MakeCacheKey("imap", u), u, "p", protocol.ResultOK, protocol.NewFields())
	}
	api := flushAPI(t, protocol.WithMasterCache(cache))
	old := backendAPIURL
	backendAPIURL = api
	t.Cleanup(func() { backendAPIURL = old })
	t.Setenv("YARILO_ADMIN_TYPE", "backend")

	if out := mustYarctl(t, "auth", "cache", "flush", "alice@*"); out != "2 cache entries flushed matching: [alice@*]" {
		t.Errorf("flush alice@*: %q", out)
	}
	if out := mustYarctl(t, "auth", "cache", "flush"); out != "1 cache entries flushed (full)" {
		t.Errorf("full flush: %q, want bob's one entry", out)
	}
	if _, err := yarctl(t, "auth", "cache", "nosuch"); err == nil {
		t.Error("an unknown cache command was accepted")
	}
	if _, err := yarctl(t, "auth", "scram-verifier"); err == nil || !strings.Contains(err.Error(), "different one") {
		t.Errorf("a backend container ran an auth command other than cache: %v", err)
	}
}

// A flush yarilo-auth refuses is an error with its reason, not a count.
func TestAuthCacheFlushFailIsAnError(t *testing.T) {
	old := backendAPIURL
	backendAPIURL = flushAPI(t)
	t.Cleanup(func() { backendAPIURL = old })
	out, err := yarctl(t, "auth", "cache", "flush", "alice@a.test")
	if err == nil || !strings.Contains(err.Error(), "no cache configured") || out != "" {
		t.Fatalf("out %q, err %v; want the master's reason", out, err)
	}
}

// flushAPI runs an auth master and a backend-api connected to it, and returns
// the API's URL.
func flushAPI(t *testing.T, opts ...protocol.MasterServerOption) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	addr := ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go protocol.NewMasterServer(nil, opts...).Serve(ctx, ln) //nolint:errcheck
	c, err := authclient.DialWaiting(ctx, addr, nil, 2*time.Second, authclient.SettingsFrom(config.Defaults().AuthClient))
	if err != nil {
		t.Fatalf("auth master never listened: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ts := httptest.NewServer(backendapi.New(backendapi.Options{AuthClient: c}).Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}
