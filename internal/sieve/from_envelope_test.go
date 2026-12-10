package sieve

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Mail Sieve writes itself comes from the login or an identity alias. With
// sieve_from_envelope_recipient it may also come from the address the message
// was delivered to, an alias of another domain - and from nothing else: an
// :addresses entry or an ORCPT naming another domain gives way to the login
// either way, and a script's :from is not affected. Real scripts, one row per
// kind of mail and state of the key.
func TestFromEnvelopeRecipientIsTheOnlyWayOut(t *testing.T) {
	const login = "u1@example.com"
	for _, tc := range []struct {
		name, script string
		envTo, to    string
		orcpt        string
		key          bool
		useOrig      bool
		want         string
	}{
		{name: "vacation, alias, off", script: `require "vacation"; vacation "Away.";`, envTo: "info@b.example", want: "From: <u1@example.com>\r\n"},
		{name: "vacation, alias, on", script: `require "vacation"; vacation "Away.";`, envTo: "info@b.example", key: true, want: "From: <info@b.example>\r\n"},
		{name: "vacation, :addresses, on", script: `require "vacation"; vacation :addresses ["ceo@b.example"] "Away.";`,
			to: "ceo@b.example", key: true, want: "From: <u1@example.com>\r\n"},
		{name: "vacation, ORCPT, on", script: `require "vacation"; vacation "Away.";`, to: "ceo@b.example", orcpt: "ceo@b.example",
			key: true, useOrig: true, want: "From: <u1@example.com>\r\n"},
		// :from is refused whatever the key; the default then applies, here
		// the delivered alias the key allows, never the :from address.
		{name: "vacation, :from, on", script: `require "vacation"; vacation :from "ceo@b.example" "Away.";`, envTo: "info@b.example",
			key: true, want: "From: <info@b.example>\r\n"},
		{name: "notify, alias, off", script: `require "enotify"; notify "mailto:n@ext.test";`, envTo: "info@b.example", want: "From: u1@example.com\r\n"},
		{name: "notify, alias, on", script: `require "enotify"; notify "mailto:n@ext.test";`, envTo: "info@b.example", key: true, want: "From: info@b.example\r\n"},
		{name: "report, alias, off", script: `require ["vnd.yarilo.report"]; report "abuse" "spam" "abuse@x.test";`, envTo: "info@b.example", want: "From: u1@example.com\r\n"},
		{name: "report, alias, on", script: `require ["vnd.yarilo.report"]; report "abuse" "spam" "abuse@x.test";`, envTo: "info@b.example", key: true, want: "From: info@b.example\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults().Sieve
			cfg.Enabled = true
			cfg.SubmissionHost = "submit.invalid:587"
			cfg.FromEnvelopeRecipient = tc.key
			cfg.VacationUseOriginalRecipient = tc.useOrig
			e := New(cfg, nil, nil, nil)
			var msgs []string
			e.sender.send = func(_ context.Context, _ string, _ []string, b *bytes.Reader) error {
				raw, _ := io.ReadAll(b)
				msgs = append(msgs, string(raw))
				return nil
			}
			home := t.TempDir()
			store, ctx := newTestStore(), context.Background()
			if err := store.SaveScript(ctx, login, home, "main", []byte(tc.script)); err != nil {
				t.Fatal(err)
			}
			if err := store.SetActive(ctx, login, home, "main"); err != nil {
				t.Fatal(err)
			}
			envTo, to := tc.envTo, tc.to
			if envTo == "" {
				envTo = login
			}
			if to == "" {
				to = envTo
			}
			opts := FilterOptions{
				Username: login, HomeDir: home, EnvFrom: "bob@ext.test", EnvTo: envTo, OrigRcpt: tc.orcpt,
				IdentityAliases: []string{"sales@example.com"},
				MsgRaw:          []byte("From: bob@ext.test\r\nTo: " + to + "\r\nSubject: hi\r\n\r\nHello.\r\n"),
			}
			if _, err := e.filterSend(ctx, opts); err != nil {
				t.Fatal(err)
			}
			if len(msgs) != 1 {
				t.Fatalf("%d messages sent, want 1", len(msgs))
			}
			if !strings.Contains(msgs[0], tc.want) {
				t.Errorf("the message lacks %q:\n%s", tc.want, msgs[0])
			}
		})
	}
}
