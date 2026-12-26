// Command tcpdead measures how long the Linux kernel keeps a TCP connection
// to a peer that went silent, for each case and socket setup in its table
// (yarilo#2988). It runs in a throwaway container with its own network
// namespace (hack/stand/tcp-dead.sh): every DROP rule it adds is on the
// container's lo.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

type setup struct {
	name        string
	keepalive   net.KeepAliveConfig
	userTimeout time.Duration
}

var setups = []setup{
	{"keepalive 15/15/9 (Go default, today)", net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 15 * time.Second, Count: 9}, 0},
	{"keepalive 5/2/3", net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3}, 0},
	{"user timeout 10s + keepalive 15/15/9", net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 15 * time.Second, Count: 9}, 10 * time.Second},
	{"user timeout 10s, keepalive off", net.KeepAliveConfig{Enable: false, Idle: -1, Interval: -1, Count: -1}, 10 * time.Second},
	{"user timeout 10s + keepalive 10/10/9", net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 10 * time.Second, Count: 9}, 10 * time.Second},
}

type kase struct{ key, name string }

var cases = []kase{
	{"A", "request acknowledged, no answer"},
	{"B", "POST on a pooled connection after the peer went silent"},
	{"C", "GET on a pooled connection after the peer went silent"},
	{"D", "peer alive, holds the connection and reads nothing; the client writes past the buffers"},
}

// env is what a probe needs from the host: silencing a port, and the check
// that the silence took.
type env struct {
	silence      func(ctx context.Context, port int) error
	checkTimeout time.Duration
	dialCheck    func(ctx context.Context, addr string) error
}

// dropOnLo makes the peer on port silent both ways. Only the loopback
// interface of this network namespace is touched.
func dropOnLo(ctx context.Context, port int) error {
	p := fmt.Sprint(port)
	for _, dir := range []string{"--dport", "--sport"} {
		if out, err := exec.CommandContext(ctx, "iptables", "-A", "INPUT", "-i", "lo", "-p", "tcp", dir, p, "-j", "DROP").CombinedOutput(); err != nil {
			return fmt.Errorf("iptables %s %s: %w: %s", dir, p, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func dialAndClose(ctx context.Context, addr string) error {
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// silent silences port and proves it: a new connection to it must time out.
func (e env) silent(ctx context.Context, port int, addr string) error {
	if err := e.silence(ctx, port); err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, e.checkTimeout)
	defer cancel()
	err := e.dialCheck(cctx, addr)
	if err == nil {
		return fmt.Errorf("the DROP rule did not take: a new connection to %s was accepted", addr)
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return nil
	}
	return fmt.Errorf("the DROP rule did not take: a new connection to %s ended with %w, not a timeout", addr, err)
}

// hold accepts and keeps every connection without reading from it: a live
// backend that is too slow to take the request.
func hold(ln net.Listener) {
	var held []net.Conn
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		held = append(held, c)
	}
}

// fill writes until the kernel refuses more or the run limit ends the write:
// the peer's receive buffer and our send buffer fill and the window closes.
// It reports how much it wrote and when the last write went through.
func fill(c net.Conn, start time.Time, limit time.Duration) (int64, time.Duration, error) {
	_ = c.SetWriteDeadline(start.Add(limit))
	buf := make([]byte, 64<<10)
	var n int64
	var last time.Duration
	for {
		w, err := c.Write(buf)
		n += int64(w)
		if err != nil {
			return n, last, err
		}
		last = time.Since(start)
	}
}

// serve answers "ping" with "pong" and reads anything else without answering.
func serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			r := bufio.NewReader(c)
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if strings.HasPrefix(line, "ping") {
					_, _ = c.Write([]byte("pong\n"))
				}
			}
		}()
	}
}

func dial(ctx context.Context, addr string, s setup) (net.Conn, error) {
	d := net.Dialer{KeepAliveConfig: s.keepalive}
	if !s.keepalive.Enable {
		d.KeepAlive = -1
	}
	if s.userTimeout > 0 {
		ms := int(s.userTimeout / time.Millisecond)
		d.Control = func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) { serr = setUserTimeout(fd, ms) }); err != nil {
				return err
			}
			return serr
		}
	}
	return d.DialContext(ctx, "tcp", addr)
}

// result is one row: a failed setup, closed with err after took, or not
// closed within the limit. took runs from the silence to the end of the wait.
type result struct {
	setupErr error
	closed   bool
	took     time.Duration
	err      error
	// wrote is what case D got into the kernel before the end, and stalled
	// when its last write went through.
	wrote   int64
	stalled time.Duration
}

func (r result) String(limit time.Duration) string {
	switch {
	case r.setupErr != nil:
		return "setup failed: " + r.setupErr.Error()
	case !r.closed:
		return fmt.Sprintf("not closed within %d s%s", int(limit/time.Second), r.wroteNote())
	}
	return fmt.Sprintf("closed after %.1f s: %v%s", r.took.Seconds(), r.err, r.wroteNote())
}

func (r result) wroteNote() string {
	if r.wrote == 0 {
		return ""
	}
	return fmt.Sprintf(" (wrote %d KiB, the last write at %.1f s)", r.wrote>>10, r.stalled.Seconds())
}

func failed(err error) result { return result{setupErr: err} }

// probe runs one case: one answered exchange makes the connection a pooled
// one, then the peer goes silent and the next read waits for the kernel.
func probe(ctx context.Context, port int, k kase, s setup, limit time.Duration, e env) result {
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return failed(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()
	if k.key == "D" {
		go hold(ln)
		c, err := dial(ctx, addr, s)
		if err != nil {
			return failed(err)
		}
		defer c.Close()
		start := time.Now()
		n, last, err := fill(c, start, limit)
		r := outcome(err, time.Since(start))
		r.wrote, r.stalled = n, last
		return r
	}
	go serve(ln)
	c, err := dial(ctx, addr, s)
	if err != nil {
		return failed(err)
	}
	defer c.Close()
	r := bufio.NewReader(c)
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		return failed(err)
	}
	if _, err := r.ReadString('\n'); err != nil {
		return failed(err)
	}
	var start time.Time
	switch k.key {
	case "A":
		if _, err := io.WriteString(c, "POST /jmap/api HTTP/1.1\r\n\r\nbody\n"); err != nil {
			return failed(err)
		}
		time.Sleep(500 * time.Millisecond) // acknowledged and read by the peer
		if err := e.silent(ctx, port, addr); err != nil {
			return failed(err)
		}
		start = time.Now()
	default:
		time.Sleep(2 * time.Second) // idle in the pool
		if err := e.silent(ctx, port, addr); err != nil {
			return failed(err)
		}
		req := "POST /jmap/api HTTP/1.1\r\nExpect: 100-continue\r\n\r\n"
		if k.key == "C" {
			req = "GET /jmap/session HTTP/1.1\r\n\r\n"
		}
		start = time.Now()
		if _, err := io.WriteString(c, req); err != nil {
			return result{closed: true, took: time.Since(start), err: err}
		}
	}
	_ = c.SetReadDeadline(start.Add(limit))
	_, err = r.ReadString('\n')
	return outcome(err, time.Since(start))
}

// outcome reads the end of the wait: only our own read deadline means not
// closed. ETIMEDOUT from the kernel is a net.Error with Timeout() true too,
// and it is a close.
func outcome(err error, took time.Duration) result {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return result{took: took}
	}
	return result{closed: true, took: took, err: err}
}

type cell struct {
	k   kase
	s   setup
	res result
	ran time.Duration
}

// run probes every case with every setup at once; a cell not done by the
// total limit stays not closed.
func run(ctx context.Context, runLimit, totalLimit time.Duration, e env) []cell {
	var mu sync.Mutex
	cells := make([]cell, 0, len(cases)*len(setups))
	for _, k := range cases {
		for _, s := range setups {
			cells = append(cells, cell{k: k, s: s})
		}
	}
	var wg sync.WaitGroup
	start := time.Now()
	for i := range cells {
		wg.Go(func() {
			r := probe(ctx, 18000+i, cells[i].k, cells[i].s, runLimit, e)
			mu.Lock()
			cells[i].res, cells[i].ran = r, time.Since(start)
			mu.Unlock()
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(totalLimit):
	}
	mu.Lock()
	defer mu.Unlock()
	out := append([]cell(nil), cells...)
	for i := range out {
		if out[i].ran == 0 {
			out[i].ran = time.Since(start)
		}
	}
	return out
}

func table(cells []cell, limit time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "| Case | Setup | Result | Ran |\n|:--|:--|:--|--:|\n")
	for _, c := range cells {
		fmt.Fprintf(&b, "| %s: %s | %s | %s | %.1f s |\n", c.k.key, c.k.name, c.s.name, c.res.String(limit), c.ran.Seconds())
	}
	return b.String()
}

func setupFailures(cells []cell) int {
	n := 0
	for _, c := range cells {
		if c.res.setupErr != nil {
			n++
		}
	}
	return n
}

func main() {
	runLimit := flag.Duration("run-limit", 240*time.Second, "how long one case waits for the kernel to close the connection")
	totalLimit := flag.Duration("total-limit", 300*time.Second, "how long the whole run may take; rows not done by then print as not closed")
	checkTimeout := flag.Duration("check-timeout", 2*time.Second, "how long the new connection that proves a DROP rule took may wait")
	flag.Parse()
	if *totalLimit < *runLimit+5*time.Second {
		fmt.Fprintf(os.Stderr, "tcpdead: -total-limit %v must be at least -run-limit %v plus 5 s of setup\n", *totalLimit, *runLimit)
		os.Exit(2)
	}
	ctx := context.Background()
	kernel, _ := exec.CommandContext(ctx, "uname", "-sr").Output()
	fmt.Printf("kernel: %s", kernel)
	for _, f := range []string{"tcp_retries2", "tcp_keepalive_time", "tcp_keepalive_intvl", "tcp_keepalive_probes"} {
		b, err := os.ReadFile("/proc/sys/net/ipv4/" + f)
		v := strings.TrimSpace(string(b))
		if err != nil {
			v = "unread: " + err.Error()
		}
		fmt.Printf("%s=%s\n", f, v)
	}
	fmt.Printf("run-limit=%v total-limit=%v check-timeout=%v\n\n", *runLimit, *totalLimit, *checkTimeout)
	cells := run(ctx, *runLimit, *totalLimit, env{silence: dropOnLo, checkTimeout: *checkTimeout, dialCheck: dialAndClose})
	fmt.Print(table(cells, *runLimit))
	if n := setupFailures(cells); n > 0 {
		fmt.Printf("\n%d rows with a failed setup\n", n)
		os.Exit(1)
	}
}
