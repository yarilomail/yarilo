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

// A script's :from is used only when it is the login or one of the userdb
// identity_aliases; nothing from the envelope counts, so a forged ORCPT or an
// envelope alias of another domain does not make :from the user's (#2748).
// The check runs through real scripts.
func TestFromIsTheUsersOwnAddress(t *testing.T) {
	const login = "u1@example.com"
	cfg := config.Defaults().Sieve
	cfg.Enabled = true
	cfg.SubmissionHost = "submit.invalid:587"
	for _, tc := range []struct {
		name, from   string
		envTo, orcpt string
		want         string
		refused      bool
	}{
		{name: "the login", from: `"u1@example.com"`, want: "From: u1@example.com\r\n"},
		{name: "the login, name and case", from: `"Me <U1@Example.com>"`, want: "From: Me <U1@Example.com>\r\n"},
		{name: "an identity alias", from: `"sales@example.com"`, want: "From: sales@example.com\r\n"},
		{name: "another domain", from: `"ceo@b.example"`, want: "From: <u1@example.com>\r\n", refused: true},
		{name: "another mailbox of the domain", from: `"boss@example.com"`, want: "From: <u1@example.com>\r\n", refused: true},
		{name: "a forged ORCPT", from: `"ceo@b.example"`, orcpt: "ceo@b.example", want: "From: <u1@example.com>\r\n", refused: true},
		{name: "an envelope alias of another domain", from: `"info@b.example"`, envTo: "info@b.example",
			want: "From: <info@b.example>\r\n", refused: true},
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
			store, ctx := newTestStore(), context.Background()
			if err := store.SaveScript(ctx, login, home, "main", []byte(`require "vacation"; vacation :from `+tc.from+` "Away.";`)); err != nil {
				t.Fatal(err)
			}
			if err := store.SetActive(ctx, login, home, "main"); err != nil {
				t.Fatal(err)
			}
			envTo := tc.envTo
			if envTo == "" {
				envTo = login
			}
			opts := FilterOptions{
				Username: login, HomeDir: home, EnvFrom: "bob@ext.test", EnvTo: envTo, OrigRcpt: tc.orcpt,
				IdentityAliases: []string{"sales@example.com"},
				MsgRaw:          []byte("From: bob@ext.test\r\nTo: " + envTo + "\r\nSubject: hi\r\n\r\nHello.\r\n"),
			}
			before := testutil.ToFloat64(metricFromRefused.WithLabelValues("vacation"))
			if _, err := e.Filter(ctx, opts); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("reply lacks %q:\n%s", tc.want, msg)
			}
			if moved := testutil.ToFloat64(metricFromRefused.WithLabelValues("vacation")) - before; (moved == 1) != tc.refused {
				t.Errorf("sieve_from_refused_total moved by %v, refused %v", moved, tc.refused)
			}
		})
	}
}
