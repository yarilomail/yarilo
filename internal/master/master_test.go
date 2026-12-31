package master

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

var helperBin string

// testLogRole makes this test binary the log process when a rig starts it:
// the same RunLog production runs, its target taken from the environment.
const testLogRole = "YARILO_TEST_LOG_ROLE"

func TestMain(m *testing.M) {
	if path := os.Getenv(testLogRole); path != "" {
		sigs := make(chan os.Signal, 4)
		signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		err := RunLog(LogTarget{Path: path}, os.Getenv(LogFDsEnv), nil, sigs, slog.New(slog.NewJSONHandler(os.Stderr, nil)))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "master-helper")
	if err != nil {
		panic(err)
	}
	helperBin = filepath.Join(dir, "helper")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	out, err := exec.CommandContext(ctx, "go", "build", "-o", helperBin, "./testdata/helper").CombinedOutput()
	cancel()
	if err != nil {
		panic(fmt.Sprintf("build helper: %v\n%s", err, out))
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// fast are timings that keep a test short; the rule they stand for is the
// same as production's.
var fast = Timings{WorkingUptime: 400 * time.Millisecond, FirstDelay: 100 * time.Millisecond, MaxDelay: 400 * time.Millisecond, ReadyTimeout: 3 * time.Second}

// shortDir is a directory whose sockets fit the unix path limit on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

type rig struct {
	t    *testing.T
	dir  string
	plan *Plan
	reg  *prometheus.Registry
	sup  *Supervisor
}

// comp is a component run by the helper, with extra environment.
func (r *rig) comp(name string, env ...string) Component {
	c := Component{Name: name, Bin: helperBin, Env: append([]string{"HELPER_STARTS=" + r.starts(name)}, env...)}
	return c
}

func (r *rig) starts(name string) string { return filepath.Join(r.dir, name+".starts") }

func (r *rig) logComp() Component {
	self, err := os.Executable()
	if err != nil {
		r.t.Fatal(err)
	}
	return Component{Name: LogComponent, Bin: self, Env: []string{testLogRole + "=" + filepath.Join(r.dir, "log")}}
}

func newRig(t *testing.T, comps func(r *rig) []Component, mutate ...func(*Options)) *rig {
	t.Helper()
	dir := shortDir(t)
	r := &rig{t: t, dir: dir, reg: prometheus.NewRegistry()}
	logs := filepath.Join(dir, "log")
	if err := os.Mkdir(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	r.plan = &Plan{RunDir: filepath.Join(dir, "run"), LogPath: logs, StopTimeout: 2 * time.Second, Accounts: map[role]Account{}}
	// The log process first, as the plan puts it: this test binary in the
	// log role, so every component's output is read as in production.
	r.plan.Components = append([]Component{r.logComp()}, comps(r)...)
	opts := Options{Logger: slog.New(slog.DiscardHandler), Registerer: r.reg, Timings: fast}
	for _, f := range mutate {
		f(&opts)
	}
	sup, err := New(r.plan, opts)
	if err != nil {
		t.Fatal(err)
	}
	r.sup = sup
	t.Cleanup(sup.Stop)
	return r
}

func (r *rig) startTimes(name string) []time.Time {
	b, _ := os.ReadFile(r.starts(name))
	var out []time.Time
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if n, err := strconv.ParseInt(strings.TrimPrefix(l, "start "), 10, 64); err == nil {
			out = append(out, time.Unix(0, n))
		}
	}
	return out
}

func (r *rig) waitStarts(name string, n int, within time.Duration) []time.Time {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if ts := r.startTimes(name); len(ts) >= n {
			return ts
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("%s started %d times in %v, want %d", name, len(r.startTimes(name)), within, n)
	return nil
}

func (r *rig) status(name string) Status {
	for _, st := range r.sup.Status() {
		if st.Name == name {
			return st
		}
	}
	r.t.Fatalf("no status for %s", name)
	return Status{}
}

func (r *rig) waitState(name string, want State, within time.Duration) Status {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if st := r.status(name); st.State == want && (want != StateRunning || st.PID > 0) {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("%s is %+v, want %s", name, r.status(name), want)
	return Status{}
}

// Each component waits for the one before it to answer on its socket, and a
// socket file a dead process left behind does not count as an answer.
func TestComponentsStartInOrderAndWaitForAnAnsweringSocket(t *testing.T) {
	var sock string
	r := newRig(t, func(r *rig) []Component {
		sock = filepath.Join(r.dir, "a.sock")
		// A stale socket file, as a dead process leaves it.
		ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		if ul, ok := ln.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		_ = ln.Close()
		a := r.comp("locks", "HELPER_LISTEN="+sock, "HELPER_DELAY_MS=300")
		a.Ready = []string{sock}
		return []Component{a, r.comp("imap")}
	})
	began := time.Now()
	go r.sup.Run()
	a := r.waitStarts("locks", 1, 3*time.Second)[0]
	b := r.waitStarts("imap", 1, 3*time.Second)[0]
	if gap := b.Sub(a); gap < 300*time.Millisecond {
		t.Errorf("imap started %v after locks, before locks served its socket (300 ms); the stale file was taken for ready", gap)
	}
	t.Logf("locks at +%v, imap at +%v", a.Sub(began), b.Sub(began))

	// Stop runs in reverse: imap goes first, so locks is still serving then.
	r.sup.Stop()
	for _, name := range []string{"locks", "imap"} {
		if st := r.status(name); st.PID != 0 {
			t.Errorf("%s still has pid %d after Stop", name, st.PID)
		}
	}
}

// A component that has worked is started again at once; one that dies young
// waits, doubling to the ceiling.
func TestAWorkingComponentRestartsAtOnceAndAYoungOneBacksOff(t *testing.T) {
	var buf safeBuffer
	r := newRig(t, func(r *rig) []Component {
		return []Component{r.comp("imap"), r.comp("pop3", "HELPER_MODE=crash")}
	}, func(o *Options) { o.Logger = slog.New(slog.NewJSONHandler(&buf, nil)) })
	go r.sup.Run()
	st := r.waitState("imap", StateRunning, 3*time.Second)
	time.Sleep(fast.WorkingUptime + 100*time.Millisecond)
	killed := time.Now()
	if err := syscall.Kill(st.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ts := r.waitStarts("imap", 2, 3*time.Second)
	if back := ts[1].Sub(killed); back > 150*time.Millisecond {
		t.Errorf("imap, which had worked, came back %v after the kill; want at once", back)
	}
	if why := r.status("imap").Why; why != "" && why != "killed by signal 9 (killed)" {
		t.Errorf("the kill reads %q", why)
	}
	if got := testutil.ToFloat64(r.sup.m.restarts.WithLabelValues("imap", "signal")); got != 1 {
		t.Errorf("restarts{imap,signal} = %v, want 1", got)
	}

	crashes := r.waitStarts("pop3", 5, 5*time.Second)
	var gaps []time.Duration
	for i := 1; i < len(crashes); i++ {
		gaps = append(gaps, crashes[i].Sub(crashes[i-1]).Round(10*time.Millisecond))
	}
	t.Logf("gaps between crash restarts: %v", gaps)
	exits := exitLines(t, buf.String(), "pop3")
	want := []time.Duration{100, 200, 400, 400}
	for i, w := range want {
		w *= time.Millisecond
		if i >= len(exits) {
			t.Fatalf("%d exit lines for pop3, want %d", len(exits), len(want))
		}
		if exits[i].delay != w {
			t.Errorf("exit %d chose a delay of %v, want %v", i, exits[i].delay, w)
		}
		if gaps[i] < w-30*time.Millisecond || gaps[i] > w+150*time.Millisecond {
			// Which part was late: the run and reap of the crash, or the wait and the next start (#3107).
			t.Errorf("gap %d = %v, want about %v; start to exit line %v, exit line to next start %v",
				i, gaps[i], w, exits[i].at.Sub(crashes[i]), crashes[i+1].Sub(exits[i].at))
		}
	}
	if got := testutil.ToFloat64(r.sup.m.restarts.WithLabelValues("pop3", "exit")); got < 4 {
		t.Errorf("restarts{pop3,exit} = %v, want at least 4", got)
	}
}

// A requested restart has no delay and is counted apart; nothing restarts
// while the supervisor stops.
func TestARequestedRestartIsImmediateAndAStopRestartsNothing(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap")} })
	go r.sup.Run()
	r.waitStarts("imap", 1, 3*time.Second)
	r.waitState("imap", StateRunning, 3*time.Second)
	asked := time.Now()
	if err := r.sup.Restart("imap"); err != nil {
		t.Fatal(err)
	}
	ts := r.waitStarts("imap", 2, 3*time.Second)
	if d := ts[1].Sub(asked); d > 2*time.Second {
		t.Errorf("the requested restart took %v", d)
	}
	if got := testutil.ToFloat64(r.sup.m.restarts.WithLabelValues("imap", "requested")); got != 1 {
		t.Errorf("restarts{imap,requested} = %v, want 1", got)
	}
	r.waitState("imap", StateRunning, 3*time.Second)
	r.sup.Stop()
	time.Sleep(fast.FirstDelay * 3)
	if n := len(r.startTimes("imap")); n != 2 {
		t.Errorf("imap started %d times; a stop restarted it", n)
	}
}

// A component that ignores SIGTERM is killed after the stop timeout.
func TestAComponentThatIgnoresTermIsKilledAfterTheTimeout(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap", "HELPER_MODE=ignore-term")} })
	r.plan.StopTimeout = 300 * time.Millisecond
	go r.sup.Run()
	r.waitStarts("imap", 1, 3*time.Second)
	st := r.waitState("imap", StateRunning, 3*time.Second)
	began := time.Now()
	r.sup.Stop()
	took := time.Since(began)
	if took < 300*time.Millisecond {
		t.Errorf("Stop took %v; it did not wait the stop timeout", took)
	}
	if syscall.Kill(st.PID, 0) == nil {
		t.Errorf("pid %d outlived the stop", st.PID)
	}
}

// stop keeps a component down across its own exit; start brings it back.
func TestStopKeepsAComponentDownAndStartBringsItBack(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap")} })
	go r.sup.Run()
	// Running is set at exec; the helper's own start line comes after it.
	r.waitStarts("imap", 1, 3*time.Second)
	r.waitState("imap", StateRunning, 3*time.Second)
	if err := r.sup.StopComponents("imap"); err != nil {
		t.Fatal(err)
	}
	r.waitState("imap", StateStopped, 3*time.Second)
	time.Sleep(fast.MaxDelay + 100*time.Millisecond)
	if n := len(r.startTimes("imap")); n != 1 {
		t.Fatalf("imap started %d times while stopped", n)
	}
	if err := r.sup.StartComponents("imap"); err != nil {
		t.Fatal(err)
	}
	r.waitStarts("imap", 2, 3*time.Second)
	r.waitState("imap", StateRunning, 3*time.Second)
	if err := r.sup.StopComponents("nope"); err == nil {
		t.Error("stopping an unknown component was accepted")
	}
}

// The control socket answers status in fixed fields, carries the commands,
// and refuses a peer that is not the allowed uid.
func TestTheControlSocket(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap"), r.comp("pop3")} })
	go r.sup.Run()
	r.waitState("pop3", StateRunning, 3*time.Second)
	sock := filepath.Join(r.dir, "c.sock")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	uid := uint32(os.Getuid())
	go func() { _ = r.sup.Serve(ctx, sock, uid) }()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("control socket mode %v, want 0600", fi.Mode().Perm())
	}
	var out bytes.Buffer
	if err := Ctl(ctx, sock, []string{"status"}, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 { // the log process and the two components
		t.Fatalf("status gave %d lines: %q", len(lines), out.String())
	}
	for _, l := range lines {
		f := strings.Split(l, "\t")
		if len(f) != 6 || f[1] != string(StateRunning) || f[2] == "-" {
			t.Errorf("status line %q, want six fields of a running component", l)
		}
	}
	if err := Ctl(ctx, sock, []string{"stop", "pop3"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	r.waitState("pop3", StateStopped, 3*time.Second)
	// status of named components answers for those alone, and fails when one
	// of them is not running.
	out.Reset()
	if err := Ctl(ctx, sock, []string{"status", "imap"}, &out); err != nil || !strings.HasPrefix(out.String(), "imap\t") || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("status imap = %q, %v; want one running line and success", out.String(), err)
	}
	out.Reset()
	if err := Ctl(ctx, sock, []string{"status", "pop3"}, &out); err == nil || !strings.Contains(err.Error(), "not running: pop3") || !strings.HasPrefix(out.String(), "pop3\tstopped") {
		t.Errorf("status pop3 while stopped = %q, %v; want its line and a failure", out.String(), err)
	}
	if err := Ctl(ctx, sock, []string{"status", "nope"}, io.Discard); err == nil {
		t.Error("status of an unknown component succeeded")
	}
	if err := Ctl(ctx, sock, []string{"start", "pop3"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	r.waitState("pop3", StateRunning, 3*time.Second)
	if err := Ctl(ctx, sock, []string{"restart", "nope"}, io.Discard); err == nil {
		t.Error("restart of an unknown component was accepted")
	}

	other := filepath.Join(r.dir, "o.sock")
	go func() { _ = r.sup.Serve(ctx, other, uid+1) }()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(other); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := Ctl(ctx, other, []string{"status"}, io.Discard); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("a peer of another uid got %v, want not allowed", err)
	}
}

// A second supervisor beside a live one is refused.
func TestASecondSupervisorIsRefused(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap")} })
	if _, err := New(r.plan, Options{Logger: slog.New(slog.DiscardHandler), Timings: fast}); err == nil {
		t.Fatal("a second supervisor on the same run directory was allowed")
	}
}

// A component a dead supervisor left running is stopped before anything
// starts, so there are never two of it.
func TestASurvivorOfAPreviousSupervisorIsStoppedFirst(t *testing.T) {
	survivor := exec.Command(helperBin) //nolint:noctx // stopped by the supervisor under test
	if err := survivor.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = survivor.Wait(); close(done) }()
	t.Cleanup(func() { _ = survivor.Process.Kill() })
	r := newRig(t, func(r *rig) []Component {
		if err := os.MkdirAll(filepath.Join(r.dir, "run"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.dir, "run", "imap.pid"), []byte(strconv.Itoa(survivor.Process.Pid)), 0o644); err != nil {
			t.Fatal(err)
		}
		return []Component{r.comp("imap")}
	}, func(o *Options) { o.IsOurs = func(pid int, _ Component) bool { return pid == survivor.Process.Pid } })
	go r.sup.Run()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the survivor was not stopped")
	}
	ts := r.waitStarts("imap", 1, 3*time.Second)
	if len(ts) != 1 {
		t.Errorf("imap started %d times", len(ts))
	}
}

// SIGHUP's reopen: after newsyslog renames the file, new lines land in a new
// one.
func TestReopenWritesToANewFileAfterARename(t *testing.T) {
	r := newRig(t, func(r *rig) []Component {
		return []Component{r.comp("imap", "HELPER_SAY=hello", "HELPER_SAY_MS=50")}
	})
	go r.sup.Run()
	logFile := filepath.Join(r.plan.LogPath, "imap.log")
	waitFor(t, func() bool { b, _ := os.ReadFile(logFile); return bytes.Contains(b, []byte("hello")) })
	if err := os.Rename(logFile, logFile+".0"); err != nil {
		t.Fatal(err)
	}
	if err := r.sup.Reopen(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { b, _ := os.ReadFile(logFile); return bytes.Contains(b, []byte("hello")) })
}

// A destination that refuses every write does not stop the component: its
// lines are drained and counted.
func TestALogThatRefusesWritesDoesNotStopTheComponent(t *testing.T) {
	m := newMetrics(nil)
	dst := &refusing{}
	var drops atomic.Int32
	s := newSink("imap", dst, m, func(string, bool, error) { drops.Add(1) })
	pr, pw := io.Pipe()
	fed := make(chan struct{})
	go func() { defer close(fed); s.feed(pr) }()
	wrote := make(chan struct{})
	go func() {
		defer close(wrote)
		for i := 0; i < 3*queued; i++ {
			if _, err := fmt.Fprintf(pw, "line %d\n", i); err != nil {
				return
			}
		}
	}()
	select {
	case <-wrote:
	case <-time.After(10 * time.Second):
		t.Fatal("the writer blocked on a log that refuses writes")
	}
	_ = pw.Close()
	<-fed // as the supervisor does: the reader is done before the sink closes
	_ = s.close()
	if got := testutil.ToFloat64(m.logDropped.WithLabelValues("imap")); got != float64(3*queued) {
		t.Errorf("dropped = %v, want %d", got, 3*queued)
	}
	if drops.Load() != 1 {
		t.Errorf("the drop was reported %d times, want once while it lasted", drops.Load())
	}
}

type refusing struct{}

func (refusing) write([]byte) error { return errors.New("no space left on device") }
func (refusing) reopen() error      { return nil }
func (refusing) close() error       { return nil }

func TestALongSyslogLineIsCutAndMarked(t *testing.T) {
	msg := strings.Repeat("é", 100) // two bytes each
	got, cut := fitSyslog(msg, 61)
	if !cut || len(got) > 61 || !strings.HasSuffix(got, "bytes]") || !utfValid(got) {
		t.Errorf("fitSyslog = %q (%d bytes), cut %v", got, len(got), cut)
	}
	if got, cut := fitSyslog("short", 61); cut || got != "short" {
		t.Errorf("a short line was changed: %q", got)
	}
}

func utfValid(s string) bool { return strings.ToValidUTF8(s, "?") == s }

func TestTheLevelOfAJSONLineIsItsSyslogPriority(t *testing.T) {
	for line, want := range map[string]string{
		`{"time":"x","level":"ERROR","msg":"m"}`: "ERROR",
		`{"level":"WARN+2","msg":"m"}`:           "WARN",
		`{"level":"debug"}`:                      "DEBUG",
		`not json`:                               "INFO",
	} {
		if got := levelOf(line); got != want {
			t.Errorf("levelOf(%q) = %s, want %s", line, got, want)
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met in 5 s")
}

// --- the plan ---

type planRig struct {
	dir, libexec, envDir, logs string
	cfg                        *config.Config
	chk                        Checker
}

func newPlanRig(t *testing.T, comps ...string) *planRig {
	t.Helper()
	dir := shortDir(t)
	p := &planRig{dir: dir, libexec: filepath.Join(dir, "libexec"), envDir: filepath.Join(dir, "etc"), logs: filepath.Join(dir, "log")}
	for _, d := range []string{p.libexec, p.envDir, p.logs} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range comps {
		if err := os.WriteFile(filepath.Join(p.libexec, "yarilo-"+c), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Defaults()
	cfg.Master.Components = comps
	cfg.Master.LibexecDir = p.libexec
	cfg.Master.EnvDir = p.envDir
	cfg.Master.LogPath = p.logs
	cfg.Master.RunDir = filepath.Join(dir, "run")
	cfg.Log.Level = "info"
	// A user of its own for each role, so the rig tells the roles apart; the
	// defaults are one user for all.
	cfg.Master.User, cfg.Master.AuthUser, cfg.Master.LoginUser = "yarilo", "yarilo-auth", "yarilo-login"
	cfg.Master.DeliveryUser, cfg.Master.LogUser = "yarilo-delivery", "yarilo-log"
	p.cfg = cfg
	me := uint32(os.Getuid())
	p.chk = Checker{
		TrustedUID: me,
		Lookup: func(name string) (Account, error) {
			if name == "yarilo-log" { // owns the log directory, which the test made
				return Account{Name: name, UID: me, GID: me + 1000}, nil
			}
			return Account{Name: name, UID: me + 1000, GID: me + 1000}, nil
		},
		BaseEnv: []string{"PATH=/usr/bin:/bin"},
		Self:    helperBin,
	}
	return p
}

func envOf(p *Plan, name string) map[string]string {
	out := map[string]string{}
	for _, c := range p.Components {
		if c.Name != name {
			continue
		}
		for _, kv := range c.Env {
			k, v, _ := strings.Cut(kv, "=")
			out[k] = v
		}
	}
	return out
}

func TestAnUnknownOrMissingComponentStartsNothing(t *testing.T) {
	p := newPlanRig(t, "imap")
	p.cfg.Master.Components = []string{"imap", "imapp", "pop3"}
	_, err := p.chk.Build(p.cfg, "")
	if err == nil {
		t.Fatal("a list with a typo and a missing binary was accepted")
	}
	for _, want := range []string{`unknown component "imapp"`, "yarilo-pop3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %s: %v", want, err)
		}
	}
}

func TestNoComponentRunsAsRoot(t *testing.T) {
	p := newPlanRig(t, "imap")
	p.chk.Lookup = func(name string) (Account, error) {
		if name == "yarilo-login" {
			return Account{Name: name, UID: 0, GID: 0}, nil
		}
		return Account{Name: name, UID: 5000, GID: 5000}, nil
	}
	_, err := p.chk.Build(p.cfg, "")
	if err == nil || !strings.Contains(err.Error(), "master_login_user") {
		t.Fatalf("a root login user was accepted: %v", err)
	}
}

// A component gets the plan's environment and nothing of the supervisor's;
// a password file reaches its own component alone.
func TestAComponentGetsItsOwnEnvironmentOnly(t *testing.T) {
	t.Setenv("LEAKED_FROM_ROOT", "1")
	p := newPlanRig(t, "auth", "imap")
	p.cfg.Master.Environment = map[string]string{"GOMAXPROCS": "2"}
	if err := os.WriteFile(filepath.Join(p.envDir, "auth.env"), []byte("# db\nPGPASSWORD='s3cret'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := p.chk.Build(p.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	auth, imap := envOf(plan, "auth"), envOf(plan, "imap")
	if auth["PGPASSWORD"] != "s3cret" {
		t.Errorf("auth did not get its password: %v", auth)
	}
	if _, ok := imap["PGPASSWORD"]; ok {
		t.Error("auth's password reached imap")
	}
	for name, env := range map[string]map[string]string{"auth": auth, "imap": imap} {
		if env["GOMAXPROCS"] != "2" {
			t.Errorf("%s lacks master_environment", name)
		}
		if _, ok := env["LEAKED_FROM_ROOT"]; ok {
			t.Errorf("the supervisor's environment reached %s", name)
		}
		if env["TELEMETRY_LISTEN"] == "" || env["LOG_LEVEL"] != "info" || env["PATH"] == "" {
			t.Errorf("%s lacks its fixed variables: %v", name, env)
		}
	}
	if imap["TELEMETRY_LISTEN"] != "127.0.0.1:18085" {
		t.Errorf("imap telemetry %s, want the rc script's 18085", imap["TELEMETRY_LISTEN"])
	}

	// And on the process itself: run it under a supervisor and read back.
	envFile := filepath.Join(shortDir(t), "env")
	r := newRig(t, func(r *rig) []Component {
		c := r.comp("imap", "HELPER_ENV="+envFile)
		for _, pc := range plan.Components {
			if pc.Name == "imap" {
				c.Env = append(c.Env, pc.Env...)
			}
		}
		return []Component{c}
	})
	go r.sup.Run()
	waitFor(t, func() bool { _, err := os.Stat(envFile); return err == nil })
	b, _ := os.ReadFile(envFile)
	if bytes.Contains(b, []byte("LEAKED_FROM_ROOT")) {
		t.Error("the running component sees the supervisor's environment")
	}
	if !bytes.Contains(b, []byte("GOMAXPROCS=2")) {
		t.Error("the running component lacks GOMAXPROCS")
	}
}

func TestFilesTheSupervisorTrustsMustBeTheTrustedUsersAndClosed(t *testing.T) {
	t.Run("a group-writable libexec", func(t *testing.T) {
		p := newPlanRig(t, "imap")
		if err := os.Chmod(p.libexec, 0o775); err != nil {
			t.Fatal(err)
		}
		if _, err := p.chk.Build(p.cfg, ""); err == nil || !strings.Contains(err.Error(), "writable") {
			t.Errorf("accepted: %v", err)
		}
	})
	t.Run("a symlinked binary", func(t *testing.T) {
		p := newPlanRig(t)
		if err := os.Symlink(helperBin, filepath.Join(p.libexec, "yarilo-imap")); err != nil {
			t.Fatal(err)
		}
		p.cfg.Master.Components = []string{"imap"}
		if _, err := p.chk.Build(p.cfg, ""); err == nil {
			t.Error("a symlink in libexec was accepted")
		}
	})
	t.Run("a readable password file", func(t *testing.T) {
		p := newPlanRig(t, "dict")
		if err := os.WriteFile(filepath.Join(p.envDir, "dict.env"), []byte("A=b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := p.chk.Build(p.cfg, ""); err == nil || !strings.Contains(err.Error(), "0600") {
			t.Errorf("accepted: %v", err)
		}
	})
	t.Run("a log path that is neither syslog nor a directory", func(t *testing.T) {
		p := newPlanRig(t, "imap")
		p.cfg.Master.LogPath = filepath.Join(p.dir, "nowhere")
		if _, err := p.chk.Build(p.cfg, ""); err == nil || !strings.Contains(err.Error(), "master_log_path") {
			t.Errorf("accepted: %v", err)
		}
	})
}

// A crash restart is logged as a WARN with what the operator needs.
func TestAnExitIsAWarningNamingTheComponent(t *testing.T) {
	var buf safeBuffer
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("pop3", "HELPER_MODE=crash")} },
		func(o *Options) { o.Logger = slog.New(slog.NewJSONHandler(&buf, nil)) })
	go r.sup.Run()
	r.waitStarts("pop3", 2, 3*time.Second)
	sc := bufio.NewScanner(strings.NewReader(buf.String()))
	for sc.Scan() {
		l := sc.Text()
		if strings.Contains(l, "component exited") {
			for _, want := range []string{`"level":"WARN"`, `"component":"pop3"`, `exited with status 3`, `"next_start_in"`} {
				if !strings.Contains(l, want) {
					t.Errorf("the exit line lacks %s: %s", want, l)
				}
			}
			return
		}
	}
	t.Fatalf("no exit line in %s", buf.String())
}

// exitLine is one "component exited" record: when it was logged and the
// delay the supervisor chose.
type exitLine struct {
	at    time.Time
	delay time.Duration
}

func exitLines(t *testing.T, log, component string) []exitLine {
	t.Helper()
	var out []exitLine
	sc := bufio.NewScanner(strings.NewReader(log))
	for sc.Scan() {
		var rec struct {
			Time      time.Time `json:"time"`
			Msg       string    `json:"msg"`
			Component string    `json:"component"`
			Next      string    `json:"next_start_in"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Msg != "master: component exited" || rec.Component != component {
			continue
		}
		d, err := time.ParseDuration(rec.Next)
		if err != nil {
			t.Fatalf("next_start_in %q: %v", rec.Next, err)
		}
		out = append(out, exitLine{at: rec.Time, delay: d})
	}
	return out
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *safeBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

// A Stop that comes before Run stops it: nothing starts after.
func TestAStopBeforeRunStartsNothing(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap")} })
	r.sup.Stop()
	done := make(chan struct{})
	go func() { r.sup.Run(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run after Stop did not return")
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(r.startTimes("imap")); n != 0 {
		t.Errorf("imap started %d times after the stop", n)
	}
}

// A component that is in its pre-start check when the stop comes is not left
// running, and the stop ends.
func TestAStopDuringThePreStartCheckLeavesNothingRunning(t *testing.T) {
	inCheck, release := make(chan struct{}), make(chan struct{})
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap")} },
		func(o *Options) {
			o.PreStart = func(Component) error { close(inCheck); <-release; return nil }
		})
	go r.sup.Run()
	<-inCheck
	stopped := make(chan struct{})
	go func() { r.sup.Stop(); close(stopped) }()
	time.Sleep(100 * time.Millisecond) // Stop has looked for a process and found none
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop never ended")
	}
	if st := r.status("imap"); st.PID != 0 {
		t.Errorf("imap left running as pid %d", st.PID)
	}
}

// A start or restart leaves no kick behind that would cut the next wait
// after a crash short.
func TestAKickDoesNotOutliveTheStartItAskedFor(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap")} })
	go r.sup.Run()
	r.waitStarts("imap", 1, 3*time.Second)
	st := r.waitState("imap", StateRunning, 3*time.Second)
	if err := r.sup.StartComponents("imap"); err != nil { // running already: the kick is left over
		t.Fatal(err)
	}
	killed := time.Now()
	if err := syscall.Kill(st.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ts := r.waitStarts("imap", 2, 3*time.Second)
	if d := ts[1].Sub(killed); d < fast.FirstDelay-20*time.Millisecond {
		t.Errorf("a young crash came back after %v; a leftover kick skipped the %v wait", d, fast.FirstDelay)
	}
}

func TestAWritableRunDirectoryStopsTheStart(t *testing.T) {
	p := newPlanRig(t, "imap")
	if err := os.Mkdir(p.cfg.Master.RunDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p.cfg.Master.RunDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := p.chk.Build(p.cfg, ""); err == nil || !strings.Contains(err.Error(), "master_run_dir") {
		t.Errorf("a world-writable run directory was accepted: %v", err)
	}
}

func TestAKilledComponentIsNamedByItsSignal(t *testing.T) {
	cmd := exec.Command(helperBin) //nolint:noctx // killed right here
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Process.Kill()
	how, why := exitReason(cmd.Wait())
	if how != "signal" || why != "killed by signal 9 (killed)" {
		t.Errorf("exitReason = %s, %q", how, why)
	}
}

// Without GOMAXPROCS in master_environment every component gets the default,
// once; with it, the value given and no default beside it.
func TestGOMAXPROCSDefaultsAndMasterEnvironmentOverrides(t *testing.T) {
	p := newPlanRig(t, "imap", "pop3")
	plan, err := p.chk.Build(p.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.GOMAXPROCS != DefaultGOMAXPROCS || plan.GOMAXPROCSFrom != "default" {
		t.Errorf("plan says GOMAXPROCS=%s from %s, want the default", plan.GOMAXPROCS, plan.GOMAXPROCSFrom)
	}
	for _, c := range plan.Components {
		if n := countVar(c.Env, "GOMAXPROCS"); n != 1 || envOf(plan, c.Name)["GOMAXPROCS"] != DefaultGOMAXPROCS {
			t.Errorf("%s has GOMAXPROCS %d times, %q; want the default once", c.Name, n, envOf(plan, c.Name)["GOMAXPROCS"])
		}
	}

	p.cfg.Master.Environment = map[string]string{"GOMAXPROCS": "3"}
	plan, err = p.chk.Build(p.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.GOMAXPROCS != "3" || plan.GOMAXPROCSFrom != "master_environment" {
		t.Errorf("plan says GOMAXPROCS=%s from %s, want 3 from master_environment", plan.GOMAXPROCS, plan.GOMAXPROCSFrom)
	}
	for _, c := range plan.Components {
		if n := countVar(c.Env, "GOMAXPROCS"); n != 1 || envOf(plan, c.Name)["GOMAXPROCS"] != "3" {
			t.Errorf("%s has GOMAXPROCS %d times, %q; want 3 once", c.Name, n, envOf(plan, c.Name)["GOMAXPROCS"])
		}
	}
}

func countVar(env []string, name string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			n++
		}
	}
	return n
}

// lines reads a log file's complete lines.
func fileLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

const streamLine = "stream-0123456789abcdefghijklmnopqrstuvwxyz-0123456789abcdefghijklmnopqrstuvwxyz-end"

// kill -KILL of the log process under a stream of lines: no component dies or
// restarts, and the lines go on once the log process is back.
func TestKillingTheLogProcessStopsNoComponent(t *testing.T) {
	r := newRig(t, func(r *rig) []Component {
		return []Component{r.comp("imap", "HELPER_SAY="+streamLine, "HELPER_SAY_MS=2")}
	})
	go r.sup.Run()
	r.waitStarts("imap", 1, 3*time.Second)
	imap := r.waitState("imap", StateRunning, 3*time.Second)
	logp := r.waitState(LogComponent, StateRunning, 3*time.Second)
	logFile := filepath.Join(r.plan.LogPath, "imap.log")
	waitFor(t, func() bool { return len(fileLines(t, logFile)) > 20 })

	if err := syscall.Kill(logp.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { st := r.status(LogComponent); return st.State == StateRunning && st.PID != logp.PID })
	before := len(fileLines(t, logFile))
	waitFor(t, func() bool { return len(fileLines(t, logFile)) > before+20 })

	now := r.status("imap")
	if now.PID != imap.PID || now.Restarts != 0 || len(r.startTimes("imap")) != 1 {
		t.Errorf("imap was disturbed by the log process's death: pid %d→%d, restarts %d, starts %d",
			imap.PID, now.PID, now.Restarts, len(r.startTimes("imap")))
	}
	split := 0
	for _, l := range fileLines(t, logFile) {
		if l != streamLine {
			split++
		}
	}
	if split > 1 { // one line split at the hand-over is allowed (#2715)
		t.Errorf("%d lines were split across the log process's restart, want at most 1", split)
	}
}

// A rotation in the middle of a stream does not split a line.
func TestARotationMidStreamSplitsNoLine(t *testing.T) {
	r := newRig(t, func(r *rig) []Component {
		return []Component{r.comp("imap", "HELPER_SAY="+streamLine, "HELPER_SAY_MS=1")}
	})
	go r.sup.Run()
	r.waitState(LogComponent, StateRunning, 3*time.Second)
	logFile := filepath.Join(r.plan.LogPath, "imap.log")
	waitFor(t, func() bool { return len(fileLines(t, logFile)) > 50 })
	if err := os.Rename(logFile, logFile+".0"); err != nil {
		t.Fatal(err)
	}
	if err := r.sup.Reopen(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fileLines(t, logFile)) > 50 })
	for _, f := range []string{logFile + ".0", logFile} {
		for i, l := range fileLines(t, f) {
			if l != streamLine {
				t.Fatalf("%s line %d is split: %q", filepath.Base(f), i+1, l)
			}
		}
	}
}

// A log directory that refuses writes does not stop a component: the log
// process drops its lines and the component keeps its process.
func TestALogDirectoryThatRefusesWritesStopsNoComponent(t *testing.T) {
	r := newRig(t, func(r *rig) []Component {
		return []Component{r.comp("imap", "HELPER_SAY="+streamLine, "HELPER_SAY_MS=1")}
	})
	if err := os.Chmod(r.plan.LogPath, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.plan.LogPath, 0o755) })
	go r.sup.Run()
	imap := r.waitState("imap", StateRunning, 3*time.Second)
	time.Sleep(800 * time.Millisecond) // well past what a 64 KiB pipe holds at this rate
	if now := r.status("imap"); now.PID != imap.PID || now.State != StateRunning {
		t.Errorf("imap stopped behind a log directory that refuses writes: %+v", now)
	}
}

// A log process that never starts: the supervisor's line saying so reaches its
// fallback, the pipes are drained, the starts back off, and no component
// blocks.
func TestALogProcessThatNeverStartsLosesNothingOfTheSupervisors(t *testing.T) {
	var logged safeBuffer
	r := newRig(t, func(r *rig) []Component {
		return []Component{r.comp("imap", "HELPER_SAY="+streamLine, "HELPER_SAY_MS=1")}
	}, func(o *Options) { o.Logger = slog.New(slog.NewJSONHandler(&logged, nil)) })
	r.sup.byNm[LogComponent].c.Bin = filepath.Join(r.dir, "no-such-binary") // the supervisor's copy
	go r.sup.Run()
	imap := r.waitState("imap", StateRunning, 3*time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logged.String(), "no log process reads") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(logged.String(), "no log process reads") {
		t.Fatalf("no drain line; the supervisor logged: %s", logged.String())
	}
	time.Sleep(800 * time.Millisecond)
	if now := r.status("imap"); now.PID != imap.PID || now.State != StateRunning {
		t.Errorf("imap blocked or restarted with no log process: %+v", now)
	}
	if !strings.Contains(logged.String(), `"component":"log"`) || !strings.Contains(logged.String(), "could not be started") {
		t.Errorf("the line that the log process does not start was lost: %s", logged.String())
	}
	if starts := r.status(LogComponent).Restarts; starts > 12 {
		t.Errorf("the log process was tried %d times in under 2 s; after three quick failures it must back off", starts)
	}

	// Without a log process the supervisor's own lines go to the fallback.
	var fb bytes.Buffer
	if _, err := r.sup.OwnLog(&fb).Write([]byte("own line\n")); err != nil || fb.String() != "own line\n" {
		t.Errorf("own line with no log process: %q, %v", fb.String(), err)
	}
}

// Syslog at three lengths against a socket that takes at most max bytes: the
// limit arrives whole, one byte more and twice as much are cut, marked and
// counted, and no datagram passes the limit.
func TestASyslogDatagramNeverPassesTheLimit(t *testing.T) {
	sock := filepath.Join(shortDir(t), "log.sock")
	pc, err := new(net.ListenConfig).ListenPacket(t.Context(), "unixgram", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	conn, err := new(net.Dialer).DialContext(t.Context(), "unixgram", sock)
	if err != nil {
		t.Fatal(err)
	}
	m := newMetrics(nil)
	const max = 1024 // the host's is 8191; this one fits every system's socket
	d := &syslogDest{conn: conn, facility: facilities["mail"], tag: "yarilo-imap", max: max,
		cut: m.logTruncated.WithLabelValues("imap"), now: func() time.Time { return time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC) }}
	header := fmt.Sprintf("<%d>%s %s[%d]: ", facilities["mail"]|severity("INFO"), d.now().Format(time.Stamp), d.tag, os.Getpid())
	room := max - len(header)
	for _, tc := range []struct {
		name string
		n    int
		cut  bool
	}{{"the limit", room, false}, {"one byte more", room + 1, true}, {"twice", 2 * room, true}} {
		if err := d.write([]byte(strings.Repeat("x", tc.n) + "\n")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4*max)
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := string(buf[:n])
		if n > max {
			t.Errorf("%s: a %d-byte datagram passes the %d limit", tc.name, n, max)
		}
		if marked := strings.Contains(got, "…[truncated "); marked != tc.cut {
			t.Errorf("%s: marked %v, want %v", tc.name, marked, tc.cut)
		}
		if !tc.cut && n != max {
			t.Errorf("%s: %d bytes arrived, want all %d", tc.name, n, max)
		}
	}
	if got := testutil.ToFloat64(m.logTruncated.WithLabelValues("imap")); got != 2 {
		t.Errorf("truncated = %v, want 2", got)
	}
}

// The log process gets GOMAXPROCS as the components do, and its own port.
func TestTheLogProcessGetsGOMAXPROCSAndItsPort(t *testing.T) {
	p := newPlanRig(t, "imap")
	plan, err := p.chk.Build(p.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Components[0].Name != LogComponent {
		t.Fatalf("the plan starts with %s, want the log process", plan.Components[0].Name)
	}
	env := envOf(plan, LogComponent)
	if env["GOMAXPROCS"] != DefaultGOMAXPROCS {
		t.Errorf("log process GOMAXPROCS=%q, want %s", env["GOMAXPROCS"], DefaultGOMAXPROCS)
	}
	if env["TELEMETRY_LISTEN"] != "127.0.0.1:18100" {
		t.Errorf("log process telemetry %s, want 18100", env["TELEMETRY_LISTEN"])
	}
}

// A log account that does not exist, or is root, stops the start.
func TestTheLogAccountMustExistAndNotBeRoot(t *testing.T) {
	for name, acct := range map[string]func(string) (Account, error){
		"missing": func(n string) (Account, error) {
			if n == "yarilo-log" {
				return Account{}, errors.New("unknown user yarilo-log")
			}
			return Account{Name: n, UID: 5000, GID: 5000}, nil
		},
		"root": func(n string) (Account, error) {
			if n == "yarilo-log" {
				return Account{Name: n}, nil
			}
			return Account{Name: n, UID: 5000, GID: 5000}, nil
		},
	} {
		p := newPlanRig(t, "imap")
		p.chk.Lookup = acct
		if _, err := p.chk.Build(p.cfg, ""); err == nil || !strings.Contains(err.Error(), "master_log_user") {
			t.Errorf("%s log account: %v, want a refusal naming master_log_user", name, err)
		}
	}
}

// stop and start refuse the log process, since with it down every component
// blocks on its output; restart takes it.
func TestStopAndStartRefuseTheLogProcessAndRestartTakesIt(t *testing.T) {
	r := newRig(t, func(r *rig) []Component { return []Component{r.comp("imap")} })
	go r.sup.Run()
	before := r.waitState(LogComponent, StateRunning, 3*time.Second)
	for name, f := range map[string]func(...string) error{"stop": r.sup.StopComponents, "start": r.sup.StartComponents} {
		if err := f(LogComponent); err == nil || !strings.Contains(err.Error(), "restart") {
			t.Errorf("%s log = %v, want a refusal pointing at restart", name, err)
		}
	}
	if err := r.sup.Restart(LogComponent); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { st := r.status(LogComponent); return st.State == StateRunning && st.PID != before.PID })
}

// A file destination that could not open comes back at the next reopen, as
// after a full disk is cleared and newsyslog signals.
func TestAFileThatCouldNotOpenComesBackOnReopen(t *testing.T) {
	dir := shortDir(t)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	d := &retryDest{target: LogTarget{Path: dir}, name: "imap", m: newMetrics(nil), logger: slog.New(slog.DiscardHandler)}
	if err := d.open(); err == nil {
		t.Fatal("a directory that refuses writes let the file open")
	}
	if err := d.write([]byte("lost\n")); err == nil {
		t.Error("a write to a destination that is not open succeeded")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.reopen(); err != nil {
		t.Fatalf("reopen after the directory came back: %v", err)
	}
	if err := d.write([]byte("back\n")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "imap.log"))
	if string(b) != "back\n" {
		t.Errorf("imap.log = %q, want the line written after the reopen", b)
	}
}

// A syslog socket that went away and came back (syslogd restarted) is dialled
// again on the failed write, and the line is not lost.
func TestSyslogIsDialledAgainAfterSyslogdRestarts(t *testing.T) {
	sock := filepath.Join(shortDir(t), "log.sock")
	listen := func() net.PacketConn {
		pc, err := new(net.ListenConfig).ListenPacket(t.Context(), "unixgram", sock)
		if err != nil {
			t.Fatal(err)
		}
		return pc
	}
	pc := listen()
	old := syslogSockets
	syslogSockets = []string{sock}
	t.Cleanup(func() { syslogSockets = old })
	d := &retryDest{target: LogTarget{Path: "syslog", Facility: "mail"}, name: "imap", m: newMetrics(nil), logger: slog.New(slog.DiscardHandler)}
	if err := d.open(); err != nil {
		t.Fatal(err)
	}
	read := func(pc net.PacketConn) string {
		buf := make([]byte, 8192)
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}
	if err := d.write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if got := read(pc); !strings.HasSuffix(got, "first") {
		t.Fatalf("first datagram %q", got)
	}
	_ = pc.Close()
	_ = os.Remove(sock)
	pc = listen() // syslogd back on the same path
	t.Cleanup(func() { _ = pc.Close() })
	if err := d.write([]byte("second\n")); err != nil {
		t.Fatalf("the write after syslogd came back: %v", err)
	}
	if got := read(pc); !strings.HasSuffix(got, "second") {
		t.Errorf("after the restart %q, want the line", got)
	}
}

// The log process gets what it needs from its environment, and no CONFIG:
// the log account never reads yarilo.yaml and its passwords.
func TestTheLogProcessIsNotGivenTheConfig(t *testing.T) {
	p := newPlanRig(t, "imap")
	plan, err := p.chk.Build(p.cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	env := envOf(plan, LogComponent)
	if _, ok := env["CONFIG"]; ok {
		t.Error("the log process is given CONFIG")
	}
	if env[LogPathEnv] != p.logs || env[LogFacilityEnv] != "mail" || env[LogPprofEnv] == "" {
		t.Errorf("log process environment lacks its settings: %v", env)
	}
}

// failSecond passes writes through to the socket except the second, which
// fails as a write to a syslogd that went away does.
type failSecond struct {
	net.Conn
	n int
}

func (f *failSecond) Write(b []byte) (int, error) {
	f.n++
	if f.n == 2 {
		return 0, errors.New("connection refused")
	}
	return f.Conn.Write(b)
}

// A chunk of three lines whose second write fails: after the redial the
// second and third are sent, and the first is not sent twice.
func TestASyslogRedialResendsOnlyTheLinesThatDidNotGo(t *testing.T) {
	sock := filepath.Join(shortDir(t), "log.sock")
	pc, err := new(net.ListenConfig).ListenPacket(t.Context(), "unixgram", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	old := syslogSockets
	syslogSockets = []string{sock}
	t.Cleanup(func() { syslogSockets = old })

	d := &retryDest{target: LogTarget{Path: "syslog", Facility: "mail"}, name: "imap", m: newMetrics(nil), logger: slog.New(slog.DiscardHandler)}
	if err := d.open(); err != nil {
		t.Fatal(err)
	}
	sd := d.dst.(*syslogDest)
	sd.conn = &failSecond{Conn: sd.conn}
	if err := d.write([]byte("one\ntwo\nthree\n")); err != nil {
		t.Fatal(err)
	}
	var got []string
	for len(got) < 4 {
		buf := make([]byte, 8192)
		_ = pc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			break
		}
		msg := string(buf[:n])
		got = append(got, msg[strings.LastIndex(msg, ": ")+2:])
	}
	if strings.Join(got, ",") != "one,two,three" {
		t.Errorf("syslog got %q, want one, two, three once each", got)
	}
}
