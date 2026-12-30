package stand

import (
	"path/filepath"
	"testing"
)

// The index lock refusals are grouped by kind, user, folder and holder from the
// load start: an EXPUNGE refused busy, named or not, and a dropped pass with its
// fields; a pool refusal and a line before the start are not counted (#3092).
func TestSurvivalIMAPGroupsTheLockRefusalsByHolder(t *testing.T) {
	dir := t.TempDir()
	deleted := filepath.Join(dir, "backend-deleted.log")
	left := filepath.Join(dir, "backend.log")
	const named = `ftsproto: NO: fts: lock fts:u27@d00001.test:: locks: resource is busy: wait ran out after 30s: held by yarilo-fts/7/u27@d00001.test/ab12 (site fts-index, from 10.1.114.36:41000) for `
	write(t, deleted, `[pod/yarilo-backend-0/yarilo-imap] {"time":"2026-12-30T01:12:40Z","level":"WARN","msg":"imap: fts notify failed","user":"u27@d00001.test","folder":"INBOX","expunged":true,"uid":3,"err":"`+named+`5s"}
`)
	write(t, left, `[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-30T01:13:45.275Z","level":"WARN","msg":"imap: fts notify failed","user":"u27@d00001.test","folder":"INBOX","expunged":true,"uid":81,"err":"`+named+`1m5s"}
[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-30T01:14:27.568Z","level":"WARN","msg":"imap: fts notify failed","user":"u27@d00001.test","folder":"INBOX","expunged":true,"uid":82,"err":"`+named+`1m47s"}
[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-30T01:14:28Z","level":"WARN","msg":"imap: fts notify failed","user":"u27@d00001.test","folder":"INBOX","expunged":true,"uid":83,"err":"ftsproto: NO: fts: lock fts:u27@d00001.test:: locks: resource is busy after 30s: holder unknown"}
[pod/yarilo-backend-1/yarilo-imap] {"time":"2026-12-30T01:14:29Z","level":"WARN","msg":"imap: fts notify failed","user":"u28@d00001.test","folder":"INBOX","expunged":true,"uid":9,"err":"ftsproto: no free connection after 10s (pool size 4)"}
[pod/yarilo-backend-1/yarilo-fts] {"time":"2026-12-30T01:15:07Z","level":"WARN","msg":"fts: index job dropped after repeated lock contention","job_id":"j9","user":"u27@d00001.test","folder":"INBOX","attempts":6,"held_by":"yarilo-fts/7/u27@d00001.test/ab12","held_site":"fts-index","held_from":"10.1.114.36:41000","held_for":"2m27s"}
`)
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_lock_holders")
	const holder = "yarilo-fts/7/u27@d00001.test/ab12 fts-index 10.1.114.36:41000"
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"both logs", "2026-12-30T01:13:00Z " + deleted + " " + left,
			"1 2026-12-30T01:15:07Z 2026-12-30T01:15:07Z dropped u27@d00001.test INBOX " + holder + " 2m27s\n" +
				"1 2026-12-30T01:14:28Z 2026-12-30T01:14:28Z expunge u27@d00001.test INBOX unknown unknown unknown unknown\n" +
				"2 2026-12-30T01:13:45Z 2026-12-30T01:14:27Z expunge u27@d00001.test INBOX " + holder + " 1m47s\n"},
		{"an earlier start takes the deleted pod's line", "2026-12-30T01:12:00Z " + deleted,
			"1 2026-12-30T01:12:40Z 2026-12-30T01:12:40Z expunge u27@d00001.test INBOX " + holder + " 5s\n"},
		{"none", "2026-12-30T01:13:00Z " + deleted, "none\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFuncs(t, funcs, "survival_lock_holders "+tc.args); got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
