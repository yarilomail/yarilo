package main

import (
	"context"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A JMAP userdb lookup is bounded by auth_client_request_timeout, not by a
// fixed time (#3019).
func TestTheUserdbLookupIsBoundedByTheRequestTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{"short", 3 * time.Second},
		{"long", 45 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var left time.Duration
			userdb := func(ctx context.Context, _ string) (*protocol.UserInfo, error) {
				d, ok := ctx.Deadline()
				if !ok {
					t.Fatal("the lookup context has no deadline")
				}
				left = time.Until(d)
				return &protocol.UserInfo{}, nil
			}
			resolve := userResolver("auth:9100", &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%u"}, userdb, tc.timeout)
			if _, err := resolve("u1@d.test"); err != nil {
				t.Fatal(err)
			}
			if left > tc.timeout || left < tc.timeout-time.Second {
				t.Errorf("the lookup had %v left, want about %v", left, tc.timeout)
			}
		})
	}
}
