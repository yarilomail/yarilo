package stand

import (
	"path/filepath"
	"strings"
	"testing"
)

const domainList = `{
  "address": "10.1.0.1:9102",
  "director": "d",
  "domains": [
    {
      "backend": "10.0.0.9:143",
      "domain": "other.test",
      "seq": 1
    },
    {
      "backend": "10.0.0.1:143",
      "domain": "one.test",
      "seq": 2
    }
  ]
}
`

// An address is compared without its port; a name the director does not know is
// none, and a director that gave no answer is not one that knows nothing.
func TestSurvivalReadsWhereADirectorHasADomainAndItsUsers(t *testing.T) {
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_place")
	for _, tc := range []struct{ name, out, want string }{
		{"all known", domainList + "user u1@one.test\n{\n  \"backend\": \"10.0.0.1\",\n  \"host\": \"10.0.0.1:143\",\n  \"pinned\": true\n}\nuser u2@one.test\n{\n  \"backend\": \"10.0.0.2\",\n  \"pinned\": true\n}\n",
			"one.test=10.0.0.1,u1@one.test=10.0.0.1,u2@one.test=10.0.0.2\n"},
		{"a user not pinned", domainList + "user u1@one.test\n{\n  \"backend\": \"10.0.0.1\"\n}\nuser u2@one.test\n{\n  \"pinned\": false,\n  \"user\": \"u2@one.test\"\n}\n",
			"one.test=10.0.0.1,u1@one.test=10.0.0.1,u2@one.test=none\n"},
		{"no domain", "{\n  \"domains\": []\n}\nuser u1@one.test\n{\n  \"pinned\": false\n}\nuser u2@one.test\n{\n  \"pinned\": false\n}\n",
			"one.test=none,u1@one.test=none,u2@one.test=none\n"},
		{"no answer", "", "?\n"},
	} {
		out := filepath.Join(t.TempDir(), "out")
		write(t, out, tc.out)
		if got := runFuncs(t, funcs, `kube() { cat '`+out+`'; }
survival_place d one.test u1@one.test u2@one.test`); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Only a Ready director's places are compared. One not Ready gives its count of
// answered logins, unless it became Ready while the count was read.
func TestSurvivalSamplesEachDirectorByItsReadiness(t *testing.T) {
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_director_sample")
	for _, tc := range []struct{ name, later, want string }{
		{"still not ready", "False", "places:\n7 a a:one.test:u1\nlookups:\n7 n 3\n"},
		{"ready meanwhile", "True", "places:\n7 a a:one.test:u1\nlookups:\n"},
	} {
		dir := t.TempDir()
		got := runFuncs(t, funcs, `dir='`+dir+`'
survival_director_pods() {
  if [ -e "$dir/asked" ]; then printf 'a True t\nn `+tc.later+` t\n'; else printf 'a True t\nn False t\nw False\n'; fi
}
survival_lookups() { : > "$dir/asked"; echo 3; }
survival_place() { echo "$1:$2:$3"; }
: > "$dir/places.txt"; : > "$dir/lookups.txt"
survival_director_sample "$dir" 7 one.test u1
echo places:; cat "$dir/places.txt"; echo lookups:; cat "$dir/lookups.txt"`)
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSurvivalCountsTheLoginsADirectorAnswered(t *testing.T) {
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_lookups", "survival_busiest")
	for _, tc := range []struct{ name, metrics, want string }{
		{"two series", "yarilo_director_lookup_seconds_count{a=\"1\"} 3\nyarilo_director_lookup_seconds_count{a=\"2\"} 4\nyarilo_director_lookup_seconds_sum 9\n", "7\n"},
		{"none yet", "yarilo_director_members 3\n", "0\n"},
		{"no answer", "", ""},
	} {
		m := filepath.Join(t.TempDir(), "m")
		write(t, m, tc.metrics)
		if got := runFuncs(t, funcs, `NS=x; kubectl() { cat '`+m+`'; }; survival_lookups d`); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct{ name, before, after, want string }{
		{"most since the start, not in all", "a 900\nb 10\nc 5\n", "a 901\nb 40\nc 9\n", "b\n"},
		{"none answered", "a 1\nb 1\n", "a 1\nb 1\n", "a\n"},
	} {
		dir := t.TempDir()
		write(t, dir+"/b", tc.before)
		write(t, dir+"/a", tc.after)
		if got := runFuncs(t, funcs, `survival_busiest '`+dir+`/b' '`+dir+`/a'`); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSurvivalJudgesTheDirectorsPlaces(t *testing.T) {
	const at1, at2 = "one.test=10.0.0.1,u1=10.0.0.1", "one.test=10.0.0.2,u1=10.0.0.2"
	const before = "28 a " + at1 + "\n28 b " + at1 + "\n28 c " + at1 + "\n"
	const after = "40 a " + at1 + "\n40 b " + at1 + "\n40 n " + at1 + "\n"
	for _, tc := range []struct{ name, places, want string }{
		{"all agree", before + "31 a " + at1 + "\n31 b " + at1 + "\n" + after, ""},
		{"the new one differs", before + after + "41 a " + at1 + "\n41 n " + at2 + "\n42 a " + at1 + "\n42 n " + at2 + "\n",
			"2 41s 42s samples in which the directors differ\n2 41s 42s samples with a user or domain that moved\n"},
		{"the new one does not know a user", before + after + "41 a " + at1 + "\n41 n one.test=10.0.0.1,u1=none\n",
			"1 41s 41s samples in which the directors differ\n1 41s 41s samples with a user or domain that moved\n"},
		{"all moved together", before + after + "41 a " + at2 + "\n41 n " + at2 + "\n",
			"1 41s 41s samples with a user or domain that moved\n"},
		{"all moved in the second of the delete", before + "30 a " + at2 + "\n30 b " + at2 + "\n40 a " + at2 + "\n40 b " + at2 + "\n40 n " + at2 + "\n",
			"2 30s 40s samples with a user or domain that moved\n"},
		{"no answer is not another answer", before + "31 a " + at1 + "\n31 b ?\n" + after, ""},
		{"a user placed late is no move", "26 a one.test=10.0.0.1,u1=none\n" + before + after, ""},
		{"never all after the new one came", before + "40 a " + at1 + "\n40 b ?\n40 n " + at1 + "\n",
			"1 - - missing sample of all 3 directors after the new one came\n"},
		{"the new one never came", before + "40 a " + at1 + "\n40 b " + at1 + "\n",
			"1 - - missing sample of all 3 directors after the new one came\n"},
		{"nothing before the delete", after, "1 - - missing answer of the directors before the delete\n"},
		{"never a full answer before it", "28 a one.test=10.0.0.1,u1=none\n" + after, "1 - - missing answer of the directors before the delete\n"},
	} {
		f := filepath.Join(t.TempDir(), "places")
		write(t, f, tc.places)
		if got := runFuncs(t, scriptFuncs(t, "survival-lib.sh", "survival_places_wrong"), `survival_places_wrong '`+f+`' 30 3 n`); got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
	}
}

func TestSurvivalReadsTheDirectorsLogs(t *testing.T) {
	dir := t.TempDir()
	moved := func(at, dom string) string {
		return `{"time":"2027-01-01T` + at + `.5Z","msg":"director: domain moved, kicking its sessions off the old backend","domain":"` + dom + `"}` + "\n"
	}
	const ranOut = `{"time":"2027-01-01T10:00:20.5Z","msg":"director: no seed answered a join in join_ready_wait, serving"}` + "\n"
	const began = `{"time":"2027-01-01T23:59:59.900000000Z","msg":"director: ring join started"}` + "\n"
	const joined = `{"time":"2027-01-02T00:00:00.150000000Z","msg":"director: joined ring"}` + "\n"
	write(t, dir+"/all", "[pod/a/d] "+moved("10:00:05", "one.test")+"[pod/n/d] "+ranOut)
	write(t, dir+"/new", "[pod/n/director] "+ranOut)
	write(t, dir+"/clean", moved("09:59:59", "one.test")+moved("10:00:05", "two.test"))
	write(t, dir+"/joined", began+joined+joined)
	write(t, dir+"/waits", began)
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_director_faults", "survival_director_join")
	for _, tc := range []struct{ name, call, want string }{
		{"a line in two files once", "faults 2027-01-01T10:00:00Z one.test '" + dir + "/all' '" + dir + "/new' '" + dir + "/absent'",
			"1 2027-01-01T10:00:05Z 2027-01-01T10:00:05Z director notices that the domain moved\n" +
				"1 2027-01-01T10:00:20Z 2027-01-01T10:00:20Z waits for the join that ran out\n"},
		{"before the delete, or another domain", "faults 2027-01-01T10:00:00Z one.test '" + dir + "/clean'", ""},
		{"joined, past midnight", "join '" + dir + "/joined'", "2027-01-01T23:59:59.900000000Z 2027-01-02T00:00:00.150000000Z 250\n"},
		{"not joined", "join '" + dir + "/waits'", "2027-01-01T23:59:59.900000000Z none none\n"},
	} {
		if got := runFuncs(t, funcs, "survival_director_"+tc.call); got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
	}
}

// What the client closed itself and what a live server refused are no broken
// sessions; the errors are the driver's own texts.
func TestSurvivalSortsTheSessionsTheClientsLost(t *testing.T) {
	const broken, login, refused, left = "sessions broken", "logins refused", "commands refused", "sessions left by the client over its own count"
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_sessions_dropped")
	for _, tc := range []struct{ msg, command, err, want string }{
		{"imap: session dropped, the client logs in again", "APPEND", `imap: read after \"APPEND\": EOF`, broken},
		{"imap: session dropped, the client logs in again", "SEARCH", `imap: write: broken pipe`, broken},
		{"imap idle: stream ended, the client opens it again", "IDLE stream", `imap: IDLE: EOF`, broken},
		{"imap: session dropped, the client logs in again", "FETCH", `imap: FETCH: a7 NO [UNAVAILABLE] Server restarted`, broken},
		{"imap: session dropped, the client logs in again", "SEARCH", `imap: SEARCH: a7 NO Mailbox is still being indexed`, refused},
		{"imap: session dropped, the client logs in again", "LOGIN", `imap: LOGIN: a1 NO [UNAVAILABLE] no backend`, login},
		{"imap: session dropped, the client logs in again", "connect", `dial tcp: connection refused`, login},
		{"imap: session dropped, the client logs in again", "EXPUNGE", `imap: INBOX reports 6 messages, this client added 13 to the 87 it last saw`, left},
	} {
		f := filepath.Join(t.TempDir(), "job.log")
		write(t, f, `{"time":"2027-01-01T10:00:00.5Z","msg":"loadtest: starting"}`+"\n"+
			`{"time":"2027-01-01T10:00:01.5Z","level":"INFO","msg":"`+tc.msg+`","client":1,"user":"u1@one.test","command":"`+tc.command+`","err":"`+tc.err+`","at":"2027-01-01T10:00:01Z"}`+"\n")
		want := "1 2027-01-01T10:00:01Z 2027-01-01T10:00:01Z " + tc.want + "\n"
		if got := runFuncs(t, funcs, `survival_sessions_dropped '`+f+`'`); got != want {
			t.Errorf("%s: %q, want %q", tc.err, got, want)
		}
	}
}

func TestSurvivalMeasuresHowLongALoginWaited(t *testing.T) {
	auth := func(at, user, sid, result string) string {
		return `{"time":"2027-01-01T` + at + `Z","msg":"login: auth","user":"` + user + `","sid":"` + sid + `","result":"` + result + `"}` + "\n"
	}
	routed := func(at, sid string) string {
		return `{"time":"2027-01-01T` + at + `Z","msg":"login: session routed","sid":"` + sid + `","result":"ok"}` + "\n"
	}
	log := auth("09:59:58.0", "u26@one.test", "s0", "ok") + routed("09:59:58.9", "s0") +
		auth("10:00:01.0", "u26@one.test", "s1", "ok") + routed("10:00:01.2", "s1") +
		auth("10:00:59.9", "u30@one.test", "s2", "ok") + routed("10:01:00.4", "s2") +
		auth("10:00:03.0", "u27@one.test", "s3", "ok") + // never sent on
		auth("10:00:04.0", "u27@one.test", "s4", "fail") +
		auth("10:00:05.0", "u31@one.test", "s5", "ok") + auth("10:00:05.0", "u26@two.test", "s6", "ok")
	f := filepath.Join(t.TempDir(), "login.log")
	write(t, f, log)
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_login_waits")
	for _, tc := range []struct{ name, from, to, want string }{
		{"after", "2027-01-01T10:00:00Z", "", "3 1 500 2027-01-01T10:00:59.9Z u30@one.test\n"},
		{"before", "2027-01-01T09:00:00Z", "2027-01-01T10:00:00Z", "1 0 900 2027-01-01T09:59:58.0Z u26@one.test\n"},
		{"none", "2027-01-01T11:00:00Z", "", "0 0 0 none none\n"},
	} {
		if got := runFuncs(t, funcs, `survival_login_waits '`+f+`' 26 30 one.test '`+tc.from+`' '`+tc.to+`'`); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Each fault of a run that deleted a director fails it alone.
func TestSurvivalFailsADirectorRunOnEachFault(t *testing.T) {
	const ok = "one.test=10.0.0.1"
	good := map[string]string{
		"sessions-dropped.txt": "2 x y commands refused\n3 x y sessions left by the client over its own count\n",
		"imap-login.log":       "no json line\n" + `{"time":"2027-01-01T09:59:00Z","msg":"login: auth"}` + "\n",
		"places.txt":           "28 a " + ok + "\n28 b " + ok + "\n40 a " + ok + "\n40 n " + ok + "\n",
		"lookups.txt":          "31 n 0\n32 b 9\n",
		"director.log":         "", "director-deleted.log": "", "director-new.log": "",
	}
	const ranOut = `{"time":"2027-01-01T10:00:20Z","msg":"director: no seed answered a join in join_ready_wait, serving"}` + "\n"
	for _, tc := range []struct{ name, file, body, waits, join, want string }{
		{"clean", "", "", "", "", ""},
		{"a broken session", "sessions-dropped.txt", "1 x y sessions broken\n", "", "", "1 x y sessions broken\n"},
		{"a refused login", "sessions-dropped.txt", "1 x y logins refused\n", "", "", "1 x y logins refused\n"},
		{"a login not sent on", "", "", "9 2 5 t u", "", "2 - - logins accepted and not sent to a backend\n"},
		{"no login", "", "", "0 0 0 none none", "", "1 - - missing login after the delete\n"},
		{"the login log rotated", "imap-login.log", `{"time":"2027-01-01T10:00:01Z","msg":"x"}` + "\n", "", "", "1 - - imap-login log that starts after the delete\n"},
		{"no login log", "imap-login.log", "", "", "", "1 - - imap-login log that starts after the delete\n"},
		{"the directors differ", "places.txt", good["places.txt"] + "41 a " + ok + "\n41 n one.test=none\n", "", "",
			"1 41s 41s samples in which the directors differ\n1 41s 41s samples with a user or domain that moved\n"},
		{"a login before Ready", "lookups.txt", "31 n 0\n32 n 2\n33 n 3\n", "", "", "2 32s 33s samples with logins answered by the new director before it was Ready\n"},
		{"the join ran out, old log", "director-deleted.log", ranOut, "", "", "1 2027-01-01T10:00:20Z 2027-01-01T10:00:20Z waits for the join that ran out\n"},
		{"the join ran out, new log", "director-new.log", ranOut, "", "", "1 2027-01-01T10:00:20Z 2027-01-01T10:00:20Z waits for the join that ran out\n"},
		{"never joined", "", "", "", "t none none", "1 - - new director that did not join the ring\n"},
	} {
		dir := t.TempDir()
		for name, body := range good {
			if name == tc.file {
				body = tc.body
			}
			write(t, filepath.Join(dir, name), body)
		}
		if tc.waits == "" {
			tc.waits = "9 0 5 t u"
		}
		if tc.join == "" {
			tc.join = "t t 50"
		}
		funcs := scriptFuncs(t, "survival-lib.sh", "survival_places_wrong", "survival_early_logins", "survival_director_faults") + "\n" +
			scriptFuncs(t, "survival-imap.sh", "survival_director_verdict")
		got := runFuncs(t, funcs, `survival_director_verdict '`+dir+`' 30 2 n 2027-01-01T10:00:00Z one.test '`+tc.waits+`' '`+tc.join+`'`)
		if got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, strings.TrimSpace(got), tc.want)
		}
	}
}
