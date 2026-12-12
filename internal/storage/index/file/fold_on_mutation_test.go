package file

import (
	"os"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A folder written only by flag changes or expunges folds its log once the
// log crosses mail_index_log_rotate_max_size, as an appending one does: these
// writes never checked the thresholds, and a flag-only folder's log grew to
// 23 MB on the stand, read whole by every open (#2791).
func TestEveryWriteFoldsALogPastTheMaximum(t *testing.T) {
	const maxLog = 64 << 10
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, h *userHandle, id uint64, i int)
	}{
		{"flags", func(t *testing.T, h *userHandle, id uint64, i int) {
			fl := []string{`\Seen`}
			if i%2 == 1 {
				fl = nil
			}
			if err := h.UpdateFlags(id, uint32(i%50)+1, fl, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{"transaction", func(t *testing.T, h *userHandle, id uint64, i int) {
			tx, err := h.Begin(id)
			if err != nil {
				t.Fatal(err)
			}
			upd := mailbox.FlagsUpdate{Flags: []string{`\Flagged`}}
			if i%2 == 1 {
				upd = mailbox.FlagsUpdate{}
			}
			tx.UpdateFlags(uint32(i%50)+1, upd)
			if _, err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			b := New(WithLogCompaction(4<<10, maxLog, time.Hour))
			h := b.OpenUser(&mailbox.UserInfo{Username: testUser, Home: home}).(*userHandle)
			defer h.Close() //nolint:errcheck
			f, err := h.OpenFolder("INBOX", 7)
			if err != nil {
				t.Fatal(err)
			}
			for i := range 50 {
				uid, _ := h.AllocateUID(f.ID)
				if err := h.AppendMessage(f.ID, &mailbox.MessageMeta{UID: uid, GUID: [16]byte{byte(i), 9}, Size: 100, VSize: 100, InternalDate: time.Unix(1700000000, 0)}); err != nil {
					t.Fatal(err)
				}
			}
			fs, _ := h.ui.state(f.ID)
			logPath := fs.indexPath + ".log"
			var largest int64
			for i := range 6000 {
				tc.write(t, h, f.ID, i)
				if st, err := os.Stat(logPath); err == nil && st.Size() > largest {
					largest = st.Size()
				}
			}
			// One write past the maximum folds it; a write's records are
			// small, so the log never stands far above the maximum.
			if largest > 2*maxLog {
				t.Errorf("log reached %d bytes against a maximum of %d: %s writes never fold", largest, maxLog, tc.name)
			}
		})
	}
}
