package main

import (
	"context"
	"net"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/director"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The admin API is bound before startAPI returns: a taken port or a refused
// config is an error the caller exits on, not a log line after ready.
func TestTheDirectorAPIIsBoundBeforeReady(t *testing.T) {
	taken, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taken.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	noFail := func(err error) { t.Errorf("serve failed: %v", err) }

	if err := startAPI(ctx, director.NewWithOptions(director.Options{Times: director.ConfigTimes(config.Defaults()), Limits: director.ConfigLimits(config.Defaults())}), config.DirectorAPIConfig{Listen: taken.Addr().String(), Token: "t"}, nil, noFail); err == nil {
		t.Error("a taken port started the API")
	}
	if err := startAPI(ctx, director.NewWithOptions(director.Options{Times: director.ConfigTimes(config.Defaults()), Limits: director.ConfigLimits(config.Defaults())}), config.DirectorAPIConfig{Listen: "127.0.0.1:0"}, nil, noFail); err == nil {
		t.Error("an empty token started the API")
	}

	free, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	if err := startAPI(ctx, director.NewWithOptions(director.Options{Times: director.ConfigTimes(config.Defaults()), Limits: director.ConfigLimits(config.Defaults())}), config.DirectorAPIConfig{Listen: addr, Token: "t"}, nil, noFail); err != nil {
		t.Fatalf("a free port: %v", err)
	}
	c, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatalf("the API is not listening when startAPI returns: %v", err)
	}
	c.Close()
}
