package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func step(t *testing.T, args ...string) string {
	t.Helper()
	var b strings.Builder
	if err := run(args, &b); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return b.String()
}

func TestALockHeldElsewhereIsRefused(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	f, err := openLockFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock(f, "flock"); err != nil {
		t.Fatal(err)
	}
	if got := step(t, "try", "flock", p, "0s"); !strings.HasPrefix(got, "refused EAGAIN") {
		t.Errorf("while held: %q", got)
	}
	_ = f.Close()
	for _, m := range []string{"flock", "fcntl"} {
		if got := step(t, "try", m, p, "0s"); !strings.HasPrefix(got, "granted") {
			t.Errorf("%s, free: %q", m, got)
		}
		if got := step(t, "hold", m, p, "0s"); got != "held\n" {
			t.Errorf("hold %s: %q", m, got)
		}
	}
}

func TestTheStepsReportWhatTheySee(t *testing.T) {
	d := t.TempDir()
	p, goFile := filepath.Join(d, "f"), filepath.Join(d, "go")
	step(t, "write", p, "10")
	step(t, "write", goFile, "0")
	rows := []struct {
		args []string
		want string
	}{
		{[]string{"size", p}, "10\n"},
		{[]string{"owner", d}, "uid "},
		{[]string{"watch", p, "10", "0s"}, "first 10\nseen 1"},
		{[]string{"watch", p, "20", "0s"}, "first 10\nseen never"},
		{[]string{"reader", p, goFile, "0s"}, "open\nread 10 bytes"},
		{[]string{"reader", p, goFile + "-not", "0s"}, "open\nread not asked"},
		{[]string{"line", p, "xx", "0s"}, "xxxxxxxxxx\n"},
		{[]string{"line", p, "y", "0s"}, "no line \"y\""},
		{[]string{"unlink", p}, "ok, .nfs files now: 0"},
		{[]string{"unlink", p}, "failed ENOENT"},
		{[]string{"owner", filepath.Join(d, "none")}, "refused: ENOENT"},
	}
	for _, r := range rows {
		if got := step(t, r.args...); !strings.HasPrefix(got, r.want) {
			t.Errorf("%v: %q, want %q", r.args, got, r.want)
		}
	}
}

func TestTheSuperblockOfAMount(t *testing.T) {
	info := "10 1 0:77 / /shared rw,relatime - nfs 10.0.0.1:/x rw,vers=3\n11 1 0:78 / /own rw - nfs 10.0.0.1:/x rw,vers=3,nosharecache\n"
	for path, want := range map[string]string{
		"/shared": "superblock 0:77 nfs 10.0.0.1:/x rw,vers=3",
		"/own":    "superblock 0:78 nfs 10.0.0.1:/x rw,vers=3,nosharecache",
		"/none":   "not mounted",
	} {
		if got := mountOf(info, path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

func TestWrongArgumentsAreRefused(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"size"}, {"try", "flock", "x", "soon"}, {"try", "other", "x"}} {
		if err := run(args, &strings.Builder{}); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if got := errName(&os.PathError{Op: "read", Path: "x", Err: syscall.ESTALE}); got != "ESTALE" {
		t.Errorf("errName: %q", got)
	}
}
