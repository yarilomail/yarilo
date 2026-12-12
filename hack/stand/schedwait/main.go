// schedwait reads a Go execution trace and reports how long goroutines
// waited between becoming runnable and running: the quantity the runtime
// publishes as /sched/latencies:seconds.
package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"golang.org/x/exp/trace"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: schedwait trace.out")
		os.Exit(2)
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	r, err := trace.NewReader(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "trace:", err)
		os.Exit(1)
	}
	runnable := map[trace.GoID]trace.Time{}
	var waits []time.Duration
	var first, last trace.Time
	for {
		ev, err := r.ReadEvent()
		if err == io.EOF {
			break
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "trace:", err)
			os.Exit(1)
		}
		if first == 0 {
			first = ev.Time()
		}
		last = ev.Time()
		if ev.Kind() != trace.EventStateTransition {
			continue
		}
		st := ev.StateTransition()
		if st.Resource.Kind != trace.ResourceGoroutine {
			continue
		}
		id := st.Resource.Goroutine()
		from, to := st.Goroutine()
		if to == trace.GoRunnable {
			runnable[id] = ev.Time()
			continue
		}
		if from == trace.GoRunnable && to == trace.GoRunning {
			if t, ok := runnable[id]; ok {
				waits = append(waits, ev.Time().Sub(t))
			}
		}
		delete(runnable, id)
	}
	sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
	var sum time.Duration
	for _, w := range waits {
		sum += w
	}
	q := func(p float64) time.Duration {
		if len(waits) == 0 {
			return 0
		}
		return waits[int(p*float64(len(waits)-1))]
	}
	fmt.Printf("span_s=%.3f waits=%d p50_us=%.1f p99_us=%.1f max_us=%.1f sum_ms=%.3f\n",
		last.Sub(first).Seconds(), len(waits),
		float64(q(0.5))/1e3, float64(q(0.99))/1e3, float64(q(1))/1e3, float64(sum)/1e6)
}
