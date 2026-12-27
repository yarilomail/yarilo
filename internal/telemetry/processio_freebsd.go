package telemetry

import "syscall"

const processIOSupported = true

// readProcessIO gives the block counts only: FreeBSD counts blocks and no
// bytes, so the byte metrics are not exported.
func readProcessIO() (processIO, error) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return processIO{}, err
	}
	return processIO{readBytes: -1, writeBytes: -1, readOps: ru.Inblock, writeOps: ru.Oublock}, nil
}
