package telemetry

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
)

const processIOSupported = true

func readProcessIO() (processIO, error) {
	b, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return processIO{}, err
	}
	return parseProcIO(b)
}

// parseProcIO reads the fields of /proc/<pid>/io this collector exports.
func parseProcIO(b []byte) (processIO, error) {
	io := processIO{readBytes: -1, writeBytes: -1, readOps: -1, writeOps: -1}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		name, val, ok := bytes.Cut(sc.Bytes(), []byte(":"))
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(string(bytes.TrimSpace(val)), 10, 64)
		if err != nil {
			return processIO{}, fmt.Errorf("/proc/self/io %s: %w", name, err)
		}
		switch string(name) {
		case "read_bytes":
			io.readBytes = n
		case "write_bytes":
			io.writeBytes = n
		case "syscr":
			io.readOps = n
		case "syscw":
			io.writeOps = n
		}
	}
	if io.readBytes < 0 || io.writeBytes < 0 || io.readOps < 0 || io.writeOps < 0 {
		return processIO{}, fmt.Errorf("/proc/self/io: a field is missing in %q", b)
	}
	return io, nil
}
