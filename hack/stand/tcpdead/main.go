// tcpdead measures how long the Linux kernel keeps a TCP connection to a peer
// that went silent, for each case and socket setup in its table (yarilo#2988).
// It runs in a throwaway container with its own network namespace
// (hack/stand/tcp-dead.sh): every DROP rule it adds is on the container's lo.
package main

import (
	"bufio"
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
}

type kase struct{ key, name string }

var cases = []kase{
	{"A", "request acknowledged, no answer"},
	{"B", "POST on a pooled connection after the peer went silent"},
	{"C", "GET on a pooled connection after the peer went silent"},
}

// dropOnLo makes the peer on port silent both ways. Only the loopback
// interface of this network namespace is touched.
func dropOnLo(port int) error {
	p := fmt.Sprint(port)
	for _, dir := range []string{"--dport", "--sport"} {
		if out, err := exec.Command("iptables", "-A", "INPUT", "-i", "lo", "-p", "tcp", dir, p, "-j", "DROP").CombinedOutput(); err != nil {
			return fmt.Errorf("iptables %s %s: %w: %s", dir, p, err, out)
		}
	}
	return nil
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

func dial(addr string, s setup) (net.Conn, error) {
	d := net.Dialer{KeepAliveConfig: s.keepalive}
	if !s.keepalive.Enable {
		d.KeepAlive = -1
	}
	if s.userTimeout > 0 {
		ms := int(s.userTimeout / time.Millisecond)
		d.Control = func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) {
				serr = setUserTimeout(fd, ms)
			}); err != nil {
				return err
			}
			return serr
		}
	}
	return d.Dial("tcp", addr)
}

// result is one row: closed with err after took, or not closed within the limit.
type result struct {
	closed bool
	took   time.Duration
	err    error
}

func (r result) String(limit time.Duration) string {
	if !r.closed {
		return fmt.Sprintf("not closed within %d s", int(limit/time.Second))
	}
	return fmt.Sprintf("closed after %.1f s: %v", r.took.Seconds(), r.err)
}

// probe runs one case: one answered exchange makes the connection a pooled
// one, then the peer goes silent and the next read waits for the kernel.
func probe(port int, k kase, s setup, limit time.Duration, silence func(int) error) result {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return result{closed: true, err: fmt.Errorf("setup: %w", err)}
	}
	defer ln.Close()
	go serve(ln)
	c, err := dial(ln.Addr().String(), s)
	if err != nil {
		return result{closed: true, err: fmt.Errorf("setup: %w", err)}
	}
	defer c.Close()
	r := bufio.NewReader(c)
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		return result{closed: true, err: fmt.Errorf("setup: %w", err)}
	}
	if _, err := r.ReadString('\n'); err != nil {
		return result{closed: true, err: fmt.Errorf("setup: %w", err)}
	}
	var start time.Time
	switch k.key {
	case "A":
		if _, err := io.WriteString(c, "POST /jmap/api HTTP/1.1\r\n\r\nbody\n"); err != nil {
			return result{closed: true, err: fmt.Errorf("setup: %w", err)}
		}
		time.Sleep(500 * time.Millisecond) // acknowledged and read by the peer
		if err := silence(port); err != nil {
			return result{closed: true, err: fmt.Errorf("setup: %w", err)}
		}
		start = time.Now()
	default:
		time.Sleep(2 * time.Second) // idle in the pool
		if err := silence(port); err != nil {
			return result{closed: true, err: fmt.Errorf("setup: %w", err)}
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
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return result{}
	}
	return result{closed: true, took: time.Since(start), err: err}
}

func main() {
	runLimit := flag.Duration("run-limit", 240*time.Second, "how long one case waits for the kernel to close the connection")
	totalLimit := flag.Duration("total-limit", 300*time.Second, "how long the whole run may take; rows not done by then print as not closed")
	flag.Parse()
	if *totalLimit < *runLimit+5*time.Second {
		fmt.Fprintf(os.Stderr, "tcpdead: -total-limit %v must be at least -run-limit %v plus 5 s of setup\n", *totalLimit, *runLimit)
		os.Exit(2)
	}
	kernel, _ := exec.Command("uname", "-sr").Output()
	fmt.Printf("kernel: %s", kernel)
	for _, f := range []string{"tcp_retries2", "tcp_keepalive_time", "tcp_keepalive_intvl", "tcp_keepalive_probes"} {
		b, err := os.ReadFile("/proc/sys/net/ipv4/" + f)
		v := strings.TrimSpace(string(b))
		if err != nil {
			v = "unread: " + err.Error()
		}
		fmt.Printf("%s=%s\n", f, v)
	}
	fmt.Printf("run-limit=%v total-limit=%v\n\n", *runLimit, *totalLimit)
	fmt.Print(table(run(*runLimit, *totalLimit, dropOnLo), *runLimit))
}

type cell struct {
	k   kase
	s   setup
	res result
}

// run probes every case with every setup at once; a cell not done by the
// total limit stays not closed.
func run(runLimit, totalLimit time.Duration, silence func(int) error) []cell {
	var mu sync.Mutex
	cells := make([]cell, 0, len(cases)*len(setups))
	for _, k := range cases {
		for _, s := range setups {
			cells = append(cells, cell{k: k, s: s})
		}
	}
	var wg sync.WaitGroup
	for i := range cells {
		wg.Go(func() {
			r := probe(18000+i, cells[i].k, cells[i].s, runLimit, silence)
			mu.Lock()
			cells[i].res = r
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
	return append([]cell(nil), cells...)
}

func table(cells []cell, limit time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "| Case | Setup | Result |\n|:--|:--|:--|\n")
	for _, c := range cells {
		fmt.Fprintf(&b, "| %s: %s | %s | %s |\n", c.k.key, c.k.name, c.s.name, c.res.String(limit))
	}
	return b.String()
}
