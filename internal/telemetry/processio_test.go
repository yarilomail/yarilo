package telemetry

import (
	"errors"
	"maps"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// gathered is every counter reg gives, by name.
func gathered(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			got[mf.GetName()] = m.GetCounter().GetValue()
		}
	}
	return got
}

func TestProcessIOExportsWhatTheKernelGives(t *testing.T) {
	for _, tc := range []struct {
		name string
		io   processIO
		want map[string]float64
	}{
		{"bytes and operations", processIO{readBytes: 4096, writeBytes: 8192, readOps: 3, writeOps: 5}, map[string]float64{
			"yarilo_process_disk_read_bytes_total":  4096,
			"yarilo_process_disk_write_bytes_total": 8192,
			"yarilo_process_read_ops_total":         3,
			"yarilo_process_write_ops_total":        5,
		}},
		{"operations only (FreeBSD)", processIO{readBytes: -1, writeBytes: -1, readOps: 7, writeOps: 11}, map[string]float64{
			"yarilo_process_read_ops_total":  7,
			"yarilo_process_write_ops_total": 11,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewPedanticRegistry()
			reg.MustRegister(processIOCollector{read: func() (processIO, error) { return tc.io, nil }})
			if got := gathered(t, reg); !maps.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProcessIOExportsNothingOnAReadError(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(processIOCollector{read: func() (processIO, error) { return processIO{}, errors.New("no") }})
	if got := gathered(t, reg); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}

func TestProcessIORegistersOncePerRegistry(t *testing.T) {
	reg := prometheus.NewRegistry()
	registerProcessIO(reg)
	registerProcessIO(reg) // a second server on the same registry
}
