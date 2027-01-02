// Command nfsprobe runs the steps of hack/stand/nfs-probe.sh in its pods; each
// prints one line.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `nfsprobe mounts <mountpoint> | owner <dir> | write <file> <bytes> | size <file>
nfsprobe hold|try <flock|fcntl> <file> <for>
nfsprobe watch <file> <size> <for> | reader <file> <go-file> <for> | unlink <file>
nfsprobe line <file> <prefix> <for>`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	need := map[string]int{"mounts": 1, "owner": 1, "write": 2, "size": 1, "hold": 3, "try": 3, "watch": 3, "reader": 3, "unlink": 1, "line": 3}
	if len(args) == 0 || need[args[0]] == 0 || need[args[0]] != len(args)-1 {
		return errors.New(usage)
	}
	a := args[1:]
	var limit time.Duration
	if len(a) == 3 {
		d, err := time.ParseDuration(a[2])
		if err != nil {
			return fmt.Errorf("nfsprobe: limit: %w", err)
		}
		limit = d
	}
	say := func(format string, v ...any) error {
		_, err := fmt.Fprintf(out, format+"\n", v...)
		return err
	}
	switch args[0] {
	case "mounts":
		info, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			return err
		}
		return say("%s", mountOf(string(info), a[0]))
	case "owner":
		return owner(a[0], say)
	case "write":
		n, err := strconv.Atoi(a[1])
		if err != nil {
			return err
		}
		if err := writeSynced(a[0], n); err != nil {
			return err
		}
		return say("%.3f", epoch())
	case "size":
		st, err := os.Stat(a[0])
		if err != nil {
			return err
		}
		return say("%d", st.Size())
	case "hold":
		f, err := openLockFile(a[1])
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if err := lock(f, a[0]); err != nil {
			return say("not held: %s", errName(err))
		}
		if err := say("held"); err != nil {
			return err
		}
		time.Sleep(limit)
		return nil
	case "try":
		return try(a[0], a[1], limit, say)
	case "watch":
		return watch(a[0], a[1], limit, say)
	case "reader":
		return reader(a[0], a[1], limit, say)
	case "unlink":
		return unlink(a[0], say)
	default:
		return line(a[0], a[1], limit, say)
	}
}

type sayFn func(format string, v ...any) error

func epoch() float64 { return float64(time.Now().UnixMilli()) / 1000 }

// until calls check until it is true or the limit is over; the limit 0 is one call.
func until(limit time.Duration, check func() bool) bool {
	start := time.Now()
	for {
		if check() {
			return true
		}
		if time.Since(start) >= limit {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func errName(err error) string {
	var no syscall.Errno
	if !errors.As(err, &no) {
		return err.Error()
	}
	for name, e := range map[string]syscall.Errno{"ESTALE": syscall.ESTALE, "EAGAIN": syscall.EAGAIN, "EACCES": syscall.EACCES, "ENOLCK": syscall.ENOLCK, "EIO": syscall.EIO, "ENOENT": syscall.ENOENT} {
		if no == e {
			return name
		}
	}
	return no.Error()
}

// mountOf gives the device of the superblock: two mounts with one device share
// one attribute cache.
func mountOf(mountinfo, path string) string {
	for _, l := range strings.Split(mountinfo, "\n") {
		left, right, ok := strings.Cut(l, " - ")
		f := strings.Fields(left)
		if ok && len(f) > 5 && f[4] == path {
			return "superblock " + f[2] + " " + right
		}
	}
	return "not mounted"
}

func owner(dir string, say sayFn) error {
	p := filepath.Join(dir, "owner")
	if err := writeSynced(p, 1); err != nil {
		return say("refused: %s", errName(err))
	}
	st, err := os.Stat(p)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("nfsprobe: no owner in stat")
	}
	return say("uid %d gid %d mode %o", sys.Uid, sys.Gid, st.Mode().Perm())
}

func writeSynced(path string, n int) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strings.Repeat("x", n))
	return errors.Join(err, f.Sync(), f.Close())
}

func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}

func lock(f *os.File, method string) error {
	switch method {
	case "flock":
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	case "fcntl":
		return syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_WRLCK})
	}
	return fmt.Errorf("nfsprobe: unknown method %q", method)
}

func try(method, path string, limit time.Duration, say sayFn) error {
	f, err := openLockFile(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	start := time.Now()
	var last error
	if until(limit, func() bool { last = lock(f, method); return last == nil }) {
		return say("granted after %.2f s", time.Since(start).Seconds())
	}
	return say("refused %s for %.2f s", errName(last), time.Since(start).Seconds())
}

// watch prints the first size, then the time of the last answer that was old.
func watch(path, want string, limit time.Duration, say sayFn) error {
	size := func() string {
		st, err := os.Stat(path)
		if err != nil {
			return errName(err)
		}
		return strconv.FormatInt(st.Size(), 10)
	}
	if err := say("first %s", size()); err != nil {
		return err
	}
	old := epoch()
	seen := until(limit, func() bool {
		asked := epoch()
		if size() == want {
			return true
		}
		old = asked
		return false
	})
	if !seen {
		return say("seen never")
	}
	return say("seen %.3f", old)
}

func reader(path, goFile string, limit time.Duration, say sayFn) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := say("open"); err != nil {
		return err
	}
	if !until(limit, func() bool { _, err := os.Stat(goFile); return err == nil }) {
		return say("read not asked")
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return say("read failed %s", errName(err))
	}
	return say("read %d bytes", len(b))
}

func unlink(path string, say sayFn) error {
	if err := os.Remove(path); err != nil {
		return say("failed %s", errName(err))
	}
	left, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".nfs*"))
	if err != nil {
		return err
	}
	return say("ok, .nfs files now: %d", len(left))
}

func line(path, prefix string, limit time.Duration, say sayFn) error {
	var got string
	if until(limit, func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		for _, l := range strings.Split(string(b), "\n") {
			if l != "" && strings.HasPrefix(l, prefix) {
				got = l
				return true
			}
		}
		return false
	}) {
		return say("%s", got)
	}
	return say("no line %q in %s", prefix, limit)
}
