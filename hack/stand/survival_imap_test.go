package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const imapSummary = `{"time":"2026-12-27T10:00:00Z","level":"INFO","msg":"loadtest: done"}
{
  "durationSeconds": 180.2,
  "commands": {
    "FETCH": {"count": 900, "errors": 2, "cancelled": 0, "firstError": "imap: read after \"FETCH 1:20 (UID FLAGS RFC822.SIZE)\": EOF", "maxMs": 3100.5},
    "IDLE count": {"count": 40, "errors": SHRANK, "cancelled": 0, "maxMs": 0},
    "IDLE done": {"count": 64, "errors": 0, "cancelled": 0, "maxMs": 12.1},
    "IDLE open": {"count": OPENS, "errors": OPENERR, "cancelled": 0, "maxMs": 40.2},
    "IDLE stream": {"count": 3, "errors": 3, "cancelled": 0, "maxMs": 31000.4},
    "LOGIN": {"count": 11, "errors": 0, "cancelled": 0, "maxMs": 20.3},
    "STORE": {"count": 400, "errors": 1, "cancelled": 0, "maxMs": 80.1}
  },
  "errors": 6
}
`

func imapFuncs(t *testing.T) string {
	t.Helper()
	return scriptFuncs(t, "survival-lib.sh", "survival_rows", "survival_resume_window", "survival_resumes") + "\n" +
		scriptFuncs(t, "survival-imap.sh", "survival_imap_report", "survival_imap_verdict")
}

// The summary of the real loadtest is one key per line; this one is compact.
func expand(s string) string {
	s = strings.ReplaceAll(s, `{"count"`, "{\n      \"count\"")
	for _, k := range []string{"errors", "cancelled", "firstError", "maxMs"} {
		s = strings.ReplaceAll(s, `, "`+k+`"`, ",\n      \""+k+`"`)
	}
	s = strings.ReplaceAll(s, `"commands": {`+"\n    ", `"commands": {`+"\n    ")
	return regexp.MustCompile(`\}(,?)\n`).ReplaceAllString(s, "\n    }$1\n")
}

const (
	lostSkip = "7 2027-01-01T15:03:51Z 2027-01-01T15:03:51Z messages skipped by indexing\n"
	lostPass = "1 2027-01-01T15:03:52Z 2027-01-01T15:03:52Z index passes dropped\n"
)

// A message is counted once however many logs and tries name it, a pass each
// time it is dropped, and what came before the load start not at all.
func TestSurvivalCountsWhatTheIndexLeftOut(t *testing.T) {
	dir := t.TempDir()
	skip := func(at, user, uid string) string {
		return `[pod/b/yarilo-fts] {"time":"2027-01-01T` + at + `.1Z","level":"WARN","msg":"fts: message skipped, its content will not be searchable until a rescan","service":"fts","job_id":1,"user":"` +
			user + `","folder":"INBOX","uid":` + uid + `,"reason":"other","err":"xapian: DatabaseLockError"}` + "\n"
	}
	drop := func(at, why string) string {
		return `[pod/b/yarilo-fts] {"time":"2027-01-01T` + at + `.2Z","level":"WARN","msg":"fts: index job dropped after repeated ` + why + `","user":"u1@d.test","folder":"INBOX"}` + "\n"
	}
	newUID := func(at, user string) string {
		return `[pod/b/yarilo-imap] {"time":"2027-01-01T` + at + `.3Z","level":"WARN","msg":"maildir: a listed file still has no record under its uid, left by an expunge whose file stayed or by a reconcile that stopped before its records; it takes a new uid","user":"` + user + `","folder":"INBOX","was_uid":7}` + "\n"
	}
	other := `{"time":"2027-01-01T15:00:09.1Z","msg":"fts: index job deferred, mailbox is locked","user":"u1@d.test"}` + "\n"
	one := skip("14:59:59", "u1@d.test", "1") + skip("15:00:01", "u1@d.test", "7") + skip("15:00:02", "u1@d.test", "7") + other
	two := skip("15:00:01", "u1@d.test", "7") + skip("15:00:03", "u2@d.test", "7") +
		drop("15:00:04", "lock contention") + drop("15:00:05", "write errors") +
		newUID("14:59:58", "u1@d.test") + newUID("15:00:06", "u1@d.test") + newUID("15:00:07", "u2@d.test")
	write(t, filepath.Join(dir, "one.log"), one)
	write(t, filepath.Join(dir, "two.log"), two)
	write(t, filepath.Join(dir, "clean.log"), other)
	funcs := scriptFuncs(t, "survival-lib.sh", "survival_fts_lost")
	for _, tc := range []struct{ name, files, want string }{
		{"lost", "'" + dir + "/one.log' '" + dir + "/two.log'",
			"2 2027-01-01T15:00:04Z 2027-01-01T15:00:05Z index passes dropped\n" +
				"2 2027-01-01T15:00:06Z 2027-01-01T15:00:07Z messages given a new UID\n" +
				"2 2027-01-01T15:00:01Z 2027-01-01T15:00:03Z messages skipped by indexing\n"},
		{"nothing lost", "'" + dir + "/clean.log' '" + dir + "/absent.log'", ""},
	} {
		if got := runFuncs(t, funcs, "survival_fts_lost 2027-01-01T15:00:00Z "+tc.files); got != tc.want {
			t.Errorf("%s: got\n%s\nwant\n%s", tc.name, got, tc.want)
		}
	}
}

// The domain goes to the backend that does not hold it; a move the director did
// not make, or no second backend, fails the run.
func TestSurvivalMovesTheDomainToTheOtherBackend(t *testing.T) {
	const pods = "yarilo-backend-0 9/9 Running 0 1m 10.0.0.1 n\\nyarilo-backend-1 9/9 Running 0 1m 10.0.0.2 n\\n"
	for _, tc := range []struct{ name, pods, moved, want string }{
		{"moved", pods, "true", "10.0.0.2\nrc=0\n"},
		{"already there", pods, "false", `one.test did not move to 10.0.0.2: {"to": "10.0.0.2", "moved": "false"} ` + "\nrc=1\n"},
		{"one backend", "yarilo-backend-0 9/9 Running 0 1m 10.0.0.1 n\\n", "true", "no other backend than yarilo-backend-0\nrc=1\n"},
	} {
		fake := `kube() { case "$*" in
  "get pods -l app.kubernetes.io/component=backend -o wide --no-headers") printf '` + tc.pods + `' ;;
  "exec dir-0 -- yarctl -O json director domains move one.test 10.0.0.2") echo '{"to": "10.0.0.2", "moved": "` + tc.moved + `"}' ;;
  *) echo "unexpected kube $*" ;; esac; }
`
		got := runFuncs(t, scriptFuncs(t, "survival-lib.sh", "survival_move"),
			fake+`rc=0; survival_move dir-0 one.test yarilo-backend-0 || rc=$?; echo "rc=$rc"`)
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSurvivalIMAPReportAndVerdict(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, opens, openErr, shrank, result, want string
		summary                                    bool
		lost                                       string
	}{
		{"passes", "11", "0", "0", "succeeded", "", true, ""},
		{"a failed open", "8", "1", "0", "succeeded", "7 IDLE opens for 8 IDLE clients", true, ""},
		{"failed on errors only", "11", "0", "1", "failed", "", true, ""},
		{"no summary", "11", "0", "0", "failed", "job failed without a summary", false, ""},
		{"hung", "11", "0", "0", "hung", "job hung", false, ""},
		{"a skipped message", "11", "0", "0", "succeeded", "7 messages skipped by indexing", true, lostSkip},
		{"both, and a failed open", "8", "1", "0", "succeeded",
			"7 IDLE opens for 8 IDLE clients; 1 index passes dropped; 7 messages skipped by indexing", true, lostPass + lostSkip},
	} {
		log := filepath.Join(dir, tc.name+".log")
		body := strings.NewReplacer("OPENS", tc.opens, "OPENERR", tc.openErr, "SHRANK", tc.shrank).Replace(imapSummary)
		body = body[:strings.Index(body, "\n")+1] + expand(body[strings.Index(body, "\n")+1:])
		if !tc.summary {
			body = body[:strings.Index(body, "\n")+1]
		}
		write(t, log+".lost", tc.lost)
		if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runFuncs(t, imapFuncs(t), `survival_rows '`+log+`' > '`+log+`.rows'
printf '[%s]' "$(survival_imap_verdict `+tc.result+` 8 '`+log+`.rows' '`+log+`.lost')"`)
		if got != "["+tc.want+"]" {
			t.Errorf("%s: verdict %s, want [%s]", tc.name, got, tc.want)
		}
	}
	got := runFuncs(t, imapFuncs(t), `survival_imap_report '`+filepath.Join(dir, "failed on errors only.log.rows")+`' 8 8`)
	want := "mix sessions logged in again: 3\n" +
		"IDLE sessions opened again: 3, ended by the server: 3\n" +
		"IDLE counts that fell with no EXPUNGE: 1\n" +
		"command errors: 3 (FETCH 2, STORE 1)\n"
	if got != want {
		t.Errorf("report:\n%s\nwant:\n%s", got, want)
	}
}

func TestSurvivalIMAPReadsTheResumeWindow(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"set", "login:\n  backend_resume_window: 120\n  backend_user_timeout: 20\n", "120"},
		{"off", "login:\n  backend_resume_window: 0\n", "0"},
		{"absent", "login:\n  backend_dial_timeout: 5\n", ""},
	} {
		if got := runFuncs(t, imapFuncs(t), "printf '%s' '"+tc.yaml+"' | survival_resume_window"); strings.TrimSpace(got) != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSurvivalIMAPPrintsTheResumeLines(t *testing.T) {
	log := filepath.Join(t.TempDir(), "imap-login.log")
	body := `{"time":"2026-12-27T10:00:31Z","level":"INFO","msg":"login: session resumed","user":"u26@d00001.test","session":"s1","backend":"10.1.0.9:143"}
{"time":"2026-12-27T10:00:32Z","level":"INFO","msg":"login: session not resumed","user":"u27@d00001.test","session":"s2","reason":"view_open","err":"x"}
{"time":"2026-12-27T10:00:33Z","level":"INFO","msg":"login: resume refused","user":"u28@d00001.test","session":"s3","reason":"password","err":"y"}
{"time":"2026-12-27T10:00:34Z","level":"INFO","msg":"login: auth","user":"u26@d00001.test"}
`
	if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "2026-12-27T10:00:31Z session resumed u26@d00001.test\n" +
		"2026-12-27T10:00:32Z session not resumed u27@d00001.test view_open\n" +
		"2026-12-27T10:00:33Z resume refused u28@d00001.test password\n"
	if got := runFuncs(t, imapFuncs(t), "survival_resumes '"+log+"'"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	empty := filepath.Join(t.TempDir(), "none.log")
	if err := os.WriteFile(empty, []byte(`{"msg":"login: auth"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runFuncs(t, imapFuncs(t), "survival_resumes '"+empty+"'"); got != "" {
		t.Errorf("no resume lines: got %q", got)
	}
}

// The job is rendered from hack/loadtest/imap-job.yaml by the script's own sed:
// it must stay a Job whose loadtest args carry the run's flags, once each.
func TestSurvivalIMAPRendersTheJob(t *testing.T) {
	raw, err := os.ReadFile("survival-imap.sh")
	if err != nil {
		t.Fatal(err)
	}
	render := regexp.MustCompile(`(?ms)^sed -e "/- -max-errors-in-row=/d".*?> "\$OUT/job.yaml"$`).FindString(string(raw))
	if render == "" {
		t.Fatal("survival-imap.sh has no job render")
	}
	out := t.TempDir()
	vars := `OUT='` + out + `' REPO='` + filepath.Join("..", "..") + `' from=26 to=30 dom=d00001.test SURV_CLIENTS=8 SURV_DURATION=180 SURV_FILL=100 SURV_MIX=append=20,logout=0 SURV_MAX_ERRORS_IN_ROW=0 SURV_IDLE=8 SURV_IDLE_REFRESH=20s SURV_CLIENT_TIMEOUT=150`
	runFuncs(t, "", vars+"\n"+render)
	job, err := os.ReadFile(filepath.Join(out, "job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kind     string
		Metadata struct{ Name string }
		Spec     struct {
			Template struct {
				Spec struct {
					Containers []struct{ Args []string }
				}
			}
		}
	}
	if err := yaml.Unmarshal(job, &doc); err != nil {
		t.Fatalf("rendered job: %v\n%s", err, job)
	}
	if doc.Kind != "Job" || doc.Metadata.Name != "yarilo-survival-imap" || len(doc.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("rendered job shape: kind %q name %q containers %d", doc.Kind, doc.Metadata.Name, len(doc.Spec.Template.Spec.Containers))
	}
	args := map[string]int{}
	for _, a := range doc.Spec.Template.Spec.Containers[0].Args {
		args[strings.SplitN(a, "=", 2)[0]]++
		if strings.HasPrefix(a, "-mailboxes-per-user") {
			t.Errorf("arg %q left in", a)
		}
	}
	for _, a := range []string{"-users=u26@d00001.test:5", "-concurrency=8", "-duration=180s", "-msgs=100", "-json", "-mailboxes=INBOX", "-profile=append=20,logout=0", "-idle=8", "-idle-refresh=20s", "-timeout=150s", "-max-errors-in-row=0", "-protocol=imap"} {
		if !strings.Contains("\x00"+strings.Join(doc.Spec.Template.Spec.Containers[0].Args, "\x00")+"\x00", "\x00"+a+"\x00") {
			t.Errorf("rendered args lack %q", a)
		}
		if n := args[strings.SplitN(a, "=", 2)[0]]; n != 1 {
			t.Errorf("%s appears %d times", a, n)
		}
	}
}
