package stand

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// page is one imap-login /metrics page as the Go client writes it.
func page(cpu, logins, sessions, compressed, sys, released, limit, refused, in, out float64) string {
	return fmt.Sprintf(`# HELP process_cpu_seconds_total Total user and system CPU time spent in seconds.
# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total %g
go_memstats_sys_bytes %g
go_memstats_heap_released_bytes %g
go_gc_gomemlimit_bytes %g
yarilo_login_result_total{protocol="imap",result="ok"} %g
yarilo_login_result_total{protocol="imap",result="auth_failed"} 7
yarilo_login_sessions{protocol="imap"} %g
yarilo_login_compress_sessions{protocol="imap"} %g
yarilo_login_compress_refused_total{protocol="imap",reason="memory"} %g
yarilo_login_compress_refused_total{protocol="imap",reason="active"} 3
yarilo_login_compress_bytes_total{direction="in",protocol="imap"} %g
yarilo_login_compress_bytes_total{direction="out",protocol="imap"} %g
`, cpu, sys, released, limit, logins, sessions, compressed, refused, in, out)
}

// The report sums the two imap-login pods, prices a login and a compressed
// session at each second on its own, counts only the guard's refusals, and
// for Cp the restarts and the room left under the container's limit.
func TestTheCompressReportReadsTheArms(t *testing.T) {
	w := t.TempDir()
	const mib = 1 << 20
	write := func(arm, tag, pod string, body string) {
		name := filepath.Join(w, "loginmetrics-"+arm+"-mdbox-"+tag+"-yarilo-imap-login-"+pod+".txt")
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, pod := range []string{"7c9-a", "7c9-b"} {
		for _, arm := range []string{"N", "M", "C", "Cp"} {
			held, held60, limit := 40.0*mib, 40.0*mib, 230.0*mib
			comp, in, out, refused := 0.0, 0.0, 0.0, 0.0
			switch arm {
			case "C":
				held, held60, comp, in, out, refused = 50*mib, 60*mib, 25, 4e6, 1e6, 2
			case "Cp":
				held, held60, limit, comp, in, out, refused = 45*mib, 46*mib, 90*mib, 10, 2e6, 5e5, 6
			}
			write(arm, "before", pod, page(10, 100, 0, 0, 30*mib, 0, limit, 0, 0, 0))
			write(arm, "mid30", pod, page(20, 300, 25, comp, held, 0, limit, 0, in/2, out/2))
			write(arm, "mid60", pod, page(30, 500, 25, comp, held60, 0, limit, 0, in/2, out/2))
			write(arm, "after", pod, page(40, 1100, 0, 0, 30*mib, 0, limit, refused, in, out))
		}
	}
	restarts := func(arm, when, body string) {
		if err := os.WriteFile(filepath.Join(w, "restarts-"+arm+"-"+when+".txt"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	restarts("C", "before", "yarilo-imap-login-7c9-a 0 <none>\nyarilo-imap-login-7c9-b 0 <none>\n")
	restarts("C", "after", "yarilo-imap-login-7c9-a 0 <none>\nyarilo-imap-login-7c9-b 0 <none>\n")
	restarts("Cp", "before", "yarilo-imap-login-7c9-a 0 <none>\nyarilo-imap-login-7c9-b 0 <none>\n")
	restarts("Cp", "after", "yarilo-imap-login-5d1-a 1 OOMKilled\nyarilo-imap-login-5d1-b 0 <none>\n")
	got, err := exec.CommandContext(t.Context(), "bash", "compress-report.sh", w, "mdbox").CombinedOutput()
	if err != nil {
		t.Fatalf("report: %v\n%s", err, got)
	}
	out := string(got)
	for _, want := range []string{
		"N cpu=60.00s logins=2000 cpu_per_login=30.000ms no_limit=0",
		"C cpu=60.00s logins=2000 cpu_per_login=30.000ms no_limit=4 bytes_in=8000000 bytes_out=2000000 ratio=0.250",
		"M mid30 sessions=50 compressed=0 uncompressed=50 held=80.0MiB per_session=1638.4KiB held_max=40.0MiB limit=230MiB share=0.174",
		"C mid60 sessions=50 compressed=50 uncompressed=0 held=120.0MiB",
		"compressed session mid30: 20.0MiB held over M, per compressed session 409.6KiB",
		"compressed session mid60: 40.0MiB held over M, per compressed session 819.2KiB",
		"C restarts=0\n",
		"Cp cpu=60.00s logins=2000 cpu_per_login=30.000ms no_limit=12",
		"Cp restarts=1 last_end: yarilo-imap-login-5d1-a:OOMKilled",
		"Cp mid30 sessions=50 compressed=20 uncompressed=30 held=90.0MiB",
		"held_max=46.0MiB limit=90MiB share=0.511",
		// 230 MiB is 90 % of 255.6 MiB; the line at 0.8 is 184 MiB, 72 %.
		"C mid30: container=256MiB line=184MiB (72% of the container) room_to_oom=72MiB = 178 compressed sessions",
		"Cp mid60: container=100MiB line=72MiB (72% of the container) room_to_oom=28MiB = 34 compressed sessions",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}
