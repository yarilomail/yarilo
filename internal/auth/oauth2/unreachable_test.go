package oauth2

import (
	"context"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

// Only an identity provider that gave no usable answer is unreachable: a
// transport failure, 5xx, 429. A 4xx is its answer and never lets an expired
// cache entry log the user in; neither does a 200 the validator cannot parse.
func TestIntrospectionUnreachableIsOnlyNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"503", 503, "", true},
		{"500", 500, "", true},
		{"429", 429, "", true},
		{"401", 401, `{"error":"invalid_client"}`, false},
		{"403", 403, "", false},
		{"unparsable 200", 200, "not json", false},
		{"inactive token", 200, `{"active":false}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIntrospectionServer(t, tc.status, tc.body)
			v, _ := NewIntrospectionValidator(IntrospectionConfig{URL: srv.URL})
			_, err := v.Validate(context.Background(), "tkn")
			if err == nil {
				t.Fatal("validated")
			}
			if got := protocol.IsUnreachable(err); got != tc.want {
				t.Errorf("unreachable = %v (%v), want %v", got, err, tc.want)
			}
		})
	}
	t.Run("connection refused", func(t *testing.T) {
		srv := newIntrospectionServer(t, 200, "")
		url := srv.URL
		srv.Close()
		v, _ := NewIntrospectionValidator(IntrospectionConfig{URL: url})
		if _, err := v.Validate(context.Background(), "tkn"); !protocol.IsUnreachable(err) {
			t.Errorf("%v, want unreachable", err)
		}
	})
}
