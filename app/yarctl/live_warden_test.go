package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/backendapi"
	"github.com/yarilomail/yarilo/v2/internal/warden"
)

// warden dump shows the connection a session holds, in both forms, and a
// kick reaches the channels it names; without a warden both say so.
func TestWardenVerbsAgainstTheBackend(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go warden.NewServer(10).Serve(ctx, ln) //nolint:errcheck
	addr := ln.Addr().String()
	c, err := warden.Dial(addr, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if err := c.Connect("s1", liveUser, "192.0.2.7", "imap"); err != nil {
		t.Fatal(err)
	}

	startLiveBackendWith(t, func(o *backendapi.Options) { o.WardenAddr, o.WardenDialTimeout = addr, time.Second })
	var dump struct {
		Counters []struct {
			Service string `json:"service"`
			UserIP  string `json:"user_ip"`
			Counter int    `json:"counter"`
		} `json:"counters"`
	}
	decode(t, mustYarctl(t, "warden", "dump", "--output", "json"), &dump)
	if len(dump.Counters) != 1 || dump.Counters[0].UserIP != liveUser+"@192.0.2.7" || dump.Counters[0].Counter != 1 {
		t.Errorf("warden dump: %+v, want the one imap connection", dump.Counters)
	}
	if out := mustYarctl(t, "warden", "dump"); !strings.Contains(out, liveUser+"@192.0.2.7") || !strings.Contains(out, "imap") {
		t.Errorf("warden dump as a table:\n%s", out)
	}

	var kick struct {
		EmittedTo []string `json:"emitted_to"`
	}
	decode(t, mustYarctl(t, "backend", "sessions", "kick", "s1", "--user", liveUser, "--protocols", "imap,pop3"), &kick)
	if strings.Join(kick.EmittedTo, ",") != "kick:imap,kick:pop3" {
		t.Errorf("kick emitted to %v, want kick:imap and kick:pop3", kick.EmittedTo)
	}
	if _, err := yarctl(t, "backend", "sessions", "kick"); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("kick without a session = %v, want its usage", err)
	}
	if _, err := yarctl(t, "warden", "dump", "extra"); err == nil {
		t.Error("warden dump took a stray argument")
	}

	startLiveBackend(t)
	if _, err := yarctl(t, "warden", "dump"); err == nil || !strings.Contains(err.Error(), "warden_addr") {
		t.Errorf("dump without a warden = %v, want it named", err)
	}
	if _, err := yarctl(t, "backend", "sessions", "kick", "s1"); err == nil || !strings.Contains(err.Error(), "warden_addr") {
		t.Errorf("kick without a warden = %v, want it named", err)
	}
}

// warden unblock clears an address's penalty and says so, in both forms; a
// second run finds nothing to clear; a call naming neither is refused before
// it is sent.
func TestWardenUnblockAgainstTheBackend(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go warden.NewServer(10).Serve(ctx, ln) //nolint:errcheck
	addr := ln.Addr().String()
	c, err := warden.Dial(addr, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	if err := c.PenaltyUpdate("192.0.2.7", 3); err != nil {
		t.Fatal(err)
	}

	startLiveBackendWith(t, func(o *backendapi.Options) { o.WardenAddr, o.WardenDialTimeout = addr, time.Second })
	if out := mustYarctl(t, "warden", "unblock", "--ip", "192.0.2.7", "--user", liveUser); !strings.Contains(out, "192.0.2.7: penalty 3 cleared") {
		t.Errorf("unblock as text:\n%s", out)
	}
	var r struct {
		IP       string `json:"ip"`
		User     string `json:"user"`
		Penalty  int    `json:"penalty"`
		Counters int    `json:"counters"`
	}
	decode(t, mustYarctl(t, "backend", "warden", "unblock", "--ip", "192.0.2.7", "--output", "json"), &r)
	if r.IP != "192.0.2.7" || r.Penalty != 0 || r.Counters != 0 {
		t.Errorf("second unblock: %+v, want the address with nothing cleared", r)
	}
	if out := mustYarctl(t, "warden", "unblock", "--user", liveUser); !strings.Contains(out, "nothing to clear") {
		t.Errorf("unblock with nothing held:\n%s", out)
	}
	if _, err := yarctl(t, "warden", "unblock"); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("unblock with neither flag = %v, want the usage", err)
	}
}
