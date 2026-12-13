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
// session, and counts only the guard's refusals.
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
		for _, arm := range []string{"N", "M", "C"} {
			held := 40.0 * mib
			comp, in, out, refused := 0.0, 0.0, 0.0, 0.0
			if arm == "C" {
				held, comp, in, out, refused = 50*mib, 25, 4e6, 1e6, 2
			}
			write(arm, "before", pod, page(10, 100, 0, 0, 30*mib, 0, 230*mib, 0, 0, 0))
			write(arm, "mid30", pod, page(20, 300, 25, comp, held, 0, 230*mib, 0, in/2, out/2))
			write(arm, "mid60", pod, page(30, 500, 25, comp, held, 0, 230*mib, 0, in/2, out/2))
			write(arm, "after", pod, page(40, 1100, 0, 0, 30*mib, 0, 230*mib, refused, in, out))
		}
	}
	got, err := exec.CommandContext(t.Context(), "bash", "compress-report.sh", w, "mdbox").CombinedOutput()
	if err != nil {
		t.Fatalf("report: %v\n%s", err, got)
	}
	out := string(got)
	for _, want := range []string{
		"N cpu=60.00s logins=2000 cpu_per_login=30.000ms no_limit=0",
		"C cpu=60.00s logins=2000 cpu_per_login=30.000ms no_limit=4 bytes_in=8000000 bytes_out=2000000 ratio=0.250",
		"M mid30 sessions=50 compressed=0 held=80.0MiB per_session=1638.4KiB held_max=40.0MiB limit=230MiB share=0.174",
		"C mid60 sessions=50 compressed=50 held=100.0MiB",
		"compressed session mid30: 20.0MiB held over M, per compressed session 409.6KiB",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
}
