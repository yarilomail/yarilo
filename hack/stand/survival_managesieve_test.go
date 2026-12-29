package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const sieveSummary = `{"time":"2026-12-29T10:00:00Z","level":"INFO","msg":"loadtest: done"}
{
  "durationSeconds": 180.2,
  "commands": {
    "AUTHENTICATE": {"count": LOGINS, "errors": LOGINERR, "cancelled": 0, "maxMs": 20.3},
    "GETSCRIPT": {"count": 900, "errors": 0, "cancelled": 0, "maxMs": 3100.5},
    "GETSCRIPT check": {"count": 900, "errors": WRONG, "cancelled": 0, "firstError": "managesieve: GETSCRIPT loadtest-0-1 answered other content than this client stored (300 bytes): wrong answer", "maxMs": 0},
    "LISTSCRIPTS check": {"count": 400, "errors": 0, "cancelled": 0, "maxMs": 0},
    "PUTSCRIPT": {"count": 500, "errors": 3, "cancelled": 0, "firstError": "managesieve: PUTSCRIPT: refused: NO (TRYLATER) \"later\"", "maxMs": 140.2},
    "SETACTIVE": {"count": 200, "errors": 1, "cancelled": 0, "maxMs": 12.1},
    "TRYLATER done": {"count": 2, "errors": 0, "cancelled": 0, "maxMs": 0},
    "TRYLATER not done": {"count": 1, "errors": 0, "cancelled": 0, "maxMs": 0}
  },
  "errors": 6
}
`

func sieveFuncs(t *testing.T) string {
	t.Helper()
	return scriptFuncs(t, "survival-lib.sh", "survival_rows", "survival_wrong") + "\n" +
		scriptFuncs(t, "survival-managesieve.sh", "survival_sieve_report", "survival_sieve_verdict")
}

// The verdict fails a run that hung, left no summary, did not log every client
// in or got any wrong answer; the report counts the logins again, the errors
// of the commands apart from the wrong answers, and the TRYLATER outcomes.
func TestSurvivalManageSieveReportAndVerdict(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, logins, loginErr, wrong, result, want string
		summary                                     bool
	}{
		{"passes", "11", "0", "0", "succeeded", "", true},
		{"a client never logged in", "8", "1", "0", "succeeded", "7 logins for 8 clients", true},
		{"failed on errors only", "11", "0", "0", "failed", "", true},
		{"one wrong answer", "11", "0", "1", "failed", "wrong answers: 1", true},
		{"two wrong answers", "11", "0", "2", "failed", "wrong answers: 2", true},
		{"a client never logged in and a wrong answer", "8", "1", "1", "failed", "7 logins for 8 clients; wrong answers: 1", true},
		{"no summary", "11", "0", "0", "failed", "job failed without a summary", false},
		{"hung", "11", "0", "0", "hung", "job hung", false},
	} {
		log := filepath.Join(dir, tc.name+".log")
		body := strings.NewReplacer("LOGINS", tc.logins, "LOGINERR", tc.loginErr, "WRONG", tc.wrong).Replace(sieveSummary)
		body = body[:strings.Index(body, "\n")+1] + expand(body[strings.Index(body, "\n")+1:])
		if !tc.summary {
			body = body[:strings.Index(body, "\n")+1]
		}
		if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runFuncs(t, sieveFuncs(t), `survival_rows '`+log+`' > '`+log+`.rows'
printf '[%s]' "$(survival_sieve_verdict `+tc.result+` 8 '`+log+`.rows')"`)
		if got != "["+tc.want+"]" {
			t.Errorf("%s: verdict %s, want [%s]", tc.name, got, tc.want)
		}
	}
	got := runFuncs(t, sieveFuncs(t), `survival_sieve_report '`+filepath.Join(dir, "two wrong answers.log.rows")+`' 8`)
	want := "sessions logged in again: 3\n" +
		"command errors: 4 (PUTSCRIPT 3, SETACTIVE 1)\n" +
		"wrong answers: 2 (GETSCRIPT check 2)\n" +
		"TRYLATER: 2 done, 1 not done\n"
	if got != want {
		t.Errorf("report:\n%s\nwant:\n%s", got, want)
	}
}

// The job is rendered from hack/loadtest/managesieve-job.yaml by the script's
// own sed: it must stay a Job whose loadtest args carry the run's flags, once
// each, with and without a mix.
func TestSurvivalManageSieveRendersTheJob(t *testing.T) {
	raw, err := os.ReadFile("survival-managesieve.sh")
	if err != nil {
		t.Fatal(err)
	}
	render := regexp.MustCompile(`(?ms)^extra=.*?> "\$OUT/job.yaml"$`).FindString(string(raw))
	if render == "" {
		t.Fatal("survival-managesieve.sh has no job render")
	}
	for _, tc := range []struct {
		name, mix string
		want      []string
	}{
		{"default mix", "", nil},
		{"a mix", "put=1,get=1", []string{"-profile=put=1,get=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			vars := `OUT='` + out + `' REPO='` + filepath.Join("..", "..") + `' JOB=yarilo-survival-managesieve from=31 to=35 dom=d00001.test SURV_CLIENTS=8 SURV_DURATION=180 SURV_SCRIPTS=3 SURV_MIX='` + tc.mix + `' SURV_MAX_ERRORS_IN_ROW=0 SURV_CLIENT_TIMEOUT=150`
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
			if doc.Kind != "Job" || doc.Metadata.Name != "yarilo-survival-managesieve" || len(doc.Spec.Template.Spec.Containers) != 1 {
				t.Fatalf("rendered job shape: kind %q name %q containers %d", doc.Kind, doc.Metadata.Name, len(doc.Spec.Template.Spec.Containers))
			}
			got := doc.Spec.Template.Spec.Containers[0].Args
			args := map[string]int{}
			for _, a := range got {
				args[strings.SplitN(a, "=", 2)[0]]++
			}
			want := append([]string{"-protocol=managesieve", "-starttls", "-insecure", "-users=u31@d00001.test:5", "-concurrency=8", "-duration=180s",
				"-scripts=3", "-json", "-interval=0", "-timeout=150s", "-max-errors-in-row=0", "-password-env=SANDBOX_PASSWORD"}, tc.want...)
			for _, a := range want {
				if !strings.Contains("\x00"+strings.Join(got, "\x00")+"\x00", "\x00"+a+"\x00") {
					t.Errorf("rendered args lack %q: %q", a, got)
				}
				if n := args[strings.SplitN(a, "=", 2)[0]]; n != 1 {
					t.Errorf("%s appears %d times", a, n)
				}
			}
			if tc.mix == "" && args["-profile"] != 0 {
				t.Errorf("a -profile with no mix: %q", got)
			}
		})
	}
}
