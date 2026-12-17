package client_test

import (
	"slices"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

type refuseAll struct{}

func (refuseAll) Authenticate(string, string, string, string) (*protocol.AuthResponse, error) {
	return &protocol.AuthResponse{Result: protocol.AuthFail}, nil
}

// The announced list belongs to the live connection: none once the service
// is gone, and the new one when it comes back with another (#2830).
func TestTheMechanismsBelongToTheLiveConnection(t *testing.T) {
	o := authtest.NewOutage(t, refuseAll{})
	o.Start([]string{"PLAIN"})
	cl, err := authclient.Dial(o.Addr, nil, authclient.OptionsFrom(config.Defaults().AuthClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() }) //nolint:errcheck
	if got := cl.Mechanisms(); !slices.Equal(got, []string{"PLAIN"}) {
		t.Fatalf("connected: %v", got)
	}
	o.Stop()
	if got := eventually(cl, func(m []string) bool { return len(m) == 0 }); len(got) != 0 {
		t.Fatalf("with the service gone the client still says %v", got)
	}
	o.Start([]string{"PLAIN", "LOGIN"})
	if got := eventually(cl, func(m []string) bool { return len(m) > 0 }); !slices.Equal(got, []string{"PLAIN", "LOGIN"}) {
		t.Fatalf("back with another list, the client says %v", got)
	}
}

func eventually(cl *authclient.Client, ok func([]string) bool) []string {
	deadline := time.Now().Add(5 * time.Second)
	for {
		m := cl.Mechanisms()
		if ok(m) || time.Now().After(deadline) {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
}
