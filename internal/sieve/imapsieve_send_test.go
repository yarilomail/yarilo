package sieve

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// An IMAP event acts on a message already stored: its script's redirect goes
// out as the event runs, and one that does not go out keeps the message.
func TestAnIMAPEventSendsItsRedirect(t *testing.T) {
	for _, fail := range []bool{false, true} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "fwd.sieve"), []byte(`redirect "dest@x.test";`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := config.Defaults().Sieve
		cfg.Enabled, cfg.ImapSieveEnabled, cfg.ImapSieveScriptDir = true, true, dir
		cfg.SubmissionHost = "submit.invalid:587"
		e := New(cfg, nil, nil, nil)
		var sent []string
		e.sender.send = func(_ context.Context, _ string, to []string, body *bytes.Reader) error {
			if fail {
				return io.ErrUnexpectedEOF
			}
			sent = append(sent, to[0])
			return nil
		}
		res, err := e.RunIMAPEvent(context.Background(), IMAPEventOptions{
			Username: "u@x.com", HomeDir: t.TempDir(), Cause: "COPY", Mailbox: "Spam",
			MsgRaw: []byte("Subject: hi\r\nMessage-ID: <i1@x>\r\n\r\nbody\r\n"), ScriptName: "fwd",
		})
		if err != nil {
			t.Fatal(err)
		}
		kept := res != nil && len(res.Deliveries) == 1 && res.Deliveries[0].FromKeep
		if fail {
			if len(sent) != 0 || !kept {
				t.Fatalf("failed send: sent %v, result %+v; want nothing sent and the keep back", sent, res)
			}
			continue
		}
		if len(sent) != 1 || sent[0] != "dest@x.test" || kept {
			t.Fatalf("sent %v, result %+v; want one redirect to dest@x.test and no keep", sent, res)
		}
	}
}
