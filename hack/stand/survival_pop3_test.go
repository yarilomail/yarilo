package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const pop3Summary = `{"time":"2026-12-29T10:00:00Z","level":"INFO","msg":"loadtest: done"}
{
  "durationSeconds": 180.2,
  "commands": {
    "PASS": {"count": LOGINS, "errors": LOGINERR, "cancelled": 0, "maxMs": 20.3},
    "RETR": {"count": 60, "errors": 1, "cancelled": 0, "firstError": "pop3: read: EOF", "maxMs": 3100.5},
    "RETR check": {"count": 30, "errors": RWRONG, "cancelled": 0, "firstError": "pop3: the second RETR 3 (3.1) answered other bytes than the first: wrong answer", "maxMs": 0},
    "STAT check": {"count": 30, "errors": 0, "cancelled": 0, "maxMs": 0},
    "QUIT": {"count": 5, "errors": 0, "cancelled": 0, "maxMs": 40.1},
    "QUIT check": {"count": 5, "errors": QWRONG, "cancelled": 0, "maxMs": 80.2},
    "DELE": {"count": 15, "errors": 0, "cancelled": 0, "maxMs": 12.1}
  },
  "errors": 4
}
`

func pop3Funcs(t *testing.T) string {
	t.Helper()
	return scriptFuncs(t, "survival-lib.sh", "survival_rows", "survival_wrong") + "\n" +
		scriptFuncs(t, "survival-pop3.sh", "survival_pop3_report", "survival_pop3_expect", "survival_pop3_found", "survival_pop3_marks", "survival_pop3_verdict")
}

// The verdict fails a run that hung, left no summary, did not log every client
// in, got any wrong answer, or has an account whose messages or read marks do
// not match, or none checked; the report counts the lost sessions from the
// log, the command errors and, apart, the wrong answers.
func TestSurvivalPOP3ReportAndVerdict(t *testing.T) {
	dir := t.TempDir()
	lost := `{"time":"2026-12-29T10:00:31Z","level":"INFO","msg":"pop3: session lost, the client logs in again","client":1,"command":"RETR"}` + "\n"
	match := "u1@d.test messages 30 (want 30) read 10 (want 10)\nread marks and messages: 5 of 5 accounts match\n"
	for _, tc := range []struct {
		name, logins, loginErr, retrWrong, quitWrong, marks, result, want string
		summary                                                           bool
	}{
		{"passes", "11", "0", "0", "0", match, "succeeded", "", true},
		{"a client never logged in", "5", "1", "0", "0", match, "succeeded", "4 logins for 5 clients", true},
		{"failed on errors only", "11", "0", "0", "0", match, "failed", "", true},
		{"a wrong RETR", "11", "0", "1", "0", match, "failed", "wrong answers: 1", true},
		{"wrong answers", "11", "0", "1", "2", match, "failed", "wrong answers: 3", true},
		{"an account that does not match", "11", "0", "0", "0", "u1@d.test messages 29 (want 30) read 10 (want 10) MISMATCH\nread marks and messages: 4 of 5 accounts match\n", "succeeded", "accounts that do not match: 1 of 5", true},
		{"no account checked", "11", "0", "0", "0", "read marks and messages: 0 of 0 accounts match\n", "succeeded", "no account checked", true},
		{"no marks", "11", "0", "0", "0", "", "succeeded", "no account checked", true},
		{"a wrong answer and an account that does not match", "11", "0", "1", "0", "read marks and messages: 3 of 5 accounts match\n", "failed", "wrong answers: 1; accounts that do not match: 2 of 5", true},
		{"no summary", "11", "0", "0", "0", match, "failed", "job failed without a summary", false},
		{"hung", "11", "0", "0", "0", match, "hung", "job hung", false},
	} {
		log := filepath.Join(dir, tc.name+".log")
		body := strings.NewReplacer("LOGINS", tc.logins, "LOGINERR", tc.loginErr, "RWRONG", tc.retrWrong, "QWRONG", tc.quitWrong).Replace(pop3Summary)
		body = lost + body[:strings.Index(body, "\n")+1] + expand(body[strings.Index(body, "\n")+1:])
		if !tc.summary {
			body = lost + body[len(lost):len(lost)+strings.Index(body[len(lost):], "\n")+1]
		}
		if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(log+".marks", []byte(tc.marks), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runFuncs(t, pop3Funcs(t), `survival_rows '`+log+`' > '`+log+`.rows'
printf '[%s]' "$(survival_pop3_verdict `+tc.result+` 5 '`+log+`.rows' '`+log+`.marks')"`)
		if got != "["+tc.want+"]" {
			t.Errorf("%s: verdict %s, want [%s]", tc.name, got, tc.want)
		}
	}
	log := filepath.Join(dir, "wrong answers.log")
	got := runFuncs(t, pop3Funcs(t), `survival_pop3_report '`+log+`.rows' '`+log+`'`)
	want := "sessions lost: 1\n" +
		"command errors: 1 (RETR 1)\n" +
		"wrong answers: 3 (RETR check 1, QUIT check 2)\n"
	if got != want {
		t.Errorf("report:\n%s\nwant:\n%s", got, want)
	}
}

// The expectation per account: a QUIT removes what its session deleted, a
// session with no QUIT removes nothing, and what any session retrieved and no
// QUIT removed stays read, counted once.
func TestSurvivalPOP3Expectation(t *testing.T) {
	log := filepath.Join(t.TempDir(), "job.log")
	lines := `{"msg":"pop3: held session ended","client":0,"user":"u76@d00002.test","quit":true,"retrieved":"1.1,2.1,3.1,4.1","deleted":"2.1,4.1"}
{"msg":"pop3: held session ended","client":0,"user":"u76@d00002.test","quit":false,"retrieved":"1.1,3.1,5.1","deleted":"5.1"}
{"msg":"pop3: held session ended","client":1,"user":"u77@d00002.test","quit":true,"retrieved":"","deleted":""}
{"msg":"pop3: session lost, the client logs in again","client":0,"user":"u76@d00002.test","quit":true,"deleted":"9.1"}
`
	if err := os.WriteFile(log, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runFuncs(t, pop3Funcs(t), `survival_pop3_expect '`+log+`'`)
	want := "u76@d00002.test 2 3\nu77@d00002.test 0 0\n"
	if got != want {
		t.Errorf("expectation %q, want %q", got, want)
	}
}

// IMAP's answer gives the messages and the read ones; the marks line names
// each account that differs from the expectation.
func TestSurvivalPOP3Marks(t *testing.T) {
	for _, tc := range []struct{ name, answer, want string }{
		{"some read", "* 38 EXISTS\n* OK [UIDVALIDITY 1]\nb OK\n* SEARCH 1 4 9\nc OK\n", "38 3\n"},
		{"none read", "* 40 EXISTS\n* SEARCH\nc OK\n", "40 0\n"},
		{"login refused", "a NO [AUTHENTICATIONFAILED]\n", "0 0\n"},
	} {
		if got := runFuncs(t, pop3Funcs(t), "printf '"+strings.ReplaceAll(tc.answer, "\n", `\n`)+"' | survival_pop3_found"); got != tc.want {
			t.Errorf("%s: found %q, want %q", tc.name, got, tc.want)
		}
	}
	dir := t.TempDir()
	expect, found := filepath.Join(dir, "expect.txt"), filepath.Join(dir, "found.txt")
	if err := os.WriteFile(expect, []byte("u76@d00002.test 2 3\nu77@d00002.test 0 0\nu79@d00002.test 2 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(found, []byte("u76@d00002.test 38 3\nu77@d00002.test 40 1\nu78@d00002.test 40 0\nu79@d00002.test 40 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runFuncs(t, pop3Funcs(t), `survival_pop3_marks '`+expect+`' '`+found+`' 40`)
	want := "u76@d00002.test messages 38 (want 38) read 3 (want 3)\n" +
		"u77@d00002.test messages 40 (want 40) read 1 (want 0) MISMATCH\n" +
		"u78@d00002.test messages 40 (want 40) read 0 (want 0)\n" +
		"u79@d00002.test messages 40 (want 38) read 0 (want 0) MISMATCH\n" +
		"read marks and messages: 2 of 4 accounts match\n"
	if got != want {
		t.Errorf("marks:\n%s\nwant:\n%s", got, want)
	}
}

// The job is rendered from hack/loadtest/pop3-job.yaml by the script's own
// sed: a Job whose loadtest args carry the held run's flags, once each, and
// no -uidl.
func TestSurvivalPOP3RendersTheJob(t *testing.T) {
	raw, err := os.ReadFile("survival-pop3.sh")
	if err != nil {
		t.Fatal(err)
	}
	render := regexp.MustCompile(`(?ms)^sed -e "/\^        # /d" -e "/- -uidl\$/d".*?> "\$OUT/job.yaml"$`).FindString(string(raw))
	if render == "" {
		t.Fatal("survival-pop3.sh has no job render")
	}
	out := t.TempDir()
	vars := `OUT='` + out + `' REPO='` + filepath.Join("..", "..") + `' JOB=yarilo-survival-pop3 from=76 to=80 dom=d00002.test accounts=5 SURV_CLIENTS=5 SURV_DURATION=180 SURV_RETR=10 SURV_HOLD=60 SURV_PACE=1s SURV_MAX_ERRORS_IN_ROW=0 SURV_CLIENT_TIMEOUT=150`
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
	if doc.Kind != "Job" || doc.Metadata.Name != "yarilo-survival-pop3" || len(doc.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("rendered job shape: kind %q name %q containers %d", doc.Kind, doc.Metadata.Name, len(doc.Spec.Template.Spec.Containers))
	}
	got := doc.Spec.Template.Spec.Containers[0].Args
	args := map[string]int{}
	for _, a := range got {
		args[strings.SplitN(a, "=", 2)[0]]++
	}
	for _, a := range []string{"-protocol=pop3", "-users=u76@d00002.test:5", "-concurrency=5", "-duration=180s", "-retr=10",
		"-hold=60s", "-pace=1s", "-delete", "-json", "-interval=0", "-timeout=150s", "-max-errors-in-row=0", "-password-env=SANDBOX_PASSWORD"} {
		if !strings.Contains("\x00"+strings.Join(got, "\x00")+"\x00", "\x00"+a+"\x00") {
			t.Errorf("rendered args lack %q: %q", a, got)
		}
		if n := args[strings.SplitN(a, "=", 2)[0]]; n != 1 {
			t.Errorf("%s appears %d times", a, n)
		}
	}
	if args["-uidl"] != 0 {
		t.Errorf("-uidl left in: %q", got)
	}
}
