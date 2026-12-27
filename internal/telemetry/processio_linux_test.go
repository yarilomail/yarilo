package telemetry

import "testing"

func TestParseProcIOTakesTheStorageAndSyscallFields(t *testing.T) {
	io, err := parseProcIO([]byte("rchar: 900\nwchar: 800\nsyscr: 12\nsyscw: 34\nread_bytes: 4096\nwrite_bytes: 8192\ncancelled_write_bytes: 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (processIO{readBytes: 4096, writeBytes: 8192, readOps: 12, writeOps: 34}); io != want {
		t.Fatalf("got %+v, want %+v", io, want)
	}
	if _, err := parseProcIO([]byte("rchar: 900\nsyscr: 12\n")); err == nil {
		t.Fatal("a file without the byte fields parsed")
	}
}

func TestTheProcessIOOfThisProcessReads(t *testing.T) {
	if _, err := readProcessIO(); err != nil {
		t.Fatal(err)
	}
}
