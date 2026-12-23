package maildir

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func folderGone(t *testing.T, site string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "yarilo_mailbox_folder_gone_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "site" && l.GetValue() == site {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// An open whose folder is deleted under it, before the UID space check or
// before the walk, logs no WARN and counts the case where it met it.
func TestAnOpenOfAFolderDeletedUnderItIsNoWarning(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	configured := []mailboxbase.BoxOption{mailboxbase.WithAuto(mailboxbase.Auto{
		Mailboxes: map[string]mailbox.AutoMailbox{"Junk": {Auto: mailbox.AutoCreate}}})}
	for _, tc := range []struct {
		site string
		hook func(fn func(string)) func()
		opts []mailboxbase.BoxOption
	}{
		{mailboxbase.FolderGoneAlignUIDSpace, mailboxbase.SetBeforeAlignUIDSpace, nil},
		{mailboxbase.FolderGoneReconcile, mailboxbase.SetWalkedFolder, nil},
		{mailboxbase.FolderGoneAlignUIDSpace, mailboxbase.SetBeforeAlignUIDSpace, configured},
		{mailboxbase.FolderGoneReconcile, mailboxbase.SetWalkedFolder, configured},
	} {
		name := tc.site
		if tc.opts != nil {
			name += "/configured"
		}
		t.Run(name, func(t *testing.T) {
			box, idx, _ := recSetup(t)
			if err := box.Create("Junk"); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(box.folderPath("Junk"), "cur", "1700000001.M1P1.host:2,")
			if err := os.WriteFile(p, []byte("From: a@b\r\n\r\nx\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			defer mailboxbase.SetTestNoIndexStamp()()
			deleted := false
			defer tc.hook(func(folder string) {
				if deleted || folder != "Junk" {
					return
				}
				deleted = true
				if err := mailboxbase.Open(box, idx).Delete(folder); err != nil {
					t.Fatal(err)
				}
			})()
			before := folderGone(t, tc.site)
			buf.Reset()
			_, _ = mailboxbase.Open(box, idx, tc.opts...).Folder("Junk", 0)
			if !deleted {
				t.Fatal("the hook did not run: the open took another way")
			}
			if got := folderGone(t, tc.site) - before; got != 1 {
				t.Errorf("counted %v at %s, want 1\n%s", got, tc.site, buf.String())
			}
			if strings.Contains(buf.String(), "level=WARN") {
				t.Errorf("warned:\n%s", buf.String())
			}
			if ok, _ := box.FolderExists("Junk"); ok {
				t.Error("the open's check made the deleted folder again")
			}
		})
	}
}
