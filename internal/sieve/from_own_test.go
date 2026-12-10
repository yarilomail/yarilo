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

// A vacation reply's From is always the login or one of the userdb
// identity_aliases (#2748). A script's :from outside that set is refused; so
// is the default, the address the message came to, when :addresses or an
// alias of another domain makes it another mailbox's - the login stands in.
// Nothing from the envelope makes an address the user's. Real scripts run.
func TestTheReplyFromIsAlwaysTheUsersOwn(t *testing.T) {
	const login = "u1@example.com"
	cfg := config.Defaults().Sieve
	cfg.Enabled = true
	cfg.SubmissionHost = "submit.invalid:587"
	for _, tc := range []struct {
		name, script string
		envTo, orcpt string
		want         string
		refused      string // the action label that moves; "" for none
	}{
		{name: ":from the login", script: `vacation :from "u1@example.com" "Away.";`, want: "From: u1@example.com\r\n"},
		{name: ":from the login, name and case", script: `vacation :from "Me <U1@Example.com>" "Away.";`, want: "From: Me <U1@Example.com>\r\n"},
		{name: ":from an identity alias", script: `vacation :from "sales@example.com" "Away.";`, want: "From: sales@example.com\r\n"},
		{name: ":from another domain", script: `vacation :from "ceo@b.example" "Away.";`, want: "From: <u1@example.com>\r\n", refused: "vacation"},
		{name: ":from another mailbox of the domain", script: `vacation :from "boss@example.com" "Away.";`, want: "From: <u1@example.com>\r\n", refused: "vacation"},
		{name: ":from with a forged ORCPT", script: `vacation :from "ceo@b.example" "Away.";`, orcpt: "ceo@b.example",
			want: "From: <u1@example.com>\r\n", refused: "vacation"},
		{name: "default, to the login", script: `vacation "Away.";`, want: "From: <u1@example.com>\r\n"},
		{name: "default, to an identity alias", script: `vacation "Away.";`, envTo: "sales@example.com", want: "From: <sales@example.com>\r\n"},
		{name: "default, :addresses names another domain", script: `vacation :addresses ["ceo@b.example"] "Away.";`, envTo: "ceo@b.example",
			want: "From: <u1@example.com>\r\n", refused: "vacation_default"},
		{name: "default, an envelope alias of another domain", script: `vacation "Away.";`, envTo: "info@b.example",
			want: "From: <u1@example.com>\r\n", refused: "vacation_default"},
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
			if err := store.SaveScript(ctx, login, home, "main", []byte(`require "vacation"; `+tc.script)); err != nil {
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
			labels := []string{"vacation", "vacation_default"}
			before := map[string]float64{}
			for _, l := range labels {
				before[l] = testutil.ToFloat64(metricFromRefused.WithLabelValues(l))
			}
			if _, err := e.filterSend(ctx, opts); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(msg, tc.want) {
				t.Fatalf("reply lacks %q:\n%s", tc.want, msg)
			}
			for _, l := range labels {
				moved := testutil.ToFloat64(metricFromRefused.WithLabelValues(l)) - before[l]
				if want := l == tc.refused; (moved == 1) != want {
					t.Errorf("sieve_from_refused_total{action=%q} moved by %v, want moved %v", l, moved, want)
				}
			}
		})
	}
}
