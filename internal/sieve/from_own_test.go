package sieve

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// A script's :from is used only when it is one of the user's own addresses;
// another mailbox, of this domain or another, falls back to the default and
// is counted (#2748). The check runs through real scripts.
func TestFromIsTheUsersOwnAddress(t *testing.T) {
	cfg := config.Defaults().Sieve
	cfg.Enabled = true
	cfg.SubmissionHost = "submit.invalid:587"
	for _, tc := range []struct {
		name, from, want string
		refused          bool
	}{
		{"own address", `"u1@example.com"`, "From: u1@example.com\r\n", false},
		{"own address, name and case", `"Me <U1@Example.com>"`, "From: Me <U1@Example.com>\r\n", false},
		{"another domain", `"ceo@b.example"`, "From: <u1@example.com>\r\n", true},
		{"another mailbox of the domain", `"boss@example.com"`, "From: <u1@example.com>\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := New(cfg, nil, nil, nil)
			var msg string
			e.sender.send = func(_ context.Context, _ string, _ []string, b *bytes.Reader) error {
				raw, _ := io.ReadAll(b)
				msg = string(raw)
				return nil
			}
			home := t.TempDir()
			setScript(t, home, `require "vacation"; vacation :from `+tc.from+` "Away.";`)
			before := testutil.ToFloat64(metricFromRefused.WithLabelValues("vacation"))
			deliverTo(t, e, home, "hi")
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("reply lacks %q:\n%s", tc.want, msg)
			}
			if moved := testutil.ToFloat64(metricFromRefused.WithLabelValues("vacation")) - before; (moved == 1) != tc.refused {
				t.Errorf("sieve_from_refused_total moved by %v, refused %v", moved, tc.refused)
			}
		})
	}
}
