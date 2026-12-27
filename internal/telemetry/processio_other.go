//go:build !linux && !freebsd

package telemetry

// The process I/O metrics are for the systems yarilo runs on.
const processIOSupported = false

func readProcessIO() (processIO, error) { return processIO{}, nil }
