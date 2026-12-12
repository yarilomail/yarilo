package stand

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// refcap_parts reads the response a failed reference check kept: the
// window's two failures answered RFC822.SIZE 0 with a 2-byte body, and the
// capture has to say so, not "?" (docs-internal#421).
func TestRefCaptureReadsTheFetch(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ resp, want string }{
		{"* 1 FETCH (RFC822.SIZE 0 BODY[] {2}\r\n\r\n)\r\nc OK FETCH completed\r\n", "0 2 0d0a"},
		{"* 1 FETCH (RFC822.SIZE 4 BODY[] {4}\r\nab\r\n)\r\nc OK\r\n", "4 4 61620d0a"},
		{"* 1 FETCH (RFC822.SIZE 0)\r\nc NO Message UID 1 could not be read\r\n", "0 ? -"},
	} {
		f := filepath.Join(dir, "r.imap")
		if err := os.WriteFile(f, []byte(tc.resp), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(t.Context(), "bash", "-c", `. ./ref-capture.sh && refcap_parts "$1"`, "bash", f).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.resp, got, tc.want)
		}
	}
}

// The capture runs on a FAIL only, after the reference verdict, and the
// vector is renamed into new/ from tmp/: never written in place.
func TestCryptChecksCapturesAFailedReference(t *testing.T) {
	b, err := os.ReadFile("crypt-checks.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	start, fail := strings.Index(s, "refcap_start "), strings.Index(s, "refcap_fail ")
	write := strings.Index(s, "cat > $home/tmp/reference-window.$ARM && mv $home/tmp/reference-window.$ARM $home/new/reference-window.$ARM")
	verdict := strings.LastIndex(s, "verdict reference fail")
	switch {
	case start < 0 || fail < 0:
		t.Fatal("crypt-checks.sh does not call refcap_start and refcap_fail")
	case write < 0:
		t.Fatal("the vector is not written into tmp/ and renamed into new/")
	case strings.Contains(s, "cat > $home/new/"):
		t.Fatal("the vector is still written in place in new/")
	case !(start < write && write < verdict && verdict < fail):
		t.Fatal("refcap_start must come before the write, refcap_fail after the verdict")
	}
}
