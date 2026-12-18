package main

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/jmaplogin"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Routing and kicks through the director both dial it with
// director_service.peer_dial_timeout; with a backend address set, neither
// goes through the director.
func TestTheDirectorDialsTakeThePeerDialTimeout(t *testing.T) {
	cfg := config.Defaults()
	cfg.JMAPLoginService.DirectorAddr = "director:9102"
	cfg.DirectorService.PeerDialTimeout = 13
	r, ok := router(cfg).(jmaplogin.DirectorRouter)
	if !ok {
		t.Fatalf("router is %T, want a DirectorRouter", router(cfg))
	}
	if r.DialTimeout != 13*time.Second {
		t.Errorf("router dial timeout %v, want 13s", r.DialTimeout)
	}
	if k := kicks(cfg, nil); k.DirectorAddr != "director:9102" || k.DirectorDialTimeout != 13*time.Second {
		t.Errorf("kicks reach %q with %v, want director:9102 with 13s", k.DirectorAddr, k.DirectorDialTimeout)
	}

	cfg.JMAPLoginService.BackendAddr = "backend:8080"
	if _, ok := router(cfg).(jmaplogin.StaticRouter); !ok {
		t.Errorf("with a backend address the router is %T, want a StaticRouter", router(cfg))
	}
	if k := kicks(cfg, nil); k.DirectorAddr != "" {
		t.Errorf("with a backend address kicks still reach the director at %q", k.DirectorAddr)
	}
}
